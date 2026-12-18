package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const legacyInsert = `{"zoneId":1,"syncVersion":4,"patch":{"trigger_metric":"SWT_AVG","threshold_kpa":23.5,"duration_minutes":12,"enabled":true}}`
const legacyRowSQL = `SELECT json_array(trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version) FROM irrigation_schedules WHERE irrigation_zone_id=1`

// Only the disposable harness acquires writers and opens a transaction.
// The next slice can call the same core inside a command ledger transaction.
func runLegacySchedule(t *testing.T, h *cycleRig, raw string, held map[string]struct{}) (jsvalue.Value, error) {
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
		out, e = applyLegacyScheduleTx(ctx, tx, input, h.commandClock(), held)
		return e
	})
	return out, err
}

func legacyApply(t *testing.T, h *cycleRig, raw, code string) jsvalue.Value {
	t.Helper()
	out, err := runLegacySchedule(t, h, raw, map[string]struct{}{membershipValve: {}})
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

func TestSyncLegacyScheduleZone(t *testing.T) {
	h := membershipRig(t, false)
	legacyApply(t, h, `{"zoneId":null,"zoneUuid":"`+jwrZoneA+`"}`, "zone_not_found")
	legacyApply(t, h, `{"zoneUuid":"missing"}`, "zone_not_found")
	h.b.historyExec(t, "UPDATE irrigation_zones SET deleted_at='gone' WHERE id=2")
	legacyApply(t, h, `{"zoneId":2}`, "zone_not_found")
	legacyApply(t, h, `{"zoneUuid":"`+jwrZoneB+`"}`, "zone_not_found")
	v := legacyApply(t, h, `{"zoneId":" 01 ","zoneUuid":"`+jwrZoneB+`","patch":{"trigger_metric":"SWT_1","threshold_kpa":10}}`, "")
	jwrWant(t, v, `["`+membershipValve+`"]`, "valve_euis")
	h.check("SELECT count(*) FROM irrigation_schedules WHERE irrigation_zone_id=1 AND trigger_metric='SWT_1' AND threshold_kpa=10 AND duration_minutes=0 AND enabled=0 AND response_mode='proportional' AND sync_version=1", "1")
}

func TestSyncLegacyScheduleFence(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, `UPDATE sync_link_state SET link_attempt_json='{}'`)
	legacyApply(t, h, `{"zoneId":999,"syncVersion":-1}`, "link_in_progress")
	h.b.historyExec(t, `UPDATE sync_link_state SET link_attempt_json=NULL`)
	for _, bad := range []string{"-1", "1.2", "9007199254740992", `"bad"`} {
		legacyApply(t, h, `{"zoneId":1,"syncVersion":`+bad+`}`, "invalid_sync_version")
	}
	legacyApply(t, h, `{"zoneId":1,"syncVersion":0}`, "version_conflict")
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncLegacyScheduleOutbox(t *testing.T) {
	h := membershipRig(t, false)
	v := legacyApply(t, h, legacyInsert, "")
	jwrWant(t, v, "false", "managed")
	jwrWant(t, v, "4", "schedule", "sync_version")
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	stored := jwrDB(t, h.b, `SELECT payload_json FROM sync_outbox WHERE aggregate_type='SCHEDULE' AND aggregate_key='`+jwrZoneA+`' AND op='SCHEDULE_UPSERTED' AND sync_version=4 AND delivered_at IS NULL`)
	data, ids, err := buildOutboxBatch(t.Context(), h.b.db, outboxPeer{gateway: jwrTestGateway}, false, h.now)
	if err != nil || len(ids.List) != 1 {
		t.Fatal("batch", err)
	}
	event := jwoTestParse(t, string(data)).Get("events").List[0]
	jwrWant(t, event, `"SCHEDULE_UPSERTED"`, "op")
	jwrWant(t, event, rainJSON(jwoTestParse(t, stored)), "payload")
	jwrWant(t, event, "23.5", "payload", "threshold_kpa")
	jwrWant(t, event, `"`+jwrZoneA+`"`, "payload", "zone_uuid")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL", "1")
}

func TestSyncLegacySchedulePatch(t *testing.T) {
	h := membershipRig(t, false)
	legacyApply(t, h, legacyInsert, "")
	h.now = h.now.Add(time.Hour)
	v := legacyApply(t, h, `{"zoneUuid":" `+jwrZoneA+` ","patch":{"enabled":false}}`, "")
	jwrWant(t, v, "1", "disabledSchedules")
	h.check(legacyRowSQL, `["SWT_AVG",23.5,12,0,"proportional",5]`)
	h.check("SELECT created_at||':'||updated_at FROM irrigation_schedules", "2026-01-02T12:00:00.000Z:2026-01-02T13:00:00.000Z")
	legacyApply(t, h, `{"zoneId":1,"appliedSyncVersion":"9","patch":{"duration_minutes":null,"response_mode":null}}`, "")
	h.check(legacyRowSQL, `["SWT_AVG",23.5,null,0,null,9]`)
	h.check("SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED'", "3")
}

func TestSyncLegacyScheduleReplay(t *testing.T) {
	h := membershipRig(t, false)
	legacyApply(t, h, legacyInsert, "")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	h.now = h.now.Add(time.Hour)
	for _, raw := range []string{legacyInsert, `{"zoneId":1,"syncVersion":4,"patch":{"duration_minutes":"12"}}`} {
		jwrWant(t, legacyApply(t, h, raw, ""), "true", "replayed")
	}
	legacyApply(t, h, `{"zoneId":1,"syncVersion":4,"patch":{"threshold_kpa":"23.5"}}`, "version_conflict")
	v := legacyApply(t, h, `{"zoneId":1,"syncVersion":3}`, "stale_sync_version")
	jwrWant(t, v, "4", "current_sync_version")
	jwrWant(t, v, "3", "requested_sync_version")
	h.check("SELECT total_changes()", before)
}

func TestSyncLegacyScheduleRevive(t *testing.T) {
	for _, version := range []string{"", `,"syncVersion":10`} {
		h := membershipRig(t, false)
		legacyApply(t, h, legacyInsert, "")
		id := jwrDB(t, h.b, "SELECT id FROM irrigation_schedules")
		historyRun(t, h.b, "UPDATE irrigation_schedules SET deleted_at='gone',sync_version=7", "DELETE FROM sync_outbox")
		legacyApply(t, h, legacyInsert, "stale_sync_version")
		legacyApply(t, h, `{"zoneId":1,"syncVersion":7}`, "version_conflict")
		h.check("SELECT deleted_at FROM irrigation_schedules", "gone")
		h.check("SELECT count(*) FROM sync_outbox", "0")
		legacyApply(t, h, `{"zoneId":1,"patch":{"trigger_metric":"SWT_2","threshold_kpa":16}`+version+`}`, "")
		want := "8"
		if version != "" {
			want = "10"
		}
		h.check("SELECT id FROM irrigation_schedules WHERE deleted_at IS NULL AND sync_version="+want+" AND duration_minutes=0 AND enabled=0", id)
		h.check("SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version="+want, "1")
	}
}

func TestSyncLegacyScheduleUnlinked(t *testing.T) {
	h := membershipRig(t, false)
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	legacyApply(t, h, legacyInsert, "")
	legacyApply(t, h, `{"zoneId":1,"patch":{"enabled":0}}`, "")
	h.check("SELECT sync_version FROM irrigation_schedules WHERE enabled=0", "5")
	for _, table := range []string{"sync_outbox", "applied_commands", "sync_inbox", "command_ack_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

func TestSyncLegacyScheduleDrift(t *testing.T) {
	h := membershipRig(t, false)
	_, err := runLegacySchedule(t, h, legacyInsert, nil)

	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.code != "membership_drift" {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
	h.b.historyExec(t, `CREATE TEMP TRIGGER add_writer AFTER INSERT ON irrigation_schedules BEGIN
 INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('A840410000000009','New','STREGA_VALVE',1,1,'a','a'); END`)
	legacyApply(t, h, legacyInsert, "membership_drift")
	h.check("SELECT count(*) FROM devices WHERE name='New'", "0")
	h.check("SELECT count(*) FROM irrigation_schedules", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func legacyManaged(t *testing.T) *cycleRig {
	t.Helper()
	h := membershipRig(t, true)
	historyRun(t, h.b, `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled,sync_version) VALUES(1,'SWT_AVG',40,1,3)`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at,state)
 SELECT schedule_uuid,local_date,'07:00',policy_uuid,device_eui,due_at,'CLAIMED' FROM irrigation_occurrences`,
		`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at,state)
 SELECT schedule_uuid,local_date,'08:00',policy_uuid,device_eui,due_at,'RESERVED' FROM irrigation_occurrences LIMIT 1`, "DELETE FROM sync_outbox")
	return h
}

func TestSyncLegacyScheduleManagedGuard(t *testing.T) {
	h := legacyManaged(t)
	before := jwrDB(t, h.b, "SELECT total_changes()")
	for _, patch := range []string{`{}`, `{"enabled":true}`, `{"enabled":null}`, `{"enabled":"0"}`, `{"enabled":""}`} {
		legacyApply(t, h, `{"zoneId":1,"syncVersion":1,"patch":`+patch+`}`, "managed_schedule_conflict")
	}
	legacyApply(t, h, `{"zoneId":1,"syncVersion":3,"patch":{"enabled":false}}`, "version_conflict")
	h.check("SELECT total_changes()", before)
}

func TestSyncLegacyScheduleManagedPause(t *testing.T) {
	for _, enabled := range []string{"false", "0"} {
		h := legacyManaged(t)
		raw := `{"zoneId":1,"syncVersion":9,"patch":{"enabled":` + enabled + `}}`
		v := legacyApply(t, h, raw, "")
		jwrWant(t, v, "true", "managed")
		jwrWant(t, v, "1", "disabledSchedules")
		if len(v.Get("clears").List) != 1 {
			t.Fatal("clear count")
		}
		h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
		h.check("SELECT enabled||':'||sync_version FROM irrigation_schedules", "0:9")
		h.check("SELECT count(*) FROM irrigation_occurrences WHERE state='SKIPPED' AND decision_reason='legacy_schedule_disabled'", "2")
		h.check("SELECT count(*) FROM irrigation_occurrences WHERE state='RESERVED'", "1")
		h.check("SELECT count(*)>0 AND count(*)=sum(state='QUEUED') FROM valve_schedule_pushes", "1")
		h.check("SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version=9", "1")
		before := jwrDB(t, h.b, "SELECT total_changes()")
		replay := legacyApply(t, h, raw, "")
		jwrWant(t, replay, "true", "replayed")
		jwrWant(t, replay, "[]", "clears")
		h.check("SELECT total_changes()", before)
	}
}

func TestSyncLegacyScheduleManagedIncrement(t *testing.T) {
	h := legacyManaged(t)
	legacyApply(t, h, `{"zoneId":1,"patch":{"enabled":false}}`, "")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_schedules", "0:4")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "0:2")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='SCHEDULE_UPSERTED' AND sync_version=4", "1")
}

func TestSyncLegacyScheduleRollback(t *testing.T) {
	h := legacyManaged(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER fail_clear BEFORE INSERT ON valve_schedule_pushes BEGIN SELECT RAISE(ABORT,'clear failed'); END`)
	if _, err := runLegacySchedule(t, h, `{"zoneId":1,"patch":{"enabled":false}}`, map[string]struct{}{membershipValve: {}}); err == nil || !strings.Contains(err.Error(), "clear failed") {
		t.Fatal("expected injected clear failure", err)
	}
	h.check("SELECT enabled||':'||sync_version FROM irrigation_policies", "1:1")
	h.check("SELECT enabled||':'||sync_version FROM irrigation_schedules", "1:3")
	h.check("SELECT count(*) FROM irrigation_occurrences WHERE state='SKIPPED'", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
}
