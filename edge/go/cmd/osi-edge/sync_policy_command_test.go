package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const pausePollItem = `{"command_id":87,"command_type":" pause_irrigation_policy ","eventUuid":"evt","aggregateType":"IRRIGATION_POLICY","effectKey":"pause:87","actor_user_uuid":" AAAAAAAA-1111-4111-8111-111111111111 ","appliedSyncVersion":"12","payload":{"actor_user_uuid":"` + grantUser + `","zoneUuid":"` + jwrZoneA + `","gateway_device_eui":" 0016c001f1000001 ","expected_policy_version":null,"appliedSyncVersion":0,"effect_key":"ignored"}}`

type pauseFixture struct {
	*cycleRig
	adapter scheduleCommandAdapter
	intents []policyIntent
	acks    []jsvalue.Value
}

func newPauseFixture(t *testing.T) *pauseFixture {
	t.Helper()
	h := &pauseFixture{cycleRig: legacyManaged(t)}
	check := func() {
		// Post-commit work runs under the shared write gate, as the local
		// policy routes run it; no transaction or exclusive holder remains.
		if !h.b.writes.TryRLock() {
			t.Fatal("writer gate held")
		}
		h.b.writes.RUnlock()
		if writerTail(&h.b.valves, membershipValve) != nil {
			t.Fatal("valve held")
		}
	}
	h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
		check()
		h.check("SELECT enabled FROM irrigation_policies", "0")
		h.check("SELECT count(*) FROM applied_commands WHERE result='APPLIED'", "1")
		h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "1")
		h.intents = append(h.intents, in)
		return jsvalue.Obj(jsvalue.Property("pending", jsvalue.Bool(true)))
	}
	h.adapter = scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(msg jsvalue.Value) {
		check()
		jwrWant(t, msg, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, msg, "1", "qos")
		ack := msg.Get("payload")
		if ack.Kind != jsvalue.Object || jwrDB(t, h.b, queuePending, ack.Get("commandId").MustString()) != rainJSON(ack) {
			t.Fatal("ACK not durable")
		}
		h.acks = append(h.acks, ack)
	}}
	return h
}

func (h *pauseFixture) apply(raw, result string) jsvalue.Value {
	h.t.Helper()
	cmd := flagsPoll(h.t, h.cycleRig, raw)
	n := len(h.acks)
	if err := h.b.applyPauseCommand(h.t.Context(), cmd, h.adapter); err != nil || len(h.acks) != n+1 {
		h.t.Fatal("pause", err, len(h.acks))
	}
	ack := h.acks[n]
	jwrWant(h.t, ack, fmt.Sprintf("%q", result), "result")
	return ack
}

func TestSyncPolicyPausePoll(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, `UPDATE irrigation_policies SET sync_version=6`,
		`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES('pending-edit','A840410000000001','WEEKDAY_PLAN',22,'00')`,
		`UPDATE sync_link_state SET peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`,
		"DELETE FROM sync_outbox")
	ack := h.apply(pausePollItem, "APPLIED")
	jwrWant(t, ack, `{"commandId":87,"eventUuid":"evt","aggregateType":"IRRIGATION_POLICY","aggregateKey":"`+jwrZoneA+`","commandType":"PAUSE_IRRIGATION_POLICY","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":12,"appliedSyncVersion":12,"duplicate":false,"reason":null,"detail":null}`)
	h.check("SELECT result_detail FROM applied_commands WHERE effect_key='pause:87' AND device_eui='"+jwrTestGateway+"' AND originator='edge'", rainJSON(ack))
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=0", "7")
	h.check("SELECT sync_version FROM irrigation_schedules WHERE enabled=0", "3")
	h.check("SELECT state FROM valve_schedule_pushes", "QUEUED")
	h.check("SELECT count(*) FROM irrigation_occurrences WHERE state IN ('PENDING','CLAIMED','RESERVED')", "3")
	h.check("SELECT count(*) FROM sync_outbox WHERE op='IRRIGATION_POLICY_UPSERTED' AND sync_version=7", "1")
	if len(h.intents) != 1 || h.intents[0].zoneUUID != jwrZoneA || len(h.intents[0].valveEUIs) != 0 {
		t.Fatal(h.intents)
	}
}

