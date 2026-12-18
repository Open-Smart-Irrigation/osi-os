package main

// SenseCAP S2120 ingest: the flows' s2120-ingest-fn and ingestS2120Uplink of
// osi-rain, the one S2120 writer. Identity claim, counter read, device_data
// row, observation row and zone days are one transaction.
//
// Measurement 4213 is cumulative rain in mm (firmware v2.0+) and is differenced
// as a counter. Measurement 4113 is intensity in mm/h: it is stored as the rain
// rate and is an interval amount only for a device without a counter baseline
// whose uplinks are ten minutes apart.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	s2120LegacyWindowSeconds    = 600
	s2120LegacyToleranceSeconds = 60
	s2120CounterBaseline        = "cumulative_baseline"
)

const s2120DeviceSQL = `SELECT d.deveui, d.type_id, d.irrigation_zone_id AS zone_id, iz.zone_uuid, iz.timezone AS zone_timezone,
	(SELECT iz2.timezone FROM weather_station_zones w JOIN irrigation_zones iz2 ON iz2.id = w.zone_id AND iz2.deleted_at IS NULL
	WHERE w.deveui = d.deveui ORDER BY w.zone_id LIMIT 1) AS station_timezone
	FROM devices d LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
	WHERE d.deveui = ? AND d.deleted_at IS NULL`

// Zones an S2120 reports rain to: its weather-station assignments, else the
// zone it is installed in.
const s2120StationZonesSQL = `SELECT wsz.zone_id, iz.zone_uuid, COALESCE(iz.timezone, 'UTC') AS timezone FROM weather_station_zones wsz
	LEFT JOIN irrigation_zones iz ON iz.id = wsz.zone_id WHERE wsz.deveui = ? ORDER BY wsz.zone_id`

const s2120DeviceZoneSQL = `SELECT d.irrigation_zone_id AS zone_id, iz.zone_uuid, COALESCE(iz.timezone, 'UTC') AS timezone FROM devices d
	LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id WHERE d.deveui = ? AND d.irrigation_zone_id IS NOT NULL AND d.deleted_at IS NULL`

// A rain row of the device: a stored counter or rate whose identity is known.
const s2120RainRow = `(rain_gauge_cumulative_mm IS NOT NULL OR rain_mm_per_hour IS NOT NULL) AND rain_delta_status IS NOT 'ambiguous_identity'`

// The history lane calls this handler serially in broker arrival order.
type s2120Ingest struct {
	mu sync.Mutex
	// baseline caches, per DevEUI, the recorded_at of the device's first
	// cumulative_baseline row; "" is a lookup that found none. The lookup scans
	// the device's history, so it is not repeated for every uplink.
	baseline map[string]string
}

func (s *s2120Ingest) cached(eui string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	marker, ok := s.baseline[eui]
	return marker, ok
}

func (s *s2120Ingest) remember(eui, marker string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baseline == nil {
		s.baseline = make(map[string]string)
	}
	s.baseline[eui] = marker
}

func (s *s2120Ingest) forget(eui string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.baseline, eui)
}

// rainUplinkIdentity is observationIdentity. An empty eventID or devAddr is
// stored as NULL.
type rainUplinkIdentity struct {
	eui, eventID, devAddr, receivedAt, digest string
	fCnt                                      jsvalue.Value
}

func (s *s2120Ingest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	if !event.Truthy() || !info.Truthy() {
		return nil
	}
	eui := jsvalue.Upper(info.Get("devEui").OrEmpty().MustString())
	if eui == "" {
		return nil
	}
	// Every uplink reaches this handler; only an S2120 opens a write transaction.
	var typeID storedValue
	err = b.db.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE deveui = ? AND deleted_at IS NULL", eui).Scan(&typeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("device lookup: %w", err)
	}
	if !typeID.is(zoneRainS2120Type) {
		return nil
	}

	now := time.UnixMilli(time.Now().UnixMilli())
	id := rainIdentity(eui, event, now)
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		return s.store(ctx, tx, id, event, now)
	})
	if err != nil {
		// The transaction may have cached a baseline it did not keep.
		s.forget(id.eui)
		return fmt.Errorf("rolled back: %w", err)
	}
	return nil
}

