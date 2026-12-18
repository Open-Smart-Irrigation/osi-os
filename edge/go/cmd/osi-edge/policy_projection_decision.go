package main

import (
	"context"
	"errors"
	"math"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
	"strings"
	"time"
)

func projectionIdentities(rows jsvalue.Value, allowEmptyChannel bool) jsvalue.Value {
	p := jsvalue.Property
	out := jsvalue.Arr()
	for _, r := range rows.List {
		eui, ch := projectionEUI(r.Get("device_eui")), projectionString(r.Get("channel"))
		if eui.Truthy() && ch.Kind == jsvalue.String && (allowEmptyChannel || ch.Truthy()) {
			out.List = append(out.List, jsvalue.Obj(p("device_eui", eui), p("channel", ch)))
		}
	}
	return out
}

func projectionNumber(v jsvalue.Value, integer bool) jsvalue.Value {
	n := v.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) || integer && (n < 0 || math.Trunc(n) != n) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(n)
}
func projectionTimestamp(v jsvalue.Value) jsvalue.Value {
	if v.Kind > jsvalue.Null {
		if at, ok := jsdate.Parse(v.MustString(), dailyScheduleLocation()); ok {
			return jsvalue.Str(valveISO(at))
		}
	}
	return jsvalue.Nil()
}
func projectionCondition(c jsvalue.Value, kind string) jsvalue.Value {
	p := jsvalue.Property
	v := jsvalue.Obj(p("kind", jsvalue.Str(kind)))
	switch kind {
	case "SWT", "VWC":
		key := "threshold_kpa"
		if kind == "VWC" {
			key = "threshold_percent"
		}
		n := jsvalue.Nil()
		if raw := c.Get(key); raw.Kind > jsvalue.Null {
			n = jsvalue.Num(raw.MustNumber())
		}
		v.Set(p(key, n))
		v.Set(p("sources", projectionIdentities(c.Get("sources"), false)))
	case "DENDRO":
		for _, k := range []string{"minimum_stress", "response_mode"} {
			v.Set(p(k, projectionString(c.Get(k))))
		}
	default:
		return jsvalue.Nil()
	}
	return v
}

func projectionSamples(r jsvalue.Value, out *jsvalue.Value, eval bool) {
	p := jsvalue.Property
	first, last := jsvalue.Nil(), jsvalue.Nil()
	count := 0
	for _, sample := range r.Get("samples").List {
		at := sample.Get("at")
		if !at.Truthy() {
			at = sample.Get("recorded_at")
		}
		t := projectionTimestamp(at)
		if t.Truthy() {
			if count == 0 {
				first = t
			}
			last = t
			count++
		}
	}
	total := jsvalue.Num(float64(count))
	if n := r.Get("sample_count"); n.Kind > jsvalue.Null {
		total = projectionNumber(n, true)
	}
	out.Set(p("sample_count", total))
	set := func(k string, fallback jsvalue.Value) {
		at := projectionTimestamp(r.Get(k))
		if !at.Truthy() {
			at = fallback
		}
		out.Set(p(k, at))
	}
	if eval {
		set("first_sample_at", first)
		set("last_sample_at", last)
	} else {
		set("latest_sample_at", last)
	}
}

// Emit only the public summaries. Raw samples, transport state and the
// immutable effect snapshot belong to the local occurrence.
func projectionSources(rows jsvalue.Value, condition string, eval bool) jsvalue.Value {
	p := jsvalue.Property
	result := jsvalue.Arr()
	for _, r := range rows.List {
		analysis := r.Get("analysis")
		kind := condition
		if eval && analysis.Kind == jsvalue.Object {
			kind = "DENDRO"
		} else {
			analysis = r
		}
		if k := r.Get("kind"); k.Truthy() {
			kind = jsvalue.Upper(k.MustString())
		}
		device, ch, computed := r.Get("device_eui"), r.Get("channel"), r.Get("computed_at")
		out := jsvalue.Obj(p("kind", jsvalue.Str(kind)))
		if kind == "DENDRO" && eval {
			if !device.Truthy() {
				device = analysis.Get("device_eui")
			}
			if !ch.Truthy() {
				ch = analysis.Get("channel")
			}
			if !computed.Truthy() {
				computed = analysis.Get("computed_at")
			}
			if !computed.Truthy() {
				computed = analysis.Get("computedAt")
			}
			for _, k := range []string{"stress", "action", "usable_tree_count"} {
				v := r.Get(k)
				if v.Kind <= jsvalue.Null {
					v = analysis.Get(k)
				}
				if k == "usable_tree_count" {
					v = projectionNumber(v, true)
				} else {
					v = projectionString(v)
				}
				out.Set(p(k, v))
			}
		} else {
			if kind != "DENDRO" && (!projectionEUI(device).Truthy() || !projectionString(ch).Truthy()) {
				continue
			}
			projectionSamples(r, &out, eval)
			if eval {
				for _, k := range []string{"mean", "threshold"} {
					out.Set(p(k, projectionNumber(r.Get(k), false)))
				}
			} else {
				eligible := jsvalue.Nil()
				if v := r.Get("eligible"); v.Kind > jsvalue.Null {
					eligible = jsvalue.Bool(v.Truthy())
				}
				out.Set(p("eligible", eligible))
				out.Set(p("reason", projectionString(r.Get("reason"))))
			}
		}
		out.Set(p("device_eui", projectionEUI(device)))
		out.Set(p("channel", projectionString(ch)))
		out.Set(p("computed_at", projectionTimestamp(computed)))
		result.List = append(result.List, out)
	}
	return result
}

