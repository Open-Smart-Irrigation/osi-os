package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// The two 60 s valve ticks of 0.9 beside valve-once and valve-clock:
// valve-observe-tick (flows.json valve-observe-fn, live-transport.js
// liveValveObserve: workers.js runObserveTick, then runTriggerBackfill) and
// strega-reconciliation-tick (flows.json strega-reconciliation-monitor:
// workers.js runReconciliationTick). Neither sends anything: they write the
// farm database and the outbox only.
func init() {
	registerTimer("valve-observe-tick", time.Minute, 35*time.Second, (*backend).valveObserveTick)
	registerTimer("strega-reconciliation-tick", time.Minute, 10*time.Second, (*backend).stregaReconciliationTick)
}

// valveObserveTick is liveValveObserve. A throw from either step reaches the
// adapter's node.error, which ends the tick; the Valve Control tab has no
// Record Error catch, so the error is only logged.
func (b *backend) valveObserveTick(ctx context.Context) error {
	if err := b.valveObserveSteps(ctx); err != nil {
		log.Printf("valve-observe: %v", err)
	}
	return nil
}

func (b *backend) valveObserveSteps(ctx context.Context) (err error) {
	defer jsvalue.CatchConversion(&err)
	valves, err := b.valveDeviceKeys(ctx, "SELECT deveui FROM devices WHERE type_id='STREGA_VALVE' AND deleted_at IS NULL ORDER BY deveui")
	if err != nil {
		return err
	}
	// runObserveTick has no catch: one valve's throw ends the tick before the
	// backfill.
	for _, valve := range valves {
		if err := b.recoverValveObservation(ctx, valve); err != nil {
			return err
		}
	}
	return b.valveTriggerBackfill(ctx)
}

// recoverValveObservation is workers.js recoverValveObservation under
// withValveWriter and one transaction. Only a control without a reported
// watermark can write: exactly one v1-compatible legacy on_valve_schedule
// row is adopted as the open physical run. Every other outcome is read-only.
func (b *backend) recoverValveObservation(ctx context.Context, valve storedValue) error {
	eui := valveWriterKey(valve.orString(""))
	if !hex16.MatchString(eui) {
		return errInvalidValveEUI
	}
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	control, err := observedValveControl(ctx, tx, eui)
	if err != nil {
		return err
	}
	observation := control.Get("observation")
	if observation.Kind == jsvalue.Object {
		observation = jsvalue.Obj(slices.Clone(observation.Fields)...)
	} else {
		observation = jsvalue.Obj()
	}
	if observation.Get("last_reported_at").Truthy() {
		return tx.Commit()
	}
	rows, err := queryZones(ctx, tx, `SELECT * FROM valve_actuation_expectations WHERE UPPER(device_eui)=UPPER(?) AND command_id IS NULL
		AND trigger='on_valve_schedule' AND observed_open_at IS NOT NULL AND observed_close_at IS NULL
		AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING','STALE_OPEN_OBSERVED') ORDER BY observed_open_at DESC`, eui)
	if err != nil {
		return err
	}
	var legacy []jsvalue.Value
	for _, row := range rows {
		if legacyReplicableValveRow(row) {
			legacy = append(legacy, row)
		}
	}
	// More than one candidate is ambiguous_legacy_recovery, one that is not
	// v1 compatible unsupported_legacy_recovery, none
	// missing_observation_watermark: no write in any of them.
	if len(legacy) != 1 {
		return tx.Commit()
	}
	adopted := legacy[0]
	compat, ok := legacyValveCompatibility(adopted)
	if !ok {
		return tx.Commit()
	}
	p := jsvalue.Property
	transport := legacyAdoptedTransport(adopted.Get("transport_json"))
	transport.Set(p("physical_run", jsvalue.Obj(p("version", jsvalue.Num(1)), p("source", jsvalue.Str("explicit_report")),
		p("earliest_possible_start_at", jsvalue.Nil()), p("latest_possible_end_at", jsvalue.Nil()),
		p("legacy_v1_compatibility", compat))))
	id := storedOfJS(adopted.Get("expectation_id")).bindJS()
	if _, err := tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?", valveJSON(transport), id); err != nil {
		return err
	}
	observation.Set(p("state", jsvalue.Str("OPEN")))
	observation.Set(p("physical_run_id", adopted.Get("expectation_id")))
	observation.Set(p("uncertain", jsvalue.Bool(false)))
	if opened := adopted.Get("observed_open_at"); validArchiveInstant(opened) {
		observation.Set(p("last_reported_at", opened))
	}
	next := jsvalue.Obj(slices.Clone(control.Fields)...)
	next.Set(p("observation", observation))
	if err := writeObservedValveControl(ctx, tx, eui, next); err != nil {
		return err
	}
	return tx.Commit()
}

