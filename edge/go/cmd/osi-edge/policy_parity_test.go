package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

// Synthetic parity fixtures for push.js sendPreparedRevision on the policy
// routes: the revision checks, the claim and outcome writes, the conflict
// rule and the route's unavailable transport. Synthetic devices only.

const parityGen1 = "INSERT INTO valve_settings(device_eui,strega_generation) VALUES('" + membershipValve + "','GEN1')"

// parityExpiredSend is push.js sendPreparedRevision with no conflict and a
// pending observation (push.js:619-622): the flush is skipped and every
// required frame is sent.
const parityExpiredSend = `{"sent":7,"flush":{"ok":true,"phase":"SKIPPED_PENDING_OBSERVATION","skipped":true},"results":[{"push_id":"<id1>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000001"},{"push_id":"<id2>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000002"},{"push_id":"<id3>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000003"},{"push_id":"<id4>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000004"},{"push_id":"<id5>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000005"},{"push_id":"<id6>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000006"},{"push_id":"<id7>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000007"}],"readiness":{"state":"PENDING","revision":"<id8>","reason":"awaiting_clear_ack"}}`

func newParityRig(t *testing.T, sql ...string) (*editRig, *stockRadio) {
	t.Helper()
	return newStockPolicyRig(t, append([]string{membershipSWTPolicy, membershipSchedule, parityGen1}, sql...)...)
}

func parityEnqueues(t *testing.T, radio *stockRadio) int {
	t.Helper()
	n := 0
	for _, call := range radio.take() {
		if strings.HasPrefix(call, "enqueue ") {
			n++
		}
	}
	return n
}

func parityResetQueue(radio *stockRadio, hook func(int)) {
	radio.mu.Lock()
	defer radio.mu.Unlock()
	radio.queued, radio.onEnqueue = 0, hook
}

