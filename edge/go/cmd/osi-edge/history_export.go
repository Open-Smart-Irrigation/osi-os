package main

// The two history CSV exports of 86d3e16c, read only:
//
//	GET /api/history/zones/:zoneId/export.csv          History API Router, buildZoneExportCsv
//	GET /api/history/export.csv?scope=allZones         handlePortableHistoryRequest
//
// Both build the same tidy rows. They differ in their authentication and
// account checks, the default granularity, the future-day rule over several
// zones, and the busy slot and refusal code that only the all-zones route has.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/csv"
	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerWithCatch("GET", "/api/history/zones/:zoneId/export.csv", (*backend).exportZoneHistory, historyRouterCatch)
	registerWithCatch("GET", "/api/history/export.csv", (*backend).exportAllZonesHistory, historyRouterCatch)
}

// exportLimits' ceilings. Input rows and cells bound what one source read
// holds; work rows and cells bound what the whole request reads.
const (
	historyExportMaxRows    = 200000
	historyExportMaxBytes   = 8 * 1024 * 1024
	historyExportInputRows  = 30000
	historyExportInputCells = 200000
	historyExportWorkRows   = 5000000
	historyExportWorkCells  = 40000000
)

var historyExportColumns = []string{"timestamp", "site", "zone", "series_label", "card_type", "source_key",
	"channel_key", "depth_cm", "array_id", "unit", "value"}

var historyExportHeader = "\uFEFF" + strings.Join(historyExportColumns, ",") + "\n"

