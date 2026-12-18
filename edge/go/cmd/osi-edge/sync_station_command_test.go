package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const stationItem = `{"commandId":94,"eventUuid":"11111111-1111-4111-8111-111111111111","commandType":"UNCLAIM_DEVICE","aggregateType":"DEVICE","aggregateKey":"A840410000000003","appliedSyncVersion":2,"leasedToGateway":"0016C001F1000001","payload":{"deviceEui":"A840410000000003","gatewayDeviceEui":"0016C001F1000001","syncVersion":2}}`
const stationDigest = "b239bab202fbd27da7776dab52b6f4ef1dd4a5c196dd20018f50efe853279650"
const stationApplied = `{"commandId":94,"status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","appliedSyncVersion":2,"duplicate":false,"reason":null,"detail":null,"eventUuid":"11111111-1111-4111-8111-111111111111","commandType":"UNCLAIM_DEVICE","aggregateType":"DEVICE","aggregateKey":"A840410000000003","effectKey":null,"gatewayDeviceEui":"0016C001F1000001","resourceUuid":"A840410000000003","payloadHash":null,"reasonCode":null,"valveCleanup":{"outcome":"not_applicable","reason":"not_a_valve","attempted":false,"device_eui":"A840410000000003","schedules_cleared":null,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":false,"plan_clear_confirmed":false,"final":true}}`

type stationCmdRig struct {
	*stationUnclaimRig
	a      stationCommandAdapter
	bodies []string
	clears []jsvalue.Value
}

func stationFixture(base *stationUnclaimRig) *stationCmdRig {
	h := &stationCmdRig{stationUnclaimRig: base}
	t := h.t
	h.a.gateway = " 0016c001f1000001 "
	h.a.now = h.commandClock
	h.a.recordClear = func(plan jsvalue.Value) {
		if writerTail(&h.b.valves, membershipValve) == nil || len(h.bodies) != 0 {
			t.Fatal("clear ordering")
		}
		h.check("SELECT count(*) FROM applied_commands a JOIN command_ack_outbox q ON a.command_id=q.command_id AND a.result_detail=q.payload_json WHERE q.delivered_at IS NULL", "1")
		jwrWant(t, plan, `"A840410000000001"`, "device_eui")
		h.clears = append(h.clears, plan)
	}
	h.a.record = func(m jsvalue.Value) {
		if !h.b.writes.TryLock() {
			t.Fatal("gate held")
		}
		h.b.writes.Unlock()
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("writer held")
		}
		jwrWant(t, m, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, m, "1", "qos")
		if m.Get("payload").Kind != jsvalue.String {
			t.Fatal("expected serialized ACK")
		}
		raw := m.Get("payload").MustString()
		id := jwoTestParse(t, raw).Get("commandId").MustString()
		if jwrDB(t, h.b, queuePending, id) != raw || jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id=?", id) != raw {
			t.Fatal("ACK differs from committed bytes")
		}
		h.bodies = append(h.bodies, raw)
	}
	return h
}

func (h *stationCmdRig) leased(raw string) jsvalue.Value {
	cmd := flagsPoll(h.t, h.cycleRig, raw)
	env := editCopy(cmd.Get("_pendingCommandEnvelope"))
	env.Set(jsvalue.Property("leasedToGateway", jsvalue.Str(jwrTestGateway)))
	cmd.Set(jsvalue.Property("_pendingCommandEnvelope", env))
	return cmd
}

func (h *stationCmdRig) submit(cmd jsvalue.Value, hold string) string {
	h.t.Helper()
	n, k := len(h.bodies), len(h.clears)
	err := h.b.applyStationCommand(h.t.Context(), cmd, h.a)
	if hold != "" {
		if err == nil || (hold != "*" && err.Error() != hold) || len(h.bodies) != n || len(h.clears) != k {
			h.t.Fatal("expected silent hold", hold, err)
		}
		return ""
	}
	if err != nil || len(h.bodies) != n+1 {
		h.t.Fatal("expected one ACK", err)
	}
	return h.bodies[n]
}

