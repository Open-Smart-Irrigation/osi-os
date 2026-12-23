package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const zoneAssignmentsTestSecret = "synthetic-zone-assignments-test"
const zoneAssignmentsTestPath = "/api/devices/"

func zoneAssignmentsToken(payload string) string {
	part := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, []byte(zoneAssignmentsTestSecret))
	mac.Write([]byte(part))
	return "Bearer " + part + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestDeviceZoneAssignmentsRead(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", scoped)
			t.Setenv("AUTH_TOKEN_SECRET", zoneAssignmentsTestSecret)
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			exec := func(statement string) {
				t.Helper()
				if _, err := db.ExecContext(context.Background(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
				(1,'viewer','synthetic','2026-01-01','viewer','wave2-viewer',NULL),
				(2,'owner','synthetic','2026-01-01','researcher','wave2-owner',NULL),
				(3,'disabled','synthetic','2026-01-01','viewer','wave2-disabled',x''),
				(4,'no-uuid','synthetic','2026-01-01','viewer',NULL,NULL)`)
			exec("UPDATE users SET user_uuid = NULL WHERE id = 4")
			exec(`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at,deleted_at) VALUES
				('LEGACY-STATION','Station','SENSECAP_S2120',2,'2026-01-01','2026-01-01',NULL),
				('OTHER-TYPE','Soil sensor','KIWI_SENSOR',1,'2026-01-01','2026-01-01',NULL),
				('UNASSIGNED','Station','AQUASCOPE_LORAIN',1,'2026-01-01','2026-01-01',NULL),
				('DISABLED-OWNED','Station','SENSECAP_S2120',3,'2026-01-01','2026-01-01',NULL),
				('DELETED','Station','SENSECAP_S2120',1,'2026-01-01','2026-01-01','2026-01-02')`)
			exec(`INSERT INTO irrigation_zones(id,name,user_id,deleted_at) VALUES
				(8,'Archived zone',2,'2026-01-02'),(2,x'5A00',2,NULL)`)
			exec("PRAGMA foreign_keys=OFF")
			exec(`INSERT INTO weather_station_zones(deveui,zone_id) VALUES
				('LEGACY-STATION',8),('LEGACY-STATION',2),('LEGACY-STATION',4.5),
				('LEGACY-STATION',9007199254740993),('LEGACY-STATION','old'),('LEGACY-STATION',x''),
				('OTHER-TYPE',8),('DELETED',8)`)
			exec("PRAGMA foreign_keys=ON")

			get := func(eui, authorization string) *httptest.ResponseRecorder {
				return historyRequest(b, http.MethodGet, zoneAssignmentsTestPath+eui+"/zone-assignments", authorization)
			}
			checkRoute := func(t *testing.T, res *httptest.ResponseRecorder, status int, body string) {
				t.Helper()
				if res.Code != status || res.Body.String() != body {
					t.Fatalf("got %d %s, want %d %s", res.Code, res.Body.String(), status, body)
				}
				if res.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
					res.Header().Get("Access-Control-Allow-Origin") != "*" ||
					res.Header().Get("Access-Control-Allow-Methods") != "" ||
					res.Header().Get("Access-Control-Allow-Headers") != "" {
					t.Fatalf("headers = %v", res.Header())
				}
			}
			check := func(name, eui, authorization string, status int, body string) {
				t.Helper()
				t.Run(name, func(t *testing.T) { checkRoute(t, get(eui, authorization), status, body) })
			}
			refused := func(name, eui, authorization string) {
				t.Helper()
				t.Run(name, func(t *testing.T) { checkSignInRefusal(t, get(eui, authorization)) })
			}

			const notFound = `{"error":"Device not found"}`
			owner := zoneAssignmentsToken(`{"iat":4102444800000,"userId":"2","username":{"toString":0}}`)
			viewer := zoneAssignmentsToken(`{"iat":4102444800000,"userId":1}`)
			disabled := zoneAssignmentsToken(`{"iat":4102444800000,"userId":3}`)
			unknown := zoneAssignmentsToken(`{"iat":4102444800000,"userId":99}`)
			const stationRows = `[{"zone_id":2,"zone_name":{"type":"Buffer","data":[90,0]}},{"zone_id":4.5,"zone_name":null},{"zone_id":8,"zone_name":"Archived zone"},{"zone_id":9007199254740992,"zone_name":null},{"zone_id":"old","zone_name":null},{"zone_id":{"type":"Buffer","data":[]},"zone_name":null}]`
			check("owner and normalized path", "%20legacy-station%20", owner, 200, stationRows)
			check("extra token parts ignored", "LEGACY-STATION", owner+".unused", 200, stationRows)
			check("whitespace belongs to signature before extra part", "LEGACY-STATION", owner+" .unused", 401, `{"error":"Invalid token"}`)
			part, _, _ := strings.Cut(owner, ".")
			check("signature byte length mismatch", "LEGACY-STATION", part+"."+strings.Repeat("a", 42)+"\xe9", 500,
				`{"error":"Input buffers must have the same byte length"}`)
			check("non-weather device", "OTHER-TYPE", viewer, 200, `[{"zone_id":8,"zone_name":"Archived zone"}]`)
			check("no rows", "UNASSIGNED", viewer, 200, `[]`)
			check("deleted device", "DELETED", viewer, 404, notFound)
			check("missing device", "unknown", viewer, 404, notFound)
			check("missing bearer", "unknown", "", 401, `{"error":"Unauthorized"}`)
			check("invalid token", "unknown", "Bearer bad.token", 401, `{"error":"Invalid token"}`)
			refused("expired before user id conversion", "unknown", zoneAssignmentsToken(`{"userId":{"valueOf":0,"toString":0},"exp":-1}`))
			refused("signed null", "unknown", zoneAssignmentsToken("null"))
			refused("malformed signed JSON", "unknown", zoneAssignmentsToken("["))

			refused("disabled account before device lookup", "unknown", disabled)
			refused("disabled owner", "DISABLED-OWNED", disabled)
			refused("missing account before device lookup", "unknown", unknown)
			if scoped == "1" {
				check("viewer can read another owner's assignments", "LEGACY-STATION", viewer, 200, stationRows)
				check("account without UUID", "LEGACY-STATION", zoneAssignmentsToken(`{"iat":4102444800000,"userId":4}`), 500,
					`{"error":"resolveScope called without user_uuid"}`)
				exec("UPDATE users SET disabled_at='2026-01-02' WHERE id=1")
				refused("disabled account while its scope is cached", "LEGACY-STATION", viewer)
				behindGate := func() *httptest.ResponseRecorder {
					return routeBehindGate(b, (*backend).getDeviceZoneAssignments, zoneAssignmentsTestPath+"LEGACY-STATION/zone-assignments",
						viewer, params{"deveui": "LEGACY-STATION"})
				}
				t.Run("enabled scope stays cached", func(t *testing.T) { checkRoute(t, behindGate(), 200, stationRows) })
				b.invalidateScope(storedOf("wave2-viewer"))
				t.Run("disabled after scope invalidation", func(t *testing.T) {
					checkRoute(t, behindGate(), 403, `{"error":"account disabled"}`)
				})
			} else {
				check("viewer cannot read another owner's assignments", "LEGACY-STATION", viewer, 404, notFound)
			}

			exec("ALTER TABLE weather_station_zones RENAME TO wave2_wsz_hidden")
			check("assignment query error", "LEGACY-STATION", owner, 500, `{"error":"SQLITE_ERROR: no such table: weather_station_zones"}`)
			check("device lookup precedes assignment query", "unknown", owner, 404, notFound)
		})
	}
}

// The sign-in gate refuses a signed payload that is not JSON before any route,
// so the routes' Node-compatible parser diagnostics are checked directly.
func TestSignedPayloadDiagnostics(t *testing.T) {
	for payload, want := range map[string]string{
		`[`:                     "Unexpected end of JSON input",
		`undefined`:             `"undefined" is not valid JSON`,
		`{"x":"\q"}`:            "Bad escaped character in JSON at position 7",
		`{"💧":"\uG000"}`:        "Bad Unicode escape in JSON at position 9",
		`{"💧":"\u12`:            "Bad Unicode escape in JSON at position 11",
		`{"💧":"\u12 `:           "Bad Unicode escape in JSON at position 11",
		"{\"s\":\"\xe2\x82\",}": "Expected double-quoted property name in JSON at position 9",
	} {
		if got := legacyConfigTokenError(jsvalue.DecodeUTF8(payload)); got != want {
			t.Errorf("%q: got %q, want %q", payload, got, want)
		}
	}
}
