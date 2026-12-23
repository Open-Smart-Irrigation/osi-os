package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

type unclaimRig struct {
	*cycleRig
	adapter         scheduleCommandAdapter
	mutations, acks []jsvalue.Value
}

func newUnclaimRig(t *testing.T, managed bool) *unclaimRig {
	t.Helper()
	h := &unclaimRig{cycleRig: membershipRig(t, managed)}
	h.adapter = scheduleCommandAdapter{gateway: " 0016c001f1000001 ", now: h.commandClock, record: func(msg jsvalue.Value) {
		h.unlocked()
		jwrWant(t, msg, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, msg, "1", "qos")
		ack := msg.Get("payload")
		if ack.Kind != jsvalue.Object || jwrDB(t, h.b, queuePending, ack.Get("commandId").MustString()) != rainJSON(ack) {
			t.Fatal("record differs from pending ACK")
		}
		h.acks = append(h.acks, ack)
	}}
	return h
}

func (h *unclaimRig) unlocked() {
	h.t.Helper()
	if !h.b.writes.TryLock() {
		h.t.Fatal("write gate held")
	}
	h.b.writes.Unlock()
	if writerTail(&h.b.valves, membershipValve) != nil {
		h.t.Fatal("valve held")
	}
}

func (h *unclaimRig) snapshot(v jsvalue.Value) {
	h.unlocked()
	h.check("SELECT count(*) FROM applied_commands a JOIN command_ack_outbox q ON q.command_id=a.command_id AND q.payload_json=a.result_detail WHERE a.result='APPLIED' AND q.delivered_at IS NULL", fmt.Sprint(len(h.mutations)+1))
	jwrWant(h.t, v, "null", "device", "user_id")
	jwrWant(h.t, v, "null", "device", "irrigation_zone_id")
	h.mutations = append(h.mutations, v)
}

func unclaimItem(id int, payload string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":"UNCLAIM_DEVICE","eventUuid":"evt","aggregateType":"DEVICE","effectKey":"ordinary","payload":%s}`, id, payload)
}

func (h *unclaimRig) deliver(raw, result string) jsvalue.Value {
	h.t.Helper()
	cmd := flagsPoll(h.t, h.cycleRig, raw)
	n := len(h.acks)
	if err := h.b.applyUnclaimCommand(h.t.Context(), cmd, h.adapter, h.snapshot); err != nil || len(h.acks) != n+1 {
		h.t.Fatal(err, len(h.acks))
	}
	ack := h.acks[n]
	jwrWant(h.t, ack, fmt.Sprintf("%q", result), "result")
	return ack
}

func TestSyncUnclaimCommandSensor(t *testing.T) {
	h := newUnclaimRig(t, false)
	raw := `{"command_id":91,"command_type":" unclaim_device ","eventUuid":"evt","aggregateType":"DEVICE","appliedSyncVersion":99,"effectKey":"outer","payload":{"device_eui":"a840410000000004","devEui":"ignored","gateway_device_eui":"0016C001F1000001","applied_sync_version":"5","syncVersion":3,"effect_key":"inner"}}`
	ack := h.deliver(raw, "APPLIED")
	jwrWant(t, ack, `{"commandId":91,"eventUuid":"evt","aggregateType":"DEVICE","aggregateKey":"a840410000000004","commandType":"UNCLAIM_DEVICE","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":5,"appliedSyncVersion":5,"duplicate":false,"reason":null,"detail":null,"valveCleanup":{"outcome":"not_applicable","reason":"not_a_valve","attempted":false,"device_eui":"A840410000000004","schedules_cleared":null,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":false,"plan_clear_confirmed":false,"final":true}}`)
	h.check(unclaimFreeRow, `[null,null,"0016C001F1000001",5]`)
	h.check("SELECT result_detail FROM applied_commands WHERE device_eui='"+membershipFree+"' AND effect_key='outer'", rainJSON(ack))
	h.check("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_UNCLAIMED' AND sync_version=5", "1")
	if len(h.mutations) != 1 {
		t.Fatal("missing snapshot")
	}
}

