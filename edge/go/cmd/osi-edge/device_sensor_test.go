package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// Sensor settings over a disposable copy of the seed with synthetic accounts
// and devices. Expected statuses and bodies come from the flow nodes at
// 86d3e16c.

const (
	deviceSensorSecret  = "synthetic-device-sensor-secret"
	deviceSensorSoil    = "A840410000000001" // owner's, in zone 1
	deviceSensorLoose   = "A840410000000002" // owner's, in no zone
	deviceSensorGone    = "A840410000000003" // owner's, soft-deleted
	deviceSensorStation = "A840410000000004" // owner's weather station, in no zone
)

var deviceSensorUsers = map[string]int{"owner": 1, "granted": 2, "viewer": 3, "stranger": 4, "disabled": 5}

type deviceSensorRoute struct{ method, suffix, body string }

var deviceSensorWrites = []deviceSensorRoute{
	{http.MethodPut, "temp", `{"enabled":true}`},
	{http.MethodPut, "dendro", `{"enabled":true}`},
	{http.MethodPut, "rain-gauge", `{"enabled":true}`},
	{http.MethodPut, "flow-meter", `{"enabled":true}`},
	{http.MethodPut, "reference-tree", `{"is_reference_tree":true}`},
	{http.MethodPut, "dendro-config", `{"dendro_stroke_mm":12.5}`},
	{http.MethodPost, "dendro-baseline/reset", `{}`},
}

// name is the route in a subtest name.
func (route deviceSensorRoute) name() string { return strings.ReplaceAll(route.suffix, "/", "-") }

// notFound is the route's own answer for a device it does not write.
func (route deviceSensorRoute) notFound() string {
	if route.suffix == "reference-tree" {
		return `{"error":"Device not found"}`
	}
	return `{"message":"Device not found"}`
}

// ownerOnly marks the two nodes that filter by owner with scoped access on.
func (route deviceSensorRoute) ownerOnly() bool {
	return route.suffix == "dendro-config" || route.suffix == "dendro-baseline/reset"
}

type deviceSensorHarness struct {
	t *testing.T
	b *backend
}

