package main

// weather-provider-tick is the 0.9 inject of the same id (Dendrometer
// Analytics): once 20 s after start, then every 1800 s, into
// weather-provider-fn, which runs osi-weather-provider runTick (blob
// 0ab6b38b at f7466016). This file ports runTick and the two fetch paths it
// uses: Open-Meteo hours and MeteoSwiss station hours, stored in
// weather_locations and weather_provider_hours. URLs, SQL, windows and
// messages are those of index.js; line numbers below refer to it.
//
// The same timer runs station-hours-fn and agronomy-daily-fn after the
// provider. Their summaries stay local, as do node.status and msg.payload.
//
// The module's inFlight skip is the timer's TryLock: a tick that fires while
// one runs returns before any database call. The two MeteoSwiss rules that
// live in module memory (the h_recent throttle and the silent-station
// exclusions) live in backend.weatherState for the life of the process.
// Network calls go through backend.weatherHTTP (weather_transport.go) and
// hold no database lock: the job takes the write gate around its database
// steps only.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerTimer("weather-provider-tick", 1800*time.Second, 20*time.Second, (*backend).weatherProviderTick)
	// Network calls run between the job's database steps.
	timers["weather-provider-tick"].ownLocks = true
}

const (
	weatherHourMS                 = 3600000
	weatherRereadHours            = 3
	weatherGapLookbackHours       = 168
	weatherOpenMeteoBackfillHours = 92 * 24
	weatherOpenMeteoBase          = "https://api.open-meteo.com/v1/forecast"
	weatherOpenMeteoHourly        = "temperature_2m,relative_humidity_2m,precipitation,wind_speed_10m,shortwave_radiation,et0_fao_evapotranspiration"
	weatherMeteoSwissBase         = "https://data.geo.admin.ch/ch.meteoschweiz.ogd-smn/"
	weatherMeteoSwissMaxKM        = 15
	weatherMeteoSwissCandidates   = 3
	weatherRainEvidenceDays       = 14
	weatherRecentIntervalHours    = 2
	weatherSilentExcludeHours     = 24
	weatherSilentAfterHours       = 3
	weatherIdleTimeout            = 15 * time.Second
	weatherDeadline               = 60 * time.Second
)

// weatherProviderState is the module state of index.js:373-374 and 418.
type weatherProviderState struct {
	stationProblems, dailyProblems weatherProblems
	recentReadAt                   map[string]string // station id -> nowIso of the last h_recent read
	silentExclusions               map[string]weatherExclusion
}

type weatherExclusion struct{ stationID, until string }

// weatherTickSummary is runTickOnce's summary (index.js:557).
type weatherTickSummary struct {
	Zones, Locations, Stored, Failed int
	Error                            string
}

// weatherFetch is httpDeps' requestBuffer: one GET, the body or an error
// whose text is the module's.
type weatherFetch func(ctx context.Context, url string) ([]byte, error)

func (b *backend) weatherProviderTick(ctx context.Context) error {
	if b.db == nil || b.weatherHTTP == nil {
		return nil
	}
	rt := b.weatherHTTP
	fetch := func(ctx context.Context, url string) ([]byte, error) {
		return weatherGet(ctx, rt, url, weatherIdleTimeout, weatherDeadline)
	}
	b.weatherStages(ctx, eventTraceNow, os.Getenv("OSI_WEATHER_PROVIDER_DEFAULT"), fetch)
	return nil
}

func (b *backend) weatherStages(ctx context.Context, clock func() time.Time, deployment string, fetch weatherFetch) {
	_, err := b.runWeatherTick(ctx, clock(), deployment, fetch,
		func(message string) { log.Printf("weather provider tick: %s", message) })
	if err != nil && ctx.Err() == nil {
		// A provider failure still passes the message to the station writer.
		log.Printf("weather provider tick failed: %s", weatherErrorMessage(err))
	}
	if ctx.Err() != nil {
		return
	}
	err = b.weatherLocked(func() error {
		_, err := b.stationHours(ctx, clock(), func(s string) { log.Printf("station hours: %s", s) })
		return err
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Printf("station hours failed: %s", zoneDBMessage(err))
	}
	// Station clock skips and failures do not suppress the daily guard.
	b.weatherLocked(func() error {
		b.agronomyDaily(ctx, clock(), deployment, func(s string) { log.Printf("agronomy daily: %s", s) })
		return nil
	})
}

// weatherGet is httpDeps' request (index.js:437-474): User-Agent set, an
// idle timer, an overall deadline that runs from the start, the whole body
// read before the status is judged, and no redirect followed (RoundTrip).
//
// The idle timer runs only while the request has a connection. It starts at
// GotConn, which follows the TLS handshake on a new connection and comes at
// once on a reused one, and restarts when the request is written, when the
// headers arrive and on every body read. Before GotConn, the deadline ends a
// stalled request. A stalled TLS handshake underneath it ends by its own 60 s
// limit (TLSHandshakeTimeout), counted from the start of TLS.
func weatherGet(ctx context.Context, rt http.RoundTripper, url string, idle, deadline time.Duration) ([]byte, error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idleErr := errors.New("timeout after " + strconv.FormatInt(idle.Milliseconds(), 10) + " ms: " + url)
	deadlineErr := errors.New("deadline after " + strconv.FormatInt(deadline.Milliseconds(), 10) + " ms: " + url)
	deadlineTimer := time.AfterFunc(deadline, func() { cancel(deadlineErr) })
	defer deadlineTimer.Stop()
	idleTimer := time.AfterFunc(idle, func() { cancel(idleErr) })
	idleTimer.Stop()
	defer idleTimer.Stop()
	traceCtx := httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
		// Also called before the transport retries on another connection.
		GetConn:      func(string) { idleTimer.Stop() },
		GotConn:      func(httptrace.GotConnInfo) { idleTimer.Reset(idle) },
		WroteRequest: func(httptrace.WroteRequestInfo) { idleTimer.Reset(idle) },
	})
	cause := func(err error) error {
		if c := context.Cause(reqCtx); c == idleErr || c == deadlineErr {
			return c
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	req, err := http.NewRequestWithContext(traceCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "osi-os weather-provider")
	res, err := rt.RoundTrip(req)
	if err != nil {
		return nil, cause(err)
	}
	defer res.Body.Close()
	idleTimer.Reset(idle)
	var body bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		n, err := res.Body.Read(chunk)
		if n > 0 {
			body.Write(chunk[:n])
			idleTimer.Reset(idle)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, cause(errors.New("response aborted: " + url))
		}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, errors.New("HTTP " + strconv.Itoa(res.StatusCode) + " from " + url)
	}
	return body.Bytes(), nil
}

