package main

// Synthetic fixtures in a temporary copy of the seed database. Expected values
// follow zone-env-fn and osi-zone-env at e1274a8c.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const zoneEnvTestSecret = "synthetic-smoke-secret"

var zoneEnvTestNow = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

func zoneEnvTestBackend(t *testing.T, scoped string) *backend {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", zoneEnvTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	zoneEnvTestExec(t, &backend{db: db},
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
			VALUES(1,'farmer','synthetic-unused','2026-01-01','admin','env-farmer'),
			(2,'other','synthetic-unused','2026-01-01','admin','env-other')`,
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at)
			VALUES(3,'gone','synthetic-unused','2026-01-01','viewer','env-gone','2026-01-02')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone) VALUES
			(1,'Field',1,'zone-env-1','UTC'),(2,'Elsewhere',2,'zone-env-2','UTC')`)
	return &backend{db: db}
}

func zoneEnvTestExec(t *testing.T, b *backend, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := b.db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func zoneEnvTestField(t *testing.T, b *backend) {
	t.Helper()
	zoneEnvTestExec(t, b,
		`UPDATE irrigation_zones SET area_m2=100, irrigation_efficiency_pct=80, latitude=46.5, longitude=7,
			crop_type='maize', phenological_stage='mid_season' WHERE id=1`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,rain_gauge_enabled,created_at,updated_at)
			VALUES('A840410000000001','Probe','DRAGINO_LSN50',1,1,1,'2026-01-01','2026-01-01')`,
		`INSERT INTO device_data(deveui,recorded_at,ambient_temperature,relative_humidity)
			VALUES('A840410000000001','2026-06-15T11:00:00Z',20,50)`,
		`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,flow_liters,rain_source,computed_at)
			VALUES(1,'2026-06-15',2,500,'local_gauge','2026-06-15T11:30:00Z')`,
		`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,commanded_at,
			commanded_duration_seconds,expected_close_at,estimated_gross_liters,volume_source,created_at)
			VALUES('env-1','A840410000000002',1,'env-command','2026-06-15T05:00:00Z',60,'2026-06-15T05:01:00Z',250,
			'unknown','2026-06-15T05:00:00Z')`,
		`INSERT INTO zone_weather_cache(zone_id,cache_key,source,payload_json,fetched_at,expires_at) VALUES
			(1,'forecast_v2','open_meteo','{"source":"open_meteo","observedAt":"2026-06-15T11:00:00Z",
			"hours":[{"time":"2026-06-15T13:00:00Z","rainMm":1.5,"airTemperatureC":21}],
			"days":[{"date":"2026-06-15","et0MmDay":5}]}','2026-06-15T11:00:00Z','2026-06-15T13:00:00Z'),
			(1,'online_current_v2','open_meteo','{"source":"open_meteo","observedAt":"2026-06-15T11:45:00Z",
			"airTemperatureC":18}','2026-06-15T11:45:00Z','2026-06-15T12:30:00Z')`)
}

func zoneEnvTestSummary(t *testing.T, b *backend) jsvalue.Value {
	t.Helper()
	session := auth.Session{UserID: 1, Username: jsvalue.Str("farmer")}
	summary, problem := b.zoneEnvSummary(context.Background(), session, 1, zoneEnvTestNow)
	if problem != nil {
		t.Fatalf("%d %s", problem.status, problem.text)
	}
	return summary
}

// zoneEnvTestWant compares the JSON at each dot path; a number segment
// indexes an array.
func zoneEnvTestWant(t *testing.T, summary jsvalue.Value, want map[string]string) {
	t.Helper()
	for path, expected := range want {
		value := summary
		for _, key := range strings.Split(path, ".") {
			if value.Kind == jsvalue.Array {
				index := 0
				for _, digit := range key {
					index = index*10 + int(digit-'0')
				}
				if index >= len(value.List) {
					value = jsvalue.Value{}
					break
				}
				value = value.List[index]
			} else {
				value = value.Get(key)
			}
		}
		got := "undefined"
		if value.Kind != jsvalue.Undefined {
			data, err := jsvalue.Stringify(value)
			if err != nil {
				t.Fatal(err)
			}
			got = string(data)
		}
		if got != expected {
			t.Errorf("%s = %s, want %s", path, got, expected)
		}
	}
}

