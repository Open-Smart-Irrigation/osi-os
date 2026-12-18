package main

// The provider refreshes of resolveForecast and resolveOnlineCurrent
// (zone-env-fn and osi-zone-env): OpenAgri first; Open-Meteo supplements the
// forecast, and answers for current weather only when OpenAgri gives nothing.
// One upsert per successful refresh. Both run only with a transport in
// backend.forecastHTTP. Errors carry a fixed category and at most a status:
// never a URL, a credential or a response body.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// Node's limit is 10 s of socket inactivity and no size limit; both bounds
// here cover the whole exchange.
const (
	zoneForecastTimeout = 10 * time.Second
	zoneForecastMaxBody = 1 << 20
)

var (
	errZoneForecastRequest = errors.New("status=none reason=request_failed")
	errZoneForecastTimeout = errors.New("status=none reason=timeout")
	errZoneForecastBody    = errors.New("status=none reason=invalid_response")

	zoneForecastZoned = regexp.MustCompile(`Z$|[+-][0-9]{2}:[0-9]{2}$`)
	zoneForecastNaive = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}(:[0-9]{2})?$`)
	zoneForecastDate  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// zoneForecastRequest is requestJson: redirects are failures, and an empty
// success body is the zero Value without an error.
func (b *backend) zoneForecastRequest(ctx context.Context, method, target string, header http.Header, body string) (jsvalue.Value, error) {
	none := jsvalue.Value{}
	ctx, cancel := context.WithTimeout(ctx, zoneForecastTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return none, errZoneForecastRequest
	}
	request.Header = header
	failed := func() error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errZoneForecastTimeout
		}
		return errZoneForecastRequest
	}
	response, err := b.forecastHTTP.RoundTrip(request)
	if err != nil {
		return none, failed()
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return none, fmt.Errorf("status=%d reason=http_error", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, zoneForecastMaxBody+1))
	if err != nil {
		return none, failed()
	}
	if len(data) == 0 {
		return none, nil
	}
	if len(data) > zoneForecastMaxBody {
		return none, errZoneForecastBody
	}
	value, err := jsvalue.Parse(data)
	if err != nil {
		return none, errZoneForecastBody
	}
	return value, nil
}

// zoneForecastToken is fetchOpenAgriToken: "" without an error without either
// a bearer token or a full login, or when the login answers no token.
func (b *backend) zoneForecastToken(ctx context.Context, base string) (string, error) {
	if token := jsvalue.Trim(os.Getenv("OPENAGRI_WEATHER_BEARER_TOKEN")); token != "" {
		return token, nil
	}
	user, password := jsvalue.Trim(os.Getenv("OPENAGRI_WEATHER_USERNAME")), jsvalue.Trim(os.Getenv("OPENAGRI_WEATHER_PASSWORD"))
	if user == "" || password == "" {
		return "", nil
	}
	form := "username=" + url.QueryEscape(user) + "&password=" + url.QueryEscape(password)
	// Not url.Values, which would reorder the two fields.
	response, err := b.zoneForecastRequest(ctx, http.MethodPost, base+"/api/v1/auth/token",
		http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, form)
	if err != nil {
		return "", err
	}
	return zoneEnvString(response.Get("jwt_token")), nil
}

// zoneForecastOpenAgri is fetchOpenAgriForecast. It calls nothing without a
// URL and a token.
func (b *backend) zoneForecastOpenAgri(ctx context.Context, location zoneEnvPlace, now time.Time) (forecast jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	base := jsvalue.Trim(os.Getenv("OPENAGRI_WEATHER_URL"))
	if base == "" {
		return jsvalue.Value{}, nil
	}
	token, err := b.zoneForecastToken(ctx, base)
	if err != nil || token == "" {
		return jsvalue.Value{}, err
	}
	response, err := b.zoneForecastRequest(ctx, http.MethodGet, base+"/api/data/forecast5/?lat="+
		jsnum.String(location.latitude.Num)+"&lon="+jsnum.String(location.longitude.Num),
		http.Header{"Authorization": {"Bearer " + token}}, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	return zoneForecastParseOpenAgri(response, now), nil
}

// zoneForecastOpenMeteo is fetchOpenMeteoForecast.
func (b *backend) zoneForecastOpenMeteo(ctx context.Context, location zoneEnvPlace, now time.Time) (forecast jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	target := "https://api.open-meteo.com/v1/forecast?latitude=" + jsnum.String(location.latitude.Num) +
		"&longitude=" + jsnum.String(location.longitude.Num) +
		"&hourly=temperature_2m,relative_humidity_2m,precipitation,precipitation_probability,wind_speed_10m,wind_direction_10m" +
		"&daily=weather_code,precipitation_sum,precipitation_probability_max,et0_fao_evapotranspiration,temperature_2m_min,temperature_2m_max" +
		"&forecast_days=6" +
		"&timezone=" + url.QueryEscape(location.timezone) + "&timeformat=unixtime"
	response, err := b.zoneForecastRequest(ctx, http.MethodGet, target, http.Header{}, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	return zoneForecastParseOpenMeteo(response, location.timezone, now), nil
}

// zoneCurrentOpenAgri is fetchOpenAgriCurrent.
func (b *backend) zoneCurrentOpenAgri(ctx context.Context, location zoneEnvPlace, now time.Time) (current jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	base := jsvalue.Trim(os.Getenv("OPENAGRI_WEATHER_URL"))
	if base == "" {
		return jsvalue.Value{}, nil
	}
	token, err := b.zoneForecastToken(ctx, base)
	if err != nil || token == "" {
		return jsvalue.Value{}, err
	}
	response, err := b.zoneForecastRequest(ctx, http.MethodGet, base+"/api/data/weather/?lat="+
		jsnum.String(location.latitude.Num)+"&lon="+jsnum.String(location.longitude.Num),
		http.Header{"Authorization": {"Bearer " + token}}, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	data := response.Get("data")
	readings := data.Get("main")
	if readings.Kind != jsvalue.Object && readings.Kind != jsvalue.Array {
		return jsvalue.Value{}, nil
	}
	observed := now
	if dt := data.Get("dt"); dt.Truthy() {
		at, ok := jsdate.FromMilliseconds(dt.MustNumber() * 1000)
		if !ok {
			return jsvalue.Value{}, errZoneForecastBody
		}
		observed = at
	}
	description := jsvalue.Nil()
	if weather := data.Get("weather"); weather.Kind == jsvalue.Array && len(weather.List) > 0 {
		if text := weather.List[0].Get("description"); text.Truthy() {
			description = jsvalue.Str(text.MustString())
		}
	}
	wind := data.Get("wind")
	p := jsvalue.Property
	return jsvalue.Obj(
		p("source", jsvalue.Str("openagri")),
		p("observedAt", jsvalue.Str(jsdate.ISOString(observed))),
		p("description", description),
		p("airTemperatureC", zoneEnvRound(readings.Get("temp"), 2)),
		p("relativeHumidityPct", zoneEnvRound(readings.Get("humidity"), 1)),
		p("pressureHpa", zoneEnvRound(readings.Get("pressure"), 1)),
		p("windSpeedMps", zoneEnvRound(wind.Get("speed"), 2)),
		p("windDirectionDeg", zoneEnvRound(wind.Get("deg"), 1)),
		p("cloudCoverPct", jsvalue.Nil()),
		p("rainMm", jsvalue.Nil()),
		p("precipitationProbabilityPct", jsvalue.Nil()),
	), nil
}

// zoneCurrentOpenMeteo is fetchOpenMeteoCurrent.
func (b *backend) zoneCurrentOpenMeteo(ctx context.Context, location zoneEnvPlace, now time.Time) (result jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	target := "https://api.open-meteo.com/v1/forecast?latitude=" + jsnum.String(location.latitude.Num) +
		"&longitude=" + jsnum.String(location.longitude.Num) +
		"&current=temperature_2m,relative_humidity_2m,precipitation,cloud_cover,pressure_msl,wind_speed_10m,wind_direction_10m" +
		"&timezone=" + url.QueryEscape(location.timezone) + "&timeformat=unixtime"
	response, err := b.zoneForecastRequest(ctx, http.MethodGet, target, http.Header{}, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	current := response.Get("current")
	if !current.Truthy() {
		return jsvalue.Value{}, nil
	}
	observed := zoneForecastInstant(current.Get("time"), response.Get("utc_offset_seconds"))
	if !observed.Truthy() {
		observed = jsvalue.Str(jsdate.ISOString(now))
	}
	value := func(name string, decimals int) jsvalue.Value { return zoneEnvRound(current.Get(name), decimals) }
	p := jsvalue.Property
	return jsvalue.Obj(
		p("source", jsvalue.Str("open_meteo")),
		p("observedAt", observed),
		p("description", jsvalue.Nil()),
		p("airTemperatureC", value("temperature_2m", 2)),
		p("relativeHumidityPct", value("relative_humidity_2m", 1)),
		p("pressureHpa", value("pressure_msl", 1)),
		p("windSpeedMps", value("wind_speed_10m", 2)),
		p("windDirectionDeg", value("wind_direction_10m", 1)),
		p("cloudCoverPct", value("cloud_cover", 1)),
		p("rainMm", value("precipitation", 2)),
		p("precipitationProbabilityPct", jsvalue.Nil()),
	), nil
}

// zoneForecastInstant is openMeteoInstantIso: a suffixless label is read under
// the response's one fixed offset, never as UTC.
func zoneForecastInstant(value, utcOffset jsvalue.Value) jsvalue.Value {
	ms := math.NaN()
	parse := func(text string) float64 {
		if at, ok := jsdate.Parse(text, jsdate.ProcessZone()); ok {
			return float64(at.UnixMilli())
		}
		return math.NaN()
	}
	if value.Kind == jsvalue.Number {
		ms = value.Num * 1000
	} else {
		raw := zoneEnvString(value)
		offset, ok := zoneEnvNumber(utcOffset)
		if zoneForecastZoned.MatchString(raw) {
			ms = parse(raw)
		} else if zoneForecastNaive.MatchString(raw) && ok {
			ms = parse(raw+"Z") - offset*1000
		}
	}
	if at, ok := jsdate.FromMilliseconds(ms); ok {
		return jsvalue.Str(jsdate.ISOString(at))
	}
	return jsvalue.Nil()
}

// zoneForecastDay is openMeteoDateIso.
func zoneForecastDay(value, utcOffset jsvalue.Value, timezone string, now time.Time) jsvalue.Value {
	if value.Kind == jsvalue.String {
		if text := zoneEnvString(value); zoneForecastDate.MatchString(text) {
			return jsvalue.Str(text)
		}
		return jsvalue.Nil()
	}
	if value.Kind != jsvalue.Number || math.IsNaN(value.Num) || math.IsInf(value.Num, 0) {
		return jsvalue.Nil()
	}
	if offset, ok := zoneEnvNumber(utcOffset); ok {
		if at, ok := jsdate.FromMilliseconds((value.Num + offset) * 1000); ok {
			return jsvalue.Str(jsdate.ISOString(at)[:10])
		}
		return jsvalue.Nil()
	}
	// The day's noon keeps its date for any offset error under 12 hours.
	return jsvalue.Str(zoneEnvLocalDate(jsvalue.Num(value.Num*1000+12*3600000), jsvalue.Str(timezone), now))
}

// zoneForecastParseOpenMeteo is parseOpenMeteoForecast. An hourly time stays
// the end of its interval.
func zoneForecastParseOpenMeteo(response jsvalue.Value, timezone string, now time.Time) jsvalue.Value {
	p := jsvalue.Property
	offset := response.Get("utc_offset_seconds")
	hourly, daily := response.Get("hourly"), response.Get("daily")
	at := func(series jsvalue.Value, index int) jsvalue.Value {
		if series.Kind == jsvalue.Array && index < len(series.List) {
			return series.List[index]
		}
		return jsvalue.Value{}
	}

	var hours, days []jsvalue.Value
	for i, raw := range hourly.Get("time").List {
		instant := zoneForecastInstant(raw, offset)
		if !instant.Truthy() {
			continue
		}
		value := func(name string, decimals int) jsvalue.Value { return zoneEnvRound(at(hourly.Get(name), i), decimals) }
		hours = append(hours, jsvalue.Obj(
			p("time", instant),
			p("airTemperatureC", value("temperature_2m", 2)),
			p("relativeHumidityPct", value("relative_humidity_2m", 1)),
			p("rainMm", value("precipitation", 2)),
			p("precipitationProbabilityPct", value("precipitation_probability", 1)),
			p("windSpeedMps", value("wind_speed_10m", 2)),
			p("windDirectionDeg", value("wind_direction_10m", 1)),
		))
	}
	for i, raw := range daily.Get("time").List {
		date := zoneForecastDay(raw, offset, timezone, now)
		if !date.Truthy() {
			continue
		}
		value := func(name string, decimals int) jsvalue.Value { return zoneEnvRound(at(daily.Get(name), i), decimals) }
		probability := value("precipitation_probability_max", 1)
		minC, maxC := value("temperature_2m_min", 2), value("temperature_2m_max", 2)
		code := jsvalue.Nil()
		if raw := at(daily.Get("weather_code"), i); !zoneEnvNullish(raw) {
			if n := raw.MustNumber(); !math.IsNaN(n) && !math.IsInf(n, 0) {
				code = jsvalue.Num(n)
			}
		}
		days = append(days, jsvalue.Obj(
			p("date", date),
			p("description", jsvalue.Nil()),
			p("weatherCode", code),
			p("rainMm", value("precipitation_sum", 2)),
			p("precipitationProbabilityPct", probability),
			p("rainProbabilityPct", probability),
			p("et0MmDay", value("et0_fao_evapotranspiration", 2)),
			p("temperatureMinC", minC),
			p("temperatureMaxC", maxC),
			p("minTempC", minC),
			p("maxTempC", maxC),
		))
	}
	if len(hours) == 0 && len(days) == 0 {
		return jsvalue.Value{}
	}
	return jsvalue.Obj(p("source", jsvalue.Str("open_meteo")), p("observedAt", jsvalue.Str(jsdate.ISOString(now))),
		p("hours", jsvalue.Arr(hours...)), p("days", jsvalue.Arr(days...)))
}

// zoneForecastTimestamp is toIsoTime: a bare date is kept as written, and a
// suffixless time is read as UTC with ":00Z" appended.
func zoneForecastTimestamp(value jsvalue.Value) string {
	raw := zoneEnvString(value)
	if raw == "" {
		return ""
	}
	if zoneForecastDate.MatchString(raw) {
		return raw + "T00:00:00.000Z"
	}
	if !zoneForecastZoned.MatchString(raw) {
		raw += ":00Z"
	}
	at, ok := jsdate.Parse(raw, jsdate.ProcessZone())
	if !ok {
		return ""
	}
	return jsdate.ISOString(at)
}

var zoneForecastMeasurements = map[string]struct {
	field    string
	decimals int
}{
	"ambient_temperature": {"airTemperatureC", 2},
	"ambient_humidity":    {"relativeHumidityPct", 1},
	"rainfall_3h":         {"rainMm", 2},
	"precipitation":       {"precipitationProbabilityPct", 1},
	"wind_speed":          {"windSpeedMps", 2},
	"wind_direction":      {"windDirectionDeg", 1},
}

// zoneForecastParseOpenAgri is parseOpenAgriForecast: one step per timestamp,
// no days.
func zoneForecastParseOpenAgri(entries jsvalue.Value, now time.Time) jsvalue.Value {
	p := jsvalue.Property
	if entries.Kind != jsvalue.Array {
		return jsvalue.Value{}
	}
	steps := map[string]jsvalue.Value{}
	for _, entry := range entries.List {
		at := zoneForecastTimestamp(entry.Get("timestamp"))
		kind := zoneEnvString(entry.Get("measurement_type"))
		value, ok := zoneEnvNumber(entry.Get("value"))
		if at == "" || kind == "" || !ok {
			continue
		}
		step, seen := steps[at]
		if !seen {
			step = jsvalue.Obj(p("time", jsvalue.Str(at)), p("airTemperatureC", jsvalue.Nil()),
				p("relativeHumidityPct", jsvalue.Nil()), p("rainMm", jsvalue.Nil()),
				p("precipitationProbabilityPct", jsvalue.Nil()), p("windSpeedMps", jsvalue.Nil()),
				p("windDirectionDeg", jsvalue.Nil()))
		}
		if spec, known := zoneForecastMeasurements[kind]; known {
			// A probability may arrive as a fraction.
			if kind == "precipitation" && value <= 1 {
				value *= 100
			}
			step.Set(p(spec.field, zoneEnvNum(value, spec.decimals)))
		}
		steps[at] = step
	}
	if len(steps) == 0 {
		return jsvalue.Value{}
	}
	var hours []jsvalue.Value
	for _, at := range slices.Sorted(maps.Keys(steps)) {
		hours = append(hours, steps[at])
	}
	return jsvalue.Obj(p("source", jsvalue.Str("openagri")), p("observedAt", jsvalue.Str(jsdate.ISOString(now))),
		p("hours", jsvalue.Arr(hours...)), p("days", jsvalue.Arr()))
}

// zoneForecastMerge is mergeForecasts for these two parsers: an OpenAgri
// result always has hours and never days, so it keeps its source, time and
// hours and takes Open-Meteo's days.
func zoneForecastMerge(primary, supplement jsvalue.Value) jsvalue.Value {
	if !primary.Truthy() {
		return supplement
	}
	if !supplement.Truthy() {
		return primary
	}
	byDate := zoneEnvByDate(supplement.Get("days").List)
	var days []jsvalue.Value
	for _, date := range slices.Sorted(maps.Keys(byDate)) {
		days = append(days, byDate[date])
	}
	p := jsvalue.Property
	return jsvalue.Obj(p("source", primary.Get("source")), p("observedAt", primary.Get("observedAt")),
		p("hours", primary.Get("hours")), p("days", jsvalue.Arr(days...)))
}

// zoneForecastWarn logs one provider failure; a conversion failure is
// reported as a failed request.
func zoneForecastWarn(provider, kind string, err error) {
	var conversion *jsvalue.JSError
	if errors.As(err, &conversion) {
		err = errZoneForecastRequest
	}
	log.Printf("zone-env %s %s failed: %v", provider, kind, err)
}

// zoneForecastStore upserts one provider result for the given lifetime and
// returns it as the cache row now reads.
func (b *backend) zoneForecastStore(ctx context.Context, id float64, key string, payload jsvalue.Value, minutes float64, now time.Time) (zoneEnvCached, error) {
	none := zoneEnvCached{}
	expires, ok := jsdate.FromMilliseconds(float64(now.UnixMilli()) + minutes*60000)
	if !ok {
		return none, errors.New("invalid weather cache time")
	}
	data, err := jsvalue.Stringify(payload)
	if err != nil {
		return none, err
	}
	fetchedAt, expiresAt := jsdate.ISOString(now), jsdate.ISOString(expires)
	source, observedAt := payload.Get("source"), payload.Get("observedAt")
	b.writes.RLock()
	defer b.writes.RUnlock()
	_, err = b.db.ExecContext(ctx, `INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,observed_at,fetched_at,expires_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(zone_id,cache_key) DO UPDATE SET source=excluded.source,payload_json=excluded.payload_json,observed_at=excluded.observed_at,fetched_at=excluded.fetched_at,expires_at=excluded.expires_at`,
		id, key, source.MustString(), string(data), observedAt.MustString(), fetchedAt, expiresAt)
	if err != nil {
		return none, err
	}
	return zoneEnvCached{payload, source, observedAt, jsvalue.Str(fetchedAt), jsvalue.Str(expiresAt)}, nil
}

// zoneCurrentRefresh asks OpenAgri and, only when it fails or has nothing,
// Open-Meteo. The zero entry without an error means nothing usable arrived:
// nothing is written.
func (b *backend) zoneCurrentRefresh(ctx context.Context, id float64, location zoneEnvPlace, now time.Time) (zoneEnvCached, error) {
	current, err := b.zoneCurrentOpenAgri(ctx, location, now)
	if err != nil {
		zoneForecastWarn("OpenAgri", "current", err)
	}
	if !current.Truthy() {
		if current, err = b.zoneCurrentOpenMeteo(ctx, location, now); err != nil {
			zoneForecastWarn("Open-Meteo", "current", err)
		}
	}
	if !current.Truthy() {
		return zoneEnvCached{}, nil
	}
	// parseInt(value || '30') || 30, at least 5 minutes.
	minutes, ok := zoneEnvID(os.Getenv("OPENAGRI_WEATHER_CURRENT_CACHE_MINUTES"))
	if !ok || minutes == 0 {
		minutes = 30
	}
	return b.zoneForecastStore(ctx, id, zoneEnvCurrentKey, current, math.Max(5, minutes), now)
}

// zoneForecastRefresh asks both providers once and stores what they gave. The
// zero entry without an error means nothing usable arrived: nothing is written.
func (b *backend) zoneForecastRefresh(ctx context.Context, id float64, location zoneEnvPlace, now time.Time) (zoneEnvCached, error) {
	primary, err := b.zoneForecastOpenAgri(ctx, location, now)
	if err != nil {
		zoneForecastWarn("OpenAgri", "forecast", err)
	}
	supplement, err := b.zoneForecastOpenMeteo(ctx, location, now)
	if err != nil {
		zoneForecastWarn("Open-Meteo", "forecast", err)
	}
	merged := zoneForecastMerge(primary, supplement)
	if !merged.Truthy() {
		return zoneEnvCached{}, nil
	}
	// parseInt(value || '120') || 120, at least 10 minutes.
	minutes, ok := zoneEnvID(os.Getenv("OPENAGRI_WEATHER_FORECAST_CACHE_MINUTES"))
	if !ok || minutes == 0 {
		minutes = 120
	}
	return b.zoneForecastStore(ctx, id, zoneEnvForecastKey, merged, math.Max(10, minutes), now)
}
