package main

import (
	"errors"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const unclaimValve = `{"deviceEui":"A840410000000001"}`
const unclaimSource = `{"deviceEui":"A840410000000002"}`
const unclaimFree = `{"deviceEui":"A840410000000004"}`
const unclaimFreeRow = `SELECT json_array(user_id,irrigation_zone_id,gateway_device_eui,sync_version) FROM devices WHERE deveui='A840410000000004'`

// Only the disposable fixture invokes the transaction. No transport or ACK.
func runUnclaim(t *testing.T, h *cycleRig, raw string, held map[string]struct{}) (jsvalue.Value, error) {
	t.Helper()
	input := jwoTestParse(t, raw)
	ctx := t.Context()
	h.b.writes.RLock()
	defer h.b.writes.RUnlock()
	unlock, err := h.b.valves.lockPolicy(ctx, held)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer unlock()
	var out jsvalue.Value
	err = h.b.db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
		defer jsvalue.CatchConversion(&e)
		out, e = applyDeviceUnclaimTx(ctx, tx, input, h.commandClock(), held)
		return e
	})
	return out, err
}

func unclaimApply(t *testing.T, h *cycleRig, raw, code string) jsvalue.Value {
	t.Helper()
	out, err := runUnclaim(t, h, raw, map[string]struct{}{membershipValve: {}})
	if code == "" {
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
	return refusal.details
}

func TestSyncDeviceUnclaimFence(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
	unclaimApply(t, h, `{"syncVersion":-1}`, "link_in_progress")
	h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json=NULL")
	unclaimApply(t, h, `{"deviceEui":" "}`, "invalid_device_eui")
	unclaimApply(t, h, `{"deviceEui":"missing"}`, "device_not_found")
	unclaimApply(t, h, `{"deviceEui":"A840410000000003"}`, "device_type_changed")
	unclaimApply(t, h, `{"deviceEui":"A840410000000004","requireOwner":true,"actor":{"user_id":2}}`, "device_not_found")
	h.check(unclaimFreeRow, `[1,null,"0016C001F1000001",1]`)
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.b.historyExec(t, "UPDATE devices SET deleted_at='gone' WHERE deveui='"+membershipFree+"'")
	unclaimApply(t, h, unclaimFree, "device_not_found")
}

func TestSyncDeviceUnclaimZoneless(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, `INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000004','2026-01-01 00:00:00',22)`)
	v := unclaimApply(t, h, `{"device_eui":" a840410000000004 ","requireOwner":true,"actor":{"user_id":1}}`, "")
	h.check(unclaimFreeRow, "[null,null,null,2]")
	h.check("SELECT swt_1=22 FROM device_data WHERE deveui='"+membershipFree+"'", "1")
	jwrWant(t, v, `"Free"`, "device", "name")
	jwrWant(t, v, "null", "device", "deleted_at")
	jwrWant(t, v, `"2026-01-02T12:00:00.000Z"`, "device", "updated_at")
	jwrWant(t, v, "[]", "clears")
	unclaimApply(t, h, unclaimFree, "")
	h.check(unclaimFreeRow, "[null,null,null,3]")
}

func TestSyncDeviceUnclaimVersion(t *testing.T) {
	h := membershipRig(t, false)
	for _, raw := range []string{"-1", "1.25", "9007199254740992", `"bad"`} {
		unclaimApply(t, h, `{"deveui":"A840410000000004","syncVersion":`+raw+`}`, "invalid_sync_version")
	}
	details := unclaimApply(t, h, `{"deveui":"A840410000000004","syncVersion":0}`, "stale_sync_version")
	jwrWant(t, details, "1", "current_sync_version")
	jwrWant(t, details, "0", "requested_sync_version")
	unclaimApply(t, h, `{"deveui":"A840410000000004","syncVersion":1,"gatewayDeviceEui":"0016C001F1000001"}`, "version_conflict")
	unclaimApply(t, h, `{"deveui":"A840410000000004","syncVersion":"8","appliedSyncVersion":10,"gatewayDeviceEui":"0016C001F1000002"}`, "")
	h.check(unclaimFreeRow, `[null,null,"0016C001F1000002",8]`)
	unclaimApply(t, h, `{"deveui":"A840410000000004","syncVersion":null,"appliedSyncVersion":10}`, "")
	h.check(unclaimFreeRow, "[null,null,null,10]")
}

func TestSyncDeviceUnclaimReplay(t *testing.T) {
	h := membershipRig(t, false)
	raw := `{"deviceEui":"A840410000000004","gateway_device_eui":"0016C001F1000001","syncVersion":4}`
	unclaimApply(t, h, raw, "")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	out := unclaimApply(t, h, strings.Replace(raw, "0016C", "0016c", 1), "")
	jwrWant(t, out, "true", "replayed")
	jwrWant(t, out, "[]", "changed_policies")
	unclaimApply(t, h, strings.Replace(raw, "0016C", "0017C", 1), "version_conflict")
	h.check("SELECT total_changes()", before)
	h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=1 WHERE deveui='"+membershipFree+"'")
	unclaimApply(t, h, raw, "version_conflict")
}