func TestSyncPolicyPauseReplay(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), "UPDATE valve_actuation_expectations SET trigger='conditional'")
	first := h.apply(pausePollItem, "APPLIED")
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='past'")
	jwrWant(t, h.apply(strings.Replace(pausePollItem, "version\":null", "version\":99", 1), "APPLIED"), rainJSON(first))
	if len(h.intents) != 2 {
		t.Fatal(h.intents)
	}
	cancel, keys := h.intents[0], h.intents[1]
	if !cancel.wholeQueue || cancel.reason != "conditional_policy_paused" || cancel.expectationID != "pending" || len(cancel.valveEUIs) != 1 || cancel.valveEUIs[0] != membershipValve || keys.zoneUUID != jwrZoneA || len(keys.valveEUIs) != 1 || keys.valveEUIs[0] != membershipValve {
		t.Fatal(h.intents)
	}
	h.check("SELECT sync_version FROM irrigation_policies", "2")
	h.check("SELECT count(*) FROM command_ack_outbox", "2")
	h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "PENDING_OBSERVATION")
}

func TestSyncPolicyPauseAdmission(t *testing.T) {
	h := newPauseFixture(t)
	for _, raw := range []string{strings.Replace(pausePollItem, ":87,", ":0,", 1), strings.Replace(pausePollItem, ":87,", ":9007199254740992,", 1), schedulePollItem, strings.Replace(pausePollItem, "pause_irrigation_policy", "retry_irrigation_valve", 1)} {
		if h.b.applyPauseCommand(t.Context(), flagsPoll(t, h.cycleRig, raw), h.adapter) == nil {
			t.Fatal(raw)
		}
	}
	cmd := flagsPoll(t, h.cycleRig, pausePollItem)
	bad := h.adapter
	bad.gateway = "bad"
	if h.b.applyPauseCommand(t.Context(), cmd, bad) == nil {
		t.Fatal("bad gateway")
	}
	h.unchanged()
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
}

func (h *pauseFixture) unchanged() {
	h.t.Helper()
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=1", "1")
	h.check("SELECT sync_version FROM irrigation_schedules WHERE enabled=1", "3")
	if len(h.intents) != 0 {
		h.t.Fatal(h.intents)
	}
}

func TestSyncPolicyPauseMalformed(t *testing.T) {
	h := newPauseFixture(t)
	for i, row := range []struct{ from, to, reason string }{
		{"AAAAAAAA", "bad", "no trusted actor identity"},
		{"0016c001f1000001", "other", "gateway does not match this gateway"},
		{`"zoneUuid"`, `"zone_uuid":null,"zoneUuid"`, "no zone scope"},
		{`"12"`, "null", "no trusted applied sync version"},
		{`"12"`, "0", "no trusted applied sync version"},
		{`"12"`, "1.5", "no trusted applied sync version"},
	} {
		raw := strings.Replace(strings.Replace(pausePollItem, row.from, row.to, 1), ":87,", fmt.Sprintf(":%d,", i+1), 1)
		ack := h.apply(raw, "REJECTED_PERMANENT")
		h.ackField(i+1, "reason", row.reason)
		jwrWant(t, ack, "null", "appliedSyncVersion")
	}
	h.check("SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT'", "6")
	h.unchanged()
}

