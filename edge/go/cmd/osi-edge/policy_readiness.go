package main

import (
	"context"
	"database/sql"
	"errors"

	"osi-edge/internal/jsvalue"
)

func editorValve(ctx context.Context, tx *farmConn, eui string) (jsvalue.Value, error) {
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=?", eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	control, err := valveStoredJSON(raw.String)
	if err != nil {
		return jsvalue.Value{}, errPlanControlMalformed
	}
	if err = validatePlanControl(control); err != nil {
		return jsvalue.Value{}, err
	}
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	readiness, err := policyReadiness(ctx, tx, eui, raw.String, control, settings.Get("strega_generation"))
	p := jsvalue.Property
	return jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("control", control), p("readiness", readiness)), err
}

func policyReadiness(ctx context.Context, tx *farmConn, eui, raw string, control, generation jsvalue.Value) (jsvalue.Value, error) {
	p := jsvalue.Property
	rev := control.Get("desired_revision")
	if !rev.Truthy() {
		rev = jsvalue.Nil()
	}
	ids := jsvalue.Arr(control.Get("required_push_ids").List...)
	v := planClearReadiness(rev, "PENDING", "no_current_revision")
	v.Set(p("ready", jsvalue.Bool(false)))
	v.Set(p("required_push_ids", ids))
	if !rev.Truthy() || len(ids.List) == 0 {
		return v, nil
	}
	if g := control.Get("generation"); g.Truthy() && !valveEffectValuesEqual(g, generation) {
		v.Set(p("generation", g))
		v.Set(p("current_generation", generation))
		v.Set(p("reason", jsvalue.Str("generation_mismatch")))
		return v, nil
	}
	rows, err := requiredPlanRows(ctx, tx, eui, ids)
	if err != nil {
		return v, err
	}
	states := map[string]string{}
	for _, r := range rows {
		states[r.Get("push_id").MustString()] = r.Get("state").MustString()
	}
	invalid := len(rows) != len(ids.List)
	var missing []jsvalue.Value
	for _, id := range ids.List {
		state, ok := states[id.MustString()]
		if !ok || (!invalid && state != "ACKED") {
			missing = append(missing, id)
		}
	}
	if invalid || len(missing) > 0 {
		v.Set(p("missing_push_ids", jsvalue.Arr(missing...)))
		if invalid {
			v.Set(p("reason", jsvalue.Str("invalid_required_push_set")))
			return v, nil
		}
		var blocked []jsvalue.Value
		if pred := control.Get("predecessor_push_ids"); len(pred.List) > 0 {
			prior, e := queryZones(ctx, tx, "SELECT push_id,state FROM valve_schedule_pushes WHERE push_id IN (SELECT value FROM json_each(?))", valveJSON(pred))
			if e != nil {
				return v, e
			}
			for _, r := range prior {
				switch r.Get("state").MustString() {
				case "ACKED", "SUPERSEDED":
				default:
					blocked = append(blocked, r.Get("push_id"))
				}
			}
		}
		v.Set(p("blocking_predecessor_push_ids", jsvalue.Arr(blocked...)))
		v.Set(p("reason", jsvalue.Str("awaiting_clear_ack")))
		return v, nil
	}
	// Compare the entire control blob (including desired_revision). Return the
	// original control alongside the derived state even after a successful CAS.
	next := jsvalue.Obj(append([]jsvalue.Field(nil), control.Fields...)...)
	next.Set(p("readiness", planClearReadiness(rev, "READY", "all_current_clear_acked")))
	encoded := valveJSON(next)
	_, err = tx.ExecContext(ctx, "UPDATE valve_settings SET conditional_control_json=?,updated_at=datetime('now') WHERE device_eui=? AND conditional_control_json=?", encoded, eui, raw)
	if err != nil {
		return v, err
	}
	var after sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=?", eui).Scan(&after)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	persisted := after.String == encoded
	v.Set(p("persisted", jsvalue.Bool(persisted)))
	if !persisted {
		v.Set(p("reason", jsvalue.Str("revision_changed")))
		return v, nil
	}
	v.Set(p("state", jsvalue.Str("READY")))
	v.Set(p("ready", jsvalue.Bool(true)))
	v.Set(p("blocking_predecessor_push_ids", jsvalue.Arr()))
	v.Set(p("reason", jsvalue.Str("all_current_clear_acked")))
	return v, nil
}