func TestSyncDeviceUnclaimOutbox(t *testing.T) {
	h := membershipRig(t, false)
	unclaimApply(t, h, unclaimSource, "")
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	stored := jwrDB(t, h.b, `SELECT payload_json FROM sync_outbox WHERE op='DEVICE_UNCLAIMED' AND aggregate_type='DEVICE' AND aggregate_key='A840410000000002' AND sync_version=2`)
	data, ids, err := buildOutboxBatch(t.Context(), h.b.db, outboxPeer{gateway: jwrTestGateway}, false, h.now)
	if err != nil || len(ids.List) != 1 {
		t.Fatal("batch", err)
	}
	event := jwoTestParse(t, string(data)).Get("events").List[0]
	jwrWant(t, event, `"DEVICE_UNCLAIMED"`, "op")
	jwrWant(t, event, rainJSON(jwoTestParse(t, stored)), "payload")
	for _, k := range []string{"claimed_user_uuid", "claimed_by_username", "zone_uuid"} {
		jwrWant(t, event, "null", "payload", k)
	}
	jwrWant(t, event, `"0016C001F1000001"`, "payload", "gateway_device_eui")
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	unclaimApply(t, h, unclaimFree, "")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL", "1")
	for _, table := range []string{"applied_commands", "sync_inbox", "command_ack_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func unclaimPending(t *testing.T, h *cycleRig, v jsvalue.Value) {
	t.Helper()
	clears := v.Get("clears").List
	if len(clears) != 1 {
		t.Fatal(rainJSON(v))
	}
	jwrWant(t, clears[0], "true", "pending")
	jwrWant(t, clears[0], `"A840410000000001"`, "device_eui")
	h.check(`SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings WHERE device_eui='A840410000000001'`, clears[0].Get("revision").MustString())
	h.check("SELECT count(*)>0 AND count(*)=sum(state='QUEUED') FROM valve_schedule_pushes", "1")
}

func TestSyncDeviceUnclaimSource(t *testing.T) {
	h := membershipRig(t, true)
	v := unclaimApply(t, h, unclaimSource, "")
	jwrWant(t, v, "0", "schedules_cleared")
	jwrWant(t, v, `["33333333-3333-4333-8333-333333333333"]`, "changed_policies")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
	h.check("SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:source_unclaimed")
	h.check("SELECT count(*) FROM valve_schedules WHERE enabled=1 AND deleted_at IS NULL AND sync_version=0", "1")
	unclaimPending(t, h, v)
}

func TestSyncDeviceUnclaimValve(t *testing.T) {
	h := membershipRig(t, true)
	historyRun(t, h.b, strings.Replace(editWeekly, "06:00", "09:00", 1), strings.Replace(editOnce, editID, membershipSouth, 1),
		"UPDATE valve_schedules SET deleted_at='old',enabled=0,sync_version=5 WHERE schedule_uuid='"+membershipSouth+"'", "DELETE FROM sync_outbox")
	v := unclaimApply(t, h, unclaimValve, "")
	jwrWant(t, v, "2", "schedules_cleared")
	h.check("SELECT count(*) FROM valve_schedules WHERE enabled=0 AND deleted_at='2026-01-02T12:00:00.000Z' AND sync_version=1", "2")
	h.check("SELECT count(*) FROM valve_schedules WHERE deleted_at='old' AND sync_version=5", "1")
	h.check("SELECT state||':'||decision_reason FROM irrigation_occurrences", "SKIPPED:device_unclaimed")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
	h.check(`SELECT json_array_length(conditional_control_json,'$.lifecycle_clear.retired_schedules') FROM valve_settings`, "2")
	unclaimPending(t, h, v)
}

func TestSyncDeviceUnclaimSupersede(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, editOnce, "UPDATE devices SET irrigation_zone_id=NULL WHERE deveui='"+membershipValve+"'")
	first := unclaimApply(t, h, unclaimValve, "")
	jwrWant(t, first, "1", "schedules_cleared")
	unclaimPending(t, h, first)
	h.check("SELECT group_concat(purpose||':'||fport||':'||payload_hex) FROM (SELECT * FROM valve_schedule_pushes ORDER BY rowid LIMIT 2)",
		"SCHEDULER_STATUS:21:32,WEEKDAY_PLAN:14:"+strings.Repeat("FF", 24))
	count := jwrDB(t, h.b, "SELECT count(*) FROM valve_schedule_pushes")
	revision := jwrDB(t, h.b, "SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings")
	// #877: a second unclaim of the detached valve keeps the pending
	// removal: no new frames, the same revision, nothing superseded.
	second := unclaimApply(t, h, unclaimValve, "")
	jwrWant(t, second, "[]", "clears")
	jwrWant(t, second, "true", "preservedRemoval")
	h.check("SELECT count(*) FROM valve_schedule_pushes", count)
	h.check(`SELECT json_extract(conditional_control_json,'$.mode')||':'||json_extract(conditional_control_json,'$.lifecycle_clear.state')||':'||json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings`,
		"LIFECYCLE_CLEAR:PENDING:"+revision)
	// Once the removal is no longer pending, a repeat invalidates as before.
	h.b.historyExec(t, `UPDATE valve_settings SET conditional_control_json=json_set(conditional_control_json,'$.readiness.state','READY')`)
	third := unclaimApply(t, h, unclaimValve, "")
	jwrWant(t, third, "false", "preservedRemoval")
	h.check(`SELECT json_extract(conditional_control_json,'$.mode')||':'||json_extract(conditional_control_json,'$.lifecycle_clear.state') FROM valve_settings`, "FIXED:SUPERSEDED")
}

