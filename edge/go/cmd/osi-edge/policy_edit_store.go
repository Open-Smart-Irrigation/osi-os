package main

import (
	"context"
	"errors"

	"osi-edge/internal/jsvalue"
)

func writeEditedSchedule(ctx context.Context, tx *farmConn, row, old, at jsvalue.Value) error {
	fields := []string{"device_eui", "kind", "label", "weekdays_mask", "start_time", "fire_at", "duration_minutes", "timezone", "enabled", "deleted_at", "condition_policy_uuid", "effective_from"}
	var args []any
	changed := false
	for _, k := range fields {
		a, b := scheduleSQLValue(row.Get(k)), scheduleSQLValue(old.Get(k))
		if a != b && !(a == nil && b == "") && !(a == "" && b == nil) {
			changed = true
		}
		args = append(args, a)
	}
	id := row.Get("schedule_uuid").MustString()
	args = append(args, at.MustString(), id)
	if !old.Truthy() {
		_, err := tx.ExecContext(ctx, `INSERT INTO valve_schedules(device_eui,kind,label,weekdays_mask,start_time,fire_at,duration_minutes,timezone,enabled,deleted_at,condition_policy_uuid,effective_from,updated_at,schedule_uuid,sync_version)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0)`, args...)
		return err
	}
	if !changed {
		return nil
	}
	args = append(args, old.Get("device_eui").MustString())
	_, err := tx.ExecContext(ctx, `UPDATE valve_schedules SET device_eui=?,kind=?,label=?,weekdays_mask=?,start_time=?,fire_at=?,duration_minutes=?,timezone=?,enabled=?,deleted_at=?,condition_policy_uuid=?,effective_from=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE schedule_uuid=? AND device_eui=?`, args...)
	if err != nil {
		return err
	}
	after, err := queryZones(ctx, tx, "SELECT device_eui FROM valve_schedules WHERE schedule_uuid=?", id)
	if err != nil {
		return err
	}
	if len(after) == 0 || valveWriterKey(after[0].Get("device_eui").MustString()) != valveWriterKey(row.Get("device_eui").MustString()) {
		return &membershipDrift{}
	}
	return nil
}

func (e *policyEdit) persist(ctx context.Context, tx *farmConn, s *policyScheduleSet, keys []string, policy, at, qualification, validation jsvalue.Value) error {
	p := jsvalue.Property
	id := policy.Get("policy_uuid").MustString()
	before := policy.Get("before")
	activation := at
	if !policy.Get("enabled").Bool {
		activation = zoneFallback(before.Get("effective_from"), jsvalue.Nil())
	}
	args := []any{policy.Get("zone_uuid").MustString(), valveJSON(policy.Get("condition")), policy.Get("timezone").MustString(), policy.Get("enabled").MustNumber(), policy.Get("observation_window_minutes").Num, policy.Get("min_interval_minutes").Num, policy.Get("max_daily_minutes").Num, valveJSON(policy.Get("delivery_settings")), scheduleSQLValue(activation), at.MustString(), id}
	query := `UPDATE irrigation_policies SET zone_uuid=?,condition_json=?,timezone=?,enabled=?,observation_window_minutes=?,min_interval_minutes=?,max_daily_minutes=?,delivery_settings_json=?,effective_from=?,updated_at=?,sync_version=sync_version+1 WHERE policy_uuid=?`
	if !before.Truthy() {
		rows, err := queryZones(ctx, tx, "SELECT sync_version FROM irrigation_policies WHERE policy_uuid=?", id)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return policyRefusal(409, "version_conflict", "policy version conflict", jsvalue.Obj(p("expected", jsvalue.Nil()), p("actual", rows[0].Get("sync_version"))))
		}
		query = `INSERT INTO irrigation_policies(zone_uuid,condition_json,timezone,enabled,observation_window_minutes,min_interval_minutes,max_daily_minutes,delivery_settings_json,effective_from,updated_at,policy_uuid,sync_version) VALUES(?,?,?,?,?,?,?,?,?,?,?,1)`
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	prior, touched, fixedTouch := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range s.original {
		if policyWeekly(r) && valveEffectValuesEqual(r.Get("condition_policy_uuid"), policy.Get("policy_uuid")) {
			prior[jsvalue.Upper(r.Get("device_eui").MustString())] = true
		}
	}
	var ids []string
	for _, r := range s.rows {
		k := r.Get("schedule_uuid").MustString()
		ids = append(ids, k)
		if err := writeEditedSchedule(ctx, tx, r, s.original[k], at); err != nil {
			return err
		}
		if _, ok := s.touched[k]; ok {
			eui := jsvalue.Upper(r.Get("device_eui").MustString())
			touched[eui] = true
			if !r.Get("condition_policy_uuid").Truthy() {
				fixedTouch[eui] = true
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE irrigation_schedules SET enabled=0,updated_at=? WHERE irrigation_zone_id=? AND deleted_at IS NULL AND enabled<>0", at.MustString(), e.access.id); err != nil {
		return err
	}
	var fixed []string
	for _, k := range keys {
		if !s.conditional[k] && (prior[k] || fixedTouch[k]) {
			fixed = append(fixed, k)
		}
	}
	var revisions []jsvalue.Value
	for _, k := range s.devices {
		if !s.conditional[k] || prior[k] && !touched[k] {
			continue
		}
		settings, err := planSettings(ctx, tx, k)
		if err != nil {
			return err
		}
		gen := zoneFallback(settings.Get("strega_generation"), jsvalue.Str("GEN1"))
		if gen.MustString() != "GEN1" && gen.MustString() != "GEN2" {
			return policyRefusal(409, "invalid_generation", "persisted valve generation is invalid", jsvalue.Value{}, k)
		}
		control, frames, err := prepareValveClearTx(ctx, tx, k, "conversion", gen, e.now)
		if err != nil {
			return err
		}
		e.clears[k] = frames
		revisions = append(revisions, jsvalue.Obj(p("device_eui", jsvalue.Str(k)), p("revision", control.Get("desired_revision")), p("required_push_ids", control.Get("required_push_ids"))))
	}
	saved, err := queryZones(ctx, tx, "SELECT * FROM irrigation_policies WHERE policy_uuid=?", id)
	if err != nil {
		return err
	}
	if len(saved) != 1 {
		return errors.New("policy missing after edit")
	}
	if err = decodePolicyRow(&saved[0]); err != nil {
		return err
	}
	rows, err := queryZones(ctx, tx, "SELECT * FROM valve_schedules WHERE schedule_uuid IN (SELECT value FROM json_each(?))", valveJSON(historyStrings(ids)))
	if err != nil {
		return err
	}
	mode := "FIXED"
	for _, r := range rows {
		if r.Get("condition_policy_uuid").Truthy() && r.Get("enabled").Num == 1 && !r.Get("deleted_at").Truthy() {
			mode = "CONDITIONAL"
		}
	}
	status := 200
	if len(revisions) > 0 {
		status = 202
	}
	e.result = jsvalue.Obj(p("status", jsvalue.Num(float64(status))), p("policy", saved[0]), p("schedules", jsvalue.Arr(rows...)), p("revisions", jsvalue.Arr(revisions...)), p("fixed_conversions", historyStrings(fixed)), p("qualification", qualification), p("validation", validation), p("activation_from", activation), p("mode", jsvalue.Str(mode)), p("revision_results", jsvalue.Arr()), p("fixed_results", jsvalue.Arr()))
	return nil
}
