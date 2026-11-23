package main

import (
	"context"
	"errors"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

func (b *backend) sendPendingLifecycleClear(ctx context.Context, eui string, control jsvalue.Value, rows []jsvalue.Value, now time.Time) error {
	lifecycle := control.Get("lifecycle_clear")
	revision := control.Get("desired_revision")
	if lifecycle.Get("v").Num != 1 || lifecycle.Get("revision").ToString() != revision.ToString() ||
		!slices.Contains([]string{"PENDING", "READY"}, lifecycle.Get("state").ToString()) ||
		lifecycle.Get("device").Get("device_eui").ToString() != eui ||
		lifecycle.Get("live_schedule_snapshot").Kind != jsvalue.Array ||
		lifecycle.Get("retired_schedules").Kind != jsvalue.Array {
		return nil
	}
	bindingOK, err := lifecycleValveBindingMatches(ctx, b.db, eui, lifecycle)
	if err != nil {
		return err
	}
	ids := control.Get("required_push_ids").List
	rowsValid := len(rows) == len(ids)
	for _, row := range rows {
		transport, err := valveStoredJSON(row.Get("transport_json").OrEmpty().ToString())
		if err != nil || transport.Get("lifecycle_clear_revision").ToString() != revision.ToString() {
			rowsValid = false
		}
	}
	if !bindingOK || !rowsValid {
		reason := "binding_changed"
		if bindingOK {
			reason = "required_push_set_changed"
		}
		return b.supersedeLifecycleClear(ctx, eui, control, rows, reason, now)
	}

	// Preserve stored required-push order across restarts.
	slices.SortStableFunc(rows, func(a, b jsvalue.Value) int {
		index := func(row jsvalue.Value) int {
			return slices.IndexFunc(ids, func(id jsvalue.Value) bool { return id.ToString() == row.Get("push_id").ToString() })
		}
		return index(a) - index(b)
	})
	conflict, err := b.planConversionConflict(ctx, eui, now)
	if err != nil {
		return err
	}
	blocked, err := planBlockingObservation(ctx, b.db, eui)
	if err != nil {
		return err
	}
	uncertain := slices.ContainsFunc(rows, func(row jsvalue.Value) bool {
		_, uncertain := planClearEvidence(row)
		return uncertain
	})
	if !conflict.Truthy() && !blocked && !uncertain {
		for _, intent := range control.Get("flushes").List {
			if intent.Get("status").ToString() != "COMPLETE" && intent.Get("attempt_status").ToString() == "STARTED" {
				return errors.New("lifecycle queue flush outcome is unresolved")
			}
		}
		flush, err := b.flushPlanQueue(ctx, eui, "lifecycle_clear", now)
		if err != nil {
			return err
		}
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := supersedePlanClock(ctx, tx, eui, planFlushResult{id: flush.id}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		control, err = loadValveControl(ctx, b.db, eui)
		if err != nil {
			return err
		}
		if !flush.ok {
			p := jsvalue.Property
			control.Set(p("readiness", planClearReadiness(revision, "FAILED", "flush_failed")))
			control.Set(p("flush_failure", jsvalue.Obj(p("flush_id", jsvalue.Str(flush.id)),
				p("phase", jsvalue.Str("UNKNOWN")), p("error", jsvalue.Str(flush.problem.Error())))))
			return b.savePlanControl(ctx, eui, control)
		}
	}
	current, err := loadValveControl(ctx, b.db, eui)
	if err != nil || current.Get("desired_revision").ToString() != revision.ToString() {
		return err
	}
	bindingOK, err = lifecycleValveBindingMatches(ctx, b.db, eui, lifecycle)
	if err != nil {
		return err
	}
	if !bindingOK {
		return b.supersedeLifecycleClear(ctx, eui, current, rows, "binding_changed", now)
	}
	return b.sendPlanClearRows(ctx, eui, current, rows)
}

func lifecycleValveBindingMatches(ctx context.Context, db scheduleQueryer, eui string, binding jsvalue.Value) (bool, error) {
	device, err := queryZones(ctx, db, `SELECT id AS row_id,UPPER(deveui) AS device_eui,type_id,user_id,irrigation_zone_id,deleted_at
		FROM devices WHERE UPPER(deveui)=?`, eui)
	if err != nil || len(device) != 1 {
		return false, err
	}
	settings, err := planSettings(ctx, db, eui)
	if err != nil || settings.Get("strega_generation").ToString() != binding.Get("generation").ToString() ||
		valveJSON(device[0]) != valveJSON(binding.Get("device")) {
		return false, err
	}
	read := func(query string, key jsvalue.Value) (jsvalue.Value, error) {
		values, err := queryZones(ctx, db, query, scheduleSQLValue(key))
		if err != nil || len(values) == 0 {
			return jsvalue.Nil(), err
		}
		return values[0], nil
	}
	zone, err := read("SELECT zone_uuid,COALESCE(sync_version,0) AS sync_version,deleted_at FROM irrigation_zones WHERE id=?", device[0].Get("irrigation_zone_id"))
	if err != nil || binding.Get("zone").Kind == jsvalue.Undefined || valveJSON(zone) != valveJSON(binding.Get("zone")) {
		return false, err
	}
	policyID := binding.Get("policy").Get("policy_uuid")
	retired := binding.Get("retired_schedules").List
	var retiredIDs []jsvalue.Value
	for _, schedule := range retired {
		retiredIDs = append(retiredIDs, schedule.Get("schedule_uuid"))
		if !policyID.Truthy() && schedule.Get("condition_policy_uuid").Truthy() {
			policyID = schedule.Get("condition_policy_uuid")
		}
	}
	policy, err := read("SELECT policy_uuid,COALESCE(sync_version,0) AS sync_version,enabled,deleted_at FROM irrigation_policies WHERE policy_uuid=?", policyID)
	if err != nil || binding.Get("policy").Kind == jsvalue.Undefined || valveJSON(policy) != valveJSON(binding.Get("policy")) {
		return false, err
	}
	const columns = `SELECT schedule_uuid,UPPER(device_eui) AS device_eui,kind,label,weekdays_mask,start_time,fire_at,
		duration_minutes,timezone,enabled,once_state,once_fired_at,COALESCE(sync_version,0) AS sync_version,
		deleted_at,condition_policy_uuid,effective_from FROM valve_schedules WHERE UPPER(device_eui)=?`
	const order = " ORDER BY schedule_uuid COLLATE NOCASE"
	live, err := queryZones(ctx, db, columns+" AND deleted_at IS NULL"+order, eui)
	if err != nil || valveJSON(jsvalue.Arr(live...)) != valveJSON(binding.Get("live_schedule_snapshot")) {
		return false, err
	}
	prior, err := queryZones(ctx, db, columns+" AND schedule_uuid IN (SELECT value FROM json_each(?))"+order, eui, valveJSON(jsvalue.Arr(retiredIDs...)))
	return err == nil && valveJSON(jsvalue.Arr(prior...)) == valveJSON(jsvalue.Arr(retired...)), err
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
				row.Get("push_id").ToString()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
