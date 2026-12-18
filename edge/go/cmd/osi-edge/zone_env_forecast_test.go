package main

// Forecast and current-weather refresh against a fake transport: no test here opens a connection.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	zoneForecastTestMeteoURL = "https://api.open-meteo.com/v1/forecast?latitude=46.5&longitude=7" +
		"&hourly=temperature_2m,relative_humidity_2m,precipitation,precipitation_probability,wind_speed_10m,wind_direction_10m" +
		"&daily=weather_code,precipitation_sum,precipitation_probability_max,et0_fao_evapotranspiration,temperature_2m_min,temperature_2m_max" +
		"&forecast_days=6&timezone=UTC&timeformat=unixtime"
	zoneForecastTestStale = `{"source":"open_meteo","observedAt":"2026-06-15T09:00:00Z",
		"hours":[{"time":"2026-06-15T13:00:00Z","rainMm":2}],"days":[]}`
)

type zoneForecastFake struct {
	requests []*http.Request
	bodies   []string
	answer   func(*http.Request) (int, string, error)
}

func (f *zoneForecastFake) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		body, _ = io.ReadAll(request.Body)
		request.Body.Close()
	}
	f.requests, f.bodies = append(f.requests, request), append(f.bodies, string(body))
	status, answer, err := f.answer(request)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
}

// zoneForecastTestMeteo is one elapsed and one coming hour and one day.
func zoneForecastTestMeteo() string {
	return fmt.Sprintf(`{"utc_offset_seconds":0,
		"hourly":{"time":[%d,%d],"precipitation":[0.5,1.5],"temperature_2m":[19,21]},
		"daily":{"time":[%d],"et0_fao_evapotranspiration":[5]}}`,
		zoneEnvTestNow.Add(-time.Hour).Unix(), zoneEnvTestNow.Add(time.Hour).Unix(),
		zoneEnvTestNow.Truncate(24*time.Hour).Unix())
}

func zoneForecastTestBackend(t *testing.T, answer func(*http.Request) (int, string, error)) (*backend, *zoneForecastFake) {
	t.Helper()
	for _, name := range []string{"URL", "BEARER_TOKEN", "USERNAME", "PASSWORD", "FORECAST_CACHE_MINUTES", "CURRENT_CACHE_MINUTES"} {
		t.Setenv("OPENAGRI_WEATHER_"+name, "")
	}
	b := zoneEnvTestBackend(t, "0")
	// A live current entry keeps current weather off the fake transport; the
	// TestZoneCurrent tests replace or remove it.
	zoneEnvTestExec(t, b, `UPDATE irrigation_zones SET latitude=46.5, longitude=7 WHERE id=1`,
		`INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,observed_at,fetched_at,expires_at)
			VALUES(1,'online_current_v2','open_meteo','{"source":"open_meteo","airTemperatureC":18}',
			'2026-06-15T11:45:00Z','2026-06-15T11:45:00Z','2026-06-15T12:30:00Z')`)
	fake := &zoneForecastFake{answer: answer}
	b.forecastHTTP = fake
	return b, fake
}

