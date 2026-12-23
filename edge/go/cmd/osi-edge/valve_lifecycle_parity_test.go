package main

// Oracle f7466016: a malformed stored control on a claimed valve, the reason
// of a retryable lifecycle ACK, and plan/resend of a lifecycle clear whose
// rows went stale. Synthetic devices only; the radio is the loopback stand-in
// of startStockRadio, or absent.

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

const lifecycleResend = `{"commandId":93,"commandType":"RESEND_VALVE_PLAN","eventUuid":"e93","payload":{"device_eui":"A840410000000001"}}`

// lifecycleClaimed is a valve that is still claimed and holds a pending
// lifecycle clear: its policy's sensor left the zone.
func lifecycleClaimed(t *testing.T) (*cycleRig, string) {
	t.Helper()
	h := membershipRig(t, true)
	token := historySessionToken(t, 1, "farmer")
	membershipCleared(t, h.b, membershipCall(h.b, "DELETE", "/api/irrigation-zones/1/devices/"+membershipSensor, token, ""))
	h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	return h, token
}

// Every caller of a claimed valve refuses a control parseControl does not
// accept, writes nothing and reaches no radio: the membership routes answer
// 500 with the message, the valve API its generic 500 (api.js:409-417), and
// the bridge FAILED with the message, queued as FAILED_RETRYABLE. The JSON
// parser's own text is in none of them: one that says "invalid" would make
// the queued ACK terminal (osi-command-ledger/index.js:892-908).
func TestValveMalformedControlClaimed(t *testing.T) {
	const schedule = `{"kind":"WEEKLY","weekdays_mask":1,"start_time":"05:00","duration_minutes":5,"enabled":false}`
	const generic = `{"error":"internal_error","message":"Valve request failed"}`
	for _, c := range malformedControls {
		if c.name == "clear generation" || c.name == "revision mismatch" {
			continue // fields of a stored lifecycle clear
		}
		t.Run(c.name, func(t *testing.T) {
			h := membershipRig(t, true)
			historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','{}')`)
			malformControl(t, h.b, c.set)
			radio := startStockRadio(t)
			token := historySessionToken(t, 1, "farmer")
			before := jwrDB(t, h.b, valve878State)
			for _, call := range []struct{ method, path, body, want string }{
				{"DELETE", "/api/irrigation-zones/1/devices/" + membershipSensor, "", `{"message":"` + c.reason + `"}`},
				{"POST", editRoot + "plan/resend", "", generic},
				{"POST", editRoot + "schedules", schedule, generic},
			} {
				membershipExpect(t, membershipCall(h.b, call.method, call.path, token, call.body), 500, call.want)
				unclaimUnchanged(t, h.b, radio, valve878State, before)
			}
			published := stockPoll(h, lifecycleResend)
			if len(published) != 2 || published[0] != bridgeRaw("93", "RESEND_VALVE_PLAN", "FAILED", `"`+c.reason+`"`, "null") ||
				published[1] != stockAckTopic+bridgeRetryable("93", "RESEND_VALVE_PLAN", c.reason) {
				t.Fatal(published)
			}
			unclaimUnchanged(t, h.b, radio, valve878State, before)
			h.check("SELECT count(*) FROM applied_commands", "0")
		})
	}
}

// The first scoped DELETE and the first cloud unclaim of a claimed valve.
func TestValveMalformedControlUnclaim(t *testing.T) {
	for _, c := range malformedControls {
		if c.name == "clear generation" || c.name == "revision mismatch" {
			continue
		}
		seed := `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('` + membershipValve + `','{}')`
		t.Run(c.name+"/scoped", func(t *testing.T) {
			b := membershipBackend(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence, seed)
			malformControl(t, b, c.set)
			radio := startStockRadio(t)
			before := jwrDB(t, b, valve878State)
			membershipExpect(t, membershipCall(b, "DELETE", "/api/devices/"+membershipValve, historySessionToken(t, 1, "farmer"), ""), 500, `{"message":"`+c.reason+`"}`)
			unclaimUnchanged(t, b, radio, valve878State, before)
		})
		t.Run(c.name+"/cloud", func(t *testing.T) {
			h := newUnclaimRig(t, true)
			historyRun(t, h.b, seed)
			malformControl(t, h.b, c.set)
			radio := startStockRadio(t)
			before := jwrDB(t, h.b, valve878State)
			ack := unclaimCloud(t, h, 91, unclaimValve)
			jwrWant(t, ack, `"FAILED_RETRYABLE"`, "result")
			jwrWant(t, ack, `"`+c.reason+`"`, "reason")
			jwrWant(t, ack, `"`+c.reason+`"`, "detail")
			jwrWant(t, ack, `"detach_not_applied"`, "valveCleanup", "reason")
			unclaimUnchanged(t, h.b, radio, valve878State, before)
			h.check("SELECT count(*) FROM applied_commands", "0")
		})
	}
}

