package main

// Instrument days, zone gauge selection and the zone-day projection of
// osi-rain (docs/contracts/rainfall/zone-day-projection.md), inside the
// writer's transaction. An instrument day is recomputed from the instrument's
// frames, never incremented. A zone uses at most one gauge per day, and that
// gauge may be an S2120, a LoRain or a local tip counter.

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

const (
	rainPolicyVersion = 1
	rainLSN50Type     = "DRAGINO_LSN50"
)

func rainRows(ctx context.Context, tx *farmConn, query string, args ...any) ([]jsvalue.Value, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rowsToValues(rows)
}

// rainRow is the first row, or an undefined value when there is none.
func rainRow(ctx context.Context, tx *farmConn, query string, args ...any) (jsvalue.Value, error) {
	rows, err := rainRows(ctx, tx, query, args...)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}

// rainInstant is Date.parse of a stored or derived timestamp, in milliseconds.
func rainInstant(value jsvalue.Value) (int64, bool) {
	if zoneEnvNullish(value) || (value.Kind == jsvalue.String && len(value.Text) == 0) {
		return 0, false
	}
	at, ok := jsdate.Parse(value.MustString(), dailyScheduleLocation())
	return at.UnixMilli(), ok
}

func rainISO(ms int64) string { return jsdate.ISOString(time.UnixMilli(ms)) }

// rainZoneName is the zone name osi-rain formats days in: the stored name when
// Intl accepts it, else UTC.
func rainZoneName(raw string) string {
	name := jsvalue.Trim(raw)
	if name == "" || jstimezone.Canonical(name) == "" {
		return "UTC"
	}
	return name
}

func rainDateKey(ms int64, timezone string) string {
	return time.UnixMilli(ms).In(jstimezone.Location(timezone)).Format("2006-01-02")
}

// rainDayWindow is the zone-local day that holds ms, [start, end). A day is 23
// to 25 hours long, so 26 hours after its start lies in the next one.
func rainDayWindow(ms int64, timezone string) (date string, start, end int64) {
	loc := jstimezone.Location(timezone)
	start = historyLocalDayStart(time.UnixMilli(ms), loc)
	end = historyLocalDayStart(time.UnixMilli(start+26*3600000), loc)
	return rainDateKey(ms, timezone), start, end
}

// rainDateWindow is the window of a zone-local date YYYY-MM-DD.
func rainDateWindow(day, timezone string) (start, end int64, err error) {
	date, err := time.Parse("2006-01-02", day)
	if err != nil {
		return 0, 0, fmt.Errorf("zone date window: %w", err)
	}
	probe := date.UnixMilli() + 12*3600000
	for i := 0; i < 3 && rainDateKey(probe, timezone) != day; i++ {
		if rainDateKey(probe, timezone) < day {
			probe += 12 * 3600000
		} else {
			probe -= 12 * 3600000
		}
	}
	_, start, end = rainDayWindow(probe, timezone)
	return start, end, nil
}

// rainFrame is one frame of an instrument day.
type rainFrame struct {
	receivedAt                 jsvalue.Value
	amount                     *float64
	status, intervalBasis      string
	measuredStart, measuredEnd jsvalue.Value
	devAddr                    string
	fCnt                       *float64
	reasons                    []string
	zones                      []float64
	hasZones                   bool // false for rows written without a zone snapshot
	hasZoneSnapshot            bool // local counter provenance
	rainGaugeEnabled           bool
}

func (f rainFrame) counted() bool { return f.status == "accepted" && f.amount != nil }

func rainStoredJSON(text jsvalue.Value) jsvalue.Value {
	if !text.Truthy() {
		return jsvalue.Obj()
	}
	parsed, err := jsvalue.Parse([]byte(text.MustString()))
	if err != nil || !parsed.Truthy() {
		return jsvalue.Obj()
	}
	return parsed
}

func rainIntegers(list []jsvalue.Value) []float64 {
	out := make([]float64, 0, len(list))
	for _, value := range list {
		if n := value.MustNumber(); n == math.Trunc(n) && !math.IsInf(n, 0) {
			out = append(out, n)
		}
	}
	return out
}

// rainObservationZones is the zone snapshot an observation was received under.
func rainObservationZones(row jsvalue.Value) []float64 {
	if zones := rainStoredJSON(row.Get("config_json")).Get("zones"); zones.Kind == jsvalue.Array {
		return rainIntegers(zones.List)
	}
	if zone := row.Get("zone_id"); !zoneEnvNullish(zone) {
		return []float64{zone.MustNumber()}
	}
	return []float64{}
}