// zoneWeatherTestRow is the stored cache row as one string, "" for none.
func zoneWeatherTestRow(t *testing.T, b *backend, key string) string {
	t.Helper()
	var row string
	err := b.db.QueryRow(`SELECT COALESCE((SELECT source||'|'||observed_at||'|'||fetched_at||'|'||expires_at||'|'||payload_json
		FROM zone_weather_cache WHERE zone_id=1 AND cache_key=?),'')`, key).Scan(&row)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestZoneForecastRefreshUpsertsAndServesLiveCache(t *testing.T) {
	b, fake := zoneForecastTestBackend(t, func(*http.Request) (int, string, error) {
		return 200, zoneForecastTestMeteo(), nil
	})
	// A URL without credentials calls no OpenAgri endpoint.
	t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")

	want := map[string]string{
		"forecast.source":                   `"open_meteo"`,
		"forecast.cacheStatus":              `"live"`,
		"forecast.observedAt":               `"2026-06-15T12:00:00.000Z"`,
		"forecast.expiresAt":                `"2026-06-15T14:00:00.000Z"`,
		"forecast.rainFocus.totalNext24hMm": "1.5",
		"forecast.rainFocus.nextRainEta":    `"2026-06-15T13:00:00.000Z"`,
		"forecast.rainFocus.daily.0.date":   `"2026-06-15"`,
		// The water section reads the row this request wrote.
		"water.rainTodayMm":                   "0.5",
		"agronomic.current.referenceEt0MmDay": "5",
	}
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 1 || fake.requests[0].Method != http.MethodGet || fake.requests[0].URL.String() != zoneForecastTestMeteoURL {
		t.Fatalf("requests = %d %v", len(fake.requests), fake.requests)
	}
	if _, ok := fake.requests[0].Context().Deadline(); !ok {
		t.Error("provider request has no deadline")
	}
	row := zoneWeatherTestRow(t, b, "forecast_v2")
	if prefix := `open_meteo|2026-06-15T12:00:00.000Z|2026-06-15T12:00:00.000Z|2026-06-15T14:00:00.000Z|{"source":"open_meteo",`; !strings.HasPrefix(row, prefix) {
		t.Fatalf("row = %s", row)
	}

	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 1 || zoneWeatherTestRow(t, b, "forecast_v2") != row {
		t.Fatalf("live cache: %d requests", len(fake.requests))
	}

	zoneEnvTestExec(t, b, `UPDATE zone_weather_cache SET expires_at='2026-06-15T11:00:00Z', fetched_at='2026-06-15T09:00:00Z'
		WHERE cache_key='forecast_v2'`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 2 || zoneWeatherTestRow(t, b, "forecast_v2") != row {
		t.Fatalf("expired cache: %d requests, row %s", len(fake.requests), zoneWeatherTestRow(t, b, "forecast_v2"))
	}
}

func TestZoneForecastMergesOpenAgriWithOpenMeteoDays(t *testing.T) {
	b, fake := zoneForecastTestBackend(t, func(r *http.Request) (int, string, error) {
		switch r.URL.Path {
		case "/api/v1/auth/token":
			return 200, `{"jwt_token":"synthetic-jwt"}`, nil
		case "/api/data/forecast5/":
			return 200, `[{"timestamp":"2026-06-15T18:00:00Z","measurement_type":"ambient_temperature","value":"22.456"},
				{"timestamp":"2026-06-15T15:00:00Z","measurement_type":"rainfall_3h","value":3},
				{"timestamp":"2026-06-15T15:00:00Z","measurement_type":"precipitation","value":0.4}]`, nil
		}
		return 200, zoneForecastTestMeteo(), nil
	})
	t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")
	t.Setenv("OPENAGRI_WEATHER_USERNAME", "synthetic user")
	t.Setenv("OPENAGRI_WEATHER_PASSWORD", "synthetic&password")
	t.Setenv("OPENAGRI_WEATHER_FORECAST_CACHE_MINUTES", "5")

	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"forecast.source":                                `"openagri"`,
		"forecast.cacheStatus":                           `"live"`,
		"forecast.expiresAt":                             `"2026-06-15T12:10:00.000Z"`,
		"forecast.rainFocus.totalNext24hMm":              "3",
		"forecast.rainFocus.hourly.0.time":               `"2026-06-15T15:00:00.000Z"`,
		"forecast.rainFocus.hourly.0.rainProbabilityPct": "40",
		"forecast.rainFocus.hourly.1.tempC":              "22.46",
		"forecast.rainFocus.daily.0.date":                `"2026-06-15"`,
		"forecast.rainFocus.daily.0.et0MmDay":            "5",
	})
	if len(fake.requests) != 3 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
	token, forecast, meteo := fake.requests[0], fake.requests[1], fake.requests[2]
	if token.Method != http.MethodPost || token.URL.String() != "http://openagri.test/api/v1/auth/token" ||
		token.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
		fake.bodies[0] != "username=synthetic+user&password=synthetic%26password" {
		t.Errorf("token request: %s %s %q", token.Method, token.URL, fake.bodies[0])
	}
	if forecast.URL.String() != "http://openagri.test/api/data/forecast5/?lat=46.5&lon=7" ||
		forecast.Header.Get("Authorization") != "Bearer synthetic-jwt" {
		t.Errorf("forecast request: %s", forecast.URL)
	}
	if meteo.URL.String() != zoneForecastTestMeteoURL || meteo.Header.Get("Authorization") != "" {
		t.Errorf("supplement request: %s", meteo.URL)
	}
}