// A cloud schedule disable of a managed zone clears its valves, so a
// malformed control fails it: FAILED_RETRYABLE with the message, nothing
// written.
func TestSyncScheduleCommandMalformedControl(t *testing.T) {
	for _, c := range malformedControls {
		if c.name == "clear generation" || c.name == "revision mismatch" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			h := legacyManaged(t)
			historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','{}')`)
			malformControl(t, h.b, c.set)
			radio := startStockRadio(t)
			before, row := jwrDB(t, h.b, valve878State), jwrDB(t, h.b, legacyRowSQL)
			ack := scheduleResult(t, h, dispatchMsg(91, "UPDATE_SCHEDULE", `"zoneId":1,"triggerMetric":"SWT_AVG","enabled":false`), nil)
			jwrWant(t, ack, `"FAILED_RETRYABLE"`, "result")
			jwrWant(t, ack, `"`+c.reason+`"`, "reason")
			jwrWant(t, ack, `"`+c.reason+`"`, "detail")
			unclaimUnchanged(t, h.b, radio, valve878State, before)
			h.check(legacyRowSQL, row)
			h.check("SELECT enabled FROM irrigation_policies", "1")
			h.check("SELECT count(*) FROM applied_commands", "0")
		})
	}
}

// staleLifecycleClear fails the clear's flush and ages its unsent rows past
// 24 h, so the valve tick marks them FAILED stale_unconfirmed (store.js:653
// failStalePushes). The readiness stays FAILED flush_failed, and a later tick
// with a working radio sends nothing for the clear.
func staleLifecycleClear(t *testing.T, h *cycleRig) {
	t.Helper()
	radio := startStockRadio(t)
	tick := func() []string {
		t.Helper()
		if err := h.b.valveClockTick(t.Context()); err != nil {
			t.Fatal(err)
		}
		return sixbPlanCalls(radio.take())
	}
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	if calls := tick(); len(calls) == 0 || calls[len(calls)-1] != "flush "+membershipValve {
		t.Fatalf("failing tick calls %q", calls)
	}
	h.check(stockReadiness, "LIFECYCLE_CLEAR FAILED flush_failed")
	h.check(sixbRequired, sixbRows("QUEUED:-"))
	h.b.historyExec(t, `UPDATE valve_schedule_pushes SET queued_at=strftime('%Y-%m-%dT%H:%M:%fZ','now','-25 hours') WHERE purpose='WEEKDAY_PLAN'`)
	tick()
	radio.refuse(nil, nil)
	if calls := tick(); len(calls) != 0 {
		t.Fatalf("a stale clear was sent: %q", calls)
	}
	h.check(sixbRequired, sixbRows("FAILED:-"))
	h.check("SELECT group_concat(DISTINCT error) FROM valve_schedule_pushes WHERE purpose='WEEKDAY_PLAN'", "stale_unconfirmed")
	h.check(stockReadiness, "LIFECYCLE_CLEAR FAILED flush_failed")
}