func rainReasonList(text jsvalue.Value) []string {
	if !text.Truthy() {
		return nil
	}
	parsed, err := jsvalue.Parse([]byte(text.MustString()))
	if err != nil {
		return []string{"quality_reasons_unreadable"}
	}
	var out []string
	if parsed.Kind == jsvalue.Array {
		for _, reason := range parsed.List {
			out = append(out, reason.MustString())
		}
	}
	return out
}

func rainObservationFrame(row jsvalue.Value) rainFrame {
	text := func(key string) string {
		if value := row.Get(key); value.Truthy() {
			return value.MustString()
		}
		return ""
	}
	number := func(key string) *float64 {
		if value := row.Get(key); !zoneEnvNullish(value) {
			n := value.MustNumber()
			return &n
		}
		return nil
	}
	frame := rainFrame{
		receivedAt: row.Get("received_at"), status: text("status"), intervalBasis: text("interval_basis"),
		measuredStart: row.Get("measured_start"), measuredEnd: row.Get("measured_end"),
		devAddr: text("dev_addr"), fCnt: number("f_cnt"), reasons: rainReasonList(row.Get("quality_reasons")),
		zones: rainObservationZones(row), hasZones: true,
	}
	if frame.status == "accepted" {
		frame.amount = number("amount_mm")
	}
	return frame
}

// rainLegacyFrame is a rain row written before observations existed: what
// arrived, never a complete day.
func rainLegacyFrame(row jsvalue.Value) rainFrame {
	amount := row.Get("rain_mm_delta").MustNumber()
	return rainFrame{receivedAt: row.Get("recorded_at"), amount: &amount, status: "accepted", intervalBasis: "unknown",
		reasons: []string{"received_only"}}
}

// rainCounterRowFrame is a tip-counter row: its delta covers the time since the
// previous count.
func rainCounterRowFrame(row jsvalue.Value) rainFrame {
	status := row.Get("rain_delta_status").OrEmpty().MustString()
	delta := row.Get("rain_mm_delta")
	ok := status == "ok" && !zoneEnvNullish(delta)
	seconds := row.Get("counter_interval_seconds").MustNumber()
	end, parsed := rainInstant(row.Get("recorded_at"))
	verified := ok && seconds > 0 && !math.IsInf(seconds, 0) && parsed

	frame := rainFrame{receivedAt: row.Get("recorded_at"), status: "not_additive", intervalBasis: "unknown"}
	if ok {
		amount := delta.MustNumber()
		frame.status, frame.amount = "accepted", &amount
	} else {
		if status == "out_of_order" || status == "duplicate_timestamp" {
			frame.reasons = append(frame.reasons, "late_counter_frame")
		}
		if status == "" {
			status = "unknown_status"
		}
		frame.reasons = append(frame.reasons, status)
	}
	if verified {
		frame.intervalBasis = "protocol_verified"
		frame.measuredStart = jsvalue.Str(rainISO(end - int64(float64(seconds*1000))))
		frame.measuredEnd = jsvalue.Str(rainISO(end))
	}
	config := rainStoredJSON(row.Get("rain_config_json"))
	zones := config.Get("zones")
	if zones.Kind == jsvalue.Array {
		frame.zones, frame.hasZones = rainIntegers(zones.List), true
	}
	enabled := config.Get("rain_gauge_enabled")
	frame.hasZoneSnapshot = enabled.Kind == jsvalue.Boolean && zones.Kind == jsvalue.Array &&
		config.Get("zone_snapshots").Kind == jsvalue.Array
	frame.rainGaugeEnabled = enabled.Kind == jsvalue.Boolean && enabled.Bool
	return frame
}

var rainCoverageOrder = []string{"received_only", "build_unpinned", "frame_gap", "zone_provenance_unknown", "session_reset",
	"counter_reset", "late_counter_frame", "boundary_allocation", "config_change", "config_mismatch", "overlap_unqualified",
	"multi_block", "invalid_tips", "ambiguous_identity"}

var rainZoneReasonOrder = []string{"gauge_ambiguous", "no_gauge", "zone_reassigned", "timezone_invalid", "timezone_abbreviation"}

type rainReasons map[string]bool

func (set rainReasons) ordered() []string {
	out := []string{}
	for _, reason := range rainCoverageOrder {
		if set[reason] {
			out = append(out, reason)
		}
	}
	var other []string
	for reason := range set {
		if reason != "ongoing" && !slices.Contains(rainCoverageOrder, reason) && !slices.Contains(rainZoneReasonOrder, reason) {
			other = append(other, reason)
		}
	}
	slices.Sort(other)
	out = append(out, other...)
	if set["ongoing"] {
		out = append(out, "ongoing")
	}
	for _, reason := range rainZoneReasonOrder {
		if set[reason] {
			out = append(out, reason)
		}
	}
	return out
}