// observedValveControl is store.js conditionalControl: the row read by
// UPPER(device_eui) and parseControl's validation, whose throw ends the tick.
func observedValveControl(ctx context.Context, tx *farmTx, eui string) (jsvalue.Value, error) {
	var raw storedValue
	err := tx.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)", eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	if !raw.notNull() || raw.is("") {
		return jsvalue.Obj(), nil
	}
	text, ok := raw.text()
	if !ok {
		// A non-string value is used as it is: a number is not an object
		// and a Buffer is not a plain control.
		return jsvalue.Value{}, errPlanControlMalformed
	}
	control, err := jsvalue.Parse([]byte(text))
	if err != nil {
		return jsvalue.Value{}, errPlanControlMalformed
	}
	if err := validatePlanControl(control); err != nil {
		return jsvalue.Value{}, err
	}
	return control, nil
}

// writeObservedValveControl is store.js writeConditionalControl: parseControl
// and parseIncident on the new control, INSERT OR IGNORE of the upper-cased
// key, then the UPDATE that stamps updated_at.
func writeObservedValveControl(ctx context.Context, tx *farmTx, eui string, control jsvalue.Value) error {
	if err := validatePlanControl(control); err != nil {
		return err
	}
	eui = jsvalue.Upper(eui)
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO valve_settings(device_eui) VALUES (?)", eui); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime('now') WHERE device_eui=?", valveJSON(control), eui)
	return err
}

// legacyValveTransport is persistedTransport (and parsePersistedJson with an
// empty default): null or "" is {}, a string must parse to a plain object, a
// Buffer is an object as it is, anything else is malformed.
func legacyValveTransport(v jsvalue.Value) (jsvalue.Value, bool) {
	switch v.Kind {
	case jsvalue.Null, jsvalue.Undefined:
		return jsvalue.Obj(), true
	case jsvalue.String:
		if len(v.Text) == 0 {
			return jsvalue.Obj(), true
		}
		parsed, err := jsvalue.Parse([]byte(v.MustString()))
		if err != nil || parsed.Kind != jsvalue.Object {
			return jsvalue.Value{}, false
		}
		return parsed, true
	case jsvalue.Object:
		return v, true
	}
	return jsvalue.Value{}, false
}

// legacyReplicableValveRow is isV1ReplicableLegacyCandidate.
func legacyReplicableValveRow(row jsvalue.Value) bool {
	if planPresent(row.Get("command_id")) || row.Get("trigger").Kind != jsvalue.String || row.Get("trigger").MustString() != "on_valve_schedule" {
		return false
	}
	duration, closeAt := row.Get("commanded_duration_seconds"), row.Get("expected_close_at")
	if (duration.Kind == jsvalue.Number && duration.Num == -1 || duration.Kind == jsvalue.String && duration.MustString() == "-1") &&
		closeAt.Kind == jsvalue.String && len(closeAt.Text) == 0 {
		return false
	}
	transport, ok := legacyValveTransport(row.Get("transport_json"))
	return ok && !planPresent(transport.Get("physical_run"))
}

