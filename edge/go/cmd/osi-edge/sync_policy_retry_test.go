package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/jsvalue"
)

const retryKey = "irrigation_policy:retry_irrigation_valve:" + grantAdmin + ":" + jwrTestGateway + ":" + jwrZoneA + ":" + pauseRequestID
const retryControl = "SELECT conditional_control_json FROM valve_settings WHERE device_eui='" + membershipValve + "'"

func retryItem(id int) string {
	return strings.NewReplacer("pause_irrigation_policy", "retry_irrigation_valve", `"12"`, "null", `"zoneUuid"`, `"deviceEui":" a840410000000001 ","generation":"GEN2","zoneUuid"`).Replace(boundPauseItem(id))
}

type retryFixture struct {
	*pauseFixture
	clears [][]planPush
}

func newRetryFixture(t *testing.T) *retryFixture {
	h := &retryFixture{pauseFixture: newPauseFixture(t)}
	unlocked := func() {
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
	h.b.recordValve = func(eui, action string, frames []planPush) error {
		unlocked()
		if eui != membershipValve || action != "clear" || len(h.clears) != len(h.intents) {
			t.Fatal("unexpected clear", eui, action)
		}
		h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'", fmt.Sprint(len(frames)))
		h.check("SELECT count(*) FROM applied_commands a JOIN command_ack_outbox q ON q.command_id=a.command_id AND q.payload_json=a.result_detail WHERE a.result='APPLIED' AND q.delivered_at IS NULL", fmt.Sprint(len(h.clears)+1))
		h.clears = append(h.clears, frames)
		return errors.New("record only")
	}
	h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
		unlocked()
		if len(h.clears) != len(h.intents)+1 || in.zoneUUID != jwrZoneA || len(in.valveEUIs) != 1 || in.valveEUIs[0] != membershipValve || in.wholeQueue || in.expectationID != "" {
			t.Fatal("unexpected projection", in)
		}
		h.intents = append(h.intents, in)
		return jsvalue.Nil()
	}
	return h
}

func (h *retryFixture) deliver(raw, result string) jsvalue.Value {
	h.t.Helper()
	cmd := flagsPoll(h.t, h.cycleRig, raw)
	before := len(h.acks)
	if err := h.b.applyRetryCommand(h.t.Context(), cmd, h.adapter); err != nil || len(h.acks) != before+1 {
		h.t.Fatal("retry", err, len(h.acks))
	}
	ack := h.acks[before]
	jwrWant(h.t, ack, fmt.Sprintf("%q", result), "result")
	return ack
}

func (h *retryFixture) noRevision() {
	h.t.Helper()
	h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
	h.check("SELECT count(*) FROM valve_settings WHERE conditional_control_json IS NOT NULL", "0")
	if len(h.clears)+len(h.intents) != 0 {
		h.t.Fatal("unexpected retry intent")
	}
}

func TestSyncPolicyRetryPoll(t *testing.T) {
	h := newRetryFixture(t)
	ack := h.deliver(retryItem(88), "APPLIED")
	jwrWant(t, ack, `{"commandId":88,"eventUuid":"evt","aggregateType":"IRRIGATION_POLICY","aggregateKey":"`+jwrZoneA+`","commandType":"RETRY_IRRIGATION_VALVE","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":null,"detail":null}`)
	h.check("SELECT result_detail FROM applied_commands WHERE device_eui='"+membershipValve+"' AND effect_key='"+retryKey+"'", rainJSON(ack))
	if len(h.intents) != 1 || len(h.clears[0]) != 7 {
		t.Fatal("expected default GEN1")
	}
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=1", "1")
	h.check("SELECT sync_version FROM irrigation_schedules WHERE enabled=1", "3")
	h.check("SELECT count(*) FROM valve_schedules WHERE enabled=1 AND deleted_at IS NULL AND duration_minutes=20", "1")
	h.check("SELECT count(*) FROM irrigation_occurrences WHERE state IN ('PENDING','CLAIMED','RESERVED')", "3")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE acked_at IS NOT NULL OR transport_json IS NOT NULL", "0")
}

