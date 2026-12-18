package main

import (
	"fmt"
	"net/http"
	"osi-edge/internal/jsvalue"
	"strings"
	"testing"
)

func syncZoneExact(id int, kind, key string, base int, extra string) string {
	prefix, fields := "zone", `"deleted_at":null,"name":"Hillside","timezone":"Pacific/Kiritimati","latitude":45,"longitude":10,"phenological_stage":"initial","calibration_key":null,"crop_type":"pear","variety":null,"soil_type":null,"irrigation_method":null,"area_m2":30,"irrigation_efficiency_pct":80,"scheduling_mode":"local","prediction_card_enabled":true,"notes":null,"user":{"user_uuid":"`+grantAdmin+`"}`
	if kind == "DELETE_ZONE" {
		prefix = "zone_delete"
		fields = `"deleted_at":"` + dispatchDate + `"`
	}
	return dispatchMsg(id, kind, fmt.Sprintf(`"zone_uuid":%q,"gateway_device_eui":%q,"base_sync_version":%d,"target_sync_version":%d,"effect_key":"%s:%s:%d","zone":{"contract_version":1,"zone_uuid":%q,"gateway_device_eui":%q,"sync_version":%d,%s%s}`, key, jwrTestGateway, base, base+1, prefix, key, base, key, jwrTestGateway, base+1, fields, extra))
}
func syncZoneTerra(id int, owner string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":"UPSERT_ZONE_CONFIG","eventUuid":%q,"aggregateType":"ZONE","aggregateKey":%q,"effectKey":"terra-selection:%s:1:4","appliedSyncVersion":4,"payload":{"commandType":"UPSERT_ZONE_CONFIG","zoneUuid":%q,"ownerUserUuid":%q,"gatewayDeviceEui":%q,"baseSyncVersion":1,"syncVersion":4,"cropType":"apple","variety":null,"phenologicalStage":"development","terraConfigurationOperation":true}}`, id, dispatchTrace, jwrZoneA, jwrZoneA, jwrZoneA, owner, jwrTestGateway)
}
func syncZoneOld(id int, kind string, v int, fields string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":%q,"appliedSyncVersion":%d,"payload":{"zoneUuid":%q,%s}}`, id, kind, v, jwrZoneA, fields)
}

