package main

import (
	"context"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
	"strings"
	"time"
)

func projectionString(v jsvalue.Value) jsvalue.Value {
	if v.Kind <= jsvalue.Null {
		return jsvalue.Nil()
	}
	return jsvalue.Str(v.MustString())
}
func projectionEUI(v jsvalue.Value) jsvalue.Value {
	if hex16.MatchString(jsvalue.Upper(v.MustString())) {
		return jsvalue.Str(jsvalue.Upper(v.MustString()))
	}
	return projectionString(v)
}

func projectionQualification(v jsvalue.Value) jsvalue.Value {
	if v.Kind <= jsvalue.Null {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("qualified", jsvalue.Bool(v.Get("qualified").Truthy())), p("reason", projectionString(v.Get("reason"))))
}

func projectionLast(v jsvalue.Value) jsvalue.Value {
	if !v.Truthy() {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	key := jsvalue.Nil()
	if v.Get("schedule_uuid").Truthy() && v.Get("local_date").Truthy() && v.Get("local_time").Truthy() {
		parts := []string{v.Get("schedule_uuid").MustString(), v.Get("local_date").MustString(), v.Get("local_time").MustString()}
		if z := v.Get("zone_uuid"); z.Truthy() {
			parts = append([]string{z.MustString()}, parts...)
		}
		key = jsvalue.Str(strings.Join(parts, "|"))
	}
	out := jsvalue.Obj(p("decision_key", key))
	for _, k := range []string{"decision", "decision_reason", "due_at", "state", "decision_at", "requested_duration_minutes", "effective_duration_minutes"} {
		out.Set(p(k, v.Get(k)))
	}
	return out
}

func (pub *policyPublisher) zone(ctx context.Context, tx *farmConn, key string, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	n := jsvalue.Nil()
	_, name := jstimezone.HostZone(processHost(), now)
	tz := n
	if len(name) <= 64 && jstimezone.Canonical(name) != "" {
		tz = jsvalue.Str(name)
	}
	choices := jsvalue.Obj(p("SWT", jsvalue.Arr()), p("VWC", jsvalue.Arr()), p("DENDRO", jsvalue.Arr()))
	out := jsvalue.Obj(p("zone_uuid", jsvalue.Str(key)), p("policy_uuid", n), p("eligible_sources", jsvalue.Arr()), p("source_choices", choices), p("qualification", n), p("next_check", n), p("last_result", n), p("legacy_process_timezone", tz), p("deleted_at", jsvalue.Str(valveISO(now))))
	rows, err := queryZones(ctx, tx, `SELECT z.id FROM irrigation_zones z JOIN irrigation_policies p ON p.zone_uuid=z.zone_uuid AND p.deleted_at IS NULL WHERE z.zone_uuid=? AND z.deleted_at IS NULL`, key)
	if err != nil || len(rows) == 0 {
		return out, err
	}
	view, input, err := policyEditorTx(ctx, tx, int64(rows[0].Get("id").Num), key, now, true)
	if err != nil {
		return n, err
	}
	// The editor already selects only public soil choice fields. Dendrometer
	// analysis is zone-wide and never enters the eligible soil channel list.
	var eligible []jsvalue.Value
	for _, v := range view.Get("eligible_sources").List {
		switch v.Get("kind").MustString() {
		case "SWT", "VWC":
			eligible = append(eligible, v)
		}
	}
	choices = view.Get("source_choices")
	for i, d := range choices.Get("DENDRO").List {
		d = jsvalue.Obj(append([]jsvalue.Field(nil), d.Fields...)...)
		d.Set(p("sources", projectionIdentities(d.Get("sources"), true)))
		choices.Get("DENDRO").List[i] = d
	}
	out.Set(p("deleted_at", n))
	out.Set(p("policy_uuid", view.Get("policy").Get("policy_uuid")))
	out.Set(p("source_choices", choices))
	out.Set(p("eligible_sources", jsvalue.Arr(eligible...)))
	out.Set(p("qualification", projectionQualification(policyQualificationResult(pub.qualify, input))))
	out.Set(p("next_check", view.Get("next_check")))
	out.Set(p("last_result", projectionLast(view.Get("last_result"))))
	return out, nil
}

func projectionUpdate(ctx context.Context, tx *farmConn, eui string, control jsvalue.Value) (jsvalue.Value, error) {
	p := jsvalue.Property
	result := func(reason string) jsvalue.Value {
		ready := reason == "all_current_clear_acked"
		state := "PENDING"
		if ready {
			state = "READY"
		}
		return jsvalue.Obj(p("state", jsvalue.Str(state)), p("ready", jsvalue.Bool(ready)), p("reason", jsvalue.Str(reason)))
	}
	ids := control.Get("required_push_ids")
	if !control.Get("desired_revision").Truthy() || len(ids.List) == 0 {
		return result("no_current_revision"), nil
	}
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return jsvalue.Nil(), err
	}
	if g := control.Get("generation"); g.Truthy() && !valveEffectValuesEqual(g, settings.Get("strega_generation")) {
		return result("generation_mismatch"), nil
	}
	rows, err := requiredPlanRows(ctx, tx, eui, ids)
	if err != nil {
		return jsvalue.Nil(), err
	}
	if len(rows) != len(ids.List) {
		return result("invalid_required_push_set"), nil
	}
	ack := map[string]bool{}
	for _, r := range rows {
		ack[r.Get("push_id").MustString()] = r.Get("state").MustString() == "ACKED"
	}
	for _, id := range ids.List {
		if id.Kind != jsvalue.String || !ack[id.MustString()] {
			return result("awaiting_clear_ack"), nil
		}
	}
	return result("all_current_clear_acked"), nil
}

