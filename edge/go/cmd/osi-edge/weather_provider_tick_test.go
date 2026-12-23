package main

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Item 11c: weather-provider-tick. The scheduler test runs the real
// startTimers on a controlled clock; the module differential compares the
// port with the 0.9 module's own output (testdata/weather-provider), both
// through the dial guard to a synthetic TLS recorder.

const weatherTestUser = "INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) " +
	"VALUES(1,'farmer','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-a-account')"

// osi-weather-provider/index.js at f7466016, the module the golden comes from.
const weatherModuleBlob = "0ab6b38b11fd1af0cf2451b15d1c944a65f659fb"

func weatherTestDB(t *testing.T, root string, statements []string) *farmDB {
	t.Helper()
	db, err := openDB(copySeed(t, root))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(context.Background(), statement); err != nil {
			db.Close()
			t.Fatalf("%s: %v", statement, err)
		}
	}
	return db
}

func weatherStringify(t *testing.T, v jsvalue.Value) string {
	t.Helper()
	data, err := jsvalue.Stringify(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The registration matches the 0.9 inject: once after 20 s, then every
// 1800 s, and timers.json maps the logical name to it.
func TestWeatherProviderTickRegistration(t *testing.T) {
	timer := timers["weather-provider-tick"]
	if timer == nil {
		t.Fatal("weather-provider-tick is not registered")
	}
	if timer.period != 1800*time.Second || timer.boot != 20*time.Second || !timer.ownLocks || timer.next != nil {
		t.Fatalf("weather-provider-tick: period %v, boot %v, ownLocks %v, calendar %v", timer.period, timer.boot, timer.ownLocks, timer.next != nil)
	}
	entry := readHarnessTimers(t).Get("weather-provider-tick")
	if entry.Get("node-red").ToString() != "weather-provider-tick" || entry.Get("cadence").ToString() != "1800 s" {
		t.Fatalf("timers.json weather-provider-tick: %s", weatherStringify(t, entry))
	}
	data, err := os.ReadFile("../../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json")
	if err != nil {
		t.Fatal(err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal(data, &nodes); err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, node := range nodes {
		if node["id"] != "weather-provider-tick" {
			continue
		}
		found++
		wires, _ := json.Marshal(node["wires"])
		if node["type"] != "inject" || node["once"] != true || node["onceDelay"] != "20" || node["repeat"] != "1800" || node["crontab"] != "" ||
			string(wires) != `[["weather-provider-fn"]]` {
			t.Fatalf("flows.json weather-provider-tick changed: %v", node)
		}
		if disabled, _ := node["d"].(bool); disabled {
			t.Fatal("flows.json weather-provider-tick is disabled")
		}
	}
	if found != 1 {
		t.Fatalf("flows.json has %d weather-provider-tick nodes", found)
	}
	if weatherIdleTimeout.Milliseconds() != 15000 || weatherDeadline.Milliseconds() != 60000 {
		t.Fatalf("httpDeps timeouts: idle %v, deadline %v", weatherIdleTimeout, weatherDeadline)
	}
}

// weatherLogSink collects log lines for one test.
type weatherLogSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *weatherLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, strings.Split(strings.TrimRight(string(p), "\n"), "\n")...)
	return len(p), nil
}

func (s *weatherLogSink) weather() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, line := range s.lines {
		if strings.HasPrefix(line, "weather provider tick") {
			out = append(out, line)
		}
	}
	return out
}

// The real startTimers fires the tick at 20 s and then every 1800 s, never
// earlier and never twice, and not after stop. Everything in the bubble runs
// on the controlled clock (testing/synctest): the scheduler's timers, the
// tick's now, the guard's line times and the database timestamps it writes.
// No real time is measured. The guard has no target, so each tick's two
// requests are refused at the dialler and no socket is opened.
func TestWeatherProviderTickSchedule(t *testing.T) {
	registered := timers["weather-provider-tick"]
	if registered == nil || registered.period != 1800*time.Second || registered.boot != 20*time.Second || !registered.ownLocks || registered.next != nil {
		t.Fatal("weather-provider-tick is not registered as the 0.9 inject")
	}
	saved := timers
	defer func() { timers = saved }()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		root := t.TempDir()
		db := weatherTestDB(t, root, []string{weatherTestUser,
			"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source) VALUES(1,'zone 1',1,46.0,8.0,'open_meteo')",
			"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source) VALUES(2,'zone 2',1,46.95,7.45,'meteoswiss')"})
		defer db.Close()
		rt, guard := newWeatherHTTP(false, testing.Testing(), root, func() string { return "" })
		b := &backend{db: db, weatherHTTP: rt, weatherGuard: guard}

		// An isolated registry: only this timer, with the registered
		// durations and job, wrapped to record when it fires.
		var mu sync.Mutex
		var fires []time.Duration
		timers = map[string]*edgeTimer{"weather-provider-tick": {
			period: registered.period, boot: registered.boot, ownLocks: registered.ownLocks,
			fn: func(b *backend, ctx context.Context) error {
				mu.Lock()
				fires = append(fires, time.Since(start))
				mu.Unlock()
				return registered.fn(b, ctx)
			},
		}}
		sink := &weatherLogSink{}
		previousOutput, previousFlags := log.Writer(), log.Flags()
		log.SetOutput(sink)
		log.SetFlags(0)
		defer func() { log.SetOutput(previousOutput); log.SetFlags(previousFlags) }()

		stop := b.startTimers(context.Background())
		stopped := false
		defer func() {
			if !stopped {
				stop()
			}
		}()
		at := func(d time.Duration) {
			if wait := d - time.Since(start); wait > 0 {
				time.Sleep(wait)
			}
			synctest.Wait()
		}
		want := func(step string, expect ...time.Duration) {
			t.Helper()
			mu.Lock()
			got := slices.Clone(fires)
			mu.Unlock()
			if !slices.Equal(got, expect) {
				t.Fatalf("%s: fires at %v, want %v", step, got, expect)
			}
			t.Logf("%s: elapsed %v, fires at %v, guard %+v, warnings %d", step, time.Since(start), got, guard.snapshot(), len(sink.weather()))
		}
		rows := func(d time.Duration, ticks uint64) {
			t.Helper()
			wantAt := jsdate.ISOString(start.Add(d))
			locations, err := queryValues(context.Background(), db, "SELECT location_key, last_fetch_at, last_success_at, last_error FROM weather_locations ORDER BY location_key")
			if err != nil {
				t.Fatal(err)
			}
			if len(locations) != 2 {
				t.Fatalf("%d weather_locations rows, want 2", len(locations))
			}
			for _, row := range locations {
				t.Logf("  %s", weatherStringify(t, row))
				if row.Get("last_fetch_at").ToString() != wantAt || row.Get("last_success_at").Kind != jsvalue.Null ||
					!strings.HasSuffix(row.Get("last_error").ToString(), "weather dial guard: no loopback target") {
					t.Fatalf("after the tick at %v: %s", d, weatherStringify(t, row))
				}
			}
			hours, err := queryValues(context.Background(), db, "SELECT COUNT(*) AS n FROM weather_provider_hours")
			if err != nil || len(hours) != 1 || hours[0].Get("n").ToNumber() != 0 {
				t.Fatalf("weather_provider_hours: %v %v", hours, err)
			}
			if got := guard.snapshot(); got != (weatherGuardCounts{Attempts: 2 * ticks, Refused: 2 * ticks}) {
				t.Fatalf("guard after %d ticks: %+v", ticks, got)
			}
		}

		at(20*time.Second - time.Nanosecond)
		want("20 s - 1 ns")
		at(20 * time.Second)
		want("20 s", 20*time.Second)
		rows(20*time.Second, 1)
		at(1820*time.Second - time.Nanosecond)
		want("1820 s - 1 ns", 20*time.Second)
		at(1820 * time.Second)
		want("1820 s", 20*time.Second, 1820*time.Second)
		rows(1820*time.Second, 2)
		at(3620*time.Second - time.Nanosecond)
		want("3620 s - 1 ns", 20*time.Second, 1820*time.Second)
		at(3620 * time.Second)
		want("3620 s", 20*time.Second, 1820*time.Second, 3620*time.Second)
		rows(3620*time.Second, 3)
		at(3630 * time.Second)
		stop()
		stopped = true
		t.Logf("stop() returned at %v", time.Since(start))
		at(7300 * time.Second) // past 5420 s and 7220 s
		want("7300 s, stopped at 3630 s", 20*time.Second, 1820*time.Second, 3620*time.Second)

		// One warning per location, at the first tick only: the next ticks
		// fail the same way (sameProblem). Nothing is logged as a tick
		// failure.
		warnings := sink.weather()
		for _, line := range warnings {
			t.Logf("log: %s", line)
		}
		if len(warnings) != 2 || !strings.HasPrefix(warnings[0], "weather provider tick: open_meteo:46.00:8.00: ") ||
			!strings.HasPrefix(warnings[1], "weather provider tick: meteoswiss:46.95:7.45: ") {
			t.Fatalf("warnings: %q", warnings)
		}

		guard.close()
		lines := readWeatherGuardLog(t, root)
		counts := checkWeatherGuardLog(t, lines)
		if counts != (weatherGuardCounts{Attempts: 6, Refused: 6}) {
			t.Fatalf("guard totals %+v", counts)
		}
		install := lines[0]
		if install.Reason == nil || *install.Reason != "go test binary" || install.Target != nil || install.Refusal == nil || *install.Refusal != "no loopback target" {
			t.Fatalf("install line %+v", install)
		}
		addresses := []string{"api.open-meteo.com:443", "data.geo.admin.ch:443"}
		fired := []time.Duration{20 * time.Second, 1820 * time.Second, 3620 * time.Second}
		for i, line := range lines[1 : len(lines)-1] {
			t.Logf("guard line %d: t=%s seq=%d %s %s %s %v", i+1, time.UnixMilli(line.T).UTC().Format(time.RFC3339Nano), line.Seq, line.Network, line.Address, line.Outcome, weatherDeref(line.Reason))
			if line.Event != "attempt" || line.Network != "tcp" || line.Address != addresses[i%2] || line.Outcome != "refused" ||
				line.Reason == nil || *line.Reason != "no loopback target" || line.T != start.Add(fired[i/2]).UnixMilli() {
				t.Fatalf("guard line %d: %+v", i+1, line)
			}
		}
		t.Logf("controlled clock: start %s; scheduler timers, tick now, guard t and stored times all on it; real time: none",
			start.UTC().Format(time.RFC3339Nano))
	})
}

