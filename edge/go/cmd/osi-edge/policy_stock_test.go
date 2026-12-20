package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

// The stock policy routes reach the synthetic radio on loopback, as the
// stock backend reaches ChirpStack. No recorder is set on these rigs.

func newStockPolicyRig(t *testing.T, sql ...string) (*editRig, *stockRadio) {
	t.Helper()
	h, radio := newStockEditRig(t, sql...)
	editPolicyLink(t, h.b)
	return h, radio
}

// stockClearCalls is one flushed conditional clear: the queue read, the
// flush, then exactly the seven GEN1 clear frames.
func stockClearCalls(t *testing.T, radio *stockRadio) {
	t.Helper()
	calls, frames := radio.takeAll()
	if len(calls) != 9 || calls[0] != "get "+membershipValve || calls[1] != "flush "+membershipValve {
		t.Fatal(calls)
	}
	stockClearFrames(t, frames)
}

// stockClearFrames compares the enqueued frames with the GEN1 clear that
// push.js clearPlanPushes builds and sendPreparedRevision enqueues: one per
// weekday in order, fPort 14+weekday (plan.js WEEKDAY_FPORT_BASE), 24 bytes
// of 0xFF (encodeGen1Day([])), device EUI as stored, confirmed false
// (push.js:637).
func stockClearFrames(t *testing.T, frames []string) {
	t.Helper()
	want := make([]string, 7)
	for day := range want {
		want[day] = fmt.Sprintf("%s %d %s confirmed=false", membershipValve, 14+day, strings.Repeat("ff", 24))
	}
	if strings.Join(frames, "\n") != strings.Join(want, "\n") {
		t.Fatalf("clear frames:\n%s\nwant:\n%s", strings.Join(frames, "\n"), strings.Join(want, "\n"))
	}
}

func stockSent(t *testing.T, send jsvalue.Value, count int) {
	t.Helper()
	results := send.Get("results").List
	if send.Get("sent").Num != float64(count) || len(results) != count {
		t.Fatal(valveJSON(send))
	}
	for _, r := range results {
		if r.Get("phase").MustString() != "ACCEPTED" || !valveQueueID.MatchString(r.Get("queue_id").MustString()) || r.Get("push_id").MustString() == "" {
			t.Fatal(valveJSON(send))
		}
	}
	jwrWant(t, send, `"PENDING"`, "readiness", "state")
}

// stockNormRE matches the generated ids and clock stamps of a wire body.
// The synthetic radio's queue ids are deterministic and stay literal.
var stockNormRE = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)

// stockNorm is the JSON text with each distinct generated id or stamp
// replaced by a numbered token, so equal values stay visibly equal.
func stockNorm(v jsvalue.Value) string {
	seen := map[string]string{}
	return stockNormRE.ReplaceAllStringFunc(valveJSON(v), func(s string) string {
		if strings.HasPrefix(s, "00000000-0000-4000-8000-") {
			return s
		}
		if token, ok := seen[s]; ok {
			return token
		}
		kind := "id"
		if strings.Contains(s, ":") {
			kind = "ts"
		}
		seen[s] = fmt.Sprintf("<%s%d>", kind, len(seen)+1)
		return seen[s]
	})
}

// stockExact compares a wire value with the 0.9 shape exactly, after
// normalization; every mismatch in a test is reported.
func stockExact(t *testing.T, name string, v jsvalue.Value, want string) {
	t.Helper()
	if got := stockNorm(v); got != want {
		t.Errorf("%s:\n got %s\nwant %s", name, got, want)
	}
}

// stockPick is the named keys of a wire body, in the given order.
func stockPick(v jsvalue.Value, keys ...string) jsvalue.Value {
	out := jsvalue.Obj()
	for _, key := range keys {
		out.Set(jsvalue.Property(key, v.Get(key)))
	}
	return out
}

// stockKeys checks the top-level key order of a wire body.
func stockKeys(t *testing.T, v jsvalue.Value, want string) {
	t.Helper()
	keys := make([]string, 0, len(v.Fields))
	for _, field := range v.Fields {
		keys = append(keys, string(utf16.Decode(field.Key)))
	}
	if got := strings.Join(keys, ","); got != want {
		t.Errorf("keys:\n got %s\nwant %s", got, want)
	}
}

