package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const upsertPolicyKey = "irrigation_policy:upsert_irrigation_policy:" + grantAdmin + ":" + jwrTestGateway + ":" + jwrZoneA + ":" + pauseRequestID

func upsertItem(id int, body string) string {
	return fmt.Sprintf(`{"commandId":%d,"commandType":"UPSERT_IRRIGATION_POLICY","actorUserUuid":"%s","appliedSyncVersion":91,"effectKey":"%s","payload":{"request_id":"%s","zoneUuid":"%s","gateway_device_eui":"%s","actor_user_uuid":"%s","policy":{"enabled":true},"zone_id":2,"appliedSyncVersion":0,%s}`, id, grantAdmin, upsertPolicyKey, pauseRequestID, jwrZoneA, jwrTestGateway, grantUser, body[1:])
}

type upsertFixture struct {
	*pauseFixture
	actions []string
}

func newUpsertFixture(t *testing.T) *upsertFixture {
	t.Helper()
	h := &upsertFixture{pauseFixture: &pauseFixture{cycleRig: membershipRig(t, false)}}
	historyRun(t, h.b, `INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled,sync_version) VALUES(1,'SWT_AVG',40,1,3)`,
		`UPDATE sync_link_state SET peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`, "DELETE FROM sync_outbox")
	unlocked := func() {
		// Post-commit work runs under the shared write gate, as the local
		// policy routes run it; no transaction or exclusive holder remains.
		if !h.b.writes.TryRLock() {
			t.Fatal("write gate held")
		}
		h.b.writes.RUnlock()
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("valve held")
		}
	}
	h.b.recordValve = func(eui, action string, frames []planPush) error {
		unlocked()
		if eui != membershipValve || !(action == "clear" && len(frames) == 7 || action == "fixed_conversion" && len(frames) == 0) {
			t.Fatal(eui, action, len(frames))
		}
		h.check("SELECT count(*) FROM applied_commands a JOIN command_ack_outbox q ON q.command_id=a.command_id AND q.payload_json=a.result_detail WHERE a.result='APPLIED' AND q.delivered_at IS NULL", fmt.Sprint(len(h.intents)+1))
		h.actions = append(h.actions, action)
		return errors.New("record only")
	}
	h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
		unlocked()
		if in.zoneUUID != jwrZoneA || in.wholeQueue {
			t.Fatal(in)
		}
		h.intents = append(h.intents, in)
		return jsvalue.Nil()
	}
	h.adapter = scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(msg jsvalue.Value) {
		unlocked()
		jwrWant(t, msg, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, msg, "1", "qos")
		ack := msg.Get("payload")
		h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "0")
		if jwrDB(t, h.b, queuePending, ack.Get("commandId").MustString()) != rainJSON(ack) {
			t.Fatal("ACK not committed")
		}
		h.acks = append(h.acks, ack)
	}}
	return h
}

func (h *upsertFixture) submit(raw, want string) jsvalue.Value {
	h.t.Helper()
	v := flagsPoll(h.t, h.cycleRig, raw)
	n := len(h.acks)
	if err := h.b.applyUpsertCommand(h.t.Context(), v, h.adapter); err != nil || len(h.acks) != n+1 {
		h.t.Fatal(err, len(h.acks))
	}
	ack := h.acks[n]
	jwrWant(h.t, ack, fmt.Sprintf("%q", want), "result")
	return ack
}

func (h *upsertFixture) unchanged() {
	h.t.Helper()
	for _, table := range []string{"irrigation_policies", "valve_schedules", "valve_schedule_pushes", "sync_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	h.check("SELECT enabled FROM irrigation_schedules", "1")
	if len(h.actions)+len(h.intents) != 0 {
		h.t.Fatal("uncommitted intent")
	}
}

func TestSyncPolicyUpsertCreate(t *testing.T) {
	h := newUpsertFixture(t)
	ack := h.submit(upsertItem(89, editDisabled), "APPLIED")
	for _, k := range []string{"appliedSyncVersion", "requestedSyncVersion"} {
		jwrWant(t, ack, "91", k)
	}
	h.check("SELECT result_detail FROM applied_commands WHERE effect_key='"+upsertPolicyKey+"'", rainJSON(ack))
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=0 AND zone_uuid='"+jwrZoneA+"'", "1")
	h.check("SELECT sync_version FROM valve_schedules WHERE condition_policy_uuid IS NOT NULL", "0")
	h.check("SELECT enabled FROM irrigation_schedules", "0")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='IRRIGATION_POLICY_UPSERTED' AND sync_version=1", "1")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='VALVE_SCHEDULE_UPSERTED'", "1")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'", "7")
	if strings.Join(h.actions, ",") != "clear" || len(h.intents) != 1 || strings.Join(h.intents[0].valveEUIs, ",") != membershipValve+","+membershipValve {
		t.Fatal(h.actions, h.intents)
	}
}

