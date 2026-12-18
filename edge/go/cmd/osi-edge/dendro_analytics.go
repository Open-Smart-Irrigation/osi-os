package main

// Port of the calculations in osi-dendro-analytics/index.js at 86d3e16c
// (dendro_analytics_compute.go holds the dendro-compute-fn run, which the
// calendar timer in dendro_schedule.go calls; no route or ingest path does).
// Nullable numbers stay jsvalue.Value, so a null reaches SQL and JSON as null.
// float64(...) around products keeps arm64 from fusing a multiply and an add,
// which would round differently from JavaScript.

import (
	"math"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

const (
	daMinSamplesDay     = 5
	daMinSamplesWindow  = 2
	daLowSignalUm       = 10
	daJumpUm            = 200
	daTreesForEmergency = 2
)

// daRank is RANK: "none", "unknown" and any other name rank 0.
var daRank = map[string]int{"mild": 1, "moderate": 2, "significant": 3, "severe": 4}

var daLevels = []string{"none", "mild", "moderate", "significant", "severe"}

type daCalibration struct {
	method                              string
	mild, moderate, significant, severe float64
}

var daCalibrations = map[string]daCalibration{
	"default":   {"stepwise", 30, 60, 100, 140},
	"apple":     {"stepwise", 25, 55, 90, 130},
	"grapevine": {"stepwise", 20, 40, 70, 100},
	"olive":     {"stepwise", 40, 80, 130, 180},
}

func daCalibrationFor(key string) daCalibration {
	if calibration, ok := daCalibrations[jsvalue.Lower(jsvalue.Trim(key))]; ok {
		return calibration
	}
	return daCalibrations["default"]
}

var daStageModifiers = map[string]float64{"initial": 0.8, "development": 0.8, "mid_season": 1.0, "late_season": 1.3, "dormancy": 1.5}

// daPhenoMod is phenoModFor: an unset or unknown stage is 1.0.
func daPhenoMod(stage string) float64 {
	if modifier, ok := daStageModifiers[zoneEnvLegacyStages[jsvalue.Lower(jsvalue.Trim(stage))]]; ok {
		return modifier
	}
	return 1.0
}

// daMean is avg: the mean of the non-null finite values, false without one.
func daMean(values []jsvalue.Value) (float64, bool) {
	sum, count := 0.0, 0
	for _, value := range values {
		if zoneEnvNullish(value) {
			continue
		}
		if n := value.MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			sum += n
			count++
		}
	}
	if count == 0 {
		return 0, false
	}
	return sum / float64(count), true
}

// daMeanRounded is round(avg(values), decimals).
func daMeanRounded(values []jsvalue.Value, decimals int) jsvalue.Value {
	if mean, ok := daMean(values); ok {
		return zoneEnvNum(mean, decimals)
	}
	return jsvalue.Nil()
}

// daPercentile takes finite values, at least one.
func daPercentile(values []float64, p float64) float64 {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return sorted[min(int(math.Floor(p*float64(len(sorted)))), len(sorted)-1)]
}

// daZoneDayWindow is computeZoneDayWindow: the zone-local day before now. An
// unknown zone reads as UTC, which is also the flow's fallback window.
func daZoneDayWindow(now time.Time, zone string) (date string, start, end time.Time) {
	loc := jstimezone.Location(zone)
	date = zoneEnvAddDays(now.In(loc).Format("2006-01-02"), -1)
	return date, daLocalMidnight(date, loc), daLocalMidnight(zoneEnvAddDays(date, 1), loc)
}

// daLocalMidnight is localMidnightUtcIso, which takes the offset at UTC
// midnight of the date, not at the local midnight it returns.
func daLocalMidnight(date string, loc *time.Location) time.Time {
	guess, _ := time.Parse("2006-01-02", date)
	_, offset := guess.In(loc).Zone()
	return guess.Add(-time.Duration(offset/60) * time.Minute)
}

// daReading is one {p, t} row. um is 0 for a null position, as JavaScript
// reads null in the jump arithmetic.
type daReading struct {
	um   float64
	null bool
	at   string
}

func daDetectJumps(rows []daReading) bool {
	for i := 1; i < len(rows); i++ {
		if math.Abs(rows[i].um-rows[i-1].um) > daJumpUm {
			return true
		}
	}
	return false
}

func daRemoveJumps(rows []daReading) []daReading {
	out := slices.Clone(rows)
	for i := 1; i < len(out); i++ {
		diff := out[i].um - out[i-1].um
		if math.Abs(diff) > daJumpUm {
			for j := i; j < len(out); j++ {
				out[j].um -= diff
				out[j].null = false
			}
		}
	}
	return out
}