func rainIdentity(eui string, event jsvalue.Value, now time.Time) rainUplinkIdentity {
	id := rainUplinkIdentity{eui: jsvalue.Upper(jsvalue.Trim(eui)), fCnt: jsvalue.Nil()}
	if value := event.Get("deduplicationId"); value.Truthy() {
		id.eventID = value.MustString()
	}
	if value := event.Get("devAddr"); value.Truthy() {
		id.devAddr = jsvalue.Lower(jsvalue.Trim(value.MustString()))
	}
	if value := event.Get("fCnt"); !zoneEnvNullish(value) && !(value.Kind == jsvalue.String && len(value.Text) == 0) {
		if n := value.MustNumber(); n == math.Trunc(n) && !math.IsInf(n, 0) {
			id.fCnt = jsvalue.Num(n)
		}
	}

	// An absent, implausible or future timestamp reads as the receipt time.
	stamp := now
	if value := event.Get("time"); !zoneEnvNullish(value) && !(value.Kind == jsvalue.String && len(value.Text) == 0) {
		parsed, ok := parseRecordedAtMs(jsvalue.Str(value.MustString()))
		if ok {
			parsed = time.UnixMilli(parsed.UnixMilli())
			if !parsed.Before(kiwiTimestampFloor) && !parsed.After(now.Add(time.Hour)) {
				stamp = parsed
			}
		}
	}
	id.receivedAt = jsdate.ISOString(stamp)

	data := event.Get("data")
	body := ""
	if !zoneEnvNullish(data) && !(data.Kind == jsvalue.String && len(data.Text) == 0) {
		body = data.MustString()
	} else {
		object := event.Get("object")
		if !object.Truthy() {
			object = jsvalue.Obj()
		}
		body = rainCanonicalJSON(object)
	}
	digest := sha256.Sum256([]byte(event.Get("fPort").MustString() + ":" + body))
	id.digest = hex.EncodeToString(digest[:])
	return id
}

// rainCanonicalJSON is osi-rain's canonicalJson: object keys in UTF-16 order.
func rainCanonicalJSON(value jsvalue.Value) string {
	switch value.Kind {
	case jsvalue.Array:
		parts := make([]string, len(value.List))
		for i, member := range value.List {
			parts[i] = rainCanonicalJSON(member)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case jsvalue.Object:
		fields := slices.Clone(value.Fields)
		slices.SortStableFunc(fields, func(a, b jsvalue.Field) int { return slices.Compare(a.Key, b.Key) })
		parts := make([]string, len(fields))
		for i, field := range fields {
			key := jsvalue.Value{Kind: jsvalue.String, Text: field.Key}
			parts[i] = rainJSON(key) + ":" + rainCanonicalJSON(field.Value)
		}
		return "{" + strings.Join(parts, ",") + "}"
	case jsvalue.Undefined:
		return "null"
	}
	return rainJSON(value)
}

func rainJSON(value jsvalue.Value) string {
	text, err := jsvalue.Stringify(value)
	if err != nil {
		panic(err)
	}
	return string(text)
}

// rainArg binds a JSON value as node-sqlite3 binds it.
func rainArg(value jsvalue.Value) any {
	switch value.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return nil
	case jsvalue.Number:
		return value.Num
	case jsvalue.String:
		return string(utf16.Decode(value.Text))
	}
	return value.MustNumber()
}

