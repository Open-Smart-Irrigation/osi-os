package main

// Completed-day dendrometer weather against a fake transport and a disposable
// copy of the seed: no test here opens a connection.

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	daWeatherTestOpenAgri = `{"data":[
		{"values":{"temperature_2m":20,"relative_humidity_2m":50,"precipitation":0.24}},
		{"values":{"temperature_2m":25,"relative_humidity_2m":40,"precipitation":1}},
		{"values":{"precipitation":""}},{"values":null},{}]}`
	daWeatherTestNoRain = `{"data":[{"values":{"temperature_2m":25,"relative_humidity_2m":40}}]}`
	// Arrays of unequal length: rain 2.5 mm in two hours, one usable VPD.
	daWeatherTestArchive   = `{"hourly":{"temperature_2m":[18,null],"relative_humidity_2m":[60],"precipitation":[2,0.5,null]}}`
	daWeatherTestNoStation = "DELETE FROM device_data WHERE deveui='WEATHER000000001'"
)

// daWeatherTestBackend is daSeeded with coordinates and a fake transport.
func daWeatherTestBackend(t *testing.T, answer func(*http.Request) (int, string, error)) (*backend, *zoneForecastFake) {
	t.Helper()
	for _, name := range []string{"URL", "BASE_URL", "BEARER_TOKEN", "USERNAME", "PASSWORD", "RADIUS_KM"} {
		t.Setenv("OPENAGRI_WEATHER_"+name, "")
	}
	b := daSeeded(t)
	daStatements(t, b, "UPDATE irrigation_zones SET latitude=46.5, longitude=7 WHERE id=1")
	fake := &zoneForecastFake{answer: answer}
	b.forecastHTTP = fake
	return b, fake
}

// daWeatherTestDay runs forZone for the fixture day with provider control off.
func daWeatherTestDay(t *testing.T, b *backend) (daWeather, []string) {
	t.Helper()
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	date, start, end := daZoneDayWindow(now, "UTC")
	var warnings []string
	weather, err := b.daWeatherInputs(t.Context(), 1, "Fixture Zone", date, start, end, now, false,
		func(text string) { warnings = append(warnings, text) })
	if err != nil {
		t.Fatal(err)
	}
	return weather, warnings
}

// daWeatherTestValues is the observed day beside what control may use.
func daWeatherTestValues(weather daWeather) jsvalue.Value {
	p := jsvalue.Property
	return jsvalue.Obj(
		p("rain", weather.rain.Get("daily_mm")),
		p("rain_source", weather.rain.Get("source")),
		p("hours", weather.rain.Get("covered_hours")),
		p("vpd", weather.observedVPD.Get("vpd_max_kpa")),
		p("vpd_source", weather.observedVPD.Get("vpd_source")),
		p("control_rain", weather.decisionRain.Get("daily_mm")),
		p("control_vpd", weather.vpd.Get("vpd_max_kpa")),
	)
}

func daWeatherTestPaths(fake *zoneForecastFake) []string {
	var out []string
	for _, request := range fake.requests {
		out = append(out, request.Method+" "+request.URL.Host+request.URL.Path)
	}
	return out
}