func projectionValve(ctx context.Context, tx *farmConn, key string, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	device := projectionEUI(jsvalue.Str(key))
	eui := device.MustString()
	rows, err := queryZones(ctx, tx, `SELECT z.zone_uuid,p.policy_uuid FROM valve_schedules vs
 JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui)
 JOIN irrigation_zones z ON z.id=d.irrigation_zone_id AND z.deleted_at IS NULL
 LEFT JOIN irrigation_policies p ON p.policy_uuid=vs.condition_policy_uuid AND p.zone_uuid=z.zone_uuid AND p.deleted_at IS NULL
 WHERE UPPER(vs.device_eui)=UPPER(?) AND vs.deleted_at IS NULL AND (vs.condition_policy_uuid IS NOT NULL OR vs.effective_from IS NOT NULL)
 AND d.deleted_at IS NULL AND d.type_id='STREGA_VALVE' AND (vs.condition_policy_uuid IS NULL OR p.policy_uuid IS NOT NULL)
 ORDER BY CASE WHEN vs.condition_policy_uuid IS NOT NULL THEN 0 ELSE 1 END,vs.updated_at DESC LIMIT 1`, eui)
	if err != nil {
		return jsvalue.Nil(), err
	}
	zone, policy, deleted := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Str(valveISO(now))
	if len(rows) > 0 {
		zone, policy, deleted = rows[0].Get("zone_uuid"), rows[0].Get("policy_uuid"), jsvalue.Nil()
	}
	control, err := loadValveControl(ctx, tx, eui)
	if err != nil || validatePlanControl(control) != nil {
		control = jsvalue.Nil()
	}
	update, err := projectionUpdate(ctx, tx, eui, control)
	incident := jsvalue.Nil()
	if v := control.Get("incident"); v.Truthy() {
		incident = jsvalue.Obj(p("retry_pending", jsvalue.Bool(v.Get("retry_revision").Kind > jsvalue.Null || v.Get("retry_pending").Bool)))
		for _, k := range []string{"incident_id", "state", "ended_at", "reconciled_at"} {
			incident.Set(p(k, projectionString(v.Get(k))))
		}
	}
	return jsvalue.Obj(p("device_eui", device), p("policy_uuid", policy), p("zone_uuid", zone), p("update", update), p("incident", incident), p("deleted_at", deleted)), err
}