// coverage: a reason this list does not know blocks certification.
func (set rainReasons) coverage(ongoing bool) string {
	partial := false
	for reason := range set {
		switch reason {
		case "alarm_event", "duplicate", "identity_conflict", "no_rain_sensor", "ongoing", "timezone_abbreviation":
		case "frame_gap", "session_reset", "counter_reset", "first_sample", "cumulative_baseline", "missing_previous_count",
			"zone_reassigned":
			partial = true
		default:
			return "unknown"
		}
	}
	switch {
	case partial:
		return "partial"
	case ongoing:
		return "complete_so_far"
	}
	return "complete"
}

type rainAssessment struct {
	amount, received *float64
	coverage         string
	reasons          []string
	acceptedCount    int
	observedCutoff   string
}

func rainSum(frames []rainFrame) *float64 {
	if len(frames) == 0 {
		return nil
	}
	total := 0.0
	for _, frame := range frames {
		total += *frame.amount
	}
	total = rainRound(total)
	return &total
}

// assessRainDay assesses one farm day of one instrument. kind "interval" is
// LoRain (continuity by fCnt and devAddr); a cumulative register's delta covers
// the time since its previous reading. cutoff is set for a day that has not
// ended. A day is complete only when one unbroken chain bounds it on both
// sides and no non-zero interval crosses a boundary.
func assessRainDay(interval bool, frames []rainFrame, start, end int64, cutoff *int64) rainAssessment {
	type timed struct {
		frame rainFrame
		at    int64
	}
	var sorted []timed
	for _, frame := range frames {
		if at, ok := rainInstant(frame.receivedAt); ok {
			sorted = append(sorted, timed{frame, at})
		}
	}
	slices.SortStableFunc(sorted, func(a, b timed) int { return cmp.Compare(a.at, b.at) })
	var before, after *timed
	var inWindow []timed
	for i := range sorted {
		switch x := &sorted[i]; {
		case x.at < start:
			before = x
		case x.at < end:
			inWindow = append(inWindow, *x)
		case after == nil:
			after = x
		}
	}
	ongoing := cutoff != nil && *cutoff < end
	reasons := rainReasons{}
	var accepted []rainFrame
	observed := ""
	for _, x := range inWindow {
		if x.frame.counted() {
			accepted = append(accepted, x.frame)
			observed = rainISO(x.at)
		}
	}
	out := rainAssessment{received: rainSum(accepted), acceptedCount: len(accepted), observedCutoff: observed}

	if len(inWindow) == 0 && (before == nil || after == nil) {
		reasons["frame_gap"] = true
		if ongoing {
			reasons["ongoing"] = true
		}
		out.coverage, out.reasons = "unknown", reasons.ordered()
		out.acceptedCount = 0
		return out
	}

	if before == nil || (after == nil && !ongoing) {
		reasons["frame_gap"] = true
	}
	tail := []timed{}
	if after != nil && !ongoing {
		tail = append(tail, *after)
	}
	closing := append(slices.Clone(inWindow), tail...)
	var chain []timed
	if before != nil {
		chain = append(chain, *before)
	}
	chain = append(chain, closing...)
	if interval {
		for i := 1; i < len(chain); i++ {
			p, c := chain[i-1].frame, chain[i].frame
			switch {
			case p.devAddr != "" && c.devAddr != "" && p.devAddr != c.devAddr:
				reasons["session_reset"] = true
			case p.fCnt != nil && c.fCnt != nil && *p.fCnt == math.Trunc(*p.fCnt) && *c.fCnt == math.Trunc(*c.fCnt):
				if *c.fCnt < *p.fCnt {
					reasons["session_reset"] = true
				} else if *c.fCnt > *p.fCnt+1 {
					reasons["frame_gap"] = true
				}
			}
		}
	}

	// What each frame of the day, and the frame that closes it, says itself.
	for _, x := range closing {
		for _, reason := range x.frame.reasons {
			reasons[reason] = true
		}
		if x.frame.status == "ambiguous_identity" && interval {
			reasons["ambiguous_identity"] = true
		}
	}

	// Verified intervals wholly inside the day count; a non-zero interval across
	// a boundary cannot be split.
	amount := 0.0
	firstRain := slices.IndexFunc(inWindow, func(x timed) bool { return x.frame.amount != nil })
	for i, x := range closing {
		if !x.frame.counted() || *x.frame.amount == 0 {
			continue
		}
		from, fromOK := rainInstant(x.frame.measuredStart)
		to, toOK := rainInstant(x.frame.measuredEnd)
		if x.frame.intervalBasis != "protocol_verified" || !fromOK || !toOK {
			if i == firstRain || i >= len(inWindow) {
				reasons["boundary_allocation"] = true
			}
			continue
		}
		if (from < start && to > start) || (from < end && to > end) {
			reasons["boundary_allocation"] = true
		} else if from >= start && to <= end {
			amount += *x.frame.amount
		}
	}

	if ongoing {
		reasons["ongoing"] = true
	}
	out.coverage, out.reasons = reasons.coverage(ongoing), reasons.ordered()
	if out.coverage == "complete" || out.coverage == "complete_so_far" {
		amount = rainRound(amount)
		out.amount = &amount
	}
	return out
}