func TestSyncPolicyUpsertConversion(t *testing.T) {
	h := newUpsertFixture(t)
	h.submit(upsertItem(89, editDisabled), "APPLIED")
	id := jwrDB(t, h.b, "SELECT schedule_uuid FROM valve_schedules")
	edit := `{"expected_policy_version":1,"enabled":false,"schedules":null,"schedule_edits":[{"schedule_uuid":"` + id + `","expected_sync_version":0,"execution":"always"}]}`
	h.submit(strings.ReplaceAll(upsertItem(90, edit), pauseRequestID, jwrZoneB), "APPLIED")
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=0", "2")
	h.check("SELECT sync_version FROM valve_schedules WHERE condition_policy_uuid IS NULL", "1")
	if strings.Join(h.actions, ",") != "clear,fixed_conversion" || len(h.intents) != 2 {
		t.Fatal(h.actions, h.intents)
	}
}

func TestSyncPolicyUpsertReplay(t *testing.T) {
	h := newUpsertFixture(t)
	first := h.submit(upsertItem(89, editDisabled), "APPLIED")
	changed := func(id int) string {
		return strings.Replace(upsertItem(id, editCreate), `"appliedSyncVersion":91`, `"appliedSyncVersion":99`, 1)
	}
	jwrWant(t, h.submit(changed(89), "APPLIED"), rainJSON(first))
	ack := h.submit(changed(90), "APPLIED")
	jwrWant(t, ack, "true", "duplicate")
	jwrWant(t, ack, "90", "commandId")
	jwrWant(t, ack, "91", "appliedSyncVersion")
	jwrWant(t, ack, "91", "requestedSyncVersion")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT sync_version FROM irrigation_policies", "1")
	if len(h.actions) != 1 || len(h.intents) != 1 {
		t.Fatal("replayed transport")
	}
}

func TestSyncPolicyUpsertStale(t *testing.T) {
	h := newUpsertFixture(t)
	h.submit(upsertItem(89, editDisabled), "APPLIED")
	raw := upsertItem(90, `{"expected_policy_version":3,"enabled":false}`)
	ack := h.submit(strings.ReplaceAll(raw, pauseRequestID, jwrZoneB), "REJECTED_PERMANENT")
	jwrWant(t, ack, `"policy version conflict"`, "reason")
	h.check("SELECT sync_version FROM irrigation_policies", "1")
	h.apply(pausePollItem, "APPLIED")
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=0", "2")
}

func TestSyncPolicyUpsertAdmission(t *testing.T) {
	raw := upsertItem(89, editDisabled)
	for _, v := range []string{"0", "null", "1.5"} {
		h := newUpsertFixture(t)
		ack := h.submit(strings.Replace(raw, ":91,", ":"+v+",", 1), "REJECTED_PERMANENT")
		jwrWant(t, ack, `"no trusted applied sync version"`, "reason")
		h.unchanged()
	}
	h := newUpsertFixture(t)
	h.submit(strings.Replace(raw, `"zoneUuid"`, `"zone_uuid":null,"zoneUuid"`, 1), "REJECTED_PERMANENT")
	h.unchanged()
}

func TestSyncPolicyUpsertRevoke(t *testing.T) {
	h := newUpsertFixture(t)
	h.create(t)
	h.b.historyExec(t, "DELETE FROM sync_outbox WHERE op='USER_ZONE_ASSIGNMENT_UPSERTED'")
	raw := strings.Replace(upsertItem(89, editDisabled), grantAdmin, grantUser, 1)
	h.adapter.afterDiscovery = func() { h.b.historyExec(t, "DELETE FROM user_zone_assignments") }
	ack := h.submit(raw, "REJECTED_PERMANENT")
	jwrWant(t, ack, `"zone not found"`, "reason")
	h.unchanged()
}

func TestSyncPolicyUpsertGuards(t *testing.T) {
	for _, tc := range []struct{ sql, body, result string }{
		{"UPDATE sync_link_state SET link_attempt_json='{}'", editDisabled, "REJECTED_PERMANENT"},
		{"UPDATE sync_link_state SET peer_capabilities_context_json='{}'", editDisabled, "FAILED_RETRYABLE"},
		{"DELETE FROM sync_outbox", strings.Replace(editDisabled, "06:00", "25:00", 1), "REJECTED_PERMANENT"},
	} {
		h := newUpsertFixture(t)
		h.b.historyExec(t, tc.sql)
		h.submit(upsertItem(89, tc.body), tc.result)
		h.unchanged()
	}
}

func TestSyncPolicyUpsertQualification(t *testing.T) {
	h := newUpsertFixture(t)
	raw := upsertItem(89, editCreate)
	// 0.9 queues error.message as reason and detail for the 503 refusal.
	refused := h.submit(raw, "FAILED_RETRYABLE")
	jwrWant(t, refused, `"conditional activation is not qualified"`, "reason")
	jwrWant(t, refused, `"conditional activation is not qualified"`, "detail")
	h.unchanged()
	h.b.policyQualification = editQualified
	h.b.historyExec(t, `INSERT OR REPLACE INTO irrigation_runtime_state(singleton_id,last_decided_due_at) VALUES(1,'2999-01-01 00:00:00')`)
	h.submit(raw, "FAILED_RETRYABLE")
	h.unchanged()
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.b.historyExec(t, "UPDATE irrigation_runtime_state SET last_decided_due_at=NULL")
	h.submit(raw, "APPLIED")
	h.check("SELECT enabled FROM irrigation_policies WHERE effective_from='2026-01-02T12:00:00.000Z'", "1")
}

