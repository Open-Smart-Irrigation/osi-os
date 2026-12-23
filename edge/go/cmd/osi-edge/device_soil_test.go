package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Soil depth and Chameleon settings over the sensor settings harness: a
// disposable copy of the seed with synthetic accounts and devices, linked so a
// synced change writes sync_outbox. Expected statuses and bodies come from the
// flow nodes at 86d3e16c.

const (
	deviceSoilTensio = "A840410000000005" // owner's Tensiomark probe, in zone 1
	deviceSoilLooseR = "A840410000000006" // stranger's (researcher), in no zone
	deviceSoilLooseV = "A840410000000007" // viewer's, in no zone
	deviceSoilAbort  = "SQLITE_CONSTRAINT: synthetic failure"
)

var (
	deviceSoilDepths  = deviceSensorRoute{http.MethodPut, "soil-moisture-depths", `{"soilMoistureProbeDepths":{"swt_1":20}}`}
	deviceSoilEnabled = deviceSensorRoute{http.MethodPut, "chameleon", `{"enabled":true}`}
	deviceSoilProbes  = deviceSensorRoute{http.MethodPut, "chameleon/depth", `{"chameleonSwt1DepthCm":15}`}
	deviceSoilWrites  = []deviceSensorRoute{deviceSoilDepths, deviceSoilEnabled, deviceSoilProbes}
)

// deviceSoilLayout is a canonical Tensiomark layout with the two depths as JSON.
func deviceSoilLayout(first, second string) string {
	sensor := func(address, channel, depth string) string {
		return `{"address":"` + address + `","channel":` + channel + `,"identity":"` + address +
			`11TENSIOMARK_2Vh_10A0000` + channel + `","depth_cm":` + depth + `,"calibration_range":"unverified"}`
	}
	return `{"version":1,"kind":"tensiomark","source_unit":"pF","field_order":"temperature_pf",` +
		`"qualification":"bench_observed","sensors":[` + sensor("1", "1", first) + `,` + sensor("2", "2", second) + `]}`
}

