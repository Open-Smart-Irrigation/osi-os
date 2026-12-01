package main

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
)

const readingsPath = "/api/dendrometer/a840410000000001/readings"
const readingsRange = "?from=2000-01-01T00:00:00.000Z&to=2000-01-01T00:03:00.000Z"

func readingsSQL(t *testing.T, mode string) map[string]string {
	t.Helper()
	data, err := os.ReadFile("../../../harness/scenarios/wp13-dendrometer-readings-" + mode + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct {
		Steps []struct{ ID, SQL string }
	}
	if err := json.Unmarshal(data, &scenario); err != nil {
		t.Fatal(err)
	}
	steps := make(map[string]string)
	for _, step := range scenario.Steps {
		if step.SQL != "" {
			steps[step.ID] = step.SQL
		}
	}
	return steps
}

func TestDendrometerReadings(t *testing.T) {
	const first = `{"id":11,"deveui":"A840410000000001","position_um":101,"position_raw_um":110,"adc_v":0.5,"adc_ch0v":0.5,"adc_ch1v":null,"dendro_ratio":null,"dendro_mode_used":{"type":"Buffer","data":[0,255]},"bat_v":3.2,"is_valid":1,"is_outlier":0,"dendro_saturated":0,"dendro_saturation_side":null,"recorded_at":"2000-01-01T00:00:00.000Z"}`

	for _, mode := range []string{"legacy", "scoped"} {
		t.Run(mode, func(t *testing.T) {
			flag := "0"
			crossOwner := 0
			if mode == "scoped" {
				flag, crossOwner = "1", 2
			}
			b, _ := dailyTestBackend(t, flag)
			sqlSteps := readingsSQL(t, mode)
			now := time.Now()
			seed := strings.NewReplacer(
				"{{datetime:-25h}}", jsdate.ISOString(now.Add(-25*time.Hour)),
				"{{datetime:-23h}}", jsdate.ISOString(now.Add(-23*time.Hour)),
				"{{datetime:-1h}}", jsdate.ISOString(now.Add(-time.Hour)),
				"{{datetime:+1h}}", jsdate.ISOString(now.Add(time.Hour)),
			).Replace(sqlSteps["seed-readings"])
			historyRun(t, b, seed)
			farmer := historySessionToken(t, 1, "farmer")
			get := func(path, token string) []map[string]any {
				t.Helper()
				w := historyRequest(b, http.MethodGet, path, token)
				if w.Code != http.StatusOK {
					t.Fatalf("GET %s = %d %s", path, w.Code, w.Body)
				}
				var rows []map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || rows == nil {
					t.Fatalf("GET %s invalid rows: %s (%v)", path, w.Body, err)
				}
				return rows
			}

			w := historyRequest(b, http.MethodGet, readingsPath+readingsRange, farmer)
			rows := dailyRead(t, w, 7)
			if !strings.HasPrefix(w.Body.String(), "["+first+",") {
				t.Fatalf("first reading and wire key order: %s", w.Body)
			}
			if rows[1]["id"] != float64(12) || rows[1]["dendro_mode_used"] != "�" ||
				rows[2]["id"] != float64(13) || rows[2]["adc_ch0v"] != 0.8 ||
				rows[3]["id"] != nil || rows[3]["position_um"] != nil || rows[3]["position_raw_um"] != float64(124) ||
				rows[3]["is_valid"] != float64(1) || rows[3]["is_outlier"] != float64(0) ||
				rows[4]["position_raw_um"] != float64(-124) || rows[4]["is_valid"] != float64(0) ||
				rows[5]["dendro_ratio"] != 0.1 || rows[5]["position_raw_um"] != nil ||
				rows[6]["id"] != float64(20) || rows[6]["position_um"] != float64(0) {
				t.Fatalf("merged readings, ties or ADC projection: %s", w.Body)
			}

			for _, tc := range []struct {
				path string
				ids  []any
			}{
				{"/api/dendrometer/raw-default/readings", []any{float64(32), float64(33)}},
				{"/api/dendrometer/raw-default/readings?from=&to=", []any{float64(32), float64(33)}},
				{"/api/dendrometer/raw-default/readings?to=" + jsdate.ISOString(now.Add(2*time.Hour)), []any{float64(32), float64(33), float64(34)}},
				{"/api/dendrometer/raw-default/readings?from=" + jsdate.ISOString(now.Add(-26*time.Hour)), []any{float64(31), float64(32), float64(33)}},
				{readingsPath + "?from=z%27literal&to=zz", []any{float64(18)}},
				{"/api/dendrometer/lab%27stra%C3%9Fe/readings" + readingsRange, []any{float64(17)}},
				{"/api/dendrometer/raw-orphan/readings" + readingsRange, []any{}},
			} {
				rows := get(tc.path, farmer)
				ids := make([]any, len(rows))
				for i, row := range rows {
					ids[i] = row["id"]
				}
				if !reflect.DeepEqual(ids, tc.ids) {
					t.Errorf("GET %s IDs = %v, want %v", tc.path, ids, tc.ids)
				}
			}

			other := "/api/dendrometer/raw-other/readings" + readingsRange
			dailyRead(t, historyRequest(b, http.MethodGet, other, farmer), crossOwner)
			dailyRead(t, historyRequest(b, http.MethodGet, other, historySessionToken(t, 2, "observer")), 2)
			if mode == "scoped" {
				dailyCheck(t, historyRequest(b, http.MethodGet, readingsPath+readingsRange, historySessionToken(t, 4, "disabled")),
					403, `{"error":"account disabled"}`)
			} else {
				historyRun(t, b, sqlSteps["seed-result-cap"])
				rows = get("/api/dendrometer/raw-cap/readings?from=2001-01-01&to=2001-01-02", farmer)
				if len(rows) != 2000 || rows[0]["id"] != float64(10000) || rows[1999]["id"] != float64(11999) {
					t.Fatalf("earliest capped readings, count = %d", len(rows))
				}
			}

			historyRun(t, b, sqlSteps["remove-readings-table"])
			dailyCheck(t, historyRequest(b, http.MethodGet, readingsPath+readingsRange, farmer), 500,
				`{"error":"SQLITE_ERROR: no such table: dendrometer_readings"}`)
			for _, path := range []string{readingsPath, dailyOwnedPath} {
				badExpired := historySignedToken(`{"userId":"bad","username":"","exp":1}`)
				dailyCheck(t, historyRequest(b, http.MethodGet, path, badExpired), 401, `{"error":"Token expired"}`)

				route := path[strings.LastIndexByte(path, '/')+1:]
				t.Run(route+"-utf8-diagnostic", func(t *testing.T) {
					malformed := historySignedToken("{\"s\":\"\xe2\x82\",}")
					dailyCheck(t, historyRequest(b, http.MethodGet, path, malformed), http.StatusInternalServerError,
						`{"error":"Expected double-quoted property name in JSON at position 9"}`)
				})
			}
		})
	}
}