// The revision is read before the send, before every frame and at the
// readiness write; a revision that moved on ends the send as 0.9 does.
func TestPolicyParityStaleRevision(t *testing.T) {
	h, radio := newParityRig(t)
	supersede := func(n int) func(int) {
		return func(count int) {
			if count == n {
				if _, err := h.b.db.ExecContext(context.Background(), `UPDATE valve_settings
					SET conditional_control_json=json_set(conditional_control_json,'$.desired_revision','synthetic-later-revision')`); err != nil {
					t.Error(err)
				}
			}
		}
	}

	// Moved on after the first frame: no further frame, no readiness write.
	parityResetQueue(radio, supersede(1))
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockExact(t, "mid-loop", v.Get("send"), `{"obsolete":true,"sent":1}`)
	if n := parityEnqueues(t, radio); n != 1 {
		t.Fatal("enqueues", n)
	}
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.reason')||':'||json_extract(conditional_control_json,'$.readiness.revision') FROM valve_settings",
		"awaiting_clear_ack:"+v.Get("revision").MustString())

	// Moved on during the last frame: every result, no readiness write.
	parityResetQueue(radio, supersede(7))
	v = policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockExact(t, "after the last frame", v.Get("send"), `{"obsolete":true,"sent":7,"results":[{"push_id":"<id1>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000001"},{"push_id":"<id2>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000002"},{"push_id":"<id3>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000003"},{"push_id":"<id4>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000004"},{"push_id":"<id5>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000005"},{"push_id":"<id6>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000006"},{"push_id":"<id7>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000007"}]}`)
	stockClearCalls(t, radio)
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.revision') FROM valve_settings", v.Get("revision").MustString())

	// Stale before the send: nothing is read from or sent to the radio.
	parityResetQueue(radio, nil)
	send, err := h.b.sendPreparedPolicyRevision(context.Background(), membershipValve, jsvalue.Str("synthetic-stale-revision"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stockExact(t, "stale before the send", send, `{"obsolete":true,"sent":0}`)
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
}

// A claim write that fails before a frame leaves fails the request after
// the commit: the frames already accepted stay, no other frame leaves, no
// readiness is written and nobody is notified.
func TestPolicyParityClaimFault(t *testing.T) {
	h, radio := newStockPolicyRig(t, editWeekly)
	notified := 0
	h.b.recordPolicy = func(policyIntent) jsvalue.Value { notified++; return jsvalue.Value{} }
	h.b.historyExec(t, `CREATE TRIGGER synthetic_claim BEFORE UPDATE OF transport_json ON valve_schedule_pushes
		WHEN json_extract(NEW.transport_json,'$.phase')='ATTEMPTED'
		AND (SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='ACCEPTED')>=1
		BEGIN SELECT RAISE(ABORT,'synthetic claim failure'); END`)
	const request = `{"expected_policy_version":null,"condition":` + editCondition + `,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"` + editID + `","expected_sync_version":0,"execution":"conditional"}]}`
	w := membershipCall(h.b, "PUT", editorPath, h.token, request)
	membershipExpect(t, w, 500, "")
	if got := w.Body.String(); got != `{"error":"SQLITE_CONSTRAINT","reason":"SQLITE_CONSTRAINT","message":"SQLITE_CONSTRAINT: synthetic claim failure","affected_ids":[]}` {
		t.Fatal(got)
	}
	if calls := radio.take(); strings.Join(calls[:2], ",") != "get "+membershipValve+",flush "+membershipValve || len(calls) != 3 {
		t.Fatal(calls)
	}
	if notified != 0 {
		t.Fatal("notified", notified)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies WHERE sync_version=1", "1")
	membershipRead(t, h.b, `SELECT group_concat(coalesce(json_extract(transport_json,'$.phase'),'none'),',') FROM
		(SELECT transport_json FROM valve_schedule_pushes WHERE purpose='WEEKDAY_PLAN' AND state='QUEUED' ORDER BY rowid)`,
		"ACCEPTED,none,none,none,none,none,none")
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.reason') FROM valve_settings", "awaiting_clear_ack")
}

// The outcome write of a refused frame that fails is a failure of the
// request, as persistAttempt's throw is; no later frame leaves.
func TestPolicyParityOutcomeFault(t *testing.T) {
	h, radio := newParityRig(t)
	notified := 0
	h.b.recordPolicy = func(policyIntent) jsvalue.Value { notified++; return jsvalue.Value{} }
	radio.refuse(nil, status.Error(codes.InvalidArgument, "synthetic refusal"))
	h.b.historyExec(t, `CREATE TRIGGER synthetic_outcome BEFORE UPDATE OF transport_json ON valve_schedule_pushes
		WHEN json_extract(NEW.transport_json,'$.phase')='enqueue_rejected'
		BEGIN SELECT RAISE(ABORT,'synthetic outcome failure'); END`)
	jwrWant(t, policyCall(t, h, "retry-valve", policyTestRetry, 500), `{"error":"SQLITE_CONSTRAINT","reason":"SQLITE_CONSTRAINT","message":"SQLITE_CONSTRAINT: synthetic outcome failure","affected_ids":[]}`)
	if n := parityEnqueues(t, radio); n != 1 {
		t.Fatal("enqueues", n)
	}
	if notified != 0 {
		t.Fatal("notified", notified)
	}
}

// findConflict decides before the flush; its owner is the result's
// conflict and the readiness names its command.
func TestPolicyParityConflict(t *testing.T) {
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
		VALUES('synthetic-schedule','2026-01-02','06:00','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','%s')`
	for _, tc := range []struct{ name, setup, want, command string }{
		// An active linked occurrence without a finite horizon blocks, and
		// the owner carries occurrence_state.
		{"linked occurrence", editPending + ";" + strings.Replace(occurrence, "%s", "RESERVED", 1), `{"sent":0,"blocked":true,"casLost":false,"conflict":{"expectation_id":"pending","device_eui":"A840410000000001","zone_id":11,"command_id":"open-1","effect_key":null,"commanded_at":"<ts1>","commanded_duration_seconds":480,"expected_close_at":"<ts2>","flow_rate_lpm":null,"flow_rate_source":null,"estimated_gross_liters":null,"volume_source":"unknown","observed_open_at":null,"observed_close_at":null,"reconciliation_state":"PENDING_OBSERVATION","cancel_reason":null,"created_at":"<ts1>","valve_channel":null,"trigger":null,"transport_json":"{}","occurrence_state":"RESERVED"},"readiness":{"state":"BLOCKED","revision":"<id3>","reason":"active_conflict","command_id":"open-1"}}`, "open-1"},
		// A report-only physical run without a command blocks until its
		// latest possible end.
		{"physical run", `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at,transport_json)
			VALUES('reported','` + membershipValve + `',11,'2026-01-02T06:00:00.000Z',480,'2026-01-02T06:08:00.000Z','unknown','OBSERVED_CLOSED','2026-01-02T06:00:00.000Z',
			'{"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":null,"latest_possible_end_at":"2099-01-01T00:00:00.000Z"}}')`, `{"sent":0,"blocked":true,"casLost":false,"conflict":{"expectation_id":"reported","device_eui":"A840410000000001","zone_id":11,"command_id":null,"effect_key":null,"commanded_at":"<ts1>","commanded_duration_seconds":480,"expected_close_at":"<ts2>","flow_rate_lpm":null,"flow_rate_source":null,"estimated_gross_liters":null,"volume_source":"unknown","observed_open_at":null,"observed_close_at":null,"reconciliation_state":"OBSERVED_CLOSED","cancel_reason":null,"created_at":"<ts1>","valve_channel":null,"trigger":null,"transport_json":"{\"physical_run\":{\"version\":1,\"source\":\"explicit_report\",\"earliest_possible_start_at\":null,\"latest_possible_end_at\":\"<ts3>\"}}"},"readiness":{"state":"BLOCKED","revision":"<id4>","reason":"active_conflict","command_id":null}}`, "null"},
		// An opaque frame that moves water and is still in the queue.
		{"opaque frame", `UPDATE valve_settings SET conditional_control_json='{"opaque":[{"owner_id":"synthetic-opaque","queue_id":"00000000-0000-4000-8000-000000000042","phase":"ACCEPTED","fPort":2,"data":"AQ=="}]}'`, `{"sent":0,"blocked":true,"casLost":false,"conflict":{"command_id":"00000000-0000-4000-8000-000000000042","transport_phase":"ACCEPTED"},"readiness":{"state":"BLOCKED","revision":"<id1>","reason":"active_conflict","command_id":"00000000-0000-4000-8000-000000000042"}}`, "00000000-0000-4000-8000-000000000042"},
		// Stronger Go rule kept (CTO ruling, phase 6): 0.9 skips an
		// expectation whose occurrence is no longer active; without an
		// effect snapshot Go still blocks on its pending observation.
		{"inactive occurrence", editPending + ";" + strings.Replace(occurrence, "%s", "EXPIRED", 1), `{"sent":0,"blocked":true,"casLost":false,"conflict":{"expectation_id":"pending","device_eui":"A840410000000001","zone_id":11,"command_id":"open-1","effect_key":null,"commanded_at":"<ts1>","commanded_duration_seconds":480,"expected_close_at":"<ts2>","flow_rate_lpm":null,"flow_rate_source":null,"estimated_gross_liters":null,"volume_source":"unknown","observed_open_at":null,"observed_close_at":null,"reconciliation_state":"PENDING_OBSERVATION","cancel_reason":null,"created_at":"<ts1>","valve_channel":null,"trigger":null,"transport_json":"{}"},"readiness":{"state":"BLOCKED","revision":"<id3>","reason":"active_conflict","command_id":"open-1"}}`, "open-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var setup []string
			for _, statement := range strings.Split(tc.setup, ";") {
				setup = append(setup, statement)
			}
			h, radio := newParityRig(t, setup...)
			v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
			stockExact(t, tc.name, v.Get("send"), tc.want)
			if calls := radio.take(); len(calls) != 0 {
				t.Fatal(calls)
			}
			membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state')||':'||coalesce(json_extract(conditional_control_json,'$.readiness.command_id'),'null') FROM valve_settings",
				"BLOCKED:"+tc.command)
		})
	}
}

// The policy route's transport without a ChirpStack configuration fails
// each call; a send whose flush was skipped records every frame UNKNOWN, as
// unavailableTransport does. The valve tick's strict radio still refuses.
func TestPolicyParityUnavailableTransport(t *testing.T) {
	h, radio := newParityRig(t)
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	radio.take()
	revision := v.Get("revision")
	first := v.Get("required_push_ids").List[0].MustString()
	h.b.historyExec(t, `UPDATE valve_schedule_pushes SET transport_json='{"phase":"UNKNOWN"}' WHERE push_id='`+first+`'`)
	t.Setenv("CHIRPSTACK_API_URL", "")
	t.Setenv("CHIRPSTACK_API_KEY", "")
	ctx := context.Background()

	control, err := loadValveControl(ctx, h.b.db, membershipValve)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.b.sendConditionalClear(ctx, membershipValve, control, time.Now(), false); err == nil || !strings.Contains(err.Error(), "Valve transport did not confirm the write") {
		t.Fatal("strict radio:", err)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase') IS NOT NULL", "1")

	send, err := h.b.sendPreparedPolicyRevision(ctx, membershipValve, revision, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stockExact(t, "unavailable transport", send, `{"sent":6,"flush":{"ok":true,"phase":"SKIPPED_UNCERTAIN_TRANSPORT","skipped":true},"results":[{"push_id":"<id1>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}},{"push_id":"<id2>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}},{"push_id":"<id3>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}},{"push_id":"<id4>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}},{"push_id":"<id5>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}},{"push_id":"<id6>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}}],"readiness":{"state":"PENDING","revision":"<id7>","reason":"awaiting_clear_ack"}}`)
	membershipRead(t, h.b, `SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='UNKNOWN'
		AND json_extract(transport_json,'$.error')='chirpstack_transport_unavailable'`, "6")
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
}

// casLost comes from the revision-checked write: a revision that moved on
// after a failed flush is not overwritten with FAILED.
func TestPolicyParityCASLost(t *testing.T) {
	h, radio := newParityRig(t)
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	radio.mu.Lock()
	// The revision moves on while the flush RPC runs; the flush bookkeeping
	// re-reads the control, so the move survives to the readiness write.
	radio.onFlush = func() {
		if _, err := h.b.db.ExecContext(context.Background(), `UPDATE valve_settings
			SET conditional_control_json=json_set(conditional_control_json,'$.desired_revision','synthetic-later-revision')`); err != nil {
			t.Error(err)
		}
	}
	radio.mu.Unlock()
	send := policyCall(t, h, "retry-valve", policyTestRetry, 202).Get("send")
	jwrWant(t, send, "true", "casLost")
	jwrWant(t, send, `"flush_failed"`, "readiness", "reason")
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.desired_revision')||':'||json_extract(conditional_control_json,'$.readiness.state')
		||':'||coalesce(json_extract(conditional_control_json,'$.flush_failure'),'none') FROM valve_settings`, "synthetic-later-revision:PENDING:none")
}

