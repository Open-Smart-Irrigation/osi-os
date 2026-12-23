package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
	"unicode/utf16"

	"google.golang.org/grpc/status"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const pendingValvePlan = "valve_snapshot_pending:"
const emittedValvePlan = "valve_snapshot_emitted:"

// pendingPlansSQL is store.js listSnapshotPending. The gateway's sqlite3
// matches a BLOB key with LIKE as text; modernc is built with
// SQLITE_LIKE_DOESNT_MATCH_BLOBS, so the key is cast first. ORDER BY key still
// sorts by storage class (TEXT keys before BLOB keys), as on the gateway.
const pendingPlansSQL = "SELECT key,value FROM app_settings WHERE CAST(key AS TEXT) LIKE 'valve_snapshot_pending:%' ORDER BY key"
const planPushPurposes = "('WEEKDAY_PLAN','DAYMASK_PLAN','SCHEDULER_STATUS')"
const planRowsSQL = "SELECT * FROM valve_schedules WHERE UPPER(device_eui)=? AND deleted_at IS NULL ORDER BY kind,start_time,fire_at"

func (b *backend) createValveSchedule(ctx context.Context, eui string, fallback storedValue, session auth.Session, scoped bool, row jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	kind := row.Get("kind").MustString()
	var state any
	if kind == "WEEKLY" {
		existing, err := queryZones(ctx, b.db, planRowsSQL, eui)
		if err != nil {
			return jsvalue.Value{}, err
		}
		if plan := compileValvePlan(append(existing, row)); len(plan.errors) > 0 {
			return jsvalue.Value{}, plan.conflict(false)
		}
	} else {
		state = "PENDING"
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer tx.Rollback()
	tz, err := authorizeValveSchedule(ctx, tx, eui, session, scoped)
	if err != nil {
		return jsvalue.Value{}, err
	}
	// row.timezone = freshDevice.zone_timezone || tzFallback, bound as read.
	timezone := timezoneChain(tz, fallback)
	row.Set(p("timezone", timezone.json()))
	_, err = tx.ExecContext(ctx, `INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,label,weekdays_mask,
		start_time,fire_at,duration_minutes,timezone,enabled,once_state) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		row.Get("schedule_uuid").MustString(), eui, kind, scheduleSQLValue(row.Get("label")), scheduleSQLValue(row.Get("weekdays_mask")),
		scheduleSQLValue(row.Get("start_time")), scheduleSQLValue(row.Get("fire_at")), row.Get("duration_minutes").Num,
		timezone.bindJS(), row.Get("enabled").Num, state)
	if err != nil {
		return jsvalue.Value{}, err
	}
	schedules, err := queryZones(ctx, tx, planRowsSQL, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	conditional, err := planScheduleMode(ctx, tx, schedules)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if err := invalidatePlanLifecycle(ctx, tx, eui, now); err != nil {
		return jsvalue.Value{}, err
	}
	if err := tx.Commit(); err != nil {
		return jsvalue.Value{}, err
	}
	var count int
	var waitsFor jsvalue.Value
	if kind == "WEEKLY" {
		if conditional {
			count, err = b.compileConditionalClear(ctx, eui, "conversion", now, true)
		} else {
			count, waitsFor, err = b.queueFixedPlan(ctx, eui, fallback.jsString(), now)
		}
		if err != nil {
			return jsvalue.Value{}, err
		}
	}
	return jsvalue.Obj(p("schedule", row), p("pushes_queued", jsvalue.Num(float64(count))),
		p("conversion_waits_for", waitsFor)), nil
}

func scheduleSQLValue(v jsvalue.Value) any {
	switch v.Kind {
	case jsvalue.String:
		return v.MustString()
	case jsvalue.Number:
		return v.Num
	default:
		return nil
	}
}

func (b *backend) queueValvePlanResend(ctx context.Context, eui, fallback string, now time.Time) (int, jsvalue.Value, error) {
	var waits jsvalue.Value
	control, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return 0, waits, err
	}
	if err := validatePlanControl(control); err != nil {
		return 0, waits, err
	}
	if control.Get("mode").MustString() == "LIFECYCLE_CLEAR" {
		count, err := b.resendLifecycleClear(ctx, eui, control, now, true)
		return count, waits, err
	}
	schedules, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return 0, waits, err
	}
	conditional, err := planScheduleMode(ctx, b.db, schedules)
	if err != nil {
		return 0, waits, err
	}
	if conditional {
		count, err := b.compileConditionalClear(ctx, eui, "resend", now, true)
		return count, waits, err
	}
	return b.queueFixedPlan(ctx, eui, fallback, now)
}

func fixedPlanFrames(ctx context.Context, db scheduleQueryer, eui string, leavingConditional bool) ([]planPush, error) {
	return fixedStatusFrames(ctx, db, eui, leavingConditional, "", false)
}

func fixedStatusFrames(ctx context.Context, db scheduleQueryer, eui string, leavingConditional bool, override string, statusOnlyOnConflict bool) ([]planPush, error) {
	schedules, err := queryZones(ctx, db, planRowsSQL, eui)
	if err != nil {
		return nil, err
	}
	plan := compileValvePlan(schedules)
	if len(plan.errors) > 0 && !statusOnlyOnConflict {
		return nil, plan.conflict(true)
	}
	settings, err := planSettings(ctx, db, eui)
	if err != nil {
		return nil, err
	}
	var status byte
	if override == "" {
		override = settings.Get("scheduler_status").MustString()
	}
	switch jsvalue.Upper(override) {
	case "ACTIVE":
		status = '0'
	case "SKIP_TODAY":
		status = '1'
	case "DEACTIVATED":
		status = '2'
	default:
		return nil, scheduleRefusal(422, "invalid_status", "invalid_status")
	}
	pushes := []planPush{{purpose: "SCHEDULER_STATUS", port: 21, data: []byte{status}}}
	if len(plan.errors) > 0 {
		return pushes, nil
	}
	if !leavingConditional {
		var hasPlan bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM valve_schedules WHERE UPPER(device_eui)=? AND kind='WEEKLY')
			OR EXISTS(SELECT 1 FROM valve_schedule_pushes WHERE UPPER(device_eui)=? AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN'))`,
			eui, eui).Scan(&hasPlan)
		if err != nil || !hasPlan {
			return pushes, err
		}
	}
	flag := jsvalue.Lower(jsvalue.Trim(scheduleGatewaySetting(ctx, db, "valve_gen2_snapshot_clear_prefix")))
	clearPrefix := slices.Contains([]string{"1", "true", "yes", "on"}, flag)
	return append(pushes, weekdayFrames(plan.days, settings.Get("strega_generation").MustString(), clearPrefix)...), nil
}