// #877: a valve with no stored schedule may still hold a program; its
// removal is the scheduler deactivate alone.
func TestSyncDeviceUnclaimNoPlan(t *testing.T) {
	h := membershipRig(t, false)
	v := unclaimApply(t, h, unclaimValve, "")
	unclaimPending(t, h, v)
	jwrWant(t, v, "0", "schedules_cleared")
	h.check("SELECT group_concat(purpose||':'||fport||':'||payload_hex||':'||state) FROM valve_schedule_pushes", "SCHEDULER_STATUS:21:32:QUEUED")
	h.check(`SELECT json_extract(conditional_control_json,'$.mode')||':'||json_array_length(conditional_control_json,'$.required_push_ids') FROM valve_settings`, "LIFECYCLE_CLEAR:1")
}

func TestSyncDeviceUnclaimDrift(t *testing.T) {
	h := membershipRig(t, true)
	const other = "A840410000000005"
	historyRun(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000005','Other','STREGA_VALVE',1,1,'a','a')`, strings.Replace(editWeekly, membershipValve, other, 1), "DELETE FROM sync_outbox")
	_, err := runUnclaim(t, h, unclaimValve, map[string]struct{}{membershipValve: {}})
	var drift *membershipDrift
	if !errors.As(err, &drift) {
		t.Fatal(err)
	}
	if _, ok := drift.required[other]; !ok {
		t.Fatal(drift.required)
	}
	h.check("SELECT count(*) FROM sync_outbox", "0")
	v, err := runUnclaim(t, h, unclaimValve, drift.required)
	if err != nil {
		t.Fatal(err)
	}
	unclaimPending(t, h, v)
	h.check("SELECT count(*) FROM valve_schedules WHERE device_eui='"+other+"' AND enabled=1 AND deleted_at IS NULL", "1")
	h.check("SELECT user_id FROM devices WHERE deveui='"+other+"'", "1")
}

func TestSyncDeviceUnclaimRollback(t *testing.T) {
	h := membershipRig(t, true)
	h.b.historyExec(t, `CREATE TEMP TRIGGER unclaim_abort BEFORE INSERT ON valve_schedule_pushes BEGIN SELECT RAISE(ABORT,'synthetic clear failure'); END`)
	if _, err := runUnclaim(t, h, unclaimValve, map[string]struct{}{membershipValve: {}}); err == nil || !strings.Contains(err.Error(), "synthetic clear failure") {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM devices WHERE user_id=1 AND irrigation_zone_id=1 AND sync_version=1 AND deveui='"+membershipValve+"'", "1")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "1:1")
	h.check("SELECT state FROM irrigation_occurrences", "PENDING")
	h.check("SELECT count(*) FROM valve_schedules WHERE enabled=1 AND deleted_at IS NULL AND sync_version=0", "1")
	for _, table := range []string{"valve_schedule_pushes", "sync_outbox", "valve_settings"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncDeviceUnclaimPostDrift(t *testing.T) {
	h := membershipRig(t, true)
	historyRun(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000005','Other','STREGA_VALVE',1,2,'a','a')`,
		`CREATE TEMP TRIGGER unclaim_move AFTER UPDATE OF user_id ON devices WHEN NEW.user_id IS NULL BEGIN UPDATE devices SET irrigation_zone_id=2 WHERE deveui=NEW.deveui; END`,
		"DELETE FROM sync_outbox")
	_, err := runUnclaim(t, h, unclaimSource, map[string]struct{}{membershipValve: {}})
	var drift *membershipDrift
	if !errors.As(err, &drift) {
		t.Fatal(err)
	}
	if _, ok := drift.required["A840410000000005"]; !ok {
		t.Fatal(drift.required)
	}
	h.check("SELECT count(*) FROM devices WHERE user_id=1 AND irrigation_zone_id=1 AND deveui='"+membershipSensor+"'", "1")
	h.check("SELECT enabled FROM irrigation_policies", "1")
	h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}
