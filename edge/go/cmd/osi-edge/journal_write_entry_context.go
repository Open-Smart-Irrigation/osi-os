package main

// The generated context snapshot of a zone-linked entry: osi-journal/context.js
// with the fixed-span part of osi-history-helper's aggregation that it uses.

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/canon"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	jweDaySeconds = 24 * 60 * 60
	jweRawLimit   = 4096
)

type jweChannel struct {
	key, unit, primary, fallback string
}

// sourceKey is the channel's primary column; fallback is its second source key.
var jweChannels = []jweChannel{
	{"swt_1", "kPa", "swt_1", "swt_wm1"},
	{"swt_2", "kPa", "swt_2", "swt_wm2"},
	{"swt_3", "kPa", "swt_3", ""},
	{"temperature", "°C", "ambient_temperature", "ext_temperature_c"},
	{"relative_humidity", "%", "relative_humidity", ""},
	{"wind_speed", "m/s", "wind_speed_mps", ""},
	{"wind_direction", "deg", "wind_direction_deg", ""},
	{"wind_gust", "m/s", "wind_gust_mps", ""},
}

var jweChannelOrder = []string{"swt_1", "swt_2", "swt_3", "rain_24h", "temperature", "relative_humidity",
	"wind_speed", "wind_direction", "wind_gust", "valve_state"}

type jweSourceDevice struct {
	eui, sqlEUI, kind                 string
	direct, rainSelected, rainCapable bool
}

type jweZone struct {
	zoneID, userID float64
	gateway        string
}

// jweRecord is one channel record; empty strings and Undefined values are null.
type jweRecord struct {
	value, coverage, age                     jsvalue.Value
	unit, device, key, observedAt, statistic string
	start, end, status, quality, reason      string
	samples                                  int
}

func (r jweRecord) json() jsvalue.Value {
	text := func(s string) jsvalue.Value {
		if s == "" {
			return jsvalue.Nil()
		}
		return jsvalue.Str(s)
	}
	status, quality := r.status, r.quality
	if status == "" {
		status = "unavailable"
	}
	if quality == "" {
		quality = "unknown"
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("value", jweNullable(r.value)), p("unit", text(r.unit)), p("source_device", text(r.device)),
		p("source_key", text(r.key)), p("observed_at", text(r.observedAt)), p("statistic", text(r.statistic)),
		p("window_start", text(r.start)), p("window_end", text(r.end)),
		p("sample_count", jsvalue.Num(float64(r.samples))), p("coverage", jweNullable(r.coverage)),
		p("status", jsvalue.Str(status)), p("quality", jsvalue.Str(quality)),
		p("freshness_threshold_s", jsvalue.Num(jweDaySeconds)), p("age_s", jweNullable(r.age)),
		p("reason", text(r.reason)))
}

func jweMissing(unit, key, start, end string) jweRecord {
	return jweRecord{unit: unit, key: key, statistic: "latest", start: start, end: end, reason: "no_data"}
}

// jweFinite64 is finiteNumber: NaN stands for null.
func jweFinite64(v jsvalue.Value) float64 {
	if jweNil(v) || jweSame(v, jsvalue.Str("")) {
		return math.NaN()
	}
	n := jweNumber(v)
	if math.IsInf(n, 0) {
		return math.NaN()
	}
	return n
}

func jweEUIText(v jsvalue.Value) string {
	text, ok := jweString(v)
	if !ok {
		return ""
	}
	return jsvalue.Upper(jsvalue.Trim(text))
}

func jweInstant(v jsvalue.Value) (time.Time, error) {
	at, ok := jsdate.Parse(jweText(v), nil)
	if !ok {
		return at, jweInternal()
	}
	return time.UnixMilli(at.UnixMilli()).UTC(), nil
}

func jweSeconds(from, to time.Time) float64 { return float64(to.UnixMilli()-from.UnixMilli()) / 1000 }

func jweAge(observed, reference time.Time) float64 {
	return math.Max(0, jsnum.Round(jweSeconds(observed, reference)))
}