type rainInstrument struct {
	typeID, source       string
	interval, deviceData bool
}

func rainInstrumentOf(typeID string) rainInstrument {
	switch kind := jsvalue.Upper(typeID); kind {
	case zoneRainLoRainType:
		return rainInstrument{typeID: kind, source: "aquascope_lorain", interval: true}
	case zoneRainS2120Type:
		return rainInstrument{typeID: kind, source: "sensecap_s2120"}
	case "":
		return rainInstrument{typeID: rainLSN50Type, source: "local_gauge", deviceData: true}
	default:
		return rainInstrument{typeID: kind, source: "local_gauge", deviceData: true}
	}
}

func rainDeviceInstrument(ctx context.Context, tx *farmConn, eui string) (rainInstrument, error) {
	row, err := rainRow(ctx, tx, "SELECT type_id FROM devices WHERE deveui = ? ORDER BY deleted_at IS NOT NULL LIMIT 1", eui)
	if err == nil && !row.Truthy() {
		row, err = rainRow(ctx, tx, "SELECT instrument_type AS type_id FROM rain_observations WHERE deveui = ? ORDER BY id DESC LIMIT 1", eui)
	}
	if err != nil {
		return rainInstrument{}, err
	}
	return rainInstrumentOf(row.Get("type_id").OrEmpty().MustString()), nil
}

// loadRainFrames reads the last frame before the window, every frame in it and
// the first frame after it.
func loadRainFrames(ctx context.Context, tx *farmConn, eui string, instrument rainInstrument, start, end string) ([]rainFrame, error) {
	var columns, from, order, descending string
	var args []any
	convert := rainObservationFrame
	stamp := "received_at"
	if instrument.deviceData {
		columns = "dd.recorded_at, dd.rain_mm_delta, dd.rain_delta_status, dd.counter_interval_seconds, o.config_json AS rain_config_json"
		from = `FROM device_data dd LEFT JOIN rain_observations o ON o.id = (SELECT ro.id FROM rain_observations ro WHERE ro.device_data_id = dd.id
			AND ro.instrument_type = ? ORDER BY ro.id DESC LIMIT 1) WHERE dd.deveui = ? AND dd.rain_count_cumulative IS NOT NULL`
		args = []any{rainLSN50Type, eui}
		stamp, order, descending = "dd.recorded_at", "dd.recorded_at", "dd.recorded_at DESC"
		convert = rainCounterRowFrame
	} else {
		columns = "*"
		from = "FROM rain_observations WHERE deveui = ? AND instrument_type = ?"
		// A weather-only S2120 frame carries no rain.
		if instrument.typeID == zoneRainS2120Type {
			from += " AND frame_kind IN ('counter','ordinary')"
		}
		args = []any{eui, instrument.typeID}
		order, descending = "received_at, id", "received_at DESC, id DESC"
	}
	query := "SELECT " + columns + " " + from + " AND " + stamp
	before, err := rainRows(ctx, tx, query+" < ? ORDER BY "+descending+" LIMIT 1", append(slices.Clone(args), start)...)
	if err != nil {
		return nil, err
	}
	inside, err := rainRows(ctx, tx, query+" >= ? AND "+stamp+" < ? ORDER BY "+order, append(slices.Clone(args), start, end)...)
	if err != nil {
		return nil, err
	}
	after, err := rainRows(ctx, tx, query+" >= ? ORDER BY "+order+" LIMIT 1", append(slices.Clone(args), end)...)
	if err != nil {
		return nil, err
	}
	var frames []rainFrame
	for _, row := range slices.Concat(before, inside, after) {
		frames = append(frames, convert(row))
	}
	if !instrument.deviceData {
		legacy, err := rainRows(ctx, tx, `SELECT dd.recorded_at, dd.rain_mm_delta FROM device_data dd WHERE dd.deveui = ? AND dd.rain_delta_status = 'ok'
			AND dd.rain_mm_delta IS NOT NULL AND dd.recorded_at >= ? AND dd.recorded_at < ?
			AND NOT EXISTS (SELECT 1 FROM rain_observations o WHERE o.device_data_id = dd.id) ORDER BY dd.recorded_at`, eui, start, end)
		if err != nil {
			return nil, err
		}
		for _, row := range legacy {
			frames = append(frames, rainLegacyFrame(row))
		}
	}
	return frames, nil
}