func TestSyncStationCommandLease(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := flagsPoll(t, h.cycleRig, stationItem)
	jwrWant(t, cmd, `"0016C001F1000001"`, "leasedToGateway")
	env := editCopy(cmd.Get("_pendingCommandEnvelope"))
	if env.Get("leasedToGateway").Kind != jsvalue.Undefined {
		t.Fatal("promoted lease")
	}
	before := jwrDB(t, h.b, "SELECT total_changes()")
	h.submit(cmd, "lease_gateway_unavailable_or_mismatch")
	for _, v := range []jsvalue.Value{jsvalue.Nil(), jsvalue.Str("UNKNOWN"), jsvalue.Str("0016C001F1000002")} {
		env.Set(jsvalue.Property("leasedToGateway", v))
		cmd.Set(jsvalue.Property("_pendingCommandEnvelope", env))
		h.submit(cmd, "lease_gateway_unavailable_or_mismatch")
	}
	h.check("SELECT total_changes()", before)
}

func TestSyncStationCommandAdmission(t *testing.T) {
	h := stationFixture(newStationUnclaim(t))
	for _, id := range []string{"0", "-1", "1.5", "9007199254740992", `"94"`} {
		h.submit(h.leased(strings.Replace(stationItem, "94", id, 1)), "invalid_command_id")
	}
	h.submit(h.leased(strings.ReplaceAll(stationItem, membershipStation, membershipFree)), "unidentifiable_device")
	h.submit(h.leased(strings.Replace(stationItem, "UNCLAIM_DEVICE", "OTHER", 1)), "expected disposable station unclaim")
	h.a.gateway = "UNKNOWN"
	h.submit(h.leased(stationItem), "lease_gateway_unavailable_or_mismatch")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
}

func TestSyncStationCommandBinding(t *testing.T) {
	h := stationFixture(newStationUnclaim(t))
	cmd := h.leased(stationItem)
	env := cmd.Get("_pendingCommandEnvelope")
	if got := stationBindingHash(env, jwrTestGateway); got != stationDigest {
		t.Fatal(got)
	}
	if h.submit(cmd, "") != stationApplied {
		t.Fatal(h.bodies)
	}
	h.check("SELECT binding_hash FROM applied_commands WHERE originator='cloud' AND resource_type='DEVICE' AND resource_id=device_eui AND gateway_device_eui='0016C001F1000001' AND effect_key IS NULL", stationDigest)
	reordered := strings.Replace(stationItem, `"deviceEui":"A840410000000003","gatewayDeviceEui":"0016C001F1000001"`, `"gatewayDeviceEui":"0016C001F1000001","deviceEui":"A840410000000003"`, 1)
	if h.submit(h.leased(reordered), "") != stationApplied {
		t.Fatal("key order")
	}
	for _, key := range []string{"commandId", "eventUuid", "commandType", "aggregateType", "aggregateKey", "appliedSyncVersion", "effectKey", "leasedToGateway", "payload"} {
		copyEnv := editCopy(env)
		copyEnv.Set(jsvalue.Property(key, jsvalue.Str("different")))
		if stationBindingHash(copyEnv, jwrTestGateway) == stationDigest {
			t.Fatal("missing binding", key)
		}
	}
	if stationBindingHash(env, "0016C001F1000002") == stationDigest {
		t.Fatal("runtime binding")
	}
}

func TestSyncStationCommandOrdered(t *testing.T) {
	h := stationFixture(stationPolicyRig(t))
	cmd := h.leased(stationItem)
	if h.submit(cmd, "") != stationApplied || len(h.clears) != 1 {
		t.Fatal("first delivery")
	}
	h.check(stationLinks, "0")
	h.check(stationState, "[9,null]")
	h.check("SELECT group_concat(op) FROM (SELECT op FROM sync_outbox WHERE op IN ('WEATHER_STATION_ZONES_REPLACED','DEVICE_UNCLAIMED') ORDER BY rowid)", "WEATHER_STATION_ZONES_REPLACED,DEVICE_UNCLAIMED")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state<>'QUEUED'", "0")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	h.now = h.now.Add(time.Hour)
	if h.submit(cmd, "") != stationApplied || len(h.clears) != 1 {
		t.Fatal("repeat mutation")
	}
	h.check("SELECT total_changes()", before)
}