func TestSyncPolicyRetryRevisions(t *testing.T) {
	for _, gen := range []string{"GEN1", "GEN2"} {
		h := newRetryFixture(t)
		h.b.historyExec(t, "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('"+membershipValve+"','"+gen+"')")
		count := 7
		if gen == "GEN2" {
			count = 1
		}
		var previous jsvalue.Value
		for i := range 2 {
			raw := strings.ReplaceAll(retryItem(88+i), pauseRequestID, fmt.Sprintf("44444444-4444-4444-8444-%012d", i+1))
			h.deliver(strings.Replace(raw, `"GEN2"`, `"invalid"`, 1), "APPLIED")
			control, err := jsvalue.Parse([]byte(jwrDB(t, h.b, retryControl)))
			if err != nil {
				t.Fatal(err)
			}
			jwrWant(t, control, `"PENDING"`, "readiness", "state")
			jwrWant(t, control, `"retry"`, "reason")
			jwrWant(t, control, `"2026-01-02T12:00:00.000Z"`, "prepared_at")
			jwrWant(t, control, fmt.Sprintf("%q", gen), "generation")
			ids := control.Get("required_push_ids")
			if len(ids.List) != count || len(h.intents) != i+1 || len(h.clears[i]) != count {
				t.Fatal("revision size")
			}
			for j, id := range ids.List {
				port := 14 + j
				if gen == "GEN2" {
					port = 25
				}
				if int(h.clears[i][j].port) != port || jwrDB(t, h.b, "SELECT fport FROM valve_schedule_pushes WHERE push_id=? AND state='QUEUED'", id.MustString()) != fmt.Sprint(port) {
					t.Fatal("wrong frame", j)
				}
			}
			if i == 1 {
				jwrWant(t, control, jwrJSON(t, previous, "required_push_ids"), "predecessor_push_ids")
				if previous.Get("desired_revision").MustString() == control.Get("desired_revision").MustString() {
					t.Fatal("no new revision")
				}
			}
			previous = control
		}
		h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state='SUPERSEDED'", fmt.Sprint(count))
	}
}

func TestSyncPolicyRetryAliases(t *testing.T) {
	h := newRetryFixture(t)
	raw := strings.NewReplacer(
		`"deviceEui":" a840410000000001 "`, `"device_eui":" a840410000000001 ","deviceEui":"bad"`,
		`"zoneUuid":"`+jwrZoneA+`"`, `"zone_uuid":"`+jwrZoneA+`","zoneUuid":"other"`,
		`"appliedSyncVersion":null`, `"appliedSyncVersion":0`,
	).Replace(retryItem(88))
	ack := h.deliver(raw, "APPLIED")
	jwrWant(t, ack, "0", "appliedSyncVersion")
	jwrWant(t, ack, "0", "requestedSyncVersion")
}

func TestSyncPolicyRetryVersions(t *testing.T) {
	for _, v := range []string{"-1", "1.5", "9007199254740992", `"bad"`} {
		h := newRetryFixture(t)
		h.deliver(strings.Replace(retryItem(88), "null", v, 1), "REJECTED_PERMANENT")
		h.ackField(88, "reason", "no trusted applied sync version")
		h.noRevision()
	}
	h := newRetryFixture(t)
	jwrWant(t, h.deliver(strings.Replace(retryItem(88), `"appliedSyncVersion":null,`, "", 1), "APPLIED"), "null", "appliedSyncVersion")
}

func TestSyncPolicyRetryAdmission(t *testing.T) {
	h := newRetryFixture(t)
	cmd := flagsPoll(t, h.cycleRig, retryItem(88))
	if h.b.applyPauseCommand(t.Context(), cmd, h.adapter) == nil || h.b.applyRetryCommand(t.Context(), flagsPoll(t, h.cycleRig, pausePollItem), h.adapter) == nil {
		t.Fatal("wrong command accepted")
	}
	if len(h.acks) != 0 {
		t.Fatal("refusal recorded")
	}
	h.noRevision()
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
}

func TestSyncPolicyRetryDevice(t *testing.T) {
	for _, raw := range []string{strings.Replace(retryItem(88), `"deviceEui"`, `"device_eui":null,"deviceEui"`, 1), strings.Replace(retryItem(88), "a840410000000001", "bad", 1)} {
		h := newRetryFixture(t)
		h.deliver(raw, "REJECTED_PERMANENT")
		h.ackField(88, "reason", "device_eui must be 16 hexadecimal characters")
		h.noRevision()
	}
}

func TestSyncPolicyRetryMembership(t *testing.T) {
	for _, row := range []struct{ sql, reason string }{
		{"UPDATE devices SET irrigation_zone_id=2 WHERE deveui='" + membershipValve + "'", "retry valve is not assigned to this zone"},
		{"UPDATE devices SET deleted_at='gone' WHERE deveui='" + membershipValve + "'", "retry valve is not assigned to this zone"},
		{"UPDATE valve_schedules SET deleted_at='gone'", "valve is not a current conditional policy member"},
		{"UPDATE irrigation_policies SET deleted_at='gone'", "policy does not exist"},
		{"UPDATE sync_link_state SET link_attempt_json='{}'", "gateway account linking is in progress"},
	} {
		h := newRetryFixture(t)
		h.b.historyExec(t, row.sql)
		h.deliver(retryItem(88), "REJECTED_PERMANENT")
		h.ackField(88, "reason", row.reason)
		h.noRevision()
	}
}