var (
	historyExportZonePath = regexp.MustCompile(`^/api/history/zones/[^/]+/export\.csv$`)
	historyExportDateText = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	historyExportUnsafe   = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// historyExportInFlight is withHistoryExportSlot: one all-zones export at a time.
var historyExportInFlight atomic.Bool

// historyExportFailure is a thrown error with a status and, for a refusal, the
// advice and reason code.
type historyExportFailure struct {
	status                         int
	text, detail, suggestion, code string
}

func (f *historyExportFailure) Error() string { return f.text }

func historyExportRefusal(code, text string) error {
	return &historyExportFailure{status: 413, text: text, code: code,
		suggestion: "choose a shorter range, a coarser granularity, or fewer channels"}
}

func historyExportBadRequest(text string) error {
	return &historyExportFailure{status: 400, text: text}
}

func historyExportTooManyRows() error {
	return historyExportRefusal("EXPORT_TOO_LARGE", "export exceeds "+strconv.Itoa(historyExportMaxRows)+" rows")
}

func historyExportInputRefusal(text string) error {
	return historyExportRefusal("EXPORT_INPUT_TOO_LARGE", text)
}

// writeHistoryExportError is each route's catch. Only the all-zones route
// reports the reason code.
func writeHistoryExportError(w http.ResponseWriter, err error, withCode bool) {
	var failure *historyExportFailure
	if !errors.As(err, &failure) {
		failure = &historyExportFailure{status: 500, text: zoneDBMessage(err)}
	}
	fields := []jsvalue.Field{jsvalue.Property("error", jsvalue.Str(failure.text))}
	if failure.detail != "" {
		fields = append(fields, jsvalue.Property("detail", jsvalue.Str(failure.detail)))
	}
	if failure.suggestion != "" {
		fields = append(fields, jsvalue.Property("suggestion", jsvalue.Str(failure.suggestion)))
	}
	if withCode && failure.code != "" {
		fields = append(fields, jsvalue.Property("code", jsvalue.Str(failure.code)))
	}
	if failure.code == "EXPORT_BUSY" {
		w.Header().Set("Retry-After", "30")
	}
	respond(w, failure.status, fields...)
}

// historyExportFilenamePart is safeFilenamePart.
func historyExportFilenamePart(value, fallback string) string {
	text := strings.Trim(historyExportUnsafe.ReplaceAllString(jsvalue.Trim(value), "-"), "-")
	if text == "" {
		return fallback
	}
	return text
}

func writeHistoryExport(w http.ResponseWriter, filename, fallback, body string) {
	headers := w.Header()
	headers.Set("Access-Control-Allow-Origin", "*")
	headers.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	headers.Set("Access-Control-Allow-Headers", "Content-Type,Authorization")
	headers.Set("Content-Disposition", `attachment; filename="`+historyExportFilenamePart(filename, fallback)+`"`)
	sendText(w, 200, "text/csv", body)
}

// historyExportQuery is the request's query after each route's defaults.
type historyExportQuery struct {
	granularity, from, to, channels, site string
	now                                   time.Time
}

// readHistoryExportQuery coerces granularity, from, to and channels in the
// reference's order. Each route has its own granularity default.
func readHistoryExportQuery(query jsvalue.Value, granularity string) (q historyExportQuery, err error) {
	texts := make([]string, 4)
	for i, keys := range [][]string{{"granularity"}, {"from"}, {"to", "from"}, {"channels"}} {
		if texts[i], _, err = historyQueryText(query, keys...); err != nil {
			return q, err
		}
	}
	q.granularity = jsvalue.Lower(jsvalue.Trim(cmp.Or(texts[0], granularity)))
	q.granularity = cmp.Or(q.granularity, granularity)
	q.from, q.to, q.channels = jsvalue.Trim(texts[1]), jsvalue.Trim(texts[2]), jsvalue.Trim(texts[3])
	q.site = historyExportSite()
	q.now = time.Now()
	return q, nil
}

// historyExportSite is the gateway named in the rows.
func historyExportSite() string {
	return cmp.Or(upperTrim(cmp.Or(os.Getenv("DEVICE_EUI"), os.Getenv("GATEWAY_DEVICE_EUI"))), "UNKNOWN")
}

func historyExportGranularity(text string) error {
	if text != "raw" && text != "hourly" && text != "daily" {
		return historyExportBadRequest("granularity must be raw, hourly, or daily")
	}
	return nil
}

// historyExportDate is normalizeExportDate.
func historyExportDate(value, name string) (string, error) {
	date := jsvalue.Trim(value)
	if _, err := time.Parse("2006-01-02", date); err != nil || !historyExportDateText.MatchString(date) {
		return "", historyExportBadRequest(name + " must be YYYY-MM-DD")
	}
	return date, nil
}

// historyExportDates validates from and to, which defaults to from.
func historyExportDates(q historyExportQuery) (from, to string, err error) {
	if from, err = historyExportDate(q.from, "from"); err != nil {
		return "", "", err
	}
	if to, err = historyExportDate(cmp.Or(q.to, q.from), "to"); err != nil {
		return "", "", err
	}
	if from > to {
		return "", "", historyExportBadRequest("from must be before or equal to to")
	}
	return from, to, nil
}

// historyExportRange is assertExportRangeAllowed. Both dates are validated.
func historyExportRange(from, to, granularity string) error {
	start, _ := time.Parse("2006-01-02", from)
	end, _ := time.Parse("2006-01-02", to)
	days := (end.Unix()-start.Unix())/86400 + 1
	limit, suggestion := int64(3660), "choose a shorter range (at most 3660 days)"
	switch granularity {
	case "raw":
		limit, suggestion = 92, "choose a coarser granularity"
	case "hourly":
		limit, suggestion = 730, "choose a coarser granularity"
	}
	if days > limit {
		return &historyExportFailure{status: 413, text: "range too large for this granularity",
			suggestion: suggestion, code: "RANGE_TOO_LARGE"}
	}
	return nil
}

type historyExportChannel struct {
	id, unit, label string
	// fields are the device_data columns read, the first with a value winning.
	fields []string
}

func (c historyExportChannel) swt() bool { return c.unit == "kPa" && strings.HasPrefix(c.id, "swt_") }

// historyExportChannels is channelsForCard. Only these column names reach SQL.
var historyExportChannels = func() map[string][]historyExportChannel {
	channel := func(id, unit, label string, fallbacks ...string) historyExportChannel {
		return historyExportChannel{id, unit, label, append([]string{id}, fallbacks...)}
	}
	soil := []historyExportChannel{
		channel("swt_1", "kPa", "Soil tension (S1)", "swt_wm1"),
		channel("swt_2", "kPa", "Soil tension (S2)", "swt_wm2"),
		channel("swt_3", "kPa", "Soil tension (S3)"),
	}
	for _, family := range []struct {
		prefix, unit, label string
		count               int
	}{
		{"vwc_", "%", "VWC ", 10}, {"soil_vic_", "", "VIC ", 10},
		{"soil_temp_", "°C", "Soil temp ", 8}, {"soil_ec_", "µS/cm", "Soil EC ", 8},
	} {
		for i := 1; i <= family.count; i++ {
			soil = append(soil, channel(family.prefix+strconv.Itoa(i), family.unit, family.label+strconv.Itoa(i)))
		}
	}
	return map[string][]historyExportChannel{
		"soil": soil,
		"environment": {
			channel("ambient_temperature", "°C", "Ambient temperature"),
			channel("relative_humidity", "%", "Relative humidity"),
			channel("ext_temperature_c", "°C", "External temperature"),
			channel("light_lux", "lux", "Light"),
			channel("rain_mm_per_hour", "mm/h", "Rain rate"),
			channel("rain_mm_per_10min", "mm/10min", "Rain (10 min)"),
			channel("rain_mm_today", "mm", "Rain today"),
			channel("rain_mm_delta", "mm", "Rainfall amount"),
			channel("wind_speed_mps", "m/s", "Wind speed"),
			channel("wind_gust_mps", "m/s", "Wind gust"),
			channel("barometric_pressure_hpa", "hPa", "Pressure"),
			channel("uv_index", "", "UV index"),
			channel("rain_tips_delta", "count", "Rain tips delta"),
		},
		"dendro": {
			channel("dendro_stem_change_um", "µm", "Stem change"),
			channel("dendro_position_mm", "mm", "Position"),
			channel("dendro_position_raw_mm", "mm", "Position (raw)"),
			channel("dendro_delta_mm", "mm", "Delta"),
			channel("dendro_ratio", "", "Ratio"),
			channel("adc_ch0v", "V", "ADC ch0"),
			channel("adc_ch1v", "V", "ADC ch1"),
		},
	}
}()

var historyExportAliases = map[string]string{
	"swt_wm1": "swt_1", "swt_wm2": "swt_2", "temperature": "ambient_temperature",
	"humidity": "relative_humidity", "light": "light_lux",
}

// historyExportValidKeys also names channels no card lists; asking for one of
// those filters everything out.
var historyExportValidKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, channels := range historyExportChannels {
		for _, channel := range channels {
			keys[channel.id] = true
		}
	}
	for _, key := range []string{"vwc", "rain_count_cumulative", "rain_gauge_cumulative_mm", "flow_liters_per_min",
		"flow_liters_per_10min", "flow_liters_today", "flow_liters_delta", "flow_count_cumulative",
		"flow_pulses_delta", "wind_direction_deg", "pipe_pressure_kpa", "global_radiation_wm2", "et0_mm", "etc_mm"} {
		keys[key] = true
	}
	return keys
}()

