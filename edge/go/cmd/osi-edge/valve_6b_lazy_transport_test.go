package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Item 6b: the transports of the valve callers that 0.9 runs on its lazy
// client (push.lazyTransport) or the cloud stand-in (unavailableTransport):
// schedule create, plan/resend from the route and the cloud bridge, and the
// unclaim cleanup of the local DELETE and the cloud UNCLAIM_DEVICE. Without a
// ChirpStack client config every call of those transports fails; nothing
// reaches ChirpStack. Since #877 (f7466016) the lifecycle clear and the
// unclaim cancel ask ensure() first and attempt nothing at all. The valve clock tick keeps the strict radio and leaves
// the clear alone until a config appears. Synthetic devices only; the radio is
// the loopback stand-in of startStockRadio.

const (
	sixbControl = `SELECT conditional_control_json FROM valve_settings WHERE device_eui='` + membershipValve + `'`
	sixbPushes  = `SELECT IFNULL(group_concat(push_id||':'||state||':'||IFNULL(transport_json,'-'),'|'),'') FROM valve_schedule_pushes WHERE purpose<>'CLOCK_SYNC'`
	sixbIntent  = `SELECT json_extract(value,'$.reason')||' '||json_extract(value,'$.status')||' '||json_extract(value,'$.capture_status')||' '||
		json_extract(value,'$.attempt_status')||' '||json_extract(value,'$.result_status')||' '||IFNULL(json_extract(value,'$.error'),'-')
		FROM valve_settings, json_each(conditional_control_json,'$.flushes') WHERE device_eui='` + membershipValve + `' ORDER BY CAST(key AS INTEGER) DESC LIMIT 1`
	sixbIntentID = `SELECT json_extract(value,'$.flush_id') FROM valve_settings, json_each(conditional_control_json,'$.flushes')
		WHERE device_eui='` + membershipValve + `' ORDER BY CAST(key AS INTEGER) DESC LIMIT 1`
	sixbIntents  = `SELECT json_array_length(conditional_control_json,'$.flushes') FROM valve_settings WHERE device_eui='` + membershipValve + `'`
	sixbRequired = `SELECT group_concat(p.state||':'||IFNULL(json_extract(p.transport_json,'$.phase'),'-'),',') FROM valve_settings s,
		json_each(s.conditional_control_json,'$.required_push_ids') r JOIN valve_schedule_pushes p ON p.push_id=r.value
		WHERE s.device_eui='` + membershipValve + `'`
)

func sixbNoClient(t *testing.T) {
	t.Helper()
	t.Setenv("CHIRPSTACK_API_URL", "")
	t.Setenv("CHIRPSTACK_API_KEY", "")
	if chirpstackClientConfigError() == nil {
		t.Fatal("a ChirpStack client config is still present")
	}
}

func sixbRows(state string) string {
	return strings.Repeat(state+",", 6) + state
}

// sixbStrictTick runs the valve clock tick without a client config: it
// writes nothing to the clear or its frames (push.js emitPendingClears:
// ensure() false). The tick's own clock sync is not part of the clear.
func sixbStrictTick(t *testing.T, b *backend) {
	t.Helper()
	control, pushes := jwrDB(t, b, sixbControl), jwrDB(t, b, sixbPushes)
	if err := b.valveClockTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after, rows := jwrDB(t, b, sixbControl), jwrDB(t, b, sixbPushes); after != control || rows != pushes {
		t.Fatalf("the valve tick without a client config wrote to the clear:\n%s\n%s\n%s\n%s", control, after, pushes, rows)
	}
}

// sixbPlanCalls drops the clock sync (fPort 12) that the same tick sends
// to a valve that is still claimed; it is not part of the clear.
func sixbPlanCalls(calls []string) []string {
	return slices.DeleteFunc(calls, func(call string) bool { return strings.HasPrefix(call, "enqueue 12 ") })
}

