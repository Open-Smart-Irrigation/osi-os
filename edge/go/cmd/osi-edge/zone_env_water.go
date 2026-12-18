package main

// The Water tab: buildWaterEnvironment and buildWaterHistory, the advice rain
// of osi-rain.resolveAdviceRain (read-only), and the estimated irrigation of
// run-projection.loadEstimatedIrrigationByLocalDate.

import (
	"context"
	"math"
	"slices"
	"sort"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// zoneEnvDayStart is the first instant of the local date, which a DST change
// at midnight can move off 00:00.
func zoneEnvDayStart(date time.Time, loc *time.Location) time.Time {
	target := date.Format("2006-01-02")
	low := date.Add(-15 * time.Hour)
	return low.Add(time.Duration(sort.Search(30*3600, func(s int) bool {
		return low.Add(time.Duration(s)*time.Second).In(loc).Format("2006-01-02") >= target
	})) * time.Second)
}

type zoneEnvProvider struct {
	amount, covered, expected float64
}

// zoneEnvProviderRain is providerRainToday: elapsed end-stamped Open-Meteo
// hours of the farm day, nil when the cached forecast supports none.
func zoneEnvProviderRain(forecast jsvalue.Value, timezone, today string, now time.Time) *zoneEnvProvider {
	if forecast.Get("source").MustString() != "open_meteo" || forecast.Get("hours").Kind != jsvalue.Array {
		return nil
	}
	observed, ok := zoneEnvMs(forecast.Get("observedAt"))
	date, err := time.Parse("2006-01-02", today)
	if !forecast.Get("observedAt").Truthy() || !ok || err != nil {
		return nil
	}
	loc := jstimezone.Location(timezone)
	start := float64(zoneEnvDayStart(date, loc).UnixMilli())
	end := float64(zoneEnvDayStart(date.AddDate(0, 0, 1), loc).UnixMilli())
	nowMs := float64(now.UnixMilli())
	cutoff := min(nowMs, observed, end)
	// The number of one-hour slots needed to reach now.
	expected := min((end-start)/3600000, math.Ceil(max(0, nowMs-start)/3600000))
	if end <= start || cutoff <= start || expected <= 0 {
		return nil
	}
	seen := map[float64]bool{}
	amount := 0.0
	for _, hour := range forecast.Get("hours").List {
		if !hour.Get("time").Truthy() {
			continue
		}
		at, ok := zoneEnvMs(hour.Get("time"))
		rain, rainOK := zoneEnvNumber(hour.Get("rainMm"))
		if !ok || !rainOK || rain < 0 || math.Mod(at-start, 3600000) != 0 || at-3600000 < start || at > cutoff || at > end || seen[at] {
			continue
		}
		seen[at] = true
		amount += rain
	}
	if len(seen) == 0 {
		return nil
	}
	return &zoneEnvProvider{zoneEnvRounded(amount, 2), min(expected, float64(len(seen))), expected}
}

// zoneEnvGaugeRain is resolveRainTodayMm: an exact zero counts only while a
// rain-measuring device is configured.
func zoneEnvGaugeRain(row jsvalue.Value, gaugePresent bool) (float64, bool) {
	mm, ok := zoneEnvNumber(row.Get("rainfall_mm"))
	if !ok {
		return 0, false
	}
	if source := row.Get("rain_source"); !zoneEnvNullish(source) {
		switch jsvalue.Lower(jsvalue.Trim(source.MustString())) {
		case "aquascope_lorain", "sensecap_s2120", "local_gauge":
		default:
			return 0, false
		}
	}
	if mm == 0 && !gaugePresent {
		return 0, false
	}
	return zoneEnvRounded(mm, 2), true
}

// zoneEnvGaugeState is selectZoneGauge's state and selected DevEUI (null unless
// "selected") for a day without a rain row: the current candidates plus gauges
// whose observations of the day were received under this zone.
func (b *backend) zoneEnvGaugeState(ctx context.Context, id float64, timezone, today string) (string, jsvalue.Value, error) {
	candidates, err := zoneRainCandidates(ctx, b.db, id)
	if err != nil {
		return "", jsvalue.Value{}, err
	}
	date, err := time.Parse("2006-01-02", today)
	if err != nil {
		return "", jsvalue.Value{}, err
	}
	loc := jstimezone.Location(timezone)
	start := jsdate.ISOString(zoneEnvDayStart(date, loc))
	end := jsdate.ISOString(zoneEnvDayStart(date.AddDate(0, 0, 1), loc))
	observed, err := b.zoneEnvRows(ctx, `SELECT DISTINCT d.deveui, d.type_id FROM devices d
		CROSS JOIN rain_observations o ON o.deveui = d.deveui AND o.received_at >= ? AND o.received_at < ?
		WHERE d.deleted_at IS NULL AND ((d.type_id IN ('AQUASCOPE_LORAIN','SENSECAP_S2120') AND o.status = 'accepted')
		OR (d.type_id = 'DRAGINO_LSN50' AND o.instrument_type = 'DRAGINO_LSN50' AND json_extract(o.config_json, '$.rain_gauge_enabled') = 1))
		AND (o.zone_id = ? OR CASE WHEN json_valid(o.config_json) THEN EXISTS (SELECT 1 FROM json_each(o.config_json, '$.zones') j WHERE j.value = ?) ELSE 0 END)`,
		start, end, id, id)
	if err != nil {
		return "", jsvalue.Value{}, err
	}
	for _, row := range observed {
		eui := zoneRainEUI(storedOfJS(row.Get("deveui")))
		if !slices.ContainsFunc(candidates, func(c zoneRainCandidate) bool { return c.eui == eui }) {
			candidates = append(candidates, zoneRainCandidate{eui: eui})
		}
	}
	choice, err := b.zoneEnvRow(ctx, "SELECT selected_deveui FROM zone_rain_source WHERE zone_id = ?", id)
	if err != nil {
		return "", jsvalue.Value{}, err
	}
	state, selected, _, _ := zoneRainSelection(candidates, zoneRainEUI(storedOfJS(choice.Get("selected_deveui"))))
	return state, selected, nil
}

type zoneEnvRain struct {
	amount, lowerBound, coverage jsvalue.Value
	source                       string
	reasons                      []jsvalue.Value
}

func (r *zoneEnvRain) reason(values ...string) {
	for _, value := range values {
		if !slices.ContainsFunc(r.reasons, func(v jsvalue.Value) bool { return v.MustString() == value }) {
			r.reasons = append(r.reasons, jsvalue.Str(value))
		}
	}
}

// zoneEnvAdviceRain takes, in order: the certified local day, the local lower
// bound (never the amount), provider rain, unknown.
func (b *backend) zoneEnvAdviceRain(ctx context.Context, id float64, timezone, today string, forecast jsvalue.Value, gaugePresent bool, now time.Time) (zoneEnvRain, error) {
	out := zoneEnvRain{amount: jsvalue.Nil(), lowerBound: jsvalue.Nil(), coverage: jsvalue.Str("unknown"), source: "none"}
	row, err := b.zoneEnvRow(ctx, `SELECT rainfall_mm, rain_source, rain_coverage, rain_selected_deveui, rain_policy_version,
		rain_quality_reasons, rain_received_mm FROM zone_daily_environment WHERE zone_id = ? AND date = ?`, id, today)
	if err != nil {
		return out, err
	}
	stored := func() {
		raw := zoneEnvOr(row.Get("rain_quality_reasons"), jsvalue.Str("[]"))
		parsed, err := jsvalue.Parse([]byte(storedOfJS(raw).jsString()))
		if err != nil {
			out.reason("quality_reasons_unreadable")
			return
		}
		if parsed.Kind == jsvalue.Array {
			for _, value := range parsed.List {
				out.reason(value.MustString())
			}
		}
	}
	if row.Truthy() && zoneEnvNullish(row.Get("rain_policy_version")) {
		stored()
		out.reason("legacy_row")
		if mm, ok := zoneEnvGaugeRain(row, gaugePresent); ok {
			out.amount, out.coverage, out.source = jsvalue.Num(mm), jsvalue.Str("legacy_unvalidated"), "local_gauge"
		}
	} else {
		selected := false
		if row.Truthy() {
			stored()
			selected = row.Get("rain_selected_deveui").Truthy()
		} else {
			state, _, err := b.zoneEnvGaugeState(ctx, id, timezone, today)
			if err != nil {
				return out, err
			}
			switch state {
			case "selected":
				selected = true
			case "ambiguous":
				out.reason("gauge_ambiguous")
			default:
				out.reason("no_gauge")
			}
		}
		coverage := "unknown"
		switch c := row.Get("rain_coverage").MustString(); c {
		case "complete", "complete_so_far", "partial":
			coverage = c
		}
		rainfall, haveRainfall := zoneEnvNumber(row.Get("rainfall_mm"))
		received, haveReceived := zoneEnvNumber(row.Get("rain_received_mm"))
		switch {
		case selected && coverage == "complete" && haveRainfall:
			out.amount, out.coverage, out.source = jsvalue.Num(rainfall), jsvalue.Str("complete"), "local_gauge"
		case selected && coverage == "complete_so_far" && haveReceived:
			// The row queried is always today's.
			out.amount, out.coverage, out.source = jsvalue.Num(received), jsvalue.Str(coverage), "local_gauge"
		case selected:
			if coverage == "partial" {
				out.reason("local_partial")
			} else {
				out.reason("local_unknown")
			}
			if haveReceived {
				out.lowerBound = jsvalue.Num(received)
			}
		}
	}
	if out.amount.Kind == jsvalue.Null {
		if provider := zoneEnvProviderRain(forecast, timezone, today, now); provider != nil {
			out.amount, out.coverage, out.source = jsvalue.Num(provider.amount), jsvalue.Str("complete"), "open_meteo"
			if provider.covered < provider.expected {
				out.coverage = jsvalue.Str("partial")
				out.reason("provider_partial")
			}
		} else {
			out.reason("rain_unknown")
		}
	}
	return out, nil
}

// zoneEnvIrrigation is liters per zone-local date from actuation estimates.
func (b *backend) zoneEnvIrrigation(ctx context.Context, id float64, zone jsvalue.Value, start, end string, now time.Time) (map[string]float64, error) {
	rows, err := b.zoneEnvRows(ctx, `SELECT commanded_at,estimated_gross_liters,command_id,transport_json FROM valve_actuation_expectations
		WHERE zone_id=? AND estimated_gross_liters IS NOT NULL
		AND COALESCE(reconciliation_state,'') NOT IN ('CANCELLED','STALE_NO_OBSERVATION')
		AND commanded_at >= ? AND commanded_at < ?`,
		id, zoneEnvAddDays(start, -1)+"T00:00:00.000Z", zoneEnvAddDays(end, 2)+"T00:00:00.000Z")
	if err != nil {
		return nil, err
	}
	totals := map[string]float64{}
	for _, row := range rows {
		actuation := recentActuationRow{command: storedOfJS(row.Get("command_id")), transport: storedOfJS(row.Get("transport_json"))}
		if actuation.reportOnly() {
			continue
		}
		date := zoneEnvLocalDate(row.Get("commanded_at"), zone.Get("timezone"), now)
		if date == "" || date < start || date > end {
			continue
		}
		if liters, ok := zoneEnvNumber(row.Get("estimated_gross_liters")); ok {
			totals[date] = zoneEnvRounded(totals[date]+liters, 2)
		}
	}
	return totals, nil
}

// zoneEnvNetMm is toEffectiveIrrigationMm.
func zoneEnvNetMm(liters float64, zone jsvalue.Value) jsvalue.Value {
	area, haveArea := zoneEnvNumber(zone.Get("area_m2"))
	efficiency, haveEfficiency := zoneEnvNumber(zone.Get("irrigation_efficiency_pct"))
	if !haveArea || !haveEfficiency || area <= 0 || efficiency <= 0 {
		return jsvalue.Nil()
	}
	return zoneEnvNum(liters*(efficiency/100)/area, 2)
}

// zoneEnvSumMm is the rounded sum, null when either part is unknown.
func zoneEnvSumMm(a, b jsvalue.Value) jsvalue.Value {
	if a.Kind != jsvalue.Number || b.Kind != jsvalue.Number {
		return jsvalue.Nil()
	}
	return zoneEnvNum(a.Num+b.Num, 2)
}

func zoneEnvByDate(rows []jsvalue.Value) map[string]jsvalue.Value {
	out := map[string]jsvalue.Value{}
	for _, row := range rows {
		if row.Get("date").Truthy() {
			out[row.Get("date").MustString()] = row
		}
	}
	return out
}

// zoneEnvDaily is buildWaterHistory with buildWaterDaily: seven days ending
// today. A day without a rain row is null, never 0.
func (b *backend) zoneEnvDaily(ctx context.Context, id float64, zone jsvalue.Value, today string, needed, current jsvalue.Value, gaugePresent bool, now time.Time) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	start := zoneEnvAddDays(today, -6)
	where := " WHERE zone_id=? AND date >= ? AND date <= ?"
	envRows, err := b.zoneEnvRows(ctx, "SELECT date,rainfall_mm,flow_liters,rain_source,rain_coverage,rain_policy_version,rain_received_mm FROM zone_daily_environment"+where+" ORDER BY date ASC", id, start, today)
	if err != nil {
		return none, err
	}
	agronomyRows, err := b.zoneEnvRows(ctx, "SELECT date,et0_mm,et0_source,et0_tier,et0_station_id,kc,kc_source,crop_type,phenological_stage,stage_overrun,etc_mm,hours_present,expected_hours,null_reason FROM zone_daily_agronomy"+where, id, start, today)
	if err != nil {
		return none, err
	}
	stations, err := b.zoneEnvRows(ctx, "SELECT deveui,name FROM devices WHERE deveui IN (SELECT et0_station_id FROM zone_daily_agronomy"+where+")", id, start, today)
	if err != nil {
		return none, err
	}
	names := map[string]jsvalue.Value{}
	for _, station := range stations {
		names[station.Get("deveui").MustString()] = station.Get("name")
	}
	estimated, err := b.zoneEnvIrrigation(ctx, id, zone, start, today, now)
	if err != nil {
		return none, err
	}
	env, agronomy := zoneEnvByDate(envRows), zoneEnvByDate(agronomyRows)

	p := jsvalue.Property
	var days []jsvalue.Value
	for date := start; date != "" && date <= today; date = zoneEnvAddDays(date, 1) {
		row := env[date]
		rain, coverage, received := jsvalue.Nil(), jsvalue.Value{}, jsvalue.Nil()
		if !row.Truthy() || zoneEnvNullish(row.Get("rain_policy_version")) {
			if mm, ok := zoneEnvGaugeRain(row, gaugePresent); ok {
				rain = jsvalue.Num(mm)
			}
		} else {
			// Only a day the selected gauge certified counts.
			coverage = zoneEnvOr(zoneEnvTrim(row.Get("rain_coverage")), jsvalue.Str("unknown"))
			amount, haveAmount := zoneEnvNumber(row.Get("rainfall_mm"))
			got, haveGot := zoneEnvNumber(row.Get("rain_received_mm"))
			switch {
			case coverage.MustString() == "complete" && haveAmount:
				rain = zoneEnvNum(amount, 2)
			case coverage.MustString() == "complete_so_far" && date == today && haveGot:
				rain = zoneEnvNum(got, 2)
			case haveGot:
				received = zoneEnvNum(got, 2)
			}
		}
		measured := 0.0
		if flow, ok := zoneEnvNumber(row.Get("flow_liters")); ok {
			measured = zoneEnvRounded(flow, 2)
		}
		estimate := zoneEnvRounded(estimated[date], 2)
		measuredNet, estimatedNet := zoneEnvNetMm(measured, zone), zoneEnvNetMm(estimate, zone)
		day := jsvalue.Obj(
			p("date", jsvalue.Str(date)),
			p("rainMm", rain),
			p("irrigationLiters", jsvalue.Num(measured)),
			p("irrigationNetMm", measuredNet),
			p("measuredIrrigationLiters", jsvalue.Num(measured)),
			p("estimatedIrrigationLiters", jsvalue.Num(estimate)),
			p("measuredIrrigationNetMm", measuredNet),
			p("estimatedIrrigationNetMm", estimatedNet),
			p("totalWaterMm", zoneEnvSumMm(rain, measuredNet)),
			p("estimatedTotalWaterMm", zoneEnvSumMm(rain, estimatedNet)),
		)
		if coverage.Truthy() {
			day.Set(p("rainCoverage", coverage))
			day.Set(p("rainReceivedMm", received))
		}
		var demand []jsvalue.Field
		if date == today {
			demandSource, nullReason := jsvalue.Str("forecast"), jsvalue.Nil()
			if needed.Kind == jsvalue.Null {
				demandSource, nullReason = jsvalue.Nil(), jsvalue.Str("demand_unknown")
			}
			overrun := jsvalue.Nil()
			if value := current.Get("stageOverrun"); value.Kind == jsvalue.Boolean {
				overrun = value
			}
			demand = []jsvalue.Field{
				p("demandMm", zoneEnvRound(needed, 2)), p("demandSource", demandSource),
				p("et0Mm", zoneEnvRound(current.Get("referenceEt0MmDay"), 2)), p("et0Source", jsvalue.Nil()), p("et0Tier", jsvalue.Nil()),
				p("et0StationId", jsvalue.Nil()), p("et0StationName", jsvalue.Nil()),
				p("kc", zoneEnvRound(current.Get("cropCoefficientKc"), 2)), p("kcSource", zoneEnvTrim(current.Get("cropCoefficientSource"))),
				p("cropType", zoneEnvTrim(current.Get("cropId"))), p("phenologicalStage", zoneEnvTrim(current.Get("stage"))),
				p("stageOverrun", overrun), p("demandComputedBy", jsvalue.Nil()),
				p("hoursPresent", jsvalue.Nil()), p("expectedHours", jsvalue.Nil()), p("nullReason", nullReason),
			}
		} else {
			a := agronomy[date]
			// A column of the stored snapshot, null without a row.
			column := func(name string) jsvalue.Value { return zoneEnvCoalesce(a.Get(name)) }
			computed, computedBy := jsvalue.Nil(), jsvalue.Nil()
			if column("etc_mm").Kind != jsvalue.Null {
				computed, computedBy = jsvalue.Str("calculated"), jsvalue.Str("edge")
			}
			station := zoneEnvOr(a.Get("et0_station_id"), jsvalue.Nil())
			stationName := jsvalue.Nil()
			if station.Truthy() {
				stationName = zoneEnvOr(names[station.MustString()], station)
			}
			overrun := jsvalue.Nil()
			if value := column("stage_overrun"); value.Kind != jsvalue.Null {
				overrun = jsvalue.Bool(value.MustNumber() == 1)
			}
			demand = []jsvalue.Field{
				p("demandMm", column("etc_mm")), p("demandSource", computed),
				p("et0Mm", column("et0_mm")), p("et0Source", column("et0_source")), p("et0Tier", column("et0_tier")),
				p("et0StationId", station), p("et0StationName", stationName),
				p("kc", column("kc")), p("kcSource", column("kc_source")), p("cropType", column("crop_type")), p("phenologicalStage", column("phenological_stage")),
				p("stageOverrun", overrun),
				p("demandComputedBy", computedBy),
				p("hoursPresent", column("hours_present")), p("expectedHours", column("expected_hours")), p("nullReason", column("null_reason")),
			}
		}
		for _, field := range demand {
			day.Set(field)
		}
		days = append(days, day)
	}
	return jsvalue.Arr(days...), nil
}