// historyExportFilter is normalizeExportChannels; nil asks for every channel.
func historyExportFilter(text string) (map[string]bool, error) {
	var requested map[string]bool
	for _, part := range strings.Split(text, ",") {
		key := jsvalue.Lower(jsvalue.Trim(part))
		if key == "" {
			continue
		}
		if alias := historyExportAliases[key]; alias != "" {
			key = alias
		} else if !historyExportValidKeys[key] {
			return nil, historyExportBadRequest("unknown channel: " + key)
		}
		if requested == nil {
			requested = map[string]bool{}
		}
		requested[key] = true
	}
	return requested, nil
}

// historyExportSource is one device of a card. channels are what the request
// may emit for it; listed says its type's family chose them, which also allows
// blank daily rows.
type historyExportSource struct {
	device    analysisChannelsRow
	eui, name string
	channels  []historyExportChannel
	listed    bool
}

type historyExportCard struct {
	kind    string
	sources []historyExportSource
}

type historyExportZone struct {
	name, timezone, site string
	// start and end are the instants of the range in Unix milliseconds.
	start, end int64
	windows    [][2]int64
	cards      []historyExportCard
	carry      *historyExportCarry
}

// historyExportDayStart is zoneDateStartIso: the first instant of the date in
// the zone, or of the next day when the zone skipped it.
func historyExportDayStart(date string, loc *time.Location) int64 {
	day, _ := time.Parse("2006-01-02", date)
	return zoneEnvDayStart(day, loc).UnixMilli()
}

// historyExportCardSources is channelsForCard and exportChannelsForDevice for
// each device of the card. The card itself is skipped when the request names
// none of the channels its devices allow.
func historyExportCardSources(card historyCard, requested map[string]bool) (historyExportCard, bool) {
	swt3 := func(device analysisChannelsRow) bool {
		return upperTrim(device["type_id"].orString("")) != "DRAGINO_LSN50" || device.flag("chameleon_enabled", "chameleon_enabled")
	}
	wanted := func(id string) bool { return requested == nil || requested[id] }
	devices := slices.Clone(card.sources)
	slices.SortStableFunc(devices, func(a, b analysisChannelsRow) int { return strings.Compare(a.eui(), b.eui()) })
	out := historyExportCard{kind: card.kind}
	anySWT3 := slices.ContainsFunc(devices, swt3)
	if !slices.ContainsFunc(historyExportChannels[card.kind], func(channel historyExportChannel) bool {
		return wanted(channel.id) && (channel.id != "swt_3" || anySWT3)
	}) {
		return out, false
	}
	for index, device := range devices {
		deviceType := upperTrim(device["type_id"].orString(""))
		var family []string
		listed := false
		if deviceType != "" {
			for _, entry := range device.describeAnalysisChannels().families {
				if entry.Card == card.kind {
					family, listed = entry.Keys, true
					break
				}
			}
		}
		source := historyExportSource{device: device, eui: device.eui(), name: device.deviceName(index), listed: listed}
		for _, channel := range historyExportChannels[card.kind] {
			if !wanted(channel.id) ||
				channel.id == "rain_tips_delta" && deviceType != "AQUASCOPE_LORAIN" ||
				channel.id == "swt_3" && !swt3(device) ||
				listed && !slices.Contains(family, channel.id) {
				continue
			}
			source.channels = append(source.channels, channel)
		}
		out.sources = append(out.sources, source)
	}
	return out, true
}