func TestSyncPolicyUpsertRollback(t *testing.T) {
	h := newUpsertFixture(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER abort_edit BEFORE INSERT ON command_ack_outbox WHEN json_extract(NEW.payload_json,'$.result')='APPLIED' BEGIN SELECT RAISE(ABORT,'driver detail'); END`)
	raw := upsertItem(89, editDisabled)
	ack := h.submit(raw, "FAILED_RETRYABLE")
	jwrWant(t, ack, `"conditional_policy_command_failed"`, "reason")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.unchanged()
	h.b.historyExec(t, "DROP TRIGGER abort_edit")
	h.submit(raw, "APPLIED")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncPolicyUpsertDrift(t *testing.T) {
	for _, limit := range []int{1, 3} {
		h := newUpsertFixture(t)
		calls := 0
		h.adapter.afterDiscovery = func() {
			calls++
			if calls <= limit {
				h.b.historyExec(t, fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at) VALUES ('A84041000000001%d','Extra%d','STREGA_VALVE',1,1,'0016C001F1000001','2026-01-01','2026-01-01')`, calls, calls))
			}
		}
		if limit == 1 {
			h.submit(upsertItem(89, editDisabled), "APPLIED")
			if calls != 2 {
				t.Fatal(calls)
			}
		} else {
			h.submit(upsertItem(89, editDisabled), "FAILED_RETRYABLE")
			if calls != 3 {
				t.Fatal(calls)
			}
			h.check("SELECT count(*) FROM applied_commands", "0")
			h.check("SELECT count(*) FROM irrigation_policies", "0")
		}
	}
}

func TestSyncPolicyUpsertOwners(t *testing.T) {
	h := newUpsertFixture(t)
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,effect_key,intent_hash) VALUES('89','owner','UPSERT_IRRIGATION_POLICY','then','APPLIED','`+upsertPolicyKey+`','bound')`)
	for _, want := range []error{errAckProtected, errScheduleOwner} {
		if want == errScheduleOwner {
			h.b.historyExec(t, "UPDATE applied_commands SET intent_hash=NULL,result='IN_PROGRESS'")
		}
		for _, id := range []int{89, 90} {
			cmd := flagsPoll(t, h.cycleRig, upsertItem(id, editDisabled))
			before := jwrDB(t, h.b, "SELECT total_changes()")
			if err := h.b.applyUpsertCommand(t.Context(), cmd, h.adapter); !errors.Is(err, want) {
				t.Fatal(err)
			}
			h.check("SELECT total_changes()", before)
		}
	}
	if len(h.acks) > 0 {
		t.Fatal("owner ACK")
	}
	h.unchanged()
}

func TestSyncPolicyUpsertOptIn(t *testing.T) {
	h := newUpsertFixture(t)
	cmd := flagsPoll(t, h.cycleRig, upsertItem(89, editDisabled))
	if h.b.applyUpsertCommand(t.Context(), cmd, scheduleCommandAdapter{}) == nil {
		t.Fatal("missing adapter")
	}
	if h.b.applyUpsertCommand(t.Context(), flagsPoll(t, h.cycleRig, pausePollItem), h.adapter) == nil {
		t.Fatal("wrong type")
	}
	h.unchanged()
}

func TestSyncPolicyUpsertRequestedWriter(t *testing.T) {
	h := newUpsertFixture(t)
	historyRun(t, h.b, "DELETE FROM irrigation_schedules", "DELETE FROM sync_outbox")
	raw := strings.Replace(upsertItem(89, editDisabled), `"zoneUuid":"`+jwrZoneA+`"`, `"zone_uuid":"`+jwrZoneA+`","zoneUuid":"`+jwrZoneB+`"`, 1)
	h.submit(raw, "APPLIED")
	h.check("SELECT sync_version FROM irrigation_policies WHERE zone_uuid='"+jwrZoneA+"'", "1")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'", "7")
}

func TestSyncPolicyUpsertScheduleVersion(t *testing.T) {
	h := newUpsertFixture(t)
	h.submit(upsertItem(89, editDisabled), "APPLIED")
	id := jwrDB(t, h.b, "SELECT schedule_uuid FROM valve_schedules")
	edit := `{"expected_policy_version":1,"enabled":false,"schedule_edits":[{"schedule_uuid":"` + id + `","expected_sync_version":91,"execution":"always"}]}`
	ack := h.submit(strings.ReplaceAll(upsertItem(90, edit), pauseRequestID, jwrZoneB), "REJECTED_PERMANENT")
	jwrWant(t, ack, `"schedule version conflict"`, "reason")
	h.check("SELECT sync_version FROM irrigation_policies", "1")
	h.check("SELECT sync_version FROM valve_schedules WHERE condition_policy_uuid IS NOT NULL", "0")
}