func newDeviceSoilHarness(t *testing.T, scoped string) deviceSensorHarness {
	t.Helper()
	h := newDeviceSensorHarness(t, scoped)
	h.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at,
		sdi12_probe_profile,sdi12_probe_status,sdi12_channel_layout_json) VALUES
		(?,'Sensor','DRAGINO_SDI12',1,1,'2026-01-01','2026-01-01','TENSIOMARK','manual',?)`,
		deviceSoilTensio, deviceSoilLayout("null", "30"))
	h.exec(`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES
		(?,'Sensor','KIWI_SENSOR',4,'2026-01-01','2026-01-01'),
		(?,'Sensor','KIWI_SENSOR',3,'2026-01-01','2026-01-01')`, deviceSoilLooseR, deviceSoilLooseV)
	h.exec("DELETE FROM sync_outbox")
	return h
}

// deviceSoilSnapshot is everything the three routes may change.
func (h deviceSensorHarness) deviceSoilSnapshot() string {
	h.t.Helper()
	return h.text(`SELECT (SELECT group_concat(quote(deveui)||quote(soil_moisture_probe_depths_json)||
		quote(soil_moisture_probe_depths_configured)||quote(sdi12_channel_layout_json)||quote(chameleon_enabled)||
		quote(chameleon_swt1_depth_cm)||quote(chameleon_swt2_depth_cm)||quote(chameleon_swt3_depth_cm)||
		quote(sync_version)||quote(updated_at),';') FROM (SELECT * FROM devices ORDER BY deveui))
		||'|'||(SELECT count(*) FROM sync_outbox)`)
}

func (h deviceSensorHarness) deviceSoilRefuse(route deviceSensorRoute, user, eui, body string, status int, want string) {
	h.t.Helper()
	before := h.deviceSoilSnapshot()
	h.expect(h.call(route, user, eui, body), status, want)
	if after := h.deviceSoilSnapshot(); after != before {
		h.t.Fatalf("%s/%s %s as %q wrote:\n %s\n %s", eui, route.suffix, body, user, before, after)
	}
}

// deviceSoilEvent asserts the only sync_outbox row, with the payload member at
// path as SQL spells it, and removes it.
func (h deviceSensorHarness) deviceSoilEvent(eui, path, value string, version int) {
	h.t.Helper()
	got := h.text(`SELECT count(*)||' '||COALESCE(group_concat(op||' '||aggregate_key||' '||sync_version||' '||
		quote(json_extract(payload_json,?))),'') FROM sync_outbox`, path)
	if want := "1 DEVICE_FLAGS_UPDATED " + eui + " " + strconv.Itoa(version) + " " + value; got != want {
		h.t.Fatalf("sync_outbox %s = %q, want %q", path, got, want)
	}
	h.exec("DELETE FROM sync_outbox")
}

// deviceSoilReadback asserts one member of the device as GET /api/devices
// answers it.
func (h deviceSensorHarness) deviceSoilReadback(user, eui, key, want string) {
	h.t.Helper()
	w := h.send(http.MethodGet, h.bearer(user), "/api/devices", "", "")
	list, err := jsvalue.Parse(w.Body.Bytes())
	if w.Code != 200 || err != nil {
		h.t.Fatalf("GET /api/devices: %d %s %v", w.Code, w.Body, err)
	}
	for _, device := range list.List {
		if !sdi12Is(device.Get("deveui"), eui) {
			continue
		}
		got, err := jsvalue.Stringify(device.Get(key))
		if err != nil || string(got) != want {
			h.t.Fatalf("readback %s.%s = %s (%v), want %s", eui, key, got, err, want)
		}
		return
	}
	h.t.Fatalf("GET /api/devices has no %s: %s", eui, w.Body)
}

// deviceSoilBody is the soil depth route's 200 for a device in zone 1.
func deviceSoilBody(eui, typeID string, version int, depths string) string {
	return `{"deveui":"` + eui + `","name":"Sensor","type_id":"` + typeID + `","irrigation_zone_id":1,` +
		`"irrigation_zone_uuid":"ds-zone-1","gateway_device_eui":"0016C001F1000001","sync_version":` +
		strconv.Itoa(version) + `,"deleted_at":null,"soil_moisture_probe_depths_json":` + depths +
		`,"soil_moisture_probe_depths_configured":1`
}

var deviceSoilModes = []struct{ name, scoped, writer string }{{"legacy", "0", "owner"}, {"scoped", "1", "granted"}}

func TestDeviceSoilDepthWrite(t *testing.T) {
	for _, mode := range deviceSoilModes {
		t.Run(mode.name, func(t *testing.T) {
			h := newDeviceSoilHarness(t, mode.scoped)
			for i, step := range []struct{ body, depths string }{
				// Keys are trimmed and lower-cased; empty and zero depths drop.
				{`{"soilMoistureProbeDepths":{" SWT_1 ":"20","swt_2":0,"swt_3":null,"x":"","__proto__":5}}`, `{"swt_1":20}`},
				// The later duplicate wins, and index keys come first.
				{`{"soilMoistureProbeDepths":{"b":1,"B ":2,"7":true}}`, `{"7":1,"b":2}`},
				// Anything but an object clears the map and still counts as configured.
				{`{"soilMoistureProbeDepths":[1]}`, `{}`},
			} {
				w := h.call(deviceSoilDepths, mode.writer, deviceSensorSoil, step.body)
				version := i + 2
				h.expect(w, 200, deviceSoilBody(deviceSensorSoil, "DRAGINO_LSN50", version, step.depths)+`}`)
				stored := h.text(`SELECT soil_moisture_probe_depths_json||' '||soil_moisture_probe_depths_configured||' '||
					sync_version||' '||(updated_at<>'2026-01-01') FROM devices WHERE deveui=?`, deviceSensorSoil)
				if want := step.depths + " 1 " + strconv.Itoa(version) + " 1"; stored != want {
					t.Fatalf("%s stored %q, want %q", step.body, stored, want)
				}
				h.deviceSoilEvent(deviceSensorSoil, "$.soil_moisture_probe_depths_configured", "1", version)
				h.deviceSoilReadback("owner", deviceSensorSoil, "soil_moisture_probe_depths_json", step.depths)
				h.deviceSoilReadback("owner", deviceSensorSoil, "soil_moisture_probe_depths_configured", "1")
			}
		})
	}
}

func TestDeviceSoilTensiomarkWrite(t *testing.T) {
	for _, mode := range deviceSoilModes {
		t.Run(mode.name, func(t *testing.T) {
			h := newDeviceSoilHarness(t, mode.scoped)
			const depths = `{"swt_1":10,"soil_temp_1":10}`
			layout := deviceSoilLayout("10", "null")
			w := h.call(deviceSoilDepths, mode.writer, deviceSoilTensio, `{"soilMoistureProbeDepths":`+depths+`}`)
			h.expect(w, 200, deviceSoilBody(deviceSoilTensio, "DRAGINO_SDI12", 2, depths)+
				`,"sdi12_channel_layout_json":`+layout+`}`)
			stored := h.text(`SELECT sdi12_channel_layout_json||' '||soil_moisture_probe_depths_json||' '||
				soil_moisture_probe_depths_configured||' '||sync_version||' '||sdi12_probe_profile||' '||sdi12_probe_status
				FROM devices WHERE deveui=?`, deviceSoilTensio)
			if want := layout + " " + depths + " 1 2 TENSIOMARK manual"; stored != want {
				t.Fatalf("stored %q, want %q", stored, want)
			}
			h.deviceSoilEvent(deviceSoilTensio, "$.soil_moisture_probe_depths_json.swt_1", "10", 2)
			h.deviceSoilReadback("owner", deviceSoilTensio, "soil_moisture_probe_depths_json", depths)
		})
	}
}

func TestDeviceSoilTensiomarkRefusals(t *testing.T) {
	h := newDeviceSoilHarness(t, "0")
	problem := func(code string) string {
		return `{"message":"tensiomark_configuration_error","code":"` + code + `"}`
	}
	refuse := func(body string, status int, want string) {
		t.Helper()
		h.deviceSoilRefuse(deviceSoilDepths, "owner", deviceSoilTensio, body, status, want)
	}
	for _, depths := range []string{
		`{"swt_1":10}`,
		`{"swt_1":10,"soil_temp_1":11}`,
		`{"swt_1":"10","soil_temp_1":"10"}`,
		`{"SWT_1":10,"SOIL_TEMP_1":10}`,
		`{"swt_1":null,"soil_temp_1":null}`,
		`{"swt_3":10,"soil_temp_3":10}`,
	} {
		refuse(`{"soilMoistureProbeDepths":`+depths+`}`, 400, problem("invalid_values"))
	}
	refuse(`{}`, 400, `{"message":"Soil depths must be an object","code":null}`)
	// The node's own depth rule runs before the helper's.
	refuse(`{"soilMoistureProbeDepths":{"swt_1":-1}}`, 400, `{"message":"Depths must be 0 or whole centimeters between 1 and 1000"}`)

	const body = `{"soilMoistureProbeDepths":{"swt_2":40,"soil_temp_2":40}}`
	for _, status := range []string{"queueing", "queued"} {
		h.exec(`INSERT OR REPLACE INTO sdi12_recipe_deployments(deveui,status,updated_at) VALUES(?,?,'2026-01-01')`,
			deviceSoilTensio, status)
		refuse(body, 409, problem("deployment_in_progress"))
	}
	h.exec("DELETE FROM sdi12_recipe_deployments")

	// A Tensiomark layout under another profile, and a broken layout.
	h.exec("UPDATE devices SET sdi12_probe_profile='OTHER' WHERE deveui=?", deviceSoilTensio)
	h.exec("DELETE FROM sync_outbox")
	refuse(body, 400, problem("unsupported_device_type"))
	h.exec("UPDATE devices SET sdi12_probe_profile='TENSIOMARK', sdi12_channel_layout_json='{}' WHERE deveui=?", deviceSoilTensio)
	h.exec("DELETE FROM sync_outbox")
	refuse(body, 400, problem("unsupported_device_type"))
}

func TestDeviceSoilDepthValidation(t *testing.T) {
	h := newDeviceSoilHarness(t, "0")
	const rule = `{"message":"Depths must be 0 or whole centimeters between 1 and 1000"}`
	for _, depth := range []string{`-1`, `1.5`, `1001`, `"x"`, `1e999`, `{}`, `[1,2]`} {
		h.deviceSoilRefuse(deviceSoilDepths, "owner", deviceSensorSoil,
			`{"soilMoistureProbeDepths":{"swt_1":10,"swt_2":`+depth+`}}`, 400, rule)
	}
	h.deviceSoilRefuse(deviceSoilDepths, "owner", deviceSensorSoil, `{"soilMoistureProbeDepths":{"swt_1":{"toString":1}}}`,
		500, `{"error":"device-api failed","message":"TypeError: Cannot convert object to primitive value"}`)
	h.deviceSoilRefuse(deviceSoilDepths, "owner", deviceSensorGone, deviceSoilDepths.body, 404, `{"message":"Device not found"}`)
}

func TestDeviceSoilChameleonWrite(t *testing.T) {
	for _, mode := range deviceSoilModes {
		t.Run(mode.name, func(t *testing.T) {
			h := newDeviceSoilHarness(t, mode.scoped)
			for i, step := range []struct {
				contentType, body string
				value             int
			}{
				{"application/json", `{"enabled":true}`, 1},
				{"application/json", `{"enabled":"0"}`, 0},
				{"application/json", `{"enabled":" TRUE "}`, 1},
				{"application/json", `{"enabled":false}`, 0},
				{"application/json", `{"enabled":1}`, 1},
				{"text/plain", `{"enabled":"false"}`, 0},
			} {
				w := h.send(http.MethodPut, h.bearer("owner"), "/api/devices/"+strings.ToLower(deviceSensorSoil)+"/chameleon",
					step.contentType, step.body)
				version, value := i+2, strconv.Itoa(step.value)
				h.expect(w, 200, `{"deveui":"`+deviceSensorSoil+`","chameleon_enabled":`+value+`}`)
				stored := h.text(`SELECT chameleon_enabled||' '||sync_version||' '||(updated_at<>'2026-01-01')
					FROM devices WHERE deveui=?`, deviceSensorSoil)
				if want := value + " " + strconv.Itoa(version) + " 1"; stored != want {
					t.Fatalf("%s stored %q, want %q", step.body, stored, want)
				}
				h.deviceSoilEvent(deviceSensorSoil, "$.chameleon_enabled", value, version)
				h.deviceSoilReadback("owner", deviceSensorSoil, "chameleon_enabled", value)
			}
		})
	}
}

func TestDeviceSoilChameleonValidation(t *testing.T) {
	h := newDeviceSoilHarness(t, "0")
	const rule = `{"message":"enabled must be a boolean, 1, 0, 'true', 'false', '1', or '0'"}`
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":2}`, `{"enabled":"yes"}`, `{"enabled":[1]}`} {
		h.deviceSoilRefuse(deviceSoilEnabled, "owner", deviceSensorSoil, body, 400, rule)
	}
	const missing = `{"message":"Device not found"}`
	h.deviceSoilRefuse(deviceSoilEnabled, "owner", deviceSensorStation, deviceSoilEnabled.body, 404, missing)
	h.deviceSoilRefuse(deviceSoilEnabled, "owner", deviceSensorGone, deviceSoilEnabled.body, 404, missing)
}