func rainTextArg(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// rainNumber is finiteOrNull for a value that is neither null nor absent.
func rainNumber(value jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(value) {
		return jsvalue.Nil()
	}
	n := value.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}

func rainRound(n float64) float64 {
	return jsnum.Round(float64(n*1000)) / 1000
}

type s2120Measurements struct {
	temperature, humidity, light, pressure jsvalue.Value
	windSpeed, windDirection, windGust, uv jsvalue.Value
	cumulative, rate, battery              jsvalue.Value
}

// parseS2120Measurements flattens the decoded message groups by measurementId;
// codec versions have used object.messages and object.data.messages.
func parseS2120Measurements(object jsvalue.Value) s2120Measurements {
	values := make(map[string]jsvalue.Value)
	for _, source := range []jsvalue.Value{object.Get("messages"), object.Get("data").Get("messages")} {
		if source.Kind != jsvalue.Array {
			continue
		}
		for _, group := range source.List {
			members := []jsvalue.Value{group}
			if group.Kind == jsvalue.Array {
				members = group.List
			}
			for _, m := range members {
				if id := m.Get("measurementId"); !zoneEnvNullish(id) {
					values[id.MustString()] = m.Get("measurementValue")
				}
				if battery := m.Get("Battery(%)"); battery.Kind == jsvalue.Number {
					values["bat_pct"] = battery
				}
			}
		}
	}

	// finiteOrNull reads '' as null; numericOrNull reads it as 0.
	counter := func(key string) jsvalue.Value {
		value := values[key]
		if value.Kind == jsvalue.String && len(value.Text) == 0 {
			return jsvalue.Nil()
		}
		return rainNumber(value)
	}
	pressure := jsvalue.Nil()
	// Number(null) is 0 and Number(undefined) is NaN.
	if n := values["4101"].MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
		if n > 2000 {
			n /= 100
		}
		pressure = jsvalue.Num(n)
	}
	battery := values["4103"]
	if zoneEnvNullish(battery) {
		battery = values["bat_pct"]
	}
	return s2120Measurements{
		temperature: rainNumber(values["4097"]), humidity: rainNumber(values["4098"]),
		light: rainNumber(values["4099"]), pressure: pressure,
		windSpeed: rainNumber(values["4105"]), windDirection: rainNumber(values["4104"]),
		windGust: rainNumber(values["4191"]), uv: rainNumber(values["4190"]),
		cumulative: counter("4213"), rate: counter("4113"), battery: rainNumber(battery),
	}
}

// s2120Rain holds the rain fields of one uplink; unset values are null.
type s2120Rain struct {
	status                             string
	delta, per10, interval             jsvalue.Value
	previousAt, previousMm, difference jsvalue.Value
	late                               bool
}

func emptyS2120Rain(status string) s2120Rain {
	null := jsvalue.Nil()
	return s2120Rain{status: status, delta: null, per10: null, interval: null, previousAt: null, previousMm: null, difference: null}
}

// s2120CounterStep is the 4213 step from the previous counter row.
func s2120CounterStep(previous jsvalue.Value, current float64) (status string, delta jsvalue.Value) {
	if previous.Kind == jsvalue.Null {
		return "first_sample", jsvalue.Nil()
	}
	if current < previous.Num {
		return "counter_reset", jsvalue.Nil()
	}
	return "ok", jsvalue.Num(rainRound(current - previous.Num))
}

// s2120Seconds is the positive whole number of seconds between two instants,
// else null.
func s2120Seconds(from, to jsvalue.Value) jsvalue.Value {
	start, startOK := rainInstant(from)
	end, endOK := rainInstant(to)
	if !startOK || !endOK {
		return jsvalue.Nil()
	}
	if seconds := jsnum.Round(float64(end-start) / 1000); seconds > 0 {
		return jsvalue.Num(seconds)
	}
	return jsvalue.Nil()
}

