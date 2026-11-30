package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const (
	gatewayLocationTestPath = "/api/gateway/location"
	gatewayLocationNoFix    = `{"gateway_device_eui":"0016C001F1000001","latitude":null,"longitude":null,"altitude_m":null,"accuracy_m":null,"hdop":null,"sats":null,"fix_mode":null,"status":"no_fix","source":"gpsd","native_concentratord_status":null,"chirpstack_mirror_status":null,"last_fix_at":null,"last_good_fix_at":null,"sync_version":0,"updated_at":null}`
	gatewayLocationFix      = `{"gateway_device_eui":"0016C001F1000002","latitude":0,"longitude":-12.25,"altitude_m":null,"accuracy_m":0,"hdop":1.5,"sats":0,"fix_mode":3,"status":"fix","source":"gpsd","native_concentratord_status":"applied","chirpstack_mirror_status":"pending","last_fix_at":"2026-01-01T00:00:00.000Z","last_good_fix_at":"2026-01-01T00:00:00.000Z","sync_version":7,"updated_at":"2026-01-01T00:00:00.000Z"}`
	gatewayLocationLab      = `{"gateway_device_eui":"LAB/'SS","latitude":{"type":"Buffer","data":[]},"longitude":0,"altitude_m":null,"accuracy_m":null,"hdop":null,"sats":null,"fix_mode":null,"status":"no_fix","source":{"type":"Buffer","data":[]},"native_concentratord_status":"","chirpstack_mirror_status":{"type":"Buffer","data":[75]},"last_fix_at":null,"last_good_fix_at":null,"sync_version":2,"updated_at":""}`
)

func TestGatewayLocationRead(t *testing.T) {
	const secret = "synthetic-gateway-location-test"
	t.Setenv("AUTH_TOKEN_SECRET", secret)
	t.Setenv("JWT_SECRET", "")

	// Use the harness's synthetic seed for both route entry points.
	seedFile, err := os.ReadFile("../../../harness/scenarios/wave2-gateway-location.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Steps []struct {
			SQL string
		}
	}
	if err := json.Unmarshal(seedFile, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Steps) == 0 || fixture.Steps[0].SQL == "" {
		t.Fatal("gateway location fixture has no SQL seed")
	}

	token := func(id float64, username string, now int64) string {
		t.Helper()
		signed, err := auth.Issue(secret, jsvalue.Num(id), jsvalue.Str(username), jsvalue.Obj(), now)
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + signed
	}
	now := time.Now().UnixMilli()
	owner := token(501, "location-owner", now)
	wrongName := token(501, "unmatched", now)
	expired := token(501, "location-owner", 0)
	for _, mode := range []string{"legacy", "scoped"} {
		t.Run(mode, func(t *testing.T) {
			scoped := mode == "scoped"
			flag := "0"
			if scoped {
				flag = "1"
			}
			t.Setenv("OSI_SCOPED_ACCESS", flag)
			t.Setenv("DEVICE_EUI", " 0016c001f1000001 ")
			t.Setenv("LINK_GATEWAY_DEVICE_EUI", "0016C001F1000002")
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			exec := func(statement string) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			exec(fixture.Steps[0].SQL)

			read := func(path, bearer string, status int, body string) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", bearer)
				w := httptest.NewRecorder()
				b.ServeHTTP(w, r)
				if w.Code != status || w.Body.String() != body {
					t.Errorf("GET %s returned %d %s, want %d %s", path, w.Code, w.Body, status, body)
				}
				if w.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
					w.Header().Get("Access-Control-Allow-Origin") != "*" ||
					w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,PUT,DELETE,OPTIONS" ||
					w.Header().Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
					t.Errorf("GET %s headers = %v", path, w.Header())
				}
			}
			totalChanges := func() int {
				t.Helper()
				var n int
				if err := db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := totalChanges()
			read(gatewayLocationTestPath, owner, 200, gatewayLocationNoFix)
			read("/API/GateWays/%200016c001f1000002%20/LOCATION/?gatewayEui=ignored", owner, 200, gatewayLocationFix)
			read("/api/gateways/%C2%A0lab%2f%27%C3%9F%C2%A0/location", owner, 200, gatewayLocationLab)
			read("/api/gateways/0016C001F1000003/location", owner, 404, `{"message":"Gateway location not found"}`)
			read("/api/gateways/0016C001F1000004/location", owner, 404, `{"message":"Gateway location not found"}`)
			read("/api/gateways/%20/location", owner, 400, `{"message":"Gateway device EUI is required"}`)
			read("/api/gateways/LAB%00TAIL/location", owner, 500, `{"error":"device-api failed","message":"Error: SQLITE_ERROR: unrecognized token: \"'LAB\""}`)
			if after := totalChanges(); after != before {
				t.Errorf("GET changed rows: total_changes() went from %d to %d", before, after)
			}
			t.Setenv("DEVICE_EUI", "")
			read(gatewayLocationTestPath, owner, 400, `{"message":"Gateway device EUI is required"}`)
			read("/api/gateways/0016C001F1000002/location", owner, 200, gatewayLocationFix)
			t.Setenv("DEVICE_EUI", "0016C001F1000001")

			if scoped {
				read(gatewayLocationTestPath, "", 401, `{"message":"Unauthorized"}`)
				read(gatewayLocationTestPath, expired, 401, `{"message":"Token expired"}`)
				read(gatewayLocationTestPath, wrongName, 401, `{"message":"Unauthorized"}`)
			} else {
				read(gatewayLocationTestPath, "", 401, `{"error":"Unauthorized","message":"Unauthorized"}`)
				read(gatewayLocationTestPath, expired, 401, `{"error":"Unauthorized","message":"Token expired"}`)
				read(gatewayLocationTestPath, wrongName, 200, gatewayLocationNoFix)
			}
			exec("UPDATE users SET role='viewer' WHERE id=501")
			if scoped {
				read("/api/gateways/%20/location", owner, 403, `{"message":"Forbidden"}`)
			} else {
				read(gatewayLocationTestPath, owner, 200, gatewayLocationNoFix)
			}
			exec("UPDATE users SET role='admin' WHERE id=501")
			exec("DROP TABLE gateway_locations")
			read(gatewayLocationTestPath, owner, 500, `{"error":"device-api failed","message":"Error: SQLITE_ERROR: no such table: gateway_locations"}`)
		})
	}
}