func TestSyncUnclaimCommandValve(t *testing.T) {
	h := newUnclaimRig(t, true)
	ack := h.deliver(unclaimItem(91, unclaimValve), "APPLIED")
	jwrWant(t, ack, "null", "appliedSyncVersion")
	jwrWant(t, ack, `"valve_cleanup_clearing_scheduled"`, "reason")
	jwrWant(t, ack.Get("valveCleanup"), `{"outcome":"clearing_scheduled","reason":null,"attempted":true,"device_eui":"A840410000000001","schedules_cleared":1,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":true,"plan_clear_confirmed":false,"final":false}`)
	if len(h.mutations) != 1 {
		t.Fatal("mutation count")
	}
	unclaimPending(t, h.cycleRig, h.mutations[0])
	h.check("SELECT result_detail FROM applied_commands", rainJSON(ack))
	h.check("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_UNCLAIMED' AND delivered_at IS NULL", "1")
	h.check("SELECT decision_reason FROM irrigation_occurrences", "device_unclaimed")
}

// #877: without a stored schedule the removal is the scheduler deactivate
// alone, so the outcome is clearing_scheduled.
func TestSyncUnclaimCommandNoPlan(t *testing.T) {
	h := newUnclaimRig(t, false)
	ack := h.deliver(unclaimItem(91, `{"dev_eui":"A840410000000001","sync_version":4}`), "APPLIED")
	jwrWant(t, ack, `"valve_cleanup_clearing_scheduled"`, "detail")
	jwrWant(t, ack, "false", "valveCleanup", "final")
	jwrWant(t, ack, "0", "valveCleanup", "schedules_cleared")
	jwrWant(t, ack, "true", "valveCleanup", "may_still_hold_plan")
	h.check("SELECT group_concat(purpose||':'||fport||':'||payload_hex) FROM valve_schedule_pushes", "SCHEDULER_STATUS:21:32")
}

func TestSyncUnclaimCommandReplay(t *testing.T) {
	h := newUnclaimRig(t, true)
	raw := unclaimItem(91, `{"deviceEui":"A840410000000001","syncVersion":8}`)
	first := h.deliver(raw, "APPLIED")
	count := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
	jwrWant(t, h.deliver(unclaimItem(91, unclaimFree), "APPLIED"), rainJSON(first))
	h.check(unclaimFreeRow, `[1,null,"0016C001F1000001",1]`)
	second := h.deliver(strings.Replace(raw, ":91,", ":92,", 1), "APPLIED")
	jwrWant(t, second, "false", "duplicate")
	// #877: the same-version replay keeps the pending removal.
	jwrWant(t, second, "true", "valveCleanup", "final")
	jwrWant(t, second, `"clearing_scheduled"`, "valveCleanup", "outcome")
	jwrWant(t, second, "true", "valveCleanup", "may_still_hold_plan")
	jwrWant(t, second, "0", "valveCleanup", "clearing_downlinks_sent")
	h.check("SELECT count(*) FROM applied_commands WHERE effect_key='ordinary'", "2")
	h.check("SELECT count(*) FROM sync_outbox", count)
	if len(h.mutations) != 1 {
		t.Fatal("repeated intent")
	}
}

func TestSyncUnclaimCommandDistinct(t *testing.T) {
	h := newUnclaimRig(t, false)
	for i, body := range []string{unclaimFree, unclaimSource} {
		h.deliver(unclaimItem(91+i, body), "APPLIED")
	}
	h.check("SELECT count(*) FROM applied_commands WHERE effect_key='ordinary'", "2")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='DEVICE_UNCLAIMED'", "2")
	if len(h.mutations) != 2 {
		t.Fatal("effect deduplicated")
	}
}

func TestSyncUnclaimCommandRefused(t *testing.T) {
	h := newUnclaimRig(t, false)
	for i, tc := range []struct{ body, reason, cleanup string }{
		{`{"deviceEui":"A840410000000004","gatewayDeviceEui":"0016C001F1000002"}`, "gateway_mismatch", "gateway_mismatch"},
		{`{"deviceEui":"missing"}`, "device_not_found", "not_found"},
		{`{"devEui":"A840410000000004","syncVersion":0}`, "stale_sync_version", "stale_sync_version"},
		{`{"devEui":"A840410000000004","syncVersion":1}`, "version_conflict", "version_conflict"},
	} {
		ack := h.deliver(unclaimItem(i+91, tc.body), "REJECTED_PERMANENT")
		jwrWant(t, ack, fmt.Sprintf("%q", tc.reason), "reason")
		jwrWant(t, ack, fmt.Sprintf("%q", tc.cleanup), "valveCleanup", "reason")
		outcome := "not_attempted"
		if tc.cleanup == "not_found" {
			outcome = "not_applicable"
		}
		jwrWant(t, ack, fmt.Sprintf("%q", outcome), "valveCleanup", "outcome")
		jwrWant(t, ack, "true", "valveCleanup", "final")
	}
	h.check("SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT'", "4")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	if len(h.mutations) != 0 {
		t.Fatal("refused mutation")
	}
}