func TestPolicyStockRetry(t *testing.T) {
	h, radio := newStockPolicyRig(t, membershipSWTPolicy, membershipSchedule,
		"INSERT INTO valve_settings(device_eui,strega_generation) VALUES('"+membershipValve+"','GEN1')")
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockSent(t, v.Get("send"), 7)
	stockExact(t, "retry", v.Get("send"), `{"sent":7,"flush":{"ok":true,"phase":"UNKNOWN","flush_id":"<id1>","snapshot":[],"invalidated_queue_ids":[],"replayed":false},"results":[{"push_id":"<id2>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000001"},{"push_id":"<id3>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000002"},{"push_id":"<id4>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000003"},{"push_id":"<id5>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000004"},{"push_id":"<id6>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000005"},{"push_id":"<id7>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000006"},{"push_id":"<id8>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000007"}],"readiness":{"state":"PENDING","revision":"<id9>","reason":"awaiting_clear_ack"}}`)
	stockKeys(t, v, "status,device_eui,revision,generation,required_push_ids,predecessor_push_ids,rows,mode,force,send")
	jwrWant(t, v, `"CONDITIONAL"`, "mode")
	stockClearCalls(t, radio)
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings", v.Get("revision").MustString())
	membershipRead(t, h.b, `SELECT count(*) FROM valve_schedule_pushes WHERE state='QUEUED'
		AND json_extract(transport_json,'$.phase')='ACCEPTED'`, "7")

	// A flush the radio does not confirm fails the revision; nothing is
	// reported sent and no clear frame leaves.
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	v = policyCall(t, h, "retry-valve", policyTestRetry, 202)
	send := v.Get("send")
	stockExact(t, "retry flush failure", v.Get("send"), `{"sent":0,"casLost":false,"flush":{"ok":false,"phase":"UNKNOWN","flush_id":"<id1>","error":{"step":"flushDeviceQueue","code":14,"grpcStatus":"UNAVAILABLE","details":"synthetic outage","raw":{"code":14,"details":"synthetic outage","metadata":{"content-type":["application/grpc"]}}},"invalidated_queue_ids":["00000000-0000-4000-8000-000000000001","00000000-0000-4000-8000-000000000002","00000000-0000-4000-8000-000000000003","00000000-0000-4000-8000-000000000004","00000000-0000-4000-8000-000000000005","00000000-0000-4000-8000-000000000006","00000000-0000-4000-8000-000000000007"],"replayed":false},"readiness":{"state":"FAILED","revision":"<id2>","reason":"flush_failed"}}`)
	jwrWant(t, send, "0", "sent")
	jwrWant(t, send, "false", "flush", "ok")
	jwrWant(t, send, `"FAILED"`, "readiness", "state")
	jwrWant(t, send, `"flush_failed"`, "readiness", "reason")
	if calls := radio.take(); strings.Join(calls, ",") != "get "+membershipValve+",flush "+membershipValve {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "FAILED")
}

