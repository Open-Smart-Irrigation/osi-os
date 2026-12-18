package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const analysisSeriesLSN50 = "A840410000000010"

// analysisSeriesFixture: a Zurich zone with an LSN50 without Chameleon, a
// station, a provider location and two agronomy days, plus a second account's
// zone and Kiwi.
var analysisSeriesFixture = []string{
	`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
		VALUES(2,'second','synthetic-unused','2026-01-01','viewer','series-account-b')`,
	`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone,latitude,longitude,weather_source)
		VALUES(20,'Beds',1,'series-zone-a','Europe/Zurich',1.23,-2.67,'auto')`,
	`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,weather_source)
		VALUES(21,'Orchard',2,'series-zone-b','local')`,
	`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
		('A840410000000010','Node','DRAGINO_LSN50',1,20,'2026-01-01','2026-01-01'),
		('A840410000000011','Theirs','KIWI_SENSOR',2,21,'2026-01-01','2026-01-01'),
		('A840410000000012','Mast','SENSECAP_S2120',1,NULL,'2026-01-01','2026-01-01')`,
	`INSERT INTO weather_station_zones(deveui,zone_id) VALUES('A840410000000012',20)`,
	`INSERT INTO device_data(deveui,recorded_at,swt_1,swt_3,rain_mm_delta) VALUES
		('A840410000000010','2026-11-19T10:00:00.000Z',10.0625,30,0.5),
		('A840410000000010','2026-11-19T10:30:00.000Z',20,31,1.0),
		('A840410000000011','2026-11-19T10:00:00.000Z',44,NULL,NULL)`,
	// The same instant in SQLite's own form proves only the first SWT3.
	`INSERT INTO chameleon_readings(deveui,recorded_at) VALUES('A840410000000010','2026-11-19 10:00:00')`,
	`INSERT INTO weather_locations(location_key,provider,latitude,longitude)
		VALUES('open_meteo:1.23:-2.67','open_meteo',1.23,-2.67)`,
	`INSERT INTO weather_provider_hours(location_key,hour_start,air_temperature_c,rain_mm,fetched_at) VALUES
		('open_meteo:1.23:-2.67','2026-11-18T23:00:00Z',5,NULL,'2026-11-19'),
		('open_meteo:1.23:-2.67','2026-11-19T00:00:00Z',6,1,'2026-11-19'),
		('open_meteo:1.23:-2.67','2026-11-19T03:00:00Z',7,2,'2026-11-19')`,
	`INSERT INTO weather_station_hours(deveui,hour_start,pressure_hpa,sample_count,computed_at)
		VALUES('A840410000000012','2026-11-19T01:00:00Z',1000,1,'2026-11-19')`,
	`INSERT INTO zone_daily_agronomy(zone_id,date,et0_mm,computed_at) VALUES
		(20,'2026-11-19',1,'2026-11-20'),(20,'2026-11-20',2,'2026-11-21')`,
}

func newAnalysisSeriesBackend(t *testing.T, scoped string) *backend {
	t.Helper()
	t.Setenv("DEVICE_EUI", "")
	t.Setenv("GATEWAY_DEVICE_EUI", "")
	t.Setenv("OSI_WEATHER_PROVIDER_DEFAULT", "")
	return newHistoryWorkspacesBackend(t, scoped, analysisSeriesFixture...)
}

func analysisSeriesPost(b *backend, target, authorization, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	b.ServeHTTP(w, r)
	return w
}

// analysisSeriesIDs maps "sourceKind/channelKey" to the catalogue's ids.
func analysisSeriesIDs(t *testing.T, b *backend) map[string]string {
	t.Helper()
	w := historyRequest(b, http.MethodGet, "/api/analysis/channels", historySessionToken(t, 1, "farmer"))
	catalog, err := jsvalue.Parse(w.Body.Bytes())
	if w.Code != 200 || err != nil {
		t.Fatalf("catalogue: %d %s %v", w.Code, w.Body.String(), err)
	}
	ids := map[string]string{}
	for _, channel := range catalog.Get("channels").List {
		if channel.Get("zoneId").Num == 20 {
			ids[channel.Get("sourceKind").MustString()+"/"+channel.Get("channelKey").MustString()] = channel.Get("seriesId").MustString()
		}
	}
	return ids
}

func analysisSeriesBody(ids []string, rest string) string {
	var selectors []string
	for _, id := range ids {
		selectors = append(selectors, `{"seriesId":"`+id+`"}`)
	}
	return `{"selectors":[` + strings.Join(selectors, ",") + `],` + rest + `}`
}