// legacyValveCompatibility is legacyV1CompatibilityForRow. For a row without
// a command id, parsePhysicalRun reports a run only for a malformed transport
// or a physical_run marker, which legacyValveTransport already rules out.
func legacyValveCompatibility(row jsvalue.Value) (jsvalue.Value, bool) {
	if planPresent(row.Get("command_id")) || row.Get("trigger").Kind != jsvalue.String || row.Get("trigger").MustString() != "on_valve_schedule" {
		return jsvalue.Value{}, false
	}
	duration := row.Get("commanded_duration_seconds")
	if !valveWhole(duration, 1, 9007199254740991) || !validArchiveInstant(row.Get("commanded_at")) || !validArchiveInstant(row.Get("expected_close_at")) {
		return jsvalue.Value{}, false
	}
	transport, ok := legacyValveTransport(row.Get("transport_json"))
	if !ok || planPresent(transport.Get("physical_run")) {
		return jsvalue.Value{}, false
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("version", jsvalue.Num(1)), p("source", jsvalue.Str("preexisting_on_valve_schedule")),
		p("expectation_id", row.Get("expectation_id")), p("commanded_at", row.Get("commanded_at")),
		p("commanded_duration_seconds", duration), p("expected_close_at", row.Get("expected_close_at"))), true
}

// legacyAdoptedTransport is the adoption's
// `transport_json ? JSON.parse(transport_json) : {}` with a parse failure as
// {}. A Buffer parses through its UTF-8 text.
func legacyAdoptedTransport(v jsvalue.Value) jsvalue.Value {
	if !v.Truthy() {
		return jsvalue.Obj()
	}
	text := storedOfJS(v).jsString()
	parsed, err := jsvalue.Parse([]byte(text))
	if err != nil || parsed.Kind != jsvalue.Object {
		// JSON.parse accepted it (a candidate's transport is a plain object),
		// so only a Buffer whose text is not an object lands here.
		return jsvalue.Obj()
	}
	return parsed
}