// An enqueue the radio refuses is a result entry: the edit stays committed,
// the revision reports the refused phase and readiness FAILED.
func TestPolicyStockEditConversion(t *testing.T) {
	h, radio := newStockPolicyRig(t, editWeekly)
	request := func(version, execution string) string {
		sv := jwrDB(t, h.b, "SELECT sync_version FROM valve_schedules WHERE schedule_uuid='"+editID+"'")
		return fmt.Sprintf(`{"expected_policy_version":%s,"condition":%s,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"%s","expected_sync_version":%s,"execution":"%s"}]}`, version, editCondition, editID, sv, execution)
	}
	v := editPUT(t, h, request("null", "conditional"), 202, "")
	results := v.Get("revision_results").List
	if len(v.Get("revisions").List) != 1 || len(results) != 1 {
		t.Fatal(valveJSON(v))
	}
	stockSent(t, results[0], 7)
	jwrWant(t, v, "[]", "fixed_results")
	stockExact(t, "edit conditional", stockPick(v, "status", "mode", "revision_results", "fixed_results"), `{"status":202,"mode":"CONDITIONAL","revision_results":[{"sent":7,"flush":{"ok":true,"phase":"UNKNOWN","flush_id":"<id1>","snapshot":[],"invalidated_queue_ids":[],"replayed":false},"results":[{"push_id":"<id2>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000001"},{"push_id":"<id3>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000002"},{"push_id":"<id4>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000003"},{"push_id":"<id5>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000004"},{"push_id":"<id6>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000005"},{"push_id":"<id7>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000006"},{"push_id":"<id8>","accepted":true,"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000007"}],"readiness":{"state":"PENDING","revision":"<id9>","reason":"awaiting_clear_ack"}}],"fixed_results":[]}`)
	stockClearCalls(t, radio)

	// Back to a fixed program: the snapshot flushes the queue and stays
	// for the valve tick. A 0.9 fixed result carries no pending flag and
	// no messages, so only a revision makes the edit answer 202.
	v = editPUT(t, h, request("1", "always"), 200, "")
	jwrWant(t, v, `"FIXED"`, "mode")
	jwrWant(t, v, "[]", "revision_results")
	stockExact(t, "edit fixed", stockPick(v, "status", "mode", "revision_results", "fixed_results"), `{"status":200,"mode":"FIXED","revision_results":[],"fixed_results":[{"compiled":{"days":[[{"onH":6,"onM":0,"offH":6,"offM":20,"startMin":360,"endMin":380,"scheduleUuid":"<id1>","label":"Sun"}],[],[],[],[],[],[]],"errors":[]},"generation":"GEN1","rows":[{"push_id":"<id2>","device_eui":"A840410000000001","purpose":"SCHEDULER_STATUS","weekday":null,"fport":21,"payload_hex":"30","plan_hash":null,"transport_json":null},{"push_id":"<id3>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":0,"fport":14,"payload_hex":"FF8600FF0620FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"444f5a9e924c8e4f57edfe62984ddb9e47ccc66c","transport_json":null},{"push_id":"<id4>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":1,"fport":15,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null},{"push_id":"<id5>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":2,"fport":16,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null},{"push_id":"<id6>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":3,"fport":17,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null},{"push_id":"<id7>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":4,"fport":18,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null},{"push_id":"<id8>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":5,"fport":19,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null},{"push_id":"<id9>","device_eui":"A840410000000001","purpose":"WEEKDAY_PLAN","weekday":6,"fport":20,"payload_hex":"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF","plan_hash":"da39a3ee5e6b4b0d3255bfef95601890afd80709","transport_json":null}],"messages":[],"flushed":true,"flushResult":{"ok":true,"phase":"UNKNOWN","flush_id":"<id10>","snapshot":[],"invalidated_queue_ids":["00000000-0000-4000-8000-000000000001","00000000-0000-4000-8000-000000000002","00000000-0000-4000-8000-000000000003","00000000-0000-4000-8000-000000000004","00000000-0000-4000-8000-000000000005","00000000-0000-4000-8000-000000000006","00000000-0000-4000-8000-000000000007"],"replayed":false},"superseded":7,"deferred":true,"transportResults":[],"requeued":0}]}`)
	if calls := radio.take(); strings.Join(calls, ",") != "get "+membershipValve+",flush "+membershipValve {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.readiness.state') FROM valve_settings", "INVALID")
	membershipRead(t, h.b, "SELECT count(*) FROM app_settings WHERE key='"+pendingValvePlan+membershipValve+"'", "1")

	radio.refuse(nil, status.Error(codes.InvalidArgument, "synthetic refusal"))
	v = editPUT(t, h, request("2", "conditional"), 202, "")
	stockExact(t, "edit enqueue refused", stockPick(v, "status", "mode", "revision_results", "fixed_results"), `{"status":202,"mode":"CONDITIONAL","revision_results":[{"sent":7,"flush":{"ok":true,"phase":"UNKNOWN","flush_id":"<id1>","snapshot":[],"invalidated_queue_ids":[],"replayed":false},"results":[{"push_id":"<id2>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id3>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id4>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id5>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id6>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id7>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}},{"push_id":"<id8>","accepted":false,"phase":"enqueue_rejected","queue_id":null,"error":{"step":"enqueueDownlink","code":"enqueue_rejected","classification":"enqueue_rejected","accepted":false,"queue_id":null,"provenance":"chirpstack_enqueue_preacceptance","grpcCode":3}}],"readiness":{"state":"FAILED","revision":"<id9>","reason":"enqueue_failed"}}],"fixed_results":[]}`)
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies WHERE sync_version=3", "1")
}

const stockOpenAccepted = `UPDATE valve_actuation_expectations SET trigger='conditional',
	transport_json='{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}'`

// The pause cancels each active conditional open through the shared
// cancellation writer, under the valve writer.
func TestPolicyStockPause(t *testing.T) {
	for _, tc := range []struct {
		name, setup string
		flush       error
		calls       string
		exact       string
		state       string
	}{
		{"never sent", "UPDATE valve_actuation_expectations SET trigger='conditional'", nil, "",
			`{"status":200,"cancellations":[{"ok":true,"downlinks":[],"expectationId":"pending","previousState":"PENDING_OBSERVATION","reason":"conditional_policy_paused","queueScope":"not_queued","queueItemsKept":0,"queueItemsLost":0,"droppedOpens":{"count":0,"expectationIds":[]},"chirpstackQueueStatus":null,"outcome":"cancelled","pending":false,"collateral":[],"transport_uncertain":false,"timestamp":"<ts1>"}]}`, "CANCELLED"},
		{"handed off", stockOpenAccepted, nil, "get " + membershipValve + ",flush " + membershipValve,
			`{"status":202,"cancellations":[{"downlinks":[],"expectationId":"pending","previousState":"PENDING_OBSERVATION","reason":"conditional_policy_paused","timestamp":"<ts1>","ok":false,"error":"actuation_handed_off","permanent":true,"outcome":"handed_off","pending":true,"uncertainty":null,"queueScope":"full_flush","queueItemsKept":0,"queueItemsLost":0,"droppedOpens":{"count":0,"expectationIds":[]},"collateral":[]}]}`, "PENDING_OBSERVATION"},
		{"uncertain", stockOpenAccepted, status.Error(codes.Unavailable, "synthetic outage"), "get " + membershipValve + ",flush " + membershipValve,
			`{"status":202,"cancellations":[{"downlinks":[],"expectationId":"pending","previousState":"PENDING_OBSERVATION","reason":"conditional_policy_paused","timestamp":"<ts1>","ok":false,"error":"transport_uncertain","permanent":false,"outcome":"uncertain","pending":true,"uncertainty":{"ok":false,"phase":"UNKNOWN","flush_id":"<id2>","error":{"step":"flushDeviceQueue","code":14,"grpcStatus":"UNAVAILABLE","details":"synthetic outage","raw":{"code":14,"details":"synthetic outage","metadata":{"content-type":["application/grpc"]}}},"invalidated_queue_ids":["00000000-0000-4000-8000-000000000099"],"replayed":false},"queueScope":"flush_uncertain","queueItemsKept":0,"queueItemsLost":0,"droppedOpens":{"count":0,"expectationIds":[]},"collateral":[]}]}`, "PENDING_OBSERVATION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, radio := newStockPolicyRig(t, membershipSWTPolicy, membershipSchedule, editPending, tc.setup)
			radio.refuse(tc.flush, nil)
			code := 200
			if tc.state != "CANCELLED" {
				code = 202
			}
			v := policyCall(t, h, "pause", "{}", code)
			stockExact(t, "pause "+tc.name, stockPick(v, "status", "cancellations"), tc.exact)
			stockKeys(t, v, "status,policy,cancellations,active_expectations")
			if calls := radio.take(); strings.Join(calls, ",") != tc.calls {
				t.Fatal(calls)
			}
			jwrWant(t, v, "false", "policy", "enabled")
			membershipRead(t, h.b, "SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id='pending'", tc.state)
			if tc.state == "CANCELLED" {
				membershipRead(t, h.b, "SELECT cancel_reason FROM valve_actuation_expectations WHERE expectation_id='pending'", "conditional_policy_paused")
			}
		})
	}
}