// jweFresh marks a record stale when its observation is older than a day.
func jweFresh(r jweRecord, observed, reference time.Time) jweRecord {
	age := jweAge(observed, reference)
	r.observedAt, r.age = jsdate.ISOString(observed), jsvalue.Num(age)
	if age > jweDaySeconds {
		r.value, r.status, r.quality, r.reason = jsvalue.Nil(), "unavailable", "stale", "stale"
		return r
	}
	r.status, r.reason = "available", ""
	return r
}

func (j journalWrite) jweSourceDevices(zone jweZone) ([]jweSourceDevice, error) {
	id := jweArg(jsvalue.Num(zone.zoneID))
	rows, err := j.rows("SELECT DISTINCT d.deveui,d.type_id,d.irrigation_zone_id,d.rain_gauge_enabled,"+
		"CASE WHEN d.irrigation_zone_id=? THEN 1 ELSE 0 END AS direct_assignment,"+
		"CASE WHEN wsz.deveui IS NULL THEN 0 ELSE 1 END AS shared_assignment,"+
		"CASE WHEN UPPER(zrs.selected_deveui)=UPPER(d.deveui) THEN 1 ELSE 0 END AS rain_selected "+
		"FROM devices AS d "+
		"LEFT JOIN weather_station_zones AS wsz "+
		"ON wsz.deveui=d.deveui AND wsz.zone_id=? "+
		"LEFT JOIN zone_rain_source AS zrs ON zrs.zone_id=? "+
		"WHERE d.deleted_at IS NULL AND d.user_id=? AND d.gateway_device_eui=? "+
		"AND (d.irrigation_zone_id=? OR wsz.deveui IS NOT NULL) "+
		"ORDER BY UPPER(d.deveui)", id, id, id, jweArg(jsvalue.Num(zone.userID)), zone.gateway, id)
	if err != nil {
		return nil, err
	}
	var devices []jweSourceDevice
	for _, row := range rows {
		kind := ""
		if v := row.Get("type_id"); v.Truthy() {
			kind = jsvalue.Upper(jweText(v))
		}
		device := jweSourceDevice{eui: jweEUIText(row.Get("deveui")), sqlEUI: jweText(row.Get("deveui")), kind: kind,
			direct:       jweNumber(row.Get("direct_assignment")) == 1,
			rainSelected: jweNumber(row.Get("rain_selected")) == 1,
			rainCapable: jweNumber(row.Get("rain_gauge_enabled")) == 1 || kind == "AQUASCOPE_LORAIN" ||
				kind == "SENSECAP_S2120"}
		if device.eui != "" {
			devices = append(devices, device)
		}
	}
	return devices, nil
}

func (j journalWrite) jwePointRecords(devices []jweSourceDevice, at time.Time, out map[string]jweRecord) error {
	end, start := jsdate.ISOString(at), jsdate.ISOString(at.Add(-24*time.Hour))
	for _, c := range jweChannels {
		out[c.key] = jweMissing(c.unit, c.primary, start, end)
	}
	if len(devices) == 0 {
		return nil
	}
	parts := make([]string, len(jweChannels))
	for i, c := range jweChannels {
		fallback, predicate := "NULL", c.primary+" IS NOT NULL"
		if c.fallback != "" {
			fallback, predicate = c.fallback, "("+c.primary+" IS NOT NULL OR "+c.fallback+" IS NOT NULL)"
		}
		parts[i] = "SELECT * FROM (SELECT id,deveui,recorded_at,'" + c.key + "' AS channel_key," + c.primary +
			" AS primary_value," + fallback + " AS fallback_value FROM device_data " +
			"WHERE deveui IN (SELECT deveui FROM requested_devices) AND " + predicate +
			" AND recorded_at<=(SELECT at FROM snapshot) ORDER BY recorded_at DESC,deveui ASC,id DESC LIMIT 1)"
	}
	var args []any
	for _, device := range devices {
		args = append(args, device.sqlEUI)
	}
	rows, err := j.rows("WITH requested_devices(deveui) AS (VALUES "+strings.Repeat("(?),", len(devices)-1)+
		"(?)),snapshot(at) AS (VALUES (?)) "+strings.Join(parts, " UNION ALL "), append(args, end)...)
	if err != nil {
		return err
	}
	for _, row := range rows {
		key := jweText(row.Get("channel_key"))
		index := slices.IndexFunc(jweChannels, func(c jweChannel) bool { return c.key == key })
		if index < 0 {
			continue
		}
		c := jweChannels[index]
		primary := jweFinite64(row.Get("primary_value"))
		value, source := primary, c.primary
		if math.IsNaN(value) {
			value, source = jweFinite64(row.Get("fallback_value")), c.fallback
			if source == "" {
				source = c.primary
			}
		}
		if math.IsNaN(value) {
			continue
		}
		observed, err := jweInstant(row.Get("recorded_at"))
		if err != nil {
			return err
		}
		out[c.key] = jweFresh(jweRecord{value: jsvalue.Num(value), unit: c.unit, device: jweEUIText(row.Get("deveui")),
			key: source, statistic: "latest", start: start, end: end, samples: 1, quality: "observed"}, observed, at)
	}
	return nil
}