// An EXPIRED occurrence whose expectation holds a valid effect snapshot is
// passed over as dispatch.js:428 does: the clear is sent without a flush,
// because the expectation still awaits its observation. The same row with
// an active occurrence, or with a malformed snapshot, still blocks.
func TestPolicyParityExpiredSnapshot(t *testing.T) {
	anchor := time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC)
	snapshot := valveEffectSnapshot(membershipValve, 2, []byte{0x41, 8}, anchor, 8*time.Minute)
	if !validReleasableValveEffect(snapshot, "SELF_CLOSING_OPEN") {
		t.Fatal("fixture snapshot is not valid")
	}
	transport := func(snapshot jsvalue.Value) string {
		value := jsvalue.Obj(jsvalue.Property("phase", jsvalue.Str("enqueue_rejected")),
			jsvalue.Property("failure_code", jsvalue.Str("enqueue_rejected")), jsvalue.Property("effect_snapshot", snapshot))
		return strings.ReplaceAll(valveJSON(value), "'", "''")
	}
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
		VALUES('synthetic-schedule','2026-01-02','06:00','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','%s')`
	malformed := jsvalue.Obj(jsvalue.Property("version", jsvalue.Num(1)))
	for _, tc := range []struct {
		name, state string
		snapshot    jsvalue.Value
		blocked     bool
	}{
		{"expired valid snapshot", "EXPIRED", snapshot, false},
		{"reserved valid snapshot", "RESERVED", snapshot, true},
		{"expired malformed snapshot", "EXPIRED", malformed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := strings.Replace(editPending, "'{}')", "'"+transport(tc.snapshot)+"')", 1)
			h, radio := newParityRig(t, pending, strings.Replace(occurrence, "%s", tc.state, 1))
			v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
			send := v.Get("send")
			calls, frames := radio.takeAll()
			if tc.blocked {
				jwrWant(t, send, "true", "blocked")
				jwrWant(t, send, `"open-1"`, "readiness", "command_id")
				if len(calls) != 0 {
					t.Fatal("radio calls while blocked:", calls)
				}
				return
			}
			stockExact(t, tc.name, send, parityExpiredSend)
			// No queue read or flush: only the seven clear frames.
			if len(calls) != len(v.Get("required_push_ids").List) {
				t.Fatal("calls:", calls, "required:", len(v.Get("required_push_ids").List))
			}
			stockClearFrames(t, frames)
		})
	}
}

// The flush bookkeeping re-reads the stored control in both of its
// transactions: a change made while the flush RPC runs is kept, and the
// flush's own changes (the legacy entry's synthetic id, the captured remote
// entry, both invalidations and the flush record) are merged into it.
func TestPolicyParityFlushMerge(t *testing.T) {
	const legacy = `UPDATE valve_settings SET conditional_control_json='{"opaque":[{"phase":"ACCEPTED","fPort":10,"data":"AA=="}]}'`
	h, radio := newParityRig(t, legacy)
	radio.mu.Lock()
	radio.queue = []*api.DeviceQueueItem{{Id: "00000000-0000-4000-8000-000000000077", FPort: 10, Data: []byte{0}}}
	radio.onFlush = func() {
		if _, err := h.b.db.ExecContext(context.Background(), `UPDATE valve_settings SET conditional_control_json=json_insert(
			json_set(conditional_control_json,'$.synthetic_marker','kept'),'$.opaque[#]',
			json('{"owner_id":"synthetic-concurrent","queue_id":null,"phase":"ACCEPTED","fPort":10,"data":"AA=="}'))`); err != nil {
			t.Error(err)
		}
	}
	radio.mu.Unlock()
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	jwrWant(t, v.Get("send"), "true", "flush", "ok")
	flushID := v.Get("send").Get("flush").Get("flush_id").MustString()
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.synthetic_marker') FROM valve_settings`, "kept")
	membershipRead(t, h.b, `SELECT group_concat(coalesce(json_extract(value,'$.owner_id'),'none')||':'||json_extract(value,'$.phase')||':'||
		coalesce(json_extract(value,'$.invalidated_by_flush')='`+flushID+`',0),' ')
		FROM valve_settings, json_each(json_extract(conditional_control_json,'$.opaque'))`,
		"opaque:"+membershipValve+":0:UNKNOWN:1 00000000-0000-4000-8000-000000000077:UNKNOWN:1 synthetic-concurrent:ACCEPTED:0")
	membershipRead(t, h.b, `SELECT count(*) FROM valve_settings, json_each(json_extract(conditional_control_json,'$.flushes'))
		WHERE json_extract(value,'$.flush_id')='`+flushID+`' AND json_extract(value,'$.status')='COMPLETE'`, "1")
}

