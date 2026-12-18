package main

import (
	"context"
	"math"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

func checkEditSchedule(v jsvalue.Value) error {
	if v.Kind != jsvalue.Object {
		return scheduleRefusal(400, "invalid_schedule", "schedules[0] must be an object")
	}
	if err := editKeys(v, "unknown_schedule_field", "schedule_uuid expected_sync_version device_eui weekdays_mask start_time duration_minutes enabled execution label detach kind"); err != nil {
		return err
	}
	fail := func(code, msg string) error { return scheduleRefusal(422, code, msg) }
	has := func(k string) bool { return v.Get(k).Kind != jsvalue.Undefined }
	if id := v.Get("schedule_uuid"); has("schedule_uuid") && id.Kind != jsvalue.Null && (!policyEditID.MatchString(id.MustString()) || len(id.MustString()) > 128) {
		return fail("invalid_schedule_uuid", "schedules[0].schedule_uuid is invalid")
	}
	if n := v.Get("expected_sync_version"); has("expected_sync_version") && n.Kind != jsvalue.Null && !valveWhole(n, 0, math.MaxFloat64) {
		return fail("invalid_schedule_version", "expected_sync_version must be a non-negative integer")
	}
	if has("device_eui") && !hex16.MatchString(valveWriterKey(v.Get("device_eui").MustString())) {
		return fail("invalid_device_eui", "device_eui must be 16 hexadecimal characters")
	}
	if has("weekdays_mask") && !valveWhole(v.Get("weekdays_mask"), 1, 127) {
		return fail("invalid_weekdays", "weekdays_mask must be between 1 and 127")
	}
	if has("start_time") {
		hm := v.Get("start_time").MustString()
		if _, err := time.Parse("15:04", hm); err != nil || len(hm) != 5 {
			return fail("invalid_start_time", "start_time must be HH:MM")
		}
	}
	if has("duration_minutes") && !valveWhole(v.Get("duration_minutes"), 1, 240) {
		return fail("invalid_duration", "duration_minutes must be between 1 and 240")
	}
	if has("enabled") && v.Get("enabled").Kind != jsvalue.Boolean {
		return fail("invalid_enabled", "schedule enabled must be boolean")
	}
	if mode := jsvalue.Lower(v.Get("execution").MustString()); has("execution") && mode != "conditional" && mode != "always" {
		return fail("invalid_execution", "execution must be conditional or always")
	}
	if has("detach") && v.Get("detach").Kind != jsvalue.Boolean {
		return fail("invalid_detach", "detach must be boolean")
	}
	if has("kind") && jsvalue.Upper(v.Get("kind").MustString()) != "WEEKLY" {
		return fail("schedule_kind_immutable", "only WEEKLY rows can be edited by the policy API")
	}
	return nil
}

type policyScheduleSet struct {
	rows, active     []jsvalue.Value
	original         map[string]jsvalue.Value
	touched          map[string]jsvalue.Value
	targets, devices []string
	conditional      map[string]bool
}

func previewEditSchedules(original, edits []jsvalue.Value, policy, at jsvalue.Value) (*policyScheduleSet, error) {
	p := jsvalue.Property
	set := &policyScheduleSet{original: map[string]jsvalue.Value{}, touched: map[string]jsvalue.Value{}, conditional: map[string]bool{}}
	positions := map[string]int{}
	for _, r := range original {
		id := r.Get("schedule_uuid").MustString()
		set.original[id] = r
		positions[id] = len(set.rows)
		set.rows = append(set.rows, editCopy(r))
	}
	enabled := policy.Get("enabled").Bool
	for _, input := range edits {
		id := input.Get("schedule_uuid").OrEmpty().MustString()
		if _, exists := set.touched[id]; exists {
			return nil, policyRefusal(400, "duplicate_schedule_id", "schedule UUID appears more than once in the request", jsvalue.Value{}, id)
		}
		current, found := set.original[id]
		expected := input.Get("expected_sync_version")
		if !found && id != "" {
			return nil, policyRefusal(409, "schedule_not_found", "schedule does not belong to this zone", jsvalue.Value{}, id)
		}
		if found {
			if expected.Kind != jsvalue.Number {
				return nil, policyRefusal(400, "expected_schedule_version_required", "expected_sync_version is required for an existing schedule", jsvalue.Value{}, id)
			}
			if expected.Num != current.Get("sync_version").Num {
				return nil, policyRefusal(409, "version_conflict", "schedule version conflict", jsvalue.Obj(p("expected", expected), p("actual", current.Get("sync_version"))), id)
			}
		} else {
			if expected.Kind == jsvalue.Undefined {
				return nil, policyRefusal(400, "expected_schedule_version_required", "expected_sync_version must be null for a new schedule", jsvalue.Value{}, "new")
			}
			if expected.Kind != jsvalue.Null {
				return nil, policyRefusal(409, "version_conflict", "new schedule must use a null expected_sync_version", jsvalue.Value{}, "new")
			}
			id = uuid.NewString()
			positions[id] = len(set.rows)
			r := jsvalue.Obj(p("schedule_uuid", jsvalue.Str(id)), p("kind", jsvalue.Str("WEEKLY")), p("enabled", jsvalue.Num(1)), p("sync_version", jsvalue.Num(0)))
			for _, k := range []string{"label", "weekdays_mask", "start_time", "fire_at", "duration_minutes", "once_state", "deleted_at", "condition_policy_uuid", "effective_from"} {
				r.Set(p(k, jsvalue.Nil()))
			}
			set.rows = append(set.rows, r)
		}
		set.touched[id] = input
		row := &set.rows[positions[id]]
		if row.Get("kind").MustString() != "WEEKLY" {
			return nil, policyRefusal(422, "schedule_kind_immutable", "only WEEKLY rows can be edited by the policy API", jsvalue.Value{}, id)
		}
		if input.Get("device_eui").Truthy() {
			row.Set(p("device_eui", jsvalue.Str(valveWriterKey(input.Get("device_eui").MustString()))))
		}
		if !row.Get("device_eui").Truthy() {
			return nil, policyRefusal(422, "schedule_target_required", "schedule device_eui is required", jsvalue.Value{}, id)
		}
		detach := input.Get("detach").Bool
		for _, k := range []string{"weekdays_mask", "start_time", "duration_minutes", "label"} {
			if v := input.Get(k); v.Kind != jsvalue.Undefined {
				row.Set(p(k, v))
			} else if !found && !detach && k != "label" {
				return nil, policyRefusal(422, "schedule_fields_required", "new WEEKLY schedules require weekdays_mask, start_time and duration_minutes", jsvalue.Value{}, id)
			}
		}
		if input.Get("enabled").Kind == jsvalue.Boolean {
			row.Set(p("enabled", jsvalue.Num(input.Get("enabled").MustNumber())))
		}
		row.Set(p("timezone", policy.Get("timezone")))
		if detach {
			row.Set(p("deleted_at", at))
			row.Set(p("enabled", jsvalue.Num(0)))
			row.Set(p("condition_policy_uuid", jsvalue.Nil()))
			continue
		}
		row.Set(p("deleted_at", jsvalue.Nil()))
		mode := jsvalue.Lower(input.Get("execution").MustString())
		if mode == "conditional" || mode == "undefined" && current.Get("condition_policy_uuid").Truthy() {
			row.Set(p("condition_policy_uuid", policy.Get("policy_uuid")))
		} else {
			row.Set(p("condition_policy_uuid", jsvalue.Nil()))
		}
		changed := func(k string) bool { return current.Get(k).MustString() != row.Get(k).MustString() }
		binding := !found || changed("condition_policy_uuid") || changed("enabled")
		if enabled && row.Get("enabled").Truthy() && row.Get("condition_policy_uuid").Truthy() && (binding || changed("weekdays_mask") || changed("start_time") || changed("duration_minutes") || changed("device_eui")) {
			row.Set(p("effective_from", at))
		} else if !enabled && binding {
			row.Set(p("effective_from", jsvalue.Nil()))
		}
	}
	var mismatch []string
	for i := range set.rows {
		row := &set.rows[i]
		id := row.Get("schedule_uuid").MustString()
		if row.Get("kind").MustString() == "WEEKLY" && !row.Get("deleted_at").Truthy() && row.Get("timezone").MustString() != policy.Get("timezone").MustString() && set.touched[id].Get("start_time").Kind == jsvalue.Undefined {
			mismatch = append(mismatch, id)
		}
		if enabled && row.Get("enabled").Num == 1 && row.Get("condition_policy_uuid").Truthy() &&
			(row.Get("effective_from").Kind == jsvalue.Null || !policy.Get("before").Get("enabled").Bool && !row.Get("deleted_at").Truthy() && valveEffectValuesEqual(row.Get("condition_policy_uuid"), policy.Get("policy_uuid"))) {
			row.Set(p("effective_from", at))
		}
	}
	if len(mismatch) > 0 {
		return nil, policyRefusal(422, "timezone_mismatch", "schedule timezone must match the policy timezone", jsvalue.Value{}, mismatch...)
	}
	return set, nil
}

func policyWeekly(row jsvalue.Value) bool {
	return row.Get("kind").MustString() == "WEEKLY" && row.Get("enabled").Num == 1 && row.Get("deleted_at").Kind == jsvalue.Null
}
func (s *policyScheduleSet) validate(ctx context.Context, tx *farmConn, zone int64, policy *jsvalue.Value) error {
	p := jsvalue.Property
	devices, err := queryZones(ctx, tx, "SELECT UPPER(deveui) AS eui,type_id FROM devices WHERE irrigation_zone_id=? AND deleted_at IS NULL", zone)
	if err != nil {
		return err
	}
	types := map[string]string{}
	for _, d := range devices {
		types[d.Get("eui").MustString()] = d.Get("type_id").MustString()
	}
	attached := false
	mixed := map[string]bool{}
	ids := map[string][]string{}
	for _, r := range s.rows {
		eui := jsvalue.Upper(r.Get("device_eui").MustString())
		if !slices.Contains(s.devices, eui) {
			s.devices = append(s.devices, eui)
		}
		if !policyWeekly(r) {
			continue
		}
		id := r.Get("schedule_uuid").MustString()
		if types[eui] == "" {
			return policyRefusal(422, "device_not_in_zone", "schedule valve is not assigned to this zone", jsvalue.Value{}, eui, id)
		}
		if types[eui] != "STREGA_VALVE" {
			return policyRefusal(422, "not_a_valve", "schedule target is not a STREGA valve", jsvalue.Value{}, eui)
		}
		s.active = append(s.active, r)
		conditional := r.Get("condition_policy_uuid").Truthy()
		if len(ids[eui]) == 0 {
			s.targets = append(s.targets, eui)
		} else if conditional != s.conditional[eui] {
			mixed[eui] = true
		}
		ids[eui] = append(ids[eui], id)
		s.conditional[eui] = conditional
		if conditional {
			if valveEffectValuesEqual(r.Get("condition_policy_uuid"), policy.Get("policy_uuid")) {
				attached = true
			} else {
				mixed[eui] = true
			}
		}
	}
	delivery := policy.Get("delivery_settings")
	for _, f := range delivery.Fields {
		k := string(utf16.Decode(f.Key))
		if !slices.Contains(s.targets, k) {
			return policyRefusal(422, "foreign_delivery_settings_key", "delivery settings key is not a selected valve", jsvalue.Obj(p("device_eui", jsvalue.Str(k))), k)
		}
	}
	for _, k := range s.targets {
		if !delivery.Get(k).Truthy() {
			delivery.Set(p(k, jsvalue.Obj(p("delivery_interval_minutes", jsvalue.Num(10)))))
		}
	}
	policy.Set(p("delivery_settings", delivery))
	if policy.Get("enabled").Bool && !attached {
		if len(s.targets) == 0 {
			return scheduleRefusal(422, "no_targets", "at least one enabled WEEKLY valve target is required")
		}
		return scheduleRefusal(422, "no_targets", "an enabled conditional policy requires at least one attached valve target")
	}
	for _, k := range s.devices {
		if mixed[k] {
			return policyRefusal(409, "mixed_schedule_mode", "a valve cannot mix fixed and conditional schedules", jsvalue.Value{}, ids[k]...)
		}
	}
	return nil
}
