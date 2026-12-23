package main

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jscollate"
	"osi-edge/internal/jsvalue"
)

func validValveLifecycle(value jsvalue.Value) bool {
	if value.Kind != jsvalue.Object || !valveWhole(value.Get("v"), 1, 1) ||
		!lifecycleText(value.Get("revision")) || !lifecycleText(value.Get("reason")) ||
		!lifecycleText(value.Get("prepared_at")) ||
		!lifecycleEnum(value.Get("state"), "PENDING", "READY", "SUPERSEDED") ||
		!lifecycleEnum(value.Get("generation"), "GEN1", "GEN2") {
		return false
	}
	device := value.Get("device")
	eui := device.Get("device_eui")
	if device.Kind != jsvalue.Object || !lifecycleInteger(device.Get("row_id")) ||
		eui.Kind != jsvalue.String || !hex16.MatchString(eui.MustString()) ||
		!lifecycleEnum(device.Get("type_id"), valveType) ||
		!lifecycleOptional(device.Get("user_id"), lifecycleInteger) ||
		!lifecycleOptional(device.Get("irrigation_zone_id"), lifecycleInteger) ||
		!lifecycleOptional(device.Get("deleted_at"), lifecycleText) {
		return false
	}
	zone, policy := value.Get("zone"), value.Get("policy")
	if !validLifecycleResource(zone, "zone_uuid") || !validLifecycleResource(policy, "policy_uuid") ||
		(policy.Kind == jsvalue.Object && !valveWhole(policy.Get("enabled"), 0, 1)) {
		return false
	}
	for _, key := range []string{"retired_schedules", "live_schedule_snapshot"} {
		schedules := value.Get(key)
		if schedules.Kind != jsvalue.Array || slices.ContainsFunc(schedules.List, func(row jsvalue.Value) bool {
			return !validLifecycleSchedule(row, eui)
		}) {
			return false
		}
	}
	return true
}

func lifecycleText(value jsvalue.Value) bool {
	return value.Kind == jsvalue.String && jsvalue.Trim(value.MustString()) != ""
}

func lifecycleInteger(value jsvalue.Value) bool {
	return valveWhole(value, 0, math.MaxFloat64)
}

func lifecycleOptional(value jsvalue.Value, valid func(jsvalue.Value) bool) bool {
	return value.Kind == jsvalue.Undefined || value.Kind == jsvalue.Null || valid(value)
}

func lifecycleEnum(value jsvalue.Value, allowed ...string) bool {
	return value.Kind == jsvalue.String && slices.Contains(allowed, value.MustString())
}

func validLifecycleResource(value jsvalue.Value, id string) bool {
	return value.Kind == jsvalue.Null || (value.Kind == jsvalue.Object &&
		lifecycleText(value.Get(id)) && lifecycleInteger(value.Get("sync_version")) &&
		lifecycleOptional(value.Get("deleted_at"), lifecycleText))
}

func validLifecycleSchedule(row, eui jsvalue.Value) bool {
	minutes := row.Get("duration_minutes")
	if row.Kind != jsvalue.Object || !lifecycleText(row.Get("schedule_uuid")) ||
		!valveEffectValuesEqual(row.Get("device_eui"), eui) || !lifecycleEnum(row.Get("kind"), "WEEKLY", "ONCE") ||
		!lifecycleText(row.Get("timezone")) || !valveWhole(row.Get("enabled"), 0, 1) ||
		!lifecycleInteger(row.Get("sync_version")) || minutes.Kind != jsvalue.Number || !(minutes.Num >= 0 && minutes.Num <= math.MaxFloat64) {
		return false
	}
	mask := row.Get("weekdays_mask")
	if mask.Kind != jsvalue.Null && mask.Kind != jsvalue.Undefined && !valveWhole(mask, 0, 127) {
		return false
	}
	for _, key := range []string{"label", "start_time", "fire_at", "once_state", "once_fired_at", "deleted_at", "condition_policy_uuid", "effective_from"} {
		if !lifecycleOptional(row.Get(key), lifecycleText) {
			return false
		}
	}
	return true
}

