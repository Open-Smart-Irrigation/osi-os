package main

// #877 (#878, oracle f7466016): removing a STREGA valve, by the local DELETE
// or the cloud UNCLAIM_DEVICE, deactivates its scheduler (SCHEDULER_STATUS,
// fPort 21, ASCII '2') before the plan clears, and an empty schedule table
// still sends the deactivate. Only the removed valve gets it; zone and
// sensor changes keep their plan-only clears. A clear that could not reach
// ChirpStack stays unattempted for the valve tick; an UNKNOWN frame is never
// replayed; a proven pre-acceptance rejection rebuilds the whole revision,
// with the same frame set, after the backoff. clearing_downlinks_sent counts
// the frames ChirpStack accepted. A repeated removal adds nothing.
// Synthetic devices only; the radio is the loopback stand-in of
// startStockRadio.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/jsvalue"
)

const valve878Gen2 = `INSERT INTO valve_settings(device_eui,strega_generation) VALUES('` + membershipValve + `','GEN2')`

// valve878Removal is the device service calls of a removal: the queue read
// and flush when the clear may flush, the deactivate, then the plan clears
// of the generation (none for an unprogrammed valve).
func valve878Removal(flush bool, generation string, plan bool) []string {
	var calls []string
	if flush {
		calls = append(calls, "get "+membershipValve, "flush "+membershipValve)
	}
	calls = append(calls, "enqueue 21 32")
	switch {
	case !plan:
	case generation == "GEN2":
		calls = append(calls, "enqueue 25 80")
	default:
		for port := 14; port <= 20; port++ {
			calls = append(calls, fmt.Sprintf("enqueue %d %s", port, strings.Repeat("ff", 24)))
		}
	}
	return calls
}

func valve878Enqueues(calls []string) int {
	n := 0
	for _, call := range calls {
		if strings.HasPrefix(call, "enqueue ") {
			n++
		}
	}
	return n
}

// valve878Phases is the transport phase of each required row of the stored
// clear, in order.
const valve878Phases = `SELECT group_concat(IFNULL(json_extract(p.transport_json,'$.phase'),'-'),',') FROM valve_settings s,
	json_each(s.conditional_control_json,'$.required_push_ids') r JOIN valve_schedule_pushes p ON p.push_id=r.value
	WHERE s.device_eui='` + membershipValve + `'`

const valve878Revision = `SELECT json_extract(conditional_control_json,'$.desired_revision') FROM valve_settings WHERE device_eui='` + membershipValve + `'`

const valve878StatusRows = `SELECT count(*) FROM valve_schedule_pushes WHERE purpose='SCHEDULER_STATUS' AND device_eui=?`

func valve878Prepared(t *testing.T, b *backend) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, jwrDB(t, b, `SELECT json_extract(conditional_control_json,'$.prepared_at') FROM valve_settings WHERE device_eui='`+membershipValve+`'`))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func valve878Repeat(state string, n int) string {
	return strings.TrimSuffix(strings.Repeat(state+",", n), ",")
}

// valve878Read is membershipRead with query arguments.
func valve878Read(t *testing.T, b *backend, query, want string, args ...any) {
	t.Helper()
	var value storedValue
	if err := b.db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got := value.jsString(); got != want {
		t.Fatalf("%s = %q, want %q", query, got, want)
	}
}

// valve878Result is clear_results[i] of a removal answer.
func valve878Result(t *testing.T, got jsvalue.Value, i int) jsvalue.Value {
	t.Helper()
	list := got.Get("clear_results")
	if list.Kind != jsvalue.Array || len(list.List) <= i {
		t.Fatalf("clear_results = %s, want an entry %d", jwrJSON(t, list), i)
	}
	return list.List[i]
}

