package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const schedulePollItem = `{"command_id":86,"command_type":" upsert_schedule ","eventUuid":"event","aggregateType":"SCHEDULE","aggregateKey":"key","effectKey":"lifecycle:UPSERT_SCHEDULE:86","appliedSyncVersion":99,"payload":{"commandType":"OTHER","commandId":100,"zone_id":1,"zone_uuid":"` + jwrZoneA + `","applied_sync_version":"4","syncVersion":3,"gateway_device_eui":" 0016c001f1000001 ","trigger_metric":"SWT_AVG","thresholdKpa":23.5,"threshold_kpa":88,"duration_minutes":12,"enabled":true,"response_mode":"fixed","effect_key":"ignored"}}`

func scheduleResult(t *testing.T, h *cycleRig, raw string, hook func()) jsvalue.Value {
	t.Helper()
	cmd := flagsPoll(t, h, raw)
	var ack jsvalue.Value
	calls := 0
	a := scheduleCommandAdapter{gateway: " 0016c001f1000001 ", now: h.commandClock, afterDiscovery: hook, record: func(msg jsvalue.Value) {
		calls++
		if !h.b.writes.TryLock() {
			t.Fatal("writer gate held during callback")
		}
		h.b.writes.Unlock()
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("valve writer held during callback")
		}
		jwrWant(t, msg, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, msg, "1", "qos")
		ack = msg.Get("payload")
		if ack.Kind != jsvalue.Object || jwrDB(t, h.b, queuePending, cmd.Get("commandId").MustString()) != rainJSON(ack) {
			t.Fatal("record differs from durable ACK")
		}
	}}
	if err := h.b.applyScheduleCommand(t.Context(), cmd, a); err != nil || calls != 1 {
		t.Fatal("delivery", err, calls)
	}
	return ack
}

func TestSyncScheduleCommandPoll(t *testing.T) {
	h := membershipRig(t, false)
	ack := scheduleResult(t, h, schedulePollItem, nil)
	jwrWant(t, ack, `{"commandId":86,"eventUuid":"event","aggregateType":"SCHEDULE","aggregateKey":"key","commandType":"UPSERT_SCHEDULE","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":4,"appliedSyncVersion":4,"duplicate":false,"reason":null,"detail":null}`)
	h.check(legacyRowSQL, `["SWT_AVG",23.5,12,1,"fixed",4]`)
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='86' AND originator='edge' AND device_eui='"+jwrTestGateway+"' AND effect_key='lifecycle:UPSERT_SCHEDULE:86'", rainJSON(ack))
	h.check("SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version=4", "1")
	h.check("SELECT count(*) FROM sync_inbox", "0")
}

func TestSyncScheduleCommandAliases(t *testing.T) {
	h := membershipRig(t, false)
	raw := `{"commandId":1,"commandType":"UPDATE_SCHEDULE","appliedSyncVersion":17,"payload":{"zoneUuid":"` + jwrZoneA + `","appliedSyncVersion":null,"applied_sync_version":9,"sync_version":6,"triggerMetric":null,"trigger_metric":"SWT_1","threshold_kpa":21.5,"durationMinutes":17,"duration_minutes":4,"enabled":true,"responseMode":null}}`
	ack := scheduleResult(t, h, raw, nil)
	jwrWant(t, ack, `"`+jwrZoneA+`"`, "aggregateKey")
	jwrWant(t, ack, "6", "appliedSyncVersion")
	h.check(legacyRowSQL, `["SWT_WM1",21.5,17,1,"proportional",6]`)
	ack = scheduleResult(t, h, dispatchMsg(2, "UPDATE_SCHEDULE", `"zoneId":1,"responseMode":"fixed"`), nil)
	jwrWant(t, ack, "null", "requestedSyncVersion")
	jwrWant(t, ack, "null", "appliedSyncVersion")
	h.check(legacyRowSQL, `["SWT_WM1",21.5,17,1,"fixed",7]`)
}