// sixbRequiredRows is sixbRows for every required row of the stored clear:
// seven for a plan clear, eight for a GEN1 removal (#877).
func sixbRequiredRows(t *testing.T, b *backend, state string) string {
	t.Helper()
	n, err := strconv.Atoi(jwrDB(t, b, `SELECT json_array_length(conditional_control_json,'$.required_push_ids') FROM valve_settings WHERE device_eui='`+membershipValve+`'`))
	if err != nil || n == 0 {
		t.Fatalf("required rows: %d %v", n, err)
	}
	return strings.Repeat(state+",", n-1) + state
}

// sixbRemovalFrames lists the required frames of the stored clear in order.
const sixbRemovalFrames = `SELECT group_concat(p.purpose||':'||p.fport||':'||p.payload_hex,',') FROM valve_settings s,
		json_each(s.conditional_control_json,'$.required_push_ids') r JOIN valve_schedule_pushes p ON p.push_id=r.value
		WHERE s.device_eui='` + membershipValve + `'`

// sixbRemovalGen1 is a GEN1 removal (#877): the scheduler deactivate, then
// the seven empty weekday plans.
func sixbRemovalGen1() string {
	frames := []string{"SCHEDULER_STATUS:21:32"}
	for port := 14; port <= 20; port++ {
		frames = append(frames, fmt.Sprintf("WEEKDAY_PLAN:%d:%s", port, strings.Repeat("FF", 24)))
	}
	return strings.Join(frames, ",")
}

// sixbRecover lets a config appear and runs the valve tick twice: the first
// replays or runs one flush and sends the clear's frames once; the second
// sends nothing for the clear.
func sixbRecover(t *testing.T, b *backend, mode string) []string {
	t.Helper()
	radio := startStockRadio(t)
	if err := b.valveClockTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := sixbPlanCalls(radio.take())
	membershipRead(t, b, stockReadiness, mode+" PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbRequired, sixbRequiredRows(t, b, "QUEUED:ACCEPTED"))
	if err := b.valveClockTick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if again := sixbPlanCalls(radio.take()); len(again) != 0 {
		t.Fatalf("second tick sent %q", again)
	}
	membershipRead(t, b, stockReadiness, mode+" PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbRequired, sixbRequiredRows(t, b, "QUEUED:ACCEPTED"))
	return first
}

// sixbNoFlush: without a config the clear attempts nothing (#877): no flush
// intent is stored.
const sixbNoFlush = `SELECT json_type(conditional_control_json,'$.flushes') IS NULL FROM valve_settings WHERE device_eui='` + membershipValve + `'`

// sixbPendingClear is the clear result without a config (#877, f7466016
// push.js sendPreparedLifecycleClearLocked: ensure() false).
const sixbPendingClear = `{"sent":0,"attempted":0,"revision":"<id1>","pending":true,"reason":"transport_unavailable","readiness":{"state":"PENDING","revision":"<id1>","reason":"awaiting_clear_ack"}}`

// P2 on the local DELETE: the clear runs on the lazy transport, as 0.9's
// routes.js unclaimTransport does. Without a client config (#877) nothing is
// attempted: no flush, no frame phase, readiness unchanged; the valve tick
// sends the whole removal once a config appears.
func TestValve6bUnclaimNoClient(t *testing.T) {
	sixbNoClient(t)
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
	jwrWant(t, got, `"Device removed. Clearing the valve plan is scheduled; the valve may keep its program until it confirms the clear."`, "message")
	jwrWant(t, got, `{"outcome":"clearing_scheduled","reason":"clear_send_pending: transport_unavailable","attempted":true,"device_eui":"A840410000000001","schedules_cleared":1,"clearing_downlinks_sent":0,"in_flight_cancel":"none_active","in_flight_cancel_error":null,"whole_queue_flushed":false,"may_still_hold_plan":true,"plan_clear_confirmed":false,"final":true}`, "valve_cleanup")
	clears := got.Get("clear_results")
	if len(clears.List) != 1 {
		t.Fatalf("clear_results = %s", jwrJSON(t, clears))
	}
	stockExact(t, "no-client clear", clears.List[0], sixbPendingClear)
	jwrWant(t, clears.List[0], `"`+jwrDB(t, b, `SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings`)+`"`, "revision")

	membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbNoFlush, "1")
	membershipRead(t, b, sixbRequired, sixbRequiredRows(t, b, "QUEUED:-"))
	membershipRead(t, b, sixbRemovalFrames, sixbRemovalGen1())

	sixbStrictTick(t, b)
	calls := sixbRecover(t, b, "LIFECYCLE_CLEAR")
	if !slices.Equal(calls, stockRemovalList(true)) {
		t.Fatalf("recovery calls %q, want %q", calls, stockRemovalList(true))
	}
	membershipRead(t, b, sixbIntents, "1")
	membershipRead(t, b, sixbIntent, "lifecycle_clear COMPLETE COMPLETE COMPLETE COMPLETE -")
}

// A clear Go stored before 6b (the adapter skipped the send: PENDING
// awaiting_clear_ack, no flush intent) takes the same tick path: one fresh
// flush, the same removal frames, then nothing.
func TestValve6bUnclaimLegacyPending(t *testing.T) {
	sixbNoClient(t)
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
	b.historyExec(t, `UPDATE valve_settings SET conditional_control_json=json_remove(json_set(conditional_control_json,
		'$.readiness',json_object('state','PENDING','revision',json_extract(conditional_control_json,'$.desired_revision'),'reason','awaiting_clear_ack')),
		'$.flush_failure','$.flushes')`)
	membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbNoFlush, "1")

	sixbStrictTick(t, b)
	calls := sixbRecover(t, b, "LIFECYCLE_CLEAR")
	if !slices.Equal(calls, stockRemovalList(true)) {
		t.Fatalf("recovery calls %q, want %q", calls, stockRemovalList(true))
	}
	membershipRead(t, b, sixbIntents, "1")
	membershipRead(t, b, sixbIntent, "lifecycle_clear COMPLETE COMPLETE COMPLETE COMPLETE -")
}

