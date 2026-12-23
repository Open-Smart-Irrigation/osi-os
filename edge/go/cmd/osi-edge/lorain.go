package main

// Aqua-Scope LoRain ingest: the flows' lorain-ingest-fn and ingestLoRainUplink
// of osi-rain, the one LoRain writer. Identity claim, observation, chain
// reassessment, device_data row and zone days are one transaction.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	// Recomputation after a new frame: frames up to this far before it and up
	// to the forward bound after it can change; the chain's context reaches the
	// lookback before that range.
	loRainRecomputeBackMs    = 2 * 3600000
	loRainRecomputeForwardMs = 24 * 3600000
	loRainContextLookbackMs  = 24 * 3600000

	// The one authorised configuration query (FPort 2 only, not bench-verified).
	loRainConfigQueryHex = "000000000000000000000402040404030a00"
)

const loRainDeviceSQL = `SELECT d.deveui, d.type_id, d.irrigation_zone_id AS zone_id, iz.zone_uuid, COALESCE(iz.timezone, 'UTC') AS timezone
	FROM devices d LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
	WHERE d.deveui = ? AND d.deleted_at IS NULL`

// The device_data rain status of an observation status.
var loRainDeltaStatus = map[string]string{
	"accepted":            "ok",
	"ambiguous_identity":  "ambiguous_identity",
	"rejected_invalid":    "invalid_rain_delta",
	"not_additive":        "no_rain_sensor",
	"overlap_unqualified": "overlap_unqualified",
}

type loRainDownlink struct {
	topic   string
	payload []byte
}

// The history lane calls this handler serially in broker arrival order.
type loRainIngest struct {
	// pinned is empty on a gateway, so every interval stays unknown.
	pinned []loRainPinnedBuild
	// configQuery gets the query after its commit; nil plans and records none.
	configQuery func(loRainDownlink)
}

// loRainText is the first truthy value as a string, else empty.
func loRainText(values ...jsvalue.Value) string {
	for _, value := range values {
		if value.Truthy() {
			return value.MustString()
		}
	}
	return ""
}

func isLoRainProfile(event, info jsvalue.Value) bool {
	id := jsvalue.Trim(loRainText(info.Get("deviceProfileId"), event.Get("deviceProfileId")))
	name := jsvalue.Upper(jsvalue.Trim(loRainText(info.Get("deviceProfileName"), event.Get("deviceProfileName"))))
	return matchesProfileID(id, "CHIRPSTACK_PROFILE_LORAIN") || strings.Contains(name, "LORAIN") ||
		strings.Contains(name, "AQUA-SCOPE") || strings.Contains(name, "AQUASCOPE")
}

func (l *loRainIngest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	if !event.Truthy() || !info.Truthy() || !isLoRainProfile(event, info) {
		return nil
	}
	now := time.UnixMilli(time.Now().UnixMilli())
	id := rainIdentity(loRainText(info.Get("devEui"), event.Get("devEui")), event, now)
	if id.eui == "" {
		return nil
	}
	// Only a LoRain gauge opens a write transaction.
	var typeID storedValue
	err = b.db.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE deveui = ? AND deleted_at IS NULL", id.eui).Scan(&typeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("device lookup: %w", err)
	}
	if !typeID.is(zoneRainLoRainType) {
		return nil
	}

	var query *loRainDownlink
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		query, err = l.store(ctx, tx, id, event, info, now)
		return err
	})
	if err != nil {
		return fmt.Errorf("rolled back: %w", err)
	}
	if query != nil {
		l.configQuery(*query)
	}
	return nil
}

func loRainZones(zones []float64) jsvalue.Value {
	values := make([]jsvalue.Value, len(zones))
	for i, zone := range zones {
		values[i] = jsvalue.Num(zone)
	}
	return jsvalue.Arr(values...)
}