// GEN1 and GEN2, programmed (conditional or fixed) and unprogrammed: the
// local DELETE deactivates the scheduler first, every frame is accepted and
// counted, nothing opens or closes the valve, and the tick repeats nothing.
func TestValve878RemovalFrames(t *testing.T) {
	for _, generation := range []string{"GEN1", "GEN2"} {
		for _, program := range []string{"conditional", "fixed", "none"} {
			t.Run(generation+"/"+program, func(t *testing.T) {
				var fixtures []string
				switch program {
				case "conditional":
					fixtures = append(fixtures, membershipSWTPolicy, membershipSchedule, membershipOccurrence)
				case "fixed":
					fixtures = append(fixtures, editWeekly)
				}
				if generation == "GEN2" {
					fixtures = append(fixtures, valve878Gen2)
				}
				b := membershipBackend(t, "", fixtures...)
				radio := startStockRadio(t)
				got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
				want := valve878Removal(true, generation, program != "none")
				stockCalls(t, radio, want)
				total := valve878Enqueues(want)
				jwrWant(t, got, `"Device removed. Clearing the valve plan is scheduled; the valve may keep its program until it confirms the clear."`, "message")
				jwrWant(t, got, `"clearing_scheduled"`, "valve_cleanup", "outcome")
				jwrWant(t, got, fmt.Sprint(total), "valve_cleanup", "clearing_downlinks_sent")
				jwrWant(t, got, "true", "valve_cleanup", "may_still_hold_plan")
				jwrWant(t, got, "false", "valve_cleanup", "plan_clear_confirmed")
				jwrWant(t, valve878Result(t, got, 0), fmt.Sprint(total), "sent")
				jwrWant(t, valve878Result(t, got, 0), fmt.Sprint(total), "attempted")
				membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
				membershipRead(t, b, valve878Phases, valve878Repeat("ACCEPTED", total))
				membershipRead(t, b, `SELECT count(*) FROM valve_schedule_pushes p, valve_settings s, json_each(s.conditional_control_json,'$.required_push_ids') r
					WHERE p.push_id=r.value AND json_extract(p.transport_json,'$.lifecycle_clear_revision')=json_extract(s.conditional_control_json,'$.desired_revision')`, fmt.Sprint(total))
				membershipRead(t, b, "SELECT count(*) FROM valve_actuation_expectations", "0")
				if err := b.emitPendingValveClear(context.Background(), membershipValve, valve878Prepared(t, b).Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				stockCalls(t, radio, nil)
			})
		}
	}
}

// Zone unassignment, a sensor's zone removal and a sensor unclaim clear the
// valve's plan without a deactivate; unclaiming one valve leaves the other
// valve of the zone without one.
func TestValve878ZoneOnlyControls(t *testing.T) {
	token := historySessionToken(t, 1, "farmer")
	planOnly := func(t *testing.T, b *backend, eui string) {
		t.Helper()
		valve878Read(t, b, valve878StatusRows, "0", eui)
		valve878Read(t, b, `SELECT group_concat(p.purpose,',') FROM valve_settings s, json_each(s.conditional_control_json,'$.required_push_ids') r
			JOIN valve_schedule_pushes p ON p.push_id=r.value WHERE s.device_eui=?`, valve878Repeat("WEEKDAY_PLAN", 7), eui)
	}
	t.Run("sensor zone removal", func(t *testing.T) {
		sixbNoClient(t)
		b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
		membershipCleared(t, b, membershipCall(b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipSensor, token, ""))
		planOnly(t, b, membershipValve)
	})
	t.Run("valve zone removal", func(t *testing.T) {
		sixbNoClient(t)
		b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
		membershipCleared(t, b, membershipCall(b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipValve, token, ""))
		planOnly(t, b, membershipValve)
	})
	t.Run("sensor unclaim", func(t *testing.T) {
		sixbNoClient(t)
		b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
		deviceDeleteCall(t, b, membershipSensor, token, 200)
		planOnly(t, b, membershipValve)
	})
	t.Run("other valve", func(t *testing.T) {
		sixbNoClient(t)
		const other = "A840410000000006"
		b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence,
			`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
				VALUES('`+other+`','Valve B','STREGA_VALVE',1,11,'0016C001F1000001','2026-01-01','2026-01-01')`,
			strings.NewReplacer("'conditional'", "'conditional-b'", membershipValve, other).Replace(membershipSchedule))
		deviceDeleteCall(t, b, membershipValve, token, 200)
		valve878Read(t, b, valve878StatusRows, "1", membershipValve)
		valve878Read(t, b, valve878StatusRows, "0", other)
	})
}