func TestSyncPolicyPauseScope(t *testing.T) {
	h := newPauseFixture(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	raw := strings.Replace(pausePollItem, strings.ToUpper(grantAdmin), grantUser, 1)
	raw = strings.Replace(raw, `"actor_user_uuid":"`+grantUser+`"`, `"actor_user_uuid":"`+grantAdmin+`"`, 1)
	h.apply(raw, "REJECTED_PERMANENT")
	h.ackField(87, "reason", "zone not found")
	h.unchanged()
}

func TestSyncPolicyPauseFresh(t *testing.T) {
	h := newPauseFixture(t)
	h.adapter.afterDiscovery = func() { h.b.historyExec(t, "UPDATE users SET disabled_at='now' WHERE id=1") }
	h.apply(pausePollItem, "REJECTED_PERMANENT")
	h.ackField(87, "reason", "account disabled")
	h.unchanged()
}

func TestSyncPolicyPauseVersion(t *testing.T) {
	h := newPauseFixture(t)
	raw := strings.Replace(pausePollItem, `"zoneUuid"`, `"zone_uuid"`, 1)
	ack := h.apply(strings.Replace(raw, "null", "2", 1), "REJECTED_PERMANENT")
	h.ackField(87, "reason", "policy version conflict")
	jwrWant(t, ack, "12", "requestedSyncVersion")
	h.unchanged()
	h.b.historyExec(t, `UPDATE sync_link_state SET link_attempt_json='{}'`)
	h.apply(strings.Replace(raw, ":87,", ":88,", 1), "REJECTED_PERMANENT")
	h.ackField(88, "reason", "gateway account linking is in progress")
	h.unchanged()
}

func TestSyncPolicyPauseDrift(t *testing.T) {
	h := newPauseFixture(t)
	calls := 0
	h.adapter.afterDiscovery = func() {
		calls++
		if calls == 1 {
			h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=2 WHERE deveui='"+membershipValve+"'")
		}
	}
	h.apply(pausePollItem, "APPLIED")
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestSyncPolicyPauseExhausted(t *testing.T) {
	h := newPauseFixture(t)
	calls := 0
	h.adapter.afterDiscovery = func() {
		calls++
		h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=3-irrigation_zone_id WHERE deveui='"+membershipValve+"'")
	}
	h.apply(pausePollItem, "FAILED_RETRYABLE")
	if calls != 3 {
		t.Fatal(calls)
	}
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.unchanged()
}

func TestSyncPolicyPauseOwners(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,binding_hash) VALUES('87','owner','OLD','then','APPLIED','bound')`,
		`INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('87','keep','then')`)
	cmd := flagsPoll(t, h.cycleRig, pausePollItem)
	for _, set := range []string{"binding_hash='bound'", "binding_hash=NULL,command_type='OPEN_FOR_DURATION',result='IN_PROGRESS'"} {
		h.b.historyExec(t, "UPDATE applied_commands SET "+set)
		before := jwrDB(t, h.b, "SELECT total_changes()")
		err := h.b.applyPauseCommand(t.Context(), cmd, h.adapter)
		if !errors.Is(err, errAckProtected) && !errors.Is(err, errScheduleOwner) {
			t.Fatal(err)
		}
		h.check("SELECT total_changes()", before)
		h.check("SELECT payload_json FROM command_ack_outbox", "keep")
	}
	if len(h.acks) != 0 {
		t.Fatal(h.acks)
	}
	h.unchanged()
}

func TestSyncPolicyPauseAtomic(t *testing.T) {
	h := newPauseFixture(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER reject_pause BEFORE INSERT ON command_ack_outbox WHEN json_extract(NEW.payload_json,'$.result')='APPLIED' BEGIN SELECT RAISE(ABORT,'private SQL error'); END`)
	h.apply(pausePollItem, "FAILED_RETRYABLE")
	h.ackField(87, "reason", "conditional_policy_command_failed")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.unchanged()
	h.b.historyExec(t, "DROP TRIGGER reject_pause")
	h.apply(pausePollItem, "APPLIED")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}