func TestSyncScheduleCommandAdmission(t *testing.T) {
	h := membershipRig(t, false)
	a := scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(jsvalue.Value) { t.Fatal("unexpected output") }}
	cmd := flagsPoll(t, h, schedulePollItem)
	for _, bad := range []scheduleCommandAdapter{{gateway: "bad", now: a.now, record: a.record}, {gateway: a.gateway, record: a.record}, {gateway: a.gateway, now: a.now}} {
		if h.b.applyScheduleCommand(t.Context(), cmd, bad) == nil {
			t.Fatal("missing adapter or gateway accepted")
		}
	}
	for _, raw := range []string{
		`{"commandId":"1","commandType":"UPDATE_SCHEDULE"}`,
		`{"commandId":0,"commandType":"UPDATE_SCHEDULE"}`,
		`{"commandId":9007199254740992,"commandType":"UPSERT_SCHEDULE"}`,
		`{"commandId":1,"payload":{"action":"UPDATE_SCHEDULE"}}`,
		dispatchMsg(1, "UPSERT_DEVICE_FLAGS", `"commandType":"UPSERT_SCHEDULE"`),
		dispatchMsg(1, "UPDATE_SCHEDULE", `"syncVersion":-1`),
		dispatchMsg(1, "UPDATE_SCHEDULE", `"appliedSyncVersion":"bad"`),
		dispatchMsg(1, "UPSERT_SCHEDULE", `"syncVersion":2.5`),
	} {
		if h.b.applyScheduleCommand(t.Context(), flagsPoll(t, h, raw), a) == nil {
			t.Fatal("accepted", raw)
		}
	}
	h.dispatch(schedulePollItem)
	for _, table := range []string{"irrigation_schedules", "command_ack_outbox", "applied_commands", "sync_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncScheduleCommandRefusals(t *testing.T) {
	h := membershipRig(t, false)
	for i, item := range []struct{ fields, reason string }{
		{`"zoneId":1,"gatewayDeviceEui":"other"`, "gateway_mismatch"},
		{`"zoneId":null`, "zone_not_found"},
		{`"zoneId":1,"syncVersion":0`, "version_conflict"},
	} {
		v := scheduleResult(t, h, dispatchMsg(i+1, "UPDATE_SCHEDULE", item.fields), nil)
		jwrWant(t, v, `"NACKED"`, "status")
		h.ackField(i+1, "reason", item.reason)
	}
	h.b.historyExec(t, `UPDATE sync_link_state SET link_attempt_json='{}'`)
	scheduleResult(t, h, schedulePollItem, nil)
	h.ackField(86, "reason", "link_in_progress")
	h.check("SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT'", "4")
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
}

// 0.9 lets zoneId win when a command carries both references. Here zoneUuid
// decides alone, and zoneId counts only without one.
func TestSyncScheduleCommandZoneReference(t *testing.T) {
	const unknown = "99999999-9999-4999-8999-999999999999"
	const versions = "SELECT group_concat(irrigation_zone_id||':'||threshold_kpa||':'||sync_version,' ') FROM (SELECT * FROM irrigation_schedules ORDER BY irrigation_zone_id)"
	const before = "1:10.0:1 2:20.0:1"
	for _, kind := range []string{"UPSERT_SCHEDULE", "UPDATE_SCHEDULE"} {
		for _, item := range []struct{ name, zone, reason, want string }{
			{"uuid of A with id of B", `"zoneUuid":"` + jwrZoneA + `","zoneId":2`, "", "1:33.0:5 2:20.0:1"},
			{"snake case", `"zone_uuid":"` + jwrZoneA + `","zone_id":2`, "", "1:33.0:5 2:20.0:1"},
			{"uuid of A with unknown id", `"zoneUuid":"` + jwrZoneA + `","zoneId":999`, "", "1:33.0:5 2:20.0:1"},
			{"uuid of A with null id", `"zoneUuid":"` + jwrZoneA + `","zoneId":null`, "", "1:33.0:5 2:20.0:1"},
			{"unknown uuid with id of B", `"zoneUuid":"` + unknown + `","zoneId":2`, "zone_not_found", before},
			{"id of B alone", `"zoneId":2`, "", "1:10.0:1 2:33.0:5"},
			{"id of B with empty uuid", `"zoneUuid":"","zoneId":2`, "", "1:10.0:1 2:33.0:5"},
			{"id of B with null uuid", `"zoneUuid":null,"zoneId":2`, "", "1:10.0:1 2:33.0:5"},
		} {
			t.Run(kind+"/"+item.name, func(t *testing.T) {
				h := membershipRig(t, false)
				historyRun(t, h.b, `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,created_at,updated_at)
 VALUES(1,'SWT_AVG',10,5,1,'fixed',1,'a','a'),(2,'SWT_AVG',20,5,1,'fixed',1,'a','a')`)
				h.check(versions, before)
				ack := scheduleResult(t, h, dispatchMsg(1, kind, item.zone+`,"thresholdKpa":33,"syncVersion":5`), nil)
				if item.reason == "" {
					jwrWant(t, ack, `"APPLIED"`, "result")
				} else {
					jwrWant(t, ack, `"REJECTED_PERMANENT"`, "result")
					jwrWant(t, ack, `"`+item.reason+`"`, "reason")
				}
				h.check(versions, item.want)
			})
		}
	}
}