// RPC 14 after a successful flush: the UNKNOWN frames are neither counted
// nor replayed by the tick, and a same-revision resend reports uncertainty.
func TestValve878UnknownNotReplayed(t *testing.T) {
	b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	radio := startStockRadio(t)
	radio.refuse(nil, status.Error(codes.Unavailable, "synthetic outcome unknown"))
	got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
	stockCalls(t, radio, valve878Removal(true, "GEN1", true))
	jwrWant(t, got, "0", "valve_cleanup", "clearing_downlinks_sent")
	jwrWant(t, valve878Result(t, got, 0), "0", "sent")
	jwrWant(t, valve878Result(t, got, 0), "8", "attempted")
	membershipRead(t, b, valve878Phases, valve878Repeat("UNKNOWN", 8))
	revision := jwrDB(t, b, valve878Revision)
	radio.refuse(nil, nil)
	if err := b.emitPendingValveClear(context.Background(), membershipValve, valve878Prepared(t, b).Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	stockCalls(t, radio, nil)
	control, err := loadValveControl(context.Background(), b.db, membershipValve)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.resendLifecycleClear(context.Background(), membershipValve, control, valve878Prepared(t, b).Add(4*time.Hour), true)
	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.status != 503 || refusal.code != "transport_uncertain" {
		t.Fatalf("resend = %v, want 503 transport_uncertain", err)
	}
	jwrWant(t, refusal.details, "true", "transport_uncertain")
	jwrWant(t, refusal.details, "true", "nothingToSend")
	stockCalls(t, radio, nil)
	membershipRead(t, b, valve878Revision, revision)
}

// Only a proven pre-acceptance rejection is retried: after the backoff, as
// one new revision with the whole removal, then nothing more. A reclaim
// before the retry stops the stale removal.
func TestValve878ProvenRejection(t *testing.T) {
	for _, reclaim := range []bool{false, true} {
		b := membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
		radio := startStockRadio(t)
		radio.refuse(nil, status.Error(codes.InvalidArgument, "synthetic refusal"))
		got := deviceDeleteCall(t, b, membershipValve, historySessionToken(t, 1, "farmer"), 200)
		radio.take()
		jwrWant(t, got, "0", "valve_cleanup", "clearing_downlinks_sent")
		membershipRead(t, b, valve878Phases, valve878Repeat("enqueue_rejected", 8))
		membershipRead(t, b, stockReadiness, "LIFECYCLE_CLEAR FAILED enqueue_failed")
		first := jwrDB(t, b, valve878Revision)
		prepared := valve878Prepared(t, b)
		radio.refuse(nil, nil)
		if reclaim {
			b.historyExec(t, "UPDATE devices SET user_id=1 WHERE deveui='"+membershipValve+"'")
		}
		if err := b.emitPendingValveClear(context.Background(), membershipValve, prepared.Add(29*time.Minute)); err != nil {
			t.Fatal(err)
		}
		stockCalls(t, radio, nil)
		if err := b.emitPendingValveClear(context.Background(), membershipValve, prepared.Add(30*time.Minute)); err != nil && !reclaim {
			t.Fatal(err)
		}
		if reclaim {
			stockCalls(t, radio, nil)
			membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.lifecycle_clear.state') FROM valve_settings`, "SUPERSEDED")
			continue
		}
		stockCalls(t, radio, valve878Removal(true, "GEN1", true))
		if second := jwrDB(t, b, valve878Revision); second == first {
			t.Fatal("the retry kept the rejected revision")
		}
		membershipRead(t, b, valve878Phases, valve878Repeat("ACCEPTED", 8))
		if err := b.emitPendingValveClear(context.Background(), membershipValve, prepared.Add(90*time.Minute)); err != nil {
			t.Fatal(err)
		}
		stockCalls(t, radio, nil)
	}
}

// The rebuild keeps the frame set of the revision it replaces: an older
// plan-only clear gains no deactivate, a status-only removal stays
// status-only.
func TestValve878RecoveryFrameSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"plan only", stockClearList(true)},
		{"status only", valve878Removal(true, "GEN1", false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := historySessionToken(t, 1, "farmer")
			var b *backend
			if tc.name == "plan only" {
				b = membershipBackend(t, "", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
			} else {
				b = membershipBackend(t, "")
			}
			radio := startStockRadio(t)
			radio.refuse(nil, status.Error(codes.Unauthenticated, "synthetic refusal"))
			if tc.name == "plan only" {
				membershipExpect(t, membershipCall(b, "DELETE", "/api/irrigation-zones/11/devices/"+membershipSensor, token, ""), 202, "")
			} else {
				deviceDeleteCall(t, b, membershipValve, token, 200)
			}
			radio.take()
			radio.refuse(nil, nil)
			if err := b.emitPendingValveClear(context.Background(), membershipValve, valve878Prepared(t, b).Add(30*time.Minute)); err != nil {
				t.Fatal(err)
			}
			stockCalls(t, radio, tc.want)
		})
	}
}