// zoneEnvHealth is buildSensorHealth.
func zoneEnvHealth(rows []jsvalue.Value, local jsvalue.Value) (jsvalue.Value, bool) {
	p := jsvalue.Property
	var warnings []jsvalue.Value
	warn := func(text string) {
		if !slices.ContainsFunc(warnings, func(v jsvalue.Value) bool { return v.MustString() == text }) {
			warnings = append(warnings, jsvalue.Str(text))
		}
	}
	switch stale := local.Get("staleSensorCount").Num; {
	case stale == 1:
		warn("1 sensor is stale")
	case stale > 1:
		warn(jsvalue.Num(stale).MustString() + " sensors are stale")
	}
	gauge, flow := false, false
	for _, row := range rows {
		for _, counter := range []struct{ column, label string }{{"rain_delta_status", "Rain gauge"}, {"flow_delta_status", "Flow meter"}} {
			status := zoneEnvString(row.Get(counter.column))
			switch jsvalue.Lower(status) {
			case "", "ok":
			case "first_sample", "cumulative_baseline":
				warn(counter.label + " is waiting for the next reading")
			case "intensity_only":
				warn(counter.label + " reported intensity only; the rain amount for this interval is unknown")
			case "counter_reset":
				warn(counter.label + " restarted; today's total may be incomplete")
			case "duplicate_timestamp":
				warn(counter.label + " reported a duplicate reading")
			case "out_of_order":
				warn(counter.label + " reported an out-of-order reading")
			default:
				warn(counter.label + " status: " + status)
			}
		}
		switch zoneEnvString(row.Get("type_id")) {
		case "SENSECAP_S2120", "AQUASCOPE_LORAIN":
			gauge = true
		}
		gauge = gauge || row.Get("rain_gauge_enabled").MustNumber() == 1
		flow = flow || row.Get("flow_meter_enabled").MustNumber() == 1
	}
	return jsvalue.Obj(
		p("sensorCount", local.Get("sensorCount")),
		p("freshSensorCount", local.Get("freshSensorCount")),
		p("staleSensorCount", local.Get("staleSensorCount")),
		p("rainGaugePresent", jsvalue.Bool(gauge)),
		p("flowMeterPresent", jsvalue.Bool(flow)),
		p("warnings", jsvalue.Arr(warnings...)),
	), gauge
}

