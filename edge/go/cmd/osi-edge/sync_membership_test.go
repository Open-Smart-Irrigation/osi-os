package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const (
	assignCloud    = "ASSIGN_DEVICE_TO_ZONE"
	removeCloud    = "REMOVE_DEVICE_FROM_ZONE"
	replaceCloud   = "REPLACE_WEATHER_STATION_ZONES"
	membershipRows = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES
 ('A840410000000001','Valve','STREGA_VALVE',1,1,'0016C001F1000001','2026-01-01','2026-01-01'),
 ('A840410000000002','Probe','DRAGINO_LSN50',1,1,'0016C001F1000001','2026-01-01','2026-01-01'),
 ('A840410000000003','Station','SENSECAP_S2120',1,NULL,'0016C001F1000001','2026-01-01','2026-01-01'),
 ('A840410000000004','Free','KIWI_SENSOR',1,NULL,'0016C001F1000001','2026-01-01','2026-01-01')`
)

func membershipRig(t *testing.T, policy bool) *cycleRig {
	t.Helper()
	h := refreshRig(t)
	historyRun(t, h.b, jwrZone(2, jwrZoneB, "South"), membershipRows)
	if policy {
		historyRun(t, h.b, membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	}
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	return h
}
func primaryMsg(id int, kind, eui, extra string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":%q,"payload":{"deviceEui":%q%s}}`, id, kind, eui, extra)
}
func stationMsg(id, base int, zones ...string) string {
	quoted := []string{}
	for _, s := range zones {
		quoted = append(quoted, fmt.Sprintf("%q", s))
	}
	return dispatchMsg(id, replaceCloud, fmt.Sprintf(`"device_eui":%q,"gateway_device_eui":%q,"base_sync_version":%d,"target_sync_version":%d,"effect_key":"weather_station_zones:%s:%d","weather_station_zones":{"contract_version":1,"device_eui":%q,"gateway_device_eui":%q,"zone_uuids":[%s],"sync_version":%d,"last_applied_at":null}`, membershipStation, jwrTestGateway, base, base+1, membershipStation, base, membershipStation, jwrTestGateway, strings.Join(quoted, ","), base+1))
}

func TestSyncMembershipRoundtrip(t *testing.T) {
	h := membershipRig(t, false)
	msg := primaryMsg(1, assignCloud, membershipFree, `,"zoneUuid":"`+jwrZoneA+`","syncVersion":7,"effect_key":"move"`)
	h.dispatch(msg)
	h.check("SELECT irrigation_zone_id||':'||sync_version FROM devices WHERE name='Free'", "1:7")
	h.check("SELECT device_eui||':'||originator||':'||effect_key FROM applied_commands WHERE binding_hash IS NULL AND intent_hash IS NULL", membershipFree+":edge:move")
	h.ackField(1, "result", "APPLIED")
	h.ackField(1, "appliedSyncVersion", "7")
	jwrWant(t, h.state(), "1", "lastPendingCommandCount")
	first := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox")
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		jwrWant(t, cycleBody(t, req), "["+first+"]", "acks")
		return cycleReply(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	h.dispatch(msg, msg)
	h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at IS NULL", first)
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_ASSIGNED' AND sync_version=7", "1")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 {
			t.Fatal("expected one assignment")
		}
		jwrWant(t, events[0], `"`+jwrZoneA+`"`, "payload", "zone_uuid")
		return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	h.dispatch(primaryMsg(2, removeCloud, membershipFree, `,"zone_id":1,"zone_uuid":"`+jwrZoneA+`","effect_key":"move"`))
	h.check("SELECT sync_version FROM devices WHERE name='Free' AND irrigation_zone_id IS NULL", "8")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_UNASSIGNED'", "1")
	h.check("SELECT json_type(payload_json,'$.appliedSyncVersion') FROM command_ack_outbox WHERE command_id='2'", "null")
}