func (b *backend) sendPendingLifecycleClear(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value, now time.Time, lazy bool) error {
	_, failure, err := b.sendLifecycleClearResult(ctx, eui, control, rows, now, lazy)
	if err != nil {
		return errors.Join(failure, err)
	}
	return failure
}

// sendLifecycleClearResult is the body of push.js
// sendPreparedLifecycleClearLocked. It returns the 0.9 result object, the
// transport failure the timers report as an error, and any storage error.
// The flush always runs on the lazy radio; lazy picks the frames' radio:
// the routes, the cloud commands and the unclaim pass their lazy or
// stand-in transport, the valve tick keeps the strict one.
func (b *backend) sendLifecycleClearResult(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value, now time.Time, lazy bool) (jsvalue.Value, error, error) {
	p := jsvalue.Property
	var none jsvalue.Value
	if err := validatePlanControl(control); err != nil {
		return none, nil, err
	}
	lifecycle := control.Get("lifecycle_clear")
	revision := control.Get("desired_revision")
	obsolete := jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(0)), p("revision", revision))
	if control.Get("mode").MustString() != "LIFECYCLE_CLEAR" || lifecycle.Get("state").MustString() == "SUPERSEDED" {
		return obsolete, nil, nil
	}
	bindingOK, err := lifecycleValveBindingMatches(ctx, b.db, eui, lifecycle)
	if err != nil {
		return none, nil, err
	}
	ids := control.Get("required_push_ids").List
	rowsValid := len(rows) == len(ids)
	for _, row := range rows {
		transport, err := valveStoredJSON(row.Get("transport_json").OrEmpty().MustString())
		if err != nil || transport.Get("lifecycle_clear_revision").MustString() != revision.MustString() {
			rowsValid = false
		}
	}
	if !bindingOK || !rowsValid {
		reason := "binding_changed"
		if bindingOK {
			reason = "required_push_set_changed"
			obsolete.Set(p("invalidRequiredSet", jsvalue.Bool(true)))
		}
		return obsolete, nil, b.supersedeLifecycleClear(ctx, eui, control, rows, reason, now)
	}

	if !slices.ContainsFunc(rows, clearPlanPushClaimable) {
		// #877: an empty sendable set with unresolved rows is not a success
		// for a resend caller.
		out := jsvalue.Obj(p("sent", jsvalue.Num(0)), p("attempted", jsvalue.Num(0)), p("revision", revision), p("nothingToSend", jsvalue.Bool(true)),
			p("readiness", zoneFallback(control.Get("readiness"), jsvalue.Nil())))
		if slices.ContainsFunc(rows, unresolvedLifecycleRow) {
			out.Set(p("transport_uncertain", jsvalue.Bool(true)))
			return out, lifecycleTransportFailure("transport_uncertain", out), nil
		}
		// A clear whose last attempt failed stays a failure with nothing left
		// to send, as after its rows went stale (push.js transportFailure).
		readiness := control.Get("readiness")
		switch {
		case readiness.Get("state").MustString() != "FAILED":
			return out, nil, nil
		case readiness.Get("reason").MustString() == "flush_failed":
			return out, lifecycleTransportFailure("transport_uncertain", out), nil
		}
		return out, lifecycleTransportFailure("transport_failed", out), nil
	}
	// #877: a client that cannot be built (push.js lazyTransport ensure())
	// records no attempt, also when an owner or an observation means the
	// flush would be skipped; the rows stay unattempted for the valve tick.
	// The strict radio of the tick has no ensure(): the tick itself sends
	// nothing without a config.
	if lazy && chirpstackClientConfigError() != nil {
		out := jsvalue.Obj(p("sent", jsvalue.Num(0)), p("attempted", jsvalue.Num(0)), p("revision", revision), p("pending", jsvalue.Bool(true)),
			p("reason", jsvalue.Str("transport_unavailable")), p("readiness", zoneFallback(control.Get("readiness"), jsvalue.Nil())))
		return out, lifecycleTransportFailure("transport_unavailable", out), nil
	}

	// Preserve stored required-push order across restarts.
	orderRequiredPlanRows(rows, ids)
	// The success answer carries the required rows as read before sending
	// (push.js initial.rows: every column, in required-push order).
	initial, err := queryZones(ctx, b.db, `SELECT p.* FROM json_each(?) j
		JOIN valve_schedule_pushes p ON p.push_id=j.value AND UPPER(p.device_eui)=? ORDER BY j.key`,
		valveJSON(control.Get("required_push_ids")), eui)
	if err != nil {
		return none, nil, err
	}
	conflict, err := b.planConversionConflict(ctx, eui, now)
	if err != nil {
		return none, nil, err
	}
	blocked, err := planBlockingObservation(ctx, b.db, eui)
	if err != nil {
		return none, nil, err
	}
	uncertain := slices.ContainsFunc(rows, func(row jsvalue.Value) bool {
		_, uncertain := planClearEvidence(row)
		return uncertain
	})
	var flushed jsvalue.Value
	switch {
	case conflict.Truthy(), blocked, uncertain:
		phase := "SKIPPED_UNCERTAIN_TRANSPORT"
		if conflict.Truthy() {
			phase = "SKIPPED_ACTIVE_OWNER"
		} else if blocked {
			phase = "SKIPPED_PENDING_OBSERVATION"
		}
		flushed = jsvalue.Obj(p("ok", jsvalue.Bool(true)), p("skipped", jsvalue.Bool(true)), p("phase", jsvalue.Str(phase)),
			p("conflict", zoneFallback(conflict, jsvalue.Nil())))
	default:
		var unfinished jsvalue.Value
		for _, intent := range slices.Backward(control.Get("flushes").List) {
			if intent.Get("flush_id").Truthy() && !planFlushComplete(intent) {
				unfinished = intent
				break
			}
		}
		flush, err := b.executePlanFlush(ctx, eui, "lifecycle_clear", unfinished, now)
		if err != nil {
			return none, nil, err
		}
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return none, nil, err
		}
		defer tx.Rollback()
		if err := supersedePlanClock(ctx, tx, eui, planFlushResult{id: flush.id}); err != nil {
			return none, nil, err
		}
		if err := tx.Commit(); err != nil {
			return none, nil, err
		}
		control, err = loadValveControl(ctx, b.db, eui)
		if err != nil {
			return none, nil, err
		}
		flushed = flush.wire()
		if !flush.ok {
			detail := ""
			if flush.problem != nil {
				detail = flush.problem.Error()
			}
			readiness := planClearReadiness(revision, "FAILED", "flush_failed")
			control.Set(p("readiness", readiness))
			control.Set(p("flush_failure", jsvalue.Obj(p("flush_id", jsvalue.Str(flush.id)),
				p("phase", jsvalue.Str("UNKNOWN")), p("error", jsvalue.Str(detail)))))
			return jsvalue.Obj(p("sent", jsvalue.Num(0)), p("attempted", jsvalue.Num(0)), p("revision", revision), p("flush", flushed), p("readiness", readiness)),
				flush.failure(), b.savePlanControl(ctx, eui, control)
		}
	}
	current, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return none, nil, err
	}
	if current.Get("desired_revision").MustString() != revision.MustString() {
		return obsolete, nil, nil
	}
	bindingOK, err = lifecycleValveBindingMatches(ctx, b.db, eui, lifecycle)
	if err != nil {
		return none, nil, err
	}
	if !bindingOK {
		return obsolete, nil, b.supersedeLifecycleClear(ctx, eui, current, rows, "binding_changed", now)
	}
	results, failure, err := b.sendPlanClearRowsResult(ctx, eui, current, rows, lazy)
	if err != nil {
		return none, nil, err
	}
	stored, err := loadValveControl(ctx, b.db, eui)
	if err != nil {
		return none, nil, err
	}
	// #877: sent counts the frames ChirpStack accepted in this call;
	// attempted keeps every enqueue tried, as a diagnostic.
	return jsvalue.Obj(p("sent", jsvalue.Num(float64(acceptedLifecycleCount(results)))), p("attempted", jsvalue.Num(float64(len(results)))), p("revision", revision),
		p("rows", jsvalue.Arr(initial...)), p("flush", flushed),
		p("results", jsvalue.Arr(results...)), p("readiness", zoneFallback(stored.Get("readiness"), jsvalue.Nil())),
		p("blocked", jsvalue.Bool(conflict.Truthy() || blocked))), failure, nil
}