// weatherErrorMessage is String(error.message ? error.message : error).
func weatherErrorMessage(err error) string {
	if message := err.Error(); message != "" {
		return message
	}
	return "Error"
}

// weatherSlice500 is String#slice(0, 500), counted in UTF-16 code units.
func weatherSlice500(s string) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= 500 {
		return s
	}
	return string(utf16.Decode(units[:500]))
}

// ---- values and time (index.js:17-79) ----

var weatherProviders = []string{"open_meteo", "meteoswiss"}

func weatherTrimLower(v jsvalue.Value) string {
	if v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null {
		return ""
	}
	return jsvalue.Lower(jsvalue.Trim(v.MustString()))
}

func weatherResolveProvider(zoneSource jsvalue.Value, deploymentDefault string) string {
	zone := weatherTrimLower(zoneSource)
	if zone == "local" {
		return ""
	}
	if slices.Contains(weatherProviders, zone) {
		return zone
	}
	if fallback := jsvalue.Lower(jsvalue.Trim(deploymentDefault)); slices.Contains(weatherProviders, fallback) {
		return fallback
	}
	return "open_meteo"
}

// weatherFiniteNumber is toFiniteNumber: null, undefined and "" are missing.
func weatherFiniteNumber(v jsvalue.Value) (float64, bool) {
	if v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null || (v.Kind == jsvalue.String && len(v.Text) == 0) {
		return 0, false
	}
	n := v.MustNumber()
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func weatherFixed2(n float64) string {
	rounded := jsnum.Round(n*100) / 100
	if rounded == 0 {
		rounded = 0
	}
	text, _ := jsnum.ToFixed(rounded, 2)
	if text == "-0.00" {
		return "0.00"
	}
	return text
}

var weatherNaiveISO = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?$`)
var weatherMillisZ = regexp.MustCompile(`\.\d{3}Z$`)

// weatherMS is new Date(value).getTime(); ok is false for an invalid date.
func weatherMS(v jsvalue.Value) (float64, bool) {
	at, ok := v.MustDate(nil)
	if !ok {
		return 0, false
	}
	return float64(at.UnixMilli()), true
}

// weatherHourFromMS is the hour of ms as hourStartIso writes it; "" for
// null.
func weatherHourFromMS(ms float64) string {
	at, ok := jsdate.FromMilliseconds(math.Floor(ms/weatherHourMS) * weatherHourMS)
	if !ok {
		return ""
	}
	return weatherMillisZ.ReplaceAllString(jsdate.ISOString(at), "Z")
}

// weatherHourStart is hourStartIso (index.js:54-62); "" is null.
func weatherHourStart(v jsvalue.Value) string {
	if v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null || (v.Kind == jsvalue.String && len(v.Text) == 0) {
		return ""
	}
	if v.Kind == jsvalue.String {
		if s := v.MustString(); weatherNaiveISO.MatchString(s) {
			v = jsvalue.Str(s + "Z")
		}
	}
	ms, ok := weatherMS(v)
	if !ok {
		return ""
	}
	return weatherHourFromMS(ms)
}

func weatherHourStartString(s string) string {
	if s == "" {
		return ""
	}
	return weatherHourStart(jsvalue.Str(s))
}

// weatherParse is Date.parse(s); ok is false for NaN.
func weatherParse(s string) (float64, bool) {
	at, ok := jsdate.Parse(s, nil)
	if !ok {
		return 0, false
	}
	return float64(at.UnixMilli()), true
}

func weatherAddHours(iso string, hours int) string {
	ms, ok := weatherParse(iso)
	if !ok {
		return ""
	}
	return weatherHourFromMS(ms + float64(hours)*weatherHourMS)
}

// weatherFirstMissingHour is firstMissingHour; "" when every hour is there.
func weatherFirstMissingHour(present map[string]bool, fromUtc, toUtc string) string {
	from, to := weatherHourStartString(fromUtc), weatherHourStartString(toUtc)
	if from == "" || to == "" {
		return ""
	}
	for hour := from; hour != "" && hour < to; hour = weatherAddHours(hour, 1) {
		if !present[hour] {
			return hour
		}
	}
	return ""
}

type weatherWindow struct {
	fromUtc, toUtc string
	firstFetch     bool
}

// weatherFetchWindow is fetchWindow (index.js:81-97).
func weatherFetchWindow(provider string, newestStored jsvalue.Value, nowIso string) (weatherWindow, error) {
	toUtc := weatherHourStartString(nowIso)
	if toUtc == "" {
		return weatherWindow{}, errors.New("fetchWindow: nowIso is not a date")
	}
	newest := ""
	if newestStored.Truthy() {
		newest = weatherHourStart(newestStored)
	}
	if newest != "" {
		reference := toUtc
		if newest < toUtc {
			reference = newest
		}
		return weatherWindow{fromUtc: weatherAddHours(reference, -weatherRereadHours), toUtc: toUtc}, nil
	}
	if provider == "meteoswiss" {
		ms, _ := weatherParse(toUtc)
		at, _ := jsdate.FromMilliseconds(ms)
		return weatherWindow{fromUtc: strconv.Itoa(at.UTC().Year()) + "-01-01T00:00:00Z", toUtc: toUtc, firstFetch: true}, nil
	}
	return weatherWindow{fromUtc: weatherAddHours(toUtc, -weatherOpenMeteoBackfillHours), toUtc: toUtc, firstFetch: true}, nil
}

// weatherHour is one normalized row; nil is null.
type weatherHour struct {
	hourStart                                         string
	temperature, humidity, rain, wind, radiation, et0 *float64
}

func (h weatherHour) allNull() bool {
	return h.temperature == nil && h.humidity == nil && h.rain == nil && h.wind == nil && h.radiation == nil && h.et0 == nil
}

func weatherInWindow(hour, fromUtc, toUtc string) bool {
	return hour != "" && hour >= fromUtc && hour < toUtc
}

func weatherNullable(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- Open-Meteo (index.js:99-173) ----

// weatherURIComponent is encodeURIComponent of an ASCII string.
func weatherURIComponent(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			out.WriteByte(c)
			continue
		}
		const hex = "0123456789ABCDEF"
		out.WriteByte('%')
		out.WriteByte(hex[c>>4])
		out.WriteByte(hex[c&15])
	}
	return out.String()
}

func weatherOpenMeteoURL(latitude, longitude float64, pastHours int) string {
	return weatherOpenMeteoBase +
		"?latitude=" + weatherURIComponent(jsnum.String(latitude)) +
		"&longitude=" + weatherURIComponent(jsnum.String(longitude)) +
		"&hourly=" + weatherOpenMeteoHourly +
		"&timezone=UTC" +
		"&past_hours=" + strconv.Itoa(pastHours) +
		"&forecast_hours=1"
}

func weatherOpenMeteoPastHours(w weatherWindow) int {
	if w.firstFetch {
		return weatherOpenMeteoBackfillHours
	}
	to, _ := weatherParse(w.toUtc)
	from, _ := weatherParse(w.fromUtc)
	hours := int(math.Ceil((to-from)/weatherHourMS)) + 24
	return min(weatherOpenMeteoBackfillHours, max(48, hours))
}

func weatherRound2(n float64) float64 { return jsnum.Round(n*100) / 100 }

func weatherNormalizeOpenMeteo(payload jsvalue.Value, fromUtc, toUtc string) []weatherHour {
	hourly := payload
	if payload.Truthy() {
		hourly = payload.Get("hourly")
	}
	var times []jsvalue.Value
	if hourly.Truthy() {
		if t := hourly.Get("time"); t.Kind == jsvalue.Array {
			times = t.List
		}
	}
	pick := func(key string, i int) *float64 {
		column := hourly.Get(key)
		if column.Kind != jsvalue.Array || i >= len(column.List) {
			return nil
		}
		if n, ok := weatherFiniteNumber(column.List[i]); ok {
			return &n
		}
		return nil
	}
	var rows []weatherHour
	for i, stamp := range times {
		hourStart := ""
		if s := weatherHourStart(stamp); s != "" {
			hourStart = weatherAddHours(s, -1)
		}
		if !weatherInWindow(hourStart, fromUtc, toUtc) {
			continue
		}
		kmh := pick("wind_speed_10m", i)
		row := weatherHour{hourStart: hourStart, temperature: pick("temperature_2m", i), humidity: pick("relative_humidity_2m", i),
			rain: pick("precipitation", i), radiation: pick("shortwave_radiation", i), et0: pick("et0_fao_evapotranspiration", i)}
		if kmh != nil {
			mps := weatherRound2(*kmh / 3.6)
			row.wind = &mps
		}
		if row.allNull() {
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

// weatherJSONParse is JSON.parse(buffer.toString('utf8')) with V8's message:
// weatherJSONEndOfInput for a body cut short, the shared V8 emulation
// (legacyConfigTokenError) for every other error.
func weatherJSONParse(body []byte) (jsvalue.Value, error) {
	text := jsvalue.DecodeUTF8(body)
	value, err := jsvalue.Parse(text)
	if err != nil {
		if message, ok := weatherJSONEndOfInput(string(text)); ok {
			return jsvalue.Value{}, errors.New(message)
		}
		return jsvalue.Value{}, errors.New(legacyConfigTokenError(string(text)))
	}
	return value, nil
}

// weatherJSONEndOfInput is V8 11.3's JSON.parse message for text that is
// valid JSON up to its end and ends too early, at the parser's state there.
// ok is false for any other text, a complete document included.
func weatherJSONEndOfInput(text string) (message string, ok bool) {
	where := " in JSON at position " + strconv.Itoa(len(utf16.Encode([]rune(text))))
	const endOfInput = "Unexpected end of JSON input"
	const (
		value        = iota // a value
		valueOrClose        // after '[': a value or ']'
		after               // after a value
		keyOrClose          // after '{': a property name or '}'
		key                 // after ',' in an object
		colon               // after a property name
	)
	isDigit := func(c byte) bool { return '0' <= c && c <= '9' }
	// str scans the string at text[i] == '"': the index after it, or the
	// end-of-input message, or bad for a character JSON does not allow.
	str := func(i int) (next int, eof string, bad bool) {
		for j := i + 1; j < len(text); {
			switch c := text[j]; {
			case c == '"':
				return j + 1, "", false
			case c == '\\':
				if j+1 == len(text) {
					return 0, endOfInput, false
				}
				switch text[j+1] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
					j += 2
				case 'u':
					j += 2
					for n := 0; n < 4; n, j = n+1, j+1 {
						if j == len(text) {
							return 0, "Bad Unicode escape" + where, false
						}
						if !strings.ContainsRune("0123456789abcdefABCDEF", rune(text[j])) {
							return 0, "", true
						}
					}
				default:
					return 0, "", true
				}
			case c < 0x20:
				return 0, "", true
			default:
				j++
			}
		}
		return 0, "Unterminated string" + where, false
	}
	// num scans the number at text[i] ('-' or a digit).
	num := func(i int) (next int, eof string, bad bool) {
		j := i
		if text[j] == '-' {
			if j++; j == len(text) {
				return 0, "No number after minus sign" + where, false
			}
		}
		if !isDigit(text[j]) {
			return 0, "", true
		}
		if text[j] == '0' {
			j++
		} else {
			for j < len(text) && isDigit(text[j]) {
				j++
			}
		}
		if j < len(text) && text[j] == '.' {
			if j++; j == len(text) {
				return 0, "Unterminated fractional number" + where, false
			}
			if !isDigit(text[j]) {
				return 0, "", true
			}
			for j < len(text) && isDigit(text[j]) {
				j++
			}
		}
		if j < len(text) && (text[j] == 'e' || text[j] == 'E') {
			j++
			if j < len(text) && (text[j] == '+' || text[j] == '-') {
				j++
			}
			if j == len(text) {
				return 0, "Exponent part is missing a number" + where, false
			}
			if !isDigit(text[j]) {
				return 0, "", true
			}
			for j < len(text) && isDigit(text[j]) {
				j++
			}
		}
		return j, "", false
	}
	state, stack := value, []byte{}
	for i := 0; i < len(text); {
		c := text[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		var eof string
		var bad bool
		switch state {
		case value, valueOrClose:
			switch {
			case state == valueOrClose && c == ']':
				stack, state, i = stack[:len(stack)-1], after, i+1
			case c == '[':
				stack, state, i = append(stack, '['), valueOrClose, i+1
			case c == '{':
				stack, state, i = append(stack, '{'), keyOrClose, i+1
			case c == '"':
				i, eof, bad = str(i)
				state = after
			case c == '-' || isDigit(c):
				i, eof, bad = num(i)
				state = after
			case c == 't' || c == 'f' || c == 'n':
				word := map[byte]string{'t': "true", 'f': "false", 'n': "null"}[c]
				switch rest := text[i:]; {
				case strings.HasPrefix(rest, word):
					i, state = i+len(word), after
				case strings.HasPrefix(word, rest):
					eof = endOfInput
				default:
					bad = true
				}
			default:
				bad = true
			}
		case after:
			switch {
			case len(stack) == 0:
				bad = true
			case c == ',' && stack[len(stack)-1] == '[':
				state, i = value, i+1
			case c == ',':
				state, i = key, i+1
			case c == ']' && stack[len(stack)-1] == '[', c == '}' && stack[len(stack)-1] == '{':
				stack, i = stack[:len(stack)-1], i+1
			default:
				bad = true
			}
		case keyOrClose, key:
			switch {
			case state == keyOrClose && c == '}':
				stack, state, i = stack[:len(stack)-1], after, i+1
			case c == '"':
				i, eof, bad = str(i)
				state = colon
			default:
				bad = true
			}
		case colon:
			if c != ':' {
				bad = true
			}
			state, i = value, i+1
		}
		if bad {
			return "", false
		}
		if eof != "" {
			return eof, true
		}
	}
	switch {
	case state == value || state == valueOrClose:
		return endOfInput, true
	case state == keyOrClose:
		return "Expected property name or '}'" + where, true
	case state == key:
		return "Expected double-quoted property name" + where, true
	case state == colon:
		return "Expected ':' after property name" + where, true
	case len(stack) == 0:
		return "", false
	case stack[len(stack)-1] == '[':
		return "Expected ',' or ']' after array element" + where, true
	}
	return "Expected ',' or '}' after property value" + where, true
}

func weatherFetchOpenMeteo(ctx context.Context, loc *weatherLocation, w weatherWindow, fetch weatherFetch) (rows []weatherHour, err error) {
	// runTickOnce catches a bad provider value before storing any hour.
	defer jsvalue.CatchConversion(&err)
	body, err := fetch(ctx, weatherOpenMeteoURL(loc.latitude, loc.longitude, weatherOpenMeteoPastHours(w)))
	if err != nil {
		return nil, err
	}
	payload, err := weatherJSONParse(body)
	if err != nil {
		return nil, err
	}
	return weatherNormalizeOpenMeteo(payload, w.fromUtc, w.toUtc), nil
}

// ---- MeteoSwiss (index.js:175-413) ----

// The gateway's Node 20.18.3 decoder maps each byte to its own code point
// even with the windows-1252 label. Keep the module's UTF-8 BOM removal.
func weatherDecodeCSV(body []byte) string {
	if len(body) >= 3 && body[0] == 0xef && body[1] == 0xbb && body[2] == 0xbf {
		body = body[3:]
	}
	out := make([]rune, len(body))
	for i, c := range body {
		out[i] = rune(c)
	}
	return string(out)
}

func weatherSplitCSVLine(line string) []string {
	var cells []string
	var current strings.Builder
	quoted := false
	for _, ch := range line {
		switch {
		case ch == '"':
			quoted = !quoted
		case ch == ';' && !quoted:
			cells = append(cells, current.String())
			current.Reset()
		default:
			current.WriteRune(ch)
		}
	}
	return append(cells, current.String())
}

func weatherParseCSV(text string) [][]string {
	text = strings.TrimPrefix(text, "\uFEFF")
	lines := strings.Split(text, "\n")
	var rows [][]string
	for i, line := range lines {
		if i < len(lines)-1 {
			line = strings.TrimSuffix(line, "\r") // split(/\r?\n/)
		}
		if jsvalue.Trim(line) == "" {
			continue
		}
		rows = append(rows, weatherSplitCSVLine(line))
	}
	return rows
}

func weatherOptionalColumn(header []string, name string) int {
	for i, cell := range header {
		if jsvalue.Lower(jsvalue.Trim(cell)) == name {
			return i
		}
	}
	return -1
}

func weatherColumn(header []string, name string) (int, error) {
	if i := weatherOptionalColumn(header, name); i >= 0 {
		return i, nil
	}
	return 0, errors.New("MeteoSwiss column " + name + " missing")
}

func weatherCell(row []string, i int) *float64 {
	if i < 0 || i >= len(row) {
		return nil
	}
	if n, ok := weatherFiniteNumber(jsvalue.Str(jsvalue.Trim(row[i]))); ok {
		return &n
	}
	return nil
}

func weatherCellText(row []string, i int) string {
	if i < len(row) {
		return jsvalue.Trim(row[i])
	}
	return ""
}

func weatherWithinSwiss(latitude, longitude float64) bool {
	return latitude >= 45.5 && latitude <= 48.0 && longitude >= 5.8 && longitude <= 10.6
}

func weatherHaversineKM(lat1, lon1, lat2, lon2 float64) float64 {
	rad := math.Pi / 180
	dLat := (lat2 - lat1) * rad
	dLon := (lon2 - lon1) * rad
	sLat, sLon := math.Sin(dLat/2), math.Sin(dLon/2)
	a := sLat*sLat + math.Cos(lat1*rad)*math.Cos(lat2*rad)*sLon*sLon
	return 6371.0 * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

var weatherStationID = regexp.MustCompile(`^[A-Za-z0-9]{2,8}$`)

type weatherStation struct {
	id         string
	name       *string
	latitude   float64
	longitude  float64
	distanceKM *float64
}

func weatherParseStations(text string) ([]weatherStation, error) {
	rows := weatherParseCSV(text)
	if len(rows) == 0 {
		return nil, nil
	}
	header := rows[0]
	var idx [4]int
	for i, name := range []string{"station_abbr", "station_name", "station_coordinates_wgs84_lat", "station_coordinates_wgs84_lon"} {
		var err error
		if idx[i], err = weatherColumn(header, name); err != nil {
			return nil, err
		}
	}
	var stations []weatherStation
	for _, row := range rows[1:] {
		latitude, longitude := weatherCell(row, idx[2]), weatherCell(row, idx[3])
		id := weatherCellText(row, idx[0])
		if !weatherStationID.MatchString(id) || latitude == nil || longitude == nil {
			continue
		}
		station := weatherStation{id: id, latitude: *latitude, longitude: *longitude}
		if name := weatherCellText(row, idx[1]); name != "" {
			station.name = &name
		}
		stations = append(stations, station)
	}
	return stations, nil
}

func weatherNearestStations(stations []weatherStation, latitude, longitude float64) []weatherStation {
	var near []weatherStation
	for _, s := range stations {
		d := jsnum.Round(weatherHaversineKM(latitude, longitude, s.latitude, s.longitude)*10) / 10
		if d <= weatherMeteoSwissMaxKM {
			s.distanceKM = &d
			near = append(near, s)
		}
	}
	slices.SortStableFunc(near, func(a, b weatherStation) int {
		switch {
		case *a.distanceKM < *b.distanceKM:
			return -1
		case *a.distanceKM > *b.distanceKM:
			return 1
		}
		return 0
	})
	if len(near) > weatherMeteoSwissCandidates {
		near = near[:weatherMeteoSwissCandidates]
	}
	return near
}

var weatherSwissTimestamp = regexp.MustCompile(`^(\d{2})\.(\d{2})\.(\d{4}) (\d{2}):(\d{2})$`)

// weatherParseSwissTimestamp is parseSwissTimestamp: Date.UTC of the fields,
// as toISOString; "" for null.
func weatherParseSwissTimestamp(text string) string {
	m := weatherSwissTimestamp.FindStringSubmatch(jsvalue.Trim(text))
	if m == nil {
		return ""
	}
	n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
	year := n(3)
	if year <= 99 {
		year += 1900 // Date.UTC maps years 0-99 to 1900-1999
	}
	at := time.Date(year, time.Month(n(2)), n(1), n(4), n(5), 0, 0, time.UTC)
	return jsdate.ISOString(at)
}

func weatherParseDailyRain(text string) (map[string]bool, error) {
	rows := weatherParseCSV(text)
	daily := map[string]bool{}
	if len(rows) == 0 {
		return daily, nil
	}
	ts, err := weatherColumn(rows[0], "reference_timestamp")
	if err != nil {
		return nil, err
	}
	rain, err := weatherColumn(rows[0], "rka150d0")
	if err != nil {
		return nil, err
	}
	for _, row := range rows[1:] {
		start := ""
		if ts < len(row) {
			start = weatherParseSwissTimestamp(row[ts])
		}
		if start != "" && weatherCell(row, rain) != nil {
			daily[start[:10]] = true
		}
	}
	return daily, nil
}

func weatherMeasuresRain(daily map[string]bool, todayIso string) bool {
	ms, _ := weatherParse(todayIso[:10] + "T00:00:00Z")
	at, _ := jsdate.FromMilliseconds(ms - weatherRainEvidenceDays*24*weatherHourMS)
	oldest := jsdate.ISOString(at)[:10]
	for date := range daily {
		if date >= oldest {
			return true
		}
	}
	return false
}

func weatherNormalizeMeteoSwiss(text, fromUtc, toUtc string) ([]weatherHour, error) {
	rows := weatherParseCSV(text)
	if len(rows) == 0 {
		return nil, nil
	}
	header := rows[0]
	ts, err := weatherColumn(header, "reference_timestamp")
	if err != nil {
		return nil, err
	}
	col := func(name string) int { return weatherOptionalColumn(header, name) }
	temperature, humidity, rain, wind, radiation, et0 := col("tre200h0"), col("ure200h0"), col("rre150h0"), col("fkl010h0"), col("gre000h0"), col("erefaoh0")
	var out []weatherHour
	for _, row := range rows[1:] {
		end := ""
		if ts < len(row) {
			end = weatherParseSwissTimestamp(row[ts])
		}
		if end == "" {
			continue
		}
		hourStart := weatherAddHours(weatherHourStartString(end), -1)
		if !weatherInWindow(hourStart, fromUtc, toUtc) {
			continue
		}
		hour := weatherHour{hourStart: hourStart, temperature: weatherCell(row, temperature), humidity: weatherCell(row, humidity),
			rain: weatherCell(row, rain), wind: weatherCell(row, wind), radiation: weatherCell(row, radiation), et0: weatherCell(row, et0)}
		if hour.allNull() {
			continue
		}
		out = append(out, hour)
	}
	return out, nil
}

// weatherMergeRows is mergeRows: a later list wins on a shared hour, sorted.
func weatherMergeRows(lists ...[]weatherHour) []weatherHour {
	byHour := map[string]weatherHour{}
	for _, list := range lists {
		for _, row := range list {
			byHour[row.hourStart] = row
		}
	}
	out := make([]weatherHour, 0, len(byHour))
	for _, row := range byHour {
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b weatherHour) int { return strings.Compare(a.hourStart, b.hourStart) })
	return out
}

func weatherMeteoSwissURL(kind string, stationID jsvalue.Value) (string, error) {
	if kind == "stations" {
		return weatherMeteoSwissBase + "ogd-smn_meta_stations.csv", nil
	}
	if stationID.Kind != jsvalue.String || !weatherStationID.MatchString(stationID.MustString()) {
		return "", errors.New("invalid MeteoSwiss station id")
	}
	id := jsvalue.Lower(stationID.MustString())
	return weatherMeteoSwissBase + id + "/ogd-smn_" + id + "_" + kind + ".csv", nil
}

func weatherFetchCSV(ctx context.Context, fetch weatherFetch, kind string, stationID jsvalue.Value) (string, error) {
	url, err := weatherMeteoSwissURL(kind, stationID)
	if err != nil {
		return "", err
	}
	body, err := fetch(ctx, url)
	if err != nil {
		return "", err
	}
	return weatherDecodeCSV(body), nil
}

func weatherResolveStation(ctx context.Context, loc *weatherLocation, nowIso string, fetch weatherFetch, exclude []string) (weatherStation, error) {
	if !weatherWithinSwiss(loc.latitude, loc.longitude) {
		return weatherStation{}, errors.New("outside MeteoSwiss coverage")
	}
	text, err := weatherFetchCSV(ctx, fetch, "stations", jsvalue.Value{})
	if err != nil {
		return weatherStation{}, err
	}
	stations, err := weatherParseStations(text)
	if err != nil {
		return weatherStation{}, err
	}
	near := weatherNearestStations(stations, loc.latitude, loc.longitude)
	var ordered []weatherStation
	for _, excluded := range []bool{false, true} {
		for _, s := range near {
			if slices.Contains(exclude, s.id) == excluded {
				ordered = append(ordered, s)
			}
		}
	}
	for _, candidate := range ordered {
		text, err := weatherFetchCSV(ctx, fetch, "d_recent", jsvalue.Str(candidate.id))
		if err != nil {
			return weatherStation{}, err
		}
		daily, err := weatherParseDailyRain(text)
		if err != nil {
			return weatherStation{}, err
		}
		if weatherMeasuresRain(daily, nowIso) {
			return candidate, nil
		}
	}
	return weatherStation{}, errors.New("no MeteoSwiss station with rain data within " + strconv.Itoa(weatherMeteoSwissMaxKM) + " km")
}

func (s *weatherProviderState) recentThrottled(stationID, nowIso string) bool {
	last, ok := s.recentReadAt[stationID]
	if !ok || last == "" {
		return false
	}
	now, okNow := weatherParse(nowIso)
	then, okThen := weatherParse(last)
	if !okNow || !okThen {
		return false
	}
	elapsed := now - then
	return elapsed >= 0 && elapsed < weatherRecentIntervalHours*weatherHourMS
}

// weatherMeteoSwissResult is fetchMeteoSwissHours' result; station.id holds
// the value it was fetched under.
type weatherMeteoSwissResult struct {
	rows      []weatherHour
	stationID jsvalue.Value
	station   weatherStation
}

func (b *backend) weatherFetchMeteoSwiss(ctx context.Context, loc *weatherLocation, w weatherWindow, fetch weatherFetch, nowIso string, cached weatherCachedStation, exclude []string) (weatherMeteoSwissResult, error) {
	var result weatherMeteoSwissResult
	if cached.id.Truthy() {
		result.stationID = cached.id
		result.station = weatherStation{id: cached.id.MustString(), name: cached.name}
	} else {
		station, err := weatherResolveStation(ctx, loc, nowIso, fetch, exclude)
		if err != nil {
			return result, err
		}
		result.stationID, result.station = jsvalue.Str(station.id), station
	}
	todayStart := w.toUtc[:10] + "T00:00:00Z"
	text, err := weatherFetchCSV(ctx, fetch, "h_now", result.stationID)
	if err != nil {
		return result, err
	}
	hNow, err := weatherNormalizeMeteoSwiss(text, w.fromUtc, w.toUtc)
	if err != nil {
		return result, err
	}
	result.rows = hNow
	present := map[string]bool{}
	for _, row := range hNow {
		present[row.hourStart] = true
	}
	if !w.firstFetch && weatherFirstMissingHour(present, w.fromUtc, todayStart) == "" {
		return result, nil
	}
	state := &b.weatherState
	if !w.firstFetch && state.recentThrottled(result.station.id, nowIso) {
		return result, nil
	}
	if state.recentReadAt == nil {
		state.recentReadAt = map[string]string{}
	}
	state.recentReadAt[result.station.id] = nowIso
	text, err = weatherFetchCSV(ctx, fetch, "h_recent", result.stationID)
	if err != nil {
		return result, err
	}
	recent, err := weatherNormalizeMeteoSwiss(text, w.fromUtc, w.toUtc)
	if err != nil {
		return result, err
	}
	result.rows = weatherMergeRows(recent, hNow)
	return result, nil
}

func (s *weatherProviderState) excludedStationIDs(key, nowIso string) []string {
	entry, ok := s.silentExclusions[key]
	if !ok {
		return nil
	}
	now, okNow := weatherParse(nowIso)
	until, okUntil := weatherParse(entry.until)
	if !(okNow && okUntil && now < until) {
		delete(s.silentExclusions, key)
		return nil
	}
	return []string{entry.stationID}
}

// ---- runTickOnce (index.js:485-668) ----

const weatherZoneColumns = "SELECT iz.id, iz.latitude, iz.longitude, iz.timezone, iz.weather_source, iz.crop_type, iz.phenological_stage, iz.gateway_device_eui, "
const weatherZoneSQL = weatherZoneColumns + weatherZoneJoin
const dailyZoneSQL = weatherZoneColumns + "iz.stage_started_on, gl.altitude_m, " + weatherZoneJoin
const weatherZoneJoin = "gl.latitude AS gateway_latitude, gl.longitude AS gateway_longitude " +
	"FROM irrigation_zones iz " +
	"LEFT JOIN gateway_locations gl ON gl.gateway_device_eui = iz.gateway_device_eui " +
	"WHERE iz.deleted_at IS NULL " +
	"ORDER BY iz.id"

const weatherUpsertLocationSQL = "INSERT INTO weather_locations (location_key, provider, latitude, longitude, timezone) VALUES (?, ?, ?, ?, ?) " +
	"ON CONFLICT(location_key) DO UPDATE SET timezone = excluded.timezone"

const weatherUpsertHourSQL = "INSERT INTO weather_provider_hours (location_key, hour_start, air_temperature_c, relative_humidity_pct, rain_mm, wind_speed_mps, global_radiation_wm2, et0_mm, fetched_at, station_id) " +
	"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) " +
	"ON CONFLICT(location_key, hour_start) DO UPDATE SET " +
	"air_temperature_c = excluded.air_temperature_c, relative_humidity_pct = excluded.relative_humidity_pct, rain_mm = excluded.rain_mm, " +
	"wind_speed_mps = excluded.wind_speed_mps, global_radiation_wm2 = excluded.global_radiation_wm2, et0_mm = excluded.et0_mm, fetched_at = excluded.fetched_at, " +
	"station_id = excluded.station_id"

type weatherLocation struct {
	key, provider, timezone string
	latitude, longitude     float64
}

type weatherCachedStation struct {
	id   jsvalue.Value
	name *string
}

var weatherISOInstant = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z`)

