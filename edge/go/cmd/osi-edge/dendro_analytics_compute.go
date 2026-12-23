package main

// One run of the flow node dendro-compute-fn at 86d3e16c, without its boot DDL
// (the schema comes from the seed and the migrations). Provider requests need an
// injected backend.forecastHTTP. dendro_schedule.go schedules it. As in the
// flow, every statement commits on its own.

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// daResult is msg.payload and what the node logged and showed.
type daResult struct {
	payload, status jsvalue.Value
	logs, warnings  []string
}

// daRecommendationChangedWhere keeps the old row, with its freshness timestamp,
// when all content but the computation timestamps agrees.
var daRecommendationChangedWhere = func() string {
	advice := func(alias string) string {
		return `CASE WHEN json_valid(` + alias + `.recommendation_json) THEN json_remove(` + alias +
			`.recommendation_json,'$.raw_decision.computed_at','$.raw_evidence.analysis.computed_at','$.weather_control.provider_reused_from_computed_at') ELSE ` +
			alias + `.recommendation_json END`
	}
	var terms []string
	for _, column := range []string{"zone_stress_summary", "rainfall_mm", "water_delivered_liters", "irrigation_action", "action_reasoning",
		"rain_suppression_active", "recovery_verification_active", "vpd_max_kpa", "vpd_source", "irrigation_window_json",
		"usable_tree_count", "low_confidence_tree_count", "outlier_filtered_tree_count", "zone_confidence_score"} {
		terms = append(terms, "zone_daily_recommendations."+column+" IS NOT excluded."+column)
	}
	terms = append(terms, "("+advice("zone_daily_recommendations")+") IS NOT ("+advice("excluded")+")")
	return " WHERE " + strings.Join(terms, " OR ")
}()

// daSQLNumber is the value the node's n() spells into its SQL text.
func daSQLNumber(v jsvalue.Value) any {
	if zoneEnvNullish(v) {
		return nil
	}
	n := v.MustNumber()
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	return sqliteNumberLiteral(n)
}

// daSQLText is the value of the node's s().
func daSQLText(v jsvalue.Value) any {
	if zoneEnvNullish(v) {
		return nil
	}
	return v.MustString()
}

func daFlag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// daExec runs one statement, with its triggers, under the write gate's read
// lock. It is the only place this job takes that lock: a caller must not hold
// it, because a second RLock deadlocks behind a waiting writer.
func (b *backend) daExec(ctx context.Context, query string, args ...any) error {
	b.writes.RLock()
	defer b.writes.RUnlock()
	_, err := b.db.ExecContext(ctx, query, args...)
	return err
}

