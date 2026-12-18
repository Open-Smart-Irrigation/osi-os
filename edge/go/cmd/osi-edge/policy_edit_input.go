package main

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

var policyEditID = regexp.MustCompile("^[0-9A-Fa-f-]{8,}$")

func editCopy(v jsvalue.Value) jsvalue.Value { return jsvalue.Obj(slices.Clone(v.Fields)...) }
func editKeys(v jsvalue.Value, code, allowed string) error {
	keys := strings.Fields(allowed)
	for _, f := range v.Fields {
		k := string(utf16.Decode(f.Key))
		if !slices.Contains(keys, k) {
			return policyRefusal(400, code, "unsupported field: "+k, jsvalue.Obj(jsvalue.Property("field", jsvalue.Str(k))))
		}
	}
	return nil
}

func policyChannel(v jsvalue.Value) string {
	ch := jsvalue.Lower(jsvalue.Trim(v.MustString()))
	switch ch {
	case "swt_wm1":
		return "swt_1"
	case "swt_wm2":
		return "swt_2"
	}
	return ch
}
func policyChannelIndex(kind, ch string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(ch, jsvalue.Lower(kind)+"_"))
	if err != nil || n < 1 || n > 10 || kind == "SWT" && n > 3 || ch != jsvalue.Lower(kind)+"_"+strconv.Itoa(n) {
		return -1
	}
	return n - 1
}
func parseEditCondition(c jsvalue.Value) (jsvalue.Value, error) {
	p := jsvalue.Property
	fail := func(code string, detail string) (jsvalue.Value, error) {
		return jsvalue.Value{}, policyRefusal(422, code, code, policyReason(detail))
	}
	if c.Kind != jsvalue.Object {
		return c, scheduleRefusal(422, "invalid_condition", "condition must be an object")
	}
	kind := jsvalue.Upper(c.Get("kind").MustString())
	field, max := "threshold_kpa", 300.
	if kind == "VWC" {
		field, max = "threshold_percent", 100
	}
	allowed := "kind minimum_stress response_mode"
	if kind == "SWT" || kind == "VWC" {
		allowed = "kind sources " + field
	}
	if err := editKeys(c, "unknown_condition_field", allowed); err != nil {
		return c, err
	}
	out := jsvalue.Obj(p("kind", jsvalue.Str(kind)))
	switch kind {
	case "DENDRO":
		stress, mode := jsvalue.Lower(c.Get("minimum_stress").MustString()), jsvalue.Lower(c.Get("response_mode").MustString())
		if !slices.Contains([]string{"mild", "moderate", "significant", "severe"}, stress) {
			return fail("invalid_minimum_stress", "")
		}
		if mode != "fixed" && mode != "proportional" {
			return fail("invalid_response_mode", "")
		}
		out.Set(p("minimum_stress", jsvalue.Str(stress)))
		out.Set(p("response_mode", jsvalue.Str(mode)))
		return out, nil
	case "SWT", "VWC":
	default:
		return fail("invalid_condition_kind", "")
	}
	threshold := c.Get(field)
	if threshold.Kind != jsvalue.Number || threshold.Num < 0 || threshold.Num > max || kind == "SWT" && threshold.Num == 0 {
		return fail("invalid_threshold", "")
	}
	sources := c.Get("sources").List
	if len(sources) < 1 || len(sources) > 32 {
		return fail("invalid_sources", "")
	}
	var normalized []jsvalue.Value
	seen := map[string]bool{}
	for i, s := range sources {
		prefix := fmt.Sprintf("sources[%d]", i)
		if s.Kind != jsvalue.Object {
			return fail("invalid_source", prefix+" must be an object")
		}
		eui, ch := valveWriterKey(s.Get("device_eui").MustString()), policyChannel(s.Get("channel"))
		if !hex16.MatchString(eui) {
			return fail("invalid_source_device", prefix+".device_eui is invalid")
		}
		if policyChannelIndex(kind, ch) < 0 {
			return fail("invalid_source_channel", prefix+".channel is not allowed for "+kind)
		}
		key := eui + ":" + ch
		if seen[key] {
			return fail("duplicate_source", key)
		}
		seen[key] = true
		normalized = append(normalized, jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("channel", jsvalue.Str(ch))))
	}
	out.Set(p(field, threshold))
	out.Set(p("sources", jsvalue.Arr(normalized...)))
	return out, nil
}

func editDelivery(v jsvalue.Value) (jsvalue.Value, error) {
	p := jsvalue.Property
	out := jsvalue.Obj()
	if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
		return out, nil
	}
	if v.Kind != jsvalue.Object {
		return out, scheduleRefusal(422, "invalid_delivery_settings", "delivery_settings must be an object")
	}
	for _, f := range v.Fields {
		eui := valveWriterKey(string(utf16.Decode(f.Key)))
		if !hex16.MatchString(eui) {
			return out, scheduleRefusal(422, "invalid_device_eui", "delivery_settings key must be 16 hexadecimal characters")
		}
		detail := jsvalue.Obj(p("device_eui", jsvalue.Str(eui)))
		if out.Get(eui).Truthy() {
			return out, policyRefusal(422, "duplicate_delivery_settings_key", "delivery_settings contains duplicate canonical keys", detail)
		}
		if err := editKeys(f.Value, "unknown_delivery_settings_field", "delivery_interval_minutes"); err != nil {
			return out, err
		}
		if !valveWhole(f.Value.Get("delivery_interval_minutes"), 1, 60) {
			return out, policyRefusal(422, "invalid_delivery_interval", "delivery_interval_minutes must be an integer from 1 to 60", detail)
		}
		out.Set(p(eui, f.Value))
	}
	return out, nil
}