func (l *loRainIngest) store(ctx context.Context, tx *farmConn, id rainUplinkIdentity, event, info jsvalue.Value, now time.Time) (*loRainDownlink, error) {
	device, err := rainRow(ctx, tx, loRainDeviceSQL, id.eui)
	if err != nil || !device.Truthy() || device.Get("type_id").MustString() != zoneRainLoRainType {
		return nil, err
	}
	if claimed, err := claimRainIdentity(ctx, tx, id); err != nil || claimed {
		return nil, err
	}

	fPort := loRainInteger(event.Get("fPort"))
	object := event.Get("object")
	facts := loRainFrameFacts(object, loRainPayloadBlocks(event.Get("data")))
	class := loRainClassify(facts)
	timezone := rainZoneName(device.Get("timezone").OrEmpty().MustString())
	zones, err := rainGaugeZones(ctx, tx, id.eui)
	if err != nil {
		return nil, err
	}
	var tips any
	if loRainValidTips(facts.tips) {
		tips = facts.tips.Num
	}
	p := jsvalue.Property
	config := rainJSON(jsvalue.Obj(p("frame", facts.stored(fPort)), p("state", jsvalue.Nil()), p("zones", loRainZones(zones))))
	observation, err := tx.ExecContext(ctx, `INSERT INTO rain_observations (deveui, instrument_type, event_id, dev_addr, f_cnt, payload_digest,
		received_at, interval_basis, frame_kind, tips, amount_mm, status, quality_reasons, config_json, zone_id, zone_uuid, timezone,
		source_policy_version) VALUES (?, ?, ?, ?, ?, ?, ?, 'unknown', ?, ?, NULL, ?, '[]', ?, ?, ?, ?, ?)`,
		id.eui, zoneRainLoRainType, rainTextArg(id.eventID), rainTextArg(id.devAddr), rainArg(id.fCnt), id.digest, id.receivedAt,
		class.kind, tips, class.status, config, rainArg(device.Get("zone_id")), rainArg(device.Get("zone_uuid")), timezone, rainPolicyVersion)
	if err != nil {
		return nil, err
	}
	observationID, err := observation.LastInsertId()
	if err != nil {
		return nil, err
	}

	received, _ := rainInstant(jsvalue.Str(id.receivedAt))
	items, err := l.reassess(ctx, tx, id.eui, rainISO(received-loRainRecomputeBackMs), rainISO(received+loRainRecomputeForwardMs), observationID)
	if err != nil {
		return nil, err
	}
	stored, err := rainRow(ctx, tx, "SELECT * FROM rain_observations WHERE id = ?", observationID)
	if err != nil {
		return nil, err
	}
	status := stored.Get("status").MustString()
	rain := loRainDeviceRain(status, stored.Get("interval_basis").MustString(), stored.Get("tips"), stored.Get("amount_mm"), loRainSpan(stored))
	var today any
	if status == "accepted" {
		_, start, end := rainDayWindow(received, timezone)
		total, err := loRainDayTotal(ctx, tx, id.eui, rainArg(device.Get("zone_id")), rainISO(start), rainISO(end), id.receivedAt)
		if err != nil {
			return nil, err
		}
		today = total
	}

	finite := func(value jsvalue.Value) bool {
		return value.Kind == jsvalue.Number && !math.IsNaN(value.Num) && !math.IsInf(value.Num, 0)
	}
	// The housing thermistor: an open or shorted one decodes to -273.1.
	temperature := object.Get("ambient_temperature")
	if !finite(temperature) {
		temperature = object.Get("temperature_C")
	}
	if !finite(temperature) || temperature.Num < -50 || temperature.Num > 100 {
		temperature = jsvalue.Nil()
	}
	battery := object.Get("bat_v")
	if !finite(battery) {
		battery = jsvalue.Nil()
	}
	row, err := tx.ExecContext(ctx, `INSERT INTO device_data (deveui, recorded_at, ambient_temperature, bat_v, rain_tips_delta, rain_mm_delta,
		rain_mm_per_hour, rain_mm_per_10min, rain_mm_today, counter_interval_seconds, rain_delta_status)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`,
		id.eui, id.receivedAt, rainArg(temperature), rainArg(battery), rainArg(rain[0]), rainArg(rain[1]), rainArg(rain[2]), today,
		rainArg(rain[3]), rainArg(rain[4]))
	if err != nil {
		return nil, err
	}
	deviceDataID, err := row.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE rain_observations SET device_data_id = ? WHERE id = ?", deviceDataID, observationID); err != nil {
		return nil, err
	}

	var query *loRainDownlink
	if l.configQuery != nil {
		if query, err = planLoRainConfigQuery(ctx, tx, stored, id.eui, info, fPort, now); err != nil {
			return nil, err
		}
	}

	// The frame's own day, the day of the frame before it (this one may close
	// it) and every day the reassessment changed.
	item := rainDayItem{receivedAt: id.receivedAt, zones: zones, trigger: "reassessed"}
	if status == "accepted" {
		item.trigger = "accepted"
		if amount := stored.Get("amount_mm"); !zoneEnvNullish(amount) {
			item.amount = amount.MustNumber()
		}
	}
	items = append(items, item)
	previous, err := rainRow(ctx, tx, `SELECT received_at, zone_id, config_json FROM rain_observations WHERE deveui = ? AND instrument_type = ?
		AND received_at < ? ORDER BY received_at DESC, id DESC LIMIT 1`, id.eui, zoneRainLoRainType, id.receivedAt)
	if err != nil {
		return nil, err
	}
	if previous.Truthy() {
		items = append(items, rainDayItem{receivedAt: previous.Get("received_at").MustString(), zones: rainObservationZones(previous), trigger: "reassessed"})
	}
	return query, recomputeRainDays(ctx, tx, id.eui, items, now.UnixMilli())
}