// An accepted conditional open at unclaim, without a config (#877): the
// cancel needs the queue, so it is not attempted (cancel.js ensure()), and
// the clear attempts nothing either. Nothing reaches ChirpStack and nothing
// is recorded as attempted; the valve keeps the owner. Once a config
// appears the tick sends the whole removal behind the owner, without a
// flush, exactly once.
func TestValve6bUnclaimNoClientActiveOwner(t *testing.T) {
	sixbNoClient(t)
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence, editPending, stockOpenAccepted)
	got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
	t.Logf("valve_cleanup %s", jwrJSON(t, got, "valve_cleanup"))
	jwrWant(t, got, `"clearing_scheduled"`, "valve_cleanup", "outcome")
	jwrWant(t, got, `"not_attempted"`, "valve_cleanup", "in_flight_cancel")
	jwrWant(t, got, `"transport_unavailable"`, "valve_cleanup", "in_flight_cancel_error")
	jwrWant(t, got, `"clear_send_pending: transport_unavailable; in_flight_cancel_not_attempted: transport_unavailable"`, "valve_cleanup", "reason")
	jwrWant(t, got, "0", "valve_cleanup", "clearing_downlinks_sent")
	jwrWant(t, got, "false", "valve_cleanup", "whole_queue_flushed")
	stockExact(t, "no-client clear", got.Get("clear_results").List[0], sixbPendingClear)
	membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbNoFlush, "1")
	membershipRead(t, b, sixbRequired, sixbRequiredRows(t, b, "QUEUED:-"))
	membershipRead(t, b, `SELECT count(*) FROM valve_schedule_pushes WHERE json_extract(transport_json,'$.error') IS NOT NULL`, "0")
	membershipRead(t, b, `SELECT reconciliation_state FROM valve_actuation_expectations`, "PENDING_OBSERVATION")
	radio := startStockRadio(t)
	for tick, want := range [][]string{stockRemovalList(false), nil} {
		if err := b.valveClockTick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if calls := sixbPlanCalls(radio.take()); !slices.Equal(calls, want) {
			t.Fatalf("tick %d calls %q, want %q", tick, calls, want)
		}
	}
	membershipRead(t, b, sixbRequired, sixbRequiredRows(t, b, "QUEUED:ACCEPTED"))
	membershipRead(t, b, `SELECT reconciliation_state FROM valve_actuation_expectations`, "PENDING_OBSERVATION")
}

