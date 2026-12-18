package main

// POST /api/analysis/series: resolveAnalysisSeries of osi-history-helper
// (analysis.js, analysis-sources.js) at 86d3e16c. Selectors are looked up in
// the catalogue GET /api/analysis/channels builds, grouped by source and read
// once per group. Nothing is written.

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/httpbody"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

const (
	analysisSeriesPath        = "/api/analysis/series"
	analysisSeriesMaxSelected = 25
	analysisSeriesMaxRows     = 30000
	analysisSeriesMaxDays     = 400
)

func init() {
	registerWithCatch("POST", analysisSeriesPath, (*backend).readAnalysisSeries,
		func(w http.ResponseWriter, err *jsvalue.JSError) { analysisChannelsError(w, 500, err.Message) })
}

// analysisSeriesEntry is one catalogue channel with what reading it takes.
type analysisSeriesEntry struct {
	channel  jsvalue.Value
	owner    storedValue
	timezone string
	provider string
	device   analysisChannelsRow
}

// keep records the channel just appended. A later entry with the same id
// replaces an earlier one, as in the reference's Map.
func (catalog *analysisChannelsCatalog) keep(zone analysisChannelsRow, owner storedValue, provider string, device analysisChannelsRow) {
	if catalog.entries == nil {
		return
	}
	channel := catalog.channels[len(catalog.channels)-1]
	catalog.entries[channel.Get("seriesId").MustString()] = analysisSeriesEntry{
		channel: channel, owner: owner, timezone: historyZoneName(zone["timezone"].orString("")), provider: provider, device: device,
	}
}

type analysisSeriesWeather struct {
	column string
	sum    bool
	// offset marks Open-Meteo's instantaneous readings, stamped at the end of
	// the hour and so plotted one hour after hour_start.
	offset bool
}

// The columns of SOURCE_KINDS; the channel lists and their order are the
// manifest's.
var analysisSeriesWeatherSources = map[string]struct {
	table, owner string
	daily        bool
	channels     map[string]analysisSeriesWeather
}{
	"weather_provider": {table: "weather_provider_hours", owner: "location_key", channels: map[string]analysisSeriesWeather{
		"ambient_temperature":  {column: "air_temperature_c", offset: true},
		"relative_humidity":    {column: "relative_humidity_pct", offset: true},
		"rain_mm_per_hour":     {column: "rain_mm", sum: true},
		"wind_speed_mps":       {column: "wind_speed_mps", offset: true},
		"global_radiation_wm2": {column: "global_radiation_wm2"},
		"et0_mm":               {column: "et0_mm", sum: true},
	}},
	"weather_station": {table: "weather_station_hours", owner: "deveui", channels: map[string]analysisSeriesWeather{
		"ambient_temperature":     {column: "air_temperature_c"},
		"relative_humidity":       {column: "relative_humidity_pct"},
		"wind_speed_mps":          {column: "wind_speed_mps"},
		"barometric_pressure_hpa": {column: "pressure_hpa"},
		"light_lux":               {column: "light_lux"},
		"global_radiation_wm2":    {column: "global_radiation_wm2"},
		"rain_mm_per_hour":        {column: "rain_mm", sum: true},
	}},
	"zone_daily_agronomy": {table: "zone_daily_agronomy", owner: "zone_id", daily: true, channels: map[string]analysisSeriesWeather{
		"et0_mm": {column: "et0_mm", sum: true},
		"etc_mm": {column: "etc_mm", sum: true},
	}},
}

type analysisSeriesFailure struct {
	status           int
	text, suggestion string
}

func (f *analysisSeriesFailure) Error() string { return f.text }

var (
	analysisSeriesTooManyRows = &analysisSeriesFailure{413, "range too large", "Narrow the date range or pick a coarser granularity."}
	analysisSeriesBadRange    = &analysisSeriesFailure{400, "range requires from before to", ""}
)

type analysisSeriesRequest struct {
	ids              []jsvalue.Value
	from, to         int64
	requested, level string
}