// weatherSameProblem is sameProblem (index.js:548-554).
func weatherSameProblem(previous jsvalue.Value, message string) bool {
	if previous.Kind == jsvalue.Undefined || previous.Kind == jsvalue.Null {
		return false
	}
	return weatherISOInstant.ReplaceAllString(previous.MustString(), "<time>") == weatherISOInstant.ReplaceAllString(message, "<time>")
}

func (b *backend) weatherLocked(fn func() error) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	return fn()
}

func (b *backend) weatherZoneLocations(ctx context.Context, deploymentDefault string) ([]*weatherLocation, int, error) {
	zones, err := queryValues(ctx, b.db, weatherZoneSQL)
	if err != nil {
		return nil, 0, err
	}
	var order []*weatherLocation
	byKey := map[string]*weatherLocation{}
	eligible := 0
	for _, zone := range zones {
		loc := weatherZoneLocation(zone, deploymentDefault)
		if loc == nil || loc.provider == "" {
			continue
		}
		eligible++
		if byKey[loc.key] == nil {
			byKey[loc.key] = loc
			order = append(order, loc)
		}
	}
	return order, eligible, nil
}

// Daily agronomy also uses coordinates from zones with no online provider.
func weatherZoneLocation(zone jsvalue.Value, deploymentDefault string) *weatherLocation {
	lat, okLat := weatherFiniteNumber(zone.Get("latitude"))
	lon, okLon := weatherFiniteNumber(zone.Get("longitude"))
	if !okLat || !okLon {
		lat, okLat = weatherFiniteNumber(zone.Get("gateway_latitude"))
		lon, okLon = weatherFiniteNumber(zone.Get("gateway_longitude"))
		if !okLat || !okLon {
			return nil
		}
	}
	provider := weatherResolveProvider(zone.Get("weather_source"), deploymentDefault)
	latText, lonText := weatherFixed2(lat), weatherFixed2(lon)
	key := ""
	if provider != "" {
		key = provider + ":" + latText + ":" + lonText
	}
	return &weatherLocation{key: key, provider: provider, timezone: writerTimezone(zone),
		latitude: jsvalue.Str(latText).MustNumber(), longitude: jsvalue.Str(lonText).MustNumber()}
}