// The repeated deletes run in scoped mode, as the oracle's #877 route tests:
// the legacy route answers 404 for a valve that is already unclaimed.

// A repeated removal while the first is pending adds nothing: no frame, no
// second cancellation or flush, the same revision; the answer still says
// the valve may hold its plan. After a reclaim, the removal is the
// deactivate alone (the schedules are already retired).
func TestValve878DuplicateRemoval(t *testing.T) {
	for _, repeat := range []string{"local", "after reclaim"} {
		t.Run(repeat, func(t *testing.T) {
			sixbNoClient(t)
			b := membershipBackend(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence, editPending, stockOpenAccepted)
			token := historySessionToken(t, 1, "farmer")
			first := deviceDeleteCall(t, b, membershipValve, token, 200)
			jwrWant(t, first, "0", "valve_cleanup", "clearing_downlinks_sent")
			original := jwrDB(t, b, valve878Revision)
			ids := jwrDB(t, b, `SELECT json_extract(conditional_control_json,'$.required_push_ids') FROM valve_settings`)
			if repeat == "after reclaim" {
				b.historyExec(t, "UPDATE devices SET user_id=1 WHERE deveui='"+membershipValve+"'")
			}
			second := deviceDeleteCall(t, b, membershipValve, token, 200)
			if repeat == "local" {
				jwrWant(t, second, `{"outcome":"clearing_scheduled","reason":null,"attempted":true,"device_eui":"A840410000000001","schedules_cleared":0,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":true,"plan_clear_confirmed":false,"final":true}`, "valve_cleanup")
				jwrWant(t, second, "[]", "clear_results")
				membershipRead(t, b, valve878Revision, original)
				membershipRead(t, b, `SELECT json_extract(conditional_control_json,'$.required_push_ids') FROM valve_settings`, ids)
			} else {
				if jwrDB(t, b, valve878Revision) == original {
					t.Fatal("the removal after a reclaim kept the old revision")
				}
				membershipRead(t, b, `SELECT json_array_length(conditional_control_json,'$.required_push_ids') FROM valve_settings`, "1")
			}
			valve878Read(t, b, valve878StatusRows, map[string]string{"local": "1", "after reclaim": "2"}[repeat], membershipValve)
			radio := startStockRadio(t)
			at := valve878Prepared(t, b).Add(time.Hour)
			// The first tick sends the pending removal behind the open owner
			// (no flush); the second sends nothing.
			for _, want := range [][]string{valve878Removal(false, "GEN1", repeat == "local"), nil} {
				if err := b.emitPendingValveClear(context.Background(), membershipValve, at); err != nil {
					t.Fatal(err)
				}
				stockCalls(t, radio, want)
			}
			membershipRead(t, b, `SELECT reconciliation_state FROM valve_actuation_expectations`, "PENDING_OBSERVATION")
		})
	}
}

