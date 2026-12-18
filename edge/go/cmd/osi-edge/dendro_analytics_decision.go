package main

// The zone rules of osi-dendro-analytics: aggregateZoneStress, irrDecision,
// applyDendroSchedulePolicy and buildRawDecisionEvidence.

import (
	"fmt"
	"math"
	"time"

	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// daTree is one tree of a run. state is both tree_state_v5 and stress_level;
// twd_um repeats twdNight, d_max_running_um envelopeRef and recovery_delta_um
// rDelta5day.
type daTree struct {
	deveui, name              jsvalue.Value
	isRef, low                bool
	quality, state, preVPD    string
	validCount, episodeActive int
	confidence                float64
	qa                        jsvalue.Value

	dMax, dMin, mds, dMaxTime, dMinTime, envelopeRef    jsvalue.Value
	twdNight, twdDay, twdNormNight, twdNormDay, mdsNorm jsvalue.Value
	tgr, tgrSmoothed, deltaTwdSmoothed, dr, rDelta5day  jsvalue.Value
	recoveryRatio, recoverySmoothed, signal, adjustment jsvalue.Value
	episodeStart, episodeMax, baselineComplete, mdsRef  jsvalue.Value
	r2Baseline, r2Current, decoupled                    jsvalue.Value
}

// daUnknownTree is a day without usable readings: every number is null.
func daUnknownTree(deveui, name jsvalue.Value, isRef bool, quality string, validCount int) *daTree {
	t := &daTree{deveui: deveui, name: name, isRef: isRef, quality: quality, validCount: validCount,
		low: true, state: "unknown", preVPD: "unknown"}
	for _, field := range []*jsvalue.Value{&t.dMax, &t.dMin, &t.mds, &t.dMaxTime, &t.dMinTime, &t.envelopeRef,
		&t.twdNight, &t.twdDay, &t.twdNormNight, &t.twdNormDay, &t.mdsNorm, &t.tgr, &t.tgrSmoothed,
		&t.deltaTwdSmoothed, &t.dr, &t.rDelta5day, &t.recoveryRatio, &t.recoverySmoothed, &t.signal, &t.adjustment,
		&t.episodeStart, &t.episodeMax, &t.mdsRef, &t.r2Baseline, &t.r2Current, &t.decoupled} {
		*field = jsvalue.Nil()
	}
	t.baselineComplete = jsvalue.Num(0)
	return t
}

type daAggregation struct {
	stress                              string
	usable                              []*daTree
	usableCount, lowCount, outlierCount int
	confidence                          jsvalue.Value
}

// daAggregate is aggregateZoneStress over the zone's non-reference trees.
func daAggregate(trees []*daTree) daAggregation {
	out := daAggregation{stress: "unknown", confidence: jsvalue.Num(0)}
	var scores []jsvalue.Value
	for _, tree := range trees {
		scores = append(scores, jsvalue.Num(tree.confidence))
		if tree.low {
			out.lowCount++
		} else {
			out.usable = append(out.usable, tree)
		}
	}
	if len(trees) > 0 {
		out.confidence = daMeanRounded(scores, 3)
	}
	out.usableCount = len(out.usable)
	if out.usableCount == 0 {
		return out
	}

	var measured []*daTree
	var values []float64
	for _, tree := range out.usable {
		if !zoneEnvNullish(tree.twdDay) {
			measured = append(measured, tree)
			values = append(values, tree.twdDay.MustNumber())
		}
	}
	if len(measured) == 0 {
		for _, tree := range out.usable {
			if daRank[tree.state] > daRank[out.stress] {
				out.stress = tree.state
			}
		}
		return out
	}
	median := daPercentile(values, 0.5)
	var deviations []float64
	for _, value := range values {
		deviations = append(deviations, math.Abs(value-median))
	}
	threshold := math.MaxFloat64
	if mad := daPercentile(deviations, 0.5); mad > 0 {
		threshold = 3 * mad
	}
	var kept []*daTree
	for _, tree := range measured {
		if math.Abs(tree.twdDay.MustNumber()-median) <= threshold {
			kept = append(kept, tree)
		}
	}
	if len(kept) > 0 {
		out.outlierCount = max(0, len(measured)-len(kept))
	} else {
		kept = measured
	}
	var keptValues []float64
	for _, tree := range kept {
		keptValues = append(keptValues, tree.twdDay.MustNumber())
	}
	p75, from75 := daPercentile(keptValues, 0.75), "none"
	for _, tree := range kept {
		if tree.twdDay.MustNumber() >= p75 && daRank[tree.state] > daRank[from75] {
			from75 = tree.state
		}
	}
	severe, significant := 0, 0
	for _, tree := range out.usable {
		switch tree.state {
		case "severe":
			severe++
			significant++
		case "significant":
			significant++
		}
	}
	switch {
	case severe >= daTreesForEmergency:
		out.stress = "severe"
	case significant >= daTreesForEmergency && daRank[from75] < daRank["significant"]:
		out.stress = "significant"
	default:
		out.stress = from75
	}
	return out
}

type daDecision struct{ action, reasoning string }

// daIrrigationDecision is irrDecision. history is newest first, "" for a null
// stress; state is the zone_irrigation_state row, which it updates; rain is
// the decision rain object; trees are the usable trees.
func daIrrigationDecision(history []string, rain jsvalue.Value, state *jsvalue.Value, trees []*daTree,
	computedAt string, now time.Time) (decision daDecision, logs []string) {
	at := func(i int) string {
		if i < len(history) && history[i] != "" {
			return history[i]
		}
		return "none"
	}
	today, yesterday := at(0), at(1)
	suppressed := func() bool { return state.Get("rain_suppression_active").Truthy() }
	wasSuppressed := suppressed() && state.Get("rain_suppression_start").Truthy()
	set := func(key string, value jsvalue.Value) { state.Set(jsvalue.Property(key, value)) }
	var twdNights []jsvalue.Value
	for _, tree := range trees {
		twdNights = append(twdNights, tree.twdNight)
	}

	if state.Get("recovery_verification_active").Truthy() {
		return daDecision{"maintain_recovery_hold", "Recovery verification in progress"}, nil
	}

	if suppressed() && state.Get("rain_suppression_start").Truthy() {
		if before := state.Get("pre_rain_twd_norm_avg"); !zoneEnvNullish(before) {
			if current, ok := daMean(twdNights); ok && current < before.MustNumber()-15 {
				set("rain_suppression_active", jsvalue.Num(0))
				logs = append(logs, "Zone: rain suppression exited — TWD responded")
			}
		}
		if suppressed() {
			elapsed := math.NaN()
			if start, ok := zoneEnvMs(state.Get("rain_suppression_start")); ok {
				elapsed = (float64(now.UnixMilli()) - start) / 3600000
			}
			timeout := state.Get("rain_suppression_timeout_h")
			if elapsed > timeout.MustNumber() {
				set("rain_suppression_active", jsvalue.Num(0))
			} else if today != "severe" {
				return daDecision{"maintain_rain_suppression", "Rain suppression (" + jsnum.String(jsnum.Round(elapsed)) +
					"h/" + timeout.MustString() + "h)"}, logs
			}
		}
	}

	entry, _ := zoneEnvNumber(rain.Get("suppression_mm"))
	if entry >= 5 && !wasSuppressed {
		timeout := 48.0
		if entry >= 15 {
			timeout = 72
		}
		set("rain_suppression_active", jsvalue.Num(1))
		set("rain_suppression_start", jsvalue.Str(computedAt))
		set("rain_suppression_timeout_h", jsvalue.Num(timeout))
		set("pre_rain_twd_norm_avg", daMeanRounded(twdNights, 1))
		amount, known := zoneEnvNumber(rain.Get("daily_mm"))
		if !known || entry > amount {
			return daDecision{"maintain_rain_suppression", "New rain: at least " + jsnum.String(zoneEnvRounded(entry, 1)) +
				"mm received by the local gauge (day incomplete)"}, logs
		}
		return daDecision{"maintain_rain_suppression", "New rain: " + jsnum.String(zoneEnvRounded(amount, 1)) + "mm"}, logs
	}

	if today == "unknown" {
		return daDecision{"maintain", "No reliable dendrometer data — maintain current volume"}, logs
	}

	severe := 0
	for _, tree := range trees {
		if tree.state == "severe" {
			severe++
		}
	}
	quorum := severe >= daTreesForEmergency
	if today == "severe" && (quorum || yesterday == "severe") {
		if quorum {
			return daDecision{"emergency_irrigate", fmt.Sprintf("Severe: %d+ trees confirm", daTreesForEmergency)}, logs
		}
		return daDecision{"emergency_irrigate", "Severe stress persisted 2 days"}, logs
	}
	if today == "severe" {
		if yesterday == "significant" || yesterday == "severe" {
			return daDecision{"increase_20", "Severe stress without emergency quorum — increase 20%"}, logs
		}
		return daDecision{"increase_10", "Severe stress without emergency quorum — increase 10%"}, logs
	}
	if today == "significant" {
		if yesterday == "significant" || yesterday == "severe" {
			return daDecision{"increase_20", "Significant stress 2 consecutive days"}, logs
		}
		return daDecision{"increase_10", "Significant stress (first day)"}, logs
	}
	counts := map[string]int{}
	for _, level := range history {
		counts[level]++
	}
	dominant := "none"
	for level, count := range counts {
		if count >= 2 && daRank[level] > daRank[dominant] {
			dominant = level
		}
	}
	switch dominant {
	case "none":
		if rolling, ok := zoneEnvNumber(rain.Get("rolling7d")); ok && rolling > 20 {
			return daDecision{"decrease_20", "No stress + heavy recent rain (>20mm/7d)"}, logs
		}
		return daDecision{"decrease_10", "No stress ≥2 of 3 days"}, logs
	case "mild":
		return daDecision{"maintain", "Mild stress ≥2 of 3 days — maintain"}, logs
	case "moderate":
		return daDecision{"increase_10", "Moderate stress ≥2 of 3 days"}, logs
	}
	return daDecision{"maintain", "Default: maintain current volume"}, logs
}

// daSchedulePolicy is applyDendroSchedulePolicy: an enabled DENDRO schedule
// holds back an increase below the stress its threshold encodes.
func daSchedulePolicy(decision daDecision, history []string, schedule jsvalue.Value) daDecision {
	if !schedule.Truthy() || schedule.Get("enabled").MustNumber() != 1 {
		return decision
	}
	if jsvalue.Upper(zoneEnvOr(schedule.Get("trigger_metric"), jsvalue.Str("")).MustString()) != "DENDRO" {
		return decision
	}
	required := ""
	switch jsnum.Round(schedule.Get("threshold_kpa").MustNumber()) {
	case 1:
		required = "mild"
	case 2:
		required = "moderate"
	case 3:
		required = "significant"
	case 4:
		required = "severe"
	default:
		return decision
	}
	escalation := ""
	switch decision.action {
	case "emergency_irrigate":
		escalation = "severe"
	case "increase_20":
		escalation = "significant"
	case "increase_10":
		escalation = "moderate"
		if len(history) > 0 && history[0] == "significant" {
			escalation = "significant"
		}
	}
	if escalation == "" || daRank[escalation] >= daRank[required] {
		return decision
	}
	return daDecision{"maintain", decision.reasoning + " Blocked by DENDRO threshold: requires " + required + " stress or higher."}
}

// daRawEvidence is the decision and evidence members of
// buildRawDecisionEvidence, the two the recommendation stores.
func daRawEvidence(raw daDecision, computedAt, zoneStress string, usableCount int, rainSuppressed, recovering bool,
	trees []*daTree) (decision, evidence jsvalue.Value) {
	p := jsvalue.Property
	flag := func(on bool) jsvalue.Value {
		if on {
			return jsvalue.Num(1)
		}
		return jsvalue.Num(0)
	}
	usable := jsvalue.Nil()
	if usableCount > 0 {
		usable = jsvalue.Num(float64(usableCount))
	}
	items := make([]jsvalue.Value, 0, len(trees))
	for _, tree := range trees {
		items = append(items, jsvalue.Obj(
			p("device_eui", tree.deveui),
			p("is_reference", jsvalue.Bool(tree.isRef)),
			p("stress", jsvalue.Str(tree.state)),
			p("tree_state_v5", jsvalue.Str(tree.state)),
			p("low_confidence_day", flag(tree.low)),
			p("usable", jsvalue.Bool(tree.validCount > 0 && !tree.low)),
		))
	}
	analysis := jsvalue.Obj(
		p("stress", jsvalue.Str(zoneStress)),
		p("usable_tree_count", usable),
		p("action", jsvalue.Str(raw.action)),
		p("reasoning", jsvalue.Str(raw.reasoning)),
		p("computed_at", jsvalue.Str(computedAt)),
		p("rain_suppression_active", flag(rainSuppressed)),
		p("recovery_verification_active", flag(recovering)),
	)
	decision = jsvalue.Obj(p("version", jsvalue.Num(1)), p("action", jsvalue.Str(raw.action)),
		p("reasoning", jsvalue.Str(raw.reasoning)), p("computed_at", jsvalue.Str(computedAt)))
	evidence = jsvalue.Obj(p("version", jsvalue.Num(1)), p("analysis", analysis), p("trees", jsvalue.Arr(items...)))
	return decision, evidence
}