func writerTimezone(zone jsvalue.Value) string {
	if tz := zone.Get("timezone"); tz.Truthy() {
		if name := jsvalue.Trim(tz.MustString()); name != "" {
			return name
		}
	}
	return "UTC"
}

// runWeatherTick is runTickOnce. An error is what runTick throws: the flow's
// catch logs it.
func (b *backend) runWeatherTick(ctx context.Context, now time.Time, deploymentDefault string, fetch weatherFetch, say func(string)) (weatherTickSummary, error) {
	var summary weatherTickSummary
	nowIso := jsdate.ISOString(now)
	var locations []*weatherLocation
	err := b.weatherLocked(func() error {
		tables, err := queryValues(ctx, b.db, "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('weather_locations', 'weather_provider_hours')")
		if err != nil {
			return err
		}
		if len(tables) != 2 {
			summary.Error = "weather tables missing (deploy the schema migration)"
			return nil
		}
		locations, summary.Zones, err = b.weatherZoneLocations(ctx, deploymentDefault)
		return err
	})
	if err != nil {
		return summary, err
	}
	if summary.Error != "" {
		say(summary.Error)
		return summary, nil
	}
	for _, loc := range locations {
		summary.Locations++
		if err := b.weatherTickLocation(ctx, loc, nowIso, fetch, say, &summary); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

func (b *backend) weatherTickLocation(ctx context.Context, loc *weatherLocation, nowIso string, fetch weatherFetch, say func(string), summary *weatherTickSummary) error {
	stored := jsvalue.Obj()
	var w weatherWindow
	clockMessage := ""
	err := b.weatherLocked(func() error {
		if _, err := b.db.ExecContext(ctx, weatherUpsertLocationSQL, loc.key, loc.provider, loc.latitude, loc.longitude, loc.timezone); err != nil {
			return err
		}
		rows, err := queryValues(ctx, b.db, "SELECT station_id, station_name, station_distance_km, station_resolved_at, last_error FROM weather_locations WHERE location_key = ?", loc.key)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			stored = rows[0]
		}
		bounds := jsvalue.Obj()
		if rows, err = queryValues(ctx, b.db, "SELECT MIN(hour_start) AS oldest, MAX(hour_start) AS newest FROM weather_provider_hours WHERE location_key = ?", loc.key); err != nil {
			return err
		}
		if len(rows) > 0 {
			bounds = rows[0]
		}
		if w, err = weatherFetchWindow(loc.provider, bounds.Get("newest"), nowIso); err != nil {
			return err
		}
		if newest := weatherHourStart(bounds.Get("newest")); newest != "" && newest > weatherAddHours(w.toUtc, 24) {
			clockMessage = "clock behind the store: newest hour " + newest + " is after " + w.toUtc
			return nil
		}
		if w.firstFetch {
			return nil
		}
		weekAgo := weatherAddHours(w.toUtc, -weatherGapLookbackHours)
		lookbackStart := weekAgo
		if oldest := weatherHourStart(bounds.Get("oldest")); oldest != "" && oldest > weekAgo {
			lookbackStart = oldest
		}
		query := "SELECT hour_start FROM weather_provider_hours WHERE location_key = ? AND hour_start >= ? AND hour_start < ?"
		if loc.provider == "meteoswiss" {
			query += " AND station_id IS NOT NULL"
		}
		have, err := queryValues(ctx, b.db, query, loc.key, lookbackStart, w.toUtc)
		if err != nil {
			return err
		}
		present := map[string]bool{}
		for _, row := range have {
			if v := row.Get("hour_start"); v.Kind == jsvalue.String {
				present[v.MustString()] = true
			}
		}
		if gap := weatherFirstMissingHour(present, lookbackStart, w.toUtc); gap != "" && gap < w.fromUtc {
			w.fromUtc = gap
		}
		return nil
	})
	if err != nil {
		return err
	}
	report := func(message string) {
		if !weatherSameProblem(stored.Get("last_error"), message) {
			say(loc.key + ": " + message)
		}
	}
	if clockMessage != "" {
		summary.Failed++
		report(clockMessage)
		return b.weatherLocked(func() error {
			_, err := b.db.ExecContext(ctx, "UPDATE weather_locations SET last_fetch_at = ?, last_error = ? WHERE location_key = ?", nowIso, clockMessage, loc.key)
			return err
		})
	}
	stationStale := true
	if stored.Get("station_id").Truthy() {
		resolved := stored.Get("station_resolved_at")
		if resolved.Truthy() {
			resolvedMS, okResolved := weatherParse(resolved.MustString())
			nowMS, _ := weatherParse(nowIso)
			age := nowMS - resolvedMS
			stationStale = !okResolved || age < 0 || age > 24*weatherHourMS
		}
	}
	var cached weatherCachedStation
	if !stationStale {
		cached.id = stored.Get("station_id")
		if name := stored.Get("station_name"); name.Truthy() {
			text := name.MustString()
			cached.name = &text
		}
	}
	state := &b.weatherState
	exclude := state.excludedStationIDs(loc.key, nowIso)
	failure := func(fetchErr error) error {
		if ctx.Err() != nil {
			return ctx.Err() // shutdown: nothing is recorded
		}
		message := weatherSlice500(weatherErrorMessage(fetchErr))
		summary.Failed++
		report(message)
		return b.weatherLocked(func() error {
			_, err := b.db.ExecContext(ctx, "UPDATE weather_locations SET last_fetch_at = ?, last_error = ? WHERE location_key = ?", nowIso, message, loc.key)
			return err
		})
	}
	var rows []weatherHour
	var ms weatherMeteoSwissResult
	if loc.provider == "meteoswiss" {
		ms, err = b.weatherFetchMeteoSwiss(ctx, loc, w, fetch, nowIso, cached, exclude)
		rows = ms.rows
	} else {
		rows, err = weatherFetchOpenMeteo(ctx, loc, w, fetch)
	}
	if err != nil {
		return failure(err)
	}
	var stepErr error
	err = b.weatherLocked(func() error {
		newestFetched := ""
		var station any
		if loc.provider == "meteoswiss" {
			station = ms.station.id
		}
		for _, row := range rows {
			if row.hourStart >= w.toUtc {
				continue
			}
			if _, err := b.db.ExecContext(ctx, weatherUpsertHourSQL, loc.key, row.hourStart, weatherNullable(row.temperature), weatherNullable(row.humidity),
				weatherNullable(row.rain), weatherNullable(row.wind), weatherNullable(row.radiation), weatherNullable(row.et0), nowIso, station); err != nil {
				stepErr = err
				return nil
			}
			summary.Stored++
			if newestFetched == "" || row.hourStart > newestFetched {
				newestFetched = row.hourStart
			}
		}
		silentBefore := weatherAddHours(w.toUtc, -weatherSilentAfterHours)
		if loc.provider == "meteoswiss" && (newestFetched == "" || newestFetched < silentBefore) {
			since := newestFetched
			if since == "" {
				since = "the start of the window"
			}
			message := "station " + ms.station.id + " silent since " + since
			report(message)
			nowMS, _ := weatherParse(nowIso)
			until, _ := jsdate.FromMilliseconds(nowMS + weatherSilentExcludeHours*weatherHourMS)
			if state.silentExclusions == nil {
				state.silentExclusions = map[string]weatherExclusion{}
			}
			state.silentExclusions[loc.key] = weatherExclusion{stationID: ms.station.id, until: jsdate.ISOString(until)}
			if _, err := b.db.ExecContext(ctx, "UPDATE weather_locations SET last_fetch_at = ?, last_success_at = ?, last_error = ?, station_id = NULL, station_resolved_at = NULL WHERE location_key = ?",
				nowIso, nowIso, message, loc.key); err != nil {
				stepErr = err
			}
			return nil
		}
		if stored.Get("last_error").Truthy() {
			say(loc.key + ": recovered")
		}
		var err error
		if loc.provider == "meteoswiss" && stationStale {
			var name, distance any
			if ms.station.name != nil {
				name = *ms.station.name
			}
			if ms.station.distanceKM != nil {
				distance = *ms.station.distanceKM
			}
			_, err = b.db.ExecContext(ctx, "UPDATE weather_locations SET last_fetch_at = ?, last_success_at = ?, last_error = NULL, station_id = ?, station_name = ?, station_distance_km = ?, station_resolved_at = ? WHERE location_key = ?",
				nowIso, nowIso, ms.station.id, name, distance, nowIso, loc.key)
		} else {
			_, err = b.db.ExecContext(ctx, "UPDATE weather_locations SET last_fetch_at = ?, last_success_at = ?, last_error = NULL WHERE location_key = ?", nowIso, nowIso, loc.key)
		}
		stepErr = err
		return nil
	})
	if err != nil {
		return err
	}
	if stepErr != nil {
		// A failed write inside the module's try is caught like a fetch error.
		return failure(stepErr)
	}
	return nil
}