// analysisSeriesRead posts the named channels and returns the response with
// each series' members rendered by channel key.
func analysisSeriesRead(t *testing.T, b *backend, names []string, rest string) (jsvalue.Value, map[string]map[string]string) {
	t.Helper()
	known := analysisSeriesIDs(t, b)
	var ids []string
	for _, name := range names {
		if known[name] == "" {
			t.Fatalf("catalogue lacks %s", name)
		}
		ids = append(ids, known[name])
	}
	w := analysisSeriesPost(b, "/api/analysis/series", historySessionToken(t, 1, "farmer"), analysisSeriesBody(ids, rest))
	out, err := jsvalue.Parse(w.Body.Bytes())
	if w.Code != 200 || err != nil {
		t.Fatalf("series: %d %s %v", w.Code, w.Body.String(), err)
	}
	series := map[string]map[string]string{}
	for _, one := range out.Get("series").List {
		members := map[string]string{}
		for _, name := range []string{"unit", "cadence", "timezone", "points", "truncated"} {
			text, err := jsvalue.Stringify(one.Get(name))
			if err != nil {
				t.Fatal(err)
			}
			members[name] = string(text)
		}
		series[one.Get("resolved").Get("channelKey").MustString()] = members
	}
	return out, series
}

func analysisSeriesMember(t *testing.T, series map[string]map[string]string, key, name, want string) {
	t.Helper()
	if got := series[key][name]; got != want {
		t.Errorf("%s %s = %s, want %s", key, name, got, want)
	}
}

func analysisSeriesChanges(t *testing.T, b *backend) (changes, schema int) {
	t.Helper()
	if err := b.db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRowContext(t.Context(), "PRAGMA schema_version").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return changes, schema
}

func TestAnalysisSeriesDevice(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			b := newAnalysisSeriesBackend(t, scoped)
			changes, schema := analysisSeriesChanges(t, b)
			names := []string{"device/swt_1", "device/swt_3", "device/rain_mm_delta"}

			out, series := analysisSeriesRead(t, b, names, `"range":{"from":"2026-11-19T00:00:00Z","to":"2026-11-20T00:00:00Z"}`)
			top, _ := jsvalue.Stringify(jsvalue.Arr(out.Get("range"), out.Get("aggregation"), out.Get("dropped")))
			const wantTop = `[{"from":"2026-11-19T00:00:00.000Z","to":"2026-11-20T00:00:00.000Z"},{"requested":"auto","applied":"raw"},[]]`
			if string(top) != wantTop {
				t.Errorf("envelope = %s, want %s", top, wantTop)
			}
			analysisSeriesMember(t, series, "swt_1", "points", `[{"t":"2026-11-19T10:00:00.000Z","value":10.0625,"count":1,"quality":null},`+
				`{"t":"2026-11-19T10:30:00.000Z","value":20,"count":1,"quality":null}]`)
			analysisSeriesMember(t, series, "swt_3", "points", `[{"t":"2026-11-19T10:00:00.000Z","value":30,"count":1,"quality":null}]`)
			analysisSeriesMember(t, series, "rain_mm_delta", "points", `[{"t":"2026-11-19T10:00:00.000Z","value":0.5,"count":1,"quality":null,"expected":null},`+
				`{"t":"2026-11-19T10:30:00.000Z","value":1,"count":1,"quality":null,"expected":null}]`)
			analysisSeriesMember(t, series, "swt_1", "unit", `"kPa"`)
			analysisSeriesMember(t, series, "swt_1", "cadence", `"hourly"`)
			analysisSeriesMember(t, series, "swt_1", "timezone", `"Europe/Zurich"`)
			analysisSeriesMember(t, series, "swt_1", "truncated", `false`)

			// Daily buckets follow the zone's midnight; SWT keeps its digits and
			// interval rain is summed.
			_, series = analysisSeriesRead(t, b, names, `"from":"2026-11-19T00:00:00Z","to":"2026-11-20T00:00:00Z","aggregation":" Daily "`)
			analysisSeriesMember(t, series, "swt_1", "points", `[{"t":"2026-11-19T00:00:00.000Z","value":15.03125,"count":2,"quality":"derived"},`+
				`{"t":"2026-11-19T23:00:00.000Z","value":null,"count":0,"quality":"derived"}]`)
			analysisSeriesMember(t, series, "rain_mm_delta", "points", `[{"t":"2026-11-19T00:00:00.000Z","value":1.5,"count":2,"quality":"derived","expected":null},`+
				`{"t":"2026-11-19T23:00:00.000Z","value":null,"count":0,"quality":"derived","expected":null}]`)
			analysisSeriesMember(t, series, "swt_3", "points", `[{"t":"2026-11-19T00:00:00.000Z","value":30,"count":1,"quality":"unknown"},`+
				`{"t":"2026-11-19T23:00:00.000Z","value":null,"count":0,"quality":"unknown"}]`)

			// The second account's series is account-wide only in scoped mode.
			sourceKey := "soil-src-" + analysisChannelsHash("A840410000000011", 12)
			theirs := analysisChannelsHash(strings.Join([]string{"21", "soil", sourceKey, "swt_1"}, "|"), 16)
			w := analysisSeriesPost(b, "/api/analysis/series", historySessionToken(t, 1, "farmer"),
				analysisSeriesBody([]string{theirs}, `"from":"2026-11-19T00:00:00Z","to":"2026-11-20T00:00:00Z"`))
			dropped := `"dropped":[{"seriesId":"` + theirs + `","reason":"unknown"}]`
			if w.Code != 200 || strings.Contains(w.Body.String(), dropped) == (scoped == "1") ||
				strings.Contains(w.Body.String(), `"value":44`) != (scoped == "1") {
				t.Errorf("other account: %d %s", w.Code, w.Body.String())
			}
			if gotChanges, gotSchema := analysisSeriesChanges(t, b); gotChanges != changes || gotSchema != schema {
				t.Errorf("series reads wrote: changes %d to %d, schema %d to %d", changes, gotChanges, schema, gotSchema)
			}
		})
	}
}