func TestSyncScheduleCommandReplay(t *testing.T) {
	h := membershipRig(t, false)
	first := scheduleResult(t, h, schedulePollItem, nil)
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='then'")
	h.now = h.now.Add(time.Hour)
	conflict := dispatchMsg(86, "UPDATE_SCHEDULE", `"zoneId":999,"gateway_device_eui":"other"`)
	for i := 0; i < 2; i++ {
		jwrWant(t, scheduleResult(t, h, conflict, nil), rainJSON(first))
	}
	h.check("SELECT count(*) FROM command_ack_outbox", "2")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at='then'", "1")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM sync_outbox", "1")
}

func TestSyncScheduleCommandVersions(t *testing.T) {
	h := membershipRig(t, false)
	scheduleResult(t, h, schedulePollItem, nil)
	// A different ID with the same lifecycle key still reaches version classification.
	for i, v := range []struct{ version, reason string }{{"3", "stale_sync_version"}, {"4", "version_conflict"}, {"5", ""}} {
		raw := strings.Replace(schedulePollItem, `"command_id":86`, `"command_id":`+v.version, 1)
		raw = strings.Replace(raw, `"applied_sync_version":"4"`, `"applied_sync_version":"`+v.version+`"`, 1)
		raw = strings.Replace(raw, "23.5", "25.5", 1)
		ack := scheduleResult(t, h, raw, nil)
		if v.reason == "" {
			jwrWant(t, ack, `"APPLIED"`, "result")
		} else {
			h.ackField(i+3, "reason", v.reason)
		}
	}
	h.check(legacyRowSQL, `["SWT_AVG",25.5,12,1,"fixed",5]`)
	h.check("SELECT count(*) FROM applied_commands", "4")
	h.check("SELECT count(*) FROM sync_outbox", "2")
}