// A repeated DELETE after the removal was accepted adds no second
// deactivate and flushes nothing: the accepted frames stay.
func TestValve878RepeatAfterAccept(t *testing.T) {
	b := membershipBackend(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
	radio := startStockRadio(t)
	token := historySessionToken(t, 1, "farmer")
	first := deviceDeleteCall(t, b, membershipValve, token, 200)
	stockCalls(t, radio, valve878Removal(true, "GEN1", true))
	jwrWant(t, first, "8", "valve_cleanup", "clearing_downlinks_sent")
	accepted := jwrDB(t, b, valve878Revision)
	second := deviceDeleteCall(t, b, membershipValve, token, 200)
	stockCalls(t, radio, nil)
	jwrWant(t, second, `"clearing_scheduled"`, "valve_cleanup", "outcome")
	jwrWant(t, second, "0", "valve_cleanup", "clearing_downlinks_sent")
	jwrWant(t, second, "true", "valve_cleanup", "may_still_hold_plan")
	membershipRead(t, b, valve878Revision, accepted)
	membershipRead(t, b, valve878Phases, valve878Repeat("ACCEPTED", 8))
	valve878Read(t, b, valve878StatusRows, "1", membershipValve)
}

// valve878Plan is what a repeated removal must not touch: the clear, its
// frames, the actuation rows and the schedules.
const valve878Plan = `SELECT json_array(
	(SELECT json_group_array(json_array(device_eui,conditional_control_json)) FROM valve_settings),
	(SELECT json_group_array(json_array(push_id,purpose,fport,payload_hex,state,transport_json)) FROM valve_schedule_pushes),
	(SELECT json_group_array(json_array(expectation_id,reconciliation_state,cancel_reason,transport_json)) FROM valve_actuation_expectations),
	(SELECT json_group_array(json_array(schedule_uuid,enabled,deleted_at,sync_version)) FROM valve_schedules))`

const valve878State = "SELECT json_array((" + nonhexState + "),(" + valve878Plan + "))"

// The cloud repeats the unclaim with a later version while the first removal
// is pending and an accepted open is queued: the version advances, and that
// is all. No cancel, no flush, no frame, the same revision.
func TestValve878CloudDuplicate(t *testing.T) {
	h := newUnclaimRig(t, true)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), stockOpenAccepted)
	h.deliver(unclaimItem(91, `{"deviceEui":"A840410000000001","syncVersion":8}`), "APPLIED")
	radio := startStockRadio(t)
	before := jwrDB(t, h.b, valve878Plan)
	ack := unclaimCloud(t, h, 92, `{"deviceEui":"A840410000000001","syncVersion":9}`)
	jwrWant(t, ack, `"APPLIED"`, "result")
	jwrWant(t, ack, `"valve_cleanup_clearing_scheduled"`, "reason")
	jwrWant(t, ack, `{"outcome":"clearing_scheduled","reason":null,"attempted":true,"device_eui":"A840410000000001","schedules_cleared":0,"clearing_downlinks_sent":0,"in_flight_cancel":null,"in_flight_cancel_error":null,"whole_queue_flushed":null,"may_still_hold_plan":true,"plan_clear_confirmed":false,"final":true}`, "valveCleanup")
	unclaimUnchanged(t, h.b, radio, valve878Plan, before)
	h.check("SELECT sync_version FROM devices WHERE deveui='"+membershipValve+"'", "9")
	valve878Read(t, h.b, valve878StatusRows, "1", membershipValve)
}

// A detached valve without a pending removal gets no new one: nothing to
// clear means no clear, and a schedule still stored gets the plan clears
// without a deactivate.
func TestValve878DetachedNoRemoval(t *testing.T) {
	const detach = "UPDATE devices SET user_id=NULL,irrigation_zone_id=NULL WHERE deveui='" + membershipValve + "'"
	t.Run("nothing stored", func(t *testing.T) {
		h := membershipRig(t, false)
		historyRun(t, h.b, detach)
		v := unclaimApply(t, h, unclaimValve, "")
		jwrWant(t, v, "[]", "clears")
		jwrWant(t, v, "false", "preservedRemoval")
		h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
		h.check("SELECT count(*) FROM valve_settings", "0")
	})
	t.Run("schedule stored", func(t *testing.T) {
		h := membershipRig(t, false)
		historyRun(t, h.b, editOnce, detach)
		v := unclaimApply(t, h, unclaimValve, "")
		jwrWant(t, v, "1", "schedules_cleared")
		unclaimPending(t, h, v)
		h.check("SELECT group_concat(purpose) FROM valve_schedule_pushes", valve878Repeat("WEEKDAY_PLAN", 7))
	})
}