// Zone 1 belongs to owner; granted (researcher) and viewer hold a grant on it.
// The cloud link is on, so a synced change writes sync_outbox.
func newDeviceSensorHarness(t *testing.T, scoped string) deviceSensorHarness {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", deviceSensorSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := deviceSensorHarness{t, &backend{db: db}}
	device := func(eui, typeID, zone, deleted string) string {
		return `('` + eui + `','Sensor','` + typeID + `',1,` + zone + `,'2026-01-01','2026-01-01',` + deleted + `)`
	}
	for _, statement := range []string{
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
			(1,'owner','synthetic-unused','2026-01-01','admin','ds-owner',NULL),
			(2,'granted','synthetic-unused','2026-01-01','researcher','ds-granted',NULL),
			(3,'viewer','synthetic-unused','2026-01-01','viewer','ds-viewer',NULL),
			(4,'stranger','synthetic-unused','2026-01-01','researcher','ds-stranger',NULL),
			(5,'disabled','synthetic-unused','2026-01-01','researcher','ds-disabled','2026-01-02')`,
		`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,updated_at,deleted_at) VALUES
			(1,1,'One','ds-zone-1','0016C001F1000001','UTC',1,'2026-01-01',NULL)`,
		`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES
			('ds-a1','ds-granted','ds-zone-1','2026-01-01'),
			('ds-a2','ds-viewer','ds-zone-1','2026-01-01')`,
		`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
			VALUES('cloud',1,'0016C001F1000001','2026-01-01')
			ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at,deleted_at) VALUES ` +
			device(deviceSensorSoil, "DRAGINO_LSN50", "1", "NULL") + `,` +
			device(deviceSensorLoose, "DRAGINO_LSN50", "NULL", "NULL") + `,` +
			device(deviceSensorGone, "DRAGINO_LSN50", "1", "'2026-01-02'") + `,` +
			device(deviceSensorStation, "SENSECAP_S2120", "NULL", "NULL"),
		`DELETE FROM sync_outbox`,
	} {
		h.exec(statement)
	}
	return h
}

func (h deviceSensorHarness) exec(statement string, args ...any) {
	h.t.Helper()
	if _, err := h.b.db.ExecContext(context.Background(), statement, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h deviceSensorHarness) text(query string, args ...any) string {
	h.t.Helper()
	var value string
	if err := h.b.db.QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

// snapshot is everything these routes may change.
func (h deviceSensorHarness) snapshot() string {
	h.t.Helper()
	return h.text(`SELECT (SELECT group_concat(quote(deveui)||quote(temp_enabled)||quote(dendro_enabled)||
		quote(rain_gauge_enabled)||quote(flow_meter_enabled)||quote(is_reference_tree)||quote(sync_version)||
		quote(updated_at)||quote(dendro_force_legacy)||quote(dendro_stroke_mm)||quote(dendro_ratio_at_retracted)||
		quote(dendro_ratio_at_extended)||quote(dendro_ratio_zero)||quote(dendro_ratio_span)||
		quote(dendro_invert_direction)||quote(dendro_baseline_position_mm)||quote(dendro_baseline_mode_used)||
		quote(dendro_baseline_calibration_signature)||quote(dendro_baseline_pending),';')
		FROM (SELECT * FROM devices ORDER BY deveui))
		||'|'||(SELECT count(*) FROM sync_outbox)`)
}

func (h deviceSensorHarness) bearer(user string) string {
	h.t.Helper()
	switch user {
	case "":
		return ""
	case "forged":
		return "Bearer forged.signature"
	}
	token, err := auth.Issue(deviceSensorSecret, jsvalue.Num(float64(deviceSensorUsers[user])), jsvalue.Str(user),
		jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		h.t.Fatal(err)
	}
	return "Bearer " + token
}

func (h deviceSensorHarness) send(method, authorization, target, contentType, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	h.b.ServeHTTP(w, r)
	return w
}

func (h deviceSensorHarness) call(route deviceSensorRoute, user, eui, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.send(route.method, h.bearer(user), "/api/devices/"+eui+"/"+route.suffix, "application/json", body)
}

func (h deviceSensorHarness) expect(w *httptest.ResponseRecorder, status int, body string) {
	h.t.Helper()
	// The sign-in gate answers ahead of the route and adds no CORS header.
	if w.Code != status || w.Body.String() != body ||
		body != unauthorizedResponse && w.Header().Get("Access-Control-Allow-Origin") != "*" {
		h.t.Fatalf("got %d %s %v, want %d %s", w.Code, w.Body, w.Header(), status, body)
	}
}

// refuse asserts a refusal that writes nothing.
func (h deviceSensorHarness) refuse(route deviceSensorRoute, user, eui, body string, status int, want string) {
	h.t.Helper()
	before := h.snapshot()
	h.expect(h.call(route, user, eui, body), status, want)
	if after := h.snapshot(); after != before {
		h.t.Fatalf("%s %s/%s %s as %q wrote:\n %s\n %s", route.method, eui, route.suffix, body, user, before, after)
	}
}

func (h deviceSensorHarness) accept(route deviceSensorRoute, user, eui, body string) string {
	h.t.Helper()
	w := h.call(route, user, eui, body)
	if w.Code != 200 {
		h.t.Fatalf("%s %s/%s %s as %q: %d %s", route.method, eui, route.suffix, body, user, w.Code, w.Body)
	}
	return w.Body.String()
}

// flagEvent asserts the only sync_outbox row and removes it.
func (h deviceSensorHarness) flagEvent(eui, field string, value, version int) {
	h.t.Helper()
	got := h.text(`SELECT (SELECT count(*) FROM sync_outbox)||' '||COALESCE((SELECT group_concat(op||' '||aggregate_key) FROM sync_outbox),'')`)
	if got != "1 DEVICE_FLAGS_UPDATED "+eui {
		h.t.Fatalf("sync_outbox = %q", got)
	}
	payload, err := jsvalue.Parse([]byte(h.text("SELECT payload_json FROM sync_outbox")))
	if err != nil {
		h.t.Fatal(err)
	}
	if payload.Get(field).Num != float64(value) || payload.Get("sync_version").Num != float64(version) {
		h.t.Fatalf("payload %s = %v at version %v, want %d at %d", field, payload.Get(field).Num,
			payload.Get("sync_version").Num, value, version)
	}
	h.exec("DELETE FROM sync_outbox")
}

func TestDeviceSensorFlagWrites(t *testing.T) {
	for _, mode := range []struct{ name, scoped, writer string }{{"legacy", "0", "owner"}, {"scoped", "1", "granted"}} {
		for _, flag := range deviceSensorFlags {
			t.Run(mode.name+" "+flag.suffix[1:], func(t *testing.T) {
				h := newDeviceSensorHarness(t, mode.scoped)
				route := deviceSensorRoute{method: http.MethodPut, suffix: flag.suffix[1:]}
				stored := "SELECT " + flag.column + "||' '||sync_version||' '||(updated_at<>'2026-01-01') FROM devices WHERE deveui=?"
				for i, step := range []struct {
					body  string
					value int
				}{{`{"enabled":true}`, 1}, {`{"enabled":false}`, 0}} {
					got := h.accept(route, mode.writer, deviceSensorSoil, step.body)
					want := `{"` + flag.column + `":` + strconv.Itoa(step.value) + `}`
					if got != want {
						t.Fatalf("body = %s, want %s", got, want)
					}
					version := i + 2
					if got, want := h.text(stored, deviceSensorSoil), strconv.Itoa(step.value)+" "+strconv.Itoa(version)+" 1"; got != want {
						t.Fatalf("stored = %q, want %q", got, want)
					}
					h.flagEvent(deviceSensorSoil, flag.column, step.value, version)
				}
			})
		}
	}
}

// Only the boolean true and the number 1 turn a flag on.
func TestDeviceSensorFlagValues(t *testing.T) {
	h := newDeviceSensorHarness(t, "0")
	target := "/api/devices/" + deviceSensorSoil + "/temp"
	for _, test := range []struct{ contentType, body, want string }{
		{"application/json", `{"enabled":1}`, "1"},
		{"application/json", `{"enabled":1.0}`, "1"},
		{"application/json", `{"enabled":"1"}`, "0"},
		{"application/json", `{"enabled":"true"}`, "0"},
		{"application/json", `{"enabled":2}`, "0"},
		{"application/json", `{"enabled":null}`, "0"},
		{"application/json", `{"Enabled":true}`, "0"},
		{"application/json", `[true]`, "0"},
		{"application/x-www-form-urlencoded", `enabled=1`, "0"},
		{"text/plain", `{"enabled":true}`, "0"},
		{"application/octet-stream", `{"enabled":true}`, "0"},
		{"application/json", "", "0"},
	} {
		h.exec("UPDATE devices SET temp_enabled = 1 - ? WHERE deveui = ?", test.want, deviceSensorSoil)
		w := h.send(http.MethodPut, h.bearer("owner"), target, test.contentType, test.body)
		h.expect(w, 200, `{"temp_enabled":`+test.want+`}`)
	}
}

func TestDeviceSensorAuthorization(t *testing.T) {
	const unknown = "A8404100000000FF"
	for _, route := range deviceSensorWrites {
		t.Run("legacy "+route.name(), func(t *testing.T) {
			h := newDeviceSensorHarness(t, "0")
			missing := `{"error":"Unauthorized","message":"Unauthorized"}`
			invalid := `{"error":"Unauthorized","message":"Invalid token"}`
			if route.suffix == "reference-tree" {
				missing, invalid = `{"error":"Unauthorized"}`, `{"error":"Invalid token"}`
			}
			h.refuse(route, "", deviceSensorSoil, route.body, 401, missing)
			h.refuse(route, "forged", deviceSensorSoil, route.body, 401, invalid)
			h.refuse(route, "disabled", deviceSensorSoil, route.body, 401, unauthorizedResponse)
			// Without scoped access a device is its owner's only; a grant is nothing.
			h.refuse(route, "granted", deviceSensorSoil, route.body, 404, route.notFound())
			h.refuse(route, "viewer", deviceSensorSoil, route.body, 404, route.notFound())
			h.refuse(route, "stranger", deviceSensorSoil, route.body, 404, route.notFound())
			h.refuse(route, "owner", unknown, route.body, 404, route.notFound())
			h.accept(route, "owner", deviceSensorSoil, route.body)
			h.accept(route, "owner", deviceSensorLoose, route.body)
		})
		t.Run("scoped "+route.name(), func(t *testing.T) {
			h := newDeviceSensorHarness(t, "1")
			const notFound = `{"message":"Device not found"}`
			h.refuse(route, "", deviceSensorSoil, route.body, 401, `{"message":"Unauthorized"}`)
			h.refuse(route, "forged", deviceSensorSoil, route.body, 401, `{"message":"Invalid token"}`)
			h.refuse(route, "disabled", deviceSensorSoil, route.body, 401, unauthorizedResponse)
			// The role is checked before the device.
			h.refuse(route, "viewer", deviceSensorSoil, route.body, 403, `{"message":"Forbidden"}`)
			h.refuse(route, "viewer", unknown, route.body, 403, `{"message":"Forbidden"}`)
			h.refuse(route, "stranger", deviceSensorSoil, route.body, 404, notFound)
			h.refuse(route, "granted", deviceSensorLoose, route.body, 404, notFound)
			h.refuse(route, "owner", deviceSensorLoose, route.body, 404, notFound)
			h.refuse(route, "owner", deviceSensorGone, route.body, 404, notFound)
			h.refuse(route, "owner", unknown, route.body, 404, notFound)
			if route.ownerOnly() {
				h.refuse(route, "granted", deviceSensorSoil, route.body, 404, route.notFound())
				h.refuse(route, "granted", deviceSensorStation, route.body, 404, route.notFound())
			} else {
				h.accept(route, "granted", deviceSensorSoil, route.body)
				// A weather station needs no zone.
				h.accept(route, "granted", deviceSensorStation, route.body)
			}
			h.accept(route, "owner", deviceSensorSoil, route.body)
		})
	}
}

// The flag and reference-tree nodes do not look at deleted_at; the two
// dendrometer nodes do.
func TestDeviceSensorSoftDeletedDevice(t *testing.T) {
	h := newDeviceSensorHarness(t, "0")
	for _, route := range deviceSensorWrites {
		if route.ownerOnly() {
			h.refuse(route, "owner", deviceSensorGone, route.body, 404, route.notFound())
		} else {
			h.accept(route, "owner", deviceSensorGone, route.body)
		}
	}
}

// A validly signed token whose username cannot become a string throws in each
// copy of verifyBearer, and each copy answers in its own envelope.
func TestDeviceSensorTokenFaults(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iat":4102444800000,"userId":1,"username":{"toString":1}}`))
	mac := hmac.New(sha256.New, []byte(deviceSensorSecret))
	mac.Write([]byte(payload))
	authorization := "Bearer " + payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	const thrown = `{"error":"device-api failed","message":"TypeError: Cannot convert object to primitive value"}`
	for _, test := range []struct{ scoped, suffix, want string }{
		{"0", "temp", thrown},
		{"0", "reference-tree", `{"error":"Internal error"}`},
		{"1", "temp", `{"message":"Cannot convert object to primitive value"}`},
		{"1", "reference-tree", `{"message":"Cannot convert object to primitive value"}`},
	} {
		h := newDeviceSensorHarness(t, test.scoped)
		before := h.snapshot()
		w := h.send(http.MethodPut, authorization, "/api/devices/"+deviceSensorSoil+"/"+test.suffix,
			"application/json", `{}`)
		h.expect(w, 500, test.want)
		if h.snapshot() != before {
			t.Fatalf("%s/%s wrote", test.scoped, test.suffix)
		}
	}
}

