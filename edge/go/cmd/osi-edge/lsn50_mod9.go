package main

// Dragino LSN50 MOD9 rain and flow counters: the flows' Decode LSN50, Apply
// Config (MOD9 branch), LSN50 Normalize + Write and Aggregate Zone Rain/Flow
// nodes. Counter read, device_data row, rain observation and zone days are one
// transaction, so a failed uplink leaves no counter baseline and can be heard
// again. The dendrometer modes are lsn50_dendro.go.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const lsn50MMPerTip = 0.2

// lsn50Frame is one MOD9 uplink; a value the frame does not give is nullish.
type lsn50Frame struct {
	eui, uplinkKey string
	// timestamp is the uplink time before the writer's clamp. The counter
	// baseline and the flow day use it, the stored row does not.
	timestamp string
	now       time.Time

	temperature, battery, rainCount, flowCount                  jsvalue.Value
	rainTips, rainMm, rainPerHour, rainPer10Min, rainToday      jsvalue.Value
	flowPulses, flowLiters, flowPerMin, flowPer10Min, flowToday jsvalue.Value
	interval                                                    jsvalue.Value
	rainStatus, flowStatus                                      string

	observationID int64
}

// The history lane calls this handler serially in broker arrival order.
func (b *backend) ingestLSN50Mod9(ctx context.Context, uplink ingest.Uplink) error {
	return b.ingestLSN50Mod9At(ctx, uplink, time.UnixMilli(time.Now().UnixMilli()))
}

