package main

import (
	"context"
	"errors"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
	"sync/atomic"
	"testing"
	"time"
)

func qualifiedTick(t *testing.T, h *editRig, r *policyDueRecorder) policyDueSummary {
	t.Helper()
	s, err := h.b.runRecordedPolicyDue(context.Background(), policyTick, r)
	if err != nil || len(s.failures) != 0 || !s.trusted {
		t.Fatal(s, err)
	}
	return s
}

func qualifiedRecorder(t *testing.T) *policyDueRecorder {
	return &policyDueRecorder{qualify: editQualified, record: func(string, jsvalue.Value) (string, error) { t.Fatal("unexpected recorded dispatch"); return "", nil }}
}

func qualifiedHold(t *testing.T, h *editRig) *policyDueRecorder {
	t.Helper()
	r := qualifiedRecorder(t)
	r.qualify = func(v jsvalue.Value) jsvalue.Value {
		if v.Get("qualification_context").Truthy() {
			return stockPolicyQualification()
		}
		return editQualified(v)
	}
	if s := qualifiedTick(t, h, r); s.deferred != 1 || s.decided != 0 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "RESERVED")
	membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
	r.qualify = editQualified
	return r
}

func TestPolicyQualifiedDispatch(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	outbox := jwrDB(t, h.b, "SELECT count(*) FROM sync_outbox")
	r := qualifiedRecorder(t)
	calls := 0
	r.record = func(id string, s jsvalue.Value) (string, error) {
		calls++
		if id == "" || writerTail(&h.b.valves, membershipValve) == nil {
			t.Fatal("missing owner or writer")
		}
		membershipRead(t, h.b, "SELECT state||':'||command_id FROM irrigation_occurrences", "ATTEMPTED:"+id)
		membershipRead(t, h.b, "SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations", "ATTEMPTED")
		jwrWant(t, s, "2", "fPort")
		jwrWant(t, s, `"4114"`, "bytes_hex")
		jwrWant(t, s, `"2026-01-04T06:30:59.000Z"`, "queue_expires_at")
		jwrWant(t, s, `"2026-01-04T07:51:00.000Z"`, "exclusion_end_at")
		return "fixture", nil
	}
	if s := qualifiedTick(t, h, r); s.decided != 1 || s.dispatched != 1 {
		t.Fatal(s)
	}
	if s := qualifiedTick(t, h, r); s.decided != 0 || calls != 1 {
		t.Fatal(s, calls)
	}
	membershipRead(t, h.b, "SELECT state||':'||queue_id||':'||reserved_minutes FROM irrigation_occurrences", "SENT:fixture:20")
	membershipRead(t, h.b, "SELECT count(*) FROM sync_outbox", outbox)
	row := policyCall(t, h, "decisions", "", 200).Get("decisions").List[0]
	jwrWant(t, row, `"IRRIGATE"`, "decision")
	jwrWant(t, row, `"synthetic"`, "decision_evidence", "effect_snapshot", "qualification", "identity")
	jwrWant(t, editorGET(t, h), `"condition_met"`, "last_result", "decision_reason")
}

func TestPolicyQualifiedBudget(t *testing.T) {
	for _, v := range []struct{ sql, reason string }{
		{"UPDATE irrigation_policies SET max_daily_minutes=19", "daily_limit"},
		{editPending, "recent_irrigation"},
		{`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,due_at,device_eui,command_id,state,reserved_minutes,reservation_start_at,reservation_end_at) VALUES('prior','2026-01-03','23:30','2026-01-03T23:30Z','A840410000000001','prior','SENT',230,'2026-01-03T23:30:00Z','2026-01-04T03:40:00Z')`, "daily_limit"},
	} {
		h := policyDueRig(t, true, policySample)
		h.b.historyExec(t, v.sql)
		if s := qualifiedTick(t, h, qualifiedRecorder(t)); s.skipped != 1 {
			t.Fatal(s)
		}
		membershipRead(t, h.b, "SELECT decision_reason FROM irrigation_occurrences WHERE schedule_uuid='conditional'", v.reason)
	}
}

func TestPolicyQualifiedPhysicalReport(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	historyRun(t, h.b, editPending, `UPDATE valve_actuation_expectations SET command_id=NULL,reconciliation_state='UNKNOWN',transport_json='{"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":"2026-01-03T23:45:00Z","latest_possible_end_at":"2026-01-04T00:10:00Z"}}'`)
	qualifiedTick(t, h, qualifiedRecorder(t))
	policyTickResult(t, h, "SKIPPED", "recent_irrigation")
}

func TestPolicyQualifiedLocalDays(t *testing.T) {
	loc := jstimezone.Location("Europe/Zurich")
	day := time.Date(2026, 3, 29, 0, 0, 0, 0, loc)
	u := policyUsage{"2026-03-28": 0, "2026-03-29": 0, "2026-03-30": 0}
	if !u.charge(loc, day.Add(-time.Minute), day.AddDate(0, 0, 1), 0, true) || u["2026-03-28"] != 1 || u["2026-03-29"] != 1380 || u["2026-03-30"] != 0 {
		t.Fatal(u)
	}
	if !u.charge(loc, day.Add(-time.Minute), day.Add(time.Minute), 20, false) || u["2026-03-28"] != 21 || u["2026-03-29"] != 1400 {
		t.Fatal(u)
	}
}

func TestPolicyQualifiedResume(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	r := qualifiedHold(t, h)
	id := jwrDB(t, h.b, "SELECT command_id FROM irrigation_occurrences")
	h.b.historyExec(t, "DELETE FROM device_data")
	r.record = func(command string, s jsvalue.Value) (string, error) {
		if id != command {
			t.Fatal(command)
		}
		return "resumed", nil
	}
	if s := qualifiedTick(t, h, r); s.dispatched != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT queue_id FROM irrigation_occurrences", "resumed")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_actuation_expectations", "1")
}