func TestZoneForecastFailedRefreshWritesNothing(t *testing.T) {
	answers := []struct {
		name, body, logged string
		status             int
		err                error
	}{
		{name: "transport", logged: "reason=request_failed", err: errors.New("synthetic-leak")},
		{name: "http", logged: "status=500 reason=http_error", status: 500, body: "synthetic-leak"},
		{name: "redirect", logged: "status=302 reason=http_error", status: 302},
		{name: "invalid", logged: "reason=invalid_response", status: 200, body: "synthetic-leak"},
		{name: "oversized", logged: "reason=invalid_response", status: 200, body: strings.Repeat(" ", zoneForecastMaxBody) + "{}"},
		// An empty success is not an error and logs nothing.
		{name: "empty body", status: 200},
		{name: "empty document", status: 200, body: "{}"},
		{name: "empty list", status: 200, body: "[]"},
	}
	for _, answer := range answers {
		for _, cached := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s cached=%t", answer.name, cached), func(t *testing.T) {
				b, fake := zoneForecastTestBackend(t, func(*http.Request) (int, string, error) {
					return answer.status, answer.body, answer.err
				})
				t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")
				t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-bearer")
				want := map[string]string{
					"forecast.available":   "false",
					"forecast.cacheStatus": `"miss"`,
					"forecast.rainFocus":   "null",
					"forecast.warnings":    "undefined",
				}
				if cached {
					zoneEnvTestExec(t, b, `INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,observed_at,fetched_at,expires_at)
						VALUES(1,'forecast_v2','open_meteo','`+zoneForecastTestStale+`','2026-06-15T09:00:00Z',
						'2026-06-15T09:00:00Z','2026-06-15T11:00:00Z')`)
					want = map[string]string{
						"forecast.cacheStatus":              `"stale"`,
						"forecast.expiresAt":                `"2026-06-15T11:00:00Z"`,
						"forecast.rainFocus.totalNext24hMm": "2",
					}
				}
				before := zoneWeatherTestRow(t, b, "forecast_v2")
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				t.Cleanup(func() { log.SetOutput(previous) })

				zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
				// A static bearer skips the token request.
				if len(fake.requests) != 2 {
					t.Errorf("requests = %d", len(fake.requests))
				}
				if after := zoneWeatherTestRow(t, b, "forecast_v2"); after != before {
					t.Errorf("row changed: %s", after)
				}
				got := logs.String()
				if answer.logged == "" && strings.Contains(got, "forecast failed") || !strings.Contains(got, answer.logged) {
					t.Errorf("log = %q, want %q", got, answer.logged)
				}
				for _, secret := range []string{"synthetic-leak", "synthetic-bearer", "openagri.test"} {
					if strings.Contains(got, secret) {
						t.Errorf("log carries %q", secret)
					}
				}
			})
		}
	}
}

func TestZoneForecastUpsertFailureIsUnavailable(t *testing.T) {
	b, _ := zoneForecastTestBackend(t, func(*http.Request) (int, string, error) {
		return 200, zoneForecastTestMeteo(), nil
	})
	// farmDB keeps one connection for this isolated fixture.
	zoneEnvTestExec(t, b, "PRAGMA query_only = ON")
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"forecast.available":   "false",
		"forecast.cacheStatus": `"miss"`,
		"forecast.warnings":    `["weather_provider_unavailable"]`,
	})
	if row := zoneWeatherTestRow(t, b, "forecast_v2"); row != "" {
		t.Errorf("row = %s", row)
	}
}