// With every row stale nothing is left to send, and the resend is still a
// failure: push.js:1499-1501 transportFailure reads the FAILED readiness.
// Both the route and the bridge say so, with or without a client, and
// neither writes the clear nor reaches the radio.
func TestValveLifecycleResendStale(t *testing.T) {
	const nothing = `{"sent":0,"attempted":0,"revision":"<id1>","nothingToSend":true,"readiness":{"state":"FAILED","revision":"<id1>","reason":"flush_failed"}`
	for _, tc := range []struct {
		name    string
		client  bool
		change  string
		details string
	}{
		{"working radio", true, "", nothing + "}"},
		{"no client", false, "", nothing + "}"},
		// An unresolved row answers through transport_uncertain first.
		{"one row unknown", true, `UPDATE valve_schedule_pushes SET transport_json=json_set(transport_json,'$.phase','UNKNOWN')
			WHERE rowid=(SELECT min(rowid) FROM valve_schedule_pushes WHERE purpose='WEEKDAY_PLAN')`, nothing + `,"transport_uncertain":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, token := lifecycleClaimed(t)
			staleLifecycleClear(t, h)
			if tc.change != "" {
				h.b.historyExec(t, tc.change)
			}
			radio := startStockRadio(t)
			if !tc.client {
				sixbNoClient(t)
			}
			before := jwrDB(t, h.b, sixbControl) + jwrDB(t, h.b, valve878State)
			state := func() {
				t.Helper()
				if after := jwrDB(t, h.b, sixbControl) + jwrDB(t, h.b, valve878State); after != before {
					t.Fatalf("rows changed:\n%s\nwant\n%s", after, before)
				}
				if calls := radio.take(); len(calls) != 0 {
					t.Fatalf("radio calls %q", calls)
				}
			}
			w := membershipCall(h.b, "POST", editRoot+"plan/resend", token, "")
			membershipExpect(t, w, 503, "")
			body, err := jsvalue.Parse(w.Body.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			stockExact(t, "resend", body, `{"error":"transport_uncertain","message":"Valve transport did not confirm the write","details":`+tc.details+`}`)
			state()
			lifecycleBridgeFailure(t, h, "transport_uncertain", tc.details)
			state()
		})
	}
}

// lifecycleBridgeFailure polls a RESEND_VALVE_PLAN that fails: the raw ACK
// carries the error and the detail object as reason (no phase:
// live-transport.js liveCloudCommand forwards none), the queued ACK is
// retryable with the error, and no ledger row is stored.
func lifecycleBridgeFailure(t *testing.T, h *cycleRig, problem, detail string) {
	t.Helper()
	published := stockPoll(h, lifecycleResend)
	durable := bridgeRetryable("93", "RESEND_VALVE_PLAN", problem)
	if len(published) != 2 || published[1] != stockAckTopic+durable {
		t.Fatal(published)
	}
	raw, err := jsvalue.Parse([]byte(strings.TrimPrefix(published[0], stockAckTopic)))
	if err != nil {
		t.Fatal(err)
	}
	stockExact(t, "bridge", raw, strings.TrimPrefix(bridgeRaw("93", "RESEND_VALVE_PLAN", "FAILED", `"`+problem+`"`, detail), stockAckTopic))
	h.check(pendingAck("93"), durable)
	h.check("SELECT count(*) FROM applied_commands", "0")
}

// A fresh lifecycle clear without a client: the bridge answers
// transport_unavailable with the pending result and the rows stay
// unattempted for the tick.
func TestSyncCloudValveBridgeResendLifecycleNoClient(t *testing.T) {
	h, _ := lifecycleClaimed(t)
	sixbNoClient(t)
	lifecycleBridgeFailure(t, h, "transport_unavailable", sixbPendingClear)
	h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	h.check(sixbRequired, sixbRows("QUEUED:-"))
}

// A clear whose rows ChirpStack accepted has nothing left to send either, and
// its readiness is not FAILED: that resend succeeds, also after a negative
// ACK of one row.
func TestValveLifecycleResendAccepted(t *testing.T) {
	h, token := lifecycleClaimed(t)
	radio := startStockRadio(t)
	for _, negative := range []bool{false, true} {
		if negative {
			h.b.historyExec(t, `UPDATE valve_schedule_pushes SET state='FAILED',error='negative_ack'
				WHERE rowid=(SELECT min(rowid) FROM valve_schedule_pushes WHERE purpose='WEEKDAY_PLAN')`)
		} else {
			membershipExpect(t, membershipCall(h.b, "POST", editRoot+"plan/resend", token, ""), 202, "")
			stockCalls(t, radio, stockClearList(true))
		}
		h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
		membershipExpect(t, membershipCall(h.b, "POST", editRoot+"plan/resend", token, ""), 202, `{"ok":true,"pushes_queued":7}`)
		stockCalls(t, radio, nil)
	}
	if published := stockPoll(h, lifecycleResend); len(published) != 2 || published[0] != bridgeRaw("93", "RESEND_VALVE_PLAN", "SUCCESS", "null", "null") {
		t.Fatal(published)
	}
	stockCalls(t, radio, nil)
}