func TestDeviceSensorRouteGuard(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newDeviceSensorHarness(t, scoped)
		before := h.snapshot()
		for _, route := range deviceSensorWrites {
			path := "/api/devices/" + deviceSensorSoil + "/" + route.suffix
			for _, target := range []string{
				path + "/",
				"/api/devices/" + deviceSensorSoil + "/" + strings.ToUpper(route.suffix),
				"/API/devices/" + deviceSensorSoil + "/" + route.suffix,
				"/api/devices/A8404100000000%30%31/" + route.suffix,
				"/api/devices/" + deviceSensorSoil + "%00/" + route.suffix,
			} {
				w := h.send(route.method, h.bearer("owner"), target, "application/json", route.body)
				h.expect(w, 404, `{"message":"Device config route not found"}`)
			}
		}
		if h.snapshot() != before {
			t.Fatalf("scoped=%s: a refused path wrote", scoped)
		}
		// A query string is not part of the path, and the DevEUI is folded.
		w := h.send(http.MethodPut, h.bearer("owner"), "/api/devices/"+strings.ToLower(deviceSensorSoil)+"/temp?x=1",
			"application/json", `{"enabled":true}`)
		h.expect(w, 200, `{"temp_enabled":1}`)
	}
}

func TestDeviceSensorReferenceTree(t *testing.T) {
	h := newDeviceSensorHarness(t, "0")
	route := deviceSensorRoute{method: http.MethodPut, suffix: "reference-tree"}
	version := 1
	for _, step := range []struct {
		body  string
		value int
	}{
		{`{"is_reference_tree":true}`, 1},
		{`{"is_reference_tree":0}`, 0},
		{`{"is_reference_tree":"false"}`, 1}, // a non-empty string is truthy
		{`{}`, 0},
	} {
		got := h.accept(route, "owner", strings.ToLower(deviceSensorSoil), step.body)
		want := `{"success":true,"deveui":"` + deviceSensorSoil + `","is_reference_tree":` + strconv.Itoa(step.value) + `}`
		if got != want {
			t.Fatalf("%s = %s, want %s", step.body, got, want)
		}
		version++
		stored := h.text("SELECT is_reference_tree||' '||sync_version||' '||updated_at FROM devices WHERE deveui=?", deviceSensorSoil)
		if want := strconv.Itoa(step.value) + " " + strconv.Itoa(version) + " 2026-01-01"; stored != want {
			t.Fatalf("%s stored %q, want %q", step.body, stored, want)
		}
		h.flagEvent(deviceSensorSoil, "is_reference_tree", step.value, version)
	}

	w := h.send(http.MethodOptions, "", "/api/devices/"+deviceSensorSoil+"/reference-tree", "", "")
	if w.Code != 204 || w.Body.Len() != 0 || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Methods") != "GET,PUT,POST,DELETE,OPTIONS" ||
		w.Header().Get("Access-Control-Allow-Headers") != "Authorization,Content-Type" {
		t.Fatalf("preflight = %d %q %v", w.Code, w.Body, w.Header())
	}
}