func TestSyncStationCommandReplay(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := h.leased(stationItem)
	h.submit(cmd, "")
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='old'")
	h.now = h.now.Add(time.Hour)
	if h.submit(cmd, "") != stationApplied {
		t.Fatal("changed replay")
	}
	h.check("SELECT count(*) FROM command_ack_outbox", "2")
	h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at='old'", stationApplied)
	other := h.leased(strings.Replace(stationItem, "94", "95", 1))
	body := h.submit(other, "")
	jwrWant(t, jwoTestParse(t, body), "true", "duplicate")
	if h.submit(other, "") != body {
		t.Fatal("lost duplicate")
	}
	h.check("SELECT count(*) FROM sync_outbox", "2")
}

func TestSyncStationCommandConflict(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := h.leased(strings.ReplaceAll(stationItem, "Version\":2", "Version\":1"))
	body := h.submit(cmd, "")
	ack := jwoTestParse(t, body)
	for _, key := range []string{"status", "result"} {
		jwrWant(t, ack, `"CONFLICT"`, key)
	}
	for _, key := range []string{"reason", "reasonCode", "valveCleanup.reason"} {
		jwrWant(t, ack, `"equal_version_postcondition_failed"`, strings.Split(key, ".")...)
	}
	jwrWant(t, ack, "1", "appliedSyncVersion")
	h.check(stationLinks, "1")
	if h.submit(cmd, "") != body {
		t.Fatal("conflict replay")
	}
}

func TestSyncStationCommandMalformed(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	for i, tc := range []struct{ from, to string }{
		{`"syncVersion":2`, `"syncVersion":"2"`},
		{`"syncVersion":2`, `"syncVersion":0`},
		{`"syncVersion":2`, `"syncVersion":2,"extra":null`},
		{`"syncVersion":2`, `"syncVersion":2,"commandType":"OTHER"`},
		{"deviceEui", "device_eui"},
		{"gatewayDeviceEui", "gateway_device_eui"},
		{`"gatewayDeviceEui":"0016C001F1000001"`, `"gatewayDeviceEui":"0016C001F1000002"`},
		{`"aggregateType":"DEVICE"`, `"aggregateType":"ZONE"`},
		{"11111111-1111-4111-8111-111111111111", "bad"},
		{`"payload":`, `"effectKey":"other","payload":`},
		{`"appliedSyncVersion":2`, `"appliedSyncVersion":3`},
	} {
		raw := strings.Replace(strings.Replace(stationItem, "94", fmt.Sprint(100+i), 1), tc.from, tc.to, 1)
		cmd := h.leased(raw)
		body := h.submit(cmd, "")
		ack := jwoTestParse(t, body)
		jwrWant(t, ack, `"NACKED"`, "status")
		jwrWant(t, ack, `"REJECTED_PERMANENT"`, "result")
		code := `"malformed_command"`
		if i < 2 {
			code = `"invalid_version"`
		}
		jwrWant(t, ack, code, "reasonCode")
		jwrWant(t, ack, "1", "appliedSyncVersion")
		jwrWant(t, ack, `"not_attempted"`, "valveCleanup", "outcome")
		if h.submit(cmd, "") != body {
			t.Fatal("changed rejection")
		}
	}
	h.check(stationLinks, "1")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	if h.submit(h.leased(strings.Replace(stationItem, `"syncVersion":2`, `"syncVersion":2,"commandType":"UNCLAIM_DEVICE"`, 1)), "") != stationApplied {
		t.Fatal("optional type")
	}
}