// captureRemoteQueueOwners (dispatch.js:1716-1720) stores opaque after every
// successful queue read: a flush that captures nothing still leaves
// "opaque":[] in the control.
func TestPolicyParityFlushCleanStoresOpaque(t *testing.T) {
	h, radio := newParityRig(t)
	membershipRead(t, h.b, `SELECT coalesce(json_type(conditional_control_json,'$.opaque'),'absent') FROM valve_settings`, "absent")
	result, err := h.b.flushPlanQueue(context.Background(), membershipValve, "conditional_clear", time.Now())
	if err != nil || !result.ok || result.problem != nil {
		t.Fatal(result.ok, result.problem, err)
	}
	if calls := radio.take(); len(calls) != 2 || !strings.HasPrefix(calls[0], "get ") || !strings.HasPrefix(calls[1], "flush ") {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, `SELECT json_type(conditional_control_json,'$.opaque')||':'||json_array_length(conditional_control_json,'$.opaque')||':'||
		(instr(conditional_control_json,'"opaque":[]')>0) FROM valve_settings`, "array:0:1")
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.flushes[0].capture_status')||':'||
		json_extract(conditional_control_json,'$.flushes[0].status') FROM valve_settings`, "COMPLETE:COMPLETE")
}

// A failed queue read never reaches captureRemoteQueueOwners: the opaque
// list stays as stored (absent, or the list byte for byte) and no flush is
// sent.
func TestPolicyParityFlushFailedReadKeepsOpaque(t *testing.T) {
	const held = `UPDATE valve_settings SET conditional_control_json='{"opaque":[{"owner_id":"synthetic-owner","device_eui":"` + membershipValve + `","phase":"ACCEPTED","fPort":10,"data":"AA=="}]}'`
	for _, tc := range []struct {
		name string
		sql  []string
		want string
	}{
		{"absent", nil, "absent"},
		{"held list", []string{held}, `[{"owner_id":"synthetic-owner","device_eui":"` + membershipValve + `","phase":"ACCEPTED","fPort":10,"data":"AA=="}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, radio := newParityRig(t, tc.sql...)
			radio.mu.Lock()
			radio.read = status.Error(codes.Unavailable, "synthetic outage")
			radio.mu.Unlock()
			result, err := h.b.flushPlanQueue(context.Background(), membershipValve, "conditional_clear", time.Now())
			if err != nil || result.ok || result.problem == nil {
				t.Fatal(result.ok, result.problem, err)
			}
			if calls := radio.take(); len(calls) != 1 || !strings.HasPrefix(calls[0], "get ") {
				t.Fatal(calls)
			}
			membershipRead(t, h.b, `SELECT coalesce(json_extract(conditional_control_json,'$.opaque'),'absent') FROM valve_settings`, tc.want)
			membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.flushes[0].capture_status')||':'||
				json_extract(conditional_control_json,'$.flushes[0].status') FROM valve_settings`, "UNKNOWN:UNKNOWN")
		})
	}
}

// A lifecycle clear treats a conflict as a reason to skip the flush only
// (push.js:717-728): it sends every required row either way, and
// hasBlockingObservation skips the flush too while the expectation awaits
// its observation. An EXPIRED occurrence with a valid, a malformed or no
// effect snapshot therefore gets the seven clear frames, unflushed, in 0.9
// and in Go.
func TestPolicyParityLifecycleExpired(t *testing.T) {
	anchor := time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC)
	valid := valveEffectSnapshot(membershipValve, 2, []byte{0x41, 8}, anchor, 8*time.Minute)
	transport := func(snapshot jsvalue.Value) string {
		if snapshot.Kind == jsvalue.Undefined {
			return "{}"
		}
		value := jsvalue.Obj(jsvalue.Property("phase", jsvalue.Str("enqueue_rejected")), jsvalue.Property("effect_snapshot", snapshot))
		return strings.ReplaceAll(valveJSON(value), "'", "''")
	}
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
		VALUES('synthetic-schedule','2026-01-02','06:00','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','EXPIRED')`
	for _, tc := range []struct {
		name     string
		snapshot jsvalue.Value
	}{
		{"valid snapshot", valid},
		{"malformed snapshot", jsvalue.Obj(jsvalue.Property("version", jsvalue.Num(1)))},
		{"no snapshot", jsvalue.Value{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := strings.Replace(editPending, "'{}')", "'"+transport(tc.snapshot)+"')", 1)
			h, radio := newParityRig(t, pending, occurrence)
			membershipCleared(t, h.b, membershipCall(h.b, "PUT", "/api/irrigation-zones/12/devices/"+membershipValve, h.token, ""))
			if calls := radio.take(); len(calls) != 0 {
				t.Fatal("route sent:", calls)
			}
			if err := h.b.emitPendingValveClear(context.Background(), membershipValve, time.Now()); err != nil {
				t.Fatal(err)
			}
			calls, frames := radio.takeAll()
			if len(calls) != 7 {
				t.Fatal(calls)
			}
			stockClearFrames(t, frames)
			membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.mode')||':'||json_extract(conditional_control_json,'$.readiness.state')||':'||
				json_extract(conditional_control_json,'$.readiness.reason')||':'||coalesce(json_array_length(conditional_control_json,'$.flushes'),0) FROM valve_settings`,
				"LIFECYCLE_CLEAR:PENDING:awaiting_clear_ack:0")
			membershipRead(t, h.b, `SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='ACCEPTED'`, "7")
			membershipRead(t, h.b, `SELECT state FROM irrigation_occurrences`, "EXPIRED")
		})
	}
}

// The valve-settings route converts a conditional valve through
// compileConditionalClear and sendConditionalClear, the same planConflictUnion
// as the policy routes, as compileAndQueueLocked calls sendPreparedRevision
// (push.js:1332-1334). A valid snapshot on an EXPIRED occurrence sends the
// clear; a malformed one, or none, still blocks.
func TestPolicyParityValveSettingsExpired(t *testing.T) {
	anchor := time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC)
	valid := valveEffectSnapshot(membershipValve, 2, []byte{0x41, 8}, anchor, 8*time.Minute)
	transport := func(snapshot jsvalue.Value) string {
		if snapshot.Kind == jsvalue.Undefined {
			return "{}"
		}
		value := jsvalue.Obj(jsvalue.Property("phase", jsvalue.Str("enqueue_rejected")), jsvalue.Property("effect_snapshot", snapshot))
		return strings.ReplaceAll(valveJSON(value), "'", "''")
	}
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
		VALUES('synthetic-schedule','2026-01-02','06:00','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','EXPIRED')`
	for _, tc := range []struct {
		name     string
		snapshot jsvalue.Value
		want     string
		enqueues int
	}{
		{"valid snapshot", valid, "PENDING:awaiting_clear_ack:null", 7},
		{"malformed snapshot", jsvalue.Obj(jsvalue.Property("version", jsvalue.Num(1))), "BLOCKED:active_conflict:open-1", 0},
		{"no snapshot", jsvalue.Value{}, "BLOCKED:active_conflict:open-1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := strings.Replace(editPending, "'{}')", "'"+transport(tc.snapshot)+"')", 1)
			h, radio := newStockEditRig(t, membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1),
				parityGen1, pending, occurrence)
			h.call(t, "PUT", editPath, `{"label":"edited"}`, 200)
			calls, frames := radio.takeAll()
			n := 0
			for _, call := range calls {
				if strings.HasPrefix(call, "enqueue ") {
					n++
				} else if strings.HasPrefix(call, "flush ") {
					t.Fatal("flushed:", calls)
				}
			}
			if n != tc.enqueues {
				t.Fatal(calls)
			}
			if n > 0 {
				stockClearFrames(t, frames)
			}
			membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.readiness.state')||':'||json_extract(conditional_control_json,'$.readiness.reason')||':'||
				coalesce(json_extract(conditional_control_json,'$.readiness.command_id'),'null') FROM valve_settings`, tc.want)
		})
	}
}

// oracleRowInsert is an INSERT of one row as the 0.9 oracle stored it, every
// column and value verbatim.
func oracleRowInsert(t *testing.T, table string, row jsvalue.Value) string {
	t.Helper()
	var columns, values []string
	for _, f := range row.Fields {
		columns = append(columns, string(utf16.Decode(f.Key)))
		switch v := f.Value; v.Kind {
		case jsvalue.Null:
			values = append(values, "NULL")
		case jsvalue.String:
			values = append(values, "'"+strings.ReplaceAll(v.MustString(), "'", "''")+"'")
		case jsvalue.Number:
			values = append(values, strconv.FormatFloat(v.Num, 'f', -1, 64))
		default:
			t.Fatalf("%s.%s: unexpected %s", table, columns[len(columns)-1], valveJSON(v))
		}
	}
	return "INSERT INTO " + table + "(" + strings.Join(columns, ",") + ") VALUES(" + strings.Join(values, ",") + ")"
}

// An EXPIRED policy reservation written by the 0.9 oracle itself
// (testdata/policy-expired-snapshot-de8abaa0.json): de8abaa0
// captureEffectSnapshotTx stored the expectation's effect snapshot during the
// worker's reservation (worker.js:673-678), the deferred dispatch then expired
// past the captured queue expiry, and the 0.9 policy retry on that state
// enqueued seven clear frames without a flush. Go must accept the stored
// snapshot unchanged and send the same seven frames with the same result.
func TestPolicyParityExpiredOracleSnapshot(t *testing.T) {
	raw, err := os.ReadFile("testdata/policy-expired-snapshot-de8abaa0.json")
	if err != nil {
		t.Fatal(err)
	}
	oracle, err := jsvalue.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if oracle.Get("oracle").MustString() != "de8abaa01c6bae12f8f4c4ce1e9cb9fcb5ba0daf" || oracle.Get("node").MustString() != "v20.18.3" {
		t.Fatal("fixture provenance:", valveJSON(oracle.Get("oracle")), valveJSON(oracle.Get("node")))
	}
	rows := oracle.Get("rows")
	occurrence, expectation := rows.Get("irrigation_occurrences"), rows.Get("valve_actuation_expectations")
	if occurrence.Get("state").MustString() != "EXPIRED" || occurrence.Get("command_id").MustString() != expectation.Get("command_id").MustString() {
		t.Fatal(valveJSON(occurrence))
	}
	transport, err := valveStoredJSON(expectation.Get("transport_json").MustString())
	if err != nil {
		t.Fatal(err)
	}
	if transport.Get("phase").Kind != jsvalue.Undefined {
		t.Fatal("the oracle reservation was attempted:", valveJSON(transport))
	}
	if !validReleasableValveEffect(transport.Get("effect_snapshot"), "SELF_CLOSING_OPEN") {
		t.Fatal("BLOCKER: Go refuses the effect snapshot 0.9 captureEffectSnapshotTx wrote")
	}

	h, radio := newParityRig(t, oracleRowInsert(t, "irrigation_occurrences", occurrence),
		oracleRowInsert(t, "valve_actuation_expectations", expectation))
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	calls, frames := radio.takeAll()

	var want []string
	for _, call := range oracle.Get("radio").List {
		if call.Get("call").MustString() != "enqueue" || call.Get("expiresAt").MustString() != "absent" {
			t.Fatal("oracle radio:", valveJSON(call))
		}
		want = append(want, fmt.Sprintf("%s %d %s confirmed=%t", call.Get("devEui").MustString(), int(call.Get("fPort").Num),
			call.Get("data_hex").MustString(), call.Get("confirmed").Bool))
	}
	if len(calls) != len(want) || strings.Join(frames, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls %v\nframes:\n%s\n0.9 frames:\n%s", calls, strings.Join(frames, "\n"), strings.Join(want, "\n"))
	}
	stockClearFrames(t, frames)
	stockExact(t, "oracle snapshot", v.Get("send"), stockNorm(oracle.Get("retry").Get("send")))
	membershipRead(t, h.b, `SELECT state FROM irrigation_occurrences`, "EXPIRED")
	membershipRead(t, h.b, `SELECT json_extract(transport_json,'$.effect_snapshot') FROM valve_actuation_expectations`,
		valveJSON(transport.Get("effect_snapshot")))
}

// The valve settings route converts on the valve API's lazy transport
// (live-transport.js:489), as the policy routes do: with no ChirpStack
// configuration and the flush skipped for a pending observation, each frame
// fails transport_unavailable and is recorded UNKNOWN, never to be sent
// again, and the route answers 503 transport_uncertain (api.js
// throwTransportFailure). The valve tick keeps the strict radio and sends
// nothing more.
func TestPolicyParityValveSettingsLazyTransport(t *testing.T) {
	anchor := time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC)
	valid := valveEffectSnapshot(membershipValve, 2, []byte{0x41, 8}, anchor, 8*time.Minute)
	value := jsvalue.Obj(jsvalue.Property("phase", jsvalue.Str("enqueue_rejected")), jsvalue.Property("effect_snapshot", valid))
	pending := strings.Replace(editPending, "'{}')", "'"+strings.ReplaceAll(valveJSON(value), "'", "''")+"')", 1)
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,device_eui,due_at,command_id,state)
		VALUES('synthetic-schedule','2026-01-02','06:00','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','EXPIRED')`
	h, radio := newStockEditRig(t, membershipSWTPolicy, strings.Replace(membershipSchedule, "'conditional'", "'"+editID+"'", 1),
		parityGen1, pending, occurrence)
	t.Setenv("CHIRPSTACK_API_URL", "")
	t.Setenv("CHIRPSTACK_API_KEY", "")

	v := h.call(t, "PUT", editPath, `{"label":"edited"}`, 503)
	if v.Get("error").MustString() != "transport_uncertain" || v.Get("details").Kind != jsvalue.Object {
		t.Fatal("not the lazy transport's answer:", valveJSON(v))
	}
	stockExact(t, "lazy transport details", v.Get("details"),
		`{"push_id":"<id1>","accepted":false,"phase":"UNKNOWN","queue_id":null,"error":{"code":"transport_unavailable"}}`)
	membershipRead(t, h.b, `SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='UNKNOWN'
		AND json_extract(transport_json,'$.error')='chirpstack_transport_unavailable'`, "7")
	membershipRead(t, h.b, `SELECT json_extract(conditional_control_json,'$.readiness.state')||':'||json_extract(conditional_control_json,'$.readiness.reason')
		FROM valve_settings`, "PENDING:awaiting_clear_ack")
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}

	if err := h.b.emitPendingValveClear(context.Background(), membershipValve, time.Now()); err != nil {
		t.Fatal(err)
	}
	membershipRead(t, h.b, `SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='UNKNOWN'`, "7")
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
}