var (
	deviceSensorConfig = deviceSensorRoute{method: http.MethodPut, suffix: "dendro-config"}
	deviceSensorReset  = deviceSensorRoute{method: http.MethodPost, suffix: "dendro-baseline/reset"}
)

// calibration is the stored calibration and baseline of the soil device.
func (h deviceSensorHarness) calibration() string {
	h.t.Helper()
	return h.text(`SELECT quote(dendro_force_legacy)||','||quote(dendro_stroke_mm)||','||
		quote(dendro_ratio_at_retracted)||','||quote(dendro_ratio_at_extended)||','||quote(dendro_ratio_zero)||','||
		quote(dendro_ratio_span)||','||quote(dendro_invert_direction)||' '||quote(dendro_baseline_position_mm)||','||
		quote(dendro_baseline_mode_used)||','||quote(dendro_baseline_calibration_signature)||','||
		quote(dendro_baseline_pending) FROM devices WHERE deveui=?`, deviceSensorSoil)
}

func (h deviceSensorHarness) setBaseline() {
	h.t.Helper()
	h.exec(`UPDATE devices SET dendro_baseline_position_mm=4.5, dendro_baseline_mode_used='ratio',
		dendro_baseline_calibration_signature='synthetic', dendro_baseline_pending=0, updated_at='2026-01-01'
		WHERE deveui=?`, deviceSensorSoil)
}