func TestZoneEnvironmentSummaryAuthorization(t *testing.T) {
	token := func(t *testing.T, id float64, name string) string {
		value, err := auth.Issue(zoneEnvTestSecret, jsvalue.Num(id), jsvalue.Str(name), jsvalue.Obj(), testSessionIssuedAt())
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + value
	}
	call := func(t *testing.T, b *backend, method, zone, authorization string, status int, body string) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/irrigation-zones/"+zone+"/environment-summary", nil)
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if w.Code != status || (body != "*" && w.Body.String() != body) {
			t.Errorf("%s zone %s: got %d %s, want %d %s", method, zone, w.Code, w.Body.String(), status, body)
		}
		h := w.Header()
		if body == unauthorizedResponse {
			if h.Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("account refusal unexpectedly has route headers")
			}
			return
		}
		if h.Get("Access-Control-Allow-Origin") != "*" ||
			h.Get("Access-Control-Allow-Methods") != "GET,PUT,POST,DELETE,OPTIONS" ||
			h.Get("Access-Control-Allow-Headers") != "Authorization,Content-Type" {
			t.Errorf("%s zone %s: headers %v", method, zone, h)
		}
	}

	t.Run("owner", func(t *testing.T) {
		b := zoneEnvTestBackend(t, "0")
		farmer := token(t, 1, "farmer")
		call(t, b, "GET", "1", "", 401, `{"error":"Unauthorized"}`)
		call(t, b, "GET", "1", "Bearer a.b", 401, `{"error":"Invalid token"}`)
		call(t, b, "GET", "x", farmer, 400, `{"error":"Invalid zone ID"}`)
		call(t, b, "GET", "1abc", farmer, 200, "*")
		call(t, b, "GET", "2", farmer, 404, `{"error":"Zone not found"}`)
		call(t, b, "GET", "99", farmer, 404, `{"error":"Zone not found"}`)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, httptest.NewRequest("OPTIONS", "/api/irrigation-zones/1/environment-summary", nil))
		wantAllow(t, w, "GET,HEAD")
	})
	t.Run("scoped", func(t *testing.T) {
		b := zoneEnvTestBackend(t, "1")
		farmer := token(t, 1, "farmer")
		call(t, b, "GET", "2", farmer, 200, "*")
		call(t, b, "GET", "99", farmer, 404, `{"error":"zone not found"}`)
		call(t, b, "GET", "1", token(t, 9, "nobody"), 401, unauthorizedResponse)
		call(t, b, "GET", "1", token(t, 3, "gone"), 401, unauthorizedResponse)
	})
}

func TestZoneEnvironmentSummaryData(t *testing.T) {
	b := zoneEnvTestBackend(t, "0")
	zoneEnvTestField(t, b)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"zoneId":                                  "1",
		"generatedAt":                             `"2026-06-15T12:00:00.000Z"`,
		"location.source":                         `"zone"`,
		"local.sensorCount":                       "1",
		"local.freshSensorCount":                  "1",
		"local.metrics.0.median":                  "20",
		"online.cacheStatus":                      `"live"`,
		"online.current.airTemperatureC":          "18",
		"online.current.rainMm":                   "null",
		"forecast.cacheStatus":                    `"live"`,
		"forecast.rainFocus.totalNext24hMm":       "1.5",
		"forecast.rainFocus.nextRainEta":          `"2026-06-15T13:00:00Z"`,
		"agronomic.preferredSource":               `"local"`,
		"agronomic.current.vpdKpa":                "1.169",
		"agronomic.current.cropCoefficientKc":     "1.2",
		"agronomic.current.etcMmDay":              "6",
		"water.rainTodayMm":                       "2",
		"water.rainSource":                        `"gauge"`,
		"water.rainTodayCoverage":                 `"legacy_unvalidated"`,
		"water.rainTodayReasons":                  `["legacy_row"]`,
		"water.irrigationTodayMeasuredLiters":     "500",
		"water.irrigationTodayEstimatedLiters":    "250",
		"water.measuredIrrigationNetMm":           "4",
		"water.estimatedIrrigationNetMm":          "2",
		"water.balanceTodayMm":                    "0",
		"water.action.code":                       `"delay_irrigation"`,
		"water.action.reasonCode":                 `"supply_covers_demand"`,
		"water.observedAt":                        `"2026-06-15T11:30:00Z"`,
		"water.daily.0.date":                      `"2026-06-09"`,
		"water.daily.0.rainMm":                    "null",
		"water.daily.6.demandMm":                  "6",
		"water.daily.6.estimatedIrrigationLiters": "250",
		"water.sensorHealth.rainGaugePresent":     "true",
		"display.mode":                            `"unlinked_local"`,
		"display.sourceLabel":                     `"Local environment"`,
		"drift":                                   "null",
	})
}