// analysisSeriesInput applies the reference's refusals in its order: the
// selector count, the range, then the aggregation.
func analysisSeriesInput(body jsvalue.Value) (in analysisSeriesRequest, err error) {
	if selectors := body.Get("selectors"); selectors.Kind == jsvalue.Array {
		for _, selector := range selectors.List {
			if id := selector.Get("seriesId"); id.Truthy() {
				in.ids = append(in.ids, id)
			}
		}
	}
	if len(in.ids) > analysisSeriesMaxSelected {
		return in, &analysisSeriesFailure{413, "too many selected series", "Select fewer series."}
	}
	// Without a range the router forwards only the body's from and to.
	bounds := body.Get("range")
	if !bounds.Truthy() {
		bounds = jsvalue.Obj(jsvalue.Property("from", body.Get("from")), jsvalue.Property("to", body.Get("to")))
	}
	instant := func(keys ...string) (int64, bool) {
		var value jsvalue.Value
		for _, key := range keys {
			if value = bounds.Get(key); value.Truthy() {
				break
			}
		}
		at, ok := jsdate.Parse(value.MustString(), dailyScheduleLocation())
		return at.UnixMilli(), ok
	}
	from, fromOK := instant("from", "start", "startAt")
	to, toOK := instant("to", "end", "endAt")
	if !fromOK || !toOK || to <= from {
		return in, analysisSeriesBadRange
	}
	span := to - from
	if span > analysisSeriesMaxDays*24*60*60*1000 {
		return in, &analysisSeriesFailure{413, "range too large", "Narrow the date range."}
	}
	in.from, in.to = from, to

	in.requested = "auto"
	if value := body.Get("aggregation"); value.Truthy() {
		in.requested = jsvalue.Lower(jsvalue.Trim(value.MustString()))
	}
	in.level = in.requested
	if in.requested != "auto" {
		if in.level != "raw" && historyBucketSteps[in.level] == 0 {
			return in, &analysisSeriesFailure{500, "unsupported aggregation: " + in.requested, ""}
		}
		return in, nil
	}
	switch length := time.Duration(span) * time.Millisecond; {
	case length <= 24*time.Hour:
		in.level = "raw"
	case length <= 48*time.Hour:
		in.level = "15m"
	case length <= 8*24*time.Hour:
		in.level = "hourly"
	case length <= 120*24*time.Hour:
		in.level = "daily"
	default:
		in.level = "weekly"
	}
	return in, nil
}

func analysisSeriesError(w http.ResponseWriter, err error) {
	failure, ok := err.(*analysisSeriesFailure)
	if !ok {
		analysisChannelsError(w, 500, zoneDBMessage(err))
		return
	}
	fields := []jsvalue.Field{jsvalue.Property("error", jsvalue.Str(failure.text))}
	if failure.suggestion != "" {
		fields = append(fields, jsvalue.Property("suggestion", jsvalue.Str(failure.suggestion)))
	}
	analysisChannelsRespond(w, failure.status, fields...)
}

func (b *backend) readAnalysisSeries(w http.ResponseWriter, r *http.Request, _ params, body httpbody.Body) {
	session, scoped, zoneUUIDs, ok := b.analysisAdmission(w, r, http.MethodPost, analysisSeriesPath, recentActuationsSecret)
	if !ok {
		return
	}
	in, err := analysisSeriesInput(body.Value)
	if err != nil {
		analysisSeriesError(w, err)
		return
	}
	if session.UserID <= 0 || math.Trunc(session.UserID) != session.UserID {
		analysisChannelsError(w, 400, "userId is required")
		return
	}
	fields, err := b.analysisSeries(r.Context(), in, session.UserID, scoped, zoneUUIDs)
	if err != nil {
		analysisSeriesError(w, err)
		return
	}
	analysisChannelsRespond(w, 200, fields...)
}