// jweCoverage is coverageForBucket for one source and channel: the cadence of
// the week before end against the window length.
func jweCoverage(times []time.Time, start, end time.Time) (jsvalue.Value, string) {
	stamps := make([]int64, len(times))
	for i, at := range times {
		stamps[i] = at.UnixMilli()
	}
	slices.Sort(stamps)
	pct, confidence := historyCoverage([]float64{historyCadence(stamps, end.UnixMilli())}, len(stamps), jweSeconds(start, end))
	if math.IsNaN(pct) {
		return jsvalue.Nil(), confidence
	}
	return jsvalue.Num(pct), confidence
}

type jweSample struct {
	eui   string
	at    time.Time
	value float64
}

func jweTimes(samples []jweSample) []time.Time {
	times := make([]time.Time, len(samples))
	for i, s := range samples {
		times[i] = s.at
	}
	return times
}

func (j journalWrite) jweRain(devices []jweSourceDevice, subject string, start, end time.Time) (jweRecord, error) {
	from, to := jsdate.ISOString(start), jsdate.ISOString(end)
	missing := jweMissing("mm", "rain_mm_delta", from, to)
	missing.statistic = "sum"
	var candidates []jweSourceDevice
	var args []any
	for _, d := range devices {
		if d.rainCapable || (subject != "" && d.eui == subject) {
			candidates = append(candidates, d)
			args = append(args, d.sqlEUI)
		}
	}
	if len(candidates) == 0 {
		return missing, nil
	}
	rows, err := j.rows("SELECT id,deveui,recorded_at,rain_mm_delta FROM device_data WHERE deveui IN ("+
		journalPlaceholders(len(args))+") AND recorded_at>=? AND recorded_at<? "+
		"AND rain_delta_status='ok' AND rain_mm_delta IS NOT NULL AND rain_mm_delta>=0 "+
		"ORDER BY deveui,recorded_at,id LIMIT "+strconv.Itoa(jweRawLimit+1), append(args, from, to)...)
	if err != nil {
		return missing, err
	}
	var samples []jweSample
	seen := map[string]bool{}
	for _, row := range rows {
		eui := jweEUIText(row.Get("deveui"))
		at, err := jweInstant(row.Get("recorded_at"))
		if err != nil {
			return missing, err
		}
		value := jweFinite64(row.Get("rain_mm_delta"))
		key := eui + "\x00" + jsdate.ISOString(at)
		if eui == "" || math.IsNaN(value) || value < 0 || seen[key] {
			continue
		}
		seen[key] = true
		samples = append(samples, jweSample{eui, at, value})
	}
	if len(rows) > jweRawLimit {
		missing.reason = "provenance_unavailable"
		return missing, nil
	}
	// Subject first, then a zone or selected gauge, then a shared one.
	tier := func(d jweSourceDevice) int {
		switch {
		case subject != "" && d.eui == subject:
			return 0
		case d.direct || d.rainSelected:
			return 1
		}
		return 2
	}
	priority := func(d jweSourceDevice) int {
		switch d.kind {
		case "AQUASCOPE_LORAIN":
			return 0
		case "SENSECAP_S2120":
			return 1
		}
		return 2
	}
	candidates = slices.DeleteFunc(candidates, func(d jweSourceDevice) bool {
		return !slices.ContainsFunc(samples, func(s jweSample) bool { return s.eui == d.eui })
	})
	if len(candidates) == 0 {
		return missing, nil
	}
	selected := slices.MinFunc(candidates, func(a, b jweSourceDevice) int {
		if n := tier(a) - tier(b); n != 0 {
			return n
		}
		if a.rainSelected != b.rainSelected {
			if a.rainSelected {
				return -1
			}
			return 1
		}
		if n := priority(a) - priority(b); n != 0 {
			return n
		}
		return strings.Compare(a.eui, b.eui)
	})
	samples = slices.DeleteFunc(samples, func(s jweSample) bool { return s.eui != selected.eui })
	sum := 0.0
	for _, s := range samples {
		sum += s.value
	}
	latest := samples[len(samples)-1].at
	coverage, _ := jweCoverage(jweTimes(samples), start, end)
	return jweRecord{value: jsvalue.Num(historyRound(sum)), unit: "mm", device: selected.eui, key: "rain_mm_delta",
		observedAt: jsdate.ISOString(latest), statistic: "sum", start: from, end: to, samples: len(samples),
		coverage: coverage, status: "available", quality: "valid", age: jsvalue.Num(jweAge(latest, end))}, nil
}