func TestDeviceSoilChameleonDepthWrite(t *testing.T) {
	for _, mode := range deviceSoilModes {
		t.Run(mode.name, func(t *testing.T) {
			h := newDeviceSoilHarness(t, mode.scoped)
			for i, step := range []struct{ body, stored, event string }{
				{`{"chameleonSwt1DepthCm":12.346,"chameleonSwt2DepthCm":" 30 ","chameleonSwt3DepthCm":1000}`, "12.35,30.0,1000.0", "12.35"},
				// Only the members sent are written; null clears one.
				{`{"chameleonSwt1DepthCm":null}`, "NULL,30.0,1000.0", "NULL"},
			} {
				w := h.call(deviceSoilProbes, "owner", deviceSensorSoil, step.body)
				h.expect(w, 200, `{"ok":true}`)
				version := i + 2
				stored := h.text(`SELECT quote(chameleon_swt1_depth_cm)||','||quote(chameleon_swt2_depth_cm)||','||
					quote(chameleon_swt3_depth_cm)||' '||sync_version||' '||(updated_at<>'2026-01-01')
					FROM devices WHERE deveui=?`, deviceSensorSoil)
				if want := step.stored + " " + strconv.Itoa(version) + " 1"; stored != want {
					t.Fatalf("%s stored %q, want %q", step.body, stored, want)
				}
				h.deviceSoilEvent(deviceSensorSoil, "$.chameleon_swt1_depth_cm", step.event, version)
			}
			h.deviceSoilReadback("owner", deviceSensorSoil, "chameleon_swt1_depth_cm", "null")
			h.deviceSoilReadback("owner", deviceSensorSoil, "chameleon_swt2_depth_cm", "30")
			h.deviceSoilReadback("owner", deviceSensorSoil, "chameleon_swt3_depth_cm", "1000")
		})
	}
}

