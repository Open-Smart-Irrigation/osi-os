package main

import (
	"context"
	"maps"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

func policyEvaluation(status, reason, unit string, value jsvalue.Value, used []jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(p("status", jsvalue.Str(status)), p("reason", jsvalue.Str(reason)), p("value", value), p("unit", policyReason(unit)), p("sources", jsvalue.Arr(used...)))
}

func policyDueEvaluate(ctx context.Context, tx *farmConn, r, c jsvalue.Value, at time.Time) (jsvalue.Value, jsvalue.Value, error) {
	p := jsvalue.Property
	zone := int64(r.Get("zone_id").Num)
	window := r.Get("observation_window_minutes")
	kind := jsvalue.Upper(c.Get("kind").MustString())
	if !valveWhole(window, 1, 1440) {
		return jsvalue.Obj(p("sources", jsvalue.Arr()), p("analysis", jsvalue.Nil()), p("reason", jsvalue.Str("invalid_observation_input"))), policyEvaluation("UNKNOWN", "invalid_observation_window", "", jsvalue.Nil(), nil), nil
	}
	if kind == "DENDRO" {
		choice, analysis, err := policyDendroEvidence(ctx, tx, zone, at)
		obs := jsvalue.Obj(p("analysis", analysis), p("sources", choice.Get("sources")))
		if !analysis.Truthy() {
			obs.Set(p("reason", choice.Get("reason")))
		}
		return obs, policyDendroEval(c, analysis, at), err
	}
	var sources []jsvalue.Value
	for _, s := range c.Get("sources").List {
		eui, ch := valveWriterKey(s.Get("device_eui").MustString()), policyChannel(s.Get("channel"))
		reason := "channel_not_allowed"
		if kind == "SWT" || kind == "VWC" {
			var err error
			reason, err = policySourceReason(ctx, tx, zone, eui, kind, ch, at)
			if err != nil {
				return jsvalue.Value{}, jsvalue.Value{}, err
			}
		}
		entry := jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("channel", jsvalue.Str(ch)), p("eligible", jsvalue.Bool(reason == "")), p("samples", jsvalue.Arr()))
		if reason != "" {
			entry.Set(p("reason", jsvalue.Str(reason)))
		} else {
			samples, err := policyDueSamples(ctx, tx, eui, ch, at.Add(-time.Duration(window.Num)*time.Minute), at)
			if err != nil {
				return jsvalue.Value{}, jsvalue.Value{}, err
			}
			entry.Set(p("samples", jsvalue.Arr(samples...)))
		}
		sources = append(sources, entry)
	}
	obs := jsvalue.Obj(p("sources", jsvalue.Arr(sources...)), p("due_at", jsvalue.Str(valveISO(at))), p("observation_window_minutes", window))
	return obs, policySoilEval(c, kind, sources), nil
}

// Reject unqualified Chameleon rows before choosing the newest row at an
// instant. A winning WATERMARK row suppresses the instant altogether.

func policyDueSamples(ctx context.Context, tx *farmConn, eui, ch string, from, to time.Time) ([]jsvalue.Value, error) {
	expr := "dd." + ch
	switch ch {
	case "swt_1":
		expr = "COALESCE(dd.swt_1,dd.swt_wm1)"
	case "swt_2":
		expr = "COALESCE(dd.swt_2,dd.swt_wm2)"
	case "swt_3":
	default:
		if policyChannelIndex("VWC", ch) < 0 {
			return nil, nil
		}
	}
	rows, err := queryZones(ctx, tx, `SELECT dd.id, dd.recorded_at,`+expr+` AS value,
 EXISTS(SELECT 1 FROM watermark_readings w WHERE w.device_data_id=dd.id) AS blocked
 FROM device_data dd WHERE dd.deveui=? AND julianday(dd.recorded_at) BETWEEN julianday(?) AND julianday(?)
 AND NOT EXISTS(SELECT 1 FROM chameleon_reading_links l JOIN chameleon_readings cr ON cr.id=l.chameleon_reading_id WHERE l.device_data_id=dd.id AND cr.payload_version NOT IN (1,2))`, eui, valveISO(from), valveISO(to))
	if err != nil {
		return nil, err
	}
	best := map[int64]jsvalue.Value{}
	for _, r := range rows {
		t, ok := policyTime(r.Get("recorded_at"))
		if !ok || t.Before(from) || t.After(to) {
			continue
		}
		k := t.UnixMilli()
		if prev, found := best[k]; !found || prev.Get("id").Num <= r.Get("id").Num {
			best[k] = r
		}
	}
	var samples []jsvalue.Value
	p := jsvalue.Property
	for _, k := range slices.Sorted(maps.Keys(best)) {
		r := best[k]
		if !r.Get("blocked").Truthy() {
			samples = append(samples, jsvalue.Obj(p("id", r.Get("id")), p("at", jsvalue.Str(valveISO(time.UnixMilli(k)))), p("value", r.Get("value"))))
		}
	}
	return samples, nil
}