// jweValve is the valve state at one instant from the latest expectation.
func (j journalWrite) jweValve(zone jweZone, at time.Time) (jweRecord, error) {
	end, start := jsdate.ISOString(at), jsdate.ISOString(at.Add(-24*time.Hour))
	none := jweMissing("state", "valve_actuation_expectations", start, end)
	none.statistic = "historical_state"
	id := jweArg(jsvalue.Num(zone.zoneID))
	row, found, err := j.row("WITH assigned AS ("+
		"SELECT deveui,COUNT(*) AS assignment_count,MIN(valve_channel) AS only_channel "+
		"FROM zone_valve_assignments WHERE zone_id=? GROUP BY deveui"+
		") "+
		"SELECT vae.*,"+
		"CASE WHEN vae.valve_channel IS NOT NULL THEN vae.valve_channel "+
		"WHEN assigned.assignment_count=1 THEN assigned.only_channel ELSE NULL END "+
		"AS resolved_valve_channel,"+
		"CASE WHEN vae.valve_channel IS NULL AND assigned.assignment_count>1 "+
		"THEN 1 ELSE 0 END AS ambiguous_valve_channel "+
		"FROM valve_actuation_expectations AS vae "+
		"JOIN devices AS d ON d.deveui=vae.device_eui "+
		"LEFT JOIN assigned ON assigned.deveui=vae.device_eui "+
		"WHERE d.deleted_at IS NULL AND d.user_id=? AND d.gateway_device_eui=? "+
		"AND vae.commanded_at<=? AND ("+
		"vae.zone_id=? OR EXISTS ("+
		"SELECT 1 FROM zone_valve_assignments AS match_assignment "+
		"WHERE match_assignment.zone_id=? "+
		"AND match_assignment.deveui=vae.device_eui "+
		"AND (vae.valve_channel IS NULL "+
		"OR match_assignment.valve_channel=vae.valve_channel)"+
		")"+
		") "+
		"ORDER BY vae.commanded_at DESC,vae.expectation_id DESC LIMIT 1",
		id, jweArg(jsvalue.Num(zone.userID)), zone.gateway, end, id, id)
	if err != nil || !found {
		return none, err
	}
	source := "valve_actuation_expectations"
	if channel := jweFinite64(row.Get("resolved_valve_channel")); !math.IsNaN(channel) {
		source += ":" + jsnum.String(jsnum.Round(channel))
	}
	device := jweEUIText(row.Get("device_eui"))
	unknown := jweRecord{unit: "state", device: device, key: source, statistic: "historical_state", start: start, end: end,
		samples: 1, quality: "unknown", reason: "unknown"}
	state := func(value string, observed time.Time, quality string) jweRecord {
		return jweFresh(jweRecord{value: jsvalue.Str(value), unit: "state", device: device, key: source,
			statistic: "historical_state", start: start, end: end, samples: 1, quality: quality}, observed, at)
	}
	stamp := func(column string) (*time.Time, error) {
		if !row.Get(column).Truthy() {
			return nil, nil
		}
		v, err := jweInstant(row.Get(column))
		return &v, err
	}
	opened, err := stamp("observed_open_at")
	if err != nil {
		return none, err
	}
	closed, err := stamp("observed_close_at")
	if err != nil {
		return none, err
	}
	reportOnly := recentActuationRow{command: storedOfJS(row.Get("command_id")),
		transport: storedOfJS(row.Get("transport_json"))}.reportOnly()
	if reportOnly {
		if closed != nil && !closed.After(at) {
			return state("CLOSED", *closed, "observed"), nil
		}
		if opened != nil && !opened.After(at) && closed == nil {
			return state("OPEN", *opened, "observed"), nil
		}
		return unknown, nil
	}
	commanded, err := jweInstant(row.Get("commanded_at"))
	if err != nil {
		return none, err
	}
	expected, err := jweInstant(row.Get("expected_close_at"))
	if err != nil {
		return none, err
	}
	if jweNumber(row.Get("ambiguous_valve_channel")) == 1 {
		return unknown, nil
	}
	reconciliation, _ := jweString(row.Get("reconciliation_state"))
	if closed != nil && !closed.After(at) {
		return state("CLOSED", *closed, "observed"), nil
	}
	if opened != nil && !opened.After(at) {
		if (closed != nil && at.Before(*closed)) ||
			(closed == nil && reconciliation == "OBSERVED_RUNNING" && at.Before(expected)) {
			return state("OPEN", *opened, "observed"), nil
		}
	}
	if reconciliation == "CANCELLED" {
		return unknown, nil
	}
	if at.Before(expected) {
		return state("OPEN", commanded, "expected"), nil
	}
	return unknown, nil
}

