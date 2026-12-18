package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// Statuses, texts, headers and field order come from scoped-zone-config-guard
// and zone-calibration-fn.
func TestZoneCalibration(t *testing.T) {
	for _, mode := range []struct {
		name, flag string
		scoped     bool
	}{{"unscoped", "0", false}, {"scoped", "1", true}} {
		t.Run(mode.name, func(t *testing.T) {
			const secret = "synthetic-calibration-secret"
			t.Setenv("AUTH_TOKEN_SECRET", secret)
			t.Setenv("OSI_SCOPED_ACCESS", mode.flag)
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			exec := func(statement string) {
				t.Helper()
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
				(1,'farmer','synthetic-unused','2026-01-01','researcher','calibration-farmer'),
				(2,'other','synthetic-unused','2026-01-01','researcher','calibration-other'),
				(3,'viewer','synthetic-unused','2026-01-01','viewer','calibration-viewer')`)
			exec(`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,deleted_at) VALUES
				(1,1,'Own','zone-own','0016C001F1000001',NULL),
				(2,2,'Other','zone-other','0016C001F1000001',NULL),
				(3,1,'Deleted','zone-deleted','0016C001F1000001','2026-01-02'),
				(4,2,'Granted','zone-granted','0016C001F1000001',NULL),
				(40,2,'Ungranted','zone-ungranted','0016C001F1000001',NULL)`)
			exec(`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at)
				VALUES('calibration-grant','calibration-farmer','zone-granted','2026-01-01')`)
			exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
				VALUES('cloud',1,'0016C001F1000001','2026-01-01')
				ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`)
			exec(`INSERT INTO zone_irrigation_calibration(zone_id,measured_flow_rate_lpm,measurement_method,
				measured_at,created_at,updated_at,sync_version) VALUES(2,7,'kept','a','b','c',5)`)

			token := func(id float64, username string) string {
				t.Helper()
				issued, err := auth.Issue(secret, jsvalue.Num(id), jsvalue.Str(username), jsvalue.Obj(), time.Now().UnixMilli())
				if err != nil {
					t.Fatal(err)
				}
				return "Bearer " + issued
			}
			farmer, viewer := token(1, "farmer"), token(3, "viewer")
			send := func(method, path, authorization, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", authorization)
				w := httptest.NewRecorder()
				b.ServeHTTP(w, r)
				return w
			}
			scan := func(query string) string {
				t.Helper()
				var got string
				if err := db.QueryRow(query).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			snapshot := func() string {
				t.Helper()
				return scan(`SELECT COALESCE(group_concat(quote(zone_id)||quote(measured_flow_rate_lpm)||
					quote(measurement_method)||quote(updated_at)||quote(sync_version)),'') FROM zone_irrigation_calibration`) +
					scan(`SELECT CAST(count(*) AS TEXT) FROM sync_outbox WHERE aggregate_type='IRRIGATION_CALIBRATION'`)
			}
			check := func(t *testing.T, w *httptest.ResponseRecorder, status int, body string, fromFunction bool) {
				t.Helper()
				if w.Code != status || w.Body.String() != body {
					t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, status, body)
				}
				origin, methods, headers := "", "", ""
				if fromFunction {
					origin, methods, headers = "*", "GET,PUT,POST,DELETE,OPTIONS", "Authorization,Content-Type"
				}
				h := w.Header()
				if h.Get("Content-Type") != "application/json; charset=utf-8" ||
					h.Get("Access-Control-Allow-Origin") != origin ||
					h.Get("Access-Control-Allow-Methods") != methods ||
					h.Get("Access-Control-Allow-Headers") != headers {
					t.Fatalf("unexpected response headers %v", h)
				}
			}

			const (
				path     = "/api/irrigation-zones/1/calibration"
				valid    = `{"measuredFlowRateLpm":5}`
				required = `{"error":"Flow rate (L/min) is required"}`
				positive = `{"error":"Flow rate (L/min) must be greater than 0"}`
				denied   = `{"error":"Zone not found or access denied"}`
				missing  = `{"error":"Zone not found"}`
			)
			hidden := denied
			if mode.scoped {
				hidden = missing
			}
			viewerStatus, viewerBody := 404, denied
			if mode.scoped {
				viewerStatus, viewerBody = 403, `{"error":"Forbidden"}`
			}
			// The guard answers authorization in scoped mode, without CORS
			// headers. Path and body checks keep the same source in both modes.
			authFromFunction := !mode.scoped
			before := snapshot()
			for _, c := range []struct {
				name, path, authorization, body string
				status                          int
				want                            string
				fromFunction                    bool
			}{
				{"no token", path, "", valid, 401, `{"error":"Unauthorized"}`, authFromFunction},
				{"bad token", path, "Bearer x.y", valid, 401, `{"error":"Invalid token"}`, authFromFunction},
				{"trailing slash", path + "/", farmer, valid, 404, `{"error":"Zone config route not found"}`, false},
				{"other owner", "/api/irrigation-zones/2/calibration", farmer, valid, 404, hidden, authFromFunction},
				{"deleted zone", "/api/irrigation-zones/3/calibration", farmer, valid, 404, hidden, authFromFunction},
				{"unknown zone", "/api/irrigation-zones/99/calibration", farmer, valid, 404, hidden, authFromFunction},
				{"viewer", path, viewer, valid, viewerStatus, viewerBody, authFromFunction},
				{"invalid id", "/api/irrigation-zones/abc/calibration", farmer, valid, 400, `{"error":"Invalid zone ID"}`, authFromFunction},
				{"no rate", path, farmer, `{}`, 400, required, true},
				{"empty rate", path, farmer, `{"measuredFlowRateLpm":""}`, 400, required, true},
				{"null hides aliases", path, farmer, `{"measuredFlowRateLpm":null,"flowRateLpm":5}`, 400, required, true},
				{"zero rate", path, farmer, `{"measured_flow_rate_lpm":0}`, 400, positive, true},
				{"text rate", path, farmer, `{"flowRateLpm":"fast"}`, 400, positive, true},
				{"method length in UTF-16", path, farmer, `{"flowRateLpm":5,"measurementMethod":"` + strings.Repeat("😀", 101) + `"}`,
					400, `{"error":"Measurement method must be 200 characters or fewer"}`, true},
				{"coercion", path, farmer, `{"flowRateLpm":{"toString":null}}`, 500,
					`{"error":"Cannot convert object to primitive value"}`, true},
			} {
				t.Run(c.name, func(t *testing.T) {
					check(t, send(http.MethodPost, c.path, c.authorization, c.body), c.status, c.want, c.fromFunction)
					if after := snapshot(); after != before {
						t.Fatalf("refused request wrote: %s, was %s", after, before)
					}
				})
			}

			if mode.scoped {
				w := send(http.MethodPost, "/api/irrigation-zones/40e-1/calibration", farmer, valid)
				check(t, w, 400, `{"error":"Invalid zone ID"}`, true)
				if snapshot() != before {
					t.Fatal("ambiguous zone ID changed calibration state")
				}
			}

			// save posts a body and returns the server's updated_at.
			save := func(path, body string, zone int, rate, method string, version int) string {
				t.Helper()
				w := send(http.MethodPost, path, farmer, body)
				got, err := jsvalue.Parse(w.Body.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				at := got.Get("updated_at").ToString()
				check(t, w, 200, fmt.Sprintf(`{"zone_id":%d,"measured_flow_rate_lpm":%s,"measurement_method":%q,`+
					`"sync_version":%d,"updated_at":%q,"measuredFlowRateLpm":%s,"measurementMethod":%q}`,
					zone, rate, method, version, at, rate, method), true)
				return at
			}
			// event is the latest outbox row and the number of rows for a zone.
			event := func(zone string) string {
				t.Helper()
				return scan(`SELECT (SELECT count(*) FROM sync_outbox WHERE aggregate_type='IRRIGATION_CALIBRATION'
					AND aggregate_key='` + zone + `')||'|'||op||'|'||sync_version||'|'||gateway_device_eui||'|'||
					json_extract(payload_json,'$.measured_flow_rate_lpm')||'|'||json_extract(payload_json,'$.measurement_method')
					FROM sync_outbox WHERE aggregate_type='IRRIGATION_CALIBRATION' AND aggregate_key='` + zone + `'
					ORDER BY rowid DESC LIMIT 1`)
			}

			at := save(path, `{"flow_rate_lpm":"12.34567","measurement_method":"  catch_cups  "}`, 1, "12.346", "catch_cups", 1)
			stored := func() string {
				t.Helper()
				return scan(`SELECT measured_flow_rate_lpm||'|'||measurement_method||'|'||sync_version||'|'||measured_at||'|'||
					updated_at||'|'||created_at||'|'||quote(valve_device_eui)||'|'||quote(deleted_at)||'|'||quote(last_applied_at)
					FROM zone_irrigation_calibration WHERE zone_id=1`)
			}
			if got, want := stored(), "12.346|catch_cups|1|"+at+"|"+at+"|"+at+"|NULL|NULL|NULL"; got != want {
				t.Fatalf("first save stored %s, want %s", got, want)
			}
			if got, want := event("zone-own"), "1|ZONE_IRRIGATION_CALIBRATION_UPSERTED|1|0016C001F1000001|12.346|catch_cups"; got != want {
				t.Fatalf("first save event %s, want %s", got, want)
			}

			w := send(http.MethodGet, "/api/irrigation-zones", farmer, "")
			listed, err := jsvalue.Parse(w.Body.Bytes())
			if err != nil || w.Code != 200 {
				t.Fatalf("GET zones: %d %s: %v", w.Code, w.Body, err)
			}
			found := false
			for _, zone := range listed.List {
				if zone.Get("id").Num != 1 {
					continue
				}
				found = true
				if zone.Get("measured_flow_rate_lpm").Num != 12.346 ||
					zone.Get("measurement_method").ToString() != "catch_cups" ||
					zone.Get("irrigation_calibration_updated_at").ToString() != at {
					t.Fatalf("GET zones calibration differs: %s", w.Body)
				}
			}
			if !found {
				t.Fatalf("GET zones omits zone 1: %s", w.Body)
			}

			exec(`UPDATE zone_irrigation_calibration SET created_at='2026-01-01T00:00:00.000Z',
				valve_device_eui='A840410000000001',deleted_at='2026-01-02',last_applied_at='2026-01-03' WHERE zone_id=1`)
			events := scan(`SELECT CAST(count(*) AS TEXT) FROM sync_outbox WHERE aggregate_type='IRRIGATION_CALIBRATION'`)
			at = save(path, `{"measuredFlowRateLpm":20,"measured_flow_rate_lpm":1}`, 1, "20", "", 2)
			if got, want := stored(), "20.0||2|"+at+"|"+at+"|2026-01-01T00:00:00.000Z|'A840410000000001'|NULL|NULL"; got != want {
				t.Fatalf("edit stored %s, want %s", got, want)
			}
			if got := scan(`SELECT CAST(count(*)-` + events + ` AS TEXT) FROM sync_outbox
				WHERE aggregate_type='IRRIGATION_CALIBRATION'`); got != "1" {
				t.Fatalf("edit added %s events, want 1", got)
			}
			if got := event("zone-own"); !strings.HasSuffix(got, "|ZONE_IRRIGATION_CALIBRATION_UPSERTED|2|0016C001F1000001|20.0|") {
				t.Fatalf("edit event %s", got)
			}

			if mode.scoped {
				// A grant admits the write; the zone's owner is the one matched.
				save("/api/irrigation-zones/4/calibration", valid, 4, "5", "", 1)
				if got, want := event("zone-granted"), "1|ZONE_IRRIGATION_CALIBRATION_UPSERTED|1|0016C001F1000001|5.0|"; got != want {
					t.Fatalf("granted zone event %s, want %s", got, want)
				}
			} else {
				check(t, send(http.MethodPost, "/api/irrigation-zones/4/calibration", farmer, valid), 404, denied, true)
			}
		})
	}
}