func TestDeviceSoilChameleonDepthValidation(t *testing.T) {
	h := newDeviceSoilHarness(t, "0")
	const finite = " must be a finite number or null"
	const span = " must be greater than 0 and no more than 1000 cm, or null"
	for _, test := range []struct{ body, want string }{
		{`{}`, "No depth fields supplied"},
		{`{"depth":1}`, "No depth fields supplied"},
		{`{"chameleonSwt1DepthCm":""}`, "SWT1 depth" + finite},
		{`{"chameleonSwt1DepthCm":true}`, "SWT1 depth" + finite},
		{`{"chameleonSwt2DepthCm":"x"}`, "SWT2 depth" + finite},
		{`{"chameleonSwt2DepthCm":1e999}`, "SWT2 depth" + finite},
		{`{"chameleonSwt3DepthCm":0}`, "SWT3 depth" + span},
		{`{"chameleonSwt1DepthCm":10,"chameleonSwt3DepthCm":1000.001}`, "SWT3 depth" + span},
	} {
		h.deviceSoilRefuse(deviceSoilProbes, "owner", deviceSensorSoil, test.body, 400, `{"error":"`+test.want+`"}`)
	}
	h.deviceSoilRefuse(deviceSoilProbes, "owner", deviceSensorGone, deviceSoilProbes.body, 404, `{"error":"Device not found"}`)
	// Neither response node of this route adds headers.
	w := h.call(deviceSoilProbes, "owner", deviceSensorSoil, `{}`)
	if got := w.Header().Get("Access-Control-Allow-Methods"); got != "" {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
}

func TestDeviceSoilAuthorization(t *testing.T) {
	const unknown = "A8404100000000FF"
	const notFound = `{"message":"Device not found"}`
	for _, route := range deviceSoilWrites {
		missing, invalid, absent := `{"error":"Unauthorized","message":"Unauthorized"}`,
			`{"error":"Unauthorized","message":"Invalid token"}`, notFound
		switch route.suffix {
		case deviceSoilEnabled.suffix:
			missing, invalid = `{"message":"Unauthorized"}`, `{"message":"Invalid token"}`
		case deviceSoilProbes.suffix:
			missing, invalid, absent = `{"error":"Unauthorized"}`, `{"error":"Invalid token"}`, `{"error":"Device not found"}`
		}
		t.Run("legacy "+route.name(), func(t *testing.T) {
			h := newDeviceSoilHarness(t, "0")
			h.deviceSoilRefuse(route, "", deviceSensorSoil, route.body, 401, missing)
			h.deviceSoilRefuse(route, "forged", deviceSensorSoil, route.body, 401, invalid)
			h.deviceSoilRefuse(route, "disabled", deviceSensorSoil, route.body, 401, unauthorizedResponse)
			for _, user := range []string{"granted", "viewer", "stranger"} {
				h.deviceSoilRefuse(route, user, deviceSensorSoil, route.body, 404, absent)
			}
			h.deviceSoilRefuse(route, "owner", unknown, route.body, 404, absent)
			h.accept(route, "owner", deviceSensorSoil, route.body)
			h.accept(route, "owner", deviceSensorLoose, route.body)
		})
		t.Run("scoped "+route.name(), func(t *testing.T) {
			h := newDeviceSoilHarness(t, "1")
			h.deviceSoilRefuse(route, "", deviceSensorSoil, route.body, 401, `{"message":"Unauthorized"}`)
			h.deviceSoilRefuse(route, "forged", deviceSensorSoil, route.body, 401, `{"message":"Invalid token"}`)
			h.deviceSoilRefuse(route, "disabled", deviceSensorSoil, route.body, 401, unauthorizedResponse)
			h.deviceSoilRefuse(route, "viewer", deviceSensorSoil, route.body, 403, `{"message":"Forbidden"}`)
			h.deviceSoilRefuse(route, "stranger", deviceSensorSoil, route.body, 404, notFound)
			h.deviceSoilRefuse(route, "granted", deviceSensorLoose, route.body, 404, notFound)
			h.deviceSoilRefuse(route, "owner", deviceSensorGone, route.body, 404, notFound)
			h.deviceSoilRefuse(route, "owner", unknown, route.body, 404, notFound)
			if route.suffix == deviceSoilDepths.suffix {
				h.accept(route, "granted", deviceSensorSoil, route.body)
				// The owner, here an admin, keeps a soil sensor in no zone.
				h.accept(route, "owner", deviceSensorLoose, route.body)
			} else {
				// The Chameleon nodes still filter by owner behind the guard.
				h.deviceSoilRefuse(route, "granted", deviceSensorSoil, route.body, 404, absent)
				h.deviceSoilRefuse(route, "owner", deviceSensorLoose, route.body, 404, notFound)
			}
			h.accept(route, "owner", deviceSensorSoil, route.body)
		})
	}
}

// allowUnassignedOwner: a soil sensor in no zone is open to an admin and to its
// owner with a write role, on the soil depth route only.
func TestDeviceSoilUnassignedOwner(t *testing.T) {
	const notFound = `{"message":"Device not found"}`
	h := newDeviceSoilHarness(t, "1")
	h.accept(deviceSoilDepths, "stranger", deviceSoilLooseR, deviceSoilDepths.body)
	h.accept(deviceSoilDepths, "owner", deviceSoilLooseR, deviceSoilDepths.body)
	h.deviceSoilRefuse(deviceSoilDepths, "granted", deviceSoilLooseR, deviceSoilDepths.body, 404, notFound)
	h.deviceSoilRefuse(deviceSoilDepths, "stranger", deviceSoilLooseV, deviceSoilDepths.body, 404, notFound)
	h.deviceSoilRefuse(deviceSoilDepths, "viewer", deviceSoilLooseV, deviceSoilDepths.body, 403, `{"message":"Forbidden"}`)
	h.deviceSoilRefuse(deviceSoilEnabled, "stranger", deviceSoilLooseR, deviceSoilEnabled.body, 404, notFound)
	h.deviceSoilRefuse(deviceSoilProbes, "stranger", deviceSoilLooseR, deviceSoilProbes.body, 404, notFound)

	// Without scoped access the owner filter applies, to an admin too.
	legacy := newDeviceSoilHarness(t, "0")
	legacy.accept(deviceSoilDepths, "stranger", deviceSoilLooseR, deviceSoilDepths.body)
	legacy.deviceSoilRefuse(deviceSoilDepths, "owner", deviceSoilLooseR, deviceSoilDepths.body, 404, notFound)
}

// A validly signed token whose username cannot become a string: each node
// answers it in its own envelope, and the guard answers first when scoped.
func TestDeviceSoilTokenFaults(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iat":4102444800000,"userId":1,"username":{"toString":1}}`))
	mac := hmac.New(sha256.New, []byte(deviceSensorSecret))
	mac.Write([]byte(payload))
	authorization := "Bearer " + payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	const text = "Cannot convert object to primitive value"
	for _, test := range []struct {
		scoped string
		route  deviceSensorRoute
		status int
		want   string
	}{
		{"0", deviceSoilDepths, 500, `{"error":"device-api failed","message":"TypeError: ` + text + `"}`},
		{"0", deviceSoilEnabled, 500, `{"message":"` + text + `"}`},
		{"0", deviceSoilProbes, 401, `{"error":"` + text + `"}`},
		{"1", deviceSoilDepths, 500, `{"message":"` + text + `"}`},
		{"1", deviceSoilEnabled, 500, `{"message":"` + text + `"}`},
		{"1", deviceSoilProbes, 500, `{"message":"` + text + `"}`},
	} {
		h := newDeviceSoilHarness(t, test.scoped)
		before := h.deviceSoilSnapshot()
		w := h.send(test.route.method, authorization, "/api/devices/"+deviceSensorSoil+"/"+test.route.suffix,
			"application/json", test.route.body)
		h.expect(w, test.status, test.want)
		if h.deviceSoilSnapshot() != before {
			t.Fatalf("%s %s wrote", test.scoped, test.route.suffix)
		}
	}
}

func TestDeviceSoilRouteGuard(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		h := newDeviceSoilHarness(t, scoped)
		before := h.deviceSoilSnapshot()
		for _, route := range deviceSoilWrites {
			path := "/api/devices/" + deviceSensorSoil + "/" + route.suffix
			for _, target := range []string{
				path + "/",
				"/api/devices/" + deviceSensorSoil + "/" + strings.ToUpper(route.suffix),
				"/api/devices/A8404100000000%30%31/" + route.suffix,
			} {
				w := h.send(route.method, h.bearer("owner"), target, "application/json", route.body)
				h.expect(w, 404, `{"message":"Device config route not found"}`)
			}
		}
		if h.deviceSoilSnapshot() != before {
			t.Fatalf("scoped=%s: a refused path wrote", scoped)
		}
	}
}

