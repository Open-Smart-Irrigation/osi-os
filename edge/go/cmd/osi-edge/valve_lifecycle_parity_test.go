package main

// Oracle f7466016: a malformed stored control on a claimed valve, the reason
// of a retryable lifecycle ACK, and plan/resend of a lifecycle clear whose
// rows went stale. Synthetic devices only; the radio is the loopback stand-in
// of startStockRadio, or absent.

import (
	"strings"
	"testing"
	"time"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"osi-edge/internal/ingest"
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

// Fable W1 finding 5 (oracle f7466016 dispatch.js:110,1092 store.parseControl):
// an object control whose shape parseControl rejects (e.g. non-array opaque or
// flushes, incomplete lifecycle_clear, or malformed incident) must refuse
// opaque valve commands before writing valve_settings or calling ChirpStack.
func TestValveOpaqueMalformedControlRefused(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"opaque not array", `{"opaque":"not-a-list"}`, "conditional_control_malformed"},
		{"flushes not array", `{"flushes":"bad"}`, "conditional_control_malformed"},
		{"incomplete lifecycle clear", `{"mode":"LIFECYCLE_CLEAR","lifecycle_clear":{"v":1,"revision":"r1","state":"PENDING"}}`, "conditional_control_malformed"},
		{"malformed incident", `{"incident":"bad"}`, "conditional_incident_malformed"},
	}
	const partialBody = `{"action":"OPEN","percentage":50}`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := membershipRig(t, true)
			historyRun(t, h.b, `UPDATE devices SET strega_model='MOTORIZED' WHERE deveui='`+membershipValve+`'`)
			historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','`+tc.raw+`')`)
			radio := startStockRadio(t)
			token := historySessionToken(t, 1, "farmer")

			// Direct opaque claim refuses with the exact parseControl error, leaves DB intact, and sends nothing.
			phase, _, _, err := h.b.sendStregaSetting(t.Context(), membershipValve, "opaque-malformed", 27, []byte{0x31, 50}, nil)
			if phase != "write_failed" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("sendStregaSetting: phase=%q err=%v, want write_failed + %s", phase, err, tc.want)
			}
			if got := jwrDB(t, h.b, `SELECT conditional_control_json FROM valve_settings WHERE device_eui='`+membershipValve+`'`); got != tc.raw {
				t.Fatalf("conditional_control_json mutated: got %s, want %s", got, tc.raw)
			}
			stockCalls(t, radio, nil)

			// Local HTTP partial-opening route refuses (503) without mutating DB or enqueueing.
			rec := membershipCall(h.b, "PUT", "/api/devices/"+membershipValve+"/strega/partial-opening", token, partialBody)
			if rec.Code != 503 {
				t.Fatalf("local partial-opening: status=%d body=%s, want 503", rec.Code, rec.Body.String())
			}
			if got := jwrDB(t, h.b, `SELECT conditional_control_json FROM valve_settings WHERE device_eui='`+membershipValve+`'`); got != tc.raw {
				t.Fatalf("conditional_control_json mutated after HTTP: got %s, want %s", got, tc.raw)
			}
			stockCalls(t, radio, nil)

			// Cloud SET_STREGA_PARTIAL_OPENING refuses without mutating DB or enqueueing.
			sr := newSettingsRig(t)
			sr.deviceFor(stregaPartialKind)
			historyRun(t, sr.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+dispatchDevice+`','`+tc.raw+`')
				ON CONFLICT(device_eui) DO UPDATE SET conditional_control_json=excluded.conditional_control_json`)
			published := sr.deliver(settingsItem(94, stregaPartialKind, `"action":"OPEN","percentage":50`))
			if len(published) == 0 || !strings.Contains(strings.Join(published, "\n"), "FAILED_RETRYABLE") {
				t.Fatalf("cloud SET_STREGA_PARTIAL_OPENING: published=%v, want FAILED_RETRYABLE", published)
			}
			if got := jwrDB(t, sr.b, `SELECT conditional_control_json FROM valve_settings WHERE device_eui='`+dispatchDevice+`'`); got != tc.raw {
				t.Fatalf("conditional_control_json mutated after cloud: got %s, want %s", got, tc.raw)
			}
			if sr.radio.sent() != 0 {
				t.Fatalf("cloud SET_STREGA_PARTIAL_OPENING sent %d frames, want 0", sr.radio.sent())
			}
		})
	}
}