func (b *backend) queueFixedPlan(ctx context.Context, eui, fallback string, now time.Time) (int, jsvalue.Value, error) {
	return b.queueFixedSnapshot(ctx, eui, fallback, now, jsvalue.Value{}, b.flushPlanQueue, nil)
}

func (b *backend) queueFixedSnapshot(ctx context.Context, eui, fallback string, now time.Time, patch jsvalue.Value, flush func(context.Context, string, string, time.Time) (planFlushResult, error), record func(string, string, []planPush) error) (int, jsvalue.Value, error) {
	snap, err := b.queueFixedSnapshotResult(ctx, eui, fallback, now, patch, flush, record)
	if err != nil {
		return 0, snap.waits, err
	}
	return len(snap.ids), snap.waits, snap.flush.failure()
}

// fixedSnapshot is what one fixed snapshot write did: push.js queueSnapshot's
// rows, flush and superseded count, and the plan it compiled.
type fixedSnapshot struct {
	ids        []jsvalue.Value
	waits      jsvalue.Value
	flush      planFlushResult
	flushRan   bool
	superseded int64
	plan       valvePlan
	generation jsvalue.Value
}

// queueFixedSnapshotResult writes the snapshot. A flush the transport did not
// confirm is in the result, not an error: the snapshot is committed.
func (b *backend) queueFixedSnapshotResult(ctx context.Context, eui, fallback string, now time.Time, patch jsvalue.Value, flush func(context.Context, string, string, time.Time) (planFlushResult, error), record func(string, string, []planPush) error) (fixedSnapshot, error) {
	var snap fixedSnapshot
	control, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return snap, err
	}
	leavingConditional := control.Get("mode").MustString() == "CONDITIONAL" || control.Get("desired_revision").Truthy()
	if err := b.invalidateFixedTransition(ctx, eui, fallback, &control, now); err != nil {
		return snap, err
	}
	if leavingConditional {
		conflict, _, err := b.planConflictUnion(ctx, eui, "conditional-mode-change", now)
		if err != nil {
			return snap, err
		}
		reason := "fixed_mode"
		if conflict.Truthy() {
			reason = "fixed_mode_pending_open"
			snap.waits = conflict
		}
		setFixedPlanMode(&control, reason)
		if err := b.savePlanControl(ctx, eui, control); err != nil {
			return snap, err
		}
	}
	statusOnlyOnConflict := patch.Get("scheduler_status").Kind != jsvalue.Undefined
	override := patch.Get("scheduler_status").OrEmpty().MustString()
	if _, err := fixedStatusFrames(ctx, b.db, eui, leavingConditional, override, statusOnlyOnConflict); err != nil {
		return snap, err
	}
	blocked, err := planBlockingObservation(ctx, b.db, eui)
	if err != nil {
		return snap, err
	}
	if !blocked {
		snap.flush, err = flush(ctx, eui, "plan_push", now)
		if err != nil {
			return snap, err
		}
		snap.flushRan = true
	}
	flushed := snap.flush
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return snap, err
	}
	defer tx.Rollback()
	if err := writeValveSettings(ctx, tx, eui, patch); err != nil {
		return snap, err
	}
	pushes, err := fixedStatusFrames(ctx, tx, eui, leavingConditional, "", statusOnlyOnConflict)
	if err != nil {
		return snap, err
	}
	if snap.superseded, err = supersedePlanPushesCount(ctx, tx, eui); err != nil {
		return snap, err
	}
	if flushed.ok || flushed.id != "" {
		if err := supersedePlanClock(ctx, tx, eui, flushed); err != nil {
			return snap, err
		}
	}
	ids, err := insertPlanPushes(ctx, tx, eui, pushes, jsvalue.Value{})
	if err != nil {
		return snap, err
	}
	schedules, err := queryZones(ctx, tx, planRowsSQL, eui)
	if err != nil {
		return snap, err
	}
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return snap, err
	}
	snap.plan, snap.generation = compileValvePlan(schedules), settings.Get("strega_generation")
	stamp := jsvalue.Str(valveISO(now))
	first := stamp
	var raw sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key=?", pendingValvePlan+eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return snap, err
	}
	if prior, err := valveStoredJSON(raw.String); err == nil {
		first = zoneFallback(prior.Get("first_edited_at"), zoneFallback(prior.Get("edited_at"), stamp))
	}
	p := jsvalue.Property
	pending := jsvalue.Obj(p("edited_at", stamp), p("first_edited_at", first), p("push_ids", jsvalue.Arr(ids...)))
	if err := setPlanMarker(ctx, tx, pendingValvePlan+eui, pending); err != nil {
		return snap, err
	}
	if err := emitPlanRuntime(ctx, tx, eui, eventTraceNow()); err != nil {
		log.Printf("valve snapshot runtime: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return snap, err
	}
	if record != nil {
		if err := record(eui, "snapshot", pushes); err != nil {
			return snap, err
		}
	}
	snap.ids = ids
	return snap, nil
}