// unsynced asserts that a dendrometer write left the sync state alone: no
// version bump and no sync_outbox row.
func (h deviceSensorHarness) unsynced() {
	h.t.Helper()
	got := h.text(`SELECT sync_version||' '||(SELECT count(*) FROM sync_outbox) FROM devices WHERE deveui=?`, deviceSensorSoil)
	if got != "1 0" {
		h.t.Fatalf("sync_version and outbox = %q, want %q", got, "1 0")
	}
}

func TestDeviceSensorDendroConfigWrite(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newDeviceSensorHarness(t, scoped)
		const kept = " 4.5,'ratio','synthetic',0"
		const cleared = " NULL,NULL,NULL,1"
		for _, step := range []struct{ body, response, stored string }{
			{`{"dendro_force_legacy":true,"dendro_stroke_mm":"12.5","dendro_ratio_at_retracted":0.25,"dendro_ratio_at_extended":0.75}`,
				`1,"dendro_stroke_mm":12.5,"dendro_ratio_at_retracted":0.25,"dendro_ratio_at_extended":0.75,"dendro_ratio_zero":0.25,"dendro_ratio_span":0.75`,
				"1,12.5,0.25,0.75,0.25,0.75,0" + cleared},
			// The same values again keep the baseline.
			{`{"dendroForceLegacy":"1","dendroStrokeMm":12.5,"dendroRatioAtRetracted":0.25,"dendroRatioAtExtended":0.75}`,
				`1,"dendro_stroke_mm":12.5,"dendro_ratio_at_retracted":0.25,"dendro_ratio_at_extended":0.75,"dendro_ratio_zero":0.25,"dendro_ratio_span":0.75`,
				"1,12.5,0.25,0.75,0.25,0.75,0" + kept},
			// The snake_case key wins even when it is null.
			{`{"dendro_stroke_mm":null,"dendroStrokeMm":3}`,
				`1,"dendro_stroke_mm":null,"dendro_ratio_at_retracted":0.25,"dendro_ratio_at_extended":0.75,"dendro_ratio_zero":0.25,"dendro_ratio_span":0.75`,
				"1,NULL,0.25,0.75,0.25,0.75,0" + cleared},
			// An inverted legacy pair is swapped into the new columns.
			{`{"dendro_ratio_zero":0.875,"dendro_ratio_span":0.125,"dendro_invert_direction":1,"dendro_force_legacy":""}`,
				`null,"dendro_stroke_mm":null,"dendro_ratio_at_retracted":0.125,"dendro_ratio_at_extended":0.875,"dendro_ratio_zero":0.125,"dendro_ratio_span":0.875`,
				"NULL,NULL,0.125,0.875,0.125,0.875,0" + cleared},
			// One of the legacy pair stores NULL for the other endpoint.
			{`{"dendroRatioZero":0.5}`,
				`null,"dendro_stroke_mm":null,"dendro_ratio_at_retracted":0.5,"dendro_ratio_at_extended":null,"dendro_ratio_zero":0.5,"dendro_ratio_span":null`,
				"NULL,NULL,0.5,NULL,0.5,NULL,0" + cleared},
		} {
			h.setBaseline()
			got := h.accept(deviceSensorConfig, "owner", deviceSensorSoil, step.body)
			want := `{"deveui":"` + deviceSensorSoil + `","dendro_force_legacy":` + step.response + `,"dendro_invert_direction":0}`
			if got != want {
				t.Fatalf("scoped=%s %s:\n %s\n %s", scoped, step.body, got, want)
			}
			if got := h.calibration(); got != step.stored {
				t.Fatalf("scoped=%s %s stored %q, want %q", scoped, step.body, got, step.stored)
			}
			if h.text("SELECT updated_at FROM devices WHERE deveui=?", deviceSensorSoil) == "2026-01-01" {
				t.Fatalf("scoped=%s %s left updated_at", scoped, step.body)
			}
			h.unsynced()
		}

		// The legacy direction alone writes nothing and reads the row back.
		h.setBaseline()
		before := h.snapshot()
		got := h.accept(deviceSensorConfig, "owner", deviceSensorSoil, `{"dendro_invert_direction":true}`)
		want := `{"deveui":"` + deviceSensorSoil + `","dendro_force_legacy":null,"dendro_stroke_mm":null,` +
			`"dendro_ratio_at_retracted":0.5,"dendro_ratio_at_extended":null,"dendro_ratio_zero":0.5,` +
			`"dendro_ratio_span":null,"dendro_invert_direction":0}`
		if got != want || h.snapshot() != before {
			t.Fatalf("scoped=%s direction alone = %s", scoped, got)
		}
	}
}

