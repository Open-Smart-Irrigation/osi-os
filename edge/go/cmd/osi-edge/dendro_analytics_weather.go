package main

// osi-dendro-analytics/weather-inputs.js at 86d3e16c: local sensors, the
// provider day (dendro_analytics_provider.go), the provider values already
// stored for it and osi-rain.resolveAdviceRain.

import (
	"context"
	"math"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

const daProviderSetting = "dendro_provider_irrigation_enabled"

func daProviderSource(v jsvalue.Value) bool {
	if v.Kind != jsvalue.String {
		return false
	}
	switch v.MustString() {
	case "open_meteo", "openagri", "provider":
		return true
	}
	return false
}

// daAdvice is the answer of resolveAdviceRain.
type daAdvice struct {
	amount, lowerBound, deveui, covered, expected jsvalue.Value
	coverage, source                              string
	reasons                                       []string
}

func (a *daAdvice) reason(values ...string) {
	for _, value := range values {
		if !slices.Contains(a.reasons, value) {
			a.reasons = append(a.reasons, value)
		}
	}
}

// daProviderRain is the provider tier: the fetched amount of the farm day, else
// the one already stored for it.
type daProviderRain struct {
	amount, hours jsvalue.Value
	source        string
	dayHours      float64
}

// daAdviceRain is resolveAdviceRain: the certified local day, the local lower
// bound (never the amount), provider rain, unknown. A legacy row counts only a
// positive amount. It reads only.
func (b *backend) daAdviceRain(ctx context.Context, zoneID float64, date string, provider *daProviderRain, now time.Time) (daAdvice, error) {
	out := daAdvice{amount: jsvalue.Nil(), lowerBound: jsvalue.Nil(), deveui: jsvalue.Nil(), covered: jsvalue.Nil(),
		expected: jsvalue.Nil(), coverage: "unknown", source: "none"}
	zone, err := b.zoneEnvRow(ctx, "SELECT id, timezone, deleted_at FROM irrigation_zones WHERE id = ?", zoneID)
	if err != nil {
		return out, err
	}
	timezone := "UTC"
	if !zone.Get("deleted_at").Truthy() {
		if name := zoneEnvString(zone.Get("timezone")); jstimezone.Canonical(name) != "" {
			timezone = name
		}
	}
	today := now.In(jstimezone.Location(timezone)).Format("2006-01-02") == date
	row, err := b.zoneEnvRow(ctx, `SELECT rainfall_mm, rain_source, rain_coverage, rain_selected_deveui, rain_policy_version,
		rain_quality_reasons, rain_received_mm FROM zone_daily_environment WHERE zone_id = ? AND date = ?`, zoneID, date)
	if err != nil {
		return out, err
	}
	// parseReasons of the stored column.
	stored := func() {
		raw := zoneEnvOr(row.Get("rain_quality_reasons"), jsvalue.Str("[]"))
		parsed, err := jsvalue.Parse([]byte(raw.MustString()))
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
	rainfall, haveRainfall := zoneEnvNumber(row.Get("rainfall_mm"))
	if row.Truthy() && zoneEnvNullish(row.Get("rain_policy_version")) {
		stored()
		out.reason("legacy_row")
		if haveRainfall && rainfall > 0 {
			out.amount, out.coverage, out.source = jsvalue.Num(rainfall), "legacy_unvalidated", "local_gauge"
		}
	} else {
		selected := jsvalue.Nil()
		if row.Truthy() {
			stored()
			if raw := row.Get("rain_selected_deveui"); raw.Truthy() {
				if eui := jsvalue.Upper(jsvalue.Trim(raw.MustString())); eui != "" {
					selected = jsvalue.Str(eui)
				}
			}
		} else {
			state, eui, err := b.zoneEnvGaugeState(ctx, zoneID, timezone, date)
			if err != nil {
				return out, err
			}
			switch state {
			case "selected":
				if eui.Truthy() {
					selected = eui
				}
			case "ambiguous":
				out.reason("gauge_ambiguous")
			default:
				out.reason("no_gauge")
			}
		}
		coverage := "unknown"
		switch c := row.Get("rain_coverage"); c.Kind {
		case jsvalue.String:
			switch text := c.MustString(); text {
			case "complete", "complete_so_far", "partial":
				coverage = text
			}
		}
		received, haveReceived := zoneEnvNumber(row.Get("rain_received_mm"))
		have := selected.Truthy()
		switch {
		case have && coverage == "complete" && haveRainfall:
			out.amount, out.coverage, out.source, out.deveui = jsvalue.Num(rainfall), "complete", "local_gauge", selected
		case have && coverage == "complete_so_far" && today && haveReceived:
			out.amount, out.coverage, out.source, out.deveui = jsvalue.Num(received), coverage, "local_gauge", selected
		case have:
			if coverage == "partial" || (coverage == "complete_so_far" && !today) {
				out.reason("local_partial")
			} else {
				out.reason("local_unknown")
			}
			if haveReceived {
				out.lowerBound, out.deveui = jsvalue.Num(received), selected
			}
		}
	}
	if out.amount.Kind != jsvalue.Null {
		return out, nil
	}
	if provider != nil {
		if amount, ok := zoneEnvNumber(provider.amount); ok && amount >= 0 {
			out.amount, out.coverage, out.source = jsvalue.Num(amount), "complete", provider.source
			covered, haveCovered := zoneEnvNumber(provider.hours)
			if haveCovered {
				out.covered = jsvalue.Num(covered)
			}
			out.expected = jsvalue.Num(provider.dayHours)
			if haveCovered && covered < provider.dayHours {
				out.coverage = "partial"
				out.reason("provider_partial")
			}
			return out, nil
		}
	}
	out.reason("rain_unknown")
	return out, nil
}

// daBuildRain is buildRain: the advice rain and the seven days ending on date.
func daBuildRain(advice daAdvice, prior []jsvalue.Value, from, date string) jsvalue.Value {
	p := jsvalue.Property
	known := advice.amount.Kind != jsvalue.Null
	sum, present := 0.0, 0
	for _, row := range prior {
		amount, status := row.Get("rainfall_mm"), row.Get("daily_status")
		if zoneEnvNullish(amount) || (status.Kind == jsvalue.String && status.MustString() == "unknown") {
			continue
		}
		if n := amount.MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
			sum += n
			present++
		}
	}
	status, warnings := "unknown", []jsvalue.Value{jsvalue.Str("rain_unknown")}
	if known {
		status, warnings = "observed", nil
		sum += advice.amount.MustNumber()
		present++
	}
	suppression := jsvalue.Nil()
	for _, value := range []jsvalue.Value{advice.amount, advice.lowerBound} {
		if n, ok := zoneEnvNumber(value); ok && (suppression.Kind == jsvalue.Null || n > suppression.Num) {
			suppression = jsvalue.Num(n)
		}
	}
	reasons := make([]jsvalue.Value, 0, len(advice.reasons))
	for _, reason := range advice.reasons {
		reasons = append(reasons, jsvalue.Str(reason))
	}
	return jsvalue.Obj(
		p("daily_mm", advice.amount),
		p("daily_status", jsvalue.Str(status)),
		p("rolling7d", zoneEnvNum(sum, 2)),
		p("rolling7d_days_present", jsvalue.Num(float64(present))),
		p("rolling7d_window", jsvalue.Obj(p("from", jsvalue.Str(from)), p("to", jsvalue.Str(date)))),
		p("source", jsvalue.Str(advice.source)),
		p("coverage", jsvalue.Str(advice.coverage)),
		p("deveui", advice.deveui),
		p("lower_bound_mm", advice.lowerBound),
		p("suppression_mm", suppression),
		p("reasons", jsvalue.Arr(reasons...)),
		p("policy_version", jsvalue.Num(1)),
		p("covered_hours", advice.covered),
		p("expected_hours", advice.expected),
		p("warnings", jsvalue.Arr(warnings...)),
	)
}

// daWeather is the answer of forZone. vpd and decisionRain drive control;
// observedVPD, rain and control are stored.
type daWeather struct {
	vpd, observedVPD, rain, decisionRain, control, localFlow, zoneTimezone jsvalue.Value
	phenoMod                                                               float64
}

func daVPDInput(value jsvalue.Value, source jsvalue.Value) jsvalue.Value {
	return jsvalue.Obj(jsvalue.Property("available", jsvalue.Bool(value.Kind != jsvalue.Null)),
		jsvalue.Property("vpd_max_kpa", value), jsvalue.Property("vpd_source", source))
}

func daUnavailableVPD() jsvalue.Value { return daVPDInput(jsvalue.Nil(), jsvalue.Str("unavailable")) }

func (b *backend) daWeatherInputs(ctx context.Context, zoneID float64, zoneName, date string, start, end, now time.Time,
	providerEnabled bool, warn func(string)) (daWeather, error) {
	none := daWeather{}
	out := daWeather{phenoMod: 1.0, zoneTimezone: jsvalue.Str("UTC")}
	p := jsvalue.Property
	windowStart, windowEnd := jsdate.ISOString(start), jsdate.ISOString(end)
	vpd := daUnavailableVPD()
	// A SenseCAP weather station has priority over the zone's soil sensors.
	for _, query := range []string{
		`SELECT MAX(ambient_temperature) AS tm,MIN(relative_humidity) AS rhm FROM device_data dd JOIN weather_station_zones wsz ON wsz.deveui=dd.deveui WHERE wsz.zone_id=? AND (SELECT type_id FROM devices WHERE deveui=dd.deveui)='SENSECAP_S2120' AND dd.recorded_at>=? AND dd.recorded_at<? AND dd.ambient_temperature IS NOT NULL AND dd.relative_humidity IS NOT NULL`,
		`SELECT MAX(ambient_temperature) AS tm,MIN(relative_humidity) AS rhm FROM device_data dd JOIN devices dv ON dv.deveui=dd.deveui WHERE dv.irrigation_zone_id=? AND dv.type_id IN ('KIWI_SENSOR','TEKTELIC_CLOVER') AND dd.recorded_at>=? AND dd.recorded_at<? AND dd.ambient_temperature IS NOT NULL AND dd.relative_humidity IS NOT NULL`,
	} {
		row, err := b.zoneEnvRow(ctx, query, zoneID, windowStart, windowEnd)
		if err != nil {
			return none, err
		}
		if value := daVPD(row.Get("tm"), row.Get("rhm")); value.Kind != jsvalue.Null {
			vpd = daVPDInput(value, jsvalue.Str("local_sensor"))
			break
		}
	}

	zone, err := b.zoneEnvRow(ctx, "SELECT latitude,longitude,COALESCE(timezone,'UTC') AS timezone,COALESCE(phenological_stage,'default') AS phenological_stage FROM irrigation_zones WHERE id=?", zoneID)
	if err != nil {
		warn("Weather API failed zone " + zoneName + ": " + err.Error())
	} else {
		out.phenoMod = daPhenoMod(zoneEnvOr(zone.Get("phenological_stage"), jsvalue.Str("default")).MustString())
		out.zoneTimezone = zoneEnvOr(zone.Get("timezone"), jsvalue.Str("UTC"))
	}

	reusedFrom := jsvalue.Nil()
	var provider *daProviderRain
	dayHours := jsnum.Round(end.Sub(start).Hours())
	if lat, lon := zone.Get("latitude"), zone.Get("longitude"); b.forecastHTTP != nil && !zoneEnvNullish(lat) && !zoneEnvNullish(lon) {
		if weather := b.daProviderWeather(ctx, zoneName, lat, lon, out.zoneTimezone.MustString(), date, warn); weather != nil {
			if weather.rain.Kind != jsvalue.Null {
				provider = &daProviderRain{amount: weather.rain, hours: jsvalue.Num(weather.hours),
					source: weather.rainSource, dayHours: dayHours}
			}
			if !vpd.Get("available").Truthy() && weather.vpd.Kind != jsvalue.Null {
				vpd = daVPDInput(weather.vpd, jsvalue.Str(weather.vpdSource))
			}
		}
	}

	// The provider observation already stored for this completed day fills what
	// this run could not fetch.
	stored, err := b.zoneEnvRow(ctx, `SELECT computed_at,rainfall_mm,vpd_max_kpa,vpd_source,CASE WHEN json_valid(recommendation_json) THEN json_extract(recommendation_json,'$.rain.source') END AS rain_source,CASE WHEN json_valid(recommendation_json) THEN json_extract(recommendation_json,'$.rain.covered_hours') END AS rain_hours FROM zone_daily_recommendations WHERE zone_id=? AND date=?`, zoneID, date)
	if err != nil {
		return none, err
	}
	if source := stored.Get("rain_source"); provider == nil && daProviderSource(source) && !zoneEnvNullish(stored.Get("rainfall_mm")) {
		provider = &daProviderRain{amount: stored.Get("rainfall_mm"), hours: stored.Get("rain_hours"),
			source: source.MustString(), dayHours: dayHours}
		reusedFrom = stored.Get("computed_at")
	}
	if source := stored.Get("vpd_source"); !vpd.Get("available").Truthy() && daProviderSource(source) && !zoneEnvNullish(stored.Get("vpd_max_kpa")) {
		vpd = daVPDInput(stored.Get("vpd_max_kpa"), source)
		reusedFrom = stored.Get("computed_at")
	}
	environment, err := b.zoneEnvRow(ctx, "SELECT flow_liters FROM zone_daily_environment WHERE zone_id=? AND date=?", zoneID, date)
	if err != nil {
		return none, err
	}
	out.localFlow = zoneEnvOr(environment.Get("flow_liters"), jsvalue.Num(0))

	// The seven calendar days ending on date: six stored days and this one.
	from := zoneEnvAddDays(date, -6)
	prior, err := b.zoneEnvRows(ctx, `SELECT date,rainfall_mm,CASE WHEN json_valid(recommendation_json) THEN recommendation_json END AS recommendation_json,CASE WHEN json_valid(recommendation_json) THEN json_extract(recommendation_json,'$.rain.daily_status') END AS daily_status FROM zone_daily_recommendations WHERE zone_id=? AND date>=? AND date<?`, zoneID, from, date)
	if err != nil {
		return none, err
	}
	advice, err := b.daAdviceRain(ctx, zoneID, date, provider, now)
	if err != nil {
		return none, err
	}
	rain := daBuildRain(advice, prior, from, date)
	observedRain := jsvalue.Obj(slices.Clone(rain.Fields)...)

	out.observedVPD, out.vpd = vpd, vpd
	decisionRain := rain
	if !providerEnabled {
		if source := vpd.Get("vpd_source"); source.MustString() != "local_sensor" {
			out.vpd = daUnavailableVPD()
		}
		// Provider rain stored for an earlier day does not count either.
		control := make([]jsvalue.Value, len(prior))
		for i, row := range prior {
			control[i] = row
			recorded, err := jsvalue.Parse([]byte(zoneEnvOr(row.Get("recommendation_json"), jsvalue.Str("null")).MustString()))
			if err != nil {
				return none, err
			}
			decided := zoneEnvOr(recorded.Get("weather_control").Get("decision_rain"), recorded.Get("rain"))
			replace := func(amount, status jsvalue.Value) {
				changed := jsvalue.Obj(slices.Clone(row.Fields)...)
				changed.Set(p("rainfall_mm", amount))
				changed.Set(p("daily_status", status))
				control[i] = changed
			}
			if daProviderSource(decided.Get("source")) {
				replace(jsvalue.Nil(), jsvalue.Str("unknown"))
			} else if amount := decided.Get("daily_mm"); decided.Truthy() && amount.Kind != jsvalue.Undefined {
				replace(amount, decided.Get("daily_status"))
			}
		}
		local, err := b.daAdviceRain(ctx, zoneID, date, nil, now)
		if err != nil {
			return none, err
		}
		decisionRain = daBuildRain(local, control, from, date)
		// The cloud counts rainfall_mm when this status says so.
		rain.Set(p("daily_status", decisionRain.Get("daily_status")))
	}
	out.rain, out.decisionRain = rain, decisionRain
	out.control = jsvalue.Obj(
		p("setting_key", jsvalue.Str(daProviderSetting)),
		p("provider_irrigation_enabled", jsvalue.Bool(providerEnabled)),
		p("observed_rain", observedRain),
		p("observed_vpd", out.observedVPD),
		p("decision_vpd", out.vpd),
		p("decision_rain", decisionRain),
		p("provider_reused_from_computed_at", reusedFrom),
	)
	return out, nil
}