func setPlanMarker(ctx context.Context, tx *farmTx, key string, value jsvalue.Value) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value,updated_at)
		VALUES (?,?,strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, valveJSON(value))
	return err
}

func supersedePlanPushes(ctx context.Context, tx planWriter, eui string) error {
	_, err := supersedePlanPushesCount(ctx, tx, eui)
	return err
}

// supersedePlanPushesCount is store.supersedeOutstanding: the number of
// queued snapshot rows it superseded.
func supersedePlanPushesCount(ctx context.Context, tx planWriter, eui string) (int64, error) {
	result, err := tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE UPPER(device_eui)=? AND state='QUEUED' AND purpose IN "+planPushPurposes, eui)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func planBlockingObservation(ctx context.Context, db scheduleQueryer, eui string) (bool, error) {
	rows, err := queryZones(ctx, db, `SELECT reconciliation_state,transport_json FROM valve_actuation_expectations
		WHERE UPPER(device_eui)=? AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')`, eui)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		state, err := valveStoredJSON(row.Get("transport_json").OrEmpty().MustString())
		if err != nil || row.Get("reconciliation_state").MustString() == "PENDING_OBSERVATION" ||
			state.Get("physical_run").Kind != jsvalue.Undefined && state.Get("physical_run").Kind != jsvalue.Null {
			return true, nil
		}
	}
	return false, nil
}