// deriveRain reads the counter context and applies the S2120 rules: a frame at
// or before the device's latest rain row is never counted; otherwise 4213 is
// differenced from the counter baseline on, and without it the legacy window
// rule applies.
func (s *s2120Ingest) deriveRain(ctx context.Context, tx *farmConn, eui, receivedAt string, m s2120Measurements) (s2120Rain, error) {
	out := emptyS2120Rain("no_rain_sensor")
	if m.cumulative.Kind == jsvalue.Null && m.rate.Kind == jsvalue.Null {
		return out, nil
	}

	findMarker := func() (string, error) {
		row, err := rainRow(ctx, tx, `SELECT recorded_at FROM device_data WHERE deveui = ? AND rain_delta_status = 'cumulative_baseline'
			ORDER BY recorded_at ASC LIMIT 1`, eui)
		if err != nil || !row.Truthy() || !row.Get("recorded_at").Truthy() {
			return "", err
		}
		return row.Get("recorded_at").MustString(), nil
	}
	findCounter := func(marker string) (jsvalue.Value, error) {
		if marker == "" {
			return jsvalue.Value{}, nil
		}
		return rainRow(ctx, tx, `SELECT recorded_at, rain_gauge_cumulative_mm FROM device_data WHERE deveui = ? AND recorded_at < ?
			AND rain_gauge_cumulative_mm IS NOT NULL AND recorded_at >= ? AND rain_delta_status IS NOT 'ambiguous_identity'
			ORDER BY recorded_at DESC LIMIT 1`, eui, receivedAt, marker)
	}

	marker, known := s.cached(eui)
	lookedUp := !known
	var err error
	if !known {
		if marker, err = findMarker(); err != nil {
			return out, err
		}
	}
	future, err := rainRow(ctx, tx, "SELECT recorded_at FROM device_data WHERE deveui = ? AND recorded_at >= ? AND "+s2120RainRow+
		" ORDER BY recorded_at ASC LIMIT 1", eui, receivedAt)
	if err != nil {
		return out, err
	}
	previous, err := rainRow(ctx, tx, "SELECT recorded_at FROM device_data WHERE deveui = ? AND recorded_at < ? AND "+s2120RainRow+
		" ORDER BY recorded_at DESC LIMIT 1", eui, receivedAt)
	if err != nil {
		return out, err
	}
	counter, err := findCounter(marker)
	if err != nil {
		return out, err
	}
	// A cached baseline with no counter row behind it was deleted.
	if known && marker != "" && !counter.Truthy() && !future.Truthy() {
		if marker, err = findMarker(); err != nil {
			return out, err
		}
		if counter, err = findCounter(marker); err != nil {
			return out, err
		}
		lookedUp = true
	}
	if lookedUp {
		s.remember(eui, marker)
	}

	at := jsvalue.Str(receivedAt)
	if future.Truthy() {
		out.status, out.late = "out_of_order", true
		if stamp := future.Get("recorded_at"); stamp.Kind == jsvalue.String && stamp.MustString() == receivedAt {
			out.status = "duplicate_timestamp"
		}
		if m.cumulative.Kind != jsvalue.Null && counter.Truthy() {
			out.previousAt = counter.Get("recorded_at")
			out.previousMm = jsvalue.Num(counter.Get("rain_gauge_cumulative_mm").MustNumber())
			_, out.difference = s2120CounterStep(out.previousMm, m.cumulative.Num)
		}
		return out, nil
	}

	if m.cumulative.Kind != jsvalue.Null {
		if counter.Truthy() {
			out.previousAt = counter.Get("recorded_at")
			out.previousMm = jsvalue.Num(counter.Get("rain_gauge_cumulative_mm").MustNumber())
		}
		out.interval = s2120Seconds(out.previousAt, at)
		switch {
		case marker == "":
			// The first 4213 row is the baseline; older rows may hold 4113 values.
			out.status = s2120CounterBaseline
			s.remember(eui, receivedAt)
		case out.previousMm.Kind == jsvalue.Null:
			out.status = "first_sample"
		case out.interval.Kind == jsvalue.Null:
			out.status = "invalid_interval"
		default:
			out.status, out.delta = s2120CounterStep(out.previousMm, m.cumulative.Num)
		}
		if out.status == "ok" {
			out.per10 = jsvalue.Num(rainRound((out.delta.Num / out.interval.Num) * 600))
		}
		return out, nil
	}

	if previous.Truthy() {
		out.previousAt = previous.Get("recorded_at")
		if marker == "" {
			out.interval = s2120Seconds(out.previousAt, at)
		}
	}
	switch {
	case marker != "":
		out.status = "intensity_only"
	case !previous.Truthy():
		out.status = "first_sample"
	case out.interval.Kind == jsvalue.Null:
		out.status = "invalid_interval"
	case math.Abs(out.interval.Num-s2120LegacyWindowSeconds) <= s2120LegacyToleranceSeconds:
		out.status = "ok"
		out.delta = jsvalue.Num(rainRound((m.rate.Num * s2120LegacyWindowSeconds) / 3600))
		out.per10 = out.delta
	default:
		out.status = "intensity_only"
	}
	return out, nil
}