func TestSyncStationCommandIdentity(t *testing.T) {
	for _, tc := range []struct{ field, setup string }{
		{"aggregateKey", ""},
		{"deviceEui", ""},
		{"aggregateKey", "UPDATE devices SET type_id='SENSECAP_S2120' WHERE name='Free'"},
	} {
		h := stationFixture(newStationUnclaim(t, stationPair))
		if tc.setup != "" {
			h.b.historyExec(t, tc.setup)
		}
		raw := strings.Replace(stationItem, tc.field+`":"`+membershipStation, tc.field+`":"`+membershipFree, 1)
		ack := jwoTestParse(t, h.submit(h.leased(raw), ""))
		jwrWant(t, ack, `"malformed_command"`, "reason")
		if tc.field == "aggregateKey" {
			jwrWant(t, ack, "null", "aggregateKey")
		}
		h.check("SELECT device_eui FROM applied_commands", membershipStation)
		h.check(stationLinks, "1")
		h.check("SELECT count(*) FROM devices WHERE user_id IS NULL AND name IN ('Free','Station')", "0")
	}
}

func TestSyncStationCommandOwner(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPrimary, stationPair))
	h.a.afterDiscovery = func() { h.b.historyExec(t, "UPDATE devices SET user_id=2 WHERE name='Station'") }
	ack := jwoTestParse(t, h.submit(h.leased(stationItem), ""))
	jwrWant(t, ack, `"stale_device_state"`, "reasonCode")
	h.check(stationLinks, "1")
	h.check("SELECT user_id FROM devices WHERE name='Station'", "2")
}

func TestSyncStationCommandDrift(t *testing.T) {
	for _, limit := range []int{1, 3} {
		h := stationFixture(newStationUnclaim(t, stationPrimary, stationPair))
		calls := 0
		h.a.afterDiscovery = func() {
			calls++
			if calls <= limit {
				h.b.historyExec(t, fmt.Sprintf("INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES ('A84041000000001%d','Extra%d','STREGA_VALVE',1,1,'a','a')", calls, calls))
			}
		}
		cmd := h.leased(stationItem)
		if limit == 1 {
			if h.submit(cmd, "") != stationApplied || calls != 2 {
				t.Fatal("rediscovery", calls)
			}
		} else {
			h.submit(cmd, "membership_drift")
			if calls != 3 {
				t.Fatal(calls)
			}
			h.check(stationLinks, "1")
			h.check("SELECT count(*) FROM applied_commands", "0")
			h.check("SELECT count(*) FROM command_ack_outbox", "0")
		}
	}
}

func TestSyncStationCommandLink(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := h.leased(stationItem)
	h.submit(cmd, "")
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='done'")
	for _, tc := range []struct{ change, hold string }{
		{"linked=0", "link_inactive"},
		{"linked=1,gateway_device_eui='0016C001F1000002'", "link_gateway_transition"},
		{"gateway_device_eui='0016C001F1000001',link_attempt_json='{}'", "link_in_progress"},
	} {
		h.b.historyExec(t, "UPDATE sync_link_state SET "+tc.change)
		h.submit(cmd, tc.hold)
		h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "0")
	}
}

func TestSyncStationCommandType(t *testing.T) {
	for _, prior := range []bool{false, true} {
		h := stationFixture(newStationUnclaim(t, stationPair))
		cmd := h.leased(stationItem)
		if prior {
			h.submit(cmd, "")
		}
		h.a.afterDiscovery = func() { h.b.historyExec(t, "UPDATE devices SET type_id='KIWI_SENSOR' WHERE name='Station'") }
		if prior {
			if h.submit(cmd, "") != stationApplied {
				t.Fatal("replay after discovery")
			}
		} else {
			h.submit(cmd, "type_changed_or_missing")
			h.check("SELECT count(*) FROM applied_commands", "0")
		}
	}
}