func TestDendroWeatherOpenAgriDayIsStoredAndReused(t *testing.T) {
	down := false
	b, fake := daWeatherTestBackend(t, func(*http.Request) (int, string, error) {
		if down {
			return 503, "synthetic-provider-body", nil
		}
		return 200, daWeatherTestOpenAgri, nil
	})
	daStatements(t, b, daWeatherTestNoStation)
	t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test/")
	t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-bearer")

	daRun(t, b, daFixedNow)
	if len(fake.requests) != 1 {
		t.Fatalf("requests %q", daWeatherTestPaths(fake))
	}
	request := fake.requests[0]
	if request.Method != http.MethodPost || request.URL.String() != "http://openagri.test/api/v1/history/hourly/" ||
		request.Header.Get("Authorization") != "Bearer synthetic-bearer" || request.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%s %s", request.Method, request.URL)
	}
	body := `{"lat":46.5,"lon":7,"start":"2026-07-10","end":"2026-07-10",` +
		`"variables":["temperature_2m","relative_humidity_2m","precipitation"],"radius_km":10}`
	if fake.bodies[0] != body {
		t.Fatalf("body %s", fake.bodies[0])
	}

	const stored = `SELECT sync_version, computed_at, rainfall_mm, vpd_max_kpa, vpd_source,
		json_extract(recommendation_json,'$.rain.source') AS source,
		json_extract(recommendation_json,'$.rain.covered_hours') AS hours,
		json_extract(recommendation_json,'$.rain.daily_status') AS status,
		json_extract(recommendation_json,'$.weather_control.decision_rain.daily_mm') AS control_rain,
		json_extract(recommendation_json,'$.weather_control.decision_vpd.vpd_source') AS control_vpd
		FROM zone_daily_recommendations WHERE date = ?`
	want := daJSON(t, `[{"sync_version":0,"computed_at":"2026-07-11T12:00:00.000Z","rainfall_mm":1.2,"vpd_max_kpa":1.901,
		"vpd_source":"openagri","source":"openagri","hours":2,"status":"unknown","control_rain":null,"control_vpd":"unavailable"}]`)
	daEqual(t, "first run", daRows(t, b, stored, daDate), want)

	const advice = "SELECT irrigation_action, action_reasoning, recommendation_json FROM zone_daily_recommendations WHERE zone_id=1 AND date=?"
	before, err := jsvalue.Stringify(daRows(t, b, advice, daDate))
	if err != nil {
		t.Fatal(err)
	}

	// A replay without any answer keeps the row: a lost value would rewrite it.
	down = true
	second := daRun(t, b, "2026-07-11T13:00:00.000Z")
	daEqual(t, "replay", daRows(t, b, stored, daDate), want)
	daEqual(t, "unchanged advice", daRows(t, b, advice, daDate), daJSON(t, string(before)))
	warnings := []string{
		"OpenAgri weather failed zone Fixture Zone: status=503 reason=http_error",
		"Weather API failed zone Fixture Zone: status=503 reason=http_error",
	}
	if !slices.Equal(second.warnings, warnings) {
		t.Fatalf("warnings %q", second.warnings)
	}

	weather, _ := daWeatherTestDay(t, b)
	daEqual(t, "reused", daWeatherTestValues(weather), daJSON(t, `{"rain":1.2,"rain_source":"openagri","hours":2,
		"vpd":1.901,"vpd_source":"openagri","control_rain":null,"control_vpd":null}`))
	if from := weather.control.Get("provider_reused_from_computed_at").MustString(); from != daFixedNow {
		t.Fatalf("reused from %s", from)
	}
}