// loRainRowFrame is rowFrame: the chain's view of a stored observation.
func loRainRowFrame(row jsvalue.Value) loRainFrame {
	frame := rainStoredJSON(row.Get("config_json")).Get("frame")
	at, _ := rainInstant(row.Get("received_at"))
	out := loRainFrame{
		fCnt: jsvalue.Nil(), fPort: loRainInteger(frame.Get("fPort")), atMs: at,
		facts: loRainFacts{
			hasRain: frame.Get("hasRain").Truthy(), multiBlock: frame.Get("multiBlock").Truthy(),
			alarm: frame.Get("alarm").Truthy(), hasConfig: frame.Get("hasConfig").Truthy(),
			tips: jsvalue.Nil(), blocks: jsvalue.Nil(), buildDate: jsvalue.Nil(),
			confInterval:       loRainPositiveInt(frame.Get("confInterval")),
			confHeartbeatWakes: loRainPositiveInt(frame.Get("confHeartbeatWakes")),
		},
	}
	if value := row.Get("dev_addr"); value.Truthy() {
		out.devAddr = value.MustString()
	}
	if value := row.Get("f_cnt"); !zoneEnvNullish(value) {
		out.fCnt = jsvalue.Num(value.MustNumber())
	}
	if value := frame.Get("tipsRaw"); value.Kind != jsvalue.Undefined {
		out.facts.tips = value
	}
	if value := frame.Get("rainBlocks"); value.Kind == jsvalue.Array {
		out.facts.blocks = value
	}
	if value := frame.Get("buildDate"); value.Truthy() {
		out.facts.buildDate = jsvalue.Str(value.MustString())
	}
	return out
}

// loRainSpan is the verified interval of a stored observation in seconds.
func loRainSpan(row jsvalue.Value) jsvalue.Value {
	start, startOK := rainInstant(row.Get("measured_start"))
	end, endOK := rainInstant(row.Get("measured_end"))
	if !startOK || !endOK {
		return jsvalue.Nil()
	}
	return jsvalue.Num(jsnum.Round(float64(end-start) / 1000))
}

// loRainDeviceRain is deviceDataRainFields, in the order of
// loRainDeviceColumns. An average rate only over a verified interval.
func loRainDeviceRain(status, basis string, tips, amount, seconds jsvalue.Value) [5]jsvalue.Value {
	null := jsvalue.Nil()
	out := [5]jsvalue.Value{null, null, null, null, null}
	if status == "accepted" {
		out[0], out[1] = tips, amount
		if basis == "protocol_verified" && seconds.Truthy() {
			out[2] = jsvalue.Num(jsnum.Round(float64(amount.MustNumber()/seconds.Num*3600*1000)) / 1000)
			out[3] = seconds
		}
	}
	if delta := loRainDeltaStatus[status]; delta != "" {
		out[4] = jsvalue.Str(delta)
	}
	return out
}

var loRainDeviceColumns = [5]string{"rain_tips_delta", "rain_mm_delta", "rain_mm_per_hour", "counter_interval_seconds", "rain_delta_status"}