type rainInstrumentDay struct {
	assessment         rainAssessment
	inWindow, boundary []rainFrame
}

func rainNullable(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func rainTexts(list []string) string {
	values := make([]jsvalue.Value, len(list))
	for i, text := range list {
		values[i] = jsvalue.Str(text)
	}
	return rainJSON(jsvalue.Arr(values...))
}

// computeRainInstrumentDay assesses and stores one instrument day. A day that
// has not ended is assessed against its latest counted frame.
func computeRainInstrumentDay(ctx context.Context, tx *farmConn, eui, date, timezone string, instrument rainInstrument, now int64) (rainInstrumentDay, error) {
	var day rainInstrumentDay
	timezone = rainZoneName(timezone)
	start, end, err := rainDateWindow(date, timezone)
	if err != nil {
		return day, err
	}
	frames, err := loadRainFrames(ctx, tx, eui, instrument, rainISO(start), rainISO(end))
	if err != nil {
		return day, err
	}
	latest := start
	for _, frame := range frames {
		at, ok := rainInstant(frame.receivedAt)
		if !ok || at < start || at >= end {
			day.boundary = append(day.boundary, frame)
			continue
		}
		day.inWindow = append(day.inWindow, frame)
		if frame.counted() {
			latest = max(latest, at)
		}
	}
	var cutoff *int64
	if now < end {
		cutoff = &latest
	}
	day.assessment = assessRainDay(instrument.interval, frames, start, end, cutoff)
	a := day.assessment
	_, err = tx.ExecContext(ctx, `INSERT INTO rain_instrument_days (deveui, date, timezone, amount_mm, received_mm, coverage, reasons,
		accepted_count, observed_cutoff, policy_version, computed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(deveui, date, timezone) DO UPDATE SET amount_mm = excluded.amount_mm, received_mm = excluded.received_mm,
		coverage = excluded.coverage, reasons = excluded.reasons, accepted_count = excluded.accepted_count,
		observed_cutoff = excluded.observed_cutoff, policy_version = excluded.policy_version, computed_at = excluded.computed_at
		WHERE rain_instrument_days.amount_mm IS NOT excluded.amount_mm OR rain_instrument_days.received_mm IS NOT excluded.received_mm
		OR rain_instrument_days.coverage IS NOT excluded.coverage OR rain_instrument_days.reasons IS NOT excluded.reasons
		OR rain_instrument_days.accepted_count IS NOT excluded.accepted_count
		OR rain_instrument_days.observed_cutoff IS NOT excluded.observed_cutoff
		OR rain_instrument_days.policy_version IS NOT excluded.policy_version`,
		eui, date, timezone, rainNullable(a.amount), rainNullable(a.received), a.coverage, rainTexts(a.reasons),
		a.acceptedCount, rainTextArg(a.observedCutoff), rainPolicyVersion, rainISO(now))
	return day, err
}

// rainGaugeZones are the live zones a gauge serves now: its own and its
// weather-station zones.
func rainGaugeZones(ctx context.Context, tx *farmConn, eui string) ([]float64, error) {
	rows, err := rainRows(ctx, tx, `SELECT iz.id AS zone_id FROM irrigation_zones iz WHERE iz.deleted_at IS NULL AND (
		iz.id = (SELECT d.irrigation_zone_id FROM devices d WHERE d.deveui = ? AND d.deleted_at IS NULL)
		OR iz.id IN (SELECT w.zone_id FROM weather_station_zones w WHERE w.deveui = ?)) ORDER BY iz.id`, eui, eui)
	zones := make([]float64, len(rows))
	for i, row := range rows {
		zones[i] = row.Get("zone_id").MustNumber()
	}
	return zones, err
}

// rainZone is loadZone: a live zone's timezone as resolveTimezone reads it.
func rainZone(ctx context.Context, tx *farmConn, id float64) (zone deviceTimezone, found bool, err error) {
	row, err := rainRow(ctx, tx, "SELECT id, timezone, deleted_at FROM irrigation_zones WHERE id = ?", id)
	if err != nil || !row.Truthy() || row.Get("deleted_at").Truthy() {
		return zone, false, err
	}
	raw := row.Get("timezone")
	stored := sql.NullString{Valid: !zoneEnvNullish(raw)}
	if stored.Valid {
		stored.String = raw.MustString()
	}
	zone, _ = resolveTimezone(stored)
	return zone, true, nil
}

// selectRainGauge is selectZoneGauge for one day: the operator's selection
// while it is a candidate, else the only candidate. The candidates include the
// gauges whose accepted observations of the day were received under this zone.
func selectRainGauge(ctx context.Context, tx *farmConn, zoneID float64, start, end string) (state, eui, typeID string, err error) {
	candidates, err := zoneRainCandidates(ctx, tx, zoneID)
	if err != nil {
		return "", "", "", err
	}
	snapshot, err := rainRows(ctx, tx, `SELECT DISTINCT d.deveui, d.type_id FROM devices d
		CROSS JOIN rain_observations o ON o.deveui = d.deveui AND o.received_at >= ? AND o.received_at < ?
		WHERE d.deleted_at IS NULL AND ((d.type_id IN ('AQUASCOPE_LORAIN','SENSECAP_S2120') AND o.status = 'accepted')
		OR (d.type_id = 'DRAGINO_LSN50' AND o.instrument_type = 'DRAGINO_LSN50' AND json_extract(o.config_json, '$.rain_gauge_enabled') = 1))
		AND (o.zone_id = ? OR CASE WHEN json_valid(o.config_json) THEN EXISTS (SELECT 1 FROM json_each(o.config_json, '$.zones') j
		WHERE j.value = ?) ELSE 0 END)`, start, end, zoneID, zoneID)
	if err != nil {
		return "", "", "", err
	}
	// Snapshot-only gauges rank after every gauge the zone has now.
	var moved []zoneRainCandidate
	for _, row := range snapshot {
		candidate := zoneRainCandidate{
			eui:    jsvalue.Upper(jsvalue.Trim(row.Get("deveui").OrEmpty().MustString())),
			typeID: jsvalue.Upper(row.Get("type_id").OrEmpty().MustString()),
		}
		same := func(c zoneRainCandidate) bool { return c.eui == candidate.eui }
		if !slices.ContainsFunc(candidates, same) && !slices.ContainsFunc(moved, same) {
			moved = append(moved, candidate)
		}
	}
	slices.SortStableFunc(moved, func(a, b zoneRainCandidate) int {
		return cmp.Or(cmp.Compare(zoneRainTypePriority(a.typeID), zoneRainTypePriority(b.typeID)), jscollate.Compare(a.eui, b.eui))
	})
	candidates = append(candidates, moved...)

	explicit, err := rainRow(ctx, tx, "SELECT selected_deveui FROM zone_rain_source WHERE zone_id = ?", zoneID)
	if err != nil {
		return "", "", "", err
	}
	state, selected, _, _ := zoneRainSelection(candidates, jsvalue.Upper(jsvalue.Trim(explicit.Get("selected_deveui").OrEmpty().MustString())))
	if state != "selected" {
		return state, "", "", nil
	}
	eui = selected.MustString()
	for _, candidate := range candidates {
		if candidate.eui == eui {
			typeID = candidate.typeID
			break
		}
	}
	return state, eui, typeID, nil
}

type rainProjection struct {
	amount, received *float64
	coverage, source string
	eui              string
	reasons          []string
}

// projectRainZoneDay is the selected instrument's day restricted to the
// observations received under this zone, with the zone's own reasons. It
// returns nil for a zone that is not live.
func projectRainZoneDay(ctx context.Context, tx *farmConn, zoneID float64, date string, now int64) (*rainProjection, error) {
	zone, found, err := rainZone(ctx, tx, zoneID)
	if err != nil || !found {
		return nil, err
	}
	zoneReasons := rainReasons{}
	switch zone.basis {
	case "invalid":
		zoneReasons["timezone_invalid"] = true
	case "abbreviation":
		zoneReasons["timezone_abbreviation"] = true
	}
	start, end, err := rainDateWindow(date, zone.timezone)
	if err != nil {
		return nil, err
	}
	state, eui, typeID, err := selectRainGauge(ctx, tx, zoneID, rainISO(start), rainISO(end))
	if err != nil {
		return nil, err
	}
	if state != "selected" {
		if state == "ambiguous" {
			zoneReasons["gauge_ambiguous"] = true
		} else {
			zoneReasons["no_gauge"] = true
		}
		return &rainProjection{coverage: "unknown", source: "none", reasons: zoneReasons.ordered()}, nil
	}
	instrument := rainInstrumentOf(typeID)
	day, err := computeRainInstrumentDay(ctx, tx, eui, date, zone.timezone, instrument, now)
	if err != nil {
		return nil, err
	}
	a := day.assessment
	out := &rainProjection{amount: a.amount, received: a.received, coverage: a.coverage, source: instrument.source, eui: eui}
	reasons := rainReasons{}
	for _, reason := range a.reasons {
		reasons[reason] = true
	}
	var accepted, own []rainFrame
	for _, frame := range day.inWindow {
		if frame.counted() {
			accepted = append(accepted, frame)
		}
	}
	downgrade := func() {
		if out.coverage == "complete" || out.coverage == "complete_so_far" {
			out.coverage = "partial"
		}
	}
	if instrument.typeID == rainLSN50Type {
		// A counter proves a zero only when every frame of the day has durable
		// ownership and gauge-enable snapshots. Legacy rows stay unknown.
		for _, frame := range accepted {
			if frame.hasZoneSnapshot && frame.rainGaugeEnabled && slices.Contains(frame.zones, zoneID) {
				own = append(own, frame)
			}
		}
		unknown, enabled, disabled, inZone := false, false, false, false
		zoneStates := map[string]bool{}
		var first []float64
		snapshots := 0
		for _, frame := range slices.Concat(day.inWindow, day.boundary) {
			if !frame.hasZoneSnapshot {
				unknown = true
				continue
			}
			if snapshots == 0 {
				first = frame.zones
			}
			snapshots++
			enabled = enabled || frame.rainGaugeEnabled
			disabled = disabled || !frame.rainGaugeEnabled
			inZone = inZone || slices.Contains(frame.zones, zoneID)
			sorted := slices.Clone(frame.zones)
			slices.Sort(sorted)
			zoneStates[fmt.Sprint(sorted)] = true
		}
		changed := enabled && disabled
		noGauge := snapshots > 0 && !enabled
		reassigned := false
		if len(zoneStates) > 1 {
			if inZone {
				reassigned = true
			} else {
				noGauge = true
			}
		} else if snapshots > 0 && !slices.Contains(first, zoneID) {
			noGauge = true
		}
		if len(own) < len(accepted) || unknown || changed || noGauge || reassigned {
			if unknown {
				zoneReasons["zone_provenance_unknown"] = true
			}
			if changed {
				reasons["config_change"] = true
			}
			if noGauge {
				zoneReasons["no_gauge"] = true
			}
			if reassigned {
				zoneReasons["zone_reassigned"] = true
			}
			out.received, out.amount = rainSum(own), nil
			if unknown || changed || noGauge || len(own) == 0 {
				out.coverage = "unknown"
			} else {
				downgrade()
			}
		}
	} else if !instrument.deviceData {
		// Move day: count only what was received under this zone; certify neither zone.
		for _, frame := range accepted {
			if !frame.hasZones || slices.Contains(frame.zones, zoneID) {
				own = append(own, frame)
			}
		}
		if len(own) < len(accepted) {
			zoneReasons["zone_reassigned"] = true
			out.received, out.amount = rainSum(own), nil
			if len(own) == 0 {
				out.coverage = "unknown"
			} else {
				downgrade()
			}
		}
	}
	if zone.basis == "invalid" {
		out.coverage, out.amount = "unknown", nil
	}
	for reason := range zoneReasons {
		reasons[reason] = true
	}
	if out.coverage != "complete" {
		out.amount = nil
	}
	out.reasons = reasons.ordered()
	return out, nil
}

var rainProjectedFields = []string{"rainfall_mm", "rain_source", "rain_coverage", "rain_selected_deveui",
	"rain_policy_version", "rain_quality_reasons", "rain_received_mm"}

func rainSameValue(a, b jsvalue.Value) bool {
	if zoneEnvNullish(a) || zoneEnvNullish(b) {
		return zoneEnvNullish(a) == zoneEnvNullish(b)
	}
	if a.Kind == jsvalue.Number || b.Kind == jsvalue.Number {
		return a.MustNumber() == b.MustNumber()
	}
	return a.MustString() == b.MustString()
}

// recomputeRainZoneDay writes one zone day. A change of a projected field
// increments sync_version once; no change writes nothing. trigger is
// "accepted", "flow" or "reassessed": only the first two create a row or
// re-project a legacy one. A zero never takes over a day another source owns,
// and a flow write re-projects a legacy day only when no amount is lost.
// flowLiters is the flow-meter volume the same write adds.
func recomputeRainZoneDay(ctx context.Context, tx *farmConn, zoneID float64, date, trigger string, amount, flowLiters float64, now int64) error {
	p, err := projectRainZoneDay(ctx, tx, zoneID, date, now)
	if err != nil || p == nil {
		return err
	}
	number := func(value *float64) jsvalue.Value {
		if value == nil {
			return jsvalue.Nil()
		}
		return jsvalue.Num(*value)
	}
	eui := jsvalue.Nil()
	if p.eui != "" {
		eui = jsvalue.Str(p.eui)
	}
	projected := []jsvalue.Value{number(p.amount), jsvalue.Str(p.source), jsvalue.Str(p.coverage), eui,
		jsvalue.Num(rainPolicyVersion), jsvalue.Str(rainTexts(p.reasons)), number(p.received)}
	args := make([]any, len(projected))
	for i, value := range projected {
		args[i] = rainArg(value)
	}

	row, err := rainRow(ctx, tx, "SELECT * FROM zone_daily_environment WHERE zone_id = ? AND date = ?", zoneID, date)
	if err != nil {
		return err
	}
	if !row.Truthy() {
		if trigger != "accepted" && trigger != "flow" {
			return nil
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO zone_daily_environment (zone_id, date, flow_liters, computed_at, "+
			strings.Join(rainProjectedFields, ", ")+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			append([]any{zoneID, date, flowLiters, rainISO(now)}, args...)...)
		return err
	}
	applyRain := true
	if zoneEnvNullish(row.Get("rain_coverage")) {
		source := row.Get("rain_source")
		other := source.Truthy() && source.MustString() != "none" && source.MustString() != p.source
		switch trigger {
		case "accepted":
			applyRain = !other || amount > 0
		case "flow":
			rainfall := row.Get("rainfall_mm")
			applyRain = !other && (zoneEnvNullish(rainfall) || (p.received != nil && *p.received >= rainfall.MustNumber()))
		default:
			applyRain = false
		}
	}
	var set []string
	var values []any
	changed := false
	if applyRain {
		for i, field := range rainProjectedFields {
			changed = changed || !rainSameValue(projected[i], row.Get(field))
			set = append(set, field+" = ?")
		}
		values = args
	}
	if flowLiters != 0 {
		total := 0.0
		if previous := row.Get("flow_liters"); !zoneEnvNullish(previous) {
			if n := previous.MustNumber(); !math.IsNaN(n) {
				total = n
			}
		}
		total = rainRound(total + flowLiters)
		changed = changed || !rainSameValue(jsvalue.Num(total), row.Get("flow_liters"))
		set = append(set, "flow_liters = ?")
		values = append(values, total)
	}
	if !changed {
		return nil
	}
	computed := now
	if previous, ok := rainInstant(row.Get("computed_at")); ok && previous >= now {
		computed = previous + 1
	}
	_, err = tx.ExecContext(ctx, "UPDATE zone_daily_environment SET "+strings.Join(set, ", ")+
		", computed_at = ?, sync_version = sync_version + 1 WHERE zone_id = ? AND date = ?",
		append(values, rainISO(computed), zoneID, date)...)
	return err
}

type rainDayItem struct {
	receivedAt, trigger string
	zones               []float64
	amount              float64
}

// recomputeRainDays recomputes the instrument days and zone days the stored
// frames touched. A gauge without a zone gets its UTC day.
func recomputeRainDays(ctx context.Context, tx *farmConn, eui string, items []rainDayItem, now int64) error {
	instrument, err := rainDeviceInstrument(ctx, tx, eui)
	if err != nil {
		return err
	}
	type instrumentDay struct{ date, timezone string }
	type zoneDay struct {
		zone          float64
		date, trigger string
		amount        float64
	}
	var instruments []instrumentDay
	var zones []zoneDay
	addInstrument := func(day instrumentDay) {
		if !slices.Contains(instruments, day) {
			instruments = append(instruments, day)
		}
	}
	for _, item := range items {
		at, ok := rainInstant(jsvalue.Str(item.receivedAt))
		if !ok {
			return fmt.Errorf("zone day window requires a valid instant")
		}
		if len(item.zones) == 0 {
			date, _, _ := rainDayWindow(at, "UTC")
			addInstrument(instrumentDay{date, "UTC"})
		}
		for _, id := range item.zones {
			zone, found, err := rainZone(ctx, tx, id)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			date, _, _ := rainDayWindow(at, zone.timezone)
			addInstrument(instrumentDay{date, zone.timezone})
			next := zoneDay{id, date, item.trigger, item.amount}
			i := slices.IndexFunc(zones, func(z zoneDay) bool { return z.zone == id && z.date == date })
			switch {
			case i < 0:
				zones = append(zones, next)
			case next.trigger == "accepted" && (zones[i].trigger != "accepted" || next.amount > zones[i].amount):
				zones[i] = next
			}
		}
	}
	for _, day := range instruments {
		if _, err := computeRainInstrumentDay(ctx, tx, eui, day.date, day.timezone, instrument, now); err != nil {
			return err
		}
	}
	for _, day := range zones {
		if err := recomputeRainZoneDay(ctx, tx, day.zone, day.date, day.trigger, day.amount, 0, now); err != nil {
			return err
		}
	}
	return nil
}
