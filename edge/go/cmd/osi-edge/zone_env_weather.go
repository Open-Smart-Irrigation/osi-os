package main

// The weather half of the summary: zone_weather_cache as resolveOnlineCurrent
// and resolveForecast read it, and buildForecastSection. zone_env_forecast.go
// refreshes both entries; an expired entry that is not refreshed is served as
// stale.

import (
	"cmp"
	"context"
	"log"
	"math"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The _v2 keys: older entries held local times read as UTC.
const (
	zoneEnvCurrentKey  = "online_current_v2"
	zoneEnvForecastKey = "forecast_v2"
)

// zoneEnvCached is one cache row; the zero value (Undefined payload) is a miss.
type zoneEnvCached struct {
	payload, source, observedAt, fetchedAt, expiresAt jsvalue.Value
}

// zoneEnvJSON is safeJsonParse: Undefined for anything falsy or unreadable.
func zoneEnvJSON(raw jsvalue.Value) jsvalue.Value {
	if !raw.Truthy() {
		return jsvalue.Value{}
	}
	value, err := jsvalue.Parse([]byte(storedOfJS(raw).jsString()))
	if err != nil || !value.Truthy() {
		return jsvalue.Value{}
	}
	return value
}

func (b *backend) zoneEnvCache(ctx context.Context, id float64, key string) (zoneEnvCached, error) {
	row, err := b.zoneEnvRow(ctx, "SELECT payload_json,source,observed_at,fetched_at,expires_at FROM zone_weather_cache WHERE zone_id=? AND cache_key=? LIMIT 1", id, key)
	if err != nil {
		return zoneEnvCached{}, err
	}
	payload := zoneEnvJSON(row.Get("payload_json"))
	if !payload.Truthy() {
		return zoneEnvCached{}, nil
	}
	or := func(name string) jsvalue.Value { return zoneEnvOr(row.Get(name), jsvalue.Nil()) }
	return zoneEnvCached{payload, or("source"), or("observed_at"), or("fetched_at"), or("expires_at")}, nil
}

func (c zoneEnvCached) status(now time.Time) string {
	if !c.expiresAt.Truthy() {
		return "miss"
	}
	if ms, ok := zoneEnvMs(c.expiresAt); ok && float64(now.UnixMilli()) < ms {
		return "live"
	}
	return "stale"
}

// zoneEnvUnavailable is the miss answer; a read failure adds its warning.
func zoneEnvUnavailable(section string, failed bool) jsvalue.Value {
	p := jsvalue.Property
	v := jsvalue.Obj(
		p("available", jsvalue.Bool(false)),
		p("source", jsvalue.Str("unavailable")),
		p("cacheStatus", jsvalue.Str("miss")),
		p("observedAt", jsvalue.Nil()),
		p("expiresAt", jsvalue.Nil()),
		p(section, jsvalue.Nil()),
	)
	if failed {
		v.Set(p("warnings", jsvalue.Arr(jsvalue.Str("weather_provider_unavailable"))))
	}
	return v
}

func (b *backend) zoneEnvOnline(ctx context.Context, id float64, location zoneEnvPlace, now time.Time) jsvalue.Value {
	if !location.known() {
		return zoneEnvUnavailable("current", false)
	}
	cached, err := b.zoneEnvCache(ctx, id, zoneEnvCurrentKey)
	if err != nil {
		log.Printf("environment online weather unavailable: %s", zoneDBMessage(err))
		return zoneEnvUnavailable("current", true)
	}
	if b.forecastHTTP != nil && (!cached.payload.Truthy() || cached.status(now) != "live") {
		fresh, err := b.zoneCurrentRefresh(ctx, id, location, now)
		if err != nil {
			log.Printf("environment online weather unavailable: %s", zoneDBMessage(err))
			return zoneEnvUnavailable("current", true)
		}
		if fresh.payload.Truthy() {
			return zoneEnvCurrentSection(fresh, "live")
		}
	}
	if !cached.payload.Truthy() {
		return zoneEnvUnavailable("current", false)
	}
	status := cached.status(now)
	if status != "live" {
		status = "stale"
	}
	return zoneEnvCurrentSection(cached, status)
}

func zoneEnvCurrentSection(cached zoneEnvCached, status string) jsvalue.Value {
	p := jsvalue.Property
	payload := cached.payload
	current := jsvalue.Obj(p("description", zoneEnvOr(payload.Get("description"), jsvalue.Nil())))
	for _, key := range []string{"airTemperatureC", "relativeHumidityPct", "pressureHpa", "windSpeedMps",
		"windDirectionDeg", "cloudCoverPct", "rainMm", "precipitationProbabilityPct"} {
		current.Set(p(key, zoneEnvCoalesce(payload.Get(key))))
	}
	return jsvalue.Obj(
		p("available", jsvalue.Bool(true)),
		p("source", zoneEnvOr(payload.Get("source"), cached.source, jsvalue.Str("open_meteo"))),
		p("cacheStatus", jsvalue.Str(status)),
		p("observedAt", zoneEnvOr(payload.Get("observedAt"), cached.observedAt, jsvalue.Nil())),
		p("expiresAt", cached.expiresAt),
		p("current", current),
	)
}

func (b *backend) zoneEnvForecast(ctx context.Context, id float64, location zoneEnvPlace, zone jsvalue.Value, now time.Time) jsvalue.Value {
	if !location.known() {
		return zoneEnvUnavailable("rainFocus", false)
	}
	cached, err := b.zoneEnvCache(ctx, id, zoneEnvForecastKey)
	if err != nil {
		log.Printf("environment forecast unavailable: %s", zoneDBMessage(err))
		return zoneEnvUnavailable("rainFocus", true)
	}
	if b.forecastHTTP != nil && (!cached.payload.Truthy() || cached.status(now) != "live") {
		fresh, err := b.zoneForecastRefresh(ctx, id, location, now)
		if err != nil {
			log.Printf("environment forecast unavailable: %s", zoneDBMessage(err))
			return zoneEnvUnavailable("rainFocus", true)
		}
		if fresh.payload.Truthy() {
			return zoneEnvForecastSection(fresh, "live", zone, now)
		}
	}
	if !cached.payload.Truthy() {
		return zoneEnvUnavailable("rainFocus", false)
	}
	status := cached.status(now)
	if status != "live" {
		status = "stale"
	}
	return zoneEnvForecastSection(cached, status, zone, now)
}

type zoneEnvHour struct {
	value  jsvalue.Value
	at     float64
	timeOK bool
}

func (h zoneEnvHour) rain() (float64, bool) {
	n, ok := zoneEnvNumber(h.value.Get("rainMm"))
	return n, ok && n >= 0
}

// wet is `Number(hour.rainMm || 0) > 0.05`.
func (h zoneEnvHour) wet() bool {
	return zoneEnvOr(h.value.Get("rainMm"), jsvalue.Num(0)).MustNumber() > 0.05
}

// zoneEnvStepHours is estimateStepHours.
func zoneEnvStepHours(hours []zoneEnvHour) float64 {
	var diffs []float64
	for i := 1; i < len(hours); i++ {
		previous, next := hours[i-1], hours[i]
		if !previous.timeOK || !next.timeOK || next.at <= previous.at {
			continue
		}
		if diff := (next.at - previous.at) / 3600000; diff <= 6 {
			diffs = append(diffs, diff)
		}
	}
	if len(diffs) == 0 {
		return 1
	}
	slices.Sort(diffs)
	if len(diffs)%2 == 1 {
		return diffs[len(diffs)/2]
	}
	return (diffs[len(diffs)/2-1] + diffs[len(diffs)/2]) / 2
}

// zoneEnvSumRain is sumRain: no covered step is unknown, never 0 mm. An
// end-stamped hour counts in (now, end], a start-stamped step in [now, end).
func zoneEnvSumRain(hours []zoneEnvHour, nowMs, horizon float64, endStamped bool) (total jsvalue.Value, covered float64) {
	end := nowMs + horizon*3600000
	seen := map[float64]bool{}
	sum := 0.0
	for _, hour := range hours {
		rain, ok := hour.rain()
		if !hour.timeOK || !ok || seen[hour.at] || !zoneEnvForward(hour.at, nowMs, end, endStamped) {
			continue
		}
		seen[hour.at] = true
		sum += rain
	}
	if len(seen) == 0 {
		return jsvalue.Nil(), 0
	}
	covered = float64(len(seen))
	if !endStamped {
		covered = zoneEnvRounded(covered*zoneEnvStepHours(hours), 2)
	}
	return zoneEnvNum(sum, 2), math.Min(horizon, covered)
}

func zoneEnvForward(at, nowMs, end float64, endStamped bool) bool {
	if endStamped {
		return at > nowMs && at <= end
	}
	return at >= nowMs && at < end
}

func zoneEnvForecastSection(cached zoneEnvCached, status string, zone jsvalue.Value, now time.Time) jsvalue.Value {
	p := jsvalue.Property
	data := cached.payload
	nowMs := float64(now.UnixMilli())
	var hours []zoneEnvHour
	for _, value := range data.Get("hours").List {
		if value.Truthy() && value.Get("time").Truthy() {
			at, ok := zoneEnvMs(value.Get("time"))
			hours = append(hours, zoneEnvHour{value, at, ok})
		}
	}
	endStamped := data.Get("source").Kind == jsvalue.String && data.Get("source").MustString() == "open_meteo"

	var next []zoneEnvHour
	var rainiest []zoneEnvHour
	eta := jsvalue.Nil()
	for _, hour := range hours {
		forward := hour.timeOK && zoneEnvForward(hour.at, nowMs, nowMs+24*3600000, endStamped)
		if forward && len(next) < 24 {
			next = append(next, hour)
		}
		if forward && eta.Kind == jsvalue.Null && hour.wet() {
			eta = hour.value.Get("time")
		}
		if _, ok := hour.rain(); ok {
			rainiest = append(rainiest, hour)
		}
	}
	slices.SortStableFunc(rainiest, func(a, b zoneEnvHour) int {
		left, _ := a.rain()
		right, _ := b.rain()
		return cmp.Compare(right, left)
	})
	maxRain, maxRainAt := jsvalue.Nil(), jsvalue.Nil()
	if len(rainiest) > 0 {
		maxRain, maxRainAt = zoneEnvRound(rainiest[0].value.Get("rainMm"), 2), rainiest[0].value.Get("time")
	}
	step := 1.0
	if !endStamped {
		step = zoneEnvStepHours(hours)
	}
	total24, covered24 := zoneEnvSumRain(hours, nowMs, 24, endStamped)
	total72, _ := zoneEnvSumRain(hours, nowMs, 72, endStamped)

	wetHours := 0
	var hourly []jsvalue.Value
	for _, hour := range next {
		if hour.wet() {
			wetHours++
		}
		rain := jsvalue.Nil()
		if n, ok := hour.rain(); ok {
			rain = jsvalue.Num(n)
		}
		hourly = append(hourly, jsvalue.Obj(
			p("time", hour.value.Get("time")),
			p("tempC", zoneEnvCoalesce(hour.value.Get("tempC"), hour.value.Get("airTemperatureC"))),
			p("rainMm", rain),
			p("rainProbabilityPct", zoneEnvCoalesce(hour.value.Get("rainProbabilityPct"), hour.value.Get("precipitationProbabilityPct"))),
		))
	}

	var daily []jsvalue.Value
	for _, day := range data.Get("days").List {
		if !day.Truthy() || !day.Get("date").Truthy() {
			continue
		}
		if len(daily) == 5 {
			break
		}
		// Each forecast day takes its own place on the FAO-56 curve.
		kc := zoneEnvResolveKc(zone.Get("crop_type"), zone.Get("phenological_stage"), zone.Get("stage_started_on"), day.Get("date").MustString()).kc
		etc := jsvalue.Nil()
		if et0 := day.Get("et0MmDay"); !zoneEnvNullish(et0) {
			etc = zoneEnvNum(et0.MustNumber()*kc, 2)
		}
		daily = append(daily, jsvalue.Obj(
			p("date", day.Get("date")),
			p("description", zoneEnvCoalesce(day.Get("description"))),
			p("weatherCode", zoneEnvCoalesce(day.Get("weatherCode"))),
			p("maxTempC", zoneEnvCoalesce(day.Get("maxTempC"), day.Get("temperatureMaxC"))),
			p("minTempC", zoneEnvCoalesce(day.Get("minTempC"), day.Get("temperatureMinC"))),
			p("rainMm", zoneEnvCoalesce(day.Get("rainMm"))),
			p("rainProbabilityPct", zoneEnvCoalesce(day.Get("rainProbabilityPct"), day.Get("precipitationProbabilityPct"))),
			p("et0MmDay", zoneEnvCoalesce(day.Get("et0MmDay"))),
			p("cropCoefficientKc", zoneEnvNum(kc, 2)),
			p("etcMmDay", etc),
		))
	}

	return jsvalue.Obj(
		p("available", jsvalue.Bool(true)),
		p("source", zoneEnvOr(data.Get("source"), jsvalue.Str("open_meteo"))),
		p("cacheStatus", jsvalue.Str(status)),
		p("observedAt", zoneEnvOr(data.Get("observedAt"), jsvalue.Str(jsdate.ISOString(now)))),
		p("expiresAt", zoneEnvOr(cached.expiresAt, jsvalue.Nil())),
		p("rainFocus", jsvalue.Obj(
			p("totalNext24hMm", total24),
			p("totalNext72hMm", total72),
			p("next24hCoverage", jsvalue.Obj(p("coveredHours", jsvalue.Num(covered24)), p("expectedHours", jsvalue.Num(24)))),
			p("maxHourlyRainMm", maxRain),
			p("maxHourlyRainAt", maxRainAt),
			p("nextRainEta", eta),
			p("rainHoursNext24h", zoneEnvNum(float64(wetHours)*step, 0)),
			p("daily", jsvalue.Arr(daily...)),
			p("hourly", jsvalue.Arr(hourly...)),
		)),
	)
}
