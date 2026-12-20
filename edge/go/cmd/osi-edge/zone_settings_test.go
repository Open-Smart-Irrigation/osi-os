package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// Zone settings over a disposable copy of the seed with synthetic accounts.
// Expected statuses and bodies come from the flow nodes at 86d3e16c.

const (
	zoneSettingsSecret = "synthetic-zone-settings-secret"
	zoneSettingsLoRain = "A840410000000001"
	zoneSettingsS2120  = "A840410000000002"
	zoneSettingsSoil   = "A840410000000003"
)

var zoneSettingsUsers = map[string]int{"owner": 1, "granted": 2, "viewer": 3, "stranger": 4, "disabled": 5}

type zoneSettingsHarness struct {
	t *testing.T
	b *backend
}

// Zones 1 and 10 belong to owner, zone 2 to stranger, zone 3 is deleted.
// granted (researcher) and viewer hold a grant on zone 1 only.
func newZoneSettingsHarness(t *testing.T, scoped string) zoneSettingsHarness {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", zoneSettingsSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := zoneSettingsHarness{t, &backend{db: db}}
	for _, statement := range []string{
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
			(1,'owner','synthetic-unused','2026-01-01','admin','zs-owner',NULL),
			(2,'granted','synthetic-unused','2026-01-01','researcher','zs-granted',NULL),
			(3,'viewer','synthetic-unused','2026-01-01','viewer','zs-viewer',NULL),
			(4,'stranger','synthetic-unused','2026-01-01','researcher','zs-stranger',NULL),
			(5,'disabled','synthetic-unused','2026-01-01','researcher','zs-disabled','2026-01-02')`,
		`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,updated_at,deleted_at) VALUES
			(1,1,'One','zs-zone-1','0016C001F1000001','UTC',3,'2026-01-01',NULL),
			(10,1,'Ten','zs-zone-10','0016C001F1000001','UTC',3,'2026-01-01',NULL),
			(2,4,'Two','zs-zone-2','0016C001F1000001','UTC',3,'2026-01-01',NULL),
			(3,1,'Gone','zs-zone-3','0016C001F1000001','UTC',3,'2026-01-01','2026-01-02')`,
		`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES
			('zs-a1','zs-granted','zs-zone-1','2026-01-01'),
			('zs-a2','zs-viewer','zs-zone-1','2026-01-01')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
			('` + zoneSettingsLoRain + `','LoRain','AQUASCOPE_LORAIN',1,1,'2026-01-01','2026-01-01'),
			('` + zoneSettingsS2120 + `','Station','SENSECAP_S2120',1,NULL,'2026-01-01','2026-01-01'),
			('` + zoneSettingsSoil + `','Soil','DRAGINO_LSN50',1,1,'2026-01-01','2026-01-01')`,
		`INSERT INTO weather_station_zones(deveui,zone_id) VALUES ('` + zoneSettingsS2120 + `',1)`,
		`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
			VALUES('cloud',1,'0016C001F1000001','2026-01-01')
			ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`,
		`DELETE FROM sync_outbox`,
	} {
		h.exec(statement)
	}
	return h
}

func (h zoneSettingsHarness) exec(statement string, args ...any) {
	h.t.Helper()
	if _, err := h.b.db.ExecContext(context.Background(), statement, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h zoneSettingsHarness) text(query string, args ...any) string {
	h.t.Helper()
	var value string
	if err := h.b.db.QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

// snapshot is everything the four writers may change.
func (h zoneSettingsHarness) snapshot() string {
	h.t.Helper()
	return h.text(`SELECT (SELECT group_concat(quote(id)||quote(timezone)||quote(latitude)||quote(longitude)||
		quote(crop_type)||quote(area_m2)||quote(sync_version)||quote(updated_at),';')
		FROM (SELECT * FROM irrigation_zones ORDER BY id))
		||'|'||(SELECT count(*) FROM sync_outbox)
		||'|'||(SELECT count(*) FROM zone_rain_source)
		||'|'||(SELECT count(*) FROM rain_instrument_days)`)
}

func (h zoneSettingsHarness) bearer(user string) string {
	h.t.Helper()
	if user == "" {
		return ""
	}
	if user == "forged" {
		return "Bearer forged.signature"
	}
	token, err := auth.Issue(zoneSettingsSecret, jsvalue.Num(float64(zoneSettingsUsers[user])), jsvalue.Str(user),
		jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		h.t.Fatal(err)
	}
	return "Bearer " + token
}

func (h zoneSettingsHarness) request(method, user, target, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if authorization := h.bearer(user); authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	h.b.ServeHTTP(w, r)
	return w
}

func (h zoneSettingsHarness) put(user, zone, setting, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.request(http.MethodPut, user, "/api/irrigation-zones/"+zone+"/"+setting, body)
}

func (h zoneSettingsHarness) expect(w *httptest.ResponseRecorder, status int, body string) {
	h.t.Helper()
	if w.Code != status || w.Body.String() != body {
		h.t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, status, body)
	}
}

// refuse asserts a refusal that writes nothing.
func (h zoneSettingsHarness) refuse(user, zone, setting, body string, status int, want string) {
	h.t.Helper()
	before := h.snapshot()
	h.expect(h.put(user, zone, setting, body), status, want)
	if after := h.snapshot(); after != before {
		h.t.Fatalf("PUT %s/%s %s as %q wrote:\n %s\n %s", zone, setting, body, user, before, after)
	}
}

// event is the only sync_outbox row; it is removed for the next assertion.
func (h zoneSettingsHarness) event(op string) jsvalue.Value {
	h.t.Helper()
	got := h.text(`SELECT (SELECT count(*) FROM sync_outbox)||' '||COALESCE((SELECT group_concat(op) FROM sync_outbox),'')`)
	if got != "1 "+op {
		h.t.Fatalf("sync_outbox = %q, want one %s", got, op)
	}
	payload, err := jsvalue.Parse([]byte(h.text("SELECT payload_json FROM sync_outbox")))
	if err != nil {
		h.t.Fatal(err)
	}
	h.exec("DELETE FROM sync_outbox")
	return payload
}

var zoneSettingsWrites = []struct{ setting, body string }{
	{"timezone", `{"timezone":"Europe/Zurich"}`},
	{"location", `{"latitude":46.5,"longitude":7.25}`},
	{"rain-source", `{"deveui":"` + zoneSettingsS2120 + `"}`},
}

func TestZoneSettingsAuthorization(t *testing.T) {
	for _, write := range zoneSettingsWrites {
		t.Run("legacy "+write.setting, func(t *testing.T) {
			h := newZoneSettingsHarness(t, "0")
			missing, invalid := `{"error":"Unauthorized"}`, `{"error":"Invalid token"}`
			notFound := `{"error":"Zone not found or access denied"}`
			switch write.setting {
			case "timezone":
				missing = `{"error":"invalid_timezone","message":"Unauthorized"}`
				invalid = `{"error":"invalid_timezone","message":"Invalid token"}`
			case "rain-source":
				notFound = `{"error":"Zone not found"}`
			}
			h.refuse("", "1", write.setting, write.body, 401, missing)
			h.refuse("forged", "1", write.setting, write.body, 401, invalid)
			h.refuse("disabled", "1", write.setting, write.body, 401, unauthorizedResponse)
			// Without scoped access a zone is its owner's only; a grant is nothing.
			h.refuse("granted", "1", write.setting, write.body, 404, notFound)
			h.refuse("stranger", "1", write.setting, write.body, 404, notFound)
			h.refuse("owner", "3", write.setting, write.body, 404, notFound)
			h.refuse("owner", "999", write.setting, write.body, 404, notFound)
			w := h.put("owner", "1", write.setting, write.body)
			if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatalf("owner: %d %s %v", w.Code, w.Body, w.Header())
			}
		})
	}
	for _, write := range zoneSettingsWrites {
		t.Run("scoped "+write.setting, func(t *testing.T) {
			h := newZoneSettingsHarness(t, "1")
			const notFound = `{"error":"Zone not found"}`
			h.refuse("", "1", write.setting, write.body, 401, `{"error":"Unauthorized"}`)
			h.refuse("forged", "1", write.setting, write.body, 401, `{"error":"Invalid token"}`)
			h.refuse("disabled", "1", write.setting, write.body, 401, unauthorizedResponse)
			h.refuse("viewer", "1", write.setting, write.body, 403, `{"error":"Forbidden"}`)
			h.refuse("stranger", "1", write.setting, write.body, 404, notFound)
			h.refuse("granted", "10", write.setting, write.body, 404, notFound)
			h.refuse("granted", "2", write.setting, write.body, 404, notFound)
			h.refuse("owner", "3", write.setting, write.body, 404, notFound)
			h.refuse("granted", "1junk", write.setting, write.body, 400, `{"error":"Invalid zone ID"}`)

			// Number("10.0e-1") is the granted zone 1; parseInt is zone 10.
			if write.setting != "rain-source" {
				h.refuse("granted", "10.0e-1", write.setting, write.body, 400, `{"error":"Invalid zone ID"}`)
				h.refuse("owner", "1e1", write.setting, write.body, 400, `{"error":"Invalid zone ID"}`)
			}

			for _, user := range []string{"granted", "owner"} {
				if w := h.put(user, "1", write.setting, write.body); w.Code != 200 {
					t.Fatalf("%s: %d %s", user, w.Code, w.Body)
				}
			}
			if write.setting == "rain-source" {
				// The rain node reads Number too, so the spelling stays zone 1.
				if w := h.put("granted", "10.0e-1", write.setting, write.body); w.Code != 200 {
					t.Fatalf("10.0e-1: %d %s", w.Code, w.Body)
				}
				if got := h.text("SELECT group_concat(zone_id||' '||selected_by_uuid) FROM zone_rain_source"); got != "1 zs-granted" {
					t.Fatalf("zone_rain_source = %q", got)
				}
			}
		})
	}
}

// The guard matches the path as Express gave it, case and trailing slash
// included, although the route itself accepts both.
func TestZoneSettingsRouteGuard(t *testing.T) {
	for _, write := range zoneSettingsWrites {
		t.Run(write.setting, func(t *testing.T) {
			for _, scoped := range []string{"0", "1"} {
				h := newZoneSettingsHarness(t, scoped)
				before := h.snapshot()
				for _, target := range []string{
					"/api/irrigation-zones/1/" + write.setting + "/",
					"/api/Irrigation-Zones/1/" + write.setting,
				} {
					w := h.request(http.MethodPut, "owner", target, write.body)
					h.expect(w, 404, `{"error":"Zone config route not found"}`)
					if w.Header().Get("Access-Control-Allow-Origin") != "" {
						t.Fatalf("guard answer carries CORS: %v", w.Header())
					}
				}
				if after := h.snapshot(); after != before {
					t.Fatalf("guard refusal wrote: %s", after)
				}
			}
		})
	}
}

func TestZoneSettingsTimezone(t *testing.T) {
	t.Run("rejects", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		required := `{"error":"invalid_timezone","message":"timezone is required"}`
		unknown := `{"error":"invalid_timezone","message":"timezone must be a valid IANA time zone"}`
		for _, body := range []string{`{}`, `[]`, `{"timezone":null}`, `{"timezone":"  "}`, `{"timezone":0}`} {
			h.refuse("owner", "1", "timezone", body, 422, required)
		}
		h.refuse("owner", "1", "timezone", `{"timezone":"Mars/Olympus"}`, 422, unknown)
		h.refuse("owner", "1", "timezone", `{"timezone":"Europe/Zurich'"}`, 422, unknown)
		// Validation comes before the zone lookup.
		h.refuse("owner", "999", "timezone", `{"timezone":"Mars/Olympus"}`, 422, unknown)
		h.refuse("owner", "1", "timezone", `{"timezone":{"toString":null}}`, 500,
			`{"error":"Cannot convert object to primitive value"}`)
		h.refuse("owner", "abc", "timezone", `{"timezone":"UTC"}`, 500, `{"error":"SQLITE_ERROR: no such column: NaN"}`)
	})
	t.Run("stores_and_emits", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		h.expect(h.put("owner", "1", "timezone", `{"timezone":"  Europe/Zurich "}`), 200,
			`{"success":true,"zone_id":1,"timezone":"Europe/Zurich"}`)
		if got := h.text(`SELECT timezone||' '||sync_version||' '||(updated_at<>'2026-01-01') FROM irrigation_zones WHERE id=1`); got != "Europe/Zurich 4 1" {
			t.Fatalf("zone = %q", got)
		}
		if got := h.event("ZONE_UPSERTED").Get("timezone").MustString(); got != "Europe/Zurich" {
			t.Fatalf("outbox timezone = %q", got)
		}
	})
	t.Run("parse_int_ids", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		for _, id := range []string{"1junk", "1.9", "0x1", "%201"} {
			h.expect(h.put("owner", id, "timezone", `{"timezone":"UTC"}`), 200,
				`{"success":true,"zone_id":1,"timezone":"UTC"}`)
		}
		h.expect(h.put("owner", "0xA", "timezone", `{"timezone":"UTC"}`), 200,
			`{"success":true,"zone_id":10,"timezone":"UTC"}`)
	})
}

func TestZoneSettingsLocation(t *testing.T) {
	t.Run("rejects", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		for _, body := range []string{
			`{}`, `[]`, `{"latitude":null,"longitude":7}`, `{"latitude":"","longitude":7}`,
			`{"latitude":90.5,"longitude":7}`, `{"latitude":-91,"longitude":7}`,
			`{"latitude":"Infinity","longitude":7}`, `{"latitude":"1e999","longitude":7}`,
		} {
			h.refuse("owner", "1", "location", body, 400, `{"error":"Invalid latitude"}`)
		}
		for _, body := range []string{`{"latitude":46}`, `{"latitude":46,"longitude":180.5}`, `{"latitude":46,"longitude":"east"}`} {
			h.refuse("owner", "1", "location", body, 400, `{"error":"Invalid longitude"}`)
		}
		h.refuse("owner", "abc", "location", `{}`, 400, `{"error":"Invalid zone ID"}`)
		h.refuse("owner", "1", "location", `{"latitude":{"toString":null},"longitude":7}`, 500,
			`{"error":"Cannot convert object to primitive value"}`)
	})
	t.Run("stores_and_emits", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		h.expect(h.put("owner", "1", "location", `{"latitude":46.5,"longitude":7.25}`), 200,
			`{"success":true,"zone_id":1,"latitude":46.5,"longitude":7.25}`)
		if got := h.text(`SELECT latitude||' '||longitude||' '||sync_version||' '||(updated_at<>'2026-01-01') FROM irrigation_zones WHERE id=1`); got != "46.5 7.25 4 1" {
			t.Fatalf("zone = %q", got)
		}
		payload := h.event("ZONE_LOCATION_UPSERTED")
		if payload.Get("latitude").MustNumber() != 46.5 || payload.Get("longitude").MustNumber() != 7.25 {
			t.Fatalf("outbox location differs")
		}
	})
	t.Run("parse_float", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		h.expect(h.put("owner", "1", "location", `{"latitude":" -90north","longitude":"1.8e2"}`), 200,
			`{"success":true,"zone_id":1,"latitude":-90,"longitude":180}`)
		h.expect(h.put("owner", "1", "location", `{"latitude":[".5"],"longitude":"7.abc"}`), 200,
			`{"success":true,"zone_id":1,"latitude":0.5,"longitude":7}`)
		if got := h.text(`SELECT typeof(latitude)||' '||typeof(longitude) FROM irrigation_zones WHERE id=1`); got != "real real" {
			t.Fatalf("storage = %q", got)
		}
	})
}

func TestZoneSettingsRainSource(t *testing.T) {
	const candidates = `"candidates":[{"deveui":"` + zoneSettingsLoRain + `","name":"LoRain","type_id":"AQUASCOPE_LORAIN","via":"direct"},` +
		`{"deveui":"` + zoneSettingsS2120 + `","name":"Station","type_id":"SENSECAP_S2120","via":"weather_station"}]`
	const chosen = `{"state":"selected","selected_deveui":"` + zoneSettingsS2120 + `","basis":"explicit",` + candidates + `,"suggested_deveui":null}`
	const cleared = `{"state":"ambiguous","selected_deveui":null,"basis":null,` + candidates + `,"suggested_deveui":"` + zoneSettingsLoRain + `"}`
	const stored = `SELECT quote(selected_deveui)||' '||(selected_at IS NOT NULL)||' '||quote(selected_by_uuid) FROM zone_rain_source WHERE zone_id=1`

	t.Run("rejects", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		for _, body := range []string{`{}`, `[]`, `{"deveui":""}`, `{"deveui":"  "}`, `{"deveui":7}`, `{"deveui":{}}`,
			`{"deveui":"` + strings.Repeat("A", 65) + `"}`} {
			h.refuse("owner", "1", "rain-source", body, 400, `{"error":"deveui must be a rain gauge DevEUI or null"}`)
		}
		for _, eui := range []string{zoneSettingsSoil, "A840410000000099"} {
			h.refuse("owner", "1", "rain-source", `{"deveui":"`+eui+`"}`, 400,
				`{"error":"This device is not a rain gauge of the zone","reason":"not_a_candidate"}`)
		}
		h.refuse("owner", "1.5", "rain-source", `{"deveui":null}`, 400, `{"error":"Invalid zone ID"}`)
	})
	t.Run("select_and_clear", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		for _, step := range []struct{ body, view, row string }{
			{`{"deveui":" ` + strings.ToLower(zoneSettingsS2120) + ` "}`, chosen, "'" + zoneSettingsS2120 + "' 1 'zs-owner'"},
			{`{"deveui":null}`, cleared, "NULL 0 'zs-owner'"},
		} {
			h.expect(h.put("owner", "1", "rain-source", step.body), 200, step.view)
			h.expect(h.request(http.MethodGet, "owner", "/api/irrigation-zones/1/rain-source", ""), 200, step.view)
			if got := h.text(stored); got != step.row {
				t.Fatalf("zone_rain_source = %q, want %q", got, step.row)
			}
		}
	})
	t.Run("reprojects_thirty_days", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		today := time.Now().UTC()
		day := func(ago int) string { return today.AddDate(0, 0, -ago).Format(time.DateOnly) }
		// Ages stay on their side of the window if the date turns over here.
		for _, row := range []struct {
			ago      int
			coverage any
		}{{0, "unknown"}, {28, "unknown"}, {31, "unknown"}, {1, nil}} {
			h.exec(`INSERT INTO zone_daily_environment(zone_id,date,rainfall_mm,rain_source,rain_coverage) VALUES(1,?,2,'none',?)`,
				day(row.ago), row.coverage)
		}
		h.exec("DELETE FROM sync_outbox")
		h.exec("DELETE FROM sync_history_dirty_keys")
		h.expect(h.put("owner", "1", "rain-source", `{"deveui":"`+zoneSettingsS2120+`"}`), 200, chosen)

		// Both reprojected zone days are marked for the history correction.
		if got := h.text(`SELECT count(*) FROM sync_history_dirty_keys WHERE table_name='zone_daily_environment'
			AND (row_key LIKE '%|'||? OR row_key LIKE '%|'||?)`, day(0), day(28)); got != "2" {
			t.Fatalf("zone day dirty keys = %q", got)
		}

		// One instrument day per farm day of the window, and no new zone day.
		if got := h.text(`SELECT count(*)||' '||count(DISTINCT date) FROM rain_instrument_days WHERE deveui=?`, zoneSettingsS2120); got != "30 30" {
			t.Fatalf("instrument days = %q", got)
		}
		if got := h.text(`SELECT group_concat(sync_version||quote(rain_selected_deveui),',') FROM
			(SELECT * FROM zone_daily_environment WHERE zone_id=1 ORDER BY date)`); got !=
			"0NULL,1'"+zoneSettingsS2120+"',0NULL,1'"+zoneSettingsS2120+"'" {
			t.Fatalf("zone days (oldest first) = %q", got)
		}
		if got := h.text(`SELECT count(*)||' '||group_concat(DISTINCT op) FROM sync_outbox`); got != "2 ZONE_ENVIRONMENT_APPENDED" {
			t.Fatalf("outbox = %q", got)
		}
	})
}

// The config route was already ported; these pin its refusals, write and grant.
func TestZoneSettingsConfig(t *testing.T) {
	t.Run("rejects", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		for _, test := range []struct{ body, message string }{
			{`{"areaM2":0}`, "Area must be greater than 0"},
			{`{"area_m2":"wide"}`, "Area must be greater than 0"},
			{`{"irrigationEfficiencyPct":101}`, "Irrigation efficiency must be between 0 and 100"},
			{`{"scheduling_mode":"cloud"}`, "Scheduling mode must be local or server_preferred"},
			{`{"weatherSource":"open-meteo"}`, "Weather provider must be 1 to 20 lower-case letters or underscores"},
			{`{"stageStartedOn":"2026-02-30"}`, "stageStartedOn must be YYYY-MM-DD or null"},
			{`{"cropType":"apple","areaM2":-1}`, "Area must be greater than 0"},
		} {
			h.refuse("owner", "1", "config", test.body, 400, `{"error":"`+test.message+`"}`)
		}
		h.refuse("stranger", "1", "config", `{"cropType":"apple"}`, 404, `{"error":"Zone not found or access denied"}`)
		h.refuse("owner", "3", "config", `{"cropType":"apple"}`, 404, `{"error":"Zone not found or access denied"}`)
		h.refuse("owner", "abc", "config", `{"cropType":"apple"}`, 400, `{"error":"Invalid zone ID"}`)
	})
	t.Run("stores_and_emits", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "0")
		w := h.put("owner", "1", "config", `{"cropType":"apple","areaM2":"2500.5","schedulingMode":" SERVER_PREFERRED "}`)
		response, err := jsvalue.Parse(w.Body.Bytes())
		if w.Code != 200 || err != nil || response.Get("crop_type").MustString() != "apple" ||
			response.Get("area_m2").MustNumber() != 2500.5 || response.Get("scheduling_mode").MustString() != "server_preferred" {
			t.Fatalf("config: %d %s", w.Code, w.Body)
		}
		if got := h.text(`SELECT crop_type||' '||area_m2||' '||scheduling_mode||' '||sync_version FROM irrigation_zones WHERE id=1`); got != "apple 2500.5 server_preferred 4" {
			t.Fatalf("zone = %q", got)
		}
		if got := h.event("ZONE_CONFIG_UPSERTED").Get("crop_type").MustString(); got != "apple" {
			t.Fatalf("outbox crop_type = %q", got)
		}
		// Nothing to change writes and emits nothing.
		before := h.snapshot()
		if w := h.put("owner", "1", "config", `{}`); w.Code != 200 || h.snapshot() != before {
			t.Fatalf("empty config: %d %s", w.Code, w.Body)
		}
	})
	t.Run("scoped_grant", func(t *testing.T) {
		h := newZoneSettingsHarness(t, "1")
		h.refuse("viewer", "1", "config", `{"cropType":"apple"}`, 403, `{"error":"Forbidden"}`)
		h.refuse("granted", "10", "config", `{"cropType":"apple"}`, 404, `{"error":"Zone not found"}`)
		if w := h.put("granted", "1", "config", `{"cropType":"apple"}`); w.Code != 200 {
			t.Fatalf("granted: %d %s", w.Code, w.Body)
		}
		if got := h.text(`SELECT crop_type||' '||user_id FROM irrigation_zones WHERE id=1`); got != "apple 1" {
			t.Fatalf("zone = %q", got)
		}
	})
}

// A failure behind the write (the sync trigger, or a re-projected zone day)
// leaves no part of it.
func TestZoneSettingsRollback(t *testing.T) {
	const failOutbox = `CREATE TRIGGER zs_fail BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`
	for _, test := range []struct{ setting, body, trigger string }{
		{"timezone", `{"timezone":"Europe/Zurich"}`, failOutbox},
		{"location", `{"latitude":46.5,"longitude":7.25}`, failOutbox},
		{"config", `{"cropType":"apple"}`, failOutbox},
		// The choice and the instrument days precede this failing update.
		{"rain-source", `{"deveui":"` + zoneSettingsS2120 + `"}`,
			`CREATE TRIGGER zs_fail BEFORE UPDATE ON zone_daily_environment BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`},
	} {
		t.Run(test.setting, func(t *testing.T) {
			h := newZoneSettingsHarness(t, "0")
			h.exec(`INSERT INTO zone_daily_environment(zone_id,date,rain_coverage) VALUES(1,?,'unknown')`,
				time.Now().UTC().Format(time.DateOnly))
			h.exec("DELETE FROM sync_outbox")
			h.exec(test.trigger)
			h.refuse("owner", "1", test.setting, test.body, 500, `{"error":"SQLITE_CONSTRAINT: synthetic failure"}`)
			// The shared connection is out of the transaction.
			h.exec("DROP TRIGGER zs_fail")
			if w := h.put("owner", "1", test.setting, test.body); w.Code != 200 {
				t.Fatalf("after rollback: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestZoneSettingsReadback(t *testing.T) {
	for _, mode := range []struct{ name, scoped, writer string }{{"legacy", "0", "owner"}, {"scoped", "1", "granted"}} {
		t.Run(mode.name, func(t *testing.T) {
			h := newZoneSettingsHarness(t, mode.scoped)
			for _, write := range []struct{ setting, body string }{
				{"timezone", `{"timezone":"Europe/Zurich"}`},
				{"location", `{"latitude":46.5,"longitude":7.25}`},
				{"config", `{"cropType":"apple"}`},
			} {
				if w := h.put(mode.writer, "1", write.setting, write.body); w.Code != 200 {
					t.Fatalf("%s: %d %s", write.setting, w.Code, w.Body)
				}
			}
			w := h.request(http.MethodGet, "owner", "/api/irrigation-zones", "")
			list, err := jsvalue.Parse(w.Body.Bytes())
			if w.Code != 200 || err != nil {
				t.Fatalf("list: %d %s", w.Code, w.Body)
			}
			for _, zone := range list.List {
				if zone.Get("id").MustNumber() != 1 {
					continue
				}
				if zone.Get("timezone").MustString() != "Europe/Zurich" || zone.Get("latitude").MustNumber() != 46.5 ||
					zone.Get("longitude").MustNumber() != 7.25 || zone.Get("crop_type").MustString() != "apple" ||
					zone.Get("sync_version").MustNumber() != 6 {
					t.Fatalf("zone 1 readback: %s", w.Body)
				}
				return
			}
			t.Fatalf("zone 1 missing: %s", w.Body)
		})
	}
}

// "10.0e-1" is the granted zone 1 to the guard and zone 10 to parseInt.
func TestZoneSettingsConfigScope(t *testing.T) {
	h := newZoneSettingsHarness(t, "1")
	h.refuse("granted", "10.0e-1", "config", `{"cropType":"apple"}`, 400, `{"error":"Invalid zone ID"}`)
}