// reassess assesses the gauge's observations received in [from, to) with the
// context before it and updates the rows, and their device_data rows, that
// changed. It returns the days of the other frames that changed.
func (l *loRainIngest) reassess(ctx context.Context, tx *farmConn, eui, from, to string, newID int64) ([]rainDayItem, error) {
	fromMs, _ := rainInstant(jsvalue.Str(from))
	contextFrom := rainISO(fromMs - loRainContextLookbackMs)
	before, err := rainRow(ctx, tx, `SELECT * FROM rain_observations WHERE deveui = ? AND instrument_type = ? AND received_at < ?
		ORDER BY received_at DESC, id DESC LIMIT 1`, eui, zoneRainLoRainType, contextFrom)
	if err != nil {
		return nil, err
	}
	rows, err := rainRows(ctx, tx, `SELECT * FROM rain_observations WHERE deveui = ? AND instrument_type = ? AND received_at >= ?
		AND received_at < ? ORDER BY received_at, id`, eui, zoneRainLoRainType, contextFrom, to)
	if err != nil {
		return nil, err
	}
	prior := jsvalue.Nil()
	if before.Truthy() {
		rows = slices.Insert(rows, 0, before)
		prior = rainStoredJSON(before.Get("config_json")).Get("state")
	}
	frames := make([]loRainFrame, len(rows))
	for i, row := range rows {
		frames[i] = loRainRowFrame(row)
	}
	results := assessLoRainChain(frames, prior, l.pinned, false)

	var changed []rainDayItem
	for i, row := range rows {
		receivedAt := row.Get("received_at").MustString()
		if receivedAt < from {
			continue
		}
		result := results[i]
		status := result.status
		if !row.Get("event_id").Truthy() && status == "accepted" {
			status = "ambiguous_identity"
		}
		tips := jsvalue.Nil()
		if loRainValidTips(result.tips) {
			tips = result.tips
		}
		stored := rainStoredJSON(row.Get("config_json"))
		var config []jsvalue.Field
		if frame := stored.Get("frame"); frame.Kind != jsvalue.Undefined {
			config = append(config, jsvalue.Property("frame", frame))
		}
		config = append(config, jsvalue.Property("state", result.state))
		for _, key := range []string{"query", "zones"} {
			if value := stored.Get(key); value.Truthy() {
				config = append(config, jsvalue.Property(key, value))
			}
		}
		keys := []string{"status", "frame_kind", "tips", "amount_mm", "interval_basis", "measured_start", "measured_end",
			"quality_reasons", "config_json"}
		values := []jsvalue.Value{jsvalue.Str(status), jsvalue.Str(result.kind), tips, result.amount, jsvalue.Str(result.basis),
			result.measuredStart, result.measuredEnd, jsvalue.Str(rainTexts(result.reasons)), jsvalue.Str(rainJSON(jsvalue.Obj(config...)))}
		var set []string
		var args []any
		for k, key := range keys {
			if !rainSameValue(values[k], row.Get(key)) {
				set = append(set, key+" = ?")
				args = append(args, rainArg(values[k]))
			}
		}
		if len(set) == 0 {
			continue
		}
		rowID := row.Get("id").MustNumber()
		if _, err := tx.ExecContext(ctx, "UPDATE rain_observations SET "+strings.Join(set, ", ")+" WHERE id = ?", append(args, rowID)...); err != nil {
			return nil, err
		}

		next := jsvalue.Obj(jsvalue.Property("measured_start", result.measuredStart), jsvalue.Property("measured_end", result.measuredEnd))
		old := loRainDeviceRain(row.Get("status").MustString(), row.Get("interval_basis").MustString(), row.Get("tips"), row.Get("amount_mm"), loRainSpan(row))
		updated := loRainDeviceRain(status, result.basis, tips, result.amount, loRainSpan(next))
		set, args = nil, nil
		for k, column := range loRainDeviceColumns {
			if !rainSameValue(old[k], updated[k]) {
				set = append(set, column+" = ?")
				args = append(args, rainArg(updated[k]))
			}
		}
		if link := row.Get("device_data_id"); link.Truthy() && len(set) > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE device_data SET "+strings.Join(set, ", ")+" WHERE id = ?", append(args, link.MustNumber())...); err != nil {
				return nil, err
			}
		}
		// Any stored change can change the coverage of the frame's day; the new
		// frame's own day is added by the caller.
		if rowID != float64(newID) {
			changed = append(changed, rainDayItem{receivedAt: receivedAt, zones: rainObservationZones(row), trigger: "reassessed"})
		}
	}
	return changed, nil
}

// loRainDayTotal is the received amount of the gauge's zone-local day up to
// until: accepted observations plus rows written before observations existed.
func loRainDayTotal(ctx context.Context, tx *farmConn, eui string, zone any, start, end, until string) (float64, error) {
	observed, err := rainRow(ctx, tx, `SELECT COALESCE(SUM(amount_mm), 0) AS mm FROM rain_observations WHERE deveui = ? AND zone_id IS ?
		AND status = 'accepted' AND amount_mm IS NOT NULL AND received_at >= ? AND received_at <= ? AND received_at < ?`,
		eui, zone, start, until, end)
	if err != nil {
		return 0, err
	}
	legacy, err := rainRow(ctx, tx, `SELECT COALESCE(SUM(dd.rain_mm_delta), 0) AS mm FROM device_data dd WHERE dd.deveui = ?
		AND dd.rain_delta_status = 'ok' AND dd.rain_mm_delta IS NOT NULL AND dd.recorded_at >= ? AND dd.recorded_at <= ? AND dd.recorded_at < ?
		AND NOT EXISTS (SELECT 1 FROM rain_observations o WHERE o.device_data_id = dd.id)`, eui, start, until, end)
	if err != nil {
		return 0, err
	}
	total := observed.Get("mm").MustNumber() + legacy.Get("mm").MustNumber()
	return jsnum.Round(float64(total*10)) / 10, nil
}