// historyExportScope is resolveZoneExportScope. Scoped access off passes the
// caller's owner slice so only its own devices are exported (#438); scoped
// access on and the daily archive pass nil so every live device in the zone
// is included.
func (b *backend) historyExportScope(ctx context.Context, zoneID float64, owner []any, q historyExportQuery, allowFuture bool) (*historyExportZone, error) {
	if !(zoneID > 0) || zoneID != math.Trunc(zoneID) {
		return nil, historyExportBadRequest("zoneId is required")
	}
	zones, err := analysisChannelsRows(ctx, b.db, "SELECT id, name, zone_uuid, timezone FROM irrigation_zones WHERE id = ? AND deleted_at IS NULL", zoneID)
	if err != nil {
		return nil, err
	}
	if len(zones) == 0 {
		return nil, &historyExportFailure{status: 404, text: "zone not found"}
	}
	row := zones[0]
	zone := &historyExportZone{site: q.site, timezone: historyZoneName(row["timezone"].orString(""))}
	for _, key := range []string{"name", "zone_uuid", "id"} {
		if zone.name = row[key].jsString(); row[key].truthy() {
			break
		}
	}
	from, to, err := historyExportDates(q)
	if err != nil {
		return nil, err
	}
	loc := jstimezone.Location(zone.timezone)
	if today := q.now.In(loc).Format("2006-01-02"); !allowFuture && (from > today || to > today) {
		return nil, historyExportBadRequest("date range cannot include future days")
	}
	lastDay := zoneEnvAddDays(to, 1)
	zone.start, zone.end = historyExportDayStart(from, loc), historyExportDayStart(lastDay, loc)
	args := append([]any{zoneID}, owner...)
	devices, err := analysisChannelsDevices(ctx, b.db, " AND d.irrigation_zone_id = ?"+rainOwnerSQL("d", owner), args...)
	if err != nil {
		return nil, err
	}
	requested, err := historyExportFilter(q.channels)
	if err != nil {
		return nil, err
	}
	if err := historyExportGranularity(q.granularity); err != nil {
		return nil, err
	}
	for _, card := range historyZoneCards(jsvalue.Trim(row["zone_uuid"].orString("")), devices) {
		if card.kind == "irrigation" {
			continue
		}
		if exported, ok := historyExportCardSources(card, requested); ok {
			zone.cards = append(zone.cards, exported)
		}
	}
	// exportMonthWindows: the range cut at local calendar months.
	for day, start := from, zone.start; day < lastDay; {
		at, _ := time.Parse("2006-01-02", day)
		next := time.Date(at.Year(), at.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		end := zone.end
		if next < lastDay {
			end = historyExportDayStart(next, loc)
		} else {
			next = lastDay
		}
		if start < end {
			zone.windows = append(zone.windows, [2]int64{start, end})
		}
		day, start = next, end
	}
	return zone, nil
}

// historyExportBudget is createBudget's counters.
type historyExportBudget struct {
	rows, bytes                                int
	inputRows, inputCells, workRows, workCells int
	// unlimited lifts the output ceilings, for the nightly files.
	unlimited bool
}

func newHistoryExportBudget() *historyExportBudget {
	return &historyExportBudget{bytes: len(historyExportHeader), inputRows: historyExportInputRows,
		inputCells: historyExportInputCells, workRows: historyExportWorkRows, workCells: historyExportWorkCells}
}

// newHistoryFileBudget is the nightly writer's: no request budget. The bounds
// stay inside a 32-bit int.
func newHistoryFileBudget() *historyExportBudget {
	const all = math.MaxInt32 / 2
	return &historyExportBudget{inputRows: all, inputCells: all, workRows: all, workCells: all, unlimited: true}
}

// historyExportLine is one rendered row with the keys it sorts by.
type historyExportLine struct{ at, card, source, channel, text string }

// reserve is reserveOutput: a whole expansion, pF row included, or nothing.
func (budget *historyExportBudget) reserve(lines []historyExportLine) error {
	if budget.unlimited {
		return nil
	}
	if budget.rows+len(lines) > historyExportMaxRows {
		return historyExportTooManyRows()
	}
	size := 0
	for _, line := range lines {
		size += len(line.text)
		if budget.bytes+size > historyExportMaxBytes {
			return historyExportRefusal("EXPORT_BYTES_TOO_LARGE", "export exceeds the CSV byte budget")
		}
	}
	budget.rows += len(lines)
	budget.bytes += size
	return nil
}

// historyExportPreflight is assertExportBucketBudget: the cells a bucketed
// export could emit for family-listed channels, blanks and pF rows included.
func historyExportPreflight(zone *historyExportZone, granularity string, remaining int) (int, error) {
	if granularity == "raw" {
		return 0, nil
	}
	buckets := 0
	for _, window := range zone.windows {
		if granularity == "daily" {
			buckets += len(historyBuckets("daily", zone.timezone, window[0], window[1], math.MaxInt))
		} else {
			buckets += int((window[1] - window[0] + 3600000 - 1) / 3600000)
		}
	}
	cells := 0
	for _, card := range zone.cards {
		for _, source := range card.sources {
			if !source.listed {
				continue
			}
			for _, channel := range source.channels {
				cells += buckets
				if channel.swt() {
					cells += buckets
				}
				if cells > remaining {
					return 0, historyExportTooManyRows()
				}
			}
		}
	}
	return cells, nil
}

func historyExportFields(channels []historyExportChannel) []string {
	var fields []string
	for _, channel := range channels {
		for _, field := range channel.fields {
			if !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
	}
	return fields
}

// historyExportPresence is resolveExportFieldPresence: a device without a
// family keeps only the channels it stored a value for in the range.
func (b *backend) historyExportPresence(ctx context.Context, zone *historyExportZone, budget *historyExportBudget) error {
	for _, card := range zone.cards {
		for i := range card.sources {
			source := &card.sources[i]
			if source.eui == "" || source.listed {
				continue
			}
			fields := historyExportFields(source.channels)
			present := map[string]bool{}
			if len(fields) > 0 && zone.start < zone.end {
				remaining := min(budget.workRows, budget.workCells/len(fields))
				if remaining < 0 {
					return historyExportInputRefusal("export exceeds the input work budget")
				}
				_, bounds := rainRangeSQL("recorded_at", time.UnixMilli(zone.start).UTC(), time.UnixMilli(zone.end).UTC(), false)
				columns := strings.Join(fields, ", ")
				query := "SELECT COUNT(*) AS candidate_rows"
				for _, field := range fields {
					query += ", MAX(in_range AND " + field + " IS NOT NULL) AS " + field
				}
				instant := "strftime('%Y-%m-%dT%H:%M:%fZ', recorded_at)"
				query += " FROM (SELECT (" + instant + " >= ? AND " + instant + " <= ?) AS in_range, " + columns +
					" FROM (SELECT recorded_at, " + columns +
					" FROM device_data WHERE deveui = ? AND recorded_at >= ? AND recorded_at < ? LIMIT " +
					strconv.Itoa(remaining+1) + "))"
				rows, err := queryValues(ctx, b.db, query, bounds[2], bounds[3], source.eui, bounds[0], bounds[1])
				if err != nil {
					return err
				}
				candidates := 0
				if len(rows) > 0 {
					candidates = int(rows[0].Get("candidate_rows").MustNumber())
					for _, field := range fields {
						present[field] = rows[0].Get(field).MustNumber() == 1
					}
				}
				if candidates > remaining {
					return historyExportInputRefusal("export exceeds the input work budget")
				}
				budget.workRows -= candidates
				budget.workCells -= candidates * len(fields)
			}
			source.channels = slices.DeleteFunc(source.channels, func(channel historyExportChannel) bool {
				return !slices.ContainsFunc(channel.fields, func(field string) bool { return present[field] })
			})
		}
	}
	return nil
}

// historyExportCarry keeps the margin rows of one source's window for its next.
type historyExportCarry struct {
	key, upper string
	next       int64
	rows       []jsvalue.Value
}

type historyExportSample struct {
	at  int64
	row jsvalue.Value
}

// historyExportRead is readExportRows: one source's rows in [start, end), in
// recorded_at text and id order.
func (b *backend) historyExportRead(ctx context.Context, zone *historyExportZone, budget *historyExportBudget, eui string, fields []string, start, end int64) ([]historyExportSample, error) {
	width := max(1, len(fields))
	key := eui + "|" + strings.Join(fields, ",")
	_, bounds := rainRangeSQL("recorded_at", time.UnixMilli(start).UTC(), time.UnixMilli(end).UTC(), false)
	lower, upper := bounds[0], bounds[1].(string)
	var carried []jsvalue.Value
	if carry := zone.carry; carry != nil && carry.key == key && carry.next == start {
		carried, lower = carry.rows, carry.upper
	}
	remaining := min(budget.inputRows-len(carried), budget.inputCells/width-len(carried),
		budget.workRows, budget.workCells/width)
	if remaining < 0 {
		return nil, historyExportInputRefusal("export exceeds the per-read memory budget")
	}
	rows, err := queryValues(ctx, b.db, "SELECT id, deveui, recorded_at, "+strings.Join(fields, ", ")+
		" FROM device_data WHERE deveui = ? AND recorded_at >= ? AND recorded_at < ? ORDER BY recorded_at ASC, id ASC LIMIT "+
		strconv.Itoa(remaining+1), eui, lower, upper)
	if err != nil {
		return nil, err
	}
	if len(rows) > remaining {
		return nil, historyExportInputRefusal("export exceeds the input work or per-read memory budget")
	}
	budget.workRows -= len(rows)
	budget.workCells -= len(rows) * width
	combined := append(slices.Clip(carried), rows...)
	zone.carry = nil
	if end < zone.end {
		margin := jsdate.ISOString(time.UnixMilli(end - 86400000).UTC())[:10]
		next := &historyExportCarry{key: key, upper: upper, next: end}
		for _, row := range combined {
			if row.Get("recorded_at").MustString() >= margin {
				next.rows = append(next.rows, row)
			}
		}
		zone.carry = next
	}
	var samples []historyExportSample
	for _, row := range combined {
		if at, ok := parseRecordedAtMs(row.Get("recorded_at")); ok {
			if ms := at.UnixMilli(); ms >= start && ms < end {
				samples = append(samples, historyExportSample{ms, row})
			}
		}
	}
	return samples, nil
}

// historyExportValue is channelValue.
func historyExportValue(row jsvalue.Value, channel historyExportChannel) (float64, bool) {
	for _, field := range channel.fields {
		if value, ok := sensorHistoryNumber(row.Get(field)); ok {
			return value, true
		}
	}
	return 0, false
}

// historyExportArrayIDs is resolveDeviceArrayIds: the array each device
// reported in the range. A failed read leaves the column empty.
func (b *backend) historyExportArrayIDs(ctx context.Context, card historyExportCard, start, end int64) map[string]jsvalue.Value {
	ids := map[string]jsvalue.Value{}
	var args []any
	seen := map[string]bool{}
	for _, source := range card.sources {
		if source.eui != "" && !seen[source.eui] {
			seen[source.eui] = true
			args = append(args, source.eui)
		}
	}
	if len(args) == 0 {
		return ids
	}
	query := "SELECT deveui, array_id, MAX(recorded_at) AS latest FROM chameleon_readings WHERE deveui IN (" +
		analysisChannelsPlaceholders(len(args)) + ") AND array_id IS NOT NULL AND recorded_at >= ? AND recorded_at < ? GROUP BY deveui"
	args = append(args, jsdate.ISOString(time.UnixMilli(start).UTC()), jsdate.ISOString(time.UnixMilli(end).UTC()))
	rows, err := queryValues(ctx, b.db, query, args...)
	if err != nil {
		log.Print("history export: array ids unavailable: " + zoneDBMessage(err))
		return ids
	}
	for _, row := range rows {
		id := row.Get("array_id")
		if id.Kind == jsvalue.Null || id.Kind == jsvalue.String && len(id.Text) == 0 {
			continue
		}
		ids[rainHistoryEUI(row.Get("deveui").MustString())] = jsvalue.Str(id.MustString())
	}
	return ids
}

// historyExportRow renders tidy rows for one source and channel.
type historyExportRow struct {
	zone         *historyExportZone
	kind, source string
	name         string
	channel      historyExportChannel
	depth, array jsvalue.Value
}

// lines is the row at one instant and, for a soil tension, its derived pF row.
// value is a number, or null for a blank day.
func (r historyExportRow) lines(at string, value jsvalue.Value) []historyExportLine {
	label := r.channel.label
	// soilChannelLabel names VWC and VIC by their depth.
	if r.depth.Kind == jsvalue.Number && r.depth.Num > 0 {
		if strings.HasPrefix(r.channel.id, "vwc_") {
			label = "VWC " + jsnum.String(r.depth.Num) + "cm"
		} else if strings.HasPrefix(r.channel.id, "soil_vic_") {
			label = "VIC " + jsnum.String(r.depth.Num) + "cm"
		}
	}
	series := r.name + " - " + label
	render := func(series, channel, unit string, value jsvalue.Value) historyExportLine {
		unitValue := jsvalue.Nil()
		if unit != "" {
			unitValue = jsvalue.Str(unit)
		}
		text := csv.Row(historyExportColumns, jsvalue.Obj(
			jsvalue.Property("timestamp", jsvalue.Str(at)),
			jsvalue.Property("site", jsvalue.Str(r.zone.site)),
			jsvalue.Property("zone", jsvalue.Str(r.zone.name)),
			jsvalue.Property("series_label", jsvalue.Str(series)),
			jsvalue.Property("card_type", jsvalue.Str(r.kind)),
			jsvalue.Property("source_key", jsvalue.Str(r.source)),
			jsvalue.Property("channel_key", jsvalue.Str(channel)),
			jsvalue.Property("depth_cm", r.depth),
			jsvalue.Property("array_id", r.array),
			jsvalue.Property("unit", unitValue),
			jsvalue.Property("value", value),
		))
		return historyExportLine{at, r.kind, r.source, channel, text}
	}
	lines := []historyExportLine{render(series, r.channel.id, r.channel.unit, value)}
	if r.channel.swt() && value.Kind == jsvalue.Number && value.Num != 0 && !math.IsNaN(value.Num) && !math.IsInf(value.Num, 0) {
		pf := historyExportLog10(math.Abs(value.Num)) + 1
		lines = append(lines, render(series+" (pF)", r.channel.id+"_pf", "pF", jsvalue.Num(pf)))
	}
	return lines
}

// ====================================================
// Copyright (C) 1993 by Sun Microsystems, Inc. All rights reserved.
//
// Developed at SunPro, a Sun Microsystems, Inc. business.
// Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice
// is preserved.
// ====================================================

// historyExportLog10 is V8's Math.log10 (fdlibm's e_log10.c and e_log.c) for a
// positive finite x. math.Log10 differs in the last digit, which the pF text
// shows: math.Log10(1000) is 2.9999999999999996. The float64 conversions stop
// the compiler from fusing multiply-adds.
func historyExportLog10(x float64) float64 {
	const (
		two54   = 1 << 54
		ivln10  = 4.34294481903251816668e-01
		log102h = 3.01029995663611771306e-01
		log102l = 3.69423907715893884206e-13
	)
	k := 0
	if x < 0x1p-1022 {
		x *= two54
		k -= 54
	}
	bits := math.Float64bits(x)
	k += int(bits>>52) - 1023
	i := 0
	if k < 0 {
		i = 1
	}
	x = math.Float64frombits(bits&0x000fffffffffffff | uint64(0x3ff-i)<<52)
	y := float64(k + i)
	z := float64(y*log102l) + float64(ivln10*historyExportLn(x))
	return z + float64(y*log102h)
}

// historyExportLn is fdlibm's log for the [0.5, 2) that historyExportLog10
// reduces to.
func historyExportLn(x float64) float64 {
	const (
		ln2h = 6.93147180369123816490e-01
		ln2l = 1.90821492927058770002e-10
		lg1  = 6.666666666666735130e-01
		lg2  = 3.999999999940941908e-01
		lg3  = 2.857142874366239149e-01
		lg4  = 2.222219843214978396e-01
		lg5  = 1.818357216161805012e-01
		lg6  = 1.531383769920937332e-01
		lg7  = 1.479819860511658591e-01
	)
	bits := math.Float64bits(x)
	high := int32(bits >> 32)
	k := int(high>>20) - 1023
	high &= 0x000fffff
	i := (high + 0x95f64) & 0x100000
	// x or x/2, so that it lies around 1.
	x = math.Float64frombits(uint64(uint32(high|(i^0x3ff00000)))<<32 | bits&0xffffffff)
	k += int(i >> 20)
	f := x - 1
	dk := float64(k)
	if 0x000fffff&(2+high) < 3 {
		if f == 0 {
			return float64(dk*ln2h) + float64(dk*ln2l)
		}
		r := float64(f*f) * (0.5 - float64(0.33333333333333333*f))
		if k == 0 {
			return f - r
		}
		return float64(dk*ln2h) - ((r - float64(dk*ln2l)) - f)
	}
	s := f / (2 + f)
	z := float64(s * s)
	i = high - 0x6147a
	w := float64(z * z)
	j := 0x6b851 - high
	t1 := float64(w * (lg2 + float64(w*(lg4+float64(w*lg6)))))
	t2 := float64(z * (lg1 + float64(w*(lg3+float64(w*(lg5+float64(w*lg7)))))))
	i |= j
	r := t2 + t1
	if i > 0 {
		hfsq := float64(float64(0.5*f) * f)
		if k == 0 {
			return f - (hfsq - float64(s*(hfsq+r)))
		}
		return float64(dk*ln2h) - ((hfsq - (float64(s*(hfsq+r)) + float64(dk*ln2l))) - f)
	}
	if k == 0 {
		return f - float64(s*(f-r))
	}
	return float64(dk*ln2h) - ((float64(s*(f-r)) - float64(dk*ln2l)) - f)
}

// rows is rawZoneExportRows or aggregateZoneExportRows, sorted by timestamp,
// card, source and channel.
func (b *backend) historyExportRows(ctx context.Context, zone *historyExportZone, budget *historyExportBudget, granularity string) ([]historyExportLine, error) {
	var out []historyExportLine
	keep := func(lines []historyExportLine) error {
		if err := budget.reserve(lines); err != nil {
			return err
		}
		out = append(out, lines...)
		return nil
	}
	for _, card := range zone.cards {
		if granularity == "raw" && zone.start >= zone.end {
			break
		}
		arrays := b.historyExportArrayIDs(ctx, card, zone.start, zone.end)
		for _, source := range card.sources {
			if len(source.channels) == 0 || source.eui == "" {
				continue
			}
			array, ok := arrays[source.eui]
			if !ok {
				array = jsvalue.Nil()
			}
			row := historyExportRow{zone: zone, kind: card.kind, name: source.name, array: array,
				source: card.kind + "-src-" + analysisChannelsHash(source.eui, 12)}
			rows := make([]historyExportRow, len(source.channels))
			for i, channel := range source.channels {
				rows[i] = row
				rows[i].channel, rows[i].depth = channel, source.device.analysisChannelsDepth(channel.id)
			}
			fields := historyExportFields(source.channels)
			if granularity == "raw" {
				samples, err := b.historyExportRead(ctx, zone, budget, source.eui, fields, zone.start, zone.end)
				if err != nil {
					return nil, err
				}
				for _, sample := range samples {
					at := jsdate.ISOString(time.UnixMilli(sample.at).UTC())
					var lines []historyExportLine
					for _, row := range rows {
						value, ok := historyExportValue(sample.row, row.channel)
						if !ok {
							continue
						}
						if !row.channel.swt() {
							value = historyRound(value)
						}
						// A raw rain row is one report's amount, not a bucket's.
						if row.channel.id == "rain_mm_delta" {
							row.channel.label = "Rainfall this interval"
						}
						lines = append(lines, row.lines(at, jsvalue.Num(value))...)
					}
					if err := keep(lines); err != nil {
						return nil, err
					}
				}
				continue
			}
			for _, window := range zone.windows {
				samples, err := b.historyExportRead(ctx, zone, budget, source.eui, fields, window[0], window[1])
				if err != nil {
					return nil, err
				}
				if err := historyExportAggregate(zone, source, rows, samples, granularity, window, keep); err != nil {
					return nil, err
				}
			}
		}
	}
	// The keys are ASCII from one closed set, where byte order is localeCompare's.
	slices.SortStableFunc(out, func(a, b historyExportLine) int {
		return cmp.Or(strings.Compare(a.at, b.at), strings.Compare(a.card, b.card),
			strings.Compare(a.source, b.source), strings.Compare(a.channel, b.channel))
	})
	return out, nil
}

// historyExportAggregate is aggregateRows with csvRowsFromAggregate over one
// window: the mean per bucket, except LoRain's rain sums and daily total. A
// blank row means a day on which the source stored nothing at all.
func historyExportAggregate(zone *historyExportZone, source historyExportSource, rows []historyExportRow, samples []historyExportSample, granularity string, window [2]int64, keep func([]historyExportLine) error) error {
	loRain := upperTrim(source.device["type_id"].orString("")) == "AQUASCOPE_LORAIN"
	slices.SortStableFunc(samples, func(a, b historyExportSample) int { return cmp.Compare(a.at, b.at) })
	loc := jstimezone.Location(zone.timezone)
	day := func(ms int64) string { return time.UnixMilli(ms).In(loc).Format("2006-01-02") }
	reported := map[string]bool{}
	if granularity == "daily" {
		for _, sample := range samples {
			reported[day(sample.at)] = true
		}
	}
	cursor := 0
	for _, bucket := range historyBuckets(granularity, zone.timezone, window[0], window[1], math.MaxInt) {
		first := cursor
		for cursor < len(samples) && samples[cursor].at < bucket[1] {
			cursor++
		}
		sums, latests, counts := make([]float64, len(rows)), make([]float64, len(rows)), make([]int, len(rows))
		total := 0
		for _, sample := range samples[first:cursor] {
			for i, row := range rows {
				if value, ok := historyExportValue(sample.row, row.channel); ok {
					sums[i] += value
					latests[i] = value
					counts[i]++
					total++
				}
			}
		}
		blank := granularity == "daily" && source.listed && total == 0 && !reported[day(bucket[0])]
		at := jsdate.ISOString(time.UnixMilli(bucket[0]).UTC())
		for i, row := range rows {
			value := jsvalue.Nil()
			if counts[i] > 0 {
				result := sums[i] / float64(counts[i])
				if loRain && (row.channel.id == "rain_mm_delta" || row.channel.id == "rain_tips_delta") {
					result = sums[i]
				} else if loRain && row.channel.id == "rain_mm_today" {
					result = latests[i]
				}
				if !row.channel.swt() {
					result = historyRound(result)
				}
				value = jsvalue.Num(result)
			} else if !blank {
				continue
			}
			if err := keep(row.lines(at, value)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *backend) exportZoneHistory(w http.ResponseWriter, r *http.Request, path params, _ httpbody.Body) {
	session, ok := b.historyCardsAdmit(w, r, http.MethodGet, historyExportZonePath)
	if !ok {
		return
	}
	ctx := r.Context()
	zoneID, _, _, problem := b.historyZone(ctx, session, path["zoneId"])
	if problem != nil {
		historyError(w, problem.status, problem.text)
		return
	}
	q, err := readHistoryExportQuery(httpbody.ParseQuery(r.URL.RawQuery), "raw")
	if err != nil {
		writeHistoryExportError(w, err, false)
		return
	}
	body, err := b.historyZoneCSV(ctx, zoneID, historyCardsOwner(session), q)
	if err != nil {
		writeHistoryExportError(w, err, false)
		return
	}
	writeHistoryExport(w, "zone-"+jsnum.String(zoneID)+"-"+historyExportFilenamePart(q.from, "from")+"_"+
		historyExportFilenamePart(q.to, "to")+"-"+historyExportFilenamePart(q.granularity, "raw")+".csv", "zone-export.csv", body)
}

// historyZoneCSV is buildZoneExportCsv: every refusal that needs no samples
// comes before the first read of them.
func (b *backend) historyZoneCSV(ctx context.Context, zoneID float64, owner []any, q historyExportQuery) (string, error) {
	zone, err := b.historyExportScope(ctx, zoneID, owner, q, false)
	if err != nil {
		return "", err
	}
	from, to, err := historyExportDates(q)
	if err != nil {
		return "", err
	}
	if err := historyExportRange(from, to, q.granularity); err != nil {
		return "", err
	}
	budget := newHistoryExportBudget()
	if _, err := historyExportPreflight(zone, q.granularity, historyExportMaxRows); err != nil {
		return "", err
	}
	if err := b.historyExportPresence(ctx, zone, budget); err != nil {
		return "", err
	}
	lines, err := b.historyExportRows(ctx, zone, budget, q.granularity)
	if err != nil {
		return "", err
	}
	var body strings.Builder
	body.WriteString(historyExportHeader)
	for _, line := range lines {
		body.WriteString(line.text)
	}
	return body.String(), nil
}

// historyExportAccount is the all-zones route's account check: with scoped
// access the token's id and username must name an enabled account, without it
// the user need only exist.
func (b *backend) historyExportAccount(ctx context.Context, session auth.Session) error {
	if !scopedAccess() {
		err := b.db.QueryRowContext(ctx, "SELECT id FROM users WHERE id = ? LIMIT 1", session.UserID).Scan(new(storedValue))
		if errors.Is(err, sql.ErrNoRows) {
			return &historyExportFailure{status: 401, text: "User not found"}
		}
		return err
	}
	var uuid, disabled storedValue
	err := b.db.QueryRowContext(ctx, "SELECT user_uuid, disabled_at FROM users WHERE id = ? AND username = ? LIMIT 1",
		session.UserID, jsvalue.Trim(session.Username.MustString())).Scan(&uuid, &disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
		return &historyExportFailure{status: 403, text: "forbidden"}
	}
	if err != nil {
		return err
	}
	if problem := b.assertEnabledAccount(ctx, uuid); problem != nil {
		return &historyExportFailure{status: problem.status, text: problem.message}
	}
	return nil
}

func (b *backend) exportAllZonesHistory(w http.ResponseWriter, r *http.Request, _ params, _ httpbody.Body) {
	session, failure := auth.VerifyBearer(r.Header.Get("Authorization"), time.Now().UnixMilli(), recentActuationsSecret)
	if failure != nil {
		// portableVerifyBearer reads a signed null payload as an invalid token.
		if signedNullPayload(failure) {
			historyError(w, 401, "Invalid token")
		} else {
			historyAuthFailure(w, failure)
		}
		return
	}
	if r.Method != http.MethodGet || requestTargetPath(r) != "/api/history/export.csv" {
		historyError(w, 404, "Endpoint not found")
		return
	}
	ctx := r.Context()
	if err := b.historyExportAccount(ctx, session); err != nil {
		writeHistoryExportError(w, err, true)
		return
	}
	query := httpbody.ParseQuery(r.URL.RawQuery)
	if scope := query.Get("scope"); scope.Kind != jsvalue.String || scope.MustString() != "allZones" {
		writeHistoryExportError(w, &historyExportFailure{status: 400, text: "Unsupported export scope",
			detail: "use scope=allZones"}, true)
		return
	}
	if !historyExportInFlight.CompareAndSwap(false, true) {
		writeHistoryExportError(w, &historyExportFailure{status: 429, text: "export already running",
			suggestion: "try again when the current export finishes", code: "EXPORT_BUSY"}, true)
		return
	}
	defer historyExportInFlight.Store(false)
	q, err := readHistoryExportQuery(query, "daily")
	if err != nil {
		writeHistoryExportError(w, err, true)
		return
	}
	body, err := b.historyAllZonesCSV(ctx, session, q)
	if err != nil {
		writeHistoryExportError(w, err, true)
		return
	}
	writeHistoryExport(w, "all-zones-"+historyExportFilenamePart(q.from, "from")+"_"+
		historyExportFilenamePart(q.to, "to")+"-"+historyExportFilenamePart(q.granularity, "daily")+".csv", "all-zones-export.csv", body)
}

// historyAllZonesCSV is buildAllZonesExportCsv: one budget over every zone the
// caller reads, rows grouped by zone id.
func (b *backend) historyAllZonesCSV(ctx context.Context, session auth.Session, q historyExportQuery) (string, error) {
	budget := newHistoryExportBudget()
	if err := historyExportGranularity(q.granularity); err != nil {
		return "", err
	}
	from, to, err := historyExportDates(q)
	if err != nil {
		return "", err
	}
	if err := historyExportRange(from, to, q.granularity); err != nil {
		return "", err
	}
	if _, err := historyExportFilter(q.channels); err != nil {
		return "", err
	}
	// With scoped access zone history is account-wide, as on the zone routes.
	owner := historyCardsOwner(session)
	rows, err := analysisChannelsRows(ctx, b.db, "SELECT id, timezone FROM irrigation_zones WHERE deleted_at IS NULL AND id > 0"+
		rainOwnerSQL("irrigation_zones", owner)+" ORDER BY id ASC", owner...)
	if err != nil {
		return "", err
	}
	// A day is in the future only when it is in the future for every zone.
	latest := ""
	for _, row := range rows {
		latest = max(latest, q.now.In(jstimezone.Location(historyZoneName(row["timezone"].orString("")))).Format("2006-01-02"))
	}
	latest = cmp.Or(latest, q.now.UTC().Format("2006-01-02"))
	if from > latest || to > latest {
		return "", historyExportBadRequest("date range cannot include future days")
	}
	var zones []*historyExportZone
	buckets := 0
	for _, row := range rows {
		scoped := q
		scoped.from, scoped.to = from, to
		zone, err := b.historyExportScope(ctx, row["id"].number(), owner, scoped, true)
		if err != nil {
			return "", err
		}
		cells, err := historyExportPreflight(zone, q.granularity, historyExportMaxRows-buckets)
		if err != nil {
			return "", err
		}
		buckets += cells
		zones = append(zones, zone)
	}
	// Presence scans start only after every zone passed its preflight.
	for _, zone := range zones {
		if err := b.historyExportPresence(ctx, zone, budget); err != nil {
			return "", err
		}
	}
	var body strings.Builder
	body.WriteString(historyExportHeader)
	for _, zone := range zones {
		lines, err := b.historyExportRows(ctx, zone, budget, q.granularity)
		if err != nil {
			return "", err
		}
		for _, line := range lines {
			body.WriteString(line.text)
		}
	}
	return body.String(), nil
}