func TestSyncScheduleCommandProtected(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result) VALUES('86','owner','OLD','then','APPLIED')`,
		`INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('86','keep','then')`)
	cmd := flagsPoll(t, h, schedulePollItem)
	a := scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(jsvalue.Value) { t.Fatal("protected output") }}
	for _, set := range []string{"command_type='set_watermark_calibration'", "command_type='UPDATE_SCHEDULE',binding_hash=''", "binding_hash=NULL,intent_hash='bound'", "intent_hash=NULL,command_type='OPEN_FOR_DURATION',result='IN_PROGRESS'"} {
		h.b.historyExec(t, "UPDATE applied_commands SET "+set)
		before := jwrDB(t, h.b, "SELECT total_changes()")
		err := h.b.applyScheduleCommand(t.Context(), cmd, a)
		if !errors.Is(err, errAckProtected) && !errors.Is(err, errScheduleOwner) {
			t.Fatal(err)
		}
		h.check("SELECT total_changes()", before)
		h.check("SELECT payload_json FROM command_ack_outbox", "keep")
	}
}

func TestSyncScheduleCommandManaged(t *testing.T) {
	h := legacyManaged(t)
	scheduleResult(t, h, dispatchMsg(1, "UPDATE_SCHEDULE", `"zoneId":1`), nil)
	h.ackField(1, "reason", "managed_schedule_conflict")
	raw := dispatchMsg(2, "UPSERT_SCHEDULE", `"zone_id":1,"trigger_metric":"SWT_AVG","enabled":0,"sync_version":8`)
	ack := scheduleResult(t, h, raw, nil)
	jwrWant(t, ack, "8", "appliedSyncVersion")
	h.check("SELECT sync_version FROM irrigation_schedules WHERE enabled=0", "8")
	h.check("SELECT enabled FROM irrigation_policies", "0")
	h.check("SELECT count(*) FROM irrigation_occurrences WHERE state='SKIPPED'", "2")
	n := jwrDB(t, h.b, "SELECT count(*) FROM valve_schedule_pushes")
	if n == "0" {
		t.Fatal("no prepared clears")
	}
	jwrWant(t, scheduleResult(t, h, raw, nil), rainJSON(ack))
	other := dispatchMsg(3, "UPDATE_SCHEDULE", `"zoneId":1,"triggerMetric":"SWT_AVG","enabled":false,"syncVersion":8`)
	jwrWant(t, scheduleResult(t, h, other, nil), `"APPLIED"`, "result")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'", n)
	h.check("SELECT count(*) FROM applied_commands", "3")
}

func TestSyncScheduleCommandRediscover(t *testing.T) {
	h := membershipRig(t, false)
	calls := 0
	hook := func() {
		calls++
		if calls == 1 {
			h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=2 WHERE deveui='"+membershipValve+"'")
		}
	}
	ack := scheduleResult(t, h, dispatchMsg(1, "UPDATE_SCHEDULE", `"zoneId":2,"thresholdKpa":20`), hook)
	if calls != 2 {
		t.Fatal("discoveries", calls)
	}
	jwrWant(t, ack, `"APPLIED"`, "result")
	h.check("SELECT count(*) FROM irrigation_schedules WHERE irrigation_zone_id=2", "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncScheduleCommandDrift(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, `CREATE TEMP TRIGGER late_writer AFTER INSERT ON irrigation_schedules BEGIN
 INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000009','New','STREGA_VALVE',1,1,'a','a'); END`)
	calls := 0
	ack := scheduleResult(t, h, schedulePollItem, func() { calls++ })
	if calls != 3 {
		t.Fatal("discoveries", calls)
	}
	jwrWant(t, ack, `"FAILED_RETRYABLE"`, "result")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
	h.b.historyExec(t, "DROP TRIGGER late_writer")
	jwrWant(t, scheduleResult(t, h, schedulePollItem, nil), `"APPLIED"`, "result")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncScheduleCommandAtomic(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, `CREATE TEMP TRIGGER refuse_success BEFORE INSERT ON command_ack_outbox WHEN json_extract(NEW.payload_json,'$.result')='APPLIED' BEGIN SELECT RAISE(ABORT,'private-sql'); END`)
	v := scheduleResult(t, h, schedulePollItem, nil)
	jwrWant(t, v, `"FAILED_RETRYABLE"`, "result")
	jwrWant(t, v, `"lifecycle_retryable"`, "detail")
	if strings.Contains(rainJSON(v), "private-sql") {
		t.Fatal("driver detail exposed")
	}
	for _, table := range []string{"irrigation_schedules", "applied_commands", "sync_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	h.b.historyExec(t, "DROP TRIGGER refuse_success")
	jwrWant(t, scheduleResult(t, h, schedulePollItem, nil), `"APPLIED"`, "result")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncScheduleCommandQueueFailure(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('86','keep','then')`,
		`CREATE TEMP TRIGGER no_ack BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'blocked'); END`)
	a := scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(jsvalue.Value) { t.Fatal("uncommitted ACK") }}
	if err := h.b.applyScheduleCommand(t.Context(), flagsPoll(t, h, schedulePollItem), a); err == nil {
		t.Fatal("missing ACK error")
	}
	h.check("SELECT payload_json FROM command_ack_outbox", "keep")
	for _, table := range []string{"irrigation_schedules", "applied_commands", "sync_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncScheduleCommandStored(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,result_detail) VALUES('86','old','UPDATE_SCHEDULE','then','APPLIED','short')`)
	replay := scheduleResult(t, h, schedulePollItem, nil)
	jwrWant(t, replay, "true", "duplicate")
	jwrWant(t, replay, `"short"`, "storedResultDetail")
	jwrWant(t, replay, `"UPDATE_SCHEDULE"`, "commandType")
	h.check("SELECT result_detail FROM applied_commands", "short")
	first := scheduleResult(t, h, dispatchMsg(87, "UPDATE_SCHEDULE", `"zoneId":999`), nil)
	jwrWant(t, first, `"zone_not_found"`, "reason")
	jwrWant(t, scheduleResult(t, h, dispatchMsg(87, "UPDATE_SCHEDULE", `"zoneId":1,"thresholdKpa":20`), nil), rainJSON(first))
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
	h.check("SELECT count(*) FROM command_ack_outbox", "2")
}
