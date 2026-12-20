package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The 6a timers: names, 60 s cadence and the inject first fires of 0.9
// (flows.json valve-observe-tick 35 s, strega-reconciliation-tick 10 s,
// conditional-due-tick 25 s). All three run under tick()'s read lock.
func TestValve6aTimerRegistration(t *testing.T) {
	for _, tc := range []struct {
		name string
		boot time.Duration
	}{
		{"valve-observe-tick", 35 * time.Second},
		{"strega-reconciliation-tick", 10 * time.Second},
		{"conditional-due-tick", 25 * time.Second},
	} {
		timer := timers[tc.name]
		if timer == nil || timer.boot != tc.boot || timer.period != time.Minute || timer.next != nil || timer.ownLocks {
			t.Errorf("%s: %+v", tc.name, timer)
		}
	}
}

// dueSamples counts policyDueClockSample calls for one test.
func dueSamples(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	saved := policyDueClockSample
	policyDueClockSample = func(*backend) { n.Add(1) }
	t.Cleanup(func() { policyDueClockSample = saved })
	return &n
}

// The production form: no recorder, no recordValve hook. A MET result is
// SKIPPED qualification_unavailable before any reservation; the checkpoint
// advances; nothing is sent and no error is counted.
func TestConditionalDueTickStock(t *testing.T) {
	h := policyDueRig(t, true, policySample)
	h.b.recordValve = nil
	samples := dueSamples(t)
	if err := h.b.tick(context.Background(), "conditional-due-tick"); err != nil {
		t.Fatal(err)
	}
	if v := h.b.errorCounts.value(); v.Kind != jsvalue.Undefined {
		t.Fatal(valveJSON(v))
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_actuation_expectations", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences WHERE state<>'SKIPPED' OR command_id IS NOT NULL", "0")
	membershipRead(t, h.b, "SELECT count(*)>0 FROM irrigation_occurrences", "1")
	if jwrDB(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state") == "2026-01-04T05:59:00.000Z" {
		t.Fatal("checkpoint held")
	}
	if n := samples.Load(); n < 2 {
		t.Fatalf("samples = %d", n)
	}
	// Fixed time: the MET evaluation stops at qualification.
	h = policyDueRig(t, true, policySample)
	h.b.recordValve = nil
	policyTickCheck(t, h, policyTick.Add(10*time.Minute), 1)
	e := policyTickResult(t, h, "SKIPPED", "qualification_unavailable")
	jwrWant(t, e, `"MET"`, "evaluation", "status")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_actuation_expectations", "0")
}

// Divergence from 0.9 (named in the dispatch inventory): a pre-existing
// RESERVED or ATTEMPTED owner is not resumed or recovered by the stock tick.
// 0.9's runDue resumes a RESERVED owner (send through its transport) and
// recovers an ATTEMPTED one; Go defers both, writes nothing and holds the
// checkpoint. A RESERVED owner takes one clock sample (0.9 takes the
// per-candidate and the final one); an ATTEMPTED owner takes none.
func TestConditionalDueStockKeepsOwnersDeferred(t *testing.T) {
	for state, want := range map[string]int32{"RESERVED": 2, "ATTEMPTED": 1} {
		t.Run(state, func(t *testing.T) {
			h := policyDueRig(t, false, `UPDATE irrigation_policies SET enabled=0`,
				`INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,device_eui,due_at,state,policy_sync_version,schedule_sync_version,command_id)
 SELECT 'conditional','2025-12-30','06:00',policy_uuid,zone_uuid,'A840410000000001','2025-12-30T06:00:00Z','`+state+`',1,1,'owner-1' FROM irrigation_policies`)
			h.b.recordValve = nil
			samples := dueSamples(t)
			before := jwrDB(t, h.b, "SELECT json_group_array(json_array(state,updated_at,decision,command_id)) FROM irrigation_occurrences")
			if err := h.b.tick(context.Background(), "conditional-due-tick"); err != nil {
				t.Fatal(err)
			}
			membershipRead(t, h.b, "SELECT json_group_array(json_array(state,updated_at,decision,command_id)) FROM irrigation_occurrences", before)
			membershipRead(t, h.b, "SELECT last_trusted_tick_at FROM irrigation_runtime_state", "2026-01-04T05:59:00.000Z")
			membershipRead(t, h.b, "SELECT count(*) FROM valve_actuation_expectations", "0")
			if n := samples.Load(); n != want {
				t.Fatalf("samples = %d, want %d", n, want)
			}
		})
	}
}

// worker.js sampling points: at entry (also when the lower bound refuses),
// per candidate after its bounds are read (not for a malformed bound), and
// none for a replayed owner.
func TestConditionalDueClockSamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  []string
		at   time.Time
		want int32
	}{
		{"no candidate", []string{"UPDATE irrigation_policies SET enabled=0"}, policyTick, 1},
		{"lower bound", []string{"UPDATE irrigation_runtime_state SET last_decided_due_at='2026-01-04T07:00:00Z'"}, policyTick, 1},
		{"candidate", nil, policyTick, 2},
		{"malformed sample", []string{"INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000002','garbage',40)"}, policyTick, 1},
		{"future sample", []string{"INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000002','2026-01-04T06:01:00Z',40)"}, policyTick, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := policyDueRig(t, false, append([]string{policySample}, tc.sql...)...)
			samples := dueSamples(t)
			if _, err := h.b.runPolicyDue(context.Background(), tc.at); err != nil {
				t.Fatal(err)
			}
			if n := samples.Load(); n != tc.want {
				t.Fatalf("samples = %d, want %d", n, tc.want)
			}
		})
	}
	// A replayed occurrence takes the entry sample only.
	h := policyDueRig(t, false, policySample)
	policyTickCheck(t, h, policyTick, 1)
	samples := dueSamples(t)
	policyTickCheck(t, h, policyTick, 0)
	if n := samples.Load(); n != 1 {
		t.Fatalf("replay samples = %d", n)
	}
}