// P2 on the cloud UNCLAIM_DEVICE: the stand-in transport answers ensure()
// false (#877); the commit-time ACK says clear_send_pending:
// transport_unavailable, and the next tick with a config sends the removal
// once.
func TestValve6bCloudUnclaimNoClient(t *testing.T) {
	sixbNoClient(t)
	h := newUnclaimRig(t, true)
	published := stockPoll(h.cycleRig, unclaimItem(91, unclaimValve))
	reason := "valve_cleanup_clearing_scheduled: clear_send_pending: transport_unavailable"
	h.check("SELECT result||' '||json_extract(result_detail,'$.reason')||' '||json_extract(result_detail,'$.valveCleanup.clearing_downlinks_sent')||' '||json_extract(result_detail,'$.valveCleanup.in_flight_cancel') FROM applied_commands WHERE command_id='91'",
		"APPLIED "+reason+" 0 none_active")
	if len(published) != 1 || !strings.Contains(published[0], reason) {
		t.Fatal(published)
	}
	h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	h.check(sixbNoFlush, "1")
	h.check(sixbRequired, sixbRequiredRows(t, h.b, "QUEUED:-"))
	sixbStrictTick(t, h.b)
	if calls := sixbRecover(t, h.b, "LIFECYCLE_CLEAR"); !slices.Equal(calls, stockRemovalList(true)) {
		t.Fatalf("recovery calls %q, want %q", calls, stockRemovalList(true))
	}
}

// The S2120 unclaim's clear (heldClear) without a config attempts nothing
// (#877), as the other unclaims; a sensor removal is a plan-only clear.
func TestValve6bHeldClearNoClient(t *testing.T) {
	sixbNoClient(t)
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	membershipCleared(t, b, membershipCall(b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipSensor, historySessionToken(t, 1, "farmer"), ""))
	revision := jwrDB(t, b, `SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings`)
	b.heldClear(jsvalue.Obj(jsvalue.Property("device_eui", jsvalue.Str(membershipValve)), jsvalue.Property("revision", jsvalue.Str(revision))), eventTraceNow())
	membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	membershipRead(t, b, sixbNoFlush, "1")
	membershipRead(t, b, sixbRequired, sixbRows("QUEUED:-"))
	membershipRead(t, b, `SELECT count(*) FROM valve_schedule_pushes WHERE purpose='SCHEDULER_STATUS'`, "0")
}