func TestZoneForecastWithoutLocationCallsNothing(t *testing.T) {
	b, fake := zoneForecastTestBackend(t, func(*http.Request) (int, string, error) {
		return 200, zoneForecastTestMeteo(), nil
	})
	zoneEnvTestExec(t, b, `UPDATE irrigation_zones SET latitude=NULL, longitude=NULL WHERE id=1`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"forecast.cacheStatus": `"miss"`})
	if len(fake.requests) != 0 {
		t.Errorf("requests = %d", len(fake.requests))
	}
}

const (
	zoneCurrentTestMeteoURL = "https://api.open-meteo.com/v1/forecast?latitude=46.5&longitude=7" +
		"&current=temperature_2m,relative_humidity_2m,precipitation,cloud_cover,pressure_msl,wind_speed_10m,wind_direction_10m" +
		"&timezone=UTC&timeformat=unixtime"
	zoneCurrentTestAgri = `{"data":{"dt":1781524500,"main":{"temp":22.456,"humidity":61.26,"pressure":1012.34},
		"weather":[{"description":"synthetic clouds"}],"wind":{"speed":3.456,"deg":181.25}}}`
)

// zoneCurrentTestMeteo answers both Open-Meteo requests.
func zoneCurrentTestMeteo(r *http.Request) string {
	if !r.URL.Query().Has("current") {
		return zoneForecastTestMeteo()
	}
	return fmt.Sprintf(`{"utc_offset_seconds":7200,"current":{"time":%d,"temperature_2m":17.456,
		"relative_humidity_2m":70.04,"precipitation":0.126,"cloud_cover":80,"pressure_msl":1009.96,
		"wind_speed_10m":2.344,"wind_direction_10m":90}}`, zoneEnvTestNow.Add(-15*time.Minute).Unix())
}

// zoneCurrentTestBackend has no current entry and a live forecast entry, so
// every request on the fake transport is a current-weather one.
func zoneCurrentTestBackend(t *testing.T, answer func(*http.Request) (int, string, error)) (*backend, *zoneForecastFake) {
	t.Helper()
	b, fake := zoneForecastTestBackend(t, answer)
	zoneEnvTestExec(t, b, `DELETE FROM zone_weather_cache`,
		`INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,observed_at,fetched_at,expires_at)
			VALUES(1,'forecast_v2','open_meteo','`+zoneForecastTestStale+`','2026-06-15T09:00:00Z',
			'2026-06-15T09:00:00Z','2026-06-15T13:00:00Z')`)
	return b, fake
}

func zoneCurrentTestStale(t *testing.T, b *backend) {
	t.Helper()
	zoneEnvTestExec(t, b, `INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,observed_at,fetched_at,expires_at)
		VALUES(1,'online_current_v2','open_meteo','{"source":"open_meteo","airTemperatureC":12}',
		'2026-06-15T09:00:00Z','2026-06-15T09:00:00Z','2026-06-15T11:00:00Z')`)
}

func TestZoneCurrentOpenAgriUpsertsAndBypassesLiveCache(t *testing.T) {
	b, fake := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
		if r.URL.Path == "/api/v1/auth/token" {
			return 200, `{"jwt_token":"synthetic-jwt"}`, nil
		}
		return 200, zoneCurrentTestAgri, nil
	})
	t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")
	t.Setenv("OPENAGRI_WEATHER_USERNAME", "synthetic user")
	t.Setenv("OPENAGRI_WEATHER_PASSWORD", "synthetic&password")

	want := map[string]string{
		"online.available":                           "true",
		"online.source":                              `"openagri"`,
		"online.cacheStatus":                         `"live"`,
		"online.observedAt":                          `"2026-06-15T11:55:00.000Z"`,
		"online.expiresAt":                           `"2026-06-15T12:30:00.000Z"`,
		"online.current.description":                 `"synthetic clouds"`,
		"online.current.airTemperatureC":             "22.46",
		"online.current.relativeHumidityPct":         "61.3",
		"online.current.pressureHpa":                 "1012.3",
		"online.current.windSpeedMps":                "3.46",
		"online.current.windDirectionDeg":            "181.3",
		"online.current.cloudCoverPct":               "null",
		"online.current.rainMm":                      "null",
		"agronomic.preferredSource":                  `"openagri"`,
		"agronomic.current.airTemperatureC":          "22.46",
		"online.current.precipitationProbabilityPct": "null",
	}
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 2 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
	token, weather := fake.requests[0], fake.requests[1]
	if token.Method != http.MethodPost || token.URL.String() != "http://openagri.test/api/v1/auth/token" ||
		fake.bodies[0] != "username=synthetic+user&password=synthetic%26password" {
		t.Errorf("token request: %s %s %q", token.Method, token.URL, fake.bodies[0])
	}
	if weather.Method != http.MethodGet || weather.URL.String() != "http://openagri.test/api/data/weather/?lat=46.5&lon=7" ||
		weather.Header.Get("Authorization") != "Bearer synthetic-jwt" {
		t.Errorf("weather request: %s %s", weather.Method, weather.URL)
	}
	row := zoneWeatherTestRow(t, b, "online_current_v2")
	if prefix := `openagri|2026-06-15T11:55:00.000Z|2026-06-15T12:00:00.000Z|2026-06-15T12:30:00.000Z|{"source":"openagri",`; !strings.HasPrefix(row, prefix) {
		t.Fatalf("row = %s", row)
	}

	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 2 || zoneWeatherTestRow(t, b, "online_current_v2") != row {
		t.Fatalf("live cache: %d requests", len(fake.requests))
	}
}