func policySoilEval(c jsvalue.Value, kind string, sources []jsvalue.Value) jsvalue.Value {
	if len(sources) == 0 || kind != "SWT" && kind != "VWC" {
		return policyEvaluation("UNKNOWN", "invalid_condition", "", jsvalue.Nil(), nil)
	}
	threshold, unit, maxValue := c.Get("threshold_percent"), "%", 100.0
	if kind == "SWT" {
		threshold, unit, maxValue = c.Get("threshold_kpa"), "kPa", 1000000
	}
	var used []jsvalue.Value
	unknown := func(reason string) jsvalue.Value {
		return policyEvaluation("UNKNOWN", reason, unit, jsvalue.Nil(), used)
	}
	if threshold.Kind != jsvalue.Number || kind == "SWT" && (threshold.Num <= 0 || threshold.Num > 300) || kind == "VWC" && (threshold.Num < 0 || threshold.Num > 100) {
		return unknown("invalid_condition")
	}
	var sum float64
	p := jsvalue.Property
	for _, s := range sources {
		if !s.Get("eligible").Bool {
			return unknown(s.Get("reason").MustString())
		}
		var good []jsvalue.Value
		var total float64
		for _, sample := range s.Get("samples").List {
			v := sample.Get("value")
			if v.Kind == jsvalue.Number && v.Num >= 0 && v.Num <= maxValue {
				total += v.Num
				good = append(good, sample)
			}
		}
		if len(good) == 0 {
			return unknown("missing_evidence")
		}
		mean := total / float64(len(good))
		sum += mean
		used = append(used, jsvalue.Obj(p("device_eui", s.Get("device_eui")), p("channel", s.Get("channel")), p("mean", jsvalue.Num(mean)), p("samples", jsvalue.Arr(good...))))
	}
	for i := range used {
		used[i].Set(p("threshold", threshold))
	}
	value := sum / float64(len(used))
	if kind == "SWT" && value >= threshold.Num || kind == "VWC" && value <= threshold.Num {
		return policyEvaluation("MET", "threshold_met", unit, jsvalue.Num(value), used)
	}
	return policyEvaluation("NOT_MET", "threshold_not_met", unit, jsvalue.Num(value), used)
}

func policyDendroEval(c, a jsvalue.Value, at time.Time) jsvalue.Value {
	unknown := func(reason string) jsvalue.Value {
		return policyEvaluation("UNKNOWN", reason, "stress", jsvalue.Nil(), nil)
	}
	if !a.Truthy() {
		return unknown("dendro_evidence_missing")
	}
	t, ok := policyTime(zoneFallback(a.Get("computed_at"), a.Get("computedAt")))
	if !ok || t.After(at) || at.Sub(t) > 36*time.Hour {
		return unknown("dendro_evidence_stale")
	}
	if !valveWhole(a.Get("usable_tree_count"), 1, 1e308) {
		return unknown("dendro_no_usable_trees")
	}
	rank := map[string]int{"mild": 1, "moderate": 2, "significant": 3, "severe": 4}
	stress := jsvalue.Lower(zoneFallback(a.Get("stress"), zoneFallback(a.Get("zone_stress"), a.Get("zone_stress_summary"))).MustString())
	if rank[stress] == 0 {
		return unknown("dendro_stress_unknown")
	}
	result := func(status, reason string) jsvalue.Value {
		return policyEvaluation(status, reason, "stress", jsvalue.Str(stress), []jsvalue.Value{jsvalue.Obj(jsvalue.Property("analysis", a))})
	}
	action := zoneFallback(a.Get("action"), a.Get("irrigation_action")).MustString()
	switch action {
	case "maintain_recovery_hold", "maintain_rain_suppression":
		return result("NOT_MET", action)
	case "decrease_20", "decrease_10", "maintain", "increase_10", "increase_20", "emergency_irrigate":
	default:
		return unknown("dendro_action_unknown")
	}
	min := rank[jsvalue.Lower(c.Get("minimum_stress").MustString())]
	if min == 0 {
		return result("UNKNOWN", "dendro_threshold_unknown")
	}
	if rank[stress] >= min {
		return result("MET", "stress_threshold_met")
	}
	return result("NOT_MET", "stress_below_threshold")
}