func (b *backend) analysisSeries(ctx context.Context, in analysisSeriesRequest, userID float64, scoped bool, zoneUUIDs []any) ([]jsvalue.Field, error) {
	p := jsvalue.Property
	catalog := analysisChannelsCatalog{hub: jsvalue.Str(analysisHub()), entries: map[string]analysisSeriesEntry{}}
	if err := catalog.load(ctx, b.db, userID, scoped, zoneUUIDs); err != nil {
		return nil, err
	}

	var dropped []jsvalue.Value
	var order []string
	groups := map[string][]analysisSeriesEntry{}
	for _, id := range in.ids {
		drop := func(reason string) {
			dropped = append(dropped, jsvalue.Obj(p("seriesId", id), p("reason", jsvalue.Str(reason))))
		}
		var entry analysisSeriesEntry
		found := false
		if id.Kind == jsvalue.String {
			entry, found = catalog.entries[id.MustString()]
		}
		if !found {
			// Without the weather tables a weather id cannot be told from an
			// unknown one.
			if catalog.weatherMissing {
				drop("source_unavailable")
			} else {
				drop("unknown")
			}
			continue
		}
		kind := entry.channel.Get("sourceKind").MustString()
		meta := analysisChannelsManifest.Channels[entry.channel.Get("channelKey").MustString()]
		if kind == "device" && (meta.EdgeField == nil || *meta.EdgeField == "") {
			drop("unsupported")
			continue
		}
		key := kind + "|" + entry.owner.jsString()
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], entry)
	}

	var series []jsvalue.Value
	scanned := 0
	for _, key := range order {
		entries := groups[key]
		remaining := analysisSeriesMaxRows - scanned
		if remaining <= 0 {
			return nil, analysisSeriesTooManyRows
		}
		var read int
		var out []jsvalue.Value
		var err error
		if entries[0].channel.Get("sourceKind").MustString() == "device" {
			out, read, err = b.analysisDeviceSeries(ctx, in, entries, remaining)
		} else {
			out, read, err = b.analysisWeatherSeries(ctx, in, entries, remaining)
		}
		if err != nil {
			return nil, err
		}
		scanned += read
		series = append(series, out...)
	}

	return []jsvalue.Field{
		p("range", jsvalue.Obj(p("from", analysisSeriesStamp(in.from)), p("to", analysisSeriesStamp(in.to)))),
		p("aggregation", jsvalue.Obj(p("requested", jsvalue.Str(in.requested)), p("applied", jsvalue.Str(in.level)))),
		p("series", jsvalue.Arr(series...)),
		p("dropped", jsvalue.Arr(dropped...)),
	}, nil
}

func analysisSeriesStamp(ms int64) jsvalue.Value {
	return jsvalue.Str(jsdate.ISOString(time.UnixMilli(ms)))
}

func analysisSeriesEnvelope(entry analysisSeriesEntry, unit jsvalue.Value, points []jsvalue.Value, cadence string) jsvalue.Value {
	p, channel := jsvalue.Property, entry.channel
	return jsvalue.Obj(
		p("seriesId", channel.Get("seriesId")),
		p("resolved", jsvalue.Obj(
			p("hubEui", channel.Get("hubEui")), p("zoneId", channel.Get("zoneId")), p("cardType", channel.Get("cardType")),
			p("sourceKey", channel.Get("sourceKey")), p("channelKey", channel.Get("channelKey")),
			p("deviceSourceId", channel.Get("deviceSourceId")),
		)),
		p("label", channel.Get("displayName")), p("unit", unit), p("points", jsvalue.Arr(points...)),
		p("truncated", jsvalue.Bool(false)), p("cadence", jsvalue.Str(cadence)), p("timezone", jsvalue.Str(entry.timezone)),
	)
}

// analysisDeviceSeries reads one device once for all its selected channels.
// Each channel is aggregated as the History cards do one source, without the
// cards' duplicate rule, rollups or point budget.
func (b *backend) analysisDeviceSeries(ctx context.Context, in analysisSeriesRequest, entries []analysisSeriesEntry, limit int) ([]jsvalue.Value, int, error) {
	// A catalogue device channel reads the device_data column of its own name.
	var channels []historyChannel
	column := func(id string) int {
		return slices.IndexFunc(channels, func(c historyChannel) bool { return c.id == id })
	}
	for _, entry := range entries {
		if id := entry.channel.Get("channelKey").MustString(); column(id) < 0 {
			channels = append(channels, historyChannel{id: id})
		}
	}
	eui := entries[0].owner.jsString()
	rows, read, err := b.historyCardRows(ctx, channels, []historySource{{eui: eui, swt3: true}}, in.from, in.to, limit)
	if err != nil {
		return nil, 0, err
	}
	if read > limit {
		return nil, 0, analysisSeriesTooManyRows
	}

	// An LSN50 without Chameleon keeps SWT3 only where a Chameleon reading of
	// the same instant proves it.
	device := entries[0].device
	if swt3 := column("swt_3"); swt3 >= 0 && upperTrim(device.either("type_id").orString("")) == "DRAGINO_LSN50" &&
		!device.flag("chameleon_enabled", "chameleonEnabled") {
		within, bounds := rainRangeSQL("recorded_at", time.UnixMilli(in.from).UTC(), time.UnixMilli(in.to).UTC(), true)
		found, err := queryValues(ctx, b.db, "SELECT recorded_at FROM chameleon_readings WHERE deveui = ? AND "+within+
			" ORDER BY recorded_at ASC LIMIT ?", append(append([]any{eui}, bounds...), limit+1)...)
		if err != nil {
			return nil, 0, err
		}
		if len(found) > limit {
			return nil, 0, analysisSeriesTooManyRows
		}
		proven := map[int64]bool{}
		for _, row := range found {
			if at, ok := parseRecordedAtMs(row.Get("recorded_at")); ok {
				proven[at.UnixMilli()] = true
			}
		}
		for _, row := range rows {
			if !proven[row.at] {
				row.values[swt3] = math.NaN()
			}
		}
	}

	p := jsvalue.Property
	var series []jsvalue.Value
	for _, entry := range entries {
		id := entry.channel.Get("channelKey").MustString()
		window := historyWindow{level: in.level, timezone: entry.timezone, start: in.from, end: in.to, now: time.Now().UnixMilli()}
		rain := id == "rain_mm_delta" || id == "rain_tips_delta"
		var points []jsvalue.Value
		for _, point := range historySourcePoints(rows, column(id), id, window, false) {
			value, count, quality := point.mean, point.count, jsvalue.Str(point.confidence)
			switch id {
			case "rain_mm_delta", "rain_tips_delta", "flow_liters_delta", "flow_pulses_delta":
				value = point.sum
			case "rain_mm_today", "rain_count_cumulative", "rain_gauge_cumulative_mm",
				"flow_liters_today", "flow_count_cumulative", "valve_1_pulse", "valve_2_pulse":
				value = point.latest
			}
			if point.raw {
				value, count, quality = point.latest, 1, jsvalue.Nil()
			}
			out := jsvalue.Obj(p("t", jsvalue.Str(point.t)), p("value", historyNumber(value)),
				p("count", jsvalue.Num(count)), p("quality", quality))
			if rain {
				out.Set(p("expected", jsvalue.Nil()))
			}
			points = append(points, out)
		}
		series = append(series, analysisSeriesEnvelope(entry, entry.channel.Get("unit"), points, "hourly"))
	}
	return series, read, nil
}