func TestSyncPolicyRetryWriter(t *testing.T) {
	h := newRetryFixture(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	cmd := flagsPoll(t, h.cycleRig, retryItem(88))
	// Keep the only connection occupied until the command holds its writer.
	conn, err := h.b.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = conn.Close() })
	defer release()
	done := make(chan error, 1)
	a := h.adapter
	var recorded jsvalue.Value
	a.record = func(msg jsvalue.Value) { recorded = msg.Get("payload") }
	go func() { done <- h.b.applyRetryCommand(t.Context(), cmd, a) }()
	waitWriterTail(t, &h.b.valves, membershipValve, nil)
	if _, err = conn.ExecContext(t.Context(), "UPDATE users SET disabled_at='now' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	release()
	if err = awaitWriter(t, done); err != nil {
		t.Fatal(err)
	}
	jwrWant(t, recorded, `"account disabled"`, "reason")
	h.noRevision()
}

func TestSyncPolicyRetryRevoke(t *testing.T) {
	h := newRetryFixture(t)
	h.create(t)
	raw := strings.Replace(retryItem(88), strings.ToUpper(grantAdmin), grantUser, 1)
	h.adapter.afterDiscovery = func() { h.b.historyExec(t, "DELETE FROM user_zone_assignments") }
	h.deliver(raw, "REJECTED_PERMANENT")
	h.ackField(88, "reason", "zone not found")
	h.noRevision()
}

func TestSyncPolicyRetryReplay(t *testing.T) {
	h := newRetryFixture(t)
	first := h.deliver(retryItem(88), "APPLIED")
	control := jwrDB(t, h.b, retryControl)
	jwrWant(t, h.deliver(retryItem(88), "APPLIED"), rainJSON(first))
	// The policy effect key binds the request, not a device segment.
	other := strings.Replace(retryItem(89), "a840410000000001", "a840410000000002", 1)
	ack := h.deliver(other, "APPLIED")
	jwrWant(t, ack, "true", "duplicate")
	jwrWant(t, ack, "89", "commandId")
	jwrWant(t, ack, `"`+retryKey+`"`, "effectKey")
	h.check(retryControl, control)
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "2")
	if len(h.intents) != 1 || len(h.clears) != 1 {
		t.Fatal("repeated intent")
	}
}

func TestSyncPolicyRetryOwners(t *testing.T) {
	h := newRetryFixture(t)
	historyRun(t, h.b, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,effect_key,intent_hash) VALUES('88','owner','RETRY_IRRIGATION_VALVE','then','APPLIED','`+retryKey+`','bound')`,
		`INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('88','keep','then')`)
	for _, set := range []string{"intent_hash='bound'", "intent_hash=NULL,result='IN_PROGRESS'"} {
		h.b.historyExec(t, "UPDATE applied_commands SET "+set)
		for _, id := range []int{88, 89} {
			cmd := flagsPoll(t, h.cycleRig, retryItem(id))
			before := jwrDB(t, h.b, "SELECT total_changes()")
			err := h.b.applyRetryCommand(t.Context(), cmd, h.adapter)
			if !errors.Is(err, errAckProtected) && !errors.Is(err, errScheduleOwner) {
				t.Fatal(err)
			}
			h.check("SELECT total_changes()", before)
		}
	}
	if len(h.acks) != 0 {
		t.Fatal("owner output")
	}
	h.noRevision()
}

func TestSyncPolicyRetryRollback(t *testing.T) {
	h := newRetryFixture(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER retry_abort BEFORE INSERT ON command_ack_outbox WHEN json_extract(NEW.payload_json,'$.result')='APPLIED' BEGIN SELECT RAISE(ABORT,'driver detail'); END`)
	h.deliver(retryItem(88), "FAILED_RETRYABLE")
	h.ackField(88, "reason", "conditional_policy_command_failed")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.noRevision()
	h.b.historyExec(t, "DROP TRIGGER retry_abort")
	h.deliver(retryItem(88), "APPLIED")
	h.check("SELECT count(*) FROM command_ack_outbox", "1")
}
