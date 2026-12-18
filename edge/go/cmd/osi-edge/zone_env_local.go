package main

// The osi-zone-env/index.js functions for local sensors, location and derived
// agronomic values. float64(...) around products keeps arm64 from fusing a
// multiply and an add, which would round differently from JavaScript.

import (
	"math"
	"slices"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// zoneEnvOr is `a || b || ...`: the first truthy value, else the last one.
func zoneEnvOr(values ...jsvalue.Value) jsvalue.Value {
	for _, value := range values {
		if value.Truthy() {
			return value
		}
	}
	return values[len(values)-1]
}

func zoneEnvNullish(v jsvalue.Value) bool {
	return v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null
}

// zoneEnvCoalesce is `a ?? b ?? null`.
func zoneEnvCoalesce(values ...jsvalue.Value) jsvalue.Value {
	for _, value := range values {
		if !zoneEnvNullish(value) {
			return value
		}
	}
	return jsvalue.Nil()
}

// zoneEnvString is String(value == null ? ” : value).trim().
func zoneEnvString(v jsvalue.Value) string {
	if zoneEnvNullish(v) {
		return ""
	}
	return jsvalue.Trim(v.MustString())
}

// zoneEnvTrim is trimToNull.
func zoneEnvTrim(v jsvalue.Value) jsvalue.Value {
	if text := zoneEnvString(v); text != "" {
		return jsvalue.Str(text)
	}
	return jsvalue.Nil()
}

// zoneEnvNumber is toFiniteNumber.
func zoneEnvNumber(v jsvalue.Value) (float64, bool) {
	if zoneEnvNullish(v) || (v.Kind == jsvalue.String && len(v.Text) == 0) {
		return 0, false
	}
	n := v.MustNumber()
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func zoneEnvRounded(n float64, decimals int) float64 {
	factor := math.Pow(10, float64(decimals))
	return jsnum.Round(n*factor) / factor
}

// zoneEnvNum is a computed number, null when it is not finite.
func zoneEnvNum(n float64, decimals int) jsvalue.Value {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return jsvalue.Nil()
	}
	return jsvalue.Num(zoneEnvRounded(n, decimals))
}

// zoneEnvRound is round(value, decimals).
func zoneEnvRound(v jsvalue.Value, decimals int) jsvalue.Value {
	n, ok := zoneEnvNumber(v)
	if !ok {
		return jsvalue.Nil()
	}
	return zoneEnvNum(n, decimals)
}

// zoneEnvMs is new Date(value).getTime() for the values a column or a cached
// document holds; ok is false for NaN.
func zoneEnvMs(v jsvalue.Value) (float64, bool) {
	switch v.Kind {
	case jsvalue.Null:
		return 0, true
	case jsvalue.Number:
		return v.Num, !math.IsNaN(v.Num) && math.Abs(v.Num) <= 8.64e15
	case jsvalue.Undefined:
		return 0, false
	}
	at, ok := jsdate.Parse(v.MustString(), jsdate.ProcessZone())
	if !ok {
		return 0, false
	}
	return float64(at.UnixMilli()), true
}

func zoneEnvMaxInstant(a, b jsvalue.Value) jsvalue.Value {
	if !a.Truthy() {
		return zoneEnvOr(b, jsvalue.Nil())
	}
	if !b.Truthy() {
		return a
	}
	left, leftOK := zoneEnvMs(a)
	right, rightOK := zoneEnvMs(b)
	if leftOK && rightOK && left >= right {
		return a
	}
	return b
}

func zoneEnvTimezone(v jsvalue.Value) string {
	name := zoneEnvString(v)
	if name == "" || jstimezone.Canonical(name) == "" {
		return "UTC"
	}
	return name
}

// zoneEnvLocalDate is localDateIso: the date of value (now when it is falsy)
// in the zone, "" for an invalid date.
func zoneEnvLocalDate(value, timezone jsvalue.Value, now time.Time) string {
	ms := float64(now.UnixMilli())
	if value.Truthy() {
		parsed, ok := zoneEnvMs(value)
		if !ok {
			return ""
		}
		ms = parsed
	}
	return time.UnixMilli(int64(ms)).In(jstimezone.Location(zoneEnvTimezone(timezone))).Format("2006-01-02")
}

// zoneEnvToday is localDateIso(nowIso, ...) || nowIso.slice(0, 10).
func zoneEnvToday(zone jsvalue.Value, now time.Time) string {
	return zoneEnvLocalDate(jsvalue.Str(jsdate.ISOString(now)), zone.Get("timezone"), now)
}

func zoneEnvAddDays(date string, days int) string {
	at, err := time.Parse("2006-01-02", jsvalue.Trim(date))
	if err != nil {
		return ""
	}
	return at.AddDate(0, 0, days).Format("2006-01-02")
}

type zoneEnvMetric struct {
	key, label, unit string
	decimals         int
	aliases          []string
}

// The last entry is reported per device and never aggregated.
var zoneEnvMetrics = []zoneEnvMetric{
	{"air_temperature_c", "Air Temperature", "°C", 2, []string{"ambient_temperature", "air_temperature_c", "temperature_2m", "temp_c", "temperature"}},
	{"relative_humidity_pct", "Relative Humidity", "%", 1, []string{"relative_humidity", "ambient_humidity", "relative_humidity_pct", "relative_humidity_2m", "humidity"}},
	{"probe_temperature_c", "Probe Temperature", "°C", 2, []string{"ext_temperature_c", "probe_temperature_c"}},
	{"pressure_hpa", "Pressure", "hPa", 1, []string{"pressure_hpa", "pressure", "pressure_msl", "surface_pressure", "barometric_pressure", "barometric_pressure_hpa", "atmospheric_pressure"}},
	{"wind_speed_mps", "Wind Speed", "m/s", 2, []string{"wind_speed_mps", "wind_speed", "wind_speed_10m"}},
	{"light_lux", "Light", "lux", 0, []string{"light_lux", "illuminance_lux", "illuminance", "light_intensity"}},
	{"uv_index", "UV Index", "UVI", 1, []string{"uv_index", "uvi"}},
	{"soil_temperature_c", "Soil Temperature", "°C", 2, []string{"soil_temperature_c", "soil_temperature_0_to_7cm"}},
	{"soil_moisture_pct", "Soil Moisture", "%", 2, []string{"soil_moisture_pct", "soil_moisture_0_to_7cm"}},
	{"wind_direction_deg", "Wind Direction", "°", 1, []string{"wind_direction_deg", "wind_direction", "wind_direction_10m"}},
}

// zoneEnvLocal is buildLocalEnvironment.
func zoneEnvLocal(rows []jsvalue.Value, now time.Time) jsvalue.Value {
	p := jsvalue.Property
	observedAt := jsvalue.Nil()
	fresh, stale := 0, 0
	var devices []jsvalue.Value
	for _, row := range rows {
		// Temperature inside a device's own housing is not field climate.
		switch jsvalue.Upper(jsvalue.Trim(zoneEnvOr(row.Get("type_id"), jsvalue.Str("")).MustString())) {
		case "AQUASCOPE_LORAIN", "STREGA_VALVE":
			continue
		}
		metrics := jsvalue.Obj()
		for _, spec := range zoneEnvMetrics {
			for _, alias := range spec.aliases {
				if n, ok := zoneEnvNumber(row.Get(alias)); ok {
					metrics.Set(p(spec.key, zoneEnvNum(n, spec.decimals)))
					break
				}
			}
		}
		if len(metrics.Fields) == 0 {
			continue
		}
		at := zoneEnvTrim(row.Get("recorded_at"))
		observedAt = zoneEnvMaxInstant(observedAt, at)
		if ms, ok := zoneEnvMs(at); at.Truthy() && ok && float64(now.UnixMilli())-ms <= 3*3600*1000 {
			fresh++
		} else {
			stale++
		}
		devices = append(devices, jsvalue.Obj(
			p("deviceEui", zoneEnvOr(row.Get("deveui"), jsvalue.Nil())),
			p("name", zoneEnvOr(row.Get("name"), jsvalue.Nil())),
			p("type", zoneEnvOr(row.Get("type_id"), jsvalue.Nil())),
			p("observedAt", at),
			p("metrics", metrics),
		))
	}
	var metrics []jsvalue.Value
	for _, spec := range zoneEnvMetrics[:len(zoneEnvMetrics)-1] {
		var values []float64
		for _, device := range devices {
			if value := device.Get("metrics").Get(spec.key); value.Kind == jsvalue.Number {
				values = append(values, value.Num)
			}
		}
		if len(values) == 0 {
			continue
		}
		sum := 0.0
		for _, value := range values {
			sum += value
		}
		sorted := slices.Sorted(slices.Values(values))
		median := sorted[len(sorted)/2]
		if len(sorted)%2 == 0 {
			median = (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
		}
		metrics = append(metrics, jsvalue.Obj(
			p("key", jsvalue.Str(spec.key)), p("label", jsvalue.Str(spec.label)), p("unit", jsvalue.Str(spec.unit)),
			p("mean", zoneEnvNum(sum/float64(len(values)), spec.decimals)),
			p("median", zoneEnvNum(median, spec.decimals)),
			p("min", zoneEnvNum(sorted[0], spec.decimals)),
			p("max", zoneEnvNum(sorted[len(sorted)-1], spec.decimals)),
			p("sampleCount", jsvalue.Num(float64(len(values)))),
		))
	}
	return jsvalue.Obj(
		p("available", jsvalue.Bool(len(devices) > 0)),
		p("observedAt", observedAt),
		p("sensorCount", jsvalue.Num(float64(len(devices)))),
		p("freshSensorCount", jsvalue.Num(float64(fresh))),
		p("staleSensorCount", jsvalue.Num(float64(stale))),
		p("metrics", jsvalue.Arr(metrics...)),
		p("devices", jsvalue.Arr(devices...)),
	)
}

type zoneEnvPlace struct {
	latitude, longitude jsvalue.Value
	timezone, source    string
}

func (l zoneEnvPlace) known() bool { return l.source != "unavailable" }

func zoneEnvLocation(zone jsvalue.Value) zoneEnvPlace {
	timezone := zoneEnvTimezone(zone.Get("timezone"))
	for _, candidate := range []struct{ lat, lon, source string }{
		{"latitude", "longitude", "zone"},
		{"gateway_latitude", "gateway_longitude", "gateway"},
	} {
		lat, latOK := zoneEnvNumber(zone.Get(candidate.lat))
		lon, lonOK := zoneEnvNumber(zone.Get(candidate.lon))
		if latOK && lonOK {
			return zoneEnvPlace{jsvalue.Num(lat), jsvalue.Num(lon), timezone, candidate.source}
		}
	}
	return zoneEnvPlace{jsvalue.Nil(), jsvalue.Nil(), timezone, "unavailable"}
}

// zoneEnvAgronomic is buildAgronomic.
func zoneEnvAgronomic(local, online, forecast, zone jsvalue.Value, cache zoneEnvCached, now time.Time) jsvalue.Value {
	p := jsvalue.Property
	median := func(key string) jsvalue.Value {
		for _, metric := range local.Get("metrics").List {
			if metric.Get("key").MustString() == key {
				return metric.Get("median")
			}
		}
		return jsvalue.Value{}
	}
	temperature, humidity := median("air_temperature_c"), median("relative_humidity_pct")
	current := online.Get("current")
	usingLocal := !zoneEnvNullish(temperature) && !zoneEnvNullish(humidity)
	if !usingLocal {
		temperature, humidity = current.Get("airTemperatureC"), current.Get("relativeHumidityPct")
	}

	today := zoneEnvToday(zone, now)
	// Today's ET0 needs a forecast that is live or was fetched today in the
	// zone: offline across midnight, today is unknown, never yesterday's value.
	fresh := forecast.Get("cacheStatus").MustString() == "live" ||
		(!zoneEnvNullish(cache.fetchedAt) && zoneEnvLocalDate(cache.fetchedAt, zone.Get("timezone"), now) == today)
	et0, haveET0 := 0.0, false
	if fresh {
		for _, day := range forecast.Get("rainFocus").Get("daily").List {
			if date := day.Get("date"); date.Kind == jsvalue.String && date.MustString() == today {
				et0, haveET0 = zoneEnvNumber(day.Get("et0MmDay"))
				break
			}
		}
	}
	kc := zoneEnvResolveKc(zone.Get("crop_type"), zone.Get("phenological_stage"), zone.Get("stage_started_on"), today)

	source := jsvalue.Str("unavailable")
	preferred := jsvalue.Str("unavailable")
	if current.Truthy() {
		preferred = online.Get("source")
	}
	if usingLocal {
		preferred = jsvalue.Str("local")
	}
	if !zoneEnvNullish(temperature) && !zoneEnvNullish(humidity) {
		source = online.Get("source")
		if usingLocal {
			source = jsvalue.Str("local")
		}
	}

	t, haveT := zoneEnvNumber(temperature)
	rh, haveRH := zoneEnvNumber(humidity)
	nan := math.NaN()
	vpd, dew, heat, thi := nan, nan, nan, nan
	if haveT && haveRH {
		vpd = 0.6108 * math.Exp(17.27*t/(t+237.3)) * (1 - rh/100)
		if rh > 0 && rh <= 100 {
			gamma := (17.27 * t / (237.7 + t)) + math.Log(rh/100)
			dew = (237.7 * gamma) / (17.27 - gamma)
		}
		heat = zoneEnvHeatIndex(t, rh)
		thi = t - float64((0.55-float64(0.0055*rh))*(t-14.5))
	}
	evapotranspiration, reference, etc := "unavailable", jsvalue.Nil(), jsvalue.Nil()
	if haveET0 {
		evapotranspiration, reference = "open_meteo", zoneEnvNum(et0, 2)
		etc = zoneEnvNum(et0*kc.kc, 2)
	}
	airTemperature, relativeHumidity := jsvalue.Nil(), jsvalue.Nil()
	if !zoneEnvNullish(temperature) {
		airTemperature = zoneEnvRound(temperature, 2)
	}
	if !zoneEnvNullish(humidity) {
		relativeHumidity = zoneEnvRound(humidity, 1)
	}
	return jsvalue.Obj(
		p("preferredSource", preferred),
		p("current", jsvalue.Obj(
			p("thermodynamicSource", source),
			p("evapotranspirationSource", jsvalue.Str(evapotranspiration)),
			p("cropCoefficientSource", jsvalue.Str(kc.source)),
			p("cropId", kc.cropID),
			p("stage", kc.stage),
			p("stageOverrun", kc.stageOverrun),
			p("airTemperatureC", airTemperature),
			p("relativeHumidityPct", relativeHumidity),
			p("vpdKpa", zoneEnvNum(vpd, 3)),
			p("dewPointC", zoneEnvNum(dew, 2)),
			p("heatIndexC", zoneEnvNum(heat, 2)),
			p("thi", zoneEnvNum(thi, 2)),
			p("referenceEt0MmDay", reference),
			p("cropCoefficientKc", zoneEnvNum(kc.kc, 2)),
			p("etcMmDay", etc),
		)),
	)
}

func zoneEnvHeatIndex(temp, rh float64) float64 {
	f := temp*9/5 + 32
	if f < 80 || rh < 40 {
		return temp
	}
	index := -42.379 +
		float64(2.04901523*f) +
		float64(10.14333127*rh) -
		float64(0.22475541*f*rh) -
		float64(0.00683783*f*f) -
		float64(0.05481717*rh*rh) +
		float64(0.00122874*f*f*rh) +
		float64(0.00085282*f*rh*rh) -
		float64(0.00000199*f*f*rh*rh)
	return (index - 32) * 5 / 9
}