// A failure in the outbox trigger leaves neither the row nor the event, and the
// connection is usable afterwards.
func TestDeviceSoilRollback(t *testing.T) {
	for _, test := range []struct {
		name      string
		route     deviceSensorRoute
		eui, want string
	}{
		{"soil depths", deviceSoilDepths, deviceSensorSoil,
			`{"message":"` + deviceSoilAbort + `","code":"SQLITE_CONSTRAINT"}`},
		{"tensiomark depths", deviceSensorRoute{http.MethodPut, "soil-moisture-depths",
			`{"soilMoistureProbeDepths":{"swt_1":10,"soil_temp_1":10}}`}, deviceSoilTensio,
			`{"message":"` + deviceSoilAbort + `","code":"SQLITE_CONSTRAINT"}`},
		{"chameleon", deviceSoilEnabled, deviceSensorSoil, `{"message":"` + deviceSoilAbort + `"}`},
		{"chameleon depth", deviceSoilProbes, deviceSensorSoil, `{"error":"` + deviceSoilAbort + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newDeviceSoilHarness(t, "0")
			h.exec(`CREATE TRIGGER soil_fail BEFORE INSERT ON sync_outbox BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
			h.deviceSoilRefuse(test.route, "owner", test.eui, test.route.body, 500, test.want)
			h.exec("DROP TRIGGER soil_fail")
			h.accept(test.route, "owner", test.eui, test.route.body)
		})
	}
}