func TestDendroWeatherProviderFallbackAndRain(t *testing.T) {
	const (
		token   = "POST openagri.test/api/v1/auth/token"
		history = "POST openagri.test/api/v1/history/hourly/"
		archive = "GET archive-api.open-meteo.com/v1/archive"
		meteo   = `{"rain":2.5,"rain_source":"open_meteo","hours":2,"vpd":0.826,"vpd_source":"open_meteo",
			"control_rain":null,"control_vpd":null}`
		unknown = `{"rain":null,"rain_source":"none","hours":null,"vpd":null,"vpd_source":"unavailable",
			"control_rain":null,"control_vpd":null}`
	)
	for _, c := range []struct {
		name            string
		openAgri, login bool
		history         int
		historyBody     string
		archive         int
		statement       string
		paths, warnings []string
		want            string
	}{
		{name: "OpenAgri unconfigured", archive: 200, paths: []string{archive}, want: meteo},
		{name: "OpenAgri fails after login", openAgri: true, login: true, history: 500, archive: 200,
			paths:    []string{token, history, archive},
			warnings: []string{"OpenAgri weather failed zone Fixture Zone: status=500 reason=http_error"}, want: meteo},
		{name: "OpenAgri has no rows", openAgri: true, history: 200, historyBody: `{"data":[]}`, archive: 200,
			paths: []string{history, archive}, want: meteo},
		{name: "reported zero needs no supplement", openAgri: true, history: 200,
			historyBody: `{"data":[{"values":{"precipitation":0}}]}`, paths: []string{history},
			want: `{"rain":0,"rain_source":"openagri","hours":1,"vpd":null,"vpd_source":"unavailable",
				"control_rain":null,"control_vpd":null}`},
		{name: "rain supplement", openAgri: true, history: 200, historyBody: daWeatherTestNoRain, archive: 200,
			paths: []string{history, archive},
			want: `{"rain":2.5,"rain_source":"open_meteo","hours":2,"vpd":1.901,"vpd_source":"openagri",
				"control_rain":null,"control_vpd":null}`},
		{name: "rain supplement fails", openAgri: true, history: 200, historyBody: daWeatherTestNoRain, archive: 502,
			paths:    []string{history, archive},
			warnings: []string{"Open-Meteo rain failed zone Fixture Zone: status=502 reason=http_error"},
			want: `{"rain":null,"rain_source":"none","hours":null,"vpd":1.901,"vpd_source":"openagri",
				"control_rain":null,"control_vpd":null}`},
		{name: "no coordinates", openAgri: true, statement: "UPDATE irrigation_zones SET latitude=NULL WHERE id=1", want: unknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, fake := daWeatherTestBackend(t, func(r *http.Request) (int, string, error) {
				switch r.URL.Path {
				case "/api/v1/auth/token":
					return 200, `{"jwt_token":"synthetic-jwt"}`, nil
				case "/api/v1/history/hourly/":
					return c.history, c.historyBody, nil
				}
				return c.archive, daWeatherTestArchive, nil
			})
			daStatements(t, b, daWeatherTestNoStation)
			if c.statement != "" {
				daStatements(t, b, c.statement)
			}
			if c.openAgri {
				t.Setenv("OPENAGRI_WEATHER_URL", "http://openagri.test")
				if c.login {
					t.Setenv("OPENAGRI_WEATHER_USERNAME", "synthetic user")
					t.Setenv("OPENAGRI_WEATHER_PASSWORD", "synthetic&password")
				} else {
					t.Setenv("OPENAGRI_WEATHER_BEARER_TOKEN", "synthetic-bearer")
				}
			}

			weather, warnings := daWeatherTestDay(t, b)
			daEqual(t, c.name, daWeatherTestValues(weather), daJSON(t, c.want))
			if paths := daWeatherTestPaths(fake); !slices.Equal(paths, c.paths) {
				t.Fatalf("requests %q", paths)
			}
			if !slices.Equal(warnings, c.warnings) {
				t.Fatalf("warnings %q", warnings)
			}
			if c.login && (fake.bodies[0] != "username=synthetic+user&password=synthetic%26password" ||
				fake.requests[1].Header.Get("Authorization") != "Bearer synthetic-jwt") {
				t.Fatal("login form or token not used")
			}
			if last := len(fake.requests) - 1; last >= 0 && c.paths[last] == archive {
				want := "https://archive-api.open-meteo.com/v1/archive?latitude=46.5&longitude=7" +
					"&hourly=temperature_2m,relative_humidity_2m,precipitation&timezone=UTC&start_date=2026-07-10&end_date=2026-07-10"
				if got := fake.requests[last].URL.String(); got != want {
					t.Fatalf("archive URL %s", got)
				}
			}
		})
	}
}

func TestDendroWeatherLocalValuesTakePrecedence(t *testing.T) {
	b, fake := daWeatherTestBackend(t, func(*http.Request) (int, string, error) {
		return 200, daWeatherTestArchive, nil
	})
	daStatements(t, b, `UPDATE zone_daily_environment SET rainfall_mm=3, rain_coverage='complete',
		rain_selected_deveui='A840410000000001', rain_policy_version=1 WHERE zone_id=1 AND date='2026-07-10'`)

	weather, warnings := daWeatherTestDay(t, b)
	daEqual(t, "local", daWeatherTestValues(weather), daJSON(t, `{"rain":3,"rain_source":"local_gauge","hours":null,
		"vpd":2.334,"vpd_source":"local_sensor","control_rain":3,"control_vpd":2.334}`))
	if len(fake.requests) != 1 || len(warnings) != 0 {
		t.Fatalf("requests %q, warnings %q", daWeatherTestPaths(fake), warnings)
	}
}