func TestZoneCurrentFallsBackToOpenMeteo(t *testing.T) {
	cases := []struct {
		name, url, body string
		status, calls   int
	}{
		{name: "no url", calls: 1},
		{name: "failure", url: "http://openagri.test", status: 500, calls: 2},
		{name: "no main", url: "http://openagri.test", status: 200, body: `{"data":{"main":null}}`, calls: 2},
		{name: "bad time", url: "http://openagri.test", status: 200, body: `{"data":{"dt":"soon","main":{}}}`, calls: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, fake := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
				if r.URL.Host == "openagri.test" {
					return c.status, c.body, nil
				}
				return 200, zoneCurrentTestMeteo(r), nil
			})
			t.Setenv("OPENAGRI_WEATHER_URL", c.url)
			t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-bearer")
			zoneCurrentTestStale(t, b)
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
				"online.source":                  `"open_meteo"`,
				"online.cacheStatus":             `"live"`,
				"online.observedAt":              `"2026-06-15T11:45:00.000Z"`,
				"online.current.description":     "null",
				"online.current.airTemperatureC": "17.46",
				"online.current.pressureHpa":     "1010",
				"online.current.cloudCoverPct":   "80",
				"online.current.rainMm":          "0.13",
			})
			if len(fake.requests) != c.calls {
				t.Fatalf("requests = %d, want %d", len(fake.requests), c.calls)
			}
			if got := fake.requests[c.calls-1].URL.String(); got != zoneCurrentTestMeteoURL {
				t.Errorf("fallback request: %s", got)
			}
			if row := zoneWeatherTestRow(t, b, "online_current_v2"); !strings.HasPrefix(row, "open_meteo|2026-06-15T11:45:00.000Z|2026-06-15T12:00:00.000Z|") {
				t.Errorf("row = %s", row)
			}
		})
	}
}

func TestZoneCurrentCacheLifetime(t *testing.T) {
	for _, c := range []struct{ value, expires string }{
		{"", "2026-06-15T12:30:00.000Z"},
		{"45", "2026-06-15T12:45:00.000Z"},
		{"1", "2026-06-15T12:05:00.000Z"},
		{"0", "2026-06-15T12:30:00.000Z"},
		{"synthetic", "2026-06-15T12:30:00.000Z"},
	} {
		t.Run(c.value, func(t *testing.T) {
			b, _ := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
				return 200, zoneCurrentTestMeteo(r), nil
			})
			t.Setenv("OPENAGRI_WEATHER_CURRENT_CACHE_MINUTES", c.value)
			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"online.expiresAt": `"` + c.expires + `"`})
		})
	}
}