func TestSyncStationCommandCorrupt(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := h.leased(stationItem)
	h.submit(cmd, "")
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='done'")
	h.submit(h.leased(strings.Replace(stationItem, `"syncVersion":2`, `"syncVersion":2,"extra":true`, 1)), "command_id_binding_conflict")
	h.b.historyExec(t, "CREATE TEMP TABLE saved_marker AS SELECT * FROM applied_commands")
	for _, change := range []string{"originator='local'", "command_type='OTHER'", "binding_hash=NULL", "result_detail='{'", "result_detail='{}'", "result_detail=json_set(result_detail,'$.commandId',95)", "result_detail=json_set(result_detail,'$.eventUuid','other')", "result='IN_PROGRESS'"} {
		h.b.historyExec(t, "UPDATE applied_commands SET "+change)
		h.submit(cmd, "command_id_binding_conflict")
		h.b.historyExec(t, "UPDATE applied_commands SET (originator,command_type,binding_hash,result_detail,result)=(SELECT originator,command_type,binding_hash,result_detail,result FROM saved_marker)")
	}
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncStationCommandPending(t *testing.T) {
	for _, rows := range [][]string{{stationApplied}, {stationApplied + " "}, {stationApplied, stationApplied}} {
		h := stationFixture(newStationUnclaim(t, stationPair))
		for _, body := range rows {
			h.queueAck("94", body, 3)
		}
		cmd := h.leased(stationItem)
		if len(rows) == 1 && rows[0] == stationApplied {
			h.submit(cmd, "")
			h.check(stationLinks, "0")
		} else {
			h.submit(cmd, "ack_outbox_binding_conflict")
			h.check(stationLinks, "1")
			h.check("SELECT count(*) FROM applied_commands", "0")
			h.check("SELECT count(*) FROM sync_outbox", "0")
		}
		h.check("SELECT count(*) FROM command_ack_outbox WHERE retry_count=3 AND created_at='2026-01-01'", fmt.Sprint(len(rows)))
	}
}

func TestSyncStationCommandRollback(t *testing.T) {
	for _, fault := range []string{
		"AFTER INSERT ON sync_outbox WHEN NEW.op='DEVICE_UNCLAIMED' BEGIN DELETE FROM sync_outbox WHERE event_uuid=NEW.event_uuid; END",
		"AFTER INSERT ON applied_commands BEGIN DELETE FROM applied_commands; END",
		"BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'test'); END",
		"AFTER INSERT ON command_ack_outbox BEGIN DELETE FROM command_ack_outbox; END",
	} {
		h := stationFixture(stationPolicyRig(t))
		h.b.historyExec(t, "CREATE TEMP TRIGGER fault "+fault)
		h.submit(h.leased(stationItem), "*")
		h.check(stationLinks, "2")
		h.check(stationState, `[8,"prior"]`)
		h.check(stationRow, `[1,1,1,"0016C001F1000001"]`)
		h.check("SELECT enabled FROM irrigation_policies", "1")
		for _, table := range []string{"applied_commands", "command_ack_outbox", "valve_schedule_pushes", "sync_outbox"} {
			h.check("SELECT count(*) FROM "+table, "0")
		}
	}
}

func TestSyncStationCommandProtected(t *testing.T) {
	h := stationFixture(newStationUnclaim(t, stationPair))
	cmd := h.leased(stationItem)
	body := h.submit(cmd, "")
	ctx := t.Context()
	before := jwrDB(t, h.b, "SELECT total_changes()")
	if err := h.b.applyUnclaimCommand(ctx, cmd, h.a.scheduleCommandAdapter, func(jsvalue.Value) { t.Fatal("ordinary mutation") }); !errors.Is(err, errUnclaimStation) {
		t.Fatal(err)
	}
	a := unclaimCleanupAdapter{scheduleCommandAdapter: h.a.scheduleCommandAdapter, cancel: func(string) (jsvalue.Value, error) { t.Fatal("cancel"); return jsvalue.Value{}, nil }, clear: func(string, jsvalue.Value) (jsvalue.Value, error) { t.Fatal("clear"); return jsvalue.Value{}, nil }}
	if err := h.b.applyUnclaimCleanup(ctx, cmd, a); !errors.Is(err, errUnclaimStation) {
		t.Fatal(err)
	}
	if err := h.b.queueRecordedAck(ctx, jsvalue.Str(body), ackQueueAdapter{now: h.commandClock, record: func(string) { t.Fatal("generic ACK") }}); !errors.Is(err, errAckProtected) {
		t.Fatal(err)
	}
	h.check("SELECT total_changes()", before)
	if len(h.bodies) != 1 {
		t.Fatal("extra ACK")
	}
}