func (j journalWrite) jweSnapshot(zone jweZone, devices []jweSourceDevice, subject string, at time.Time) (map[string]jweRecord, error) {
	channels := map[string]jweRecord{}
	if err := j.jwePointRecords(devices, at, channels); err != nil {
		return nil, err
	}
	rain, err := j.jweRain(devices, subject, at.Add(-24*time.Hour), at)
	if err != nil {
		return nil, err
	}
	valve, err := j.jweValve(zone, at)
	channels["rain_24h"], channels["valve_state"] = rain, valve
	return channels, err
}

func jweOrdered(channels map[string]jweRecord) jsvalue.Value {
	fields := make([]jsvalue.Field, len(jweChannelOrder))
	for i, key := range jweChannelOrder {
		fields[i] = jsvalue.Property(key, channels[key].json())
	}
	return jsvalue.Obj(fields...)
}

// jweOperation aggregates the channels over the duration of the entry, from
// the source the end (else the start) snapshot chose.
func (j journalWrite) jweOperation(devices []jweSourceDevice, subject string, atStart, atEnd map[string]jweRecord,
	start, end time.Time) (map[string]jweRecord, error) {
	type selection struct {
		channel  jweChannel
		eui, key string
		source   *jweSourceDevice
	}
	var selections []selection
	var order []string
	fields := map[string][]string{}
	for _, c := range jweChannels {
		record := atEnd[c.key]
		if record.device == "" {
			record = atStart[c.key]
		}
		pick := selection{channel: c, eui: record.device, key: c.primary}
		if record.key != "" && (record.key == c.primary || record.key == c.fallback) {
			pick.key = record.key
		}
		if i := slices.IndexFunc(devices, func(d jweSourceDevice) bool { return d.eui == pick.eui }); i >= 0 {
			pick.source = &devices[i]
			eui := devices[i].sqlEUI
			if fields[eui] == nil {
				order = append(order, eui)
			}
			if !slices.Contains(fields[eui], pick.key) {
				fields[eui] = append(fields[eui], pick.key)
			}
		}
		selections = append(selections, pick)
	}
	from, to := jsdate.ISOString(start), jsdate.ISOString(end)
	var rows []jsvalue.Value
	overflow := false
	if len(order) != 0 {
		var columns, predicates []string
		args := []any{from, to}
		for _, eui := range order {
			terms := make([]string, len(fields[eui]))
			for i, field := range fields[eui] {
				terms[i] = field + " IS NOT NULL"
				if !slices.Contains(columns, field) {
					columns = append(columns, field)
				}
			}
			predicates = append(predicates, "(deveui=? AND ("+strings.Join(terms, " OR ")+"))")
			args = append(args, eui)
		}
		var err error
		rows, err = j.rows("SELECT id,deveui,recorded_at,"+strings.Join(columns, ",")+" FROM device_data "+
			"WHERE recorded_at>=? AND recorded_at<? AND ("+strings.Join(predicates, " OR ")+") "+
			"ORDER BY deveui,recorded_at,id LIMIT "+strconv.Itoa(jweRawLimit+1), args...)
		if err != nil {
			return nil, err
		}
		if len(rows) > jweRawLimit {
			rows, overflow = nil, true
		}
	}
	times := make([]time.Time, len(rows))
	for i, row := range rows {
		at, err := jweInstant(row.Get("recorded_at"))
		if err != nil {
			return nil, err
		}
		times[i] = at
	}
	// Buckets are fixed spans from the start of the window.
	bucket := int64(7 * 24 * 60 * 60 * 1000)
	if seconds := jweSeconds(start, end); seconds <= 15*60 {
		bucket = 15 * 60 * 1000
	} else if seconds <= 60*60 {
		bucket = 60 * 60 * 1000
	}
	channels := map[string]jweRecord{}
	for _, pick := range selections {
		c := pick.channel
		record := jweMissing(c.unit, pick.key, from, to)
		record.device, record.statistic = pick.eui, "mean"
		if c.key == "wind_direction" {
			record.statistic = "circular_mean"
		}
		var samples []jweSample
		if !overflow && pick.source != nil {
			for i, row := range rows {
				value := jweFinite64(row.Get(pick.key))
				if jweEUIText(row.Get("deveui")) == pick.eui && !math.IsNaN(value) &&
					!times[i].Before(start) && times[i].Before(end) {
					samples = append(samples, jweSample{pick.eui, times[i], value})
				}
			}
		}
		if overflow {
			record.reason = "provenance_unavailable"
		}
		if len(samples) == 0 {
			channels[c.key] = record
			continue
		}
		latest := samples[len(samples)-1].at
		slices.SortStableFunc(samples, func(a, b jweSample) int { return a.at.Compare(b.at) })
		value := math.NaN()
		record.reason = ""
		if c.key == "wind_direction" {
			sine, cosine := 0.0, 0.0
			for _, s := range samples {
				radians := s.value * math.Pi / 180
				sine += math.Sin(radians)
				cosine += math.Cos(radians)
			}
			if math.Abs(sine) < 1e-12 && math.Abs(cosine) < 1e-12 {
				record.reason = "indeterminate_direction"
			} else {
				degrees := math.Atan2(sine, cosine) * 180 / math.Pi
				value = historyRound(math.Mod(degrees+360, 360))
			}
		} else {
			weighted := 0.0
			for first := 0; first < len(samples); {
				index := (samples[first].at.UnixMilli() - start.UnixMilli()) / bucket
				sum, last := 0.0, first
				for ; last < len(samples) && (samples[last].at.UnixMilli()-start.UnixMilli())/bucket == index; last++ {
					sum += samples[last].value
				}
				mean := sum / float64(last-first)
				// Canonical tension keeps full precision.
				if c.unit != "kPa" {
					mean = historyRound(mean)
				}
				weighted += float64(mean * float64(last-first))
				first = last
			}
			value = historyRound(weighted / float64(len(samples)))
		}
		record.coverage, record.quality = jweCoverage(jweTimes(samples), start, end)
		record.observedAt, record.samples = jsdate.ISOString(latest), len(samples)
		record.age = jsvalue.Num(jweAge(latest, end))
		record.status = "unavailable"
		if !math.IsNaN(value) {
			record.value, record.status = jsvalue.Num(value), "available"
		}
		channels[c.key] = record
	}
	rain, err := j.jweRain(devices, subject, start, end)
	if err != nil {
		return nil, err
	}
	valve := atEnd["valve_state"]
	valve.statistic, valve.start, valve.end = "historical_state", from, to
	channels["rain_24h"], channels["valve_state"] = rain, valve
	return channels, nil
}