// malformedControls are stored conditional controls that store.js parseControl
// refuses: a control that parses with a field it does not accept, an
// incident, text that is not JSON, and JSON that is not an object. set
// replaces the column's value.
var malformedControls = []struct{ name, set, reason string }{
	{"clear generation", `json_set(conditional_control_json,'$.lifecycle_clear.generation','GEN9')`, "conditional_control_malformed"},
	{"opaque not a list", `json_set(conditional_control_json,'$.opaque',json('{}'))`, "conditional_control_malformed"},
	{"revision mismatch", `json_set(conditional_control_json,'$.desired_revision','another-revision')`, "conditional_control_malformed"},
	{"incident", `json_set(conditional_control_json,'$.incident',json('{}'))`, "conditional_incident_malformed"},
	{"not JSON", `'not json'`, "conditional_control_malformed"},
	{"truncated", `'{"mode":"LIFECYCLE_CLEAR"'`, "conditional_control_malformed"},
	{"blank", `'  '`, "conditional_control_malformed"},
	{"array", `'[]'`, "conditional_control_malformed"},
	{"null", `'null'`, "conditional_control_malformed"},
	{"string", `'"x"'`, "conditional_control_malformed"},
	{"number", `'7'`, "conditional_control_malformed"},
}

// malformControl stores one of them on the valve, which has a control.
func malformControl(t *testing.T, b *backend, set string) {
	t.Helper()
	b.historyExec(t, "UPDATE valve_settings SET conditional_control_json="+set+" WHERE device_eui='"+membershipValve+"'")
	membershipRead(t, b, "SELECT count(*) FROM valve_settings WHERE conditional_control_json IS NOT NULL", "1")
}

// A pending removal whose stored control does not parse (store.js:165-184
// parseControl) is not kept as if it were valid: the repeat fails, everything
// rolls back and nothing reaches the radio. The scoped DELETE answers 500;
// the cloud ACK is FAILED_RETRYABLE with the error's text as reason and
// detail (osi-irrigation-policy/routes.js:877-895), for a replay of the
// stored version too. Oracle f7466016.
func TestValve878MalformedPending(t *testing.T) {
	const first = `{"deviceEui":"A840410000000001","syncVersion":8}`
	for _, c := range malformedControls {
		t.Run(c.name+"/scoped", func(t *testing.T) {
			sixbNoClient(t)
			b := membershipBackend(t, "1", membershipSWTPolicy, membershipSchedule, membershipOccurrence)
			token := historySessionToken(t, 1, "farmer")
			deviceDeleteCall(t, b, membershipValve, token, 200)
			malformControl(t, b, c.set)
			radio := startStockRadio(t)
			before := jwrDB(t, b, valve878State)
			membershipExpect(t, membershipCall(b, "DELETE", "/api/devices/"+membershipValve, token, ""), 500, `{"message":"`+c.reason+`"}`)
			unclaimUnchanged(t, b, radio, valve878State, before)
		})
		for _, version := range []string{"8", "9"} {
			t.Run(c.name+"/cloud version "+version, func(t *testing.T) {
				h := newUnclaimRig(t, true)
				h.deliver(unclaimItem(91, first), "APPLIED")
				malformControl(t, h.b, c.set)
				radio := startStockRadio(t)
				before := jwrDB(t, h.b, valve878State)
				ack := unclaimCloud(t, h, 92, strings.Replace(first, ":8}", ":"+version+"}", 1))
				jwrWant(t, ack, `"FAILED_RETRYABLE"`, "result")
				jwrWant(t, ack, `"`+c.reason+`"`, "reason")
				jwrWant(t, ack, `"`+c.reason+`"`, "detail")
				jwrWant(t, ack, `"not_attempted"`, "valveCleanup", "outcome")
				jwrWant(t, ack, `"detach_not_applied"`, "valveCleanup", "reason")
				unclaimUnchanged(t, h.b, radio, valve878State, before)
				h.check("SELECT count(*) FROM applied_commands", "1")
			})
		}
	}
}

// A lifecycle revision needs at least one frame.
func TestValve878EmptyRevision(t *testing.T) {
	b := membershipBackend(t, "")
	err := b.db.withImmediateTx(context.Background(), func(tx *farmConn) error {
		binding, err := readValveLifecycleBinding(context.Background(), tx, membershipValve, jsvalue.Nil(), nil, false)
		if err != nil {
			return err
		}
		_, err = prepareLifecycleClear(context.Background(), tx, membershipValve, binding, "device_unclaim", time.Now(), false, false)
		return err
	})
	var refusal *scheduleError
	if !errors.As(err, &refusal) || refusal.code != "lifecycle_clear_empty" {
		t.Fatalf("err = %v, want lifecycle_clear_empty", err)
	}
	membershipRead(t, b, "SELECT count(*) FROM valve_schedule_pushes", "0")
}