func TestSyncMembershipVersionRules(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(primaryMsg(1, assignCloud, membershipSensor, `,"zoneId":1,"sync_version":1`), primaryMsg(2, removeCloud, membershipFree, ""))
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.dispatch(`{"commandId":3,"commandType":"ASSIGN_DEVICE_TO_ZONE","appliedSyncVersion":8,"payload":{"device_eui":"` + membershipSensor + `","zone_id":1,"syncVersion":4}}`)
	h.check("SELECT sync_version FROM devices WHERE name='Probe'", "8")
	h.ackField(1, "result", "APPLIED")
	h.ackField(2, "result", "APPLIED")
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	missing := `,"zoneUuid":"` + jwrZoneC + `"`
	h.dispatch(primaryMsg(4, assignCloud, membershipSensor, `,"zoneId":2,"syncVersion":"3"`),
		primaryMsg(5, removeCloud, membershipSensor, `,"zoneId":2,"syncVersion":0`),
		primaryMsg(6, assignCloud, membershipSensor, missing+`,"syncVersion":7`),
		primaryMsg(7, assignCloud, membershipSensor, `,"zoneId":2,"syncVersion":8`),
		primaryMsg(8, removeCloud, membershipSensor, `,"zoneId":1,"syncVersion":8`),
		primaryMsg(9, assignCloud, membershipSensor, missing+`,"syncVersion":8`),
		primaryMsg(10, assignCloud, membershipSensor, missing+`,"syncVersion":9`))
	for i, reason := range []string{"stale_sync_version", "stale_sync_version", "stale_sync_version", "version_conflict", "version_conflict", "version_conflict", "zone_not_found"} {
		h.ackField(4+i, "result", "REJECTED_PERMANENT")
		h.ackField(4+i, "reason", reason)
	}
	h.dispatch(primaryMsg(11, assignCloud, membershipSensor, `,"zoneId":1,"syncVersion":8`),
		primaryMsg(12, removeCloud, membershipFree, missing+`,"syncVersion":1`))
	h.ackField(11, "result", "APPLIED")
	h.ackField(12, "result", "APPLIED")
	h.check("SELECT sync_version FROM devices WHERE name='Probe' AND irrigation_zone_id=1", "8")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.dispatch(primaryMsg(13, removeCloud, membershipSensor, `,"zoneId":1,"syncVersion":9`))
	h.check("SELECT sync_version FROM devices WHERE name='Probe' AND irrigation_zone_id IS NULL", "9")
	// The cloud lifecycle adapter preserves the device owner and does not
	// request the local HTTP writer's owner filter.
	h.b.historyExec(t, "UPDATE irrigation_zones SET user_id=2 WHERE id=2")
	h.dispatch(primaryMsg(14, assignCloud, membershipFree, `,"zoneId":2`))
	h.check("SELECT user_id FROM devices WHERE name='Free' AND irrigation_zone_id=2", "1")
}

func TestSyncMembershipRefusals(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(primaryMsg(1, assignCloud, membershipFree, `,"zoneId":77`),
		primaryMsg(2, removeCloud, membershipSensor, `,"zoneId":2`),
		primaryMsg(3, removeCloud, membershipSensor, `,"zoneId":1,"zoneUuid":"`+jwrZoneB+`"`),
		primaryMsg(4, assignCloud, membershipSensor, `,"gateway_device_eui":"`+membershipValve+`","zoneId":2`),
		primaryMsg(5, removeCloud, "", ""), primaryMsg(6, removeCloud, "A840410000000099", ""))
	for i, reason := range []string{"zone_not_found", "device_not_found", "device_not_found", "gateway_mismatch", "invalid_device_eui", "device_not_found"} {
		h.ackField(i+1, "result", "REJECTED_PERMANENT")
		h.ackField(i+1, "reason", reason)
	}
	h.dispatch(primaryMsg(7, removeCloud, membershipSensor, `,"syncVersion":-1`), primaryMsg(8, removeCloud, membershipSensor, `,"syncVersion":1.5`))
	h.check("SELECT count(*) FROM command_ack_outbox", "6")
	h.check("SELECT count(*) FROM applied_commands", "6")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.check("SELECT irrigation_zone_id FROM devices WHERE name='Probe'", "1")
}

func TestSyncMembershipPolicy(t *testing.T) {
	for _, move := range []bool{true, false} {
		h := membershipRig(t, true)
		msg := primaryMsg(1, removeCloud, membershipSensor, `,"zoneId":1`)
		reason, retired := "source_removed", "0"
		if move {
			msg = primaryMsg(1, assignCloud, membershipValve, `,"zoneId":2`)
			reason, retired = "device_membership_changed", "1"
		}
		h.dispatch(msg, msg)
		h.ackField(1, "status", "ACKED")
		h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
		h.check("SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:"+reason)
		h.check("SELECT deleted_at IS NOT NULL FROM valve_schedules WHERE schedule_uuid='conditional'", retired)
		h.check("SELECT json_extract(conditional_control_json,'$.mode') FROM valve_settings", "LIFECYCLE_CLEAR")
		h.check("SELECT count(*)>0 AND count(*)=sum(state='QUEUED') FROM valve_schedule_pushes", "1")
		h.check("SELECT count(*) FROM applied_commands", "1")
		h.check("SELECT count(*) FROM command_ack_outbox", "1")
		h.check("SELECT count(*) FROM sync_outbox WHERE op IN ('DEVICE_ASSIGNED','DEVICE_UNASSIGNED')", "1")
		h.b.valves.mu.Lock()
		remaining := len(h.b.valves.queues)
		h.b.valves.mu.Unlock()
		if remaining != 0 {
			t.Fatal("writer held after commit")
		}
	}
}