func TestZoneEnvironmentSummaryReadOnly(t *testing.T) {
	b := zoneEnvTestBackend(t, "0")
	zoneEnvTestField(t, b)
	// SQLite can ignore redundant schema work or return an error that a
	// caller swallows. Neither case is visible in the change counters.
	files, err := filepath.Glob("zone_env*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("zone environment source files: %v (%v)", files, err)
	}
	schemaSQL := regexp.MustCompile(`(?i)\b(?:(?:alter|create|drop)\s+(?:table|index)|pragma\s+table_(?:x?info))\b`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		code, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if schemaSQL.Match(code) {
			t.Errorf("%s contains request-time schema SQL", file)
		}
	}

	// farmDB keeps one connection for this isolated fixture.
	zoneEnvTestExec(t, b, "PRAGMA query_only = ON")
	state := func() (version, changes int) {
		var readOnly int
		if err := b.db.QueryRow("PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 1 {
			t.Fatalf("query_only = %d, want 1 (%v)", readOnly, err)
		}
		if err := b.db.QueryRow("PRAGMA schema_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		if err := b.db.QueryRow("SELECT total_changes()").Scan(&changes); err != nil {
			t.Fatal(err)
		}
		return
	}
	version, changes := state()
	first, err := jsvalue.Stringify(zoneEnvTestSummary(t, b))
	if err != nil {
		t.Fatal(err)
	}
	second, err := jsvalue.Stringify(zoneEnvTestSummary(t, b))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Errorf("repeat differs:\n%s\n%s", first, second)
	}
	if v, c := state(); v != version || c != changes {
		t.Errorf("schema_version %d->%d, total_changes %d->%d", version, v, changes, c)
	}
}

func TestZoneEnvironmentSummarySharedPrecedence(t *testing.T) {
	b := zoneEnvTestBackend(t, "0")
	zoneEnvTestField(t, b)
	zoneEnvTestExec(t, b,
		`UPDATE irrigation_zones SET gateway_device_eui='0016C001F1000001' WHERE id=1`,
		`INSERT INTO zone_shared_environment(zone_uuid,zone_id,summary_json,last_received_at) VALUES('zone-env-1',1,
			'{"zoneName":"Shared","generatedAt":"2026-06-15T11:00:00Z","water":{"waterNeededTodayMm":9,
			"action":{"code":"irrigate_today"},"irrigationTodayLiters":1,
			"daily":[{"date":"2026-06-15","demandMm":9,"irrigationLiters":1}]}}','2026-06-15T11:58:00Z')`)
	link := `UPDATE users SET auth_mode='server', server_url='https://cloud.invalid/', server_sync_token='synthetic' WHERE id=1`
	received := func(at string) {
		zoneEnvTestExec(t, b, `UPDATE zone_shared_environment SET last_received_at='`+at+`'`)
	}

	// A fresh bundle wins without a link.
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"display.mode":                      `"shared_server"`,
		"display.sourceLabel":               `"OSI Server"`,
		"zoneName":                          `"Shared"`,
		"water.waterNeededTodayMm":          "9",
		"water.irrigationTodayLiters":       "500",
		"water.daily.0.irrigationLiters":    "500",
		"water.daily.0.demandMm":            "9",
		"water.daily.0.kcSource":            `"server"`,
		"drift.severity":                    `"high"`,
		"drift.waterNeededDeltaMm":          "3",
		"drift.reasonCodes":                 `["irrigation_action_conflict","water_need_difference"]`,
		"forecast.rainFocus.totalNext24hMm": "1.5",
	})
	received("2026-06-15T11:30:00Z")
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"display.mode": `"unlinked_local"`, "zoneName": `"Field"`, "drift": "null",
	})
	zoneEnvTestExec(t, b, link)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"display.mode":               `"shared_server_stale"`,
		"display.fallbackReasonCode": `"using_last_synced"`,
		"display.lastReceivedAt":     `"2026-06-15T11:30:00Z"`,
		"zoneName":                   `"Shared"`,
	})
	received("2026-06-15T08:00:00Z")
	fallback := map[string]string{
		"display.mode":               `"local_fallback"`,
		"display.fallbackReasonCode": `"bundle_unavailable"`,
		"zoneName":                   `"Field"`,
		"water.waterNeededTodayMm":   "6",
	}
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), fallback)
	zoneEnvTestExec(t, b, `DELETE FROM zone_shared_environment`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), fallback)
}