func TestAnalysisSeriesWeather(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			b := newAnalysisSeriesBackend(t, scoped)
			names := []string{"weather_provider/ambient_temperature", "weather_provider/rain_mm_per_hour",
				"weather_station/barometric_pressure_hpa", "zone_daily_agronomy/et0_mm"}
			_, series := analysisSeriesRead(t, b, names, `"from":"2026-11-18T23:00:00Z","to":"2026-11-19T23:00:00Z","aggregation":"raw"`)
			// Open-Meteo readings plot an hour late, its rain does not, and a
			// hole gets one null point.
			analysisSeriesMember(t, series, "ambient_temperature", "points", `[{"t":"2026-11-19T00:00:00.000Z","value":5,"count":1,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T01:00:00.000Z","value":6,"count":1,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T02:00:00.000Z","value":null,"count":0,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T04:00:00.000Z","value":7,"count":1,"expected":null,"quality":null}]`)
			analysisSeriesMember(t, series, "rain_mm_per_hour", "points", `[{"t":"2026-11-18T23:00:00.000Z","value":null,"count":0,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T00:00:00.000Z","value":1,"count":1,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T01:00:00.000Z","value":null,"count":0,"expected":null,"quality":null},`+
				`{"t":"2026-11-19T03:00:00.000Z","value":2,"count":1,"expected":null,"quality":null}]`)
			analysisSeriesMember(t, series, "rain_mm_per_hour", "unit", `"mm/h"`)
			analysisSeriesMember(t, series, "barometric_pressure_hpa", "points", `[{"t":"2026-11-19T01:00:00.000Z","value":1000,"count":1,"expected":null,"quality":null}]`)
			analysisSeriesMember(t, series, "et0_mm", "points", `[{"t":"2026-11-18T23:00:00.000Z","value":1,"count":1,"expected":null,"quality":null}]`)
			analysisSeriesMember(t, series, "et0_mm", "unit", `"mm/d"`)
			analysisSeriesMember(t, series, "et0_mm", "cadence", `"daily"`)

			_, series = analysisSeriesRead(t, b, names[1:2], `"from":"2026-11-18T23:00:00Z","to":"2026-11-19T23:00:00Z","aggregation":"daily"`)
			analysisSeriesMember(t, series, "rain_mm_per_hour", "points", `[{"t":"2026-11-18T23:00:00.000Z","value":3,"count":2,"expected":24,"quality":"partial"}]`)
			analysisSeriesMember(t, series, "rain_mm_per_hour", "unit", `"mm/d"`)
			analysisSeriesMember(t, series, "rain_mm_per_hour", "cadence", `"daily"`)

			// A weekly agronomy bucket is seven local dates.
			_, series = analysisSeriesRead(t, b, names[3:], `"from":"2026-11-18T23:00:00Z","to":"2026-11-26T23:00:00Z","aggregation":"weekly"`)
			analysisSeriesMember(t, series, "et0_mm", "points", `[{"t":"2026-11-18T23:00:00.000Z","value":3,"count":2,"expected":7,"quality":"partial"},`+
				`{"t":"2026-11-25T23:00:00.000Z","value":null,"count":0,"expected":7,"quality":null}]`)
			analysisSeriesMember(t, series, "et0_mm", "unit", `"mm/wk"`)
			analysisSeriesMember(t, series, "et0_mm", "cadence", `"hourly"`)
		})
	}
}