func editPolicyValue(fields, before, zone, condition jsvalue.Value, enabled bool) (jsvalue.Value, error) {
	p := jsvalue.Property
	expected := fields.Get("expected_policy_version")
	id := before.Get("policy_uuid")
	if !before.Truthy() {
		if expected.Kind != jsvalue.Null {
			return before, scheduleRefusal(400, "expected_policy_version_required", "expected_policy_version must be null when creating a policy")
		}
		id = fields.Get("policy_uuid")
		if !id.Truthy() {
			id = jsvalue.Str(uuid.NewString())
		} else {
			id = jsvalue.Str(id.MustString())
		}
	} else {
		if !valveWhole(expected, -math.MaxFloat64, math.MaxFloat64) {
			return before, scheduleRefusal(400, "expected_policy_version_required", "expected_policy_version is required for an existing policy")
		}
		if expected.Num != before.Get("sync_version").Num {
			return before, policyRefusal(409, "version_conflict", "policy version conflict", jsvalue.Obj(p("expected", expected), p("actual", before.Get("sync_version"))))
		}
	}
	if !enabled && fields.Get("condition").Kind != jsvalue.Undefined {
		parsed, err := parseEditCondition(condition)
		if err != nil {
			return before, err
		}
		condition = parsed
	}
	if !condition.Truthy() {
		return before, scheduleRefusal(422, "invalid_condition", "condition is required")
	}
	value := func(k string, fallback jsvalue.Value) jsvalue.Value {
		if v := fields.Get(k); v.Kind != jsvalue.Undefined {
			return v
		}
		if v := before.Get(k); v.Kind != jsvalue.Undefined {
			return v
		}
		return fallback
	}
	tz := jsvalue.Trim(value("timezone", zoneFallback(zone.Get("timezone"), jsvalue.Str("UTC"))).MustString())
	out := jsvalue.Obj(p("policy_uuid", id), p("zone_uuid", zone.Get("zone_uuid")), p("condition", condition), p("timezone", jsvalue.Str(tz)), p("enabled", jsvalue.Bool(enabled)))
	for _, spec := range []struct {
		name     string
		min, def float64
	}{{"observation_window_minutes", 1, 60}, {"min_interval_minutes", 0, 60}, {"max_daily_minutes", 1, 240}} {
		v := value(spec.name, jsvalue.Num(spec.def))
		if !valveWhole(v, spec.min, 1440) {
			return out, scheduleRefusal(422, "invalid_"+spec.name, spec.name+" is outside its supported range")
		}
		out.Set(p(spec.name, v))
	}
	if jstimezone.Canonical(tz) == "" {
		return out, scheduleRefusal(422, "invalid_timezone", "timezone is not recognized")
	}
	settings, err := editDelivery(value("delivery_settings", jsvalue.Obj()))
	if err != nil {
		return out, err
	}
	if !policyEditID.MatchString(id.MustString()) {
		return out, scheduleRefusal(422, "invalid_policy_uuid", "policy_uuid is invalid")
	}
	out.Set(p("delivery_settings", settings))
	out.Set(p("expected_policy_version", expected))
	out.Set(p("before", before))
	return out, nil
}

func validateEditSources(ctx context.Context, tx *farmConn, id int64, c jsvalue.Value, now time.Time) error {
	kind := jsvalue.Upper(c.Get("kind").MustString())
	if kind != "SWT" && kind != "VWC" {
		return nil
	}
	for _, s := range c.Get("sources").List {
		eui, ch := valveWriterKey(s.Get("device_eui").MustString()), policyChannel(s.Get("channel"))
		reason, err := policySourceReason(ctx, tx, id, eui, kind, ch, now)
		if err != nil {
			return err
		}
		if reason != "" {
			p := jsvalue.Property
			src := jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("channel", jsvalue.Str(ch)))
			return policyRefusal(422, "source_ineligible", "selected source is not eligible: "+reason, jsvalue.Obj(p("source", src), p("reason", jsvalue.Str(reason))), eui)
		}
	}
	return nil
}

func policySourceReason(ctx context.Context, tx *farmConn, id int64, eui, kind, ch string, now time.Time) (string, error) {
	rows, err := queryZones(ctx, tx, "SELECT * FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL", eui)
	if err != nil {
		return "", err
	}
	reason := ""
	index := policyChannelIndex(kind, ch)
	switch {
	case len(rows) == 0:
		reason = "device_not_found"
	case rows[0].Get("irrigation_zone_id").Num != float64(id):
		reason = "device_not_assigned_to_zone"
	case index < 0:
		reason = "channel_not_allowed"
	case kind == "VWC":
		if rows[0].Get("type_id").MustString() != "DRAGINO_SDI12" || !slices.Contains(policyVWC(rows[0]), ch) {
			reason = "channel_not_commissioned"
		}
	default:
		reasons, e := policySWT(ctx, tx, rows[0], now)
		if e != nil {
			return "", e
		}
		reason = reasons[index]
	}
	return reason, nil
}