func TestZoneCurrentFailedRefreshWritesNothing(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			b, fake := zoneCurrentTestBackend(t, func(*http.Request) (int, string, error) {
				return 0, "", errors.New("synthetic-leak")
			})
			t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")
			t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-bearer")
			want := map[string]string{
				"online.available":   "false",
				"online.cacheStatus": `"miss"`,
				"online.current":     "null",
				"online.warnings":    "undefined",
			}
			if cached {
				zoneCurrentTestStale(t, b)
				want = map[string]string{
					"online.cacheStatus":             `"stale"`,
					"online.expiresAt":               `"2026-06-15T11:00:00Z"`,
					"online.current.airTemperatureC": "12",
				}
			}
			before := zoneWeatherTestRow(t, b, "online_current_v2")
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })

			zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
			if len(fake.requests) != 2 {
				t.Errorf("requests = %d", len(fake.requests))
			}
			if after := zoneWeatherTestRow(t, b, "online_current_v2"); after != before {
				t.Errorf("row changed: %s", after)
			}
			got := logs.String()
			for _, line := range []string{"OpenAgri current failed", "Open-Meteo current failed", "reason=request_failed"} {
				if !strings.Contains(got, line) {
					t.Errorf("log = %q, want %q", got, line)
				}
			}
			for _, secret := range []string{"synthetic-leak", "synthetic-bearer", "openagri.test", "open-meteo.com"} {
				if strings.Contains(got, secret) {
					t.Errorf("log carries %q", secret)
				}
			}
		})
	}
}

func TestZoneCurrentUpsertFailureIsUnavailable(t *testing.T) {
	b, _ := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
		return 200, zoneCurrentTestMeteo(r), nil
	})
	// farmDB keeps one connection for this isolated fixture.
	zoneEnvTestExec(t, b, "PRAGMA query_only = ON")
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"online.available":   "false",
		"online.cacheStatus": `"miss"`,
		"online.warnings":    `["weather_provider_unavailable"]`,
	})
	if row := zoneWeatherTestRow(t, b, "online_current_v2"); row != "" {
		t.Errorf("row = %s", row)
	}
}

func TestZoneCurrentKeepsLocalSensorPrecedence(t *testing.T) {
	b, _ := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
		return 200, zoneCurrentTestMeteo(r), nil
	})
	zoneEnvTestExec(t, b,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
			VALUES('A840410000000001','Probe','DRAGINO_LSN50',1,1,'2026-01-01','2026-01-01')`,
		`INSERT INTO device_data(deveui,recorded_at,ambient_temperature,relative_humidity)
			VALUES('A840410000000001','2026-06-15T11:00:00Z',20,50)`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"online.current.airTemperatureC":        "17.46",
		"agronomic.preferredSource":             `"local"`,
		"agronomic.current.thermodynamicSource": `"local"`,
		"agronomic.current.airTemperatureC":     "20",
		"agronomic.current.relativeHumidityPct": "50",
	})
}

func TestZoneCurrentAndForecastShareTransport(t *testing.T) {
	b, fake := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
		return 200, zoneCurrentTestMeteo(r), nil
	})
	zoneEnvTestExec(t, b, `DELETE FROM zone_weather_cache`)
	want := map[string]string{
		"online.cacheStatus":              `"live"`,
		"online.current.airTemperatureC":  "17.46",
		"forecast.cacheStatus":            `"live"`,
		"forecast.rainFocus.daily.0.date": `"2026-06-15"`,
	}
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), want)
	if len(fake.requests) != 2 || fake.requests[0].URL.String() != zoneCurrentTestMeteoURL ||
		fake.requests[1].URL.String() != zoneForecastTestMeteoURL {
		t.Errorf("requests = %d %v", len(fake.requests), fake.requests)
	}
}

func TestZoneCurrentWithoutLocationCallsNothing(t *testing.T) {
	b, fake := zoneCurrentTestBackend(t, func(r *http.Request) (int, string, error) {
		return 200, zoneCurrentTestMeteo(r), nil
	})
	zoneEnvTestExec(t, b, `UPDATE irrigation_zones SET latitude=NULL, longitude=NULL WHERE id=1`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{"online.cacheStatus": `"miss"`})
	if len(fake.requests) != 0 || zoneWeatherTestRow(t, b, "online_current_v2") != "" {
		t.Errorf("requests = %d", len(fake.requests))
	}
}
