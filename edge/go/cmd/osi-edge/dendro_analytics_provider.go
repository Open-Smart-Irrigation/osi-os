package main

// The provider requests of osi-dendro-analytics/weather-inputs.js at 86d3e16c
// for one completed day: OpenAgri history first; the Open-Meteo archive answers
// when OpenAgri gives nothing and supplies rain when OpenAgri has none. They go
// through forecastClient, so a warning carries no URL, credential or body, and
// they run only with a transport in backend.forecastHTTP.

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// daWeatherClient is the analytics module's requestJson: 10 s without progress
// and 15 s for the whole exchange.
func (b *backend) daWeatherClient() forecastClient {
	return forecastClient{b.forecastHTTP, forecastAgentTimeout, 10 * time.Second, 15 * time.Second}
}

// daFetched is one provider's day. rain and vpd are null when unknown.
type daFetched struct {
	rain, vpd             jsvalue.Value
	rainSource, vpdSource string
	hours                 float64
}

// daFoldWeather reduces {temperature, humidity, precipitation} hours. It is nil
// when no hour carries a usable value; rain without one is unknown, never 0.
func daFoldWeather(source string, hours [][3]jsvalue.Value) *daFetched {
	sum, covered := 0.0, 0
	highest := jsvalue.Nil()
	for _, hour := range hours {
		if mm, ok := zoneEnvNumber(hour[2]); ok && mm >= 0 {
			sum += mm
			covered++
		}
		if v := daVPD(hour[0], hour[1]); v.Kind != jsvalue.Null && (highest.Kind == jsvalue.Null || v.Num > highest.Num) {
			highest = v
		}
	}
	if covered == 0 && highest.Kind == jsvalue.Null {
		return nil
	}
	out := &daFetched{rain: jsvalue.Nil(), vpd: highest, vpdSource: "unavailable", hours: float64(covered)}
	if covered > 0 {
		out.rain, out.rainSource = zoneEnvNum(sum, 1), source
	}
	if highest.Kind != jsvalue.Null {
		out.vpdSource = source
	}
	return out
}

// daOpenAgriWeather is fetchOpenAgriWeather: nil without a token or a row.
func (b *backend) daOpenAgriWeather(ctx context.Context, base string, lat, lon jsvalue.Value, day string) (weather *daFetched, err error) {
	defer jsvalue.CatchConversion(&err)
	token, err := b.daWeatherClient().openAgriToken(ctx, base)
	if err != nil || token == "" {
		return nil, err
	}
	radius := jsvalue.Str(os.Getenv("OPENAGRI_WEATHER_RADIUS_KM")).MustNumber()
	if !(radius > 0) || math.IsInf(radius, 0) {
		radius = 10
	}
	p := jsvalue.Property
	body, err := jsvalue.Stringify(jsvalue.Obj(
		p("lat", jsvalue.Num(lat.MustNumber())),
		p("lon", jsvalue.Num(lon.MustNumber())),
		p("start", jsvalue.Str(day)),
		p("end", jsvalue.Str(day)),
		p("variables", jsvalue.Arr(jsvalue.Str("temperature_2m"), jsvalue.Str("relative_humidity_2m"), jsvalue.Str("precipitation"))),
		p("radius_km", jsvalue.Num(radius)),
	))
	if err != nil {
		return nil, err
	}
	response, err := b.daWeatherClient().request(ctx, http.MethodPost, base+"/api/v1/history/hourly/",
		http.Header{"Authorization": {"Bearer " + token}, "Content-Type": {"application/json"}}, string(body))
	data := response.Get("data")
	if err != nil || data.Kind != jsvalue.Array {
		return nil, err
	}
	hours := make([][3]jsvalue.Value, len(data.List))
	for i, row := range data.List {
		values := row.Get("values")
		hours[i] = [3]jsvalue.Value{values.Get("temperature_2m"), values.Get("relative_humidity_2m"), values.Get("precipitation")}
	}
	return daFoldWeather("openagri", hours), nil
}

// daOpenMeteoWeather is fetchOpenMeteoWeather on the archive API.
func (b *backend) daOpenMeteoWeather(ctx context.Context, lat, lon jsvalue.Value, timezone, day string) (weather *daFetched, err error) {
	defer jsvalue.CatchConversion(&err)
	target := "https://archive-api.open-meteo.com/v1/archive?latitude=" + url.QueryEscape(lat.MustString()) +
		"&longitude=" + url.QueryEscape(lon.MustString()) +
		"&hourly=temperature_2m,relative_humidity_2m,precipitation" +
		"&timezone=" + url.QueryEscape(timezone) +
		"&start_date=" + url.QueryEscape(day) + "&end_date=" + url.QueryEscape(day)
	response, err := b.daWeatherClient().request(ctx, http.MethodGet, target, http.Header{}, "")
	hourly := response.Get("hourly")
	if err != nil || !hourly.Truthy() {
		return nil, err
	}
	var series [3][]jsvalue.Value
	for i, name := range []string{"temperature_2m", "relative_humidity_2m", "precipitation"} {
		if values := hourly.Get(name); values.Kind == jsvalue.Array {
			series[i] = values.List
		}
	}
	hours := make([][3]jsvalue.Value, max(len(series[0]), len(series[1]), len(series[2])))
	for i := range hours {
		for j, values := range series {
			if i < len(values) {
				hours[i][j] = values[i]
			}
		}
	}
	return daFoldWeather("open_meteo", hours), nil
}

// daProviderWeather is the request half of forZone, nil when neither provider
// answers. A failure is a warning; the caller then reuses the stored day.
func (b *backend) daProviderWeather(ctx context.Context, zoneName string, lat, lon jsvalue.Value, timezone, day string,
	warn func(string)) *daFetched {
	failed := func(what string, err error) {
		if err != nil {
			warn(what + " failed zone " + zoneName + ": " + err.Error())
		}
	}
	var weather *daFetched
	var err error
	base := strings.TrimRight(jsvalue.Trim(cmp.Or(os.Getenv("OPENAGRI_WEATHER_URL"), os.Getenv("OPENAGRI_WEATHER_BASE_URL"))), "/")
	if base != "" {
		weather, err = b.daOpenAgriWeather(ctx, base, lat, lon, day)
		failed("OpenAgri weather", err)
	}
	if weather == nil {
		weather, err = b.daOpenMeteoWeather(ctx, lat, lon, timezone, day)
		failed("Weather API", err)
	} else if weather.rain.Kind == jsvalue.Null {
		meteo, err := b.daOpenMeteoWeather(ctx, lat, lon, timezone, day)
		failed("Open-Meteo rain", err)
		if meteo != nil && meteo.rain.Kind != jsvalue.Null {
			weather.rain, weather.rainSource, weather.hours = meteo.rain, meteo.rainSource, meteo.hours
		}
	}
	return weather
}