type analysisSeriesSample struct {
	at    int64
	date  string
	value float64
}

// analysisWeatherSeries is readWeatherRows and weatherSeries for one stored
// location, station or zone.
func (b *backend) analysisWeatherSeries(ctx context.Context, in analysisSeriesRequest, entries []analysisSeriesEntry, limit int) ([]jsvalue.Value, int, error) {
	first := entries[0]
	kind := first.channel.Get("sourceKind").MustString()
	source := analysisSeriesWeatherSources[kind]
	var columns []string
	for _, entry := range entries {
		if column := source.channels[entry.channel.Get("channelKey").MustString()].column; !slices.Contains(columns, column) {
			columns = append(columns, column)
		}
	}

	var query string
	var args []any
	if source.daily {
		loc := jstimezone.Location(first.timezone)
		day := func(ms int64) string { return time.UnixMilli(ms).In(loc).Format("2006-01-02") }
		query = "SELECT date, et0_mm, etc_mm FROM zone_daily_agronomy WHERE zone_id = ? AND date >= ? AND date <= ? ORDER BY date ASC LIMIT ?"
		args = []any{first.owner.arg(), day(in.from), day(in.to - 1), limit + 1}
	} else {
		lower := time.UnixMilli(in.from).UTC().Truncate(time.Second)
		if kind == "weather_provider" && first.provider == "open_meteo" {
			lower = lower.Add(-time.Hour)
		}
		upper := time.UnixMilli(in.to + 999).UTC().Truncate(time.Second)
		// hour_start is stored without milliseconds, so compare that form.
		stamp := func(at time.Time) string { return strings.Replace(jsdate.ISOString(at), ".000Z", "Z", 1) }
		query = "SELECT hour_start, " + strings.Join(columns, ", ") + " FROM " + source.table + " WHERE " + source.owner +
			" = ? AND hour_start >= ? AND hour_start < ? ORDER BY hour_start ASC LIMIT ?"
		args = []any{first.owner.arg(), stamp(lower), stamp(upper), limit + 1}
	}
	rows, err := queryValues(ctx, b.db, query, args...)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) > limit {
		return nil, 0, analysisSeriesTooManyRows
	}

	var series []jsvalue.Value
	for _, entry := range entries {
		channel := source.channels[entry.channel.Get("channelKey").MustString()]
		loc := jstimezone.Location(entry.timezone)
		var samples []analysisSeriesSample
		for _, row := range rows {
			sample := analysisSeriesSample{value: math.NaN()}
			if source.daily {
				sample.date = row.Get("date").MustString()
				date, err := time.Parse("2006-01-02", sample.date)
				if err != nil {
					return nil, 0, &analysisSeriesFailure{500, "Invalid time value", ""}
				}
				sample.at = zoneEnvDayStart(date, loc).UnixMilli()
			} else {
				at, ok := jsdate.Parse(row.Get("hour_start").MustString(), dailyScheduleLocation())
				if !ok {
					return nil, 0, &analysisSeriesFailure{500, "Invalid time value", ""}
				}
				if channel.offset && entry.provider == "open_meteo" {
					at = at.Add(time.Hour)
				}
				sample.at = at.UnixMilli()
			}
			if number, present := sensorHistoryNumber(row.Get(channel.column)); present {
				sample.value = number
			}
			if sample.at >= in.from && sample.at < in.to {
				samples = append(samples, sample)
			}
		}
		series = append(series, analysisWeatherEnvelope(in, entry, source.daily, channel.sum, samples))
	}
	return series, len(rows), nil
}