// The projections run after every completed runDue, the refused clock
// included, and read the runtime clock once. A failed publication leaves
// the decisions in place.
func TestConditionalDueProjections(t *testing.T) {
	h := policyDueRig(t, false, policySample, "UPDATE irrigation_runtime_state SET last_decided_due_at='2026-01-04T07:00:00Z'")
	var clocks, warned atomic.Int32
	h.b.projections = &policyPublisher{
		now: func() time.Time { return policyTick },
		clock: func() jsvalue.Value {
			clocks.Add(1)
			return jsvalue.Obj(jsvalue.Property("trusted", jsvalue.Bool(false)), jsvalue.Property("reason", jsvalue.Str("clock_untrusted_missing_marker")))
		},
		warn: func(error) { warned.Add(1) },
	}
	if s, err := h.b.runPolicyDue(context.Background(), policyTick); err != nil || s.trusted {
		t.Fatal(s, err)
	}
	if clocks.Load() != 1 || warned.Load() != 0 {
		t.Fatal(clocks.Load(), warned.Load())
	}
	h.b.historyExec(t, "UPDATE irrigation_runtime_state SET last_decided_due_at=NULL")
	h.b.projections.now = nil // publish refuses: "projection time required"
	policyTickCheck(t, h, policyTick, 1)
	if warned.Load() != 1 {
		t.Fatal(warned.Load())
	}
	policyTickResult(t, h, "SKIPPED", "plan_update_pending")
	// A failed checkpoint advance is runDue's throw: no projection.
	h.b.projections.now = func() time.Time { return policyTick }
	h.b.historyExec(t, `CREATE TRIGGER fail_tick BEFORE UPDATE ON irrigation_runtime_state BEGIN SELECT RAISE(ABORT,'fixture'); END`)
	clocks.Store(0)
	if _, err := h.b.runPolicyDue(context.Background(), policyTick); err == nil {
		t.Fatal("advance failure")
	}
	if clocks.Load() != 0 {
		t.Fatal(clocks.Load())
	}
}

// The samples reach clock.js's rejection records: a backward marker read at
// the entry sample is persisted even when there is nothing to decide.
func TestConditionalDueClockRecords(t *testing.T) {
	r := newClockRig(t)
	signature := r.backward()
	h := policyDueRig(t, false, "UPDATE irrigation_policies SET enabled=0")
	if _, err := h.b.runPolicyDue(context.Background(), policyTick); err != nil {
		t.Fatal(err)
	}
	if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_backward") {
		t.Fatalf("record %q", primary)
	}
}

// The eventtrace worker replaces the stock tick under the read lock that
// tick() would have held.
func TestConditionalDueTraceHook(t *testing.T) {
	h := policyDueRig(t, false)
	saved := conditionalDueTraceTick
	t.Cleanup(func() { conditionalDueTraceTick = saved })
	called := false
	conditionalDueTraceTick = func(b *backend, _ context.Context) error {
		called = true
		if b.writes.TryLock() {
			b.writes.Unlock()
			t.Error("read lock not held")
		}
		return errors.New("trace")
	}
	if err := h.b.tick(context.Background(), "conditional-due-tick"); err == nil || err.Error() != "trace" || !called {
		t.Fatal(err, called)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_occurrences", "0")
}

// Fable P5, pinned on the recorder path: an unbounded safe-close effect
// stamped under a forward-jumped wall clock keeps a conditional open busy
// while its later CLOSED observation is still before the stamp (effects.js
// observationState: close >= attempt). With the stamp before the close the
// same effect releases and the open is recorded. The row carries no
// command id, so the daily budget admits it and only the valve guard
// decides.
func TestPolicyQualifiedForwardJumpBusy(t *testing.T) {
	for attempted, want := range map[string]string{"2026-01-05T00:00:00.000Z": "busy", "2026-01-04T04:00:00.000Z": "dispatch"} {
		t.Run(attempted, func(t *testing.T) {
			transport := `{"phase":"ACCEPTED","queue_id":"q-safe","attempted_at":"` + attempted + `","effect_snapshot":` + unboundedGolden(1000) + `}`
			h := policyDueRig(t, true, policySample, vae{"expectation_id": "'safe-close'", "command_id": "NULL",
				"commanded_at": "'2026-01-02T00:00:00.000Z'", "commanded_duration_seconds": "0", "expected_close_at": "'2026-01-02T00:00:00.000Z'",
				"reconciliation_state": "'OBSERVED_COMPLETE'", "observed_close_at": "'2026-01-04T05:00:00.000Z'",
				"transport_json": "'" + strings.ReplaceAll(transport, "'", "''") + "'"}.sql())
			r := qualifiedRecorder(t)
			calls := 0
			r.record = func(string, jsvalue.Value) (string, error) { calls++; return "fixture", nil }
			s := qualifiedTick(t, h, r)
			switch want {
			case "busy":
				if s.skipped != 1 || calls != 0 {
					t.Fatal(s, calls)
				}
				membershipRead(t, h.b, "SELECT decision_reason FROM irrigation_occurrences", "valve_busy")
			default:
				if calls != 1 {
					t.Fatal(s, calls)
				}
			}
		})
	}
}