func (b *backend) emitPendingValvePlans(ctx context.Context, now time.Time) error {
	pending, err := queryZones(ctx, b.db, pendingPlansSQL)
	if err != nil {
		return err
	}
	var radio *valveRadio
	defer func() {
		if radio != nil {
			radio.conn.Close()
		}
	}()
	for _, row := range pending {
		eui := pendingPlanDevice(row.Get("key"))
		transportDown := false
		err := func() error {
			unlock, err := b.valves.lock(ctx, eui, "")
			if err != nil {
				return err
			}
			defer unlock()
			raw := row.Get("value").MustString()
			pendingPlan, _ := valveStoredJSON(raw)
			edited := valveInstant(pendingPlan.Get("edited_at").MustString())
			first := valveInstant(zoneFallback(pendingPlan.Get("first_edited_at"), pendingPlan.Get("edited_at")).MustString())
			capReached := !first.IsZero() && now.Sub(first) >= 5*time.Minute
			if age := now.Sub(edited); !capReached && !edited.IsZero() && age < 30*time.Second && age >= -30*time.Second {
				return nil
			}
			if !capReached {
				blocked, err := planBlockingObservation(ctx, b.db, eui)
				if err != nil || blocked {
					return err
				}
			}
			if radio == nil {
				// A transport that cannot be built leaves all remaining
				// snapshots pending and the clock tick continues.
				if configErr := chirpstackClientConfigError(); configErr != nil {
					log.Printf("valve snapshots stay pending: %v", configErr)
					transportDown = true
					return nil
				}
				var err error
				radio, err = openValveRadio()
				if err != nil {
					return err
				}
			}
			// takeValvePlan checks the pending marker under the writer.
			if _, valid := normalizeValveDispatchEUI(eui); !valid {
				return fmt.Errorf("valve snapshot %s: %w", eui, errInvalidValveEUI)
			}
			rows, err := takeValvePlan(ctx, b.db, eui, raw, pendingPlan.Get("push_ids").List)
			if err != nil {
				return err
			}
			for i, row := range rows {
				phase, sendErr := enqueuePlanPush(ctx, b, radio, eui, row)
				if phase != "ACCEPTED" {
					lostErr := b.markValvePlanLost(ctx, eui, rows[i:])
					return errors.Join(sendErr, lostErr, errors.New("valve snapshot enqueue ended in "+phase))
				}
			}
			return nil
		}()
		if err != nil || transportDown {
			return err
		}
	}
	return nil
}

// pendingPlanDevice is parsePending's key.slice(SNAPSHOT_PENDING_PREFIX.length)
// followed by emitPendingSnapshots' String(p.device_eui).toUpperCase(). The
// slice cuts at the prefix length whatever the key's first characters are
// (LIKE is case-insensitive and its _ matches any character): a TEXT key in
// UTF-16 units, a BLOB key (a Buffer) in bytes, decoded as UTF-8 by String().
func pendingPlanDevice(key jsvalue.Value) string {
	n := len(pendingValvePlan)
	if data, ok := storedBufferBytes(key); ok {
		if len(data) <= n {
			return ""
		}
		return jsvalue.Upper(string(jsvalue.DecodeUTF8(data[n:])))
	}
	units := utf16.Encode([]rune(key.MustString()))
	if len(units) <= n {
		return ""
	}
	return jsvalue.Upper(string(utf16.Decode(units[n:])))
}

// storedBufferBytes reads back the bytes of a BLOB that queryZones turned into
// the Buffer object node-sqlite3 hands the flows.
func storedBufferBytes(v jsvalue.Value) ([]byte, bool) {
	if v.Kind != jsvalue.Object || v.Get("type").Kind != jsvalue.String || v.Get("type").MustString() != "Buffer" {
		return nil, false
	}
	list := v.Get("data").List
	data := make([]byte, len(list))
	for i, b := range list {
		data[i] = byte(b.Num)
	}
	return data, true
}

// takeValvePlan is emitPendingSnapshots' transaction: getSnapshotPending and
// clearSnapshotPending address the marker by SNAPSHOT_PENDING_PREFIX + eui,
// not by the listed key, so a listed key in another case or storage class
// (a BLOB) clears and sends nothing unless that TEXT marker holds the same
// value.
func takeValvePlan(ctx context.Context, db *farmDB, eui, raw string, pendingIDs []jsvalue.Value) ([]jsvalue.Value, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	deleted, err := tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=? AND value=?", pendingValvePlan+eui, raw)
	if err != nil {
		return nil, err
	}
	if n, err := deleted.RowsAffected(); n == 0 || err != nil {
		return nil, err
	}
	rows, err := queryZones(ctx, tx, `SELECT push_id,fport,payload_hex,transport_json FROM valve_schedule_pushes
		WHERE UPPER(device_eui)=? AND state='QUEUED' AND push_id IN (SELECT value FROM json_each(?))
		ORDER BY rowid`, eui, valveJSON(jsvalue.Arr(pendingIDs...)))
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row jsvalue.Value) bool {
		state, _ := valveStoredJSON(row.Get("transport_json").OrEmpty().MustString())
		phase := state.Get("phase")
		return (phase.Kind == jsvalue.String && phase.Truthy()) ||
			state.Get("lifecycle_clear_revision").Kind == jsvalue.String
	})
	if len(rows) > 0 {
		ids := make([]jsvalue.Value, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.Get("push_id"))
		}
		p := jsvalue.Property
		emitted := jsvalue.Obj(p("emitted_at", jsvalue.Str(valveISO(eventTraceNow()))), p("push_ids", jsvalue.Arr(ids...)))
		if err := setPlanMarker(ctx, tx, emittedValvePlan+eui, emitted); err != nil {
			return nil, err
		}
	}
	return rows, tx.Commit()
}

