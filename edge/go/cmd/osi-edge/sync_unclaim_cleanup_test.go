package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const cleanupMarker = "SELECT result_detail FROM applied_commands WHERE command_id='91'"
const cleanupOther = "A840410000000005"

type cleanupRig struct {
	*unclaimRig
	post  unclaimCleanupAdapter
	calls []string
	prior string
}

func newCleanupRig(t *testing.T, plan bool) *cleanupRig {
	h := &cleanupRig{unclaimRig: newUnclaimRig(t, plan)}
	h.post.scheduleCommandAdapter = h.adapter
	h.post.record = func(msg jsvalue.Value) {
		h.unlocked()
		h.calls = append(h.calls, "ack")
		jwrWant(t, msg, `"devices/0016C001F1000001/command_ack"`, "topic")
		jwrWant(t, msg, "1", "qos")
		h.acks = append(h.acks, msg.Get("payload"))
	}
	h.post.cancel = func(eui string) (jsvalue.Value, error) {
		if eui != membershipValve || writerTail(&h.b.valves, eui) == nil {
			t.Fatal("missing cancel writer", eui)
		}
		h.calls = append(h.calls, "cancel")
		h.prior = jwrDB(t, h.b, cleanupMarker)
		h.check(queuePendingForCleanup, h.prior)
		jwrWant(t, jwoTestParse(t, h.prior), "false", "valveCleanup", "final")
		h.check("SELECT user_id IS NULL FROM devices WHERE deveui='"+eui+"'", "1")
		return jwoTestParse(t, `{"state":"cancelled","whole_queue_flushed":true}`), nil
	}
	h.post.clear = func(eui string, rev jsvalue.Value) (jsvalue.Value, error) {
		// The commit's write gate and valve writers stay held through the
		// clears (lifecycle.js:1136-1158).
		if h.b.writes.TryLock() {
			h.b.writes.Unlock()
			t.Fatal("write gate released before the clear")
		}
		if writerTail(&h.b.valves, eui) == nil {
			t.Fatal("valve writer released before the clear", eui)
		}
		h.calls = append(h.calls, eui)
		h.check("SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings WHERE device_eui='"+eui+"'", rev.MustString())
		return jwoTestParse(t, `{"sent":2,"flush":{"ok":true}}`), nil
	}
	return h
}

const queuePendingForCleanup = "SELECT payload_json FROM command_ack_outbox WHERE command_id='91' AND delivered_at IS NULL"

func (h *cleanupRig) runCleanup(body, want string) jsvalue.Value {
	h.t.Helper()
	h.calls = nil
	n := len(h.acks)
	cmd := flagsPoll(h.t, h.cycleRig, unclaimItem(91, body))
	if err := h.b.applyUnclaimCleanup(h.t.Context(), cmd, h.post); err != nil {
		h.t.Fatal(err)
	}
	if got := strings.Join(h.calls, ","); got != want || len(h.acks) != n+1 {
		h.t.Fatalf("calls %q want %q", got, want)
	}
	return h.acks[n]
}

