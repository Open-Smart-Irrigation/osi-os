package main

import (
	"encoding/json"
	"testing"
)

// A flow meter alone does not qualify a device as a rain source. The zone
// view and the device event stream must reflect the same committed flags.
func TestDeviceSensorRainSelection(t *testing.T) {
	h := newZoneSettingsHarness(t, "0")
	const device = "/api/devices/" + zoneSettingsSoil + "/"
	const source = "/api/irrigation-zones/1/rain-source"
	const choose = `{"deveui":"` + zoneSettingsSoil + `"}`
	put := func(path, body string, status int) {
		t.Helper()
		w := h.request("PUT", "owner", path, body)
		if w.Code != status {
			t.Fatalf("PUT %s: got %d %s, want %d", path, w.Code, w.Body, status)
		}
	}
	check := func(selected, events string) {
		t.Helper()
		w := h.request("GET", "owner", source, "")
		var view struct {
			Selected string `json:"selected_deveui"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Selected != selected {
			t.Fatalf("rain source: got %d %s, want selection %q", w.Code, w.Body, selected)
		}
		got := h.text(`SELECT group_concat(sync_version||':'||json_extract(payload_json,'$.rain_gauge_enabled')||
            '/'||json_extract(payload_json,'$.flow_meter_enabled'), ',')
            FROM (SELECT sync_version,payload_json FROM sync_outbox
            WHERE op='DEVICE_FLAGS_UPDATED' AND aggregate_key=? ORDER BY sync_version)`, zoneSettingsSoil)
		if got != events {
			t.Fatalf("device events (version:rain/flow) = %q, want %q", got, events)
		}
	}

	put(device+"flow-meter", `{"enabled":true}`, 200)
	put(source, choose, 400)
	check("", "2:0/1")
	put(device+"rain-gauge", `{"enabled":true}`, 200)
	put(source, choose, 200)
	check(zoneSettingsSoil, "2:0/1,3:1/1")
	h.exec(`CREATE TRIGGER refuse_flag BEFORE INSERT ON sync_outbox
        WHEN NEW.op='DEVICE_FLAGS_UPDATED' BEGIN SELECT RAISE(ABORT,'flag refused'); END`)
	put(device+"rain-gauge", `{"enabled":false}`, 500)
	check(zoneSettingsSoil, "2:0/1,3:1/1")
	h.exec("DROP TRIGGER refuse_flag")
	put(device+"rain-gauge", `{"enabled":false}`, 200)
	put(source, choose, 400)
	check("", "2:0/1,3:1/1,4:0/1")
}

// Use the HTTP writes in place of direct fixture edits. A manual reset
// starts a new stem baseline while the next sample retains its delta.
func TestDeviceSensorBaselineReadback(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h := newLSN50DendroHarness(t)
	token := historySessionToken(t, 1, "owner")
	write := func(method, suffix, body string) {
		t.Helper()
		w := historyPreferenceRequest(h.b, method, "/api/devices/"+lsn50EUI+"/"+suffix, token, "application/json", body)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, suffix, w.Code, w.Body)
		}
	}
	write("PUT", "dendro-config", `{"dendroStrokeMm":10,"dendroRatioAtRetracted":0.2,"dendroRatioAtExtended":0.8}`)
	h.read("10:00", 3, 1000, 2000)
	h.rows(lsn50DendroBaseline, `[{"mm":5,"mode":"ratio_mod3","sig":"10|0.2|0.8","pending":0}]`)
	write("POST", "dendro-baseline/reset", "{}")
	h.rows(lsn50DendroBaseline, `[{"mm":null,"mode":null,"sig":null,"pending":1}]`)
	h.read("10:10", 3, 1120, 2000)
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":0}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":6,"mode":"ratio_mod3","sig":"10|0.2|0.8","pending":0}]`)
}