// claimRainIdentity is the durable replay check: the same deduplicationId with
// the same payload is a duplicate, with another payload a quarantined conflict;
// the same devAddr and fCnt within an hour likewise. It reports whether the
// uplink is already claimed.
func claimRainIdentity(ctx context.Context, tx *farmConn, id rainUplinkIdentity) (bool, error) {
	if id.eventID != "" {
		existing, err := rainRow(ctx, tx, "SELECT id, payload_digest FROM rain_observations WHERE deveui = ? AND event_id = ?", id.eui, id.eventID)
		if err != nil {
			return false, err
		}
		if existing.Truthy() {
			if existing.Get("payload_digest").MustString() == id.digest {
				return true, nil
			}
			return true, quarantineRainConflict(ctx, tx, id, existing.Get("id").MustNumber())
		}
	}
	if id.devAddr != "" && id.fCnt.Kind != jsvalue.Null {
		slot, err := rainRows(ctx, tx, `SELECT id, payload_digest FROM rain_observations WHERE deveui = ? AND dev_addr = ? AND f_cnt = ?
			AND ABS(julianday(received_at) - julianday(?)) < (1.0 / 24) ORDER BY id`, id.eui, id.devAddr, id.fCnt.Num, id.receivedAt)
		if err != nil {
			return false, err
		}
		for _, row := range slot {
			if row.Get("payload_digest").MustString() == id.digest {
				return true, nil
			}
		}
		if len(slot) > 0 {
			return true, quarantineRainConflict(ctx, tx, id, slot[0].Get("id").MustNumber())
		}
	}
	return false, nil
}

func quarantineRainConflict(ctx context.Context, tx *farmConn, id rainUplinkIdentity, observationID float64) error {
	// The matched observation chooses the episode: a reused frame counter in a
	// later episode must not inherit the earlier receipt.
	identity := id.eventID
	if identity == "" && observationID > 0 {
		identity = rainJSON(jsvalue.Arr(jsvalue.Str("observation"), jsvalue.Num(observationID), jsvalue.Str(id.digest)))
	}
	if key := ingest.EventKey("rain-conflict", jsvalue.Obj(jsvalue.Property("deduplicationId", jsvalue.Str(identity)))); key != "" {
		result, err := tx.ExecContext(ctx, `INSERT INTO uplink_effect_receipts(deveui,uplink_key,effect)
			VALUES (?,?,'rain-conflict') ON CONFLICT(deveui,uplink_key,effect) DO NOTHING`, id.eui, key)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return err
		}
	}
	text := func(value string) jsvalue.Value {
		if value == "" {
			return jsvalue.Nil()
		}
		return jsvalue.Str(value)
	}
	raw := rainJSON(jsvalue.Obj(
		jsvalue.Property("eventId", text(id.eventID)),
		jsvalue.Property("devAddr", text(id.devAddr)),
		jsvalue.Property("fCnt", id.fCnt),
		jsvalue.Property("digest", jsvalue.Str(id.digest)),
		jsvalue.Property("receivedAt", jsvalue.Str(id.receivedAt)),
	))
	_, err := tx.ExecContext(ctx, `INSERT INTO ingest_quarantine (deveui, channel, reason, raw_value)
		VALUES (?, 'rain_observation', 'identity_conflict', ?)`, id.eui, raw)
	return err
}