func TestSyncUnclaimCleanupOrder(t *testing.T) {
	h := newCleanupRig(t, true)
	h.b.historyExec(t, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES ('A840410000000005','Other','STREGA_VALVE',1,1,'a','a')`)
	cancel := h.post.cancel
	h.post.cancel = func(eui string) (jsvalue.Value, error) {
		if writerTail(&h.b.valves, cleanupOther) == nil {
			t.Fatal("incomplete writer set")
		}
		return cancel(eui)
	}
	clear := h.post.clear
	h.post.clear = func(eui string, r jsvalue.Value) (jsvalue.Value, error) {
		if writerTail(&h.b.valves, cleanupOther) == nil {
			t.Fatal("writer set released before the clear")
		}
		h.b.historyExec(t, "UPDATE command_ack_outbox SET retry_count=3,last_error='prior',created_at='before' WHERE command_id='91'")
		return clear(eui, r)
	}
	ack := h.runCleanup(unclaimValve, "cancel,"+membershipValve+",ack")
	jwrWant(t, ack.Get("valveCleanup"), `{"outcome":"clearing_scheduled","reason":null,"attempted":true,"device_eui":"A840410000000001","schedules_cleared":1,"clearing_downlinks_sent":2,"in_flight_cancel":"cancelled","in_flight_cancel_error":null,"whole_queue_flushed":true,"may_still_hold_plan":true,"plan_clear_confirmed":false,"final":true}`)
	h.check(cleanupMarker, rainJSON(ack))
	h.check(queuePendingForCleanup, rainJSON(ack))
	h.check("SELECT retry_count||':'||last_error||':'||created_at FROM command_ack_outbox", "3:prior:before")
	h.check("SELECT count(*)>0 AND sum(state='QUEUED')=count(*) FROM valve_schedule_pushes", "1")
	prior := jwoTestParse(t, h.prior)
	for _, key := range []string{"valveCleanup", "reason", "detail"} {
		prior.Set(jsvalue.Property(key, ack.Get(key)))
	}
	jwrWant(t, ack, rainJSON(prior))
	before := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
	jwrWant(t, h.runCleanup(unclaimFree, "ack"), rainJSON(ack))
	h.check("SELECT count(*) FROM sync_outbox", before)
}

func TestSyncUnclaimCleanupNoPlan(t *testing.T) {
	h := newCleanupRig(t, false)
	cancel := h.post.cancel
	h.post.cancel = func(eui string) (jsvalue.Value, error) {
		_, _ = cancel(eui)
		return jwoTestParse(t, `{"state":"already_running","results":[{"outcome":"already_running","expected_close_at":"12:30"},{"outcome":"ignored","expected_close_at":"13:30"},{"outcome":"already_running","expected_close_at":"12:10"}]}`), nil
	}
	// #877: no stored schedule still sends the scheduler deactivate.
	ack := h.runCleanup(unclaimValve, "cancel,"+membershipValve+",ack")
	jwrWant(t, ack, `"valve_cleanup_clearing_scheduled: open_running: closes by itself at 12:30"`, "reason")
	jwrWant(t, ack, "true", "valveCleanup", "may_still_hold_plan")
	jwrWant(t, ack, "true", "valveCleanup", "whole_queue_flushed")
	jwrWant(t, ack, "true", "valveCleanup", "final")
	h.check(cleanupMarker, rainJSON(ack))
}

func TestSyncUnclaimCleanupSource(t *testing.T) {
	h := newCleanupRig(t, true)
	historyRun(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES ('A840410000000005','Other','STREGA_VALVE',1,1,'a','a')`,
		strings.NewReplacer("'conditional'", "'other'", membershipValve, cleanupOther).Replace(membershipSchedule),
		`CREATE TEMP TRIGGER sensor_amend AFTER UPDATE ON applied_commands BEGIN UPDATE command_ack_outbox SET retry_count=99; END`)
	clear := h.post.clear
	h.post.clear = func(eui string, r jsvalue.Value) (jsvalue.Value, error) {
		result, err := clear(eui, r)
		if len(h.calls) == 1 {
			return jsvalue.Value{}, errors.New("first clear failed")
		}
		return result, err
	}
	ack := h.runCleanup(unclaimSource, membershipValve+","+cleanupOther+",ack")
	jwrWant(t, ack, "null", "valveCleanup", "in_flight_cancel")
	jwrWant(t, ack, "true", "valveCleanup", "final")
	jwrWant(t, ack, "false", "valveCleanup", "may_still_hold_plan")
	h.check(cleanupMarker, rainJSON(ack))
	h.check("SELECT retry_count FROM command_ack_outbox", "0")
	h.check("SELECT count(DISTINCT device_eui) FROM valve_schedule_pushes WHERE state='QUEUED'", "2")
}

func TestSyncUnclaimCleanupDelivery(t *testing.T) {
	for _, missing := range []bool{false, true} {
		h := newCleanupRig(t, false)
		cancel := h.post.cancel
		h.post.cancel = func(eui string) (jsvalue.Value, error) {
			v, err := cancel(eui)
			if missing {
				h.b.historyExec(t, "DELETE FROM command_ack_outbox")
			} else {
				h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='before'")
			}
			return v, err
		}
		ack := h.runCleanup(unclaimValve, "cancel,"+membershipValve+",ack")
		h.check(cleanupMarker, rainJSON(ack))
		jwrWant(t, ack, "true", "valveCleanup", "final")
		if missing {
			h.check("SELECT count(*) FROM command_ack_outbox", "0")
			continue
		}
		h.check("SELECT count(*) FROM command_ack_outbox", "2")
		h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at='before'", h.prior)
		h.check(queuePendingForCleanup, rainJSON(ack))
	}
}