func TestSyncMembershipRollback(t *testing.T) {
	for _, table := range []string{"valve_schedule_pushes", "sync_outbox", "applied_commands", "command_ack_outbox"} {
		h := membershipRig(t, true)
		h.b.historyExec(t, "CREATE TRIGGER membership_fail BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'forced'); END")
		msg := primaryMsg(1, assignCloud, membershipValve, `,"zoneId":2`)
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		err := h.b.dispatchCommands(t.Context(), poll, h.commandClock)
		if table == "command_ack_outbox" {
			if err == nil {
				t.Fatal("expected failure storing ACK")
			}
			h.check("SELECT count(*) FROM command_ack_outbox", "0")
		} else {
			if err != nil {
				t.Fatal(err)
			}
			h.ackField(1, "result", "FAILED_RETRYABLE")
		}
		h.check("SELECT count(*) FROM applied_commands", "0")
		h.check("SELECT count(*) FROM sync_outbox", "0")
		h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
		h.check("SELECT enabled FROM irrigation_policies", "1")
		h.check("SELECT state FROM irrigation_occurrences", "PENDING")
		h.check("SELECT count(*) FROM valve_schedules WHERE deleted_at IS NULL", "1")
		h.check("SELECT irrigation_zone_id FROM devices WHERE name='Valve'", "1")
		h.b.historyExec(t, "DROP TRIGGER membership_fail")
		h.dispatch(msg)
		h.ackField(1, "result", "APPLIED")
		h.check("SELECT count(*) FROM command_ack_outbox", "1")
	}
}

func TestSyncMembershipWeather(t *testing.T) {
	h := membershipRig(t, false)
	msg := stationMsg(1, 0, jwrZoneA, jwrZoneB)
	h.dispatch(msg, msg)
	h.ackField(1, "result", "APPLIED")
	h.ackField(1, "appliedSyncVersion", "1")
	h.check("SELECT count(*) FROM weather_station_zones", "2")
	h.check("SELECT device_eui FROM applied_commands WHERE originator='cloud' AND binding_hash IS NULL AND intent_hash IS NULL", jwrTestGateway)
	h.check("SELECT json_extract(payload_json,'$.zone_uuids') FROM sync_outbox WHERE op='WEATHER_STATION_ZONES_REPLACED'", `["`+jwrZoneA+`","`+jwrZoneB+`"]`)
	h.dispatch(stationMsg(2, 0, jwrZoneA, jwrZoneB))
	h.ackField(2, "status", "CONFLICT")
	h.ackField(2, "appliedSyncVersion", "1")
	h.check("SELECT count(DISTINCT json_extract(payload_json,'$.payloadHash')) FROM command_ack_outbox", "1")
	h.dispatch(stationMsg(3, 1, jwrZoneB))
	h.check("SELECT zone_id FROM weather_station_zones", "2")
	h.dispatch(stationMsg(4, 2))
	h.check("SELECT count(*) FROM weather_station_zones", "0")
	h.check("SELECT sync_version FROM weather_station_zone_state", "3")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='WEATHER_STATION_ZONES_REPLACED'", "3")
	h.check("SELECT count(*) FROM devices WHERE name='Station' AND irrigation_zone_id IS NULL AND sync_version=1", "1")
}

func TestSyncMembershipWeatherGuard(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, "UPDATE irrigation_zones SET user_id=2 WHERE id=2", "DELETE FROM sync_outbox")
	h.dispatch(stationMsg(1, 0, jwrZoneB), stationMsg(2, 0, jwrZoneC), strings.ReplaceAll(stationMsg(3, 0), membershipStation, membershipSensor))
	h.ackField(1, "reason", "One or more zones are inaccessible")
	h.ackField(2, "result", "REJECTED_PERMANENT")
	h.ackField(3, "reason", "Device is not a SENSECAP_S2120")
	h.dispatch(stationMsg(4, 0, jwrZoneB, jwrZoneA), stationMsg(5, 0, jwrZoneA, jwrZoneA),
		strings.Replace(stationMsg(6, 0), jwrTestGateway, membershipFree, 1),
		strings.Replace(stationMsg(7, 0), "weather_station_zones:", "bad:", 1),
		strings.Replace(stationMsg(8, 0), `"last_applied_at":null`, `"last_applied_at":"x"`, 1))
	h.check("SELECT count(*) FROM command_ack_outbox", "3")
	h.check("SELECT count(*) FROM applied_commands", "3")
	h.check("SELECT count(*) FROM weather_station_zone_state", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncMembershipWeatherRollback(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(stationMsg(1, 0, jwrZoneA))
	h.b.historyExec(t, "CREATE TRIGGER weather_fail BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'forced'); END")
	msg := stationMsg(2, 1, jwrZoneB)
	poll := h.poll(cycleAnswer(200, "["+msg+"]"))
	if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
		t.Fatal("expected ACK failure")
	}
	h.check("SELECT zone_id FROM weather_station_zones", "1")
	h.check("SELECT sync_version FROM weather_station_zone_state", "1")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM sync_outbox", "1")
	h.b.historyExec(t, "DROP TRIGGER weather_fail")
	h.dispatch(msg)
	h.check("SELECT zone_id FROM weather_station_zones", "2")
	h.ackField(2, "result", "APPLIED")
}