// daSmooth is median3 and the filter after it: rows without a value drop out.
func daSmooth(rows []daReading) []daReading {
	var out []daReading
	for i := range rows {
		var window []float64
		for _, row := range rows[max(0, i-1):min(len(rows), i+2)] {
			if !row.null && !math.IsNaN(row.um) && !math.IsInf(row.um, 0) {
				window = append(window, row.um)
			}
		}
		if len(window) == 0 {
			continue
		}
		slices.Sort(window)
		out = append(out, daReading{um: window[len(window)/2], at: rows[i].at})
	}
	return out
}

type daExtremes struct {
	dMax, dMin         float64
	maxTime, minTime   jsvalue.Value
	predawn, afternoon int
}

// daExtractExtremes takes finite rows, at least one. In a zone Intl rejects
// no reading has a local hour, so the whole day supplies both extremes.
func daExtractExtremes(rows []daReading, zone string) daExtremes {
	out := daExtremes{maxTime: jsvalue.Nil(), minTime: jsvalue.Nil()}
	predawnMax, afternoonMin := math.Inf(-1), math.Inf(1)
	dayMax, dayMin := math.Inf(-1), math.Inf(1)
	known, loc := jstimezone.Canonical(zone) != "", jstimezone.Location(zone)
	for _, row := range rows {
		dayMax, dayMin = max(dayMax, row.um), min(dayMin, row.um)
		at, ok := jsdate.Parse(row.at, jsdate.ProcessZone())
		if !known || !ok {
			continue
		}
		local := at.In(loc)
		switch hour := local.Hour(); {
		case hour >= 5 && hour < 7:
			out.predawn++
			if row.um > predawnMax {
				predawnMax, out.maxTime = row.um, jsvalue.Str(local.Format("15:04"))
			}
		case hour >= 13 && hour < 16:
			out.afternoon++
			if row.um < afternoonMin {
				afternoonMin, out.minTime = row.um, jsvalue.Str(local.Format("15:04"))
			}
		}
	}
	if out.predawn > 0 {
		dayMax = predawnMax
	}
	if out.afternoon > 0 {
		dayMin = afternoonMin
	}
	out.dMax, out.dMin = zoneEnvRounded(dayMax, 0), zoneEnvRounded(dayMin, 0)
	return out
}

// daQAFlags is buildQaFlags; flags is the object stored in qa_flags_json.
func daQAFlags(total, predawn, afternoon int, stepArtifact bool, mds jsvalue.Value) (flags jsvalue.Value, confidence float64, low bool) {
	day := total >= daMinSamplesDay
	enoughPredawn, enoughAfternoon := predawn >= daMinSamplesWindow, afternoon >= daMinSamplesWindow
	fallback := !enoughPredawn || !enoughAfternoon
	lowSignal := !zoneEnvNullish(mds) && mds.MustNumber() < daLowSignalUm
	low = !day || fallback || lowSignal
	confidence = 1.0
	switch {
	case !day:
		confidence = 0.0
	case lowSignal:
		confidence = 0.1
	case fallback:
		confidence = 0.5
	case stepArtifact:
		confidence = 0.7
	}
	p := jsvalue.Property
	return jsvalue.Obj(
		p("enoughSamplesDay", jsvalue.Bool(day)),
		p("enoughSamplesPredawn", jsvalue.Bool(enoughPredawn)),
		p("enoughSamplesAfternoon", jsvalue.Bool(enoughAfternoon)),
		p("usedFullDayFallback", jsvalue.Bool(fallback)),
		p("suspectedStepArtifact", jsvalue.Bool(stepArtifact)),
		p("lowSignalDay", jsvalue.Bool(lowSignal)),
		p("lowConfidenceDay", jsvalue.Bool(low)),
		p("confidenceScore", jsvalue.Num(confidence)),
	), confidence, low
}

// daPoint is one day of the envelope sequence. The run passes only days with
// both extremes.
type daPoint struct{ dMax, dMin float64 }

type daEnvelope struct{ ref, twdNight, twdDay, mds jsvalue.Value }

func daEnvelopeRow(ref float64, point daPoint) daEnvelope {
	return daEnvelope{
		ref:      jsvalue.Num(ref),
		twdNight: zoneEnvNum(max(0, ref-point.dMax), 0),
		twdDay:   zoneEnvNum(max(0, ref-point.dMin), 0),
		mds:      zoneEnvNum(point.dMax-point.dMin, 0),
	}
}