func TestSyncUnclaimCleanupRollback(t *testing.T) {
	for _, missing := range []bool{false, true} {
		h := newCleanupRig(t, true)
		clear := h.post.clear
		h.post.clear = func(eui string, r jsvalue.Value) (jsvalue.Value, error) {
			if missing {
				h.b.historyExec(t, "DELETE FROM applied_commands")
			} else {
				h.b.historyExec(t, `CREATE TEMP TRIGGER fail_amend BEFORE UPDATE OF payload_json ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
			}
			return clear(eui, r)
		}
		ack := h.runCleanup(unclaimValve, "cancel,"+membershipValve+",ack")
		jwrWant(t, ack, h.prior)
		h.check(queuePendingForCleanup, h.prior)
		h.check("SELECT user_id IS NULL FROM devices WHERE deveui='"+membershipValve+"'", "1")
		if missing {
			h.check("SELECT count(*) FROM applied_commands", "0")
		} else {
			h.check(cleanupMarker, h.prior)
		}
	}
}

func TestSyncUnclaimCleanupFailures(t *testing.T) {
	h := newCleanupRig(t, true)
	cancel, clear := h.post.cancel, h.post.clear
	h.post.cancel = func(eui string) (jsvalue.Value, error) {
		_, _ = cancel(eui)
		return jsvalue.Value{}, errors.New("private cancel")
	}
	h.post.clear = func(eui string, r jsvalue.Value) (jsvalue.Value, error) {
		_, _ = clear(eui, r)
		return jsvalue.Value{}, errors.New("private clear")
	}
	ack := h.runCleanup(unclaimValve, "cancel,"+membershipValve+",ack")
	reason := `"valve_cleanup_clearing_scheduled: clear_send_pending: transport_failed; in_flight_cancel_uncertain: cancel_failed"`
	jwrWant(t, ack, reason, "reason")
	jwrWant(t, ack, reason, "detail")
	jwrWant(t, ack, "false", "valveCleanup", "whole_queue_flushed")
	jwrWant(t, ack, "true", "valveCleanup", "final")
	h.check(cleanupMarker, rainJSON(ack))
	h.check("SELECT count(*)>0 AND sum(state='QUEUED')=count(*) FROM valve_schedule_pushes", "1")
}

func TestSyncUnclaimCleanupMatrix(t *testing.T) {
	h := newCleanupRig(t, true)
	prior := h.deliver(unclaimItem(91, unclaimValve), "APPLIED")
	for _, tc := range []struct{ flight, results, note, flushed, sent string }{
		{`{"state":"none_active"}`, `[{"device_eui":"other","sent":99,"flush":{"ok":true}},{"sent":1,"readiness":{"state":"FAILED","reason":"offline"}}]`, "clear_send_pending: offline", "false", "1"},
		{`{"state":"handed_off"}`, `[{"transport_uncertain":true},{"sent":2,"flush":{"skipped":true,"phase":"busy","ok":true}},{"device_eui":"a840410000000001","sent":3}]`, "clear_waits_for: busy; queued_open_may_have_been_sent", "false", "5"},
		{`{"state":"not_attempted","error":"transport_unavailable"}`, `[{"flush":{"ok":true}}]`, "in_flight_cancel_not_attempted: transport_unavailable", "true", "0"},
		{`{"state":"uncertain","whole_queue_flushed":true}`, `[{"flush":{"skipped":true}}]`, "clear_waits_for: owner; in_flight_cancel_uncertain", "true", "0"},
		// #877: no client config: nothing attempted, the clear stays pending.
		{`{"state":"not_attempted","error":"transport_unavailable"}`, `[{"sent":0,"attempted":0,"pending":true,"reason":"transport_unavailable","readiness":{"state":"PENDING","reason":"awaiting_clear_ack"}}]`,
			"clear_send_pending: transport_unavailable; in_flight_cancel_not_attempted: transport_unavailable", "false", "0"},
	} {
		got := finalUnclaimAck(prior, jwoTestParse(t, tc.flight), jwoTestParse(t, tc.results).List)
		jwrWant(t, got, fmt.Sprintf("%q", tc.note), "valveCleanup", "reason")
		jwrWant(t, got, tc.flushed, "valveCleanup", "whole_queue_flushed")
		jwrWant(t, got, tc.sent, "valveCleanup", "clearing_downlinks_sent")
		jwrWant(t, got, "true", "valveCleanup", "may_still_hold_plan")
		jwrWant(t, got, "false", "valveCleanup", "plan_clear_confirmed")
	}
}

func TestSyncUnclaimCleanupSkip(t *testing.T) {
	h := newCleanupRig(t, false)
	jwrWant(t, h.runCleanup(`{"deviceEui":"missing"}`, "ack"), `"REJECTED_PERMANENT"`, "result")
	h = newCleanupRig(t, false)
	h.deliver(unclaimItem(90, `{"deviceEui":"A840410000000001","syncVersion":4}`), "APPLIED")
	jwrWant(t, h.runCleanup(`{"deviceEui":"A840410000000001","syncVersion":4}`, "ack"), "true", "valveCleanup", "final")
}

func TestSyncUnclaimCleanupOwners(t *testing.T) {
	h := newCleanupRig(t, false)
	cmd := flagsPoll(t, h.cycleRig, unclaimItem(91, unclaimValve))
	empty := h.post
	empty.clear = nil
	if h.b.applyUnclaimCleanup(t.Context(), cmd, empty) == nil {
		t.Fatal("missing seam")
	}
	h.silent()
	h.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result,intent_hash) VALUES('91','owner','OTHER','then','APPLIED','bound')`)
	for _, want := range []error{errAckProtected, errScheduleOwner} {
		if want == errScheduleOwner {
			h.b.historyExec(t, "UPDATE applied_commands SET intent_hash=NULL,result='IN_PROGRESS'")
		}
		if err := h.b.applyUnclaimCleanup(t.Context(), cmd, h.post); !errors.Is(err, want) || len(h.calls) != 0 {
			t.Fatal(err, h.calls)
		}
	}
}