func enqueuePlanPush(ctx context.Context, b *backend, radio *valveRadio, eui string, row jsvalue.Value) (string, error) {
	phase, _, err := enqueuePlanPushQueued(ctx, b, radio, eui, row)
	return phase, err
}

// enqueuePlanPushQueued is enqueuePlanPush with the queue id ChirpStack
// returned for an accepted frame.
func enqueuePlanPushQueued(ctx context.Context, b *backend, radio *valveRadio, eui string, row jsvalue.Value) (string, string, error) {
	phase, queueID, problem, claimErr, persistErr := enqueuePlanPushAttempt(ctx, b, radio, eui, row)
	if claimErr != nil {
		return "write_failed", "", claimErr
	}
	if persistErr == nil {
		return phase, queueID, problem
	}
	return phase, queueID, errors.Join(problem, persistErr)
}

// enqueuePlanPushAttempt keeps enqueuePlanPushQueued's failures apart:
// problem is the transport outcome, claimErr a claim that failed before any
// frame left, persistErr a failed write of the transport outcome.
func enqueuePlanPushAttempt(ctx context.Context, b *backend, radio *valveRadio, eui string, row jsvalue.Value) (phase, queueID string, problem, claimErr, persistErr error) {
	db := b.db
	device, valid := normalizeValveDispatchEUI(eui)
	if !valid {
		return "invalid_device_eui", "", errInvalidValveEUI, nil, nil
	}
	id, port := row.Get("push_id").MustString(), uint32(row.Get("fport").Num)
	frame, err := hex.DecodeString(row.Get("payload_hex").MustString())
	if err != nil {
		return "enqueue_failed_before_acceptance", "", err, nil, nil
	}
	// enqueueValveCommand's claim read, before the claim. A plan push gets
	// no receipt or trusted stamp; only the rejection records depend on it.
	b.checkValveObservationClock()
	raw := row.Get("transport_json").OrEmpty().MustString()
	state, err := valveStoredJSON(raw)
	if err != nil || state.Get("phase").Truthy() {
		return "", "", nil, errors.Join(err, errors.New("plan push no longer claimable")), nil
	}
	valveAttemptAt(&state, eventTraceNow())
	if err := claimPlanPush(ctx, db, id, raw, valveJSON(state)); err != nil {
		return "", "", nil, err, nil
	}
	phase, queueID, problem = radio.enqueueValveFrame(ctx, device, port, frame, &state)
	if st, ok := status.FromError(problem); problem != nil && ok && phase == "UNKNOWN" {
		state.Set(jsvalue.Property("error", jsvalue.Str(st.Message())))
	}
	_, persistErr = db.ExecContext(ctx, "UPDATE valve_schedule_pushes SET transport_json=? WHERE push_id=?", valveJSON(state), id)
	return phase, queueID, problem, nil, persistErr
}

// claimPlanPush records the attempt on a QUEUED push whose transport is still
// raw. A plan makes the valve open on its own schedule, so the claim is on disk
// before the frame leaves.
func claimPlanPush(ctx context.Context, db *farmDB, id, raw, attempted string) error {
	tx, err := db.beginDurableTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE valve_schedule_pushes SET transport_json=?
		WHERE push_id=? AND state='QUEUED' AND COALESCE(transport_json,'')=?`, attempted, id, raw)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); n != 1 || err != nil {
		return errors.Join(err, errors.New("plan push no longer claimable"))
	}
	return tx.Commit()
}

func (b *backend) markValvePlanLost(ctx context.Context, eui string, rows []jsvalue.Value) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET state='FAILED',error='not_resent_q02c' WHERE push_id=? AND state='QUEUED'",
			row.Get("push_id").MustString()); err != nil {
			return err
		}
	}
	if err := emitPlanRuntime(ctx, tx, eui, eventTraceNow()); err != nil {
		log.Printf("valve snapshot loss runtime: %v", err)
	}
	return tx.Commit()
}