func TestSyncUnclaimCommandAdmission(t *testing.T) {
	h := newUnclaimRig(t, false)
	raw := unclaimItem(91, unclaimFree)
	for _, item := range []string{unclaimItem(0, unclaimFree), strings.Replace(raw, "UNCLAIM_DEVICE", "UPSERT_DEVICE_FLAGS", 1), unclaimItem(91, `{"syncVersion":-1}`), unclaimItem(91, `{"appliedSyncVersion":1.2}`), unclaimItem(91, `{"sync_version":"9007199254740992"}`)} {
		if h.b.applyUnclaimCommand(t.Context(), flagsPoll(t, h.cycleRig, item), h.adapter, h.snapshot) == nil {
			t.Fatal("admitted", item)
		}
	}
	cmd := flagsPoll(t, h.cycleRig, raw)
	if h.b.applyUnclaimCommand(t.Context(), cmd, h.adapter, nil) == nil {
		t.Fatal("missing recorder")
	}
	h.adapter.gateway = "UNKNOWN"
	if h.b.applyUnclaimCommand(t.Context(), cmd, h.adapter, h.snapshot) == nil {
		t.Fatal("gateway")
	}
	h.silent()
}

func (h *unclaimRig) silent() {
	h.t.Helper()
	if len(h.acks)+len(h.mutations) != 0 {
		h.t.Fatal("unexpected recording")
	}
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check(unclaimFreeRow, `[1,null,"0016C001F1000001",1]`)
}

func TestSyncUnclaimCommandStation(t *testing.T) {
	h := newUnclaimRig(t, false)
	raw := unclaimItem(91, unclaimFree)
	mixed := strings.Replace(raw, `"payload"`, `"aggregateKey":" a840410000000003 ","payload"`, 1)
	for _, item := range []string{mixed, unclaimItem(91, `{"deviceEui":"A840410000000003"}`), unclaimItem(91, `{"dev_eui":"A840410000000003"}`)} {
		err := h.b.applyUnclaimCommand(t.Context(), flagsPoll(t, h.cycleRig, item), h.adapter, h.snapshot)
		if !errors.Is(err, errUnclaimStation) {
			t.Fatal(err)
		}
	}
	h.silent()
	h.deliver(raw, "APPLIED")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	if !errors.Is(h.b.applyUnclaimCommand(t.Context(), flagsPoll(t, h.cycleRig, mixed), h.adapter, h.snapshot), errUnclaimStation) {
		t.Fatal("station replay")
	}
	h.check("SELECT total_changes()", before)
	if len(h.acks) != 1 {
		t.Fatal("unexpected replay")
	}
}

func TestSyncUnclaimCommandStationDrift(t *testing.T) {
	h := newUnclaimRig(t, false)
	h.adapter.afterDiscovery = func() {
		h.b.historyExec(t, "UPDATE devices SET type_id='SENSECAP_S2120' WHERE deveui='"+membershipFree+"'")
	}
	err := h.b.applyUnclaimCommand(t.Context(), flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimFree)), h.adapter, h.snapshot)
	if !errors.Is(err, errUnclaimStation) {
		t.Fatal(err)
	}
	h.check("SELECT user_id FROM devices WHERE deveui='"+membershipFree+"'", "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	if len(h.acks)+len(h.mutations) != 0 {
		t.Fatal("station recording")
	}
}