// CTO Batch 2 controls for Fable W1 finding 5 on a valve carrying a malformed
// stored control ({"opaque":"not-a-list"}):
//  1. Plain CLOSE (local and cloud) and cancel are NOT newly refused.
//  2. An uplink ACK still settles its push (Go only, edge/DELTAS.md), and the
//     CLOSED observation is rolled back as in 0.9 workers.js:313-314.
//  3. Timed close (opaque path) follows 0.9 dispatch.js:1092 (refused with
//     conditional_control_malformed, zero frames sent).
func TestValveMalformedControlAllowsCloseCancelAndObservation(t *testing.T) {
	const malformed = `{"opaque":"not-a-list"}`

	t.Run("local plain CLOSE is sent", func(t *testing.T) {
		h := membershipRig(t, true)
		historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','`+malformed+`')`)
		radio := startStockRadio(t)
		token := historySessionToken(t, 1, "farmer")
		rec := membershipCall(h.b, "POST", "/api/valve/"+membershipValve, token, `{"action":"CLOSE"}`)
		if rec.Code != 202 {
			t.Fatalf("local CLOSE: status=%d body=%s, want 202", rec.Code, rec.Body.String())
		}
		if len(radio.calls) != 1 || radio.calls[0] != "enqueue 1 30" {
			t.Fatalf("local CLOSE radio calls=%v, want [enqueue 1 30]", radio.calls)
		}
	})

	t.Run("cloud plain CLOSE is sent", func(t *testing.T) {
		sr := newSettingsRig(t)
		sr.deviceFor(stregaPartialKind)
		historyRun(t, sr.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+dispatchDevice+`','`+malformed+`')
			ON CONFLICT(device_eui) DO UPDATE SET conditional_control_json=excluded.conditional_control_json`)
		closing := strings.ReplaceAll(strings.Replace(strings.Replace(actorInput, `"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`, 1),
			`"commandId":9`, `"commandId":95`, 1), ownerEvent, settingsEvent(95))
		published := sr.deliver(closing)
		if sr.radio.sent() != 1 || len(published) == 0 {
			t.Fatalf("cloud CLOSE: sent=%d published=%v, want 1 frame", sr.radio.sent(), published)
		}
	})

	// A conditional open is matched to its occurrence by the command id.
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at,command_id,state)
		VALUES('s','2026-01-02','06:00','p','` + membershipValve + `','2026-01-02T06:00:00.000Z','open-1','SENT')`
	cancelRig := func(t *testing.T, control string, rows ...string) (*cycleRig, *stockRadio, func() (int, string)) {
		h := membershipRig(t, false)
		historyRun(t, h.b, append([]string{strings.Replace(editPending, ",11,", ",1,", 1), occurrence,
			`INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('` + membershipValve + `','` + control + `')`}, rows...)...)
		radio := startStockRadio(t)
		token := historySessionToken(t, 1, "farmer")
		return h, radio, func() (int, string) {
			rec := membershipCall(h.b, "POST", "/api/v1/valves/"+membershipValve+"/cancel", token, `{}`)
			return rec.Code, rec.Body.String()
		}
	}

	t.Run("cancel of a never sent conditional open", func(t *testing.T) {
		h, radio, cancel := cancelRig(t, malformed)
		if code, body := cancel(); code != 200 || !strings.Contains(body, `"status":"cancelled"`) {
			t.Fatalf("cancel: status=%d body=%s, want 200 cancelled", code, body)
		}
		stockCalls(t, radio, nil)
		h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "CANCELLED")
		h.check("SELECT conditional_control_json FROM valve_settings", malformed)
	})

	// An open ChirpStack accepted may be on its way, so every conditional
	// cancel that flushes answers 409 actuation_handed_off, with any control.
	// valveCancelCollateral reads the control there. 0.9 refuses the malformed
	// one before its flush; Go flushes (edge/DELTAS.md).
	t.Run("cancel of an accepted conditional open flushes", func(t *testing.T) {
		var bodies []string
		for _, control := range []string{`{}`, malformed} {
			h, radio, cancel := cancelRig(t, control, stockOpenAccepted)
			radio.queue = []*api.DeviceQueueItem{{Id: "00000000-0000-4000-8000-000000000099", DevEui: membershipValve, FPort: 2, Data: []byte{0x41, 8}}}
			code, body := cancel()
			if code != 409 || !strings.Contains(body, `"error":"actuation_handed_off"`) || !strings.Contains(body, `"queue_scope":"full_flush"`) {
				t.Fatalf("control %s: status=%d body=%s, want 409 handed off after a full flush", control, code, body)
			}
			stockCalls(t, radio, []string{"get " + membershipValve, "flush " + membershipValve})
			h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "PENDING_OBSERVATION")
			bodies = append(bodies, body)
		}
		if bodies[0] != bodies[1] {
			t.Fatalf("the malformed control changed the answer:\n%s\n%s", bodies[0], bodies[1])
		}
	})

	// Go only (edge/DELTAS.md, F1): 0.9 throws at workers.js:557 and rolls the
	// ACK back. Here the clock push settles and the stored control stays.
	t.Run("uplink clock ACK settles", func(t *testing.T) {
		h := membershipRig(t, true)
		historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','`+malformed+`')`,
			`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex,state,transport_json) VALUES('clock-1','`+membershipValve+`','CLOCK_SYNC',12,'00','QUEUED',
				'{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000012","attempted_at":"2026-01-02T11:59:00.000Z"}')`)
		event, err := jsvalue.Parse([]byte(`{"deviceInfo":{"devEui":"` + strings.ToLower(membershipValve) + `"},"time":"2026-01-02T12:00:00.000Z",
			"fPort":12,"fCnt":13,"deduplicationId":"ack-malformed-1","object":{"RTC_Port":12,"RTC_status":"00"}}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.b.recordValveACK(t.Context(), event, dailyInstant("2026-01-02T12:00:00Z")); err != nil {
			t.Fatalf("recordValveACK failed on malformed control: %v", err)
		}
		h.check("SELECT state||' '||ack_status||' '||acked_at FROM valve_schedule_pushes WHERE push_id='clock-1'", "ACKED 0 2026-01-02T12:00:00.000Z")
		h.check("SELECT last_clock_sync_acked_at||' '||conditional_control_json FROM valve_settings", "2026-01-02T12:00:00.000Z "+malformed)
	})

	t.Run("uplink observation is rolled back per 0.9", func(t *testing.T) {
		h := membershipRig(t, true)
		historyRun(t, h.b, `UPDATE devices SET current_state='OPEN' WHERE deveui='`+membershipValve+`'`)
		historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','`+malformed+`')`)
		payload := []byte(`{"deviceInfo":{"devEui":"` + strings.ToLower(membershipValve) + `","deviceProfileName":"OSI STREGA Valve"},"fPort":1,"fCnt":12,"deduplicationId":"obs-malformed-1","object":{"Valve":"0","Battery":95,"Temperature":20.5,"Hygrometry":55.0}}`)
		// recordValveObservation parses the stored control strictly, as 0.9
		// recordValveObservationTx does (workers.js:313-314), so the whole
		// observation is rolled back.
		run, err := h.b.ingestSTREGA(t.Context(), ingest.Uplink{Payload: payload, Received: time.Now().UTC()})
		if err != nil || run == nil {
			t.Fatalf("ingestSTREGA setup failed: err=%v runNil=%t", err, run == nil)
		}
		if err := run(); err == nil || !strings.Contains(err.Error(), "conditional_control_malformed") {
			t.Fatalf("ingestSTREGA err=%v, want conditional_control_malformed (0.9 workers.js:314)", err)
		}
		h.check("SELECT current_state FROM devices WHERE deveui='"+membershipValve+"'", "OPEN")
		h.check("SELECT conditional_control_json FROM valve_settings", malformed)
	})

	t.Run("timed close refused at ingress and opaque setting refuses malformed control per 0.9", func(t *testing.T) {
		h := membershipRig(t, true)
		historyRun(t, h.b, `UPDATE devices SET strega_model='MOTORIZED' WHERE deveui='`+membershipValve+`'`)
		historyRun(t, h.b, `INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('`+membershipValve+`','`+malformed+`')`)
		radio := startStockRadio(t)
		token := historySessionToken(t, 1, "farmer")
		timedRec := membershipCall(h.b, "PUT", "/api/devices/"+membershipValve+"/strega/timed-action", token, `{"action":"CLOSE","unit":"SECONDS","amount":30}`)
		if timedRec.Code != 400 || strings.TrimSpace(timedRec.Body.String()) != wantTimedCloseRefusal {
			t.Fatalf("timed close: status=%d body=%s, want 400 %s", timedRec.Code, timedRec.Body.String(), wantTimedCloseRefusal)
		}
		rec := membershipCall(h.b, "PUT", "/api/devices/"+membershipValve+"/strega/partial-opening", token, `{"action":"CLOSE","percentage":50}`)
		if rec.Code != 503 {
			t.Fatalf("partial close on malformed control: status=%d body=%s, want 503", rec.Code, rec.Body.String())
		}
		if got := jwrDB(t, h.b, `SELECT conditional_control_json FROM valve_settings WHERE device_eui='`+membershipValve+`'`); got != malformed {
			t.Fatalf("conditional_control_json mutated: got %s, want %s", got, malformed)
		}
		stockCalls(t, radio, nil)
	})
}