// lifecycleTransportFailure is the 503 api.js throwTransportFailure answers
// for push.js transportFailure of a lifecycle result (#877); the cloud
// bridge reports its code and detail.
func lifecycleTransportFailure(code string, detail jsvalue.Value) error {
	return &scheduleError{status: 503, code: code, message: "Valve transport did not confirm the write", details: detail}
}

func readPlanBindingRow(ctx context.Context, db scheduleQueryer, query string, key jsvalue.Value) (jsvalue.Value, error) {
	rows, err := queryZones(ctx, db, query, scheduleSQLValue(key))
	if err != nil || len(rows) == 0 {
		return jsvalue.Nil(), err
	}
	return rows[0], nil
}

func readValveLifecycleBinding(ctx context.Context, db scheduleQueryer, eui string, policyID jsvalue.Value, retiredIDs []jsvalue.Value, retireLive bool) (jsvalue.Value, error) {
	device, err := readPlanBindingRow(ctx, db, `SELECT id AS row_id,UPPER(deveui) AS device_eui,type_id,user_id,irrigation_zone_id,deleted_at
		FROM devices WHERE UPPER(deveui)=?`, jsvalue.Str(eui))
	if err != nil || device.Get("type_id").MustString() != valveType {
		return jsvalue.Value{}, err
	}
	settings, err := planSettings(ctx, db, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	zone, err := readPlanBindingRow(ctx, db, "SELECT zone_uuid,COALESCE(sync_version,0) AS sync_version,deleted_at FROM irrigation_zones WHERE id=?", device.Get("irrigation_zone_id"))
	if err != nil {
		return jsvalue.Value{}, err
	}
	policy, err := readPlanBindingRow(ctx, db, "SELECT policy_uuid,COALESCE(sync_version,0) AS sync_version,enabled,deleted_at FROM irrigation_policies WHERE policy_uuid=?", policyID)
	if err != nil {
		return jsvalue.Value{}, err
	}
	const columns = `SELECT schedule_uuid,UPPER(device_eui) AS device_eui,kind,label,weekdays_mask,start_time,fire_at,
		duration_minutes,timezone,enabled,once_state,once_fired_at,COALESCE(sync_version,0) AS sync_version,
		deleted_at,condition_policy_uuid,effective_from FROM valve_schedules WHERE UPPER(device_eui)=?`
	// push.js sorts both lists with lifecycleScheduleSort, a stable
	// String.prototype.localeCompare sort (lifecycleScheduleSort below). The
	// SQL order is the base: for UUID-shaped values it is already NOCASE
	// order with lower case first between values equal but for case.
	const order = " ORDER BY schedule_uuid COLLATE NOCASE, schedule_uuid DESC"
	live, err := queryZones(ctx, db, columns+" AND deleted_at IS NULL"+order, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	lifecycleScheduleSort(live)
	retired := live
	if !retireLive {
		retired, err = queryZones(ctx, db, columns+" AND schedule_uuid IN (SELECT value FROM json_each(?))"+order,
			eui, valveJSON(jsvalue.Arr(retiredIDs...)))
		if err != nil || len(retired) != len(retiredIDs) {
			return jsvalue.Value{}, err
		}
		lifecycleScheduleSort(retired)
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("device", device), p("generation", settings.Get("strega_generation")), p("zone", zone),
		p("policy", policy), p("retired_schedules", jsvalue.Arr(retired...)), p("live_schedule_snapshot", jsvalue.Arr(live...))), nil
}

func lifecycleBindingKeys(binding jsvalue.Value) (jsvalue.Value, []jsvalue.Value) {
	policyID := binding.Get("policy").Get("policy_uuid")
	var retiredIDs []jsvalue.Value
	for _, schedule := range binding.Get("retired_schedules").List {
		retiredIDs = append(retiredIDs, schedule.Get("schedule_uuid"))
		if !policyID.Truthy() && schedule.Get("condition_policy_uuid").Truthy() {
			policyID = schedule.Get("condition_policy_uuid")
		}
	}
	return policyID, retiredIDs
}

func lifecycleValveBindingMatches(ctx context.Context, db scheduleQueryer, eui string, binding jsvalue.Value) (bool, error) {
	policyID, retiredIDs := lifecycleBindingKeys(binding)
	current, err := readValveLifecycleBinding(ctx, db, eui, policyID, retiredIDs, false)
	return sameValveLifecycleBinding(current, binding), err
}

func sameValveLifecycleBinding(current, saved jsvalue.Value) bool {
	for _, key := range []string{"device", "generation", "zone", "policy", "retired_schedules", "live_schedule_snapshot"} {
		value := current.Get(key)
		if value.Kind == jsvalue.Undefined || saved.Get(key).Kind == jsvalue.Undefined || valveJSON(value) != valveJSON(saved.Get(key)) {
			return false
		}
	}
	return true
}

func prepareLifecyclePlanClear(ctx context.Context, tx planWriter, eui string, binding jsvalue.Value, reason string, now time.Time) (jsvalue.Value, error) {
	return prepareLifecycleClear(ctx, tx, eui, binding, reason, now, false, true)
}

// prepareLifecycleClear is push.js prepareLifecycleClearRevisionTx (#877):
// deactivate puts the scheduler deactivate (fPort 21, ASCII '2') first, for
// the removal of the valve only; clearPlan adds the empty-plan frames. A
// removal with no stored schedule is the deactivate alone.
func prepareLifecycleClear(ctx context.Context, tx planWriter, eui string, binding jsvalue.Value, reason string, now time.Time, deactivate, clearPlan bool) (jsvalue.Value, error) {
	if !hex16.MatchString(eui) {
		return jsvalue.Value{}, scheduleRefusal(500, "invalid_device_eui", "invalid_device_eui")
	}
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if err := validatePlanControl(control); err != nil {
		return jsvalue.Value{}, err
	}
	prior, err := queryZones(ctx, tx, "SELECT push_id,state,transport_json FROM valve_schedule_pushes WHERE UPPER(device_eui)=? AND state<>'ACKED' AND purpose IN "+planPushPurposes+" ORDER BY rowid", eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	predecessors := make([]jsvalue.Value, 0, len(prior))
	for _, row := range prior {
		id := row.Get("push_id")
		predecessors = append(predecessors, id)
		phase, uncertain := planClearEvidence(row)
		if phase == "" && !uncertain {
			if _, err := tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE push_id=? AND state='QUEUED'", id.MustString()); err != nil {
				return jsvalue.Value{}, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=?", pendingValvePlan+eui); err != nil {
		return jsvalue.Value{}, err
	}

	p := jsvalue.Property
	revision, stamp := jsvalue.Str(uuid.NewString()), jsvalue.Str(valveISO(now))
	generation := binding.Get("generation")
	var frames []planPush
	if deactivate {
		frames = append(frames, planPush{purpose: "SCHEDULER_STATUS", port: 21, data: []byte{'2'}})
	}
	if clearPlan {
		frames = append(frames, weekdayFrames([7][]planWindow{}, generation.MustString(), false)...)
	}
	if len(frames) == 0 {
		return jsvalue.Value{}, scheduleRefusal(500, "lifecycle_clear_empty", "lifecycle_clear_empty")
	}
	marker := jsvalue.Obj(p("lifecycle_clear_revision", revision))
	ids, err := insertPlanPushes(ctx, tx, eui, frames, marker)
	if err != nil {
		return jsvalue.Value{}, err
	}
	lifecycle := jsvalue.Obj(p("v", jsvalue.Num(1)), p("revision", revision), p("state", jsvalue.Str("PENDING")),
		p("reason", jsvalue.Str(reason)), p("prepared_at", stamp))
	lifecycle.Fields = append(lifecycle.Fields, binding.Fields...)
	control.Set(p("mode", jsvalue.Str("LIFECYCLE_CLEAR")))
	control.Set(p("generation", generation))
	control.Set(p("desired_revision", revision))
	control.Set(p("required_push_ids", jsvalue.Arr(ids...)))
	control.Set(p("predecessor_push_ids", jsvalue.Arr(predecessors...)))
	control.Set(p("readiness", planClearReadiness(revision, "PENDING", "awaiting_clear_ack")))
	control.Set(p("prepared_at", stamp))
	control.Set(p("reason", jsvalue.Str(reason)))
	control.Set(p("lifecycle_clear", lifecycle))
	return control, writePlanControl(ctx, tx, eui, control)
}

func (b *backend) resendLifecycleClear(ctx context.Context, eui string, control jsvalue.Value, now time.Time, lazy bool) (int, error) {
	if err := validatePlanControl(control); err != nil {
		return 0, err
	}
	lifecycle := control.Get("lifecycle_clear")
	matches, err := lifecycleValveBindingMatches(ctx, b.db, eui, lifecycle)
	if err != nil {
		return 0, err
	}
	if !matches {
		// The oracle invalidates the binding, then answers 500 when the
		// obsolete result has no rows to count for pushes_queued.
		err := b.supersedeLifecycleClear(ctx, eui, control, nil, "binding_changed", now)
		return 0, errors.Join(errors.New("obsolete lifecycle clear"), err)
	}
	rows, err := requiredPlanRows(ctx, b.db, eui, control.Get("required_push_ids"))
	if err != nil {
		return 0, err
	}
	if slices.ContainsFunc(rows, preacceptancePlanFailure) {
		// #877: the rebuild sends the frame set of the revision it replaces,
		// read from its rows: the deactivate only when that revision carried
		// it, the plan clears only when it had them.
		deactivate, clearPlan, err := lifecycleFrameSet(ctx, b.db, eui, control.Get("required_push_ids"))
		if err != nil {
			return 0, err
		}
		err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			policyID, retiredIDs := lifecycleBindingKeys(lifecycle)
			binding, err := readValveLifecycleBinding(ctx, tx, eui, policyID, retiredIDs, false)
			if err != nil {
				return err
			}
			if !sameValveLifecycleBinding(binding, lifecycle) {
				return errors.New("lifecycle clear binding changed during resend")
			}
			control, err = prepareLifecycleClear(ctx, tx, eui, binding, "retry", now, deactivate, clearPlan)
			return err
		})
		if err != nil {
			return 0, err
		}
		rows, err = requiredPlanRows(ctx, b.db, eui, control.Get("required_push_ids"))
		if err != nil {
			return 0, err
		}
	}
	return len(rows), b.sendPendingLifecycleClear(ctx, eui, control, rows, now, lazy)
}

// lifecycleFrameSet says which frames a stored lifecycle revision carries.
func lifecycleFrameSet(ctx context.Context, db scheduleQueryer, eui string, ids jsvalue.Value) (deactivate, clearPlan bool, err error) {
	rows, err := queryZones(ctx, db, `SELECT purpose FROM valve_schedule_pushes
		WHERE UPPER(device_eui)=? AND push_id IN (SELECT value FROM json_each(?))`, eui, valveJSON(ids))
	for _, row := range rows {
		switch row.Get("purpose").MustString() {
		case "SCHEDULER_STATUS":
			deactivate = true
		case "WEEKDAY_PLAN", "DAYMASK_PLAN":
			clearPlan = true
		}
	}
	return deactivate, clearPlan, err
}

// unresolvedLifecycleRow is push.js unresolvedLifecycleRow (#877): a
// required row whose hand-off to ChirpStack has no known outcome (never
// ACKED or refused): INTENT, ATTEMPTED, UNKNOWN or malformed evidence.
func unresolvedLifecycleRow(row jsvalue.Value) bool {
	if terminalPlanACK(row) {
		return false
	}
	raw := row.Get("transport_json").OrEmpty().MustString()
	if raw == "" {
		return false
	}
	state, err := valveStoredJSON(raw)
	if err != nil || state.Kind != jsvalue.Object {
		return true
	}
	phase := state.Get("phase")
	if phase.Kind == jsvalue.Null || phase.Kind == jsvalue.Undefined {
		return state.Get("lifecycle_clear_revision").Kind != jsvalue.String
	}
	if phase.Kind != jsvalue.String {
		return true
	}
	switch phase.MustString() {
	case "ACCEPTED", "enqueue_failed_before_acceptance", "enqueue_rejected":
		return false
	}
	return true
}

// acceptedLifecycleCount is push.js acceptedCount (#877): the frames
// ChirpStack accepted in this call.
func acceptedLifecycleCount(results []jsvalue.Value) int {
	n := 0
	for _, result := range results {
		if result.Get("accepted").Kind == jsvalue.Boolean && result.Get("accepted").Truthy() &&
			!(result.Get("replayed").Kind == jsvalue.Boolean && result.Get("replayed").Truthy()) {
			n++
		}
	}
	return n
}

func (b *backend) supersedeLifecycleClear(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value, reason string, now time.Time) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p := jsvalue.Property
	lifecycle := control.Get("lifecycle_clear")
	lifecycle.Set(p("state", jsvalue.Str("SUPERSEDED")))
	lifecycle.Set(p("superseded_at", jsvalue.Str(valveISO(now))))
	lifecycle.Set(p("superseded_reason", jsvalue.Str(reason)))
	control.Set(p("lifecycle_clear", lifecycle))
	setFixedPlanMode(&control, "lifecycle_clear_superseded")
	if err := writePlanControl(ctx, tx, eui, control); err != nil {
		return err
	}
	for _, row := range rows {
		if clearPlanPushClaimable(row) {
			if _, err := tx.ExecContext(ctx, "UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE push_id=? AND state='QUEUED'",
				row.Get("push_id").MustString()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// lifecycleScheduleSort is push.js lifecycleScheduleSort:
// String(a.schedule_uuid).localeCompare(String(b.schedule_uuid)), a stable
// sort; fixedScheduleSnapshot sorts with the same comparator. The parity
// target is the gateway's Node (small ICU 75.1, CLDR 45 root collation, as
// edge/vectors/intl-gateway.vectors.json records it); jscollate reproduces it.
func lifecycleScheduleSort(rows []jsvalue.Value) {
	type keyed struct {
		key []uint16 // String(value)'s UTF-16 code units, lone surrogates kept
		row jsvalue.Value
	}
	list := make([]keyed, len(rows))
	for i, row := range rows {
		id := row.Get("schedule_uuid")
		if raw, ok := storedBufferBytes(id); ok {
			list[i] = keyed{jsvalue.Str(string(raw)).Text, row}
		} else {
			text, err := id.StringValue()
			if err != nil {
				panic(err) // as MustString: String() throws out of the sort
			}
			list[i] = keyed{text.Text, row}
		}
	}
	slices.SortStableFunc(list, func(a, b keyed) int { return jscollate.CompareUTF16(a.key, b.key) })
	for i := range list {
		rows[i] = list[i].row
	}
}

// sendPreparedLifecycleClear is push.js sendPreparedLifecycleClearLocked for
// a clear the request committed: a revision that is no longer the stored
// lifecycle clear is obsolete. The caller holds the valve writer. Every
// 0.9 caller (the local and scoped DELETE, the cloud UNCLAIM_DEVICE and the
// S2120 unclaim) passes a lazy or stand-in transport, never none, so
// transport_required is not reached. Without a client config (#877, f7466016
// push.js ensure()) nothing is attempted or flushed: the result is pending
// transport_unavailable and the valve tick sends the unattempted rows.
func (b *backend) sendPreparedLifecycleClear(ctx context.Context, eui string, revision jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	obsolete := jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(0)), p("revision", revision))
	control, err := loadValveControl(ctx, b.db, eui)
	if err == nil {
		err = validatePlanControl(control)
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	ids := control.Get("required_push_ids")
	if control.Get("mode").MustString() != "LIFECYCLE_CLEAR" || !revision.Truthy() ||
		!planSameRevision(control.Get("desired_revision"), revision) || len(ids.List) == 0 {
		return obsolete, nil
	}
	rows, err := requiredPlanRows(ctx, b.db, eui, ids)
	if err != nil {
		return jsvalue.Value{}, err
	}
	result, _, err := b.sendLifecycleClearResult(ctx, eui, control, rows, now, true)
	return result, err
}