// computeDendroAnalytics computes yesterday, per zone time zone, for every
// zone with an enabled dendrometer. now is the run's only clock.
func (b *backend) computeDendroAnalytics(ctx context.Context, now time.Time) (result daResult, err error) {
	defer jsvalue.CatchConversion(&err)
	now = now.Truncate(time.Millisecond)
	computedAt := jsdate.ISOString(now)
	p := jsvalue.Property
	result.logs, result.warnings = []string{}, []string{}
	log := func(text string) { result.logs = append(result.logs, text) }
	warn := func(text string) { result.warnings = append(result.warnings, text) }
	status := func(fill, shape, text string) {
		result.status = jsvalue.Obj(p("fill", jsvalue.Str(fill)), p("shape", jsvalue.Str(shape)), p("text", jsvalue.Str(text)))
	}
	payload := func(date string, zones []jsvalue.Value) {
		result.payload = jsvalue.Obj(p("success", jsvalue.Bool(true)), p("date", jsvalue.Str(date)), p("zones", jsvalue.Arr(zones...)))
	}
	utcYesterday := zoneEnvAddDays(computedAt[:10], -1)

	zones, err := b.zoneEnvRows(ctx, `SELECT DISTINCT iz.id AS zone_id,iz.name AS zone_name,COALESCE(iz.timezone,'UTC') AS tz,COALESCE(iz.calibration_key,'default') AS calibration_key FROM irrigation_zones iz JOIN devices d ON d.irrigation_zone_id=iz.id WHERE d.type_id='DRAGINO_LSN50' AND d.dendro_enabled=1 AND iz.deleted_at IS NULL`)
	if err != nil {
		return result, err
	}
	if len(zones) == 0 {
		status("grey", "ring", "No dendro zones")
		payload(utcYesterday, nil)
		return result, nil
	}

	var setting storedValue
	providerEnabled := false
	switch err := b.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", daProviderSetting).Scan(&setting); {
	case err == nil:
		providerEnabled = setting.is("1")
	case !errors.Is(err, sql.ErrNoRows):
		warn("Dendro provider control setting unreadable: " + err.Error())
	}

	var summary []jsvalue.Value
	payloadDate := ""
	for _, zone := range zones {
		zoneID := zone.Get("zone_id").MustNumber()
		zoneName := zone.Get("zone_name").MustString()
		timezone := zoneEnvOr(zone.Get("tz"), jsvalue.Str("UTC")).MustString()
		date, start, end := daZoneDayWindow(now, timezone)
		calibration := daCalibrationFor(zoneEnvOr(zone.Get("calibration_key"), jsvalue.Str("default")).MustString())

		state, err := b.zoneEnvRow(ctx, "SELECT * FROM zone_irrigation_state WHERE zone_id=?", zoneID)
		if err != nil {
			return result, err
		}
		if !state.Truthy() {
			if err := b.daExec(ctx, "INSERT INTO zone_irrigation_state(zone_id,updated_at)VALUES(?,?)", zoneID, computedAt); err != nil {
				return result, err
			}
			state = jsvalue.Obj(p("zone_id", jsvalue.Num(zoneID)), p("rain_suppression_active", jsvalue.Num(0)),
				p("rain_suppression_timeout_h", jsvalue.Num(48)), p("recovery_verification_active", jsvalue.Num(0)),
				p("consecutive_increases", jsvalue.Num(0)), p("current_volume_liters", jsvalue.Num(0)))
		}
		set := func(key string, value jsvalue.Value) { state.Set(p(key, value)) }

		weather, err := b.daWeatherInputs(ctx, zoneID, zoneName, date, start, end, now, providerEnabled, warn)
		if err != nil {
			return result, err
		}

		devices, err := b.zoneEnvRows(ctx, "SELECT deveui,name,COALESCE(is_reference_tree,0) AS is_ref FROM devices WHERE irrigation_zone_id=? AND type_id='DRAGINO_LSN50' AND dendro_enabled=1", zoneID)
		if err != nil {
			return result, err
		}
		trees := make([]*daTree, 0, len(devices))
		for _, device := range devices {
			tree, err := b.daTreeDay(ctx, device, daDay{zoneID: zoneID, date: date, start: jsdate.ISOString(start), end: jsdate.ISOString(end),
				timezone: timezone, computedAt: computedAt, calibration: calibration, weather: weather}, log, warn)
			if err != nil {
				return result, err
			}
			trees = append(trees, tree)
		}

		var reference *daTree
		for _, tree := range trees {
			if tree.isRef && !zoneEnvNullish(tree.mds) && tree.mds.MustNumber() > 0 {
				reference = tree
				break
			}
		}
		var monitored []*daTree
		for _, tree := range trees {
			if tree.isRef {
				continue
			}
			monitored = append(monitored, tree)
			if reference != nil && !zoneEnvNullish(tree.mds) {
				tree.signal = zoneEnvNum(tree.mds.MustNumber()/reference.mds.MustNumber(), 2)
			}
		}

		aggregation := daAggregate(monitored)
		usable, zoneStress := aggregation.usable, aggregation.stress

		past, err := b.zoneEnvRows(ctx, "SELECT zone_stress_summary FROM zone_daily_recommendations WHERE zone_id=? AND date<? ORDER BY date DESC LIMIT 2", zoneID, date)
		if err != nil {
			return result, err
		}
		history := []string{zoneStress}
		for _, row := range past {
			value := row.Get("zone_stress_summary")
			if zoneEnvNullish(value) {
				history = append(history, "")
			} else {
				history = append(history, value.MustString())
			}
		}

		if state.Get("recovery_verification_active").Truthy() {
			deadline, deadlineKnown := zoneEnvMs(state.Get("recovery_verification_deadline"))
			factor := 1.0
			if weather.phenoMod > 0 {
				factor = weather.phenoMod
			}
			threshold := calibration.mild * factor
			verifiable, passed := 0, true
			for _, tree := range usable {
				complete := tree.baselineComplete.Kind == jsvalue.Number && tree.baselineComplete.Num == 1
				if tree.isRef || !complete || tree.low || zoneEnvNullish(tree.twdNight) || zoneEnvNullish(tree.mdsNorm) {
					continue
				}
				verifiable++
				passed = passed && tree.twdNight.MustNumber() < threshold && tree.mdsNorm.MustNumber() > 0.7 &&
					(zoneEnvNullish(tree.recoverySmoothed) || tree.recoverySmoothed.MustNumber() > 0.8)
			}
			if verifiable > 0 && passed {
				set("recovery_verification_active", jsvalue.Num(0))
				log("Zone " + zoneName + ": recovery verification PASSED")
			} else if deadlineKnown && float64(now.UnixMilli()) > deadline {
				extended := time.UnixMilli(int64(deadline) + 3*86400000)
				set("recovery_verification_deadline", jsvalue.Str(jsdate.ISOString(extended)))
				warn("Zone " + zoneName + ": slow_recovery — extending 3 days")
			}
		}

		previous := "none"
		if len(history) > 1 && history[1] != "" {
			previous = history[1]
		}
		if zoneStress != "unknown" && (previous == "significant" || previous == "severe") && daRank[zoneStress] < daRank[previous] &&
			!state.Get("recovery_verification_active").Truthy() {
			stressed, err := b.zoneEnvRow(ctx, "SELECT COUNT(*) AS c FROM zone_daily_recommendations WHERE zone_id=? AND zone_stress_summary IN ('significant','severe') AND date>=date(?,'-3 days') AND date<?", zoneID, date, date)
			if err != nil {
				return result, err
			}
			if stressed.Get("c").MustNumber() >= 3 {
				set("recovery_verification_active", jsvalue.Num(1))
				set("recovery_verification_start", jsvalue.Str(computedAt))
				set("recovery_verification_deadline", jsvalue.Str(jsdate.ISOString(now.Add(5*24*time.Hour))))
				log("Zone " + zoneName + ": entering recovery verification")
			}
		}

		schedule, err := b.zoneEnvRow(ctx, "SELECT trigger_metric,threshold_kpa,duration_minutes,enabled FROM irrigation_schedules WHERE irrigation_zone_id=? LIMIT 1", zoneID)
		if err != nil {
			return result, err
		}
		raw, decisionLogs := daIrrigationDecision(history, weather.decisionRain, &state, usable, computedAt, now)
		for _, line := range decisionLogs {
			log(line)
		}
		rainSuppressed := state.Get("rain_suppression_active").Truthy()
		recovering := state.Get("recovery_verification_active").Truthy()
		// The evidence holds the decision before the DENDRO schedule gate.
		rawDecision, rawEvidence := daRawEvidence(raw, computedAt, zoneStress, aggregation.usableCount, rainSuppressed, recovering, trees)
		final := daSchedulePolicy(raw, history, schedule)

		increases := 0.0
		switch final.action {
		case "increase_10", "increase_20", "emergency_irrigate":
			increases = zoneEnvOr(state.Get("consecutive_increases"), jsvalue.Num(0)).MustNumber() + 1
			if increases > 5 {
				warn("Zone " + zoneName + ": " + jsnum.String(increases) + " consecutive increases — manual review recommended")
			}
		}
		set("consecutive_increases", jsvalue.Num(increases))

		for _, tree := range trees {
			if err := b.daStoreTree(ctx, tree, date, computedAt, calibration.method); err != nil {
				return result, err
			}
		}

		recommendation, err := jsvalue.Stringify(daRecommendation(zoneID, date, trees, monitored, aggregation, schedule, final,
			weather, rainSuppressed, recovering, rawDecision, rawEvidence))
		if err != nil {
			return result, err
		}
		window, err := jsvalue.Stringify(jsvalue.Obj(p("start", jsvalue.Str("17:00")), p("end", jsvalue.Str("24:00")),
			p("timezone", weather.zoneTimezone)))
		if err != nil {
			return result, err
		}
		err = b.daExec(ctx, `INSERT INTO zone_daily_recommendations(zone_id,date,zone_stress_summary,rainfall_mm,water_delivered_liters,irrigation_action,action_reasoning,recommendation_json,computed_at,rain_suppression_active,recovery_verification_active,vpd_max_kpa,vpd_source,irrigation_window_json,usable_tree_count,low_confidence_tree_count,outlier_filtered_tree_count,zone_confidence_score)VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(zone_id,date) DO UPDATE SET zone_stress_summary=excluded.zone_stress_summary,rainfall_mm=excluded.rainfall_mm,water_delivered_liters=excluded.water_delivered_liters,irrigation_action=excluded.irrigation_action,action_reasoning=excluded.action_reasoning,recommendation_json=excluded.recommendation_json,computed_at=excluded.computed_at,rain_suppression_active=excluded.rain_suppression_active,recovery_verification_active=excluded.recovery_verification_active,vpd_max_kpa=excluded.vpd_max_kpa,vpd_source=excluded.vpd_source,irrigation_window_json=excluded.irrigation_window_json,usable_tree_count=excluded.usable_tree_count,low_confidence_tree_count=excluded.low_confidence_tree_count,outlier_filtered_tree_count=excluded.outlier_filtered_tree_count,zone_confidence_score=excluded.zone_confidence_score,sync_version=zone_daily_recommendations.sync_version+1`+daRecommendationChangedWhere,
			zoneID, date, zoneStress, daSQLNumber(weather.rain.Get("daily_mm")), daSQLNumber(weather.localFlow), final.action,
			final.reasoning, string(recommendation), computedAt, daFlag(rainSuppressed), daFlag(recovering),
			daSQLNumber(weather.observedVPD.Get("vpd_max_kpa")), daSQLText(weather.observedVPD.Get("vpd_source")), string(window),
			aggregation.usableCount, aggregation.lowCount, aggregation.outlierCount, daSQLNumber(aggregation.confidence))
		if err != nil {
			return result, err
		}
		orNull := func(key string) jsvalue.Value { return zoneEnvOr(state.Get(key), jsvalue.Nil()) }
		orNumber := func(key string, fallback float64) any {
			return daSQLNumber(zoneEnvOr(state.Get(key), jsvalue.Num(fallback)))
		}
		err = b.daExec(ctx, `INSERT OR REPLACE INTO zone_irrigation_state(zone_id,rain_suppression_active,rain_suppression_start,rain_suppression_timeout_h,pre_rain_twd_norm_avg,recovery_verification_active,recovery_verification_start,recovery_verification_deadline,consecutive_increases,current_volume_liters,updated_at)VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			zoneID, daFlag(rainSuppressed), daSQLText(orNull("rain_suppression_start")), orNumber("rain_suppression_timeout_h", 48),
			daSQLNumber(orNull("pre_rain_twd_norm_avg")), daFlag(recovering), daSQLText(orNull("recovery_verification_start")),
			daSQLText(orNull("recovery_verification_deadline")), orNumber("consecutive_increases", 0),
			orNumber("current_volume_liters", 0), computedAt)
		if err != nil {
			return result, err
		}

		summary = append(summary, jsvalue.Obj(
			p("zone_id", zone.Get("zone_id")),
			p("zone", zone.Get("zone_name")),
			p("date", jsvalue.Str(date)),
			p("stress", jsvalue.Str(zoneStress)),
			p("action", jsvalue.Str(final.action)),
			p("usable_tree_count", jsvalue.Num(float64(aggregation.usableCount))),
			p("low_confidence_tree_count", jsvalue.Num(float64(aggregation.lowCount))),
			p("outlier_filtered_tree_count", jsvalue.Num(float64(aggregation.outlierCount))),
			p("rain_suppression", jsvalue.Bool(rainSuppressed)),
			p("recovery_verification", jsvalue.Bool(recovering)),
		))
		if payloadDate == "" {
			payloadDate = date
		}
		log("Zone " + zoneName + " [" + date + "]: " + zoneStress + " → " + final.action)
	}

	status("green", "dot", payloadDate+" — "+strconv.Itoa(len(zones))+" zone(s) v5")
	payload(payloadDate, summary)
	return result, nil
}

// daDay is what every tree of one zone shares.
type daDay struct {
	zoneID                                 float64
	date, start, end, timezone, computedAt string
	calibration                            daCalibration
	weather                                daWeather
}

// daTreeDay computes one tree and stores its baseline while that is incomplete.
func (b *backend) daTreeDay(ctx context.Context, device jsvalue.Value, day daDay, log, warn func(string)) (*daTree, error) {
	p := jsvalue.Property
	deveui, name, isRef := device.Get("deveui"), device.Get("name"), device.Get("is_ref").Truthy()
	eui := deveui.MustString()
	rows, err := b.zoneEnvRows(ctx, "SELECT position_um AS p,recorded_at AS t FROM dendrometer_readings WHERE deveui=? AND recorded_at>=? AND recorded_at<? AND is_valid=1 ORDER BY recorded_at ASC", eui, day.start, day.end)
	if err != nil {
		return nil, err
	}
	raw := make([]daReading, len(rows))
	for i, row := range rows {
		position := row.Get("p")
		raw[i] = daReading{um: position.MustNumber(), null: position.Kind == jsvalue.Null, at: row.Get("t").MustString()}
	}
	count := len(raw)
	quality := "good"
	switch {
	case count < 60:
		quality = "insufficient"
	case count < 80:
		quality = "reduced"
	}
	if count < daMinSamplesDay {
		tree := daUnknownTree(deveui, name, isRef, quality, count)
		tree.qa, tree.confidence, _ = daQAFlags(count, 0, 0, false, jsvalue.Nil())
		return tree, nil
	}
	jumped := daDetectJumps(raw)
	smooth := daSmooth(daRemoveJumps(raw))
	if len(smooth) == 0 {
		tree := daUnknownTree(deveui, name, isRef, "insufficient", 0)
		tree.qa, tree.confidence, _ = daQAFlags(count, 0, 0, jumped, jsvalue.Nil())
		return tree, nil
	}

	extremes := daExtractExtremes(smooth, day.timezone)
	tree := daUnknownTree(deveui, name, isRef, quality, count)
	tree.dMax, tree.dMin = jsvalue.Num(extremes.dMax), jsvalue.Num(extremes.dMin)
	tree.mds = zoneEnvNum(extremes.dMax-extremes.dMin, 0)
	tree.dMaxTime, tree.dMinTime = extremes.maxTime, extremes.minTime
	tree.qa, tree.confidence, tree.low = daQAFlags(count, extremes.predawn, extremes.afternoon, jumped, tree.mds)

	history, err := b.zoneEnvRows(ctx, "SELECT date,d_max_um,d_min_um,mds_um,tgr_um,dr_um,twd_um,twd_night_um,twd_day_um,recovery_ratio,delta_twd_smoothed,twd_episode_active,twd_episode_start,twd_episode_max_um,stress_level,tree_state_v5,low_confidence_day FROM dendrometer_daily WHERE deveui=? AND date<? ORDER BY date DESC LIMIT 365", eui, day.date)
	if err != nil {
		return nil, err
	}
	var sequence []daPoint
	for i := len(history) - 1; i >= 0; i-- {
		dMax, dMin := history[i].Get("d_max_um"), history[i].Get("d_min_um")
		if !zoneEnvNullish(dMax) && !zoneEnvNullish(dMin) {
			sequence = append(sequence, daPoint{dMax.MustNumber(), dMin.MustNumber()})
		}
	}
	sequence = append(sequence, daPoint{extremes.dMax, extremes.dMin})
	envelopes := daComputeEnvelope(sequence, day.calibration.method)
	envelope := envelopes[len(envelopes)-1]
	yesterday := jsvalue.Value{}
	if len(history) > 0 {
		yesterday = history[0]
	}

	baseline, err := b.zoneEnvRow(ctx, "SELECT * FROM dendro_baselines WHERE deveui=?", eui)
	if err != nil {
		return nil, err
	}
	if !baseline.Truthy() {
		baseline = jsvalue.Obj(p("mds_max_reference_um", jsvalue.Nil()), p("baseline_days", jsvalue.Num(0)), p("baseline_complete", jsvalue.Num(0)))
	}
	if !baseline.Get("baseline_complete").Truthy() {
		if baseline, err = b.daBaseline(ctx, baseline, eui, day, log, warn); err != nil {
			return nil, err
		}
	}

	twdNight, twdDay := envelope.twdNight, envelope.twdDay
	mdsRef := baseline.Get("mds_max_reference_um")
	normalized := func(value jsvalue.Value) jsvalue.Value {
		if zoneEnvNullish(value) || !mdsRef.Truthy() || !(mdsRef.MustNumber() > 0) {
			return jsvalue.Nil()
		}
		return zoneEnvNum(value.MustNumber()/mdsRef.MustNumber(), 3)
	}
	// minus is round(a - b, 0), null when either side is.
	minus := func(a, b jsvalue.Value) jsvalue.Value {
		if zoneEnvNullish(a) || zoneEnvNullish(b) {
			return jsvalue.Nil()
		}
		return zoneEnvNum(a.MustNumber()-b.MustNumber(), 0)
	}
	// recent is this day's value and the column of the two days before.
	recent := func(value jsvalue.Value, column string) []jsvalue.Value {
		values := []jsvalue.Value{value}
		for _, row := range history[:min(2, len(history))] {
			values = append(values, row.Get(column))
		}
		return values
	}
	tree.envelopeRef, tree.twdNight, tree.twdDay = envelope.ref, twdNight, twdDay
	tree.twdNormNight, tree.twdNormDay, tree.mdsNorm = normalized(twdNight), normalized(twdDay), normalized(tree.mds)
	tree.tgr = minus(tree.dMax, yesterday.Get("d_max_um"))
	tree.tgrSmoothed = daMeanRounded(recent(tree.tgr, "tgr_um"), 0)
	tree.deltaTwdSmoothed = daDeltaTwdSmoothed(twdNight, yesterday.Get("twd_night_um"),
		recent(jsvalue.Nil(), "delta_twd_smoothed")[1:])
	tree.dr = minus(yesterday.Get("twd_day_um"), twdNight)
	if !zoneEnvNullish(tree.dr) && !zoneEnvNullish(tree.mds) && tree.mds.MustNumber() > daLowSignalUm {
		tree.recoveryRatio = zoneEnvNum(tree.dr.MustNumber()/tree.mds.MustNumber(), 3)
	}
	tree.recoverySmoothed = daMeanRounded(recent(tree.recoveryRatio, "recovery_ratio"), 3)
	tree.rDelta5day = daRDelta5day(tree.dr, tree.mds, history)
	if !zoneEnvNullish(twdNight) && twdNight.MustNumber() > 0 {
		tree.episodeActive = 1
		tree.episodeStart = jsvalue.Str(day.date)
		if yesterday.Truthy() && yesterday.Get("twd_episode_active").MustNumber() == 1 && yesterday.Get("twd_episode_start").Truthy() {
			tree.episodeStart = yesterday.Get("twd_episode_start")
		}
		longest := zoneEnvOr(yesterday.Get("twd_episode_max_um"), jsvalue.Num(0)).MustNumber()
		tree.episodeMax = zoneEnvNum(max(twdNight.MustNumber(), longest), 0)
	}

	vpd := day.weather.vpd
	vpdMax := vpd.Get("vpd_max_kpa")
	haveVPD := vpd.Get("available").Truthy() && !zoneEnvNullish(vpdMax)

	tree.baselineComplete, tree.mdsRef = baseline.Get("baseline_complete"), mdsRef
	tree.r2Baseline = zoneEnvCoalesce(baseline.Get("sd_vpd_r2_baseline"))
	if tree.baselineComplete.Truthy() && !zoneEnvNullish(tree.r2Baseline) {
		pairs, err := b.zoneEnvRows(ctx, "SELECT dd.mds_um,zr.vpd_max_kpa FROM dendrometer_daily dd JOIN zone_daily_recommendations zr ON zr.zone_id=? AND zr.date=dd.date WHERE dd.deveui=? AND dd.date>=date(?,'-13 days') AND dd.date<? AND dd.mds_um IS NOT NULL AND zr.vpd_max_kpa IS NOT NULL ORDER BY dd.date ASC", day.zoneID, eui, day.date, day.date)
		if err != nil {
			warn("Dendro SD-VPD comparison failed: " + err.Error())
		} else {
			if !zoneEnvNullish(tree.mds) && haveVPD {
				pairs = append(pairs, jsvalue.Obj(p("mds_um", tree.mds), p("vpd_max_kpa", vpdMax)))
			}
			if len(pairs) >= 7 {
				var x, y []float64
				for _, pair := range pairs {
					x, y = append(x, pair.Get("vpd_max_kpa").MustNumber()), append(y, pair.Get("mds_um").MustNumber())
				}
				tree.r2Current = daR2(x, y)
				decoupled := !zoneEnvNullish(tree.r2Current) && tree.r2Current.MustNumber() < 0.5*tree.r2Baseline.MustNumber()
				tree.decoupled = jsvalue.Bool(decoupled)
				if decoupled {
					warn("Device " + eui + ": SD-VPD decoupling (r²=" + zoneEnvRound(tree.r2Current, 2).MustString() +
						" vs baseline " + zoneEnvRound(tree.r2Baseline, 2).MustString() + ")")
				}
			}
		}
	}

	if tree.low {
		tree.state = daCarryForward(yesterday)
	} else {
		daytime := 0.0
		if !zoneEnvNullish(twdDay) {
			daytime = twdDay.MustNumber()
		}
		tree.state = daClassifyTwd(daytime, day.weather.phenoMod, day.calibration)
	}
	tree.preVPD = tree.state
	if !tree.low && haveVPD && !zoneEnvNullish(twdNight) && !zoneEnvNullish(mdsRef) {
		demand, deficit, reference := vpdMax.MustNumber(), twdNight.MustNumber(), mdsRef.MustNumber()
		if demand > 2.0 && deficit < reference*0.5 {
			tree.state, tree.adjustment = daAdjustStress(tree.state, -1), jsvalue.Str("vpd_downgrade")
		} else if demand < 1.0 && deficit > reference*0.8 {
			tree.state, tree.adjustment = daAdjustStress(tree.state, 1), jsvalue.Str("vpd_upgrade")
		}
	}
	return tree, nil
}

// daBaseline completes the tree's MDS reference after 14 good days, and stores
// the row either way.
func (b *backend) daBaseline(ctx context.Context, baseline jsvalue.Value, eui string, day daDay, log, warn func(string)) (jsvalue.Value, error) {
	p := jsvalue.Property
	good, err := b.zoneEnvRows(ctx, "SELECT mds_um FROM dendrometer_daily WHERE deveui=? AND date<? AND data_quality IN ('good','reduced') AND mds_um IS NOT NULL AND COALESCE(low_confidence_day,0)=0 ORDER BY date ASC", eui, day.date)
	if err != nil {
		return baseline, err
	}
	store := func(row jsvalue.Value, complete bool, r2, days jsvalue.Value) error {
		return b.daExec(ctx, "INSERT OR REPLACE INTO dendro_baselines(deveui,mds_max_reference_um,mds_mean_um,baseline_days,baseline_complete,sd_vpd_r2_baseline,sd_vpd_n_days,computed_at)VALUES(?,?,?,?,?,?,?,?)",
			eui, daSQLNumber(row.Get("mds_max_reference_um")), daSQLNumber(row.Get("mds_mean_um")), len(good), daFlag(complete),
			daSQLNumber(r2), daSQLNumber(days), day.computedAt)
	}
	if len(good) < 14 {
		baseline.Set(p("baseline_days", jsvalue.Num(float64(len(good)))))
		return baseline, store(baseline, false, zoneEnvOr(baseline.Get("sd_vpd_r2_baseline"), jsvalue.Nil()),
			zoneEnvOr(baseline.Get("sd_vpd_n_days"), jsvalue.Num(0)))
	}
	var values []jsvalue.Value
	var numbers []float64
	for _, row := range good {
		value := row.Get("mds_um")
		values = append(values, value)
		if n := value.MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			numbers = append(numbers, n)
		}
	}
	r2, pairDays := jsvalue.Nil(), 0
	pairs, err := b.zoneEnvRows(ctx, "SELECT zdr.vpd_max_kpa AS v,dd2.mds_um AS m FROM dendrometer_daily dd2 JOIN zone_daily_recommendations zdr ON zdr.zone_id=(SELECT irrigation_zone_id FROM devices WHERE deveui=?) AND zdr.date=dd2.date WHERE dd2.deveui=? AND dd2.date<? AND dd2.mds_um IS NOT NULL AND zdr.vpd_max_kpa IS NOT NULL ORDER BY dd2.date DESC LIMIT 90", eui, eui, day.date)
	if err != nil {
		warn("Dendro baseline VPD failed: " + err.Error())
	} else if len(pairs) >= 7 {
		var x, y []float64
		for _, pair := range pairs {
			x, y = append(x, pair.Get("v").MustNumber()), append(y, pair.Get("m").MustNumber())
		}
		r2, pairDays = daR2(x, y), len(pairs)
	}
	maximum := jsvalue.Nil()
	if len(numbers) > 0 {
		maximum = zoneEnvNum(daPercentile(numbers, 0.9), 0)
	}
	complete := jsvalue.Obj(p("mds_max_reference_um", maximum), p("mds_mean_um", daMeanRounded(values, 0)),
		p("baseline_days", jsvalue.Num(float64(len(good)))), p("baseline_complete", jsvalue.Num(1)),
		p("sd_vpd_r2_baseline", r2), p("sd_vpd_n_days", jsvalue.Num(float64(pairDays))))
	if err := store(complete, true, r2, jsvalue.Num(float64(pairDays))); err != nil {
		return baseline, err
	}
	log("Baseline complete " + eui + ": MDS_ref=" + maximum.MustString() + "µm")
	return complete, nil
}

func (b *backend) daStoreTree(ctx context.Context, tree *daTree, date, computedAt, method string) error {
	n := daSQLNumber
	return b.daExec(ctx, `INSERT INTO dendrometer_daily(deveui,date,d_max_um,d_min_um,mds_um,tgr_um,tgr_smoothed_um,twd_um,dr_um,recovery_delta_um,signal_intensity,stress_level,data_quality,valid_readings_count,computed_at,twd_night_um,twd_day_um,twd_norm_night,twd_norm_day,mds_norm,recovery_ratio,recovery_ratio_smoothed,r_delta_5day,delta_twd_smoothed,d_max_running_um,d_max_time,d_min_time,twd_episode_active,twd_episode_start,twd_episode_max_um,envelope_ref_um,twd_method,confidence_score,qa_flags_json,low_confidence_day,tree_state_v5)VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(deveui,date) DO UPDATE SET d_max_um=excluded.d_max_um,d_min_um=excluded.d_min_um,mds_um=excluded.mds_um,tgr_um=excluded.tgr_um,tgr_smoothed_um=excluded.tgr_smoothed_um,twd_um=excluded.twd_um,dr_um=excluded.dr_um,recovery_delta_um=excluded.recovery_delta_um,signal_intensity=excluded.signal_intensity,stress_level=excluded.stress_level,data_quality=excluded.data_quality,valid_readings_count=excluded.valid_readings_count,computed_at=excluded.computed_at,twd_night_um=excluded.twd_night_um,twd_day_um=excluded.twd_day_um,twd_norm_night=excluded.twd_norm_night,twd_norm_day=excluded.twd_norm_day,mds_norm=excluded.mds_norm,recovery_ratio=excluded.recovery_ratio,recovery_ratio_smoothed=excluded.recovery_ratio_smoothed,r_delta_5day=excluded.r_delta_5day,delta_twd_smoothed=excluded.delta_twd_smoothed,d_max_running_um=excluded.d_max_running_um,d_max_time=excluded.d_max_time,d_min_time=excluded.d_min_time,twd_episode_active=excluded.twd_episode_active,twd_episode_start=excluded.twd_episode_start,twd_episode_max_um=excluded.twd_episode_max_um,envelope_ref_um=excluded.envelope_ref_um,twd_method=excluded.twd_method,confidence_score=excluded.confidence_score,qa_flags_json=excluded.qa_flags_json,low_confidence_day=excluded.low_confidence_day,tree_state_v5=excluded.tree_state_v5,sync_version=dendrometer_daily.sync_version+1`,
		daSQLText(tree.deveui), date, n(tree.dMax), n(tree.dMin), n(tree.mds), n(tree.tgr), n(tree.tgrSmoothed), n(tree.twdNight),
		n(tree.dr), n(tree.rDelta5day), n(tree.signal), tree.state, tree.quality, tree.validCount, computedAt, n(tree.twdNight),
		n(tree.twdDay), n(tree.twdNormNight), n(tree.twdNormDay), n(tree.mdsNorm), n(tree.recoveryRatio), n(tree.recoverySmoothed),
		n(tree.rDelta5day), n(tree.deltaTwdSmoothed), n(tree.envelopeRef), daSQLText(tree.dMaxTime), daSQLText(tree.dMinTime),
		tree.episodeActive, daSQLText(tree.episodeStart), n(tree.episodeMax), n(tree.envelopeRef), method,
		n(jsvalue.Num(tree.confidence)), daJSONText(tree.qa), daFlag(tree.low), tree.state)
}

// daJSONText stringifies the flags object, which holds only booleans and one
// finite number.
func daJSONText(v jsvalue.Value) string {
	data, _ := jsvalue.Stringify(v)
	return string(data)
}

// daRecommendation is the recommendation_json document.
func daRecommendation(zoneID float64, date string, trees, monitored []*daTree, aggregation daAggregation, schedule jsvalue.Value,
	final daDecision, weather daWeather, rainSuppressed, recovering bool, rawDecision, rawEvidence jsvalue.Value) jsvalue.Value {
	p := jsvalue.Property
	number := func(n int) jsvalue.Value { return jsvalue.Num(float64(n)) }
	items := make([]jsvalue.Value, 0, len(trees))
	for _, tree := range trees {
		items = append(items, jsvalue.Obj(
			p("device_eui", tree.deveui),
			p("name", tree.name),
			p("is_reference", jsvalue.Bool(tree.isRef)),
			p("twd_night_um", tree.twdNight),
			p("twd_day_um", tree.twdDay),
			p("twd_norm_night", tree.twdNormNight),
			p("mds_norm", tree.mdsNorm),
			p("recovery_ratio_smoothed", tree.recoverySmoothed),
			p("stress_level_pre_vpd", jsvalue.Str(tree.preVPD)),
			p("stress_level", jsvalue.Str(tree.state)),
			p("tree_state_v5", jsvalue.Str(tree.state)),
			p("stress_adjustment", tree.adjustment),
			p("data_quality", jsvalue.Str(tree.quality)),
			p("baseline_complete", tree.baselineComplete),
			p("mds_ref_um", tree.mdsRef),
			p("confidence_score", jsvalue.Num(tree.confidence)),
			p("low_confidence_day", jsvalue.Num(daFlag(tree.low))),
			p("sd_vpd_r2_baseline", tree.r2Baseline),
			p("sd_vpd_r2_current", tree.r2Current),
			p("sd_vpd_decoupled", tree.decoupled),
		))
	}
	downgraded, upgraded, comparable, decoupled := 0, 0, 0, 0
	var baselines, currents []jsvalue.Value
	for _, tree := range monitored {
		if tree.adjustment.Kind == jsvalue.String {
			switch tree.adjustment.MustString() {
			case "vpd_downgrade":
				downgraded++
			case "vpd_upgrade":
				upgraded++
			}
		}
		if !zoneEnvNullish(tree.r2Baseline) && !zoneEnvNullish(tree.r2Current) {
			comparable++
			baselines, currents = append(baselines, tree.r2Baseline), append(currents, tree.r2Current)
			if tree.decoupled.Truthy() {
				decoupled++
			}
		}
	}
	coupling := "insufficient_data"
	switch {
	case decoupled > 0:
		coupling = "decoupled"
	case comparable > 0:
		coupling = "coupled"
	}
	return jsvalue.Obj(
		p("zone_id", jsvalue.Str(jsnum.String(zoneID))),
		p("date", jsvalue.Str(date)),
		p("trees", jsvalue.Arr(items...)),
		p("zone_stress", jsvalue.Str(aggregation.stress)),
		p("usable_tree_count", number(aggregation.usableCount)),
		p("low_confidence_tree_count", number(aggregation.lowCount)),
		p("outlier_filtered_tree_count", number(aggregation.outlierCount)),
		p("zone_confidence_score", aggregation.confidence),
		p("schedule_trigger_metric", zoneEnvOr(schedule.Get("trigger_metric"), jsvalue.Nil())),
		p("schedule_threshold_kpa", zoneEnvCoalesce(schedule.Get("threshold_kpa"))),
		p("action", jsvalue.Str(final.action)),
		p("reasoning", jsvalue.Str(final.reasoning)),
		p("vpd", weather.observedVPD),
		p("weather_control", weather.control),
		p("vpd_override_summary", jsvalue.Obj(p("downgraded_tree_count", number(downgraded)), p("upgraded_tree_count", number(upgraded)))),
		p("sd_vpd_summary", jsvalue.Obj(
			p("status", jsvalue.Str(coupling)),
			p("baseline_r2", daMeanRounded(baselines, 3)),
			p("rolling_14d_r2", daMeanRounded(currents, 3)),
			p("comparable_tree_count", number(comparable)),
			p("decoupled_tree_count", number(decoupled)),
		)),
		p("rain", weather.rain),
		p("rain_suppression_active", jsvalue.Num(daFlag(rainSuppressed))),
		p("recovery_verification_active", jsvalue.Num(daFlag(recovering))),
		p("raw_decision", rawDecision),
		p("raw_evidence", rawEvidence),
	)
}