func jweGeneratorHash() (string, error) {
	p := jsvalue.Property
	channels := make([]jsvalue.Value, len(jweChannelOrder))
	for i, key := range jweChannelOrder {
		channels[i] = jsvalue.Str(key)
	}
	text, err := canon.Canonicalize(jsvalue.Obj(
		p("name", jsvalue.Str("osi-journal-context")), p("version", jsvalue.Num(1)),
		p("point_snapshot_reference", jsvalue.Str("occurred_start")),
		p("point_lookback_seconds", jsvalue.Num(jweDaySeconds)),
		p("duration_snapshot_reference", jsvalue.Str("occurred_end")),
		p("duration_semantics", jsvalue.Str("end_snapshot_plus_operation_window")),
		p("channels", jsvalue.Arr(channels...))))
	if err != nil {
		return "", jweInternal()
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:]), nil
}

// jweBuildContext is buildContext for a zone-linked plot.
func (j journalWrite) jweBuildContext(plot jwePlot, device jsvalue.Value, occurrence jweOccurrence) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	start, err := jweInstant(jsvalue.Str(occurrence.start.instant))
	if err != nil {
		return none, err
	}
	zone := jweZone{zoneID: jweNumber(plot.zoneID), userID: plot.userID, gateway: jsvalue.Upper(jsvalue.Trim(plot.gateway))}
	subject := jweEUIText(device)
	devices, err := j.jweSourceDevices(zone)
	if err != nil {
		return none, err
	}
	channels, err := j.jweSnapshot(zone, devices, subject, start)
	if err != nil {
		return none, err
	}
	duration := jsvalue.Nil()
	if occurrence.end != nil && occurrence.end.instant != occurrence.start.instant {
		end, err := jweInstant(jsvalue.Str(occurrence.end.instant))
		if err != nil {
			return none, err
		}
		atEnd, err := j.jweSnapshot(zone, devices, subject, end)
		if err != nil {
			return none, err
		}
		window, err := j.jweOperation(devices, subject, channels, atEnd, start, end)
		if err != nil {
			return none, err
		}
		duration = jsvalue.Obj(
			jsvalue.Property("end_channels", jweOrdered(atEnd)),
			jsvalue.Property("operation_window", jweOrdered(window)))
	}
	hash, err := jweGeneratorHash()
	if err != nil {
		return none, err
	}
	subjectValue := jsvalue.Nil()
	if subject != "" {
		subjectValue = jsvalue.Str(subject)
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("schema_version", jsvalue.Num(1)), p("generator_name", jsvalue.Str("osi-journal-context")),
		p("generator_version", jsvalue.Num(1)), p("generator_contract_sha256", jsvalue.Str(hash)),
		p("plot_uuid", plot.plotUUID), p("zone_uuid", plot.zoneUUID), p("subject_device", subjectValue),
		p("occurred_start", jsvalue.Str(occurrence.start.instant)), p("occurred_end", occurrence.endValue()),
		p("channels", jweOrdered(channels)), p("duration", duration)), nil
}