func TestPolicyQualifiedPaused(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	r := qualifiedHold(t, h)
	h.b.historyExec(t, "INSERT INTO valve_settings(device_eui,scheduler_status) VALUES('"+membershipValve+"','DEACTIVATED') ON CONFLICT(device_eui) DO UPDATE SET scheduler_status='DEACTIVATED'")
	if s := qualifiedTick(t, h, r); s.skipped != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "EXPIRED")
	membershipRead(t, h.b, "SELECT reconciliation_state||':'||cancel_reason FROM valve_actuation_expectations", "CANCELLED:scheduler_paused")
}

func TestPolicyQualifiedCutoff(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	r := qualifiedRecorder(t)
	n := 0
	r.now = func() time.Time {
		n++
		if n == 1 {
			return policyTick
		}
		return policyTick.Add(31*time.Minute - time.Second)
	}
	if s := qualifiedTick(t, h, r); s.skipped != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT state||':'||decision_reason FROM irrigation_occurrences", "EXPIRED:command_expired")
}

func TestPolicyQualifiedRecovery(t *testing.T) {
	for _, phase := range []string{"INTENT", "ATTEMPTED", "ACCEPTED"} {
		h := policyDueRig(t, true, policySample)
		r := qualifiedHold(t, h)
		historyRun(t, h.b, `UPDATE irrigation_occurrences SET state='ATTEMPTED',attempted_at=due_at`, `UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$.phase','`+phase+`','$.queue_id','known')`, "UPDATE valve_schedules SET deleted_at='2026-01-04T06:00:00Z'", "UPDATE irrigation_policies SET enabled=0")
		s := qualifiedTick(t, h, r)
		if s.recovered != 1 || s.dispatched != 0 {
			t.Fatal(s)
		}
		if phase == "ACCEPTED" {
			membershipRead(t, h.b, "SELECT state||':'||queue_id FROM irrigation_occurrences", "SENT:known")
		} else {
			if s.unknown != 1 {
				t.Fatal(s)
			}
			membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "UNKNOWN")
		}
		if s = qualifiedTick(t, h, r); s.decided != 0 {
			t.Fatal(s)
		}
	}
}

func TestPolicyQualifiedReceipt(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	h.b.historyExec(t, `CREATE TRIGGER lose_sent BEFORE UPDATE OF state ON irrigation_occurrences WHEN NEW.state='SENT' BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	r := qualifiedRecorder(t)
	r.record = func(string, jsvalue.Value) (string, error) { return "receipt", nil }
	s, err := h.b.runRecordedPolicyDue(context.Background(), policyTick, r)
	if err != nil || len(s.failures) != 1 {
		t.Fatal(s, err)
	}
	membershipRead(t, h.b, "SELECT state FROM irrigation_occurrences", "ATTEMPTED")
	membershipRead(t, h.b, "SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations", "ACCEPTED")
	h.b.historyExec(t, "DROP TRIGGER lose_sent")
	if s = qualifiedTick(t, h, qualifiedRecorder(t)); s.recovered != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT queue_id FROM irrigation_occurrences", "receipt")
}

func TestPolicyQualifiedRollback(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	h.b.historyExec(t, `CREATE TRIGGER fail_owner BEFORE INSERT ON valve_actuation_expectations BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	s, err := h.b.runRecordedPolicyDue(context.Background(), policyTick, qualifiedRecorder(t))
	if err != nil || len(s.failures) != 1 {
		t.Fatal(s, err)
	}
	for _, table := range []string{"irrigation_occurrences", "valve_actuation_expectations"} {
		membershipRead(t, h.b, "SELECT count(*) FROM "+table, "0")
	}
	membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
}

func TestPolicyQualifiedUncertain(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	r := qualifiedRecorder(t)
	r.record = func(string, jsvalue.Value) (string, error) { return "", errors.New("uncertain") }
	if s := qualifiedTick(t, h, r); s.unknown != 1 {
		t.Fatal(s)
	}
	membershipRead(t, h.b, "SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations", "UNKNOWN")
	if s := qualifiedTick(t, h, qualifiedRecorder(t)); s.decided != 0 {
		t.Fatal(s)
	}
}

func TestPolicyQualifiedConcurrent(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	var calls atomic.Int32
	r := qualifiedRecorder(t)
	r.record = func(string, jsvalue.Value) (string, error) { calls.Add(1); return "one", nil }
	done := make(chan policyDueSummary, 2)
	for i := 0; i < 2; i++ {
		go func() {
			s, err := h.b.runRecordedPolicyDue(context.Background(), policyTick, r)
			if err != nil {
				t.Error(err)
			}
			done <- s
		}()
	}
	a, b := <-done, <-done
	if len(a.failures)+len(b.failures) != 0 || calls.Load() != 1 || a.dispatched+b.dispatched != 1 {
		t.Fatal(a, b)
	}
}

func TestPolicyQualifiedPreAcceptance(t *testing.T) {
	for _, failure := range []error{errPolicyPreflight, errPolicyRejected} {
		h := policyDueRig(t, true, policySample)
		r := qualifiedRecorder(t)
		r.record = func(string, jsvalue.Value) (string, error) { return "", failure }
		if s := qualifiedTick(t, h, r); s.unknown != 1 {
			t.Fatal(s)
		}
		membershipRead(t, h.b, "SELECT state||':'||decision_reason FROM irrigation_occurrences", "EXPIRED:command_expired")
		if s := qualifiedTick(t, h, qualifiedRecorder(t)); s.decided != 0 {
			t.Fatal(s)
		}
	}
}