func TestAnalysisSeriesRefusals(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			b := newAnalysisSeriesBackend(t, scoped)
			token := historySessionToken(t, 1, "farmer")
			swt := analysisSeriesIDs(t, b)["device/swt_1"]
			const path, day = "/api/analysis/series", `"from":"2026-11-19T00:00:00Z","to":"2026-11-20T00:00:00Z"`
			const noRange = `{"error":"range requires from before to"}`
			many := make([]string, 26)
			for i := range many {
				many[i] = swt
			}
			for _, tc := range []struct {
				name, target, auth, body string
				status                   int
				want                     string
			}{
				{"missing bearer", path, "", `{}`, 401, historyErrorUnauthorized},
				{"slash", path + "/", token, `{}`, 404, `{"error":"Analysis endpoint not found"}`},
				{"too many", path, token, analysisSeriesBody(many, day), 413, `{"error":"too many selected series","suggestion":"Select fewer series."}`},
				{"no range", path, token, `{}`, 400, noRange},
				{"reversed", path, token, `{"from":"2026-11-20T00:00:00Z","to":"2026-11-19T00:00:00Z"}`, 400, noRange},
				{"body start", path, token, `{"start":"2026-11-19T00:00:00Z","end":"2026-11-20T00:00:00Z"}`, 400, noRange},
				{"too long", path, token, `{"from":"2025-01-01T00:00:00Z","to":"2026-11-20T00:00:00Z"}`, 413, `{"error":"range too large","suggestion":"Narrow the date range."}`},
				{"aggregation", path, token, `{` + day + `,"aggregation":"monthly"}`, 500, `{"error":"unsupported aggregation: monthly"}`},
			} {
				w := analysisSeriesPost(b, tc.target, tc.auth, tc.body)
				if w.Code != tc.status || w.Body.String() != tc.want {
					t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body.String(), tc.status, tc.want)
				}
			}
			checkSignInRefusal(t, analysisSeriesPost(b, path, historySessionToken(t, 424242, "absent"), `{}`))

			// Selectors without a truthy seriesId are ignored; ids are echoed.
			w := analysisSeriesPost(b, path, token, `{"selectors":[null,{},{"seriesId":""},{"seriesId":7},{"seriesId":"gone"}],`+day+`}`)
			const unknown = `"series":[],"dropped":[{"seriesId":7,"reason":"unknown"},{"seriesId":"gone","reason":"unknown"}]}`
			if w.Code != 200 || !strings.HasSuffix(w.Body.String(), unknown) {
				t.Errorf("dropped: %d %s", w.Code, w.Body.String())
			}

			b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30001)
				INSERT INTO device_data(deveui,recorded_at,swt_1)
				SELECT '`+analysisSeriesLSN50+`', strftime('%Y-%m-%dT%H:%M:%fZ','2026-11-19T00:00:00Z','+'||i||' seconds'), 1 FROM n`)
			w = analysisSeriesPost(b, path, token, analysisSeriesBody([]string{swt}, day))
			const tooManyRows = `{"error":"range too large","suggestion":"Narrow the date range or pick a coarser granularity."}`
			if w.Code != 413 || w.Body.String() != tooManyRows {
				t.Errorf("row cap: %d %.200s", w.Code, w.Body.String())
			}

			b.historyExec(t, "DROP TABLE weather_provider_hours")
			w = analysisSeriesPost(b, path, token, `{"selectors":[{"seriesId":"gone"}],`+day+`}`)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"reason":"source_unavailable"`) {
				t.Errorf("without weather tables: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestAnalysisSeriesNoSecretCreation(t *testing.T) {
	b := newAnalysisSeriesBackend(t, "0")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	// Both destinations must allow writes so a generating resolver would be caught.
	for _, path := range authSecretPaths() {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w := analysisSeriesPost(b, analysisSeriesPath, "Bearer synthetic.invalid", "{}")
	if w.Code != 500 || w.Body.String() != `{"error":"AUTH_TOKEN_SECRET or JWT_SECRET must be configured"}` {
		t.Fatalf("missing secret: %d %s", w.Code, w.Body.String())
	}
	for _, path := range authSecretPaths() {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("secret file %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatalf("fixture path is not writable: %v", err)
		}
	}
}