// jweGeneratedContext is the stored context_json, shared by batch members of
// the same zone and time apart from their plot.
func (j journalWrite) jweGeneratedContext(plot jwePlot, device jsvalue.Value, occurrence jweOccurrence,
	cache map[string]jsvalue.Value) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	if jweNil(plot.zoneID) || jweNil(plot.zoneUUID) {
		return jsvalue.Nil(), nil
	}
	key, err := jsvalue.Stringify(jsvalue.Arr(plot.zoneID, plot.zoneUUID, jweNullable(device),
		jsvalue.Str(occurrence.start.instant), occurrence.endValue()))
	if err != nil {
		return none, jweInternal()
	}
	built, cached := cache[string(key)]
	if !cached {
		if built, err = j.jweBuildContext(plot, device, occurrence); err != nil {
			return none, err
		}
		if cache != nil {
			cache[string(key)] = built
		}
	}
	out := jweClone(built)
	jweSet(&out, "plot_uuid", plot.plotUUID)
	encoded, err := jsvalue.Stringify(out)
	if err != nil {
		return none, jweInternal()
	}
	if len(encoded) > 64*1024 {
		return none, jweTooLarge("Generated journal context exceeds the 64 KiB limit")
	}
	return jsvalue.Str(string(encoded)), nil
}