func TestDeviceSensorDendroConfigValidation(t *testing.T) {
	h := newDeviceSensorHarness(t, "0")
	thrown := func(text string) string {
		return `{"error":"device-api failed","message":"` + text + `"}`
	}
	const flagRule = " must be true, false, 1, 0, or null"
	const finiteRule = " must be a finite number or null"
	for _, test := range []struct {
		body   string
		status int
		want   string
	}{
		{`{}`, 400, `{"message":"No dendrometer config fields supplied"}`},
		{`{"stroke":1}`, 400, `{"message":"No dendrometer config fields supplied"}`},
		{`{"dendro_ratio_at_retracted":0.5,"dendro_ratio_at_extended":"0.5"}`, 400, `{"message":"Retracted and extended ratios must differ"}`},
		{`{"dendro_ratio_zero":1,"dendro_ratio_span":1}`, 400, `{"message":"Retracted and extended ratios must differ"}`},
		// A thrown refusal carries no status into device-api-catch.
		{`{"dendro_force_legacy":"yes","dendro_stroke_mm":-1}`, 500, thrown("Error: dendro_force_legacy" + flagRule)},
		{`{"dendro_invert_direction":2}`, 500, thrown("Error: dendro_invert_direction" + flagRule)},
		{`{"dendro_stroke_mm":0}`, 500, thrown("Error: dendro_stroke_mm must be greater than 0")},
		{`{"dendro_stroke_mm":"x"}`, 500, thrown("Error: dendro_stroke_mm" + finiteRule)},
		{`{"dendroStrokeMm":1e999}`, 500, thrown("Error: dendro_stroke_mm" + finiteRule)},
		{`{"dendro_ratio_at_retracted":{}}`, 500, thrown("Error: dendro_ratio_at_retracted" + finiteRule)},
		{`{"dendro_ratio_at_extended":"Infinity"}`, 500, thrown("Error: dendro_ratio_at_extended" + finiteRule)},
		{`{"dendro_ratio_zero":"a"}`, 500, thrown("Error: dendro_ratio_zero" + finiteRule)},
		{`{"dendro_ratio_span":[1,2]}`, 500, thrown("Error: dendro_ratio_span" + finiteRule)},
		{`{"dendro_stroke_mm":{"toString":1}}`, 500, thrown("TypeError: Cannot convert object to primitive value")},
	} {
		h.refuse(deviceSensorConfig, "owner", deviceSensorSoil, test.body, test.status, test.want)
	}
}