func (b *backend) ingestLSN50Mod9At(ctx context.Context, uplink ingest.Uplink, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	frame, err := b.lsn50Mod9Uplink(ctx, uplink, now)
	if err != nil || frame == nil {
		return err
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	if err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		stored, err := writeLSN50Mod9(ctx, tx, frame)
		if err != nil || !stored {
			return err
		}
		if err := projectLSN50Frame(ctx, tx, frame); err != nil {
			return fmt.Errorf("zone aggregation: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("rolled back: %w", err)
	}
	return nil
}

// lsn50Mod9Uplink reads one uplink; nil is an uplink this writer does not own.
func (b *backend) lsn50Mod9Uplink(ctx context.Context, uplink ingest.Uplink, now time.Time) (*lsn50Frame, error) {
	read, err := readLSN50Uplink(uplink.Payload)
	if err != nil || read == nil {
		return nil, err
	}
	event, eui, raw := read.event, read.eui, read.raw
	// The frame's own mode wins over the configured one.
	mode := read.mode
	if mode == 0 {
		row, err := b.zoneEnvRow(ctx, "SELECT COALESCE(device_mode, 1) AS device_mode FROM devices WHERE deveui = ? LIMIT 1", eui)
		if err != nil {
			return nil, fmt.Errorf("device mode: %w", err)
		}
		if configured := row.Get("device_mode"); configured.Truthy() && configured.MustNumber() == 9 {
			mode = 9
		}
	}
	// No in-memory replay hint: the uplink key on device_data settles replays, so
	// a rolled back uplink is stored when it returns.
	if mode != 9 {
		return nil, nil
	}

	stamp, err := read.stamp(now)
	if err != nil {
		return nil, err
	}
	frame := &lsn50Frame{eui: eui, uplinkKey: ingest.EventKey("lsn50", event), timestamp: jsdate.ISOString(stamp), now: now,
		temperature: jsvalue.Nil(), battery: jsvalue.Nil(), rainCount: jsvalue.Nil(), flowCount: jsvalue.Nil(),
		rainTips: jsvalue.Nil(), rainMm: jsvalue.Nil(), rainPerHour: jsvalue.Nil(), rainPer10Min: jsvalue.Nil(), rainToday: jsvalue.Nil(),
		flowPulses: jsvalue.Nil(), flowLiters: jsvalue.Nil(), flowPerMin: jsvalue.Nil(), flowPer10Min: jsvalue.Nil(), flowToday: jsvalue.Nil(),
		interval: jsvalue.Nil(), rainStatus: "missing_current", flowStatus: "missing_current"}

	switch {
	case len(raw) >= 17:
		count := func(i int) jsvalue.Value {
			return jsvalue.Num(float64(uint32(raw[i])<<24 | uint32(raw[i+1])<<16 | uint32(raw[i+2])<<8 | uint32(raw[i+3])))
		}
		frame.temperature, frame.battery = read.temperature(), read.word(0)
		frame.rainCount, frame.flowCount = count(9), count(13)
	default:
		// A short frame keeps what the codec or the leading bytes give.
		object := event.Get("object")
		frame.temperature, frame.battery = kiwiFinite(object.Get("TempC1")), kiwiFinite(object.Get("BatV"))
		if len(raw) >= 7 {
			if frame.temperature.Kind == jsvalue.Null {
				frame.temperature = read.temperature()
			}
			if frame.battery.Kind == jsvalue.Null {
				frame.battery = read.word(0)
			}
		}
	}
	return frame, nil
}

// lsn50Number is Number(value) || 0.
func lsn50Number(value jsvalue.Value) float64 {
	if zoneEnvNullish(value) {
		return 0
	}
	if n := value.MustNumber(); !math.IsNaN(n) {
		return n
	}
	return 0
}

// lsn50Round is roundTo of osi-dendro-helper; scale is 10 to the decimals.
func lsn50Round(n, scale float64) jsvalue.Value {
	return jsvalue.Num(jsnum.Round(float64(n*scale)) / scale)
}

// lsn50CounterStep is computeCounterDelta; a null interval is invalid.
func lsn50CounterStep(current, previous, interval jsvalue.Value) (delta jsvalue.Value, status string) {
	switch {
	case zoneEnvNullish(current):
		return jsvalue.Nil(), "missing_current"
	case zoneEnvNullish(previous):
		return jsvalue.Nil(), "missing_previous_count"
	case zoneEnvNullish(interval):
		return jsvalue.Nil(), "invalid_interval"
	case current.MustNumber() < previous.MustNumber():
		return jsvalue.Nil(), "counter_reset"
	}
	return jsvalue.Num(current.MustNumber() - previous.MustNumber()), "ok"
}

// deriveLSN50Counters differences both counters against the latest earlier
// counter row. A frame at or before a stored one counts nothing.
func deriveLSN50Counters(ctx context.Context, tx *farmConn, f *lsn50Frame) error {
	const counterRow = " AND (rain_count_cumulative IS NOT NULL OR flow_count_cumulative IS NOT NULL) ORDER BY recorded_at "
	previous, err := rainRow(ctx, tx, `SELECT recorded_at, rain_count_cumulative, flow_count_cumulative FROM device_data
		WHERE deveui = ? AND recorded_at < ?`+counterRow+"DESC LIMIT 1", f.eui, f.timestamp)
	if err != nil {
		return err
	}
	future, err := rainRow(ctx, tx, "SELECT recorded_at FROM device_data WHERE deveui = ? AND recorded_at >= ?"+counterRow+"ASC LIMIT 1",
		f.eui, f.timestamp)
	if err != nil {
		return err
	}
	// date(recorded_at, 'localtime') of the process zone, as a window.
	at, _ := rainInstant(jsvalue.Str(f.timestamp))
	location := dailyScheduleLocation()
	dayStart := historyLocalDayStart(time.UnixMilli(at), location)
	dayEnd := historyLocalDayStart(time.UnixMilli(dayStart+26*3600000), location)
	today, err := rainRow(ctx, tx, `SELECT COALESCE(SUM(rain_mm_delta), 0) AS rain, COALESCE(SUM(flow_liters_delta), 0) AS flow
		FROM device_data WHERE deveui = ? AND recorded_at < ? AND julianday(recorded_at) >= julianday(?)
		AND julianday(recorded_at) < julianday(?)`, f.eui, f.timestamp, rainISO(dayStart), rainISO(dayEnd))
	if err != nil {
		return err
	}

	switch {
	case future.Truthy():
		status := "out_of_order"
		if future.Get("recorded_at").MustString() == f.timestamp {
			status = "duplicate_timestamp"
		}
		f.rainStatus, f.flowStatus = status, status
	case !previous.Truthy():
		f.rainStatus, f.flowStatus = "first_sample", "first_sample"
	default:
		f.interval = s2120Seconds(previous.Get("recorded_at"), jsvalue.Str(f.timestamp))
		f.rainTips, f.rainStatus = lsn50CounterStep(f.rainCount, previous.Get("rain_count_cumulative"), f.interval)
		f.flowPulses, f.flowStatus = lsn50CounterStep(f.flowCount, previous.Get("flow_count_cumulative"), f.interval)
		if f.rainStatus == "ok" {
			f.rainMm = lsn50Round(float64(f.rainTips.Num*lsn50MMPerTip), 10)
			f.rainPerHour = lsn50Round(float64(f.rainMm.Num/f.interval.Num)*3600, 1000)
			f.rainPer10Min = lsn50Round(float64(f.rainMm.Num/f.interval.Num)*600, 100)
		}
		if f.flowStatus == "ok" {
			// One pulse is one litre.
			f.flowLiters = f.flowPulses
			f.flowPerMin = lsn50Round(float64(f.flowLiters.Num/f.interval.Num)*60, 1000)
			f.flowPer10Min = lsn50Round(float64(f.flowLiters.Num/f.interval.Num)*600, 100)
		}
	}
	f.rainToday = lsn50Round(lsn50Number(today.Get("rain"))+lsn50Number(f.rainMm), 10)
	f.flowToday = lsn50Round(lsn50Number(today.Get("flow"))+lsn50Number(f.flowLiters), 100)
	return nil
}

// writeLSN50Mod9 is "LSN50 Normalize + Write". It reports false for a replay.
func writeLSN50Mod9(ctx context.Context, tx *farmConn, f *lsn50Frame) (bool, error) {
	counted := !zoneEnvNullish(f.rainCount)
	if counted {
		if err := deriveLSN50Counters(ctx, tx, f); err != nil {
			return false, err
		}
	}
	recordedAt := lsn50RecordedAt(f.eui, f.timestamp, f.now)

	row, err := tx.ExecContext(ctx, `INSERT INTO device_data (deveui, recorded_at, ext_temperature_c, bat_v, rain_count_cumulative,
		rain_tips_delta, rain_mm_delta, rain_mm_per_hour, rain_mm_per_10min, rain_mm_today, rain_delta_status, flow_count_cumulative,
		flow_pulses_delta, flow_liters_delta, flow_liters_per_min, flow_liters_per_10min, flow_liters_today, flow_delta_status,
		counter_interval_seconds, lsn50_mode_code, lsn50_mode_label, lsn50_mode_observed_at, uplink_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 9, 'MOD9', ?, ?)
		ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING`,
		f.eui, recordedAt, rainArg(f.temperature), rainArg(f.battery), rainArg(f.rainCount), rainArg(f.rainTips), rainArg(f.rainMm),
		rainArg(f.rainPerHour), rainArg(f.rainPer10Min), rainArg(f.rainToday), f.rainStatus, rainArg(f.flowCount),
		rainArg(f.flowPulses), rainArg(f.flowLiters), rainArg(f.flowPerMin), rainArg(f.flowPer10Min), rainArg(f.flowToday),
		f.flowStatus, rainArg(f.interval), f.timestamp, rainTextArg(f.uplinkKey))
	if err != nil {
		return false, err
	}
	if inserted, err := row.RowsAffected(); err != nil || inserted == 0 {
		return false, err
	}
	deviceDataID, err := row.LastInsertId()
	if err != nil {
		return false, err
	}
	if counted {
		if f.observationID, err = captureLSN50Observation(ctx, tx, f, deviceDataID, recordedAt); err != nil {
			return false, err
		}
	}
	return true, nil
}

// lsn50Timezone is the zone resolveTimezone of osi-rain answers in.
func lsn50Timezone(raw jsvalue.Value) string {
	return rainZoneName(raw.OrEmpty().MustString())
}

// captureLSN50Observation records the counter's rain attribution, the gauge
// switch and the zones it served, with the row it belongs to.
func captureLSN50Observation(ctx context.Context, tx *farmConn, f *lsn50Frame, deviceDataID int64, recordedAt string) (int64, error) {
	device, err := rainRow(ctx, tx, `SELECT d.type_id, d.rain_gauge_enabled, d.irrigation_zone_id AS zone_id, iz.zone_uuid, iz.timezone
		FROM devices d LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
		WHERE d.deveui = ? AND d.deleted_at IS NULL`, f.eui)
	if err != nil {
		return 0, err
	}
	if !device.Truthy() || jsvalue.Upper(device.Get("type_id").OrEmpty().MustString()) != rainLSN50Type {
		return 0, errors.New("MOD9 rain attribution snapshot was not captured")
	}
	rows, err := rainRows(ctx, tx, `SELECT iz.id AS zone_id, iz.zone_uuid, iz.timezone FROM irrigation_zones iz WHERE iz.deleted_at IS NULL
		AND (iz.id = (SELECT d.irrigation_zone_id FROM devices d WHERE d.deveui = ? AND d.deleted_at IS NULL)
		OR iz.id IN (SELECT w.zone_id FROM weather_station_zones w WHERE w.deveui = ?)) ORDER BY iz.id`, f.eui, f.eui)
	if err != nil {
		return 0, err
	}
	p := jsvalue.Property
	orNull := func(value jsvalue.Value) jsvalue.Value {
		if value.Truthy() {
			return value
		}
		return jsvalue.Nil()
	}
	zones := make([]jsvalue.Value, len(rows))
	snapshots := make([]jsvalue.Value, len(rows))
	for i, row := range rows {
		zones[i] = jsvalue.Num(row.Get("zone_id").MustNumber())
		snapshots[i] = jsvalue.Obj(p("zone_id", zones[i]), p("zone_uuid", orNull(row.Get("zone_uuid"))),
			p("timezone", jsvalue.Str(lsn50Timezone(row.Get("timezone")))))
	}

	delta := lsn50Number(f.rainMm)
	accepted := f.rainStatus == "ok" && !zoneEnvNullish(f.rainMm) && delta >= 0
	seconds := lsn50Number(f.interval)
	end, parsed := rainInstant(jsvalue.Str(recordedAt))
	basis, measuredStart, measuredEnd := "unknown", jsvalue.Nil(), jsvalue.Nil()
	if accepted && seconds > 0 && parsed {
		basis = "protocol_verified"
		measuredStart, measuredEnd = jsvalue.Str(rainISO(end-int64(float64(seconds*1000)))), jsvalue.Str(rainISO(end))
	}
	amount, status, reasons := jsvalue.Nil(), "not_additive", []string{f.rainStatus}
	if accepted {
		amount, status, reasons = jsvalue.Num(delta), "accepted", nil
	}
	frame := jsvalue.Obj(p("rain_count_cumulative", f.rainCount), p("rain_mm_delta", amount),
		p("rain_delta_status", jsvalue.Str(f.rainStatus)), p("counter_interval_seconds", jsvalue.Num(seconds)))
	config := rainJSON(jsvalue.Obj(p("frame", frame), p("zones", jsvalue.Arr(zones...)), p("zone_snapshots", jsvalue.Arr(snapshots...)),
		p("rain_gauge_enabled", jsvalue.Bool(lsn50Number(device.Get("rain_gauge_enabled")) == 1))))
	digest := sha256.Sum256([]byte(rainCanonicalJSON(jsvalue.Obj(
		p("deveui", jsvalue.Str(f.eui)), p("recordedAt", jsvalue.Str(recordedAt)), p("frame", frame)))))

	timezone := "UTC"
	switch {
	case device.Get("timezone").Truthy():
		timezone = lsn50Timezone(device.Get("timezone"))
	case len(rows) > 0:
		timezone = lsn50Timezone(rows[0].Get("timezone"))
	}
	observation, err := tx.ExecContext(ctx, `INSERT INTO rain_observations (device_data_id, deveui, instrument_type, payload_digest,
		received_at, measured_start, measured_end, interval_basis, frame_kind, amount_mm, status, quality_reasons, config_json,
		zone_id, zone_uuid, timezone, source_policy_version) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'counter', ?, ?, ?, ?, ?, ?, ?, ?)`,
		deviceDataID, f.eui, rainLSN50Type, hex.EncodeToString(digest[:]), recordedAt, rainArg(measuredStart), rainArg(measuredEnd),
		basis, rainArg(amount), status, rainTexts(reasons), config, rainArg(device.Get("zone_id")),
		rainArg(orNull(device.Get("zone_uuid"))), timezone, rainPolicyVersion)
	if err != nil {
		return 0, err
	}
	return observation.LastInsertId()
}

// recomputeLSN50PreviousDay closes the farm day of the counter frame before
// this one, whether or not this frame carries rain or flow.
func recomputeLSN50PreviousDay(ctx context.Context, tx *farmConn, f *lsn50Frame, instrument rainInstrument) error {
	current, err := rainRow(ctx, tx, `SELECT d.recorded_at FROM rain_observations o JOIN device_data d ON d.id = o.device_data_id
		WHERE o.id = ? AND o.deveui = ? AND o.instrument_type = ?`, f.observationID, f.eui, rainLSN50Type)
	if err != nil || !current.Truthy() {
		return err
	}
	previous, err := rainRow(ctx, tx, `SELECT o.config_json, d.recorded_at AS device_recorded_at FROM device_data d
		JOIN rain_observations o ON o.device_data_id = d.id AND o.instrument_type = ? WHERE d.deveui = ?
		AND d.rain_count_cumulative IS NOT NULL AND d.recorded_at < ? ORDER BY d.recorded_at DESC, d.id DESC LIMIT 1`,
		rainLSN50Type, f.eui, current.Get("recorded_at").MustString())
	if err != nil || !previous.Truthy() {
		return err
	}
	config := rainStoredJSON(previous.Get("config_json"))
	enabled, snapshots := config.Get("rain_gauge_enabled"), config.Get("zone_snapshots")
	if enabled.Kind != jsvalue.Boolean || !enabled.Bool || snapshots.Kind != jsvalue.Array {
		return nil
	}
	before, beforeOK := rainInstant(previous.Get("device_recorded_at"))
	after, afterOK := rainInstant(current.Get("recorded_at"))
	if !beforeOK || !afterOK {
		return errors.New("zone day window requires a valid instant")
	}
	for _, zone := range snapshots.List {
		id := zone.Get("zone_id").MustNumber()
		if id != math.Trunc(id) || math.IsInf(id, 0) {
			continue
		}
		timezone := lsn50Timezone(zone.Get("timezone"))
		date, _, _ := rainDayWindow(before, timezone)
		if currentDate, _, _ := rainDayWindow(after, timezone); currentDate == date {
			continue
		}
		if _, err := computeRainInstrumentDay(ctx, tx, f.eui, date, timezone, instrument, f.now.UnixMilli()); err != nil {
			return err
		}
		if err := recomputeRainZoneDay(ctx, tx, id, date, "reassessed", 0, 0, f.now.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

// projectLSN50Frame is "Aggregate Zone Rain/Flow": rain follows the
// observation's snapshot, flow follows the device's current zone.
func projectLSN50Frame(ctx context.Context, tx *farmConn, f *lsn50Frame) error {
	now := f.now.UnixMilli()
	flowAvailable := f.flowStatus == "ok" && !zoneEnvNullish(f.flowLiters)
	flow := 0.0
	if flowAvailable {
		flow = lsn50Number(f.flowLiters)
	}
	instrument, err := rainDeviceInstrument(ctx, tx, f.eui)
	if err != nil {
		return err
	}
	var observation jsvalue.Value
	if f.observationID > 0 {
		if observation, err = rainRow(ctx, tx, `SELECT id, received_at, status, config_json FROM rain_observations
			WHERE id = ? AND deveui = ? AND instrument_type = ?`, f.observationID, f.eui, rainLSN50Type); err != nil {
			return err
		}
	}
	if observation.Truthy() {
		if err := recomputeLSN50PreviousDay(ctx, tx, f, instrument); err != nil {
			return err
		}
	}
	zone, err := rainRow(ctx, tx, `SELECT d.irrigation_zone_id AS zone_id, iz.timezone FROM devices d
		JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
		WHERE d.deveui = ? AND d.deleted_at IS NULL`, f.eui)
	if err != nil {
		return err
	}
	current := func(id float64) bool { return zone.Truthy() && zone.Get("zone_id").MustNumber() == id }

	config := rainStoredJSON(observation.Get("config_json"))
	enabled, snapshots := config.Get("rain_gauge_enabled"), config.Get("zone_snapshots")
	rain := f.rainStatus == "ok" && !zoneEnvNullish(f.rainMm) && lsn50Number(f.rainMm) >= 0 && observation.Truthy() &&
		observation.Get("status").OrEmpty().MustString() == "accepted" && enabled.Kind == jsvalue.Boolean && enabled.Bool &&
		snapshots.Kind == jsvalue.Array
	flowWritten := false
	if rain {
		at, ok := rainInstant(observation.Get("received_at"))
		if !ok {
			return errors.New("zone day window requires a valid instant")
		}
		computed := map[[2]string]bool{}
		for _, saved := range snapshots.List {
			id := saved.Get("zone_id").MustNumber()
			if id != math.Trunc(id) || math.IsInf(id, 0) {
				continue
			}
			timezone := lsn50Timezone(saved.Get("timezone"))
			date, _, _ := rainDayWindow(at, timezone)
			if key := [2]string{date, timezone}; !computed[key] {
				computed[key] = true
				if _, err := computeRainInstrumentDay(ctx, tx, f.eui, date, timezone, instrument, now); err != nil {
					return err
				}
			}
			zoneFlow := 0.0
			if current(id) {
				zoneFlow, flowWritten = flow, true
			}
			if err := recomputeRainZoneDay(ctx, tx, id, date, "accepted", lsn50Number(f.rainMm), zoneFlow, now); err != nil {
				return err
			}
		}
	}
	if !zone.Truthy() || !flowAvailable || flowWritten {
		return nil
	}
	at, ok := rainInstant(jsvalue.Str(f.timestamp))
	if !ok {
		return errors.New("zone day window requires a valid instant")
	}
	date, _, _ := rainDayWindow(at, lsn50Timezone(zone.Get("timezone")))
	return recomputeRainZoneDay(ctx, tx, zone.Get("zone_id").MustNumber(), date, "flow", 0, flow, now)
}
