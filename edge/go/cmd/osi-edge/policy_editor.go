package main

import (
	"context"
	"math"
	"sort"
	"time"

	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// Read all editor data and reconcile derived readiness in one SQLite snapshot.
// No external calls or valve writer acquisitions while holding the transaction.
func (b *backend) readPolicyEditor(ctx context.Context, a policyAccess, now time.Time) (jsvalue.Value, error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	var editor, input jsvalue.Value
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if err = a.authorize(ctx, tx, false); err != nil {
			return err
		}
		editor, input, err = policyEditorTx(ctx, tx, a.id, a.uuid.jsString(), now, false)
		return err
	})
	if err != nil {
		return jsvalue.Value{}, err
	}
	editor.Set(jsvalue.Property("qualification", b.editorQualification(input)))
	return editor, nil
}

func stockPolicyQualification() jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("qualified", jsvalue.Bool(false)), p("identity", jsvalue.Nil()), p("margin_seconds", jsvalue.Nil()), p("reason", jsvalue.Str("qualification_unavailable")))
}

func (b *backend) editorQualification(input jsvalue.Value) jsvalue.Value {
	return policyQualificationResult(b.policyQualification, input)
}

func policyQualificationResult(provider func(jsvalue.Value) jsvalue.Value, input jsvalue.Value) (out jsvalue.Value) {
	p := jsvalue.Property
	out = stockPolicyQualification()
	if provider == nil {
		return
	}
	defer func() {
		if recover() != nil {
			out.Set(p("reason", jsvalue.Str("qualification_error")))
		}
	}()
	v := provider(input)
	id, m := v.Get("identity"), v.Get("margin_seconds")
	if v.Get("qualified").Bool && id.Kind == jsvalue.String && jsvalue.Trim(id.MustString()) != "" && m.Kind == jsvalue.Number && m.Num >= 0 && !math.IsInf(m.Num, 0) && math.Trunc(m.Num) == m.Num {
		return jsvalue.Obj(p("qualified", jsvalue.Bool(true)), p("identity", jsvalue.Str(jsvalue.Trim(id.MustString()))), p("margin_seconds", m))
	}
	if r := v.Get("reason"); r.Truthy() {
		out.Set(p("reason", jsvalue.Str(r.MustString())))
	}
	return
}

func policyEditorTx(ctx context.Context, tx *farmConn, zoneID int64, zoneUUID string, now time.Time, skipReadiness bool) (jsvalue.Value, jsvalue.Value, error) {
	p := jsvalue.Property
	nilv := jsvalue.Nil()
	zones, err := queryZones(ctx, tx, "SELECT * FROM irrigation_zones WHERE id=?", zoneID)
	if err != nil {
		return nilv, nilv, err
	}
	zone := zones[0]
	rows, err := queryZones(ctx, tx, "SELECT * FROM irrigation_policies WHERE zone_uuid=? AND deleted_at IS NULL", zoneUUID)
	if err != nil {
		return nilv, nilv, err
	}
	policy, last := nilv, nilv
	if len(rows) > 0 {
		policy = rows[0]
		if err = decodePolicyRow(&policy); err != nil {
			return nilv, nilv, err
		}
		results, e := queryZones(ctx, tx, "SELECT * FROM irrigation_occurrences WHERE policy_uuid=? ORDER BY COALESCE(decision_at,due_at) DESC LIMIT 1", policy.Get("policy_uuid").MustString())
		if e != nil {
			return nilv, nilv, e
		}
		if len(results) > 0 {
			last = results[0]
			evidence, e := policyObject(last.Get("decision_evidence_json"), "decision_evidence_json", nilv)
			if e != nil {
				return nilv, nilv, e
			}
			last.Set(p("decision_evidence", evidence))
		}
	}
	schedules, err := policyZoneSchedules(ctx, tx, zoneID)
	if err != nil {
		return nilv, nilv, err
	}
	kind := jsvalue.Upper(policy.Get("condition").Get("kind").MustString())
	gate, choices, options, err := policySources(ctx, tx, zoneID, kind, policy.Truthy(), now)
	if err != nil {
		return nilv, nilv, err
	}
	inactive := nilv
	if kind == "VWC" && !gate {
		inactive = jsvalue.Str("vwc_condition_disabled")
	}
	var visible, ids, valves []jsvalue.Value
	var keys []string
	seen := map[string]bool{}
	for _, s := range schedules {
		if !policy.Truthy() || s.Get("kind").MustString() == "ONCE" || valveEffectValuesEqual(s.Get("condition_policy_uuid"), policy.Get("policy_uuid")) {
			visible = append(visible, s)
		}
		key := jsvalue.Upper(s.Get("device_eui").MustString())
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		if skipReadiness {
			ids = append(ids, jsvalue.Str(key))
			continue
		}
		v, e := editorValve(ctx, tx, key)
		if e != nil {
			return nilv, nilv, e
		}
		ids = append(ids, jsvalue.Str(key))
		valves = append(valves, v)
	}
	input := jsvalue.Obj(p("zone", zone), p("policy", policy), p("schedules", jsvalue.Arr(schedules...)), p("valve_euis", jsvalue.Arr(ids...)))
	summary := jsvalue.Obj()
	for _, k := range []string{"id", "zone_uuid", "name", "timezone"} {
		summary.Set(p(k, zone.Get(k)))
	}
	_, name := jstimezone.HostZone(processHost(), now)
	legacy := nilv
	if len(name) <= 64 && jstimezone.Canonical(name) != "" {
		legacy = jsvalue.Str(name)
	}
	return jsvalue.Obj(p("zone", summary), p("policy", policy), p("vwc_condition_enabled", jsvalue.Bool(gate)), p("inactive_reason", inactive),
		p("eligible_sources", options), p("source_choices", choices), p("schedules", jsvalue.Arr(visible...)), p("valves", jsvalue.Arr(valves...)),
		p("next_check", policyNextCheck(policy, visible, now)), p("last_result", last), p("legacy_process_timezone", legacy)), input, nil
}

func decodePolicyRow(policy *jsvalue.Value) error {
	p := jsvalue.Property
	policy.Set(p("enabled", jsvalue.Bool(policy.Get("enabled").MustNumber() == 1)))
	for _, key := range []string{"condition", "delivery_settings"} {
		v, err := policyObject(policy.Get(key+"_json"), key+"_json", jsvalue.Obj())
		if err != nil {
			return err
		}
		policy.Set(p(key, v))
	}
	return nil
}

func policyZoneSchedules(ctx context.Context, tx scheduleQueryer, id int64) ([]jsvalue.Value, error) {
	return queryZones(ctx, tx, `SELECT vs.*,d.irrigation_zone_id,d.deleted_at AS device_deleted_at,d.type_id,d.name AS device_name
 FROM valve_schedules vs JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui)
 WHERE d.irrigation_zone_id=? AND d.deleted_at IS NULL ORDER BY vs.device_eui,vs.kind,vs.start_time,vs.fire_at,vs.schedule_uuid`, id)
}