// Stock activation stays unqualified, so enabling a policy refuses before
// any write or radio call; a UC512 is never a policy valve.
func TestPolicyStockRefusals(t *testing.T) {
	const uc512 = "A840410000000006"
	h, radio := newStockPolicyRig(t, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
		VALUES('`+uc512+`','Controller','MILESIGHT_UC512',1,11,'0016C001F1000001','2026-01-01','2026-01-01')`)
	editPUT(t, h, editCreate, 503, "qualification_unavailable")
	editPUT(t, h, strings.Replace(editCreate, "a840410000000001", uc512, 1), 422, "not_a_valve")
	jwrWant(t, policyCall(t, h, "retry-valve", `{"device_eui":"`+uc512+`"}`, 422), `"device_not_in_zone"`, "error")
	if calls := radio.take(); len(calls) != 0 {
		t.Fatal(calls)
	}
	membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes", "0")
	membershipRead(t, h.b, "SELECT count(*) FROM valve_schedules WHERE UPPER(device_eui)='"+uc512+"'", "0")
}

// Notification follows the transport, and a hard error after the commit
// fails the request without results or notification, as in 0.9.
func TestPolicyStockNotify(t *testing.T) {
	const request = `{"expected_policy_version":null,"condition":` + editCondition + `,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"` + editID + `","expected_sync_version":0,"execution":"conditional"}]}`
	for _, failing := range []bool{false, true} {
		h, radio := newStockPolicyRig(t, editWeekly)
		var notified []string
		h.b.recordPolicy = func(in policyIntent) jsvalue.Value {
			radio.mu.Lock()
			sent := len(radio.calls)
			radio.mu.Unlock()
			notified = append(notified, fmt.Sprintf("%d:%s", sent, strings.Join(in.valveEUIs, ",")))
			return jsvalue.Value{}
		}
		if !failing {
			editPUT(t, h, request, 202, "")
			if strings.Join(notified, ";") != "9:"+membershipValve+","+membershipValve {
				t.Fatal(notified)
			}
			stockClearCalls(t, radio)
			continue
		}
		// The readiness write after the enqueues fails: the edit stays
		// committed and the frames left, but the request fails without
		// results and nobody is notified.
		h.b.historyExec(t, `CREATE TRIGGER synthetic_readiness BEFORE UPDATE OF conditional_control_json ON valve_settings
			WHEN (SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='ACCEPTED')>0
			BEGIN SELECT RAISE(ABORT,'synthetic readiness failure'); END`)
		w := membershipCall(h.b, "PUT", editorPath, h.token, request)
		membershipExpect(t, w, 500, "")
		if got := w.Body.String(); got != `{"error":"SQLITE_CONSTRAINT","reason":"SQLITE_CONSTRAINT","message":"SQLITE_CONSTRAINT: synthetic readiness failure","affected_ids":[]}` {
			t.Fatal(got)
		}
		if len(notified) != 0 {
			t.Fatal(notified)
		}
		stockClearCalls(t, radio)
		membershipRead(t, h.b, "SELECT count(*) FROM irrigation_policies WHERE sync_version=1", "1")
		membershipRead(t, h.b, "SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='ACCEPTED'", "7")
	}
}

// stockProjectionRig is a stock policy rig with the stock publisher bound
// as wireStockRoutes binds it and no recorder set. Every clock read is one
// notification (0.9 reads runtimeClockStatus once per notifyProjection).
// The data root has no clock marker, so the diagnostic is untrusted.
func stockProjectionRig(t *testing.T, sql ...string) (*editRig, *stockRadio, *int) {
	t.Helper()
	h, radio := newStockPolicyRig(t, sql...)
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	h.b.testHooks = false
	h.b.recordValve, h.b.recordPolicy = nil, nil
	wireStockRoutes(h.b)
	notified := new(int)
	clock := h.b.projections.clock
	h.b.projections.clock = func() jsvalue.Value { *notified++; return clock() }
	return h, radio, notified
}

// stockProjected checks the published keys and that each projection
// revision left exactly one matching outbox event for this gateway.
func stockProjected(t *testing.T, h *editRig, keys, revisions string) {
	t.Helper()
	membershipRead(t, h.b, "SELECT ifnull(group_concat(projection_kind||':'||projection_key||'@'||projection_revision,','),'') FROM (SELECT * FROM "+projectionTable+" ORDER BY projection_kind,projection_key)", keys)
	membershipRead(t, h.b, projectionEvents, revisions)
	membershipRead(t, h.b, `SELECT count(*) FROM sync_outbox e JOIN `+projectionTable+` p ON e.aggregate_key=p.projection_key
		AND e.aggregate_type='IRRIGATION_POLICY_'||CASE p.projection_kind WHEN 'POLICY_RUNTIME' THEN 'RUNTIME' ELSE 'VALVE_RUNTIME' END
		AND e.sync_version<=p.projection_revision AND length(e.event_uuid)=32 AND e.gateway_device_eui='`+membershipGateway+`'`, revisions)
}

// The edit, pause and retry routes publish the 0.9 notification keys after
// the transport, each once per notification, with no recorder set.
func TestPolicyStockProjection(t *testing.T) {
	const zone, valve = "POLICY_RUNTIME:" + policyTestNorth, "VALVE_RUNTIME:" + membershipValve
	h, radio, notified := stockProjectionRig(t, editWeekly)
	request := func(version, execution string) string {
		sv := jwrDB(t, h.b, "SELECT sync_version FROM valve_schedules WHERE schedule_uuid='"+editID+"'")
		return fmt.Sprintf(`{"expected_policy_version":%s,"condition":%s,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"%s","expected_sync_version":%s,"execution":"%s"}]}`, version, editCondition, editID, sv, execution)
	}
	// The edit names the valve twice (revision and schedule): one key.
	editPUT(t, h, request("null", "conditional"), 202, "")
	stockClearCalls(t, radio)
	if *notified != 1 {
		t.Fatal(*notified)
	}
	stockProjected(t, h, zone+"@1,"+valve+"@1", "2")
	for _, kind := range []string{"POLICY_RUNTIME", "VALVE_RUNTIME"} {
		membershipRead(t, h.b, "SELECT json_extract(payload_json,'$.clock.trusted')||' '||json_extract(payload_json,'$.clock.reason')||' '||ifnull(json_extract(payload_json,'$.valid_until'),'null') FROM "+projectionTable+" WHERE projection_kind='"+kind+"'", "0 clock_untrusted_missing_marker null")
	}

	// A duplicate notification over unchanged sources publishes nothing.
	h.b.notifyPolicy(context.Background(), policyAccess{uuid: storedOf(policyTestNorth)}, []string{membershipValve, " " + membershipValve})
	stockProjected(t, h, zone+"@1,"+valve+"@1", "2")

	// Refusals before the commit notify nobody.
	editPUT(t, h, request("7", "conditional"), 409, "")
	policyCall(t, h, "retry-valve", `{"device_eui":"A840410000000002"}`, 422)
	if *notified != 2 || len(radio.take()) != 0 {
		t.Fatal(*notified)
	}

	// The retry notifies the zone and the valve; neither projected source
	// changed, so nothing new is published.
	policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockClearCalls(t, radio)
	if *notified != 3 {
		t.Fatal(*notified)
	}
	stockProjected(t, h, zone+"@1,"+valve+"@1", "2")

	// A projected source changed without a notification (a sensor joined
	// the zone) is published by the next one, here the pause: 0.9 rereads
	// the sources. Each revision is mirrored once.
	h.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=11 WHERE deveui='A840410000000004'")
	stockProjected(t, h, zone+"@1,"+valve+"@1", "2")
	policyCall(t, h, "pause", "{}", 200)
	if *notified != 4 {
		t.Fatal(*notified)
	}
	membershipRead(t, h.b, "SELECT projection_revision FROM "+projectionTable+" WHERE projection_kind='POLICY_RUNTIME'", "2")
	membershipRead(t, h.b, projectionEvents, jwrDB(t, h.b, "SELECT sum(projection_revision) FROM "+projectionTable))
	stockProjected(t, h, zone+"@2,"+valve+"@"+jwrDB(t, h.b, "SELECT projection_revision FROM "+projectionTable+" WHERE projection_kind='VALVE_RUNTIME'"),
		jwrDB(t, h.b, projectionEvents))
}

// A post-commit transport error fails the request before the notification,
// as in 0.9: nothing is published.
func TestPolicyStockProjectionHardError(t *testing.T) {
	h, radio, notified := stockProjectionRig(t, editWeekly)
	h.b.historyExec(t, `CREATE TRIGGER synthetic_readiness BEFORE UPDATE OF conditional_control_json ON valve_settings
		WHEN (SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.phase')='ACCEPTED')>0
		BEGIN SELECT RAISE(ABORT,'synthetic readiness failure'); END`)
	request := `{"expected_policy_version":null,"condition":` + editCondition + `,"enabled":false,"timezone":"UTC","schedule_edits":[{"schedule_uuid":"` + editID + `","expected_sync_version":0,"execution":"conditional"}]}`
	membershipExpect(t, membershipCall(h.b, "PUT", editorPath, h.token, request), 500, "")
	stockClearCalls(t, radio)
	if *notified != 0 {
		t.Fatal(*notified)
	}
	stockProjected(t, h, "", "0")
}

// A failed publication is a logged warning only: the reply, the committed
// write and the error counts stay as they are, and the next notification
// publishes the current source.
func TestPolicyStockProjectionFailure(t *testing.T) {
	h, radio, notified := stockProjectionRig(t, membershipSWTPolicy, membershipSchedule,
		"INSERT INTO valve_settings(device_eui,strega_generation) VALUES('"+membershipValve+"','GEN1')")
	h.b.historyExec(t, `CREATE TRIGGER synthetic_projection BEFORE INSERT ON `+projectionTable+`
		BEGIN SELECT RAISE(ABORT,'synthetic projection failure'); END`)
	var logged strings.Builder
	prior := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prior) })
	v := policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockSent(t, v.Get("send"), 7)
	stockClearCalls(t, radio)
	log.SetOutput(prior)
	if *notified != 1 || !strings.Contains(logged.String(), "conditional projection notification remains pending: ") ||
		!strings.Contains(logged.String(), "synthetic projection failure") || strings.Count(logged.String(), "\n") != 1 {
		t.Fatalf("%d %q", *notified, logged.String())
	}
	membershipRead(t, h.b, "SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings", v.Get("revision").MustString())
	stockProjected(t, h, "", "0")
	if g := h.b.errorCounts.globals(); g.Get("error_counts").Kind != jsvalue.Undefined {
		t.Fatal(valveJSON(g))
	}

	h.b.historyExec(t, "DROP TRIGGER synthetic_projection")
	policyCall(t, h, "retry-valve", policyTestRetry, 202)
	stockClearCalls(t, radio)
	stockProjected(t, h, "POLICY_RUNTIME:"+policyTestNorth+"@1,VALVE_RUNTIME:"+membershipValve+"@1", "2")
}

// The stock clock status is checkValveObservationClock's verdict, read
// from the marker under the data root, never written back.
func TestStockPolicyPublisherClock(t *testing.T) {
	b := &backend{}
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	pub := stockPolicyPublisher(b)
	if got := valveJSON(pub.clock()); got != `{"trusted":false,"reason":"clock_untrusted_missing_marker"}` {
		t.Fatal(got)
	}
	receipt := readValveReceipt()
	if receipt.bootID == "" {
		t.Skip("no boot id on this host")
	}
	marker := fmt.Sprintf(`{"boot_id":%q,"epoch_ms":%d,"uptime_ms":%d,"stratum":2}`, receipt.bootID, time.Now().UnixMilli(), receipt.uptimeMS)
	path := imagePath("/var/run/osi-irrigation-clock.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := valveJSON(pub.clock()); got != `{"trusted":true,"reason":"trusted"}` {
		t.Fatal(got)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatal(entries)
	}
	b.testHooks = true
	if got := valveJSON(pub.clock()); got != `{"trusted":true,"reason":"trusted"}` {
		t.Fatal(got)
	}
}