func TestZoneEnvironmentSummaryMissingInputs(t *testing.T) {
	b := zoneEnvTestBackend(t, "0")
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"location.source":            `"unavailable"`,
		"local.available":            "false",
		"local.metrics":              "[]",
		"online.cacheStatus":         `"miss"`,
		"online.current":             "null",
		"forecast.available":         "false",
		"forecast.rainFocus":         "null",
		"agronomic.current.etcMmDay": "null",
		"water.areaM2":               "null",
		"water.rainTodayMm":          "null",
		"water.rainTodayStatus":      `"unknown"`,
		"water.rainTodayReasons":     `["no_gauge","rain_unknown"]`,
		"water.action.reasonCode":    `"demand_unknown"`,
		"display.sharedGeneratedAt":  "null",
	})

	// An expired entry is stale, and elapsed cached hours are partial rain.
	zoneEnvTestExec(t, b,
		`UPDATE irrigation_zones SET latitude=46.5, longitude=7 WHERE id=1`,
		`INSERT INTO zone_weather_cache(zone_id,cache_key,payload_json,fetched_at,expires_at) VALUES
			(1,'forecast_v2','{"source":"open_meteo","observedAt":"2026-06-15T11:00:00Z",
			"hours":[{"time":"2026-06-15T10:00:00Z","rainMm":1}],"days":[]}','2026-06-15T11:00:00Z','2026-06-15T11:30:00Z'),
			(1,'online_current_v2','{"airTemperatureC":18}','2026-06-15T11:00:00Z','2026-06-15T11:30:00Z')`)
	zoneEnvTestWant(t, zoneEnvTestSummary(t, b), map[string]string{
		"online.cacheStatus":                `"stale"`,
		"online.source":                     `"open_meteo"`,
		"forecast.cacheStatus":              `"stale"`,
		"forecast.rainFocus.totalNext24hMm": "null",
		"water.rainTodayMm":                 "1",
		"water.rainSource":                  `"weather_service"`,
		"water.rainTodayCoverage":           `"partial"`,
		"water.rainTodayReasons":            `["no_gauge","provider_partial"]`,
	})
}

func TestZoneEnvironmentSummaryCropTable(t *testing.T) {
	data, err := os.ReadFile("../../../../docs/contracts/agronomy/crop-kc.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalogue struct {
		Crops []struct {
			ID      string
			Ini     float64 `json:"kc_ini"`
			Mid     float64 `json:"kc_mid"`
			End     float64 `json:"kc_end"`
			Lengths struct {
				Initial     float64 `json:"initial"`
				Development float64 `json:"development"`
				MidSeason   float64 `json:"mid_season"`
				LateSeason  float64 `json:"late_season"`
			} `json:"stage_lengths_days"`
		}
	}
	if err := json.Unmarshal(data, &catalogue); err != nil {
		t.Fatal(err)
	}
	if len(catalogue.Crops) != len(zoneEnvCrops) {
		t.Fatalf("catalogue has %d crops, table %d", len(catalogue.Crops), len(zoneEnvCrops))
	}
	for _, crop := range catalogue.Crops {
		days := crop.Lengths
		want := zoneEnvCrop{crop.Ini, crop.Mid, crop.End, days.Initial, days.Development, days.MidSeason, days.LateSeason}
		if got := zoneEnvCrops[crop.ID]; got != want {
			t.Errorf("%s: %+v, want %+v", crop.ID, got, want)
		}
	}
	// Maize development is 40 days; its 20th day is half way up the ramp.
	ramp := zoneEnvResolveKc(jsvalue.Str("Maize"), jsvalue.Str("development"), jsvalue.Str("2026-05-27"), "2026-06-15")
	if ramp.kc != 0.75 || ramp.source != "fao56_curve" {
		t.Errorf("ramp = %v %s", ramp.kc, ramp.source)
	}
}