// daComputeEnvelope is computeEnvelope. The calibrations are all stepwise;
// "linear" interpolates between the running maxima.
func daComputeEnvelope(sequence []daPoint, method string) []daEnvelope {
	out := make([]daEnvelope, 0, len(sequence))
	if method != "linear" {
		ref := 0.0
		for i, point := range sequence {
			if i == 0 || point.dMax >= ref {
				ref = point.dMax
			}
			ref = zoneEnvRounded(ref, 0)
			out = append(out, daEnvelopeRow(ref, point))
		}
		return out
	}
	var anchors []int
	running := math.Inf(-1)
	for i, point := range sequence {
		if point.dMax >= running || i == 0 {
			running = point.dMax
			anchors = append(anchors, i)
		}
	}
	for i, point := range sequence {
		previous, next := anchors[0], anchors[len(anchors)-1]
		for _, anchor := range anchors {
			if anchor <= i {
				previous = anchor
			}
			if anchor >= i {
				next = anchor
				break
			}
		}
		ref := sequence[previous].dMax
		if next > previous {
			fraction := float64(i-previous) / float64(next-previous)
			ref += float64((sequence[next].dMax - sequence[previous].dMax) * fraction)
		}
		out = append(out, daEnvelopeRow(zoneEnvRounded(ref, 0), point))
	}
	return out
}

func daClassifyTwd(twdDay, phenoMod float64, calibration daCalibration) string {
	m := 1.0
	if phenoMod > 0 {
		m = phenoMod
	}
	switch {
	case twdDay >= float64(calibration.severe*m):
		return "severe"
	case twdDay >= float64(calibration.significant*m):
		return "significant"
	case twdDay >= float64(calibration.moderate*m):
		return "moderate"
	case twdDay >= float64(calibration.mild*m):
		return "mild"
	}
	return "none"
}

// daCarryForward is carryForwardState; yesterday is Undefined without a row.
func daCarryForward(yesterday jsvalue.Value) string {
	if !yesterday.Truthy() {
		return "unknown"
	}
	return zoneEnvOr(yesterday.Get("tree_state_v5"), yesterday.Get("stress_level"), jsvalue.Str("unknown")).MustString()
}

func daDeltaTwdSmoothed(today, yesterday jsvalue.Value, prior []jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(today) || zoneEnvNullish(yesterday) {
		return jsvalue.Nil()
	}
	delta := jsvalue.Num(today.MustNumber() - yesterday.MustNumber())
	return daMeanRounded(append([]jsvalue.Value{delta}, prior...), 1)
}

// daRDelta5day is computeRDelta5day; history is newest first.
func daRDelta5day(dr, mds jsvalue.Value, history []jsvalue.Value) jsvalue.Value {
	drs, mdss := []jsvalue.Value{dr}, []jsvalue.Value{mds}
	for _, row := range history[:min(4, len(history))] {
		drs, mdss = append(drs, row.Get("dr_um")), append(mdss, row.Get("mds_um"))
	}
	drMean, drOK := daMean(drs)
	mdsMean, mdsOK := daMean(mdss)
	if !drOK || !mdsOK {
		return jsvalue.Nil()
	}
	return zoneEnvNum(drMean-mdsMean, 0)
}

func daAdjustStress(level string, step int) string {
	i := slices.Index(daLevels, level)
	if i < 0 {
		return level
	}
	return daLevels[max(0, min(len(daLevels)-1, i+step))]
}

// daR2 is computeR2 over finite pairs.
func daR2(x, y []float64) jsvalue.Value {
	if len(x) < 3 || len(x) != len(y) {
		return jsvalue.Nil()
	}
	var mx, my float64
	for i := range x {
		mx, my = mx+x[i], my+y[i]
	}
	mx, my = mx/float64(len(x)), my/float64(len(y))
	var sxy, sxx, total float64
	for i := range x {
		sxy += float64((x[i] - mx) * (y[i] - my))
		sxx += float64((x[i] - mx) * (x[i] - mx))
		total += float64((y[i] - my) * (y[i] - my))
	}
	if sxx == 0 || total == 0 {
		return jsvalue.Nil()
	}
	slope := sxy / sxx
	intercept := my - float64(slope*mx)
	residual := 0.0
	for i := range x {
		d := y[i] - (float64(slope*x[i]) + intercept)
		residual += float64(d * d)
	}
	return zoneEnvNum(1-(residual/total), 3)
}

// daVPD is computeVPD.
func daVPD(temperature, humidity jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(temperature) || zoneEnvNullish(humidity) {
		return jsvalue.Nil()
	}
	t, rh := temperature.MustNumber(), humidity.MustNumber()
	saturation := float64(0.6108 * math.Exp(17.27*t/(t+237.3)))
	return zoneEnvNum(saturation*(1-rh/100), 3)
}