func TestSyncUnclaimCommandOwners(t *testing.T) {
	h := newUnclaimRig(t, false)
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,binding_hash) VALUES('91','owner','OTHER','then','APPLIED','bound')`)
	for _, want := range []error{errAckProtected, errScheduleOwner} {
		if want == errScheduleOwner {
			h.b.historyExec(t, "UPDATE applied_commands SET binding_hash=NULL,result='IN_PROGRESS'")
		}
		cmd := flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimFree))
		before := jwrDB(t, h.b, "SELECT total_changes()")
		if err := h.b.applyUnclaimCommand(t.Context(), cmd, h.adapter, h.snapshot); !errors.Is(err, want) {
			t.Fatal(err)
		}
		h.check("SELECT total_changes()", before)
	}
	if len(h.acks)+len(h.mutations) != 0 {
		t.Fatal("owner recording")
	}
}

func TestSyncUnclaimCommandDrift(t *testing.T) {
	for _, limit := range []int{1, 3} {
		h := newUnclaimRig(t, false)
		calls := 0
		h.adapter.afterDiscovery = func() {
			calls++
			if calls <= limit {
				h.b.historyExec(t, fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES ('A84041000000001%d','Extra%d','STREGA_VALVE',1,1,'a','a')`, calls, calls))
			}
		}
		if limit == 1 {
			h.deliver(unclaimItem(91, unclaimSource), "APPLIED")
			if calls != 2 {
				t.Fatal(calls)
			}
		} else {
			ack := h.deliver(unclaimItem(91, unclaimSource), "FAILED_RETRYABLE")
			jwrWant(t, ack, `"detach_not_applied"`, "valveCleanup", "reason")
			if calls != 3 || len(h.mutations) != 0 {
				t.Fatal(calls)
			}
			h.check("SELECT count(*) FROM applied_commands", "0")
			h.check("SELECT user_id FROM devices WHERE deveui='"+membershipSensor+"'", "1")
		}
	}
}

// f7466016 answers a driver error with its own text, here "SQLITE_CONSTRAINT:
// private driver detail". The Go edge keeps that text out of the ACK on
// purpose; everything else about the answer and the rollback is the same.
func TestSyncUnclaimCommandRollback(t *testing.T) {
	h := newUnclaimRig(t, true)
	h.b.historyExec(t, `CREATE TEMP TRIGGER unclaim_ack_abort BEFORE INSERT ON command_ack_outbox WHEN json_extract(NEW.payload_json,'$.result')='APPLIED' BEGIN SELECT RAISE(ABORT,'private driver detail'); END`)
	raw := unclaimItem(91, unclaimValve)
	ack := h.deliver(raw, "FAILED_RETRYABLE")
	jwrWant(t, ack, `"lifecycle_retryable"`, "reason")
	jwrWant(t, ack, `"detach_not_applied"`, "valveCleanup", "reason")
	if strings.Contains(rainJSON(ack), "private") || len(h.mutations) != 0 {
		t.Fatal("failed mutation leaked")
	}
	for _, table := range []string{"valve_schedule_pushes", "applied_commands", "sync_outbox", "valve_settings"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	h.check("SELECT enabled FROM irrigation_policies", "1")
	h.check("SELECT enabled FROM valve_schedules", "1")
	h.check("SELECT state FROM irrigation_occurrences", "PENDING")
	h.check("SELECT user_id FROM devices WHERE deveui='"+membershipValve+"'", "1")
	h.b.historyExec(t, "DROP TRIGGER unclaim_ack_abort")
	h.deliver(raw, "APPLIED")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncUnclaimCommandPrecedence(t *testing.T) {
	h := newUnclaimRig(t, false)
	raw := `{"commandId":91,"commandType":"UNCLAIM_DEVICE","appliedSyncVersion":99,"payload":{"deviceEui":null,"device_eui":"ignored","devEui":"A840410000000004","appliedSyncVersion":null,"sync_version":6}}`
	ack := h.deliver(raw, "APPLIED")
	jwrWant(t, ack, "6", "requestedSyncVersion")
	h.check(unclaimFreeRow, `[null,null,"0016C001F1000001",6]`)
}

func TestSyncUnclaimCommandNoAck(t *testing.T) {
	h := newUnclaimRig(t, false)
	h.b.historyExec(t, `CREATE TEMP TRIGGER unclaim_all_abort BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'synthetic queue failure'); END`)
	cmd := flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimFree))
	if err := h.b.applyUnclaimCommand(t.Context(), cmd, h.adapter, h.snapshot); err == nil {
		t.Fatal("missing queue failure")
	}
	h.silent()
	h.check("SELECT count(*) FROM sync_outbox", "0")
}