func projectionEvidence(raw jsvalue.Value) jsvalue.Value {
	v, err := jsvalue.Parse([]byte(raw.MustString()))
	if err != nil || v.Kind != jsvalue.Object {
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	tz := projectionString(v.Get("timezone"))
	if !tz.Truthy() {
		tz = jsvalue.Str("UTC")
	}
	kind := jsvalue.Upper(v.Get("condition").Get("kind").OrEmpty().MustString())
	minutes := jsvalue.Nil()
	if m := v.Get("requested_duration_minutes"); m.Kind > jsvalue.Null {
		minutes = projectionNumber(m, true)
	}
	out := jsvalue.Obj(p("timezone", tz), p("reason", projectionString(v.Get("reason"))), p("selected_at", projectionTimestamp(v.Get("selected_at"))), p("requested_duration_minutes", minutes), p("condition", projectionCondition(v.Get("condition"), kind)))
	for _, k := range []string{"evaluation", "observation"} {
		part := jsvalue.Nil()
		if r := v.Get(k); r.Kind == jsvalue.Object {
			part = jsvalue.Obj(p("reason", projectionString(r.Get("reason"))), p("sources", projectionSources(r.Get("sources"), kind, k == "evaluation")))
			if k == "evaluation" {
				status := projectionString(r.Get("status"))
				if !status.Truthy() {
					status = jsvalue.Str("UNKNOWN")
				}
				n := r.Get("value")
				if n.Kind != jsvalue.Number {
					n = jsvalue.Nil()
				} else {
					n = projectionNumber(n, false)
				}
				part.Set(p("status", status))
				part.Set(p("value", n))
				part.Set(p("unit", projectionString(r.Get("unit"))))
			}
		}
		out.Set(p(k, part))
	}
	if r := v.Get("readiness"); r.Kind != jsvalue.Undefined {
		if r.Kind != jsvalue.Null {
			ready := jsvalue.Nil()
			if b := r.Get("ready"); b.Kind > jsvalue.Null {
				ready = jsvalue.Bool(b.Truthy())
			}
			r = jsvalue.Obj(p("state", projectionString(r.Get("state"))), p("ready", ready), p("reason", projectionString(r.Get("reason"))))
		}
		out.Set(p("readiness", r))
	}
	if q := v.Get("qualification"); q.Kind != jsvalue.Undefined {
		out.Set(p("qualification", projectionQualification(q)))
	}
	return out
}

func projectionDecision(ctx context.Context, tx *farmConn, key string, now time.Time) (jsvalue.Value, error) {
	parts := strings.Split(key, "|")
	n := jsvalue.Nil()
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return n, errors.New("invalid projection decision key")
	}
	rows, err := queryZones(ctx, tx, `SELECT * FROM irrigation_occurrences WHERE zone_uuid=? AND schedule_uuid=? AND local_date=? AND local_time=? AND decision_at IS NOT NULL`, parts[0], parts[1], parts[2], parts[3])
	if err != nil {
		return n, err
	}
	p := jsvalue.Property
	out := jsvalue.Obj(p("decision_key", jsvalue.Str(key)))
	for i, k := range []string{"zone_uuid", "schedule_uuid", "local_date", "local_time"} {
		out.Set(p(k, jsvalue.Str(parts[i])))
	}
	if len(rows) == 0 {
		stamp := jsvalue.Str(valveISO(now))
		for _, k := range []string{"due_at", "decision_at", "deleted_at"} {
			out.Set(p(k, stamp))
		}
		for _, k := range []string{"effective_duration_minutes", "requested_duration_minutes", "policy_uuid", "device_eui"} {
			out.Set(p(k, n))
		}
		for _, k := range []string{"schedule_sync_version", "policy_sync_version"} {
			out.Set(p(k, jsvalue.Num(0)))
		}
		reason := jsvalue.Str("source_deleted")
		out.Set(p("state", jsvalue.Str("DELETED")))
		out.Set(p("decision", jsvalue.Str("DELETED")))
		out.Set(p("decision_reason", reason))
		out.Set(p("evidence", jsvalue.Obj(p("timezone", jsvalue.Str("UTC")), p("reason", reason), p("selected_at", stamp), p("requested_duration_minutes", n), p("condition", n), p("evaluation", n), p("observation", n))))
		return out, nil
	}
	r := rows[0]
	for _, k := range []string{"state", "effective_duration_minutes", "requested_duration_minutes", "policy_uuid", "due_at", "decision", "decision_reason", "decision_at"} {
		out.Set(p(k, r.Get(k)))
	}
	for _, k := range []string{"schedule_sync_version", "policy_sync_version"} {
		out.Set(p(k, jsvalue.Num(r.Get(k).MustNumber())))
	}
	out.Set(p("device_eui", projectionEUI(r.Get("device_eui"))))
	out.Set(p("evidence", projectionEvidence(r.Get("decision_evidence_json"))))
	return out, nil
}