// zoneEnvAction is resolveWaterAction with the 'warn' rain-unknown policy.
func zoneEnvAction(today string, recommendation, balance, forecast, demand, irrigationNet jsvalue.Value, rainKnown bool) jsvalue.Value {
	p := jsvalue.Property
	date := jsvalue.Str(today)
	if recommendation.Truthy() {
		return jsvalue.Obj(
			p("code", zoneEnvTrim(recommendation.Get("irrigation_action"))),
			p("source", jsvalue.Str("dendro")),
			p("reasonCode", jsvalue.Nil()),
			p("reasoning", zoneEnvTrim(recommendation.Get("action_reasoning"))),
			p("recommendationDate", zoneEnvOr(zoneEnvTrim(recommendation.Get("date")), date)),
		)
	}
	answer := func(code jsvalue.Value, source, reason string) jsvalue.Value {
		return jsvalue.Obj(p("code", code), p("source", jsvalue.Str(source)),
			p("reasonCode", jsvalue.Str(reason)), p("recommendationDate", date))
	}
	insufficient := func(reason string) jsvalue.Value { return answer(jsvalue.Nil(), "insufficient_data", reason) }
	heuristic := func(code, reason string) jsvalue.Value { return answer(jsvalue.Str(code), "heuristic", reason) }
	verdict := func(value float64) (string, string) {
		if value >= 0 {
			return "delay_irrigation", "supply_covers_demand"
		}
		rain, ok := zoneEnvNumber(forecast)
		switch {
		case !ok:
			return "", "forecast_unknown"
		case rain >= -value:
			return "delay_irrigation", "forecast_rain_covers_demand"
		case value <= -1:
			return "irrigate_today", "demand_exceeds_supply"
		}
		return "monitor_today", "balance_neutral"
	}
	value, known := zoneEnvNumber(balance)
	irrigation, haveIrrigation := zoneEnvNumber(irrigationNet)
	need, haveNeed := zoneEnvNumber(demand)
	if !known && !rainKnown && haveIrrigation && haveNeed {
		// The balance at zero rain is a lower bound on the real one.
		if code, _ := verdict(zoneEnvRounded(irrigation-need, 2)); code != "" {
			return heuristic(code, "rain_unknown")
		}
		return insufficient("rain_unknown")
	}
	if !known {
		if !haveNeed {
			return insufficient("demand_unknown")
		}
		return insufficient("balance_unknown")
	}
	code, reason := verdict(value)
	if code == "" {
		return insufficient(reason)
	}
	return heuristic(code, reason)
}