func (s *s2120Ingest) store(ctx context.Context, tx *farmConn, id rainUplinkIdentity, event jsvalue.Value, now time.Time) error {
	device, err := rainRow(ctx, tx, s2120DeviceSQL, id.eui)
	if err != nil || !device.Truthy() || device.Get("type_id").MustString() != zoneRainS2120Type {
		return err
	}
	if claimed, err := claimRainIdentity(ctx, tx, id); err != nil || claimed {
		return err
	}

	m := parseS2120Measurements(event.Get("object"))
	hasRain := m.cumulative.Kind != jsvalue.Null || m.rate.Kind != jsvalue.Null
	rain := emptyS2120Rain("ambiguous_identity")
	if !hasRain || id.eventID != "" {
		if rain, err = s.deriveRain(ctx, tx, id.eui, id.receivedAt, m); err != nil {
			return err
		}
	}
	counted := rain.status == "ok" && rain.delta.Kind != jsvalue.Null
	countedDelta := jsvalue.Nil()
	if counted {
		countedDelta = rain.delta
	}

	// The device's farm day: its zone, else its first weather-station zone, else UTC.
	timezone := rainZoneName(zoneFallback(zoneFallback(device.Get("zone_timezone"), device.Get("station_timezone")), jsvalue.Str("UTC")).MustString())
	today := jsvalue.Nil()
	if hasRain && rain.status != "ambiguous_identity" {
		at, _ := rainInstant(jsvalue.Str(id.receivedAt))
		_, start, _ := rainDayWindow(at, timezone)
		row, err := rainRow(ctx, tx, `SELECT COALESCE(SUM(rain_mm_delta), 0) AS mm FROM device_data WHERE deveui = ? AND rain_delta_status = 'ok'
			AND rain_mm_delta IS NOT NULL AND recorded_at >= ? AND recorded_at < ?`, id.eui, rainISO(start), id.receivedAt)
		if err != nil {
			return err
		}
		total := rainRound(row.Get("mm").MustNumber())
		if counted {
			total += countedDelta.Num
		}
		today = jsvalue.Num(rainRound(total))
	}

	zones, err := rainRows(ctx, tx, s2120StationZonesSQL, id.eui)
	if err == nil && len(zones) == 0 {
		zones, err = rainRows(ctx, tx, s2120DeviceZoneSQL, id.eui)
	}
	if err != nil {
		return err
	}
	zoneID, zoneUUID, zoneTimezone := jsvalue.Nil(), jsvalue.Nil(), timezone
	if len(zones) > 0 {
		zoneID = zones[0].Get("zone_id")
		if uuid := zones[0].Get("zone_uuid"); uuid.Truthy() {
			zoneUUID = uuid
		}
		zoneTimezone = zones[0].Get("timezone").MustString()
	}
	gauge, err := rainGaugeZones(ctx, tx, id.eui)
	if err != nil {
		return err
	}

	frameKind := "status"
	switch {
	case m.cumulative.Kind != jsvalue.Null:
		frameKind = "counter"
	case m.rate.Kind != jsvalue.Null:
		frameKind = "ordinary"
	}
	status := "not_additive"
	if counted {
		status = "accepted"
	}
	if id.eventID == "" {
		status = "ambiguous_identity"
	}
	var reasons []jsvalue.Value
	if rain.late && frameKind == "counter" {
		reasons = append(reasons, jsvalue.Str("late_counter_frame"))
	}
	if !counted {
		reasons = append(reasons, jsvalue.Str(rain.status))
	} else if frameKind == "ordinary" {
		reasons = append(reasons, jsvalue.Str("legacy_intensity_window"))
	}
	basis, measuredStart, measuredEnd := "unknown", jsvalue.Nil(), jsvalue.Nil()
	if counted && frameKind == "counter" {
		basis, measuredStart, measuredEnd = "protocol_verified", rain.previousAt, jsvalue.Str(id.receivedAt)
	} else if counted {
		at, _ := rainInstant(jsvalue.Str(id.receivedAt))
		basis, measuredStart, measuredEnd = "reception_gap", jsvalue.Str(rainISO(at-s2120LegacyWindowSeconds*1000)), jsvalue.Str(id.receivedAt)
	}
	fPort := jsvalue.Nil()
	if value := event.Get("fPort"); !zoneEnvNullish(value) && !(value.Kind == jsvalue.String && len(value.Text) == 0) {
		if n := value.MustNumber(); n == math.Trunc(n) && !math.IsInf(n, 0) {
			fPort = jsvalue.Num(n)
		}
	}
	snapshot := make([]jsvalue.Value, len(gauge))
	for i, zone := range gauge {
		snapshot[i] = jsvalue.Num(zone)
	}
	p := jsvalue.Property
	config := rainJSON(jsvalue.Obj(
		p("frame", jsvalue.Obj(p("fPort", fPort), p("cumulativeMm", m.cumulative), p("intensityMmH", m.rate))),
		p("counter", jsvalue.Obj(p("previousAt", rain.previousAt), p("previousMm", rain.previousMm), p("differenceMm", rain.difference))),
		p("zones", jsvalue.Arr(snapshot...)),
	))
	observation, err := tx.ExecContext(ctx, `INSERT INTO rain_observations (deveui, instrument_type, event_id, dev_addr, f_cnt, payload_digest,
		received_at, measured_start, measured_end, interval_basis, frame_kind, tips, amount_mm, status, quality_reasons, config_json,
		zone_id, zone_uuid, timezone, source_policy_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id.eui, zoneRainS2120Type, rainTextArg(id.eventID), rainTextArg(id.devAddr), rainArg(id.fCnt), id.digest,
		id.receivedAt, rainArg(measuredStart), rainArg(measuredEnd), basis, frameKind, rainArg(countedDelta), status,
		rainJSON(jsvalue.Arr(reasons...)), config, rainArg(zoneID), rainArg(zoneUUID), rainZoneName(zoneTimezone), rainPolicyVersion)
	if err != nil {
		return err
	}
	observationID, err := observation.LastInsertId()
	if err != nil {
		return err
	}

	row, err := tx.ExecContext(ctx, `INSERT INTO device_data (deveui, recorded_at, ambient_temperature, relative_humidity, light_lux,
		barometric_pressure_hpa, wind_speed_mps, wind_direction_deg, wind_gust_mps, uv_index, rain_gauge_cumulative_mm, rain_mm_delta,
		rain_mm_per_hour, rain_mm_per_10min, rain_mm_today, counter_interval_seconds, rain_delta_status, bat_pct)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id.eui, id.receivedAt, rainArg(m.temperature), rainArg(m.humidity), rainArg(m.light),
		rainArg(m.pressure), rainArg(m.windSpeed), rainArg(m.windDirection), rainArg(m.windGust), rainArg(m.uv),
		rainArg(m.cumulative), rainArg(countedDelta), rainArg(m.rate), rainArg(rain.per10), rainArg(today),
		rainArg(rain.interval), rain.status, rainArg(m.battery))
	if err != nil {
		return err
	}
	deviceDataID, err := row.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE rain_observations SET device_data_id = ? WHERE id = ?", deviceDataID, observationID); err != nil {
		return err
	}

	// A rain frame recomputes its own day and the day of the rain frame before
	// it, which it may close. A weather-only frame carries no rain evidence.
	if frameKind == "status" {
		return nil
	}
	item := rainDayItem{receivedAt: id.receivedAt, zones: gauge, trigger: "reassessed"}
	if counted {
		item.trigger, item.amount = "accepted", countedDelta.Num
	}
	items := []rainDayItem{item}
	previous, err := rainRow(ctx, tx, `SELECT received_at, zone_id, config_json FROM rain_observations WHERE deveui = ? AND instrument_type = ?
		AND frame_kind IN ('counter','ordinary') AND received_at < ? ORDER BY received_at DESC, id DESC LIMIT 1`,
		id.eui, zoneRainS2120Type, id.receivedAt)
	if err != nil {
		return err
	}
	if previous.Truthy() {
		items = append(items, rainDayItem{receivedAt: previous.Get("received_at").MustString(), zones: rainObservationZones(previous), trigger: "reassessed"})
	}
	return recomputeRainDays(ctx, tx, id.eui, items, now.UnixMilli())
}