func weatherDeref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// JSON.parse messages for bodies that are not JSON. The expected texts were
// recorded from JSON.parse under the pinned Node v20.18.3 (V8 11.3), the
// Node of the gateway; "" means the text parses.
func TestWeatherJSONParseMessages(t *testing.T) {
	// Valid JSON can still fail during Number or Date conversion. Both
	// cases match runTick at f7466016, including the discarded first row.
	for _, tc := range []struct{ name, body string }{
		{"measurement", `{"hourly":{"time":["2026-07-15T08:00","2026-07-15T09:00"],"temperature_2m":[17,{"toString":null}]}}`},
		{"timestamp", `{"hourly":{"time":["2026-07-15T08:00",{"toString":null}],"temperature_2m":[17,18]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := weatherTestDB(t, t.TempDir(), []string{weatherTestUser,
				"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source,timezone) VALUES(1,'zone 1',1,CAST('46' AS BLOB),8.0,'open_meteo',CAST(' Europe/Zurich ' AS BLOB))"})
			defer db.Close()
			b := &backend{db: db}
			fetch := func(context.Context, string) ([]byte, error) { return []byte(tc.body), nil }
			var warnings []string
			ctx := context.Background()
			summary, err := b.runWeatherTick(ctx, time.Date(2026, 7, 15, 10, 20, 0, 0, time.UTC), "", fetch,
				func(m string) { warnings = append(warnings, m) })
			const message = "Cannot convert object to primitive value"
			if err != nil || summary != (weatherTickSummary{Zones: 1, Locations: 1, Failed: 1}) ||
				!slices.Equal(warnings, []string{"open_meteo:46.00:8.00: " + message}) {
				t.Fatalf("summary %+v, warnings %q, error %v", summary, warnings, err)
			}
			rows, err := queryValues(ctx, db, "SELECT timezone,last_fetch_at, last_success_at, last_error, (SELECT COUNT(*) FROM weather_provider_hours) AS hours FROM weather_locations")
			if err != nil || len(rows) != 1 {
				t.Fatalf("location rows %v, error %v", rows, err)
			}
			if got, want := weatherStringify(t, rows[0]), `{"timezone":"Europe/Zurich","last_fetch_at":"2026-07-15T10:20:00.000Z","last_success_at":null,"last_error":"`+message+`","hours":0}`; got != want {
				t.Fatalf("location %s, want %s", got, want)
			}
		})
	}
	for _, c := range []struct{ text, want string }{
		{"", "Unexpected end of JSON input"},
		{"  ", "Unexpected end of JSON input"},
		{"[", "Unexpected end of JSON input"},
		{"[ ", "Unexpected end of JSON input"},
		{"[1,", "Unexpected end of JSON input"},
		{"[1, ", "Unexpected end of JSON input"},
		{"[1", "Expected ',' or ']' after array element in JSON at position 2"},
		{"[1 ", "Expected ',' or ']' after array element in JSON at position 3"},
		{"[1,2", "Expected ',' or ']' after array element in JSON at position 4"},
		{"{", "Expected property name or '}' in JSON at position 1"},
		{"{ ", "Expected property name or '}' in JSON at position 2"},
		{`{"a"`, "Expected ':' after property name in JSON at position 4"},
		{`{"a" `, "Expected ':' after property name in JSON at position 5"},
		{`{"a":`, "Unexpected end of JSON input"},
		{`{"a":1`, "Expected ',' or '}' after property value in JSON at position 6"},
		{`{"a":1 `, "Expected ',' or '}' after property value in JSON at position 7"},
		{`{"a":1,`, "Expected double-quoted property name in JSON at position 7"},
		{`"abc`, "Unterminated string in JSON at position 4"},
		{`"ab\`, "Unexpected end of JSON input"},
		{`"ab\u12`, "Bad Unicode escape in JSON at position 7"},
		{`"ab\u`, "Bad Unicode escape in JSON at position 5"},
		{`"ab\n`, "Unterminated string in JSON at position 5"},
		{`["ab\`, "Unexpected end of JSON input"},
		{"-", "No number after minus sign in JSON at position 1"},
		{"1.", "Unterminated fractional number in JSON at position 2"},
		{"1e", "Exponent part is missing a number in JSON at position 2"},
		{"1e+", "Exponent part is missing a number in JSON at position 3"},
		{"1E-", "Exponent part is missing a number in JSON at position 3"},
		{"[1.", "Unterminated fractional number in JSON at position 3"},
		{"[-", "No number after minus sign in JSON at position 2"},
		{`{"a":-`, "No number after minus sign in JSON at position 6"},
		{`{"a":1.5e`, "Exponent part is missing a number in JSON at position 9"},
		{"[1e5", "Expected ',' or ']' after array element in JSON at position 4"},
		{`{"a":"x`, "Unterminated string in JSON at position 7"},
		{`{"a\u`, "Bad Unicode escape in JSON at position 5"},
		{"tru", "Unexpected end of JSON input"},
		{"nul", "Unexpected end of JSON input"},
		{`{"a":t`, "Unexpected end of JSON input"},
		{`["x`, "Unterminated string in JSON at position 3"},
		{`{"a":[`, "Unexpected end of JSON input"},
		{"[[", "Unexpected end of JSON input"},
		{"[{", "Expected property name or '}' in JSON at position 2"},
		{`[{"a":1},`, "Unexpected end of JSON input"},
		{`{"a":[1`, "Expected ',' or ']' after array element in JSON at position 7"},
		{`{"a":{"b":1`, "Expected ',' or '}' after property value in JSON at position 11"},
		{`[{"a":1}`, "Expected ',' or ']' after array element in JSON at position 8"},
		{`{"é":1`, "Expected ',' or '}' after property value in JSON at position 6"},
		{`["é"`, "Expected ',' or ']' after array element in JSON at position 4"},
		{"[0", "Expected ',' or ']' after array element in JSON at position 2"},
		{`{"a":{}`, "Expected ',' or '}' after property value in JSON at position 7"},
		{`{"hourly": `, "Unexpected end of JSON input"},
		{`{"a":1}x`, "Unexpected non-whitespace character after JSON at position 7"},
		{"0", ""},
		{"null", ""},
		{`{"hourly":{"time":"x"}}`, ""},
	} {
		_, err := weatherJSONParse([]byte(c.text))
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("JSON.parse(%q): %q, want %q", c.text, got, c.want)
		}
	}
}

// A clock more than a day behind the newest stored hour records the fetch
// and the error, requests nothing and writes no hour.
func TestWeatherProviderClockBehindWritesNoHours(t *testing.T) {
	db := weatherTestDB(t, t.TempDir(), []string{weatherTestUser,
		"INSERT INTO irrigation_zones(id,name,user_id,latitude,longitude,weather_source) VALUES(1,'zone 1',1,46.0,8.0,'open_meteo')",
		"INSERT INTO weather_locations(location_key,provider,latitude,longitude,timezone) VALUES('open_meteo:46.00:8.00','open_meteo',46,8,'UTC')",
		"INSERT INTO weather_provider_hours(location_key,hour_start,air_temperature_c,fetched_at) VALUES('open_meteo:46.00:8.00','2026-07-20T00:00:00Z',9.5,'2026-07-20T00:30:00.000Z')"})
	defer db.Close()
	b := &backend{db: db}
	fetch := func(context.Context, string) ([]byte, error) {
		t.Error("fetched with the clock behind the store")
		return nil, errors.New("unexpected fetch")
	}
	var said []string
	summary, err := b.runWeatherTick(context.Background(), time.Date(2026, 7, 15, 10, 20, 0, 0, time.UTC), "", fetch, func(m string) { said = append(said, m) })
	if err != nil {
		t.Fatal(err)
	}
	const message = "clock behind the store: newest hour 2026-07-20T00:00:00Z is after 2026-07-15T10:00:00Z"
	if summary != (weatherTickSummary{Zones: 1, Locations: 1, Failed: 1}) || !slices.Equal(said, []string{"open_meteo:46.00:8.00: " + message}) {
		t.Fatalf("summary %+v, warnings %q", summary, said)
	}
	rows, err := queryValues(context.Background(), db, "SELECT last_fetch_at, last_success_at, last_error, (SELECT COUNT(*) FROM weather_provider_hours) AS hours FROM weather_locations")
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	if got, want := weatherStringify(t, rows[0]), `{"last_fetch_at":"2026-07-15T10:20:00.000Z","last_success_at":null,"last_error":"`+message+`","hours":1}`; got != want {
		t.Fatalf("location %s, want %s", got, want)
	}
}

// weatherGet's errors carry the module's texts (httpDeps, index.js:437-474)
// for a status, a cut body, an idle stall before the headers and in the body,
// and the overall deadline. The durations are scaled down; the texts take
// them as given.
func TestWeatherGetModuleErrorTexts(t *testing.T) {
	pool, leaf := weatherTestCA(t)
	release := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hold := func() {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}
		switch r.URL.Path {
		case "/ok":
			io.WriteString(w, "fine")
		case "/status":
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "busy")
		case "/aborted":
			w.Header().Set("Content-Length", "20")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		case "/idle-headers":
			hold()
		case "/idle-body":
			w.Header().Set("Content-Length", "20")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			hold()
		case "/trickle":
			for {
				io.WriteString(w, "x")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-release:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	server.StartTLS()
	defer server.Close()
	defer close(release)
	root := t.TempDir()
	guard := installWeatherGuard("go test binary", root, strings.TrimPrefix(server.URL, "https://"), time.Now)
	transport := newWeatherTransport(pool, guard.dial)
	// Give each request its own connection so the guard counts exactly six dials.
	transport.DisableKeepAlives = true
	rt := &weatherRoundTripper{transport: transport, guard: guard}
	for _, c := range []struct {
		path           string
		idle, deadline time.Duration
		want           string
	}{
		{"/ok", time.Second, 5 * time.Second, ""},
		{"/status", time.Second, 5 * time.Second, "HTTP 503 from %s"},
		{"/aborted", time.Second, 5 * time.Second, "response aborted: %s"},
		{"/idle-headers", 200 * time.Millisecond, 5 * time.Second, "timeout after 200 ms: %s"},
		{"/idle-body", 200 * time.Millisecond, 5 * time.Second, "timeout after 200 ms: %s"},
		{"/trickle", 200 * time.Millisecond, 600 * time.Millisecond, "deadline after 600 ms: %s"},
	} {
		url := "https://api.open-meteo.com" + c.path
		started := time.Now()
		body, err := weatherGet(context.Background(), rt, url, c.idle, c.deadline)
		elapsed := time.Since(started)
		if c.want == "" {
			if err != nil || string(body) != "fine" {
				t.Fatalf("%s: %q %v", c.path, body, err)
			}
			continue
		}
		if want := fmt.Sprintf(c.want, url); err == nil || err.Error() != want {
			t.Fatalf("%s: error %v, want %q", c.path, err, want)
		}
		t.Logf("%s: %v after %v", c.path, err, elapsed.Round(time.Millisecond))
	}
	transport.CloseIdleConnections()
	guard.close()
	if counts := checkWeatherGuardLog(t, readWeatherGuardLog(t, root)); counts != (weatherGuardCounts{Attempts: 6, Mapped: 6, Connected: 6}) {
		t.Fatalf("guard totals %+v", counts)
	}
}

// ---- module differential ----

type weatherScenarioResponse struct {
	Status   int     `json:"status"`
	Text     *string `json:"text"`
	Latin1   *string `json:"latin1"`
	Truncate bool    `json:"truncate"`
}

// body is text as UTF-8 or latin1 one byte per character, as the oracle
// sends it.
func (r weatherScenarioResponse) body() ([]byte, error) {
	if r.Latin1 != nil {
		out := make([]byte, 0, len(*r.Latin1))
		for _, c := range *r.Latin1 {
			if c > 0xff {
				return nil, fmt.Errorf("latin1 body with %U", c)
			}
			out = append(out, byte(c))
		}
		return out, nil
	}
	if r.Text != nil {
		return []byte(*r.Text), nil
	}
	return nil, nil
}

type weatherScenario struct {
	Name              string                               `json:"name"`
	DeploymentDefault string                               `json:"deploymentDefault"`
	SQL               []string                             `json:"sql"`
	Ticks             []string                             `json:"ticks"`
	Responses         map[string][]weatherScenarioResponse `json:"responses"`
}

// weatherRecorder is the oracle's recorder: each path answers from its list
// in order, then 404; every answer closes the connection.
type weatherRecorder struct {
	t        *testing.T
	target   string
	mu       sync.Mutex
	queues   map[string][]weatherScenarioResponse
	requests []jsvalue.Value
}

func newWeatherRecorder(t *testing.T, responses map[string][]weatherScenarioResponse, leaf tls.Certificate) *weatherRecorder {
	r := &weatherRecorder{t: t, queues: map[string][]weatherScenarioResponse{}}
	for path, list := range responses {
		r.queues[path] = slices.Clone(list)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(r.serve))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	server.StartTLS()
	t.Cleanup(server.Close)
	r.target = strings.TrimPrefix(server.URL, "https://")
	return r
}

func (r *weatherRecorder) serve(w http.ResponseWriter, req *http.Request) {
	p := jsvalue.Property
	ua := jsvalue.Nil()
	if values, ok := req.Header["User-Agent"]; ok && len(values) > 0 {
		ua = jsvalue.Str(values[0])
	}
	notFound := "no synthetic response"
	response := weatherScenarioResponse{Status: http.StatusNotFound, Text: &notFound}
	r.mu.Lock()
	r.requests = append(r.requests, jsvalue.Obj(p("method", jsvalue.Str(req.Method)), p("host", jsvalue.Str(req.Host)),
		p("url", jsvalue.Str(req.RequestURI)), p("ua", ua)))
	if queue := r.queues[req.URL.Path]; len(queue) > 0 {
		response, r.queues[req.URL.Path] = queue[0], queue[1:]
	}
	r.mu.Unlock()
	data, err := response.body()
	if err != nil {
		r.t.Error(err)
		return
	}
	extra := 0
	if response.Truncate {
		extra = 10
	}
	header := w.Header()
	header.Set("Content-Type", "text/plain")
	header.Set("Connection", "close")
	header.Set("Content-Length", strconv.Itoa(len(data)+extra))
	w.WriteHeader(response.Status)
	w.Write(data)
	if response.Truncate {
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			r.t.Error(err)
			return
		}
		conn.Close()
	}
}

func (r *weatherRecorder) take() []jsvalue.Value {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.requests
	r.requests = nil
	return out
}

func (r *weatherRecorder) unused() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for path, list := range r.queues {
		if len(list) > 0 {
			out = append(out, fmt.Sprintf("%s x%d", path, len(list)))
		}
	}
	slices.Sort(out)
	return out
}

// weatherDumpSQL is the oracle's DUMP, in its order.
var weatherDumpSQL = []struct{ table, sql string }{
	{"weather_locations", "SELECT location_key, provider, latitude, typeof(latitude) AS latitude_type, longitude, typeof(longitude) AS longitude_type, timezone, " +
		"station_id, station_name, station_distance_km, typeof(station_distance_km) AS station_distance_km_type, station_resolved_at, " +
		"last_fetch_at, last_success_at, last_error FROM weather_locations ORDER BY location_key"},
	{"weather_provider_hours", "SELECT location_key, hour_start, air_temperature_c, typeof(air_temperature_c) AS air_temperature_c_type, " +
		"relative_humidity_pct, typeof(relative_humidity_pct) AS relative_humidity_pct_type, rain_mm, typeof(rain_mm) AS rain_mm_type, " +
		"wind_speed_mps, typeof(wind_speed_mps) AS wind_speed_mps_type, global_radiation_wm2, typeof(global_radiation_wm2) AS global_radiation_wm2_type, " +
		"et0_mm, typeof(et0_mm) AS et0_mm_type, fetched_at, station_id FROM weather_provider_hours ORDER BY location_key, hour_start"},
}

func weatherDump(t *testing.T, db *farmDB) jsvalue.Value {
	t.Helper()
	tables, err := queryValues(context.Background(), db, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, row := range tables {
		present[row.Get("name").ToString()] = true
	}
	var fields []jsvalue.Field
	for _, dump := range weatherDumpSQL {
		value := jsvalue.Nil()
		if present[dump.table] {
			rows, err := queryValues(context.Background(), db, dump.sql)
			if err != nil {
				t.Fatal(err)
			}
			value = jsvalue.Arr(rows...)
		}
		fields = append(fields, jsvalue.Property(dump.table, value))
	}
	return jsvalue.Obj(fields...)
}

func weatherGitBlob(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// weatherFirstDifference shows where two renderings part.
func weatherFirstDifference(got, want string) string {
	i := 0
	for i < len(got) && i < len(want) && got[i] == want[i] {
		i++
	}
	from := max(0, i-160)
	return fmt.Sprintf("at byte %d\n got: ...%s\nwant: ...%s", i, got[from:min(len(got), i+240)], want[from:min(len(want), i+240)])
}

// Every scenario runs on a fresh backend (fresh module state) and seed copy,
// through the guard to the recorder, with the production timeouts. Each tick
// renders as the oracle renders it: summary or thrown message, warnings, the
// requests the recorder saw, and both tables.
func TestWeatherProviderModuleDifferential(t *testing.T) {
	scenariosBytes, err := os.ReadFile("testdata/weather-provider/scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	goldenBytes, err := os.ReadFile("testdata/weather-provider/golden.json")
	if err != nil {
		t.Fatalf("golden missing (%v): generate it with edge/harness/weather-provider-differential.js", err)
	}
	golden, err := jsvalue.Parse(goldenBytes)
	if err != nil {
		t.Fatal(err)
	}
	module, err := os.ReadFile(filepath.Join(testNodeREDModules, "osi-weather-provider/index.js"))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile("../../../../database/farming.db")
	if err != nil {
		t.Fatal(err)
	}
	if blob := weatherGitBlob(module); blob != weatherModuleBlob || golden.Get("module").Get("blob").ToString() != weatherModuleBlob {
		t.Fatalf("module blob %s, golden %s, want %s", blob, golden.Get("module").Get("blob").ToString(), weatherModuleBlob)
	}
	if golden.Get("node").ToString() != "v20.18.3" || golden.Get("scenariosSha256").ToString() != sha256Hex(scenariosBytes) ||
		golden.Get("seedSha256").ToString() != sha256Hex(seed) {
		t.Fatalf("golden is not for these inputs: node %s, scenarios %s (now %s), seed %s (now %s)", golden.Get("node").ToString(),
			golden.Get("scenariosSha256").ToString(), sha256Hex(scenariosBytes), golden.Get("seedSha256").ToString(), sha256Hex(seed))
	}
	var file struct {
		Scenarios []weatherScenario `json:"scenarios"`
	}
	if err := json.Unmarshal(scenariosBytes, &file); err != nil {
		t.Fatal(err)
	}
	want := golden.Get("scenarios").List
	if len(want) != len(file.Scenarios) || len(want) == 0 {
		t.Fatalf("golden has %d scenarios, scenarios.json %d", len(want), len(file.Scenarios))
	}
	pool, leaf := weatherTestCA(t)
	for i, scenario := range file.Scenarios {
		t.Run(scenario.Name, func(t *testing.T) { runWeatherScenario(t, scenario, want[i], pool, leaf) })
	}
}

func runWeatherScenario(t *testing.T, scenario weatherScenario, want jsvalue.Value, pool *x509.CertPool, leaf tls.Certificate) {
	p := jsvalue.Property
	if want.Get("name").ToString() != scenario.Name {
		t.Fatalf("golden scenario %q, want %q", want.Get("name").ToString(), scenario.Name)
	}
	wantTicks := want.Get("ticks").List
	if len(wantTicks) != len(scenario.Ticks) {
		t.Fatalf("golden has %d ticks, scenario %d", len(wantTicks), len(scenario.Ticks))
	}
	root := t.TempDir()
	db := weatherTestDB(t, root, scenario.SQL)
	defer db.Close()
	recorder := newWeatherRecorder(t, scenario.Responses, leaf)
	guard := installWeatherGuard("go test binary", root, recorder.target, time.Now)
	transport := newWeatherTransport(pool, guard.dial)
	rt := &weatherRoundTripper{transport: transport, guard: guard}
	b := &backend{db: db, weatherHTTP: rt, weatherGuard: guard}
	fetch := func(ctx context.Context, url string) ([]byte, error) {
		return weatherGet(ctx, rt, url, weatherIdleTimeout, weatherDeadline)
	}
	requests := 0
	for i, tick := range scenario.Ticks {
		now, ok := jsdate.Parse(tick, nil)
		if !ok || jsdate.ISOString(now) != tick {
			t.Fatalf("tick %q is not an ISO instant", tick)
		}
		recorder.take()
		var warnings []jsvalue.Value
		summary, err := b.runWeatherTick(context.Background(), now, scenario.DeploymentDefault, fetch, func(message string) {
			warnings = append(warnings, jsvalue.Str(message))
		})
		summaryValue, thrown := jsvalue.Nil(), jsvalue.Nil()
		if err != nil {
			thrown = jsvalue.Str(weatherErrorMessage(err))
		} else {
			fields := []jsvalue.Field{p("zones", jsvalue.Num(float64(summary.Zones))), p("locations", jsvalue.Num(float64(summary.Locations))),
				p("stored", jsvalue.Num(float64(summary.Stored))), p("failed", jsvalue.Num(float64(summary.Failed)))}
			if summary.Error != "" {
				fields = append(fields, p("error", jsvalue.Str(summary.Error)))
			}
			summaryValue = jsvalue.Obj(fields...)
		}
		seen := recorder.take()
		requests += len(seen)
		got := weatherStringify(t, jsvalue.Obj(p("now", jsvalue.Str(tick)), p("summary", summaryValue), p("thrown", thrown),
			p("warnings", jsvalue.Arr(warnings...)), p("requests", jsvalue.Arr(seen...)), p("tables", weatherDump(t, db))))
		if expected := weatherStringify(t, wantTicks[i]); got != expected {
			t.Fatalf("tick %d (%s) differs from the module %s", i, tick, weatherFirstDifference(got, expected))
		}
		t.Logf("tick %s: same as the module (%d requests, %d warnings, %d bytes)", tick, len(seen), len(warnings), len(got))
	}
	if unused := recorder.unused(); len(unused) != 0 {
		t.Fatalf("responses never served: %v", unused)
	}
	transport.CloseIdleConnections()
	guard.close()
	counts := checkWeatherGuardLog(t, readWeatherGuardLog(t, root))
	if n := uint64(requests); counts != (weatherGuardCounts{Attempts: n, Mapped: n, Connected: n}) {
		t.Fatalf("guard totals %+v for %d requests", counts, requests)
	}
	t.Logf("guard totals %+v", counts)
}