// planLoRainConfigQuery allows one query at commissioning and one after a
// firmware upgrade, never an automatic resend (contract, "Configuration
// query"). A query recorded before any 0x0A frame covers the first build date
// seen after it. The query is recorded on the observation that triggered it.
func planLoRainConfigQuery(ctx context.Context, tx *farmConn, observation jsvalue.Value, eui string, info, fPort jsvalue.Value,
	now time.Time) (*loRainDownlink, error) {
	if fPort.Kind != jsvalue.Number || fPort.Num != 2 {
		return nil, nil
	}
	config := rainStoredJSON(observation.Get("config_json"))
	state := config.Get("state")
	if state.Get("confInterval").Truthy() && state.Get("confHeartbeatWakes").Truthy() && !state.Get("stale").Truthy() {
		return nil, nil
	}
	build := loRainText(state.Get("buildDate"))
	last, err := rainRow(ctx, tx, `SELECT id, received_at, json_extract(config_json, '$.query.buildDate') AS build FROM rain_observations
		WHERE deveui = ? AND json_extract(config_json, '$.query.requestedAt') IS NOT NULL ORDER BY received_at DESC, id DESC LIMIT 1`, eui)
	if err != nil {
		return nil, err
	}
	if last.Truthy() {
		covered := loRainText(last.Get("build"))
		if covered == "" {
			at := last.Get("received_at").MustString()
			first, err := rainRow(ctx, tx, `SELECT json_extract(config_json, '$.frame.buildDate') AS build FROM rain_observations
				WHERE deveui = ? AND (received_at > ? OR (received_at = ? AND id >= ?))
				AND json_extract(config_json, '$.frame.buildDate') IS NOT NULL ORDER BY received_at, id LIMIT 1`,
				eui, at, at, last.Get("id").MustNumber())
			if err != nil {
				return nil, err
			}
			covered = loRainText(first.Get("build"))
		}
		if covered == "" || build == "" || build == covered {
			return nil, nil
		}
	}
	config.Set(jsvalue.Property("query", jsvalue.Obj(
		jsvalue.Property("requestedAt", jsvalue.Str(rainISO(now.UnixMilli()))),
		jsvalue.Property("buildDate", jsvalue.Str(build)),
	)))
	if _, err := tx.ExecContext(ctx, "UPDATE rain_observations SET config_json = ? WHERE id = ?",
		rainJSON(config), observation.Get("id").MustNumber()); err != nil {
		return nil, err
	}

	application := jsvalue.Trim(loRainText(info.Get("applicationId")))
	device := jsvalue.Lower(eui)
	if application == "" || len(device) != 16 || strings.Trim(device, "0123456789abcdef") != "" {
		return nil, nil
	}
	frame, err := hex.DecodeString(loRainConfigQueryHex)
	if err != nil {
		return nil, err
	}
	payload, err := jsvalue.Stringify(jsvalue.Obj(
		jsvalue.Property("devEui", jsvalue.Str(device)),
		jsvalue.Property("confirmed", jsvalue.Bool(false)),
		jsvalue.Property("fPort", fPort),
		jsvalue.Property("data", jsvalue.Str(base64.StdEncoding.EncodeToString(frame))),
	))
	if err != nil {
		return nil, err
	}
	return &loRainDownlink{topic: "application/" + application + "/device/" + device + "/command/down", payload: payload}, nil
}

// newProductionLoRainIngest is a gateway's LoRain ingest. The query bytes are
// not bench-verified, so it sends the query only with OSI_LORAIN_CONFIG_QUERY=1.
// Never enable that on a customer gateway before a bench test. Like the flow's
// mqtt out node, a failed publish neither undoes the recorded query nor fails
// the uplink, and the query is not sent again.
func newProductionLoRainIngest(b *backend) *loRainIngest {
	l := &loRainIngest{}
	if jsvalue.Trim(os.Getenv("OSI_LORAIN_CONFIG_QUERY")) != "1" {
		return l
	}
	l.configQuery = func(d loRainDownlink) {
		if err := b.ingest.Publish(d.topic, d.payload); err != nil {
			log.Printf("lorain-ingest: configuration query not sent on %s: %v", d.topic, err)
			return
		}
		log.Printf("lorain-ingest: configuration query sent once on %s", d.topic)
	}
	return l
}