func TestSyncZoneRoundtrip(t *testing.T) {
	h := refreshRig(t)
	historyRun(t, h.b, "DELETE FROM sync_outbox", "INSERT INTO zone_rain_source(zone_id,selected_deveui,updated_at) VALUES(1,'"+membershipSensor+"','before')")
	msg := syncZoneExact(1, "UPSERT_ZONE", jwrZoneA, 1, `,"weather_source":" Station "`)
	h.dispatch(msg)
	h.ackField(1, "result", "APPLIED")
	h.check("SELECT name||':'||sync_version||':'||weather_source||':'||stage_started_on FROM irrigation_zones WHERE id=1", "Hillside:2:station:2026-01-02")
	h.check("SELECT selected_deveui||':'||updated_at FROM zone_rain_source WHERE zone_id=1", membershipSensor+":before")
	jwrWant(t, h.state(), "1", "lastPendingCommandCount")
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		acks := cycleBody(t, req).Get("acks").List
		if len(acks) != 1 || acks[0].Get("result").MustString() != "APPLIED" {
			t.Fatal("missing receipt")
		}
		return cycleReply(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	h.dispatch(msg, syncZoneExact(2, "UPSERT_ZONE", jwrZoneA, 1, `,"weather_source":" Station "`))
	h.ackField(1, "duplicate", "0")
	h.ackField(2, "duplicate", "1")
	h.check("SELECT count(*) FROM applied_commands WHERE binding_hash IS NULL AND intent_hash IS NULL", "1")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 {
			t.Fatal("zone event count", len(events))
		}
		jwrWant(t, events[0], `"station"`, "payload", "weather_source")
		return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncZoneExactVersions(t *testing.T) {
	h := refreshRig(t)
	full := func(id, base int, extra string) string {
		return syncZoneExact(id, "UPSERT_ZONE", jwrZoneB, base, extra)
	}
	h.dispatch(full(1, 0, `,"stage_started_on":"2025-12-09","weather_source":"provider"`), full(2, 1, ""))
	h.check("SELECT stage_started_on||':'||weather_source||':'||user_id FROM irrigation_zones WHERE zone_uuid='"+jwrZoneB+"'", "2025-12-09:provider:1")
	h.dispatch(strings.Replace(full(3, 2, ""), "initial", "development", 1))
	h.check("SELECT stage_started_on FROM irrigation_zones WHERE zone_uuid='"+jwrZoneB+"'", "2026-01-03")
	h.dispatch(strings.Replace(full(4, 3, `,"stage_started_on":"2026-01-01"`), "initial", "default", 1))
	h.check("SELECT count(*) FROM irrigation_zones WHERE stage_started_on IS NULL AND sync_version=4", "1")
	h.dispatch(full(5, 3, `,"weather_source":"other"`))
	h.ackField(5, "result", "CONFLICT")
	h.ackField(5, "appliedSyncVersion", "4")
	h.dispatch(syncZoneExact(6, "UPSERT_ZONE_LOCATION", jwrZoneA, 1, `,"weather_source":"ignored"`))
	h.check("SELECT name||':'||timezone||':'||weather_source||':'||sync_version FROM irrigation_zones WHERE id=1 AND latitude=45 AND longitude=10", "North:UTC:auto:2")
}

func TestSyncZoneExactGuards(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	full := func(id int, extra string) string { return syncZoneExact(id, "UPSERT_ZONE", jwrZoneA, 1, extra) }
	h.dispatch(strings.Replace(full(1, ""), grantAdmin, grantUser, 1), full(2, `,"weather_source":"bad-1"`), full(3, `,"stage_started_on":"2025-02-29"`), full(4, `,"rain_source":"cloud"`), strings.Replace(full(5, ""), `"latitude":45`, `"latitude":91`, 1))
	for id := 1; id <= 5; id++ {
		h.ackField(id, "result", "REJECTED_PERMANENT")
	}
	h.ackField(1, "reason", "Zone owner cannot be changed")
	h.dispatch(strings.Replace(full(6, ""), jwrTestGateway, membershipSensor, 1), strings.Replace(full(7, ""), "zone:", "bad:", 1), strings.Replace(full(8, ""), `"target_sync_version":2`, `"target_sync_version":3`, 1))
	h.check("SELECT count(*) FROM command_ack_outbox", "5")
	h.check("SELECT count(*) FROM applied_commands", "5")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.dispatch(full(9, ""))
	h.ackField(9, "result", "APPLIED")
	h.dispatch(strings.Replace(full(10, ""), dispatchTrace, dispatchGrant, 1))
	h.ackField(10, "duplicate", "1")
	h.ackField(10, "result", "APPLIED")
}

func TestSyncZoneTerra(t *testing.T) {
	h := refreshRig(t)
	historyRun(t, h.b, "UPDATE irrigation_zones SET timezone='Pacific/Kiritimati',weather_source='station' WHERE id=1", "DELETE FROM sync_outbox")
	h.dispatch(syncZoneTerra(1, grantUser))
	h.ackField(1, "reasonCode", "owner_mismatch")
	h.dispatch(syncZoneTerra(2, grantAdmin), syncZoneTerra(3, grantAdmin))
	h.ackField(2, "result", "APPLIED")
	h.ackField(3, "duplicate", "1")
	h.check("SELECT count(*) FROM applied_commands", "2")
	h.check("SELECT crop_type||':'||weather_source||':'||stage_started_on||':'||sync_version FROM irrigation_zones WHERE id=1", "apple:station:2026-01-03:4")
	event, err := jsvalue.Parse([]byte(jwrDB(t, h.b, "SELECT payload_json FROM sync_outbox WHERE aggregate_type='ZONE' AND sync_version=4")))
	if err != nil {
		t.Fatal(err)
	}
	h.ackField(2, "payloadHash", zoneDigest(event))
	h.dispatch(strings.Replace(syncZoneTerra(4, grantAdmin), "terra-selection:", "other:", 1))
	h.ackField(4, "reasonCode", "base_version_conflict")
	h.dispatch(strings.Replace(syncZoneTerra(5, grantAdmin), `"appliedSyncVersion":4`, `"appliedSyncVersion":5`, 1))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='5'", "0")
}

func TestSyncZoneLegacy(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	h.dispatch(syncZoneOld(1, "UPSERT_ZONE", 2, `"name":"West","userUuid":"`+grantAdmin+`","weatherSource":"station","phenologicalStage":"initial"`))
	h.check("SELECT name||':'||weather_source||':'||sync_version FROM irrigation_zones WHERE id=1", "West:station:2")
	config := `"weather_source":null,"phenologicalStage":"development","timezone":"Pacific/Kiritimati","areaM2":"32"`
	h.dispatch(syncZoneOld(2, "UPSERT_ZONE_CONFIG", 3, config), syncZoneOld(3, "UPSERT_ZONE_CONFIG", 3, config))
	h.check("SELECT weather_source||':'||stage_started_on FROM irrigation_zones WHERE area_m2=32", "auto:2026-01-03")
	h.check("SELECT count(*) FROM sync_outbox WHERE aggregate_type='ZONE'", "2")
	h.ackField(3, "result", "APPLIED")
	h.dispatch(syncZoneOld(4, "UPSERT_ZONE_CONFIG", 3, `"notes":"changed"`), syncZoneOld(5, "UPSERT_ZONE_CONFIG", 2, config))
	h.ackField(4, "reason", "version_conflict")
	h.ackField(5, "reason", "stale_sync_version")
	h.ackField(4, "result", "FAILED_RETRYABLE")
	h.check("SELECT count(*) FROM irrigation_zones WHERE notes IS NOT NULL", "0")
	h.dispatch(syncZoneOld(6, "UPSERT_ZONE_LOCATION", 4, `"latitude":4,"longitude":-10`))
	h.check("SELECT count(*) FROM irrigation_zones WHERE latitude=4 AND longitude=-10 AND name='West'", "1")
	del := `"deletedAt":"` + dispatchDate + `"`
	h.dispatch(syncZoneOld(7, "DELETE_ZONE", 5, del), syncZoneOld(8, "DELETE_ZONE", 5, del), syncZoneOld(9, "UPSERT_ZONE_CONFIG", 6, config))
	h.ackField(8, "result", "APPLIED")
	h.ackField(9, "reason", "zone_deleted")
	h.check("SELECT count(*) FROM applied_commands WHERE originator='edge' AND binding_hash IS NULL AND intent_hash IS NULL", "6")
}

func TestSyncZoneDelete(t *testing.T) {
	h := refreshRig(t)
	historyRun(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
 VALUES('A840410000000001','Valve','STREGA_VALVE',1,1,'0016C001F1000001','2026-01-01','2026-01-01')`, membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	h.dispatch(dispatchAssignment(1, "zone", false))
	msg := syncZoneExact(2, "DELETE_ZONE", jwrZoneA, 1, "")
	h.b.historyExec(t, "CREATE TRIGGER fail_delete BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'forced'); END")
	poll := h.poll(cycleAnswer(200, "["+msg+"]"))
	if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
		t.Fatal("expected ACK rollback")
	}
	h.check("SELECT count(*) FROM devices WHERE irrigation_zone_id=1", "1")
	h.check("SELECT count(*) FROM irrigation_policies WHERE deleted_at IS NULL", "1")
	h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
	h.check("SELECT count(*) FROM applied_commands WHERE command_id='2'", "0")
	h.b.historyExec(t, "DROP TRIGGER fail_delete")
	h.dispatch(msg, msg)
	h.ackField(2, "result", "APPLIED")
	h.check("SELECT deleted_at FROM irrigation_zones WHERE id=1", dispatchDate)
	h.check("SELECT count(*) FROM devices WHERE irrigation_zone_id IS NOT NULL", "0")
	h.check("SELECT count(*) FROM user_zone_assignments WHERE deleted_at IS NOT NULL", "1")
	h.check("SELECT count(*) FROM irrigation_policies WHERE enabled=0 AND deleted_at IS NOT NULL", "1")
	h.check("SELECT count(*) FROM valve_schedules WHERE deleted_at IS NOT NULL", "1")
	h.check("SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:zone_deleted")
	h.check("SELECT json_extract(conditional_control_json,'$.mode') FROM valve_settings", "LIFECYCLE_CLEAR")
	h.check("SELECT COUNT(*)>0 AND COUNT(*)=SUM(state='QUEUED') FROM valve_schedule_pushes", "1")
}

func TestSyncZoneRollback(t *testing.T) {
	for _, op := range []string{"INSERT ON sync_outbox", "INSERT ON applied_commands", "INSERT ON command_ack_outbox"} {
		h := refreshRig(t)
		historyRun(t, h.b, "DELETE FROM sync_outbox", "CREATE TRIGGER zone_fail BEFORE "+op+" BEGIN SELECT RAISE(ABORT,'forced'); END")
		msg := syncZoneTerra(1, grantAdmin)
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
			t.Fatal("expected rollback", op)
		}
		h.check("SELECT sync_version FROM irrigation_zones WHERE id=1", "1")
		for _, table := range []string{"sync_outbox", "applied_commands", "command_ack_outbox"} {
			h.check("SELECT count(*) FROM "+table, "0")
		}
		h.b.historyExec(t, "DROP TRIGGER zone_fail")
		h.dispatch(msg)
		h.ackField(1, "result", "APPLIED")
	}
}