// analysisWeatherEnvelope plots the stored rows while a bucket is no wider
// than one row, and buckets them otherwise.
func analysisWeatherEnvelope(in analysisSeriesRequest, entry analysisSeriesEntry, daily, sum bool, samples []analysisSeriesSample) jsvalue.Value {
	p := jsvalue.Property
	var points []jsvalue.Value
	add := func(t jsvalue.Value, value, count float64, expected, quality jsvalue.Value) {
		points = append(points, jsvalue.Obj(p("t", t), p("value", historyNumber(value)),
			p("count", jsvalue.Num(count)), p("expected", expected), p("quality", quality)))
	}
	weekly := in.level == "weekly"
	if !weekly && (daily || in.level != "daily") {
		loc := jstimezone.Location(entry.timezone)
		for i, sample := range samples {
			// A hole longer than one step gets one null point, breaking the line.
			if i > 0 {
				previous := samples[i-1]
				if daily {
					date, _ := time.Parse("2006-01-02", previous.date)
					if next := date.AddDate(0, 0, 1); sample.date != next.Format("2006-01-02") {
						add(analysisSeriesStamp(zoneEnvDayStart(next, loc).UnixMilli()), math.NaN(), 0, jsvalue.Nil(), jsvalue.Nil())
					}
				} else if sample.at-previous.at > time.Hour.Milliseconds() {
					add(analysisSeriesStamp(previous.at+time.Hour.Milliseconds()), math.NaN(), 0, jsvalue.Nil(), jsvalue.Nil())
				}
			}
			count := 0.0
			if !math.IsNaN(sample.value) {
				count = 1
			}
			add(analysisSeriesStamp(sample.at), sample.value, count, jsvalue.Nil(), jsvalue.Nil())
		}
	} else {
		var buckets [][2]int64
		expected := 0.0
		switch {
		case daily:
			// A week of daily rows is seven local dates, also across a clock
			// change.
			expected = 7
			for i, day := range historyBuckets("daily", entry.timezone, in.from, in.to, math.MaxInt) {
				if i%7 == 0 {
					buckets = append(buckets, day)
				} else {
					buckets[len(buckets)-1][1] = day[1]
				}
			}
		default:
			expected = 24
			if weekly {
				expected = 168
			}
			buckets = historyBuckets(in.level, entry.timezone, in.from, in.to, math.MaxInt)
		}
		cursor := 0
		for _, bucket := range buckets {
			total, count := 0.0, 0.0
			for ; cursor < len(samples) && samples[cursor].at < bucket[1]; cursor++ {
				if value := samples[cursor].value; !math.IsNaN(value) {
					total, count = total+value, count+1
				}
			}
			value := math.NaN()
			if count > 0 {
				if !sum {
					total /= count
				}
				value = historyRound(total)
			}
			quality := jsvalue.Nil()
			if count > 0 && count < expected {
				quality = jsvalue.Str("partial")
			}
			add(analysisSeriesStamp(bucket[0]), value, count, jsvalue.Num(expected), quality)
		}
	}

	// A summed series names the period of one point.
	unit := entry.channel.Get("unit")
	if sum {
		amount, _, _ := strings.Cut(unit.MustString(), "/")
		switch {
		case weekly:
			unit = jsvalue.Str(amount + "/wk")
		case daily || in.level == "daily":
			unit = jsvalue.Str(amount + "/d")
		default:
			unit = jsvalue.Str(amount + "/h")
		}
	}
	cadence := "hourly"
	if daily && !weekly || !daily && in.level == "daily" {
		cadence = "daily"
	}
	return analysisSeriesEnvelope(entry, unit, points, cadence)
}