func (b *backend) zoneEnvWater(ctx context.Context, id float64, zone jsvalue.Value, devices []jsvalue.Value,
	local, agronomic, forecast, forecastPayload jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	today := zoneEnvToday(zone, now)
	environment, err := b.zoneEnvRow(ctx, "SELECT date,rainfall_mm,flow_liters,rain_source,computed_at FROM zone_daily_environment WHERE zone_id=? AND date=? LIMIT 1", id, today)
	if err != nil {
		return none, err
	}
	recommendation, err := b.zoneEnvRow(ctx, "SELECT date,irrigation_action,action_reasoning,computed_at FROM zone_daily_recommendations WHERE zone_id=? AND date=? LIMIT 1", id, today)
	if err != nil {
		return none, err
	}
	estimated, err := b.zoneEnvIrrigation(ctx, id, zone, today, today, now)
	if err != nil {
		return none, err
	}
	health, gaugePresent := zoneEnvHealth(devices, local)
	rain, err := b.zoneEnvAdviceRain(ctx, id, zoneEnvTimezone(zone.Get("timezone")), today, forecastPayload, gaugePresent, now)
	if err != nil {
		return none, err
	}
	rainToday := zoneEnvRound(rain.amount, 2)
	measured := 0.0
	if flow, ok := zoneEnvNumber(environment.Get("flow_liters")); ok {
		measured = zoneEnvRounded(flow, 2)
	}
	estimate := zoneEnvRounded(estimated[today], 2)
	measuredNet, estimatedNet := zoneEnvNetMm(measured, zone), zoneEnvNetMm(estimate, zone)
	current := agronomic.Get("current")
	needed := jsvalue.Nil()
	if n, ok := zoneEnvNumber(current.Get("etcMmDay")); ok {
		needed = jsvalue.Num(n)
	}
	balance := jsvalue.Nil()
	if rainToday.Kind == jsvalue.Number && measuredNet.Kind == jsvalue.Number && needed.Kind == jsvalue.Number {
		balance = zoneEnvNum(rainToday.Num+measuredNet.Num-needed.Num, 2)
	}
	next24h := jsvalue.Nil()
	if n, ok := zoneEnvNumber(forecast.Get("rainFocus").Get("totalNext24hMm")); ok {
		next24h = jsvalue.Num(n)
	}

	status, source := "unknown", jsvalue.Nil()
	forecastObserved := jsvalue.Nil()
	if rainToday.Kind != jsvalue.Null {
		status, source = "observed", jsvalue.Str("weather_service")
		if rain.source == "local_gauge" {
			source = jsvalue.Str("gauge")
		}
	}
	if rain.amount.Kind != jsvalue.Null && rain.source != "local_gauge" && forecastPayload.Truthy() {
		forecastObserved = forecastPayload.Get("observedAt")
	}
	observedAt := zoneEnvMaxInstant(zoneEnvMaxInstant(zoneEnvMaxInstant(local.Get("observedAt"),
		environment.Get("computed_at")), recommendation.Get("computed_at")), forecastObserved)

	daily, err := b.zoneEnvDaily(ctx, id, zone, today, zoneEnvRound(needed, 2), current, gaugePresent, now)
	if err != nil {
		return none, err
	}
	nullableNumber := func(v jsvalue.Value) jsvalue.Value {
		if n, ok := zoneEnvNumber(v); ok {
			return jsvalue.Num(n)
		}
		return jsvalue.Nil()
	}
	p := jsvalue.Property
	return jsvalue.Obj(
		p("available", jsvalue.Bool(environment.Truthy() || estimate > 0 || local.Get("available").Truthy() ||
			current.Truthy() || forecast.Get("available").Truthy())),
		p("observedAt", observedAt),
		p("areaM2", nullableNumber(zone.Get("area_m2"))),
		p("irrigationEfficiencyPct", nullableNumber(zone.Get("irrigation_efficiency_pct"))),
		p("rainTodayMm", rainToday),
		p("rainTodayStatus", jsvalue.Str(status)),
		p("rainSource", source),
		p("rainTodayCoverage", rain.coverage),
		p("rainTodayReceivedMm", rain.lowerBound),
		p("rainTodayReasons", jsvalue.Arr(rain.reasons...)),
		p("irrigationTodayLiters", jsvalue.Num(measured)),
		p("irrigationTodayNetMm", measuredNet),
		p("irrigationTodayMeasuredLiters", jsvalue.Num(measured)),
		p("irrigationTodayEstimatedLiters", jsvalue.Num(estimate)),
		p("measuredIrrigationNetMm", measuredNet),
		p("estimatedIrrigationNetMm", estimatedNet),
		p("waterNeededTodayMm", zoneEnvRound(needed, 2)),
		p("balanceTodayMm", balance),
		p("next24hRainMm", zoneEnvRound(next24h, 2)),
		p("action", zoneEnvAction(today, recommendation, balance, next24h, needed, measuredNet, rainToday.Kind != jsvalue.Null)),
		p("todayDate", jsvalue.Str(today)),
		p("daily", daily),
		p("sensorHealth", health),
	), nil
}
