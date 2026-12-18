package main

import (
	"encoding/json"
	"testing"
)

// Removing a station changes the rain candidates only if the membership
// replacement commits. Fail the last step, after the old link was deleted.
func TestZoneAssignmentRainSelection(t *testing.T) {
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	b := newHistoryWorkspacesBackend(t, "0",
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui,timezone)
		VALUES(1,'Orchard',1,'11111111-1111-4111-8111-111111111111','0016C001F1000001','UTC')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,gateway_device_eui,created_at,updated_at)
		VALUES('A840410000000001','Station','SENSECAP_S2120',1,'0016C001F1000001','2026-01-01','2026-01-01')`,
		`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES('cloud',1,'0016C001F1000001','2026-01-01')
		ON CONFLICT(peer_node) DO UPDATE SET linked=1,gateway_device_eui=excluded.gateway_device_eui`)
	token := historySessionToken(t, 1, "farmer")
	const (
		assign     = "/api/devices/A840410000000001/zone-assignments"
		rain       = "/api/irrigation-zones/1/rain-source"
		choose     = `{"deveui":"A840410000000001"}`
		clearZones = `{"zone_ids":[]}`
	)
	request := func(path, body string, status int) string {
		t.Helper()
		method := "PUT"
		if body == "" {
			method = "GET"
		}
		w := historyPreferenceRequest(b, method, path, token, "application/json", body)
		if w.Code != status {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), status)
		}
		return w.Body.String()
	}
	check := func(version int, state, basis, station, zones string) {
		t.Helper()
		var view struct {
			State    string
			Basis    string
			Selected string `json:"selected_deveui"`
		}
		if err := json.Unmarshal([]byte(request(rain, "", 200)), &view); err != nil {
			t.Fatal(err)
		}
		if view.State != state || view.Basis != basis || view.Selected != station {
			t.Fatalf("assignment version %d: unexpected rain source %+v", version, view)
		}
		var count, current int
		var payload string
		err := b.db.QueryRowContext(t.Context(), `SELECT count(*) OVER (), sync_version, json_extract(payload_json,'$.zone_uuids')
			FROM sync_outbox WHERE op='WEATHER_STATION_ZONES_REPLACED' AND aggregate_key='A840410000000001' ORDER BY sync_version DESC LIMIT 1`).Scan(&count, &current, &payload)
		if err != nil || count != version || current != version || payload != zones {
			t.Fatalf("outbox count=%d version=%d zones=%s err=%v", count, current, payload, err)
		}
	}

	request(rain, choose, 400)
	request(assign, `{"zone_ids":[1]}`, 200)
	request(rain, choose, 200)
	const one = `["11111111-1111-4111-8111-111111111111"]`
	check(1, "selected", "explicit", "A840410000000001", one)
	b.historyExec(t, `CREATE TRIGGER refuse_station_event BEFORE INSERT ON sync_outbox
		WHEN NEW.op='WEATHER_STATION_ZONES_REPLACED' BEGIN SELECT RAISE(ABORT,'station event refused'); END`)
	request(assign, clearZones, 500)
	check(1, "selected", "explicit", "A840410000000001", one)
	b.historyExec(t, "DROP TRIGGER refuse_station_event")
	request(assign, clearZones, 200)
	request(rain, choose, 400)
	check(2, "none", "", "", "[]")
}