// plan/resend on a lifecycle clear (retryLifecycleClear) runs on the valve
// API's lazy transport: without a config (#877) nothing is attempted, with
// or without an active owner, and the route answers 503
// transport_unavailable with the pending result; the rows stay unattempted
// for the tick.
func TestValve6bResendLifecycleNoClient(t *testing.T) {
	for _, owner := range []bool{false, true} {
		fixtures := []string{membershipSWTPolicy, membershipSchedule, membershipOccurrence}
		if owner {
			fixtures = append(fixtures, editPending, stockOpenAccepted)
		}
		b := membershipBackend(t, "", fixtures...)
		token := historySessionToken(t, 1, "farmer")
		membershipCleared(t, b, membershipCall(b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipSensor, token, ""))
		sixbNoClient(t)
		w := membershipCall(b, "POST", editRoot+"plan/resend", token, "")
		membershipExpect(t, w, 503, "")
		v, err := jsvalue.Parse(w.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		jwrWant(t, v, `"transport_unavailable"`, "error")
		stockExact(t, "resend pending", v.Get("details"), sixbPendingClear)
		membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
		membershipRead(t, b, sixbNoFlush, "1")
		membershipRead(t, b, sixbRequired, sixbRows("QUEUED:-"))
		if owner {
			continue
		}
		sixbStrictTick(t, b)
		if calls := sixbRecover(t, b, "LIFECYCLE_CLEAR"); !slices.Equal(calls, stockClearList(true)) {
			t.Fatalf("recovery calls %q", calls)
		}
	}
}

// Schedule create (conversion) and plan/resend on a conditional valve, the
// route and the cloud bridge: with a config they flush and send the clears;
// without one the lazy flush fails with its intent stored and the next tick
// sends the clears once.
func TestValve6bConditionalRoutesTransport(t *testing.T) {
	const disabled = `{"kind":"WEEKLY","weekdays_mask":1,"start_time":"05:00","duration_minutes":5,"enabled":false}`
	for _, tc := range []struct {
		name string
		call func(t *testing.T, h *cycleRig, token string) jsvalue.Value
	}{
		{"create", func(t *testing.T, h *cycleRig, token string) jsvalue.Value {
			w := membershipCall(h.b, "POST", editRoot+"schedules", token, disabled)
			v, _ := jsvalue.Parse(w.Body.Bytes())
			return jsvalue.Obj(jsvalue.Property("status", jsvalue.Num(float64(w.Code))), jsvalue.Property("body", v))
		}},
		{"resend", func(t *testing.T, h *cycleRig, token string) jsvalue.Value {
			w := membershipCall(h.b, "POST", editRoot+"plan/resend", token, "")
			v, _ := jsvalue.Parse(w.Body.Bytes())
			return jsvalue.Obj(jsvalue.Property("status", jsvalue.Num(float64(w.Code))), jsvalue.Property("body", v))
		}},
		{"bridge", func(t *testing.T, h *cycleRig, token string) jsvalue.Value {
			published := stockPoll(h, `{"commandId":301,"commandType":"RESEND_VALVE_PLAN","eventUuid":"e301","payload":{"device_eui":"A840410000000001"}}`)
			return jsvalue.Obj(jsvalue.Property("status", jsvalue.Num(0)), jsvalue.Property("body", jsvalue.Str(strings.Join(published, "\n"))))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, client := range []bool{true, false} {
				h := membershipRig(t, false)
				historyRun(t, h.b, membershipSWTPolicy, membershipSchedule)
				token := historySessionToken(t, 1, "farmer")
				var radio *stockRadio
				if client {
					radio = startStockRadio(t)
				} else {
					sixbNoClient(t)
				}
				out := tc.call(t, h, token)
				t.Logf("client=%t %s", client, valveJSON(out))
				if client {
					stockCalls(t, radio, stockClearList(true))
					h.check(stockReadiness, "CONDITIONAL PENDING awaiting_clear_ack")
					continue
				}
				switch tc.name {
				case "bridge":
					if !strings.Contains(out.Get("body").MustString(), `"transport_uncertain"`) {
						t.Fatal(valveJSON(out))
					}
				default:
					jwrWant(t, out, "503", "status")
					jwrWant(t, out, `"transport_uncertain"`, "body", "error")
					jwrWant(t, out, `{"code":"transport_unavailable"}`, "body", "details", "error")
				}
				h.check(stockReadiness, "CONDITIONAL FAILED flush_failed")
				h.check(sixbIntent, "conditional_clear UNKNOWN UNKNOWN NOT_STARTED UNKNOWN chirpstack_transport_unavailable")
				h.check(sixbRequired, sixbRows("QUEUED:-"))
				failed := jwrDB(t, h.b, sixbIntentID)
				sixbStrictTick(t, h.b)
				// A FAILED flush with its frames unsent is picked up by the
				// next tick (push.js emitPendingClears): sendPreparedRevision
				// runs a fresh flush; the failed intent stays as it is.
				if calls := sixbRecover(t, h.b, "CONDITIONAL"); !slices.Equal(calls, stockClearList(true)) {
					t.Fatalf("recovery calls %q", calls)
				}
				h.check(sixbIntents, "2")
				h.check(sixbIntent, "conditional_clear COMPLETE COMPLETE COMPLETE COMPLETE -")
				h.check(`SELECT json_extract(conditional_control_json,'$.flushes[0].flush_id')||' '||json_extract(conditional_control_json,'$.flushes[0].status') FROM valve_settings`, failed+" UNKNOWN")
			}
		})
	}
}