func TestSyncPolicyPauseQueueFailure(t *testing.T) {
	h := newPauseFixture(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER no_pause_ack BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'offline'); END`)
	if h.b.applyPauseCommand(t.Context(), flagsPoll(t, h.cycleRig, pausePollItem), h.adapter) == nil || len(h.acks) != 0 {
		t.Fatal("failed queue emitted")
	}
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
	h.unchanged()
}

func TestSyncPolicyPauseViewer(t *testing.T) {
	h := newPauseFixture(t)
	h.create(t)
	h.adapter.afterDiscovery = func() { h.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2") }
	h.apply(strings.Replace(pausePollItem, strings.ToUpper(grantAdmin), grantUser, 1), "REJECTED_PERMANENT")
	h.ackField(87, "reason", "viewer cannot edit irrigation policy")
	h.unchanged()
}

const pauseRequestID = "44444444-4444-4444-8444-000000000970"
const pauseKey = "irrigation_policy:pause_irrigation_policy:" + grantAdmin + ":" + jwrTestGateway + ":" + jwrZoneA + ":" + pauseRequestID

func boundPauseItem(id int) string {
	return strings.NewReplacer(":87,", fmt.Sprintf(":%d,", id), `"pause:87"`, `"`+pauseKey+`"`, `"ignored"`, `"`+pauseKey+`","requestId":"`+pauseRequestID+`"`).Replace(pausePollItem)
}

func TestSyncPolicyPauseEffectReplay(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), "UPDATE valve_actuation_expectations SET trigger='conditional'")
	first := h.apply(boundPauseItem(87), "APPLIED")
	h.check("SELECT effect_key FROM applied_commands", pauseKey)
	// Outer metadata differs. The payload key controls effect lookup.
	second := h.apply(strings.Replace(boundPauseItem(88), pauseKey, "outer", 1), "APPLIED")
	jwrWant(t, second, "88", "commandId")
	jwrWant(t, second, "true", "duplicate")
	jwrWant(t, second, `"`+pauseKey+`"`, "effectKey")
	jwrWant(t, h.apply(boundPauseItem(87), "APPLIED"), rainJSON(first))
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM command_ack_outbox", "2")
	h.check("SELECT sync_version FROM irrigation_policies", "2")
	if len(h.intents) != 2 {
		t.Fatal(h.intents)
	}
}

func TestSyncPolicyPauseEffectMismatch(t *testing.T) {
	for _, wrong := range []string{strings.Replace(pauseKey, grantAdmin, grantUser, 1), strings.Replace(pauseKey, jwrTestGateway, "0016C001F1000002", 1), strings.Replace(pauseKey, jwrZoneA, jwrZoneB, 1), strings.Replace(pauseKey, pauseRequestID, jwrZoneB, 1), strings.Replace(pauseKey, "pause_", "upsert_", 1)} {
		h := newPauseFixture(t)
		h.b.historyExec(t, `INSERT INTO applied_commands(command_id,command_type,device_eui,applied_at,result,effect_key) VALUES('1','PAUSE_IRRIGATION_POLICY','old','then','REJECTED_PERMANENT','`+wrong+`')`)
		h.b.recordPolicy = func(policyIntent) jsvalue.Value { return jsvalue.Obj() }
		ack := h.apply(strings.ReplaceAll(boundPauseItem(88), pauseKey, wrong), "APPLIED")
		jwrWant(t, ack, "false", "duplicate")
		h.check("SELECT sync_version FROM irrigation_policies", "2")
		h.check("SELECT count(*) FROM applied_commands", "2")
	}
}

func TestSyncPolicyPauseEffectFailure(t *testing.T) {
	h := newPauseFixture(t)
	h.apply(boundPauseItem(87), "APPLIED")
	// Discovery now fails. The ACK-only transaction must still find the effect.
	h.b.historyExec(t, "UPDATE irrigation_zones SET deleted_at='gone' WHERE id=1")
	jwrWant(t, h.apply(boundPauseItem(88), "APPLIED"), "true", "duplicate")
	h.check("SELECT count(*) FROM applied_commands", "1")
	// Malformed requests never participate in effect lookup.
	jwrWant(t, h.apply(strings.Replace(boundPauseItem(89), `"12"`, "0", 1), "REJECTED_PERMANENT"), "false", "duplicate")
	h.ackField(89, "reason", "no trusted applied sync version")
	h.check("SELECT count(*) FROM applied_commands", "2")
	if len(h.intents) != 1 {
		t.Fatal(h.intents)
	}
}

func TestSyncPolicyPauseEffectOwners(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, `INSERT INTO applied_commands(command_id,command_type,device_eui,applied_at,result,effect_key,binding_hash) VALUES
 ('2','PAUSE_IRRIGATION_POLICY','old','b','APPLIED','`+pauseKey+`',NULL),
 ('1','PAUSE_IRRIGATION_POLICY','old','a','APPLIED','`+pauseKey+`','bound')`,
		`INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('88','keep','then')`)
	cmd := flagsPoll(t, h.cycleRig, boundPauseItem(88))
	for _, set := range []string{"binding_hash='bound'", "binding_hash=NULL,result='IN_PROGRESS'"} {
		h.b.historyExec(t, "UPDATE applied_commands SET "+set+" WHERE command_id='1'")
		before := jwrDB(t, h.b, "SELECT total_changes()")
		err := h.b.applyPauseCommand(t.Context(), cmd, h.adapter)
		if !errors.Is(err, errAckProtected) && !errors.Is(err, errScheduleOwner) {
			t.Fatal(err)
		}
		h.check("SELECT total_changes()", before)
		h.check("SELECT payload_json FROM command_ack_outbox", "keep")
	}
	if len(h.acks) != 0 {
		t.Fatal(h.acks)
	}
	h.unchanged()
}