func TestDeviceSensorBaselineReset(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newDeviceSensorHarness(t, scoped)
		h.exec(`UPDATE devices SET dendro_stroke_mm=12.5, dendro_ratio_at_retracted=0.25 WHERE deveui=?`, deviceSensorSoil)
		h.setBaseline()
		for range 2 {
			got := h.accept(deviceSensorReset, "owner", deviceSensorSoil, `{"ignored":true}`)
			want := `{"deveui":"` + deviceSensorSoil + `","dendro_baseline_position_mm":null,"dendro_baseline_mode_used":null,` +
				`"dendro_baseline_calibration_signature":null,"reset":true}`
			if got != want {
				t.Fatalf("scoped=%s: %s", scoped, got)
			}
			if got, want := h.calibration(), "0,12.5,0.25,NULL,NULL,NULL,0 NULL,NULL,NULL,1"; got != want {
				t.Fatalf("scoped=%s stored %q, want %q", scoped, got, want)
			}
		}
		if h.text("SELECT updated_at FROM devices WHERE deveui=?", deviceSensorSoil) == "2026-01-01" {
			t.Fatalf("scoped=%s left updated_at", scoped)
		}
		h.unsynced()
	}
}

// A failure behind the write leaves no part of it, and the connection is
// usable afterwards.
func TestDeviceSensorRollback(t *testing.T) {
	const failure = "SQLITE_CONSTRAINT: synthetic failure"
	for _, route := range deviceSensorWrites {
		t.Run(route.name(), func(t *testing.T) {
			h := newDeviceSensorHarness(t, "0")
			h.setBaseline()
			want := `{"error":"device-api failed","message":"Error: ` + failure + `"}`
			switch {
			case route.suffix == "reference-tree":
				want = `{"error":"` + failure + `"}`
			case route.ownerOnly():
				want = `{"message":"` + failure + `"}`
			}
			h.exec(`CREATE TRIGGER ds_fail AFTER UPDATE ON devices BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
			h.refuse(route, "owner", deviceSensorSoil, route.body, 500, want)
			h.exec("DROP TRIGGER ds_fail")
			h.accept(route, "owner", deviceSensorSoil, route.body)
		})
	}
}