// valveTriggerBackfill is workers.js runTriggerBackfill: every statement runs
// on its own, outside any transaction and without the valve writer, as in
// 0.9. A throw ends the tick; an emit failure is only logged.
func (b *backend) valveTriggerBackfill(ctx context.Context) error {
	type backfillRow struct{ id, eui, command, commanded storedValue }
	rows, err := b.db.QueryContext(ctx, "SELECT expectation_id, device_eui, command_id, commanded_at FROM valve_actuation_expectations WHERE trigger IS NULL ORDER BY commanded_at DESC LIMIT 200")
	if err != nil {
		return err
	}
	var pending []backfillRow
	for rows.Next() {
		var r backfillRow
		if err := rows.Scan(&r.id, &r.eui, &r.command, &r.commanded); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	exists := func(query string, args ...any) (bool, error) {
		var one int64
		err := b.db.QueryRowContext(ctx, query, args...).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	for _, r := range pending {
		trigger := "manual"
		if r.command.truthy() {
			once, err := exists("SELECT 1 AS x FROM irrigation_events WHERE reason='one_time_open' AND payload_json LIKE ? LIMIT 1", "%"+r.command.jsString()+"%")
			if err != nil {
				return err
			}
			if once {
				trigger = "one_time"
			} else if cloud, err := exists("SELECT 1 AS x FROM applied_commands WHERE command_id=? LIMIT 1", r.command.bindJS()); err != nil {
				return err
			} else if cloud {
				trigger = "cloud_command"
			}
		}
		if trigger == "manual" {
			var reason storedValue
			err := b.db.QueryRowContext(ctx, `SELECT reason FROM actuator_log WHERE UPPER(deveui)=UPPER(?)
				AND datetime(created_at) BETWEEN datetime(?, '-2 minutes') AND datetime(?, '+2 minutes') ORDER BY created_at DESC LIMIT 1`,
				r.eui.bindJS(), r.commanded.bindJS(), r.commanded.bindJS()).Scan(&reason)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && strings.HasPrefix(reason.orString(""), "scheduler_") {
				trigger = "trigger_based"
			}
		}
		if _, err := b.db.ExecContext(ctx, "UPDATE valve_actuation_expectations SET trigger=? WHERE expectation_id=? AND trigger IS NULL", trigger, r.id.bindJS()); err != nil {
			return err
		}
	}
	// One runtime emit per device of the batch (new Set: a Buffer key is
	// never equal to another).
	seen := map[string]bool{}
	for _, r := range pending {
		if key, ok := r.eui.key(); ok {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		b.emitValveRuntime(ctx, r.eui.jsString())
	}

	volumes, err := b.db.QueryContext(ctx, `SELECT vae.expectation_id, vae.device_eui, vae.zone_id, vae.commanded_duration_seconds,
      vs.flow_rate_lpm AS valve_flow_rate_lpm, vs.flow_rate_source AS valve_flow_rate_source,
      zic.measured_flow_rate_lpm AS zone_flow_rate_lpm
    FROM valve_actuation_expectations vae
    LEFT JOIN valve_settings vs ON vs.device_eui = vae.device_eui
    LEFT JOIN zone_irrigation_calibration zic ON zic.zone_id = vae.zone_id
    WHERE vae.volume_source='unknown' AND vae.commanded_duration_seconds > 0`)
	if err != nil {
		return err
	}
	type volumeRow struct{ id, eui, zone, duration, valveRate, valveSource, zoneRate storedValue }
	var unknown []volumeRow
	for volumes.Next() {
		var r volumeRow
		if err := volumes.Scan(&r.id, &r.eui, &r.zone, &r.duration, &r.valveRate, &r.valveSource, &r.zoneRate); err != nil {
			volumes.Close()
			return err
		}
		unknown = append(unknown, r)
	}
	if err := volumes.Close(); err != nil {
		return err
	}
	if err := volumes.Err(); err != nil {
		return err
	}
	// touchedExpectationDeviceEuis: a Map in insertion order; setting a key
	// again keeps its place and takes the later device.
	type touched struct {
		id  storedValue
		eui storedValue
	}
	var order []touched
	index := map[string]int{}
	touch := func(id, eui storedValue) {
		if key, ok := id.key(); ok {
			if i, seen := index[key]; seen {
				order[i].eui = eui
				return
			}
			index[key] = len(order)
		}
		order = append(order, touched{id, eui})
	}
	for _, r := range pending {
		touch(r.id, r.eui)
	}
	for _, r := range unknown {
		var rate float64
		var source string
		switch {
		case r.valveRate.notNull():
			rate, source = r.valveRate.number(), "valve_"+r.valveSource.orString("estimated")
		case r.zoneRate.notNull():
			rate, source = r.zoneRate.number(), "zone_calibration"
		default:
			continue
		}
		liters := jsnum.Round(rate * r.duration.number() / 60)
		if _, err := b.db.ExecContext(ctx, `UPDATE valve_actuation_expectations SET flow_rate_lpm=?, flow_rate_source=?,
			estimated_gross_liters=?, volume_source='estimated_duration_flow_rate' WHERE expectation_id=?`,
			jsSQLNumber(rate), source, jsSQLNumber(liters), r.id.bindJS()); err != nil {
			return err
		}
		touch(r.id, r.eui)
	}
	for _, t := range order {
		if err := emitValveActuationArchive(ctx, b.db, t.eui.jsString(), t.id.jsString()); err != nil {
			log.Printf("[valve-control] runTriggerBackfill: actuation-archive emit failed for %s: %v", t.id.jsString(), err)
		}
	}
	return nil
}

// jsSQLNumber binds a JavaScript number into a REAL column: SQLite stores
// the NaN node-sqlite3 binds as NULL, and REAL affinity makes the integer
// node-sqlite3 binds for an int32 value the same REAL.
func jsSQLNumber(n float64) any {
	if math.IsNaN(n) {
		return nil
	}
	return n
}

// reconciliationGrace is RECONCILIATION_GRACE_SEC.
const reconciliationGrace = 1800 * time.Second

// valveObservationDeadline is workers.js commandObservationDeadline: none
// for a report-only row or an unreadable transport; the effect snapshot's
// future_effect_end; for a row without a snapshot and without a phase whose
// duration is positive, its expected_close_at.
func valveObservationDeadline(row jsvalue.Value) (int64, bool) {
	if report, _ := planPhysicalRun(row); report {
		return 0, false
	}
	transport := jsvalue.Nil()
	if raw := row.Get("transport_json"); raw.Truthy() {
		parsed, err := jsvalue.Parse([]byte(storedOfJS(raw).jsString()))
		if err != nil {
			return 0, false
		}
		transport = parsed
	}
	instant := func(v jsvalue.Value) (int64, bool) {
		if v.Kind != jsvalue.String {
			return 0, false
		}
		at, ok := valveAckInstant(v.MustString())
		if !ok {
			return 0, false
		}
		return at.UnixMilli(), true
	}
	if snapshot := transport.Get("effect_snapshot"); snapshot.Truthy() {
		return instant(snapshot.Get("future_effect_end"))
	}
	if !transport.Get("phase").Truthy() && row.Get("commanded_duration_seconds").MustNumber() > 0 {
		return instant(row.Get("expected_close_at"))
	}
	return 0, false
}

// stregaReconciliationTick is runReconciliationTick. Each due row moves in
// its own transaction after a compare-and-set re-read; the runtime and
// archive emits run inside it and only log their failures. No valve writer
// is taken, as in 0.9. A throw reaches the monitor's node.error, which the
// System Admin tab's Record Error catch counts.
func (b *backend) stregaReconciliationTick(ctx context.Context) error {
	if err := b.reconcileStregaRows(ctx, eventTraceNow()); err != nil {
		return fmt.Errorf("STREGA reconciliation failed: %w", err)
	}
	return nil
}

func (b *backend) reconcileStregaRows(ctx context.Context, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	nowMS := now.UnixMilli()
	active, err := queryZones(ctx, b.db, `SELECT vae.*, d.user_id AS device_user_id, d.irrigation_zone_id AS device_irrigation_zone_id
		FROM valve_actuation_expectations vae LEFT JOIN devices d ON d.deveui=vae.device_eui
		WHERE vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.rowid`)
	if err != nil {
		return err
	}
	for _, row := range active {
		deadline, ok := valveObservationDeadline(row)
		if !ok || nowMS <= deadline+reconciliationGrace.Milliseconds() {
			continue
		}
		state := row.Get("reconciliation_state").MustString()
		next := "STALE_NO_OBSERVATION"
		if state == "OBSERVED_RUNNING" {
			next = "STALE_OPEN_OBSERVED"
		}
		if err := b.reconcileStregaRow(ctx, row, state, next); err != nil {
			return err
		}
	}
	// #601: resolve every OPEN target no live actuation backs any more. A
	// failure is logged and the next valve still runs.
	targets, err := b.valveDeviceKeys(ctx, "SELECT deveui FROM devices WHERE type_id='STREGA_VALVE' AND deleted_at IS NULL AND target_state='OPEN' ORDER BY deveui")
	if err != nil {
		return err
	}
	for _, valve := range targets {
		if _, err := b.db.ExecContext(ctx, `UPDATE devices SET target_state='CLOSED', sync_version=COALESCE(sync_version, 0) + 1
			WHERE UPPER(deveui)=UPPER(?) AND target_state='OPEN' AND NOT EXISTS (SELECT 1 FROM valve_actuation_expectations
			WHERE UPPER(device_eui)=UPPER(?) AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING'))`,
			valve.bindJS(), valve.bindJS()); err != nil {
			log.Printf("[valve-control] target_state resolution failed for %s: %v", valve.jsString(), err)
		}
	}
	return nil
}

func (b *backend) reconcileStregaRow(ctx context.Context, row jsvalue.Value, state, next string) error {
	id := row.Get("expectation_id")
	eui := row.Get("device_eui").MustString()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current storedValue
	err = tx.QueryRowContext(ctx, "SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id=?", storedOfJS(id).bindJS()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !current.is(state) {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET reconciliation_state=? WHERE expectation_id=?", next, storedOfJS(id).bindJS()); err != nil {
		return err
	}
	if err := emitPlanRuntime(ctx, tx, eui, eventTraceNow()); err != nil {
		log.Printf("[valve-control] reconciliation runtime emit failed: %v", err)
	}
	if err := emitValveActuationArchive(ctx, tx, eui, id.MustString()); err != nil {
		log.Printf("[valve-control] reconciliation archive emit failed: %v", err)
	}
	return tx.Commit()
}
