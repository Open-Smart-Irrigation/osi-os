package main

// A legacy STREGA valve whose stored EUI is not sixteen hex digits (imported
// or hand-written data; claim and dispatch do not write one). Unclaiming it
// detaches a valve, so (#877, oracle f7466016) the removal prepares its
// clear: lifecycle.js applyOperationTx keys the unclaimed valve in
// retiredByEui even without a schedule row, and prepareValveClearTx calls
// eui() first, which throws lifecycleError(422, 'invalid_device_eui') before
// push.js prepareLifecycleClearRevisionTx (its own status-less throw is not
// reached). The transaction rolls back: the device stays claimed, its
// actuation rows stay as they were, no push or setting row is written and
// nothing reaches the radio. The local DELETE answers 422 {message, reason}
// (routes.js delete-device-unlink); the cloud UNCLAIM_DEVICE is
// REJECTED_PERMANENT invalid_device_eui (routes.js permanent(): 4xx) with
// valveCleanup not_attempted. Both refuse before the in-flight cancel, so
// every seeded actuation state answers the same. The oracle answer is checked
// by synthetic/nonhex-oracle.js in the B5 evidence.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const nonhexValve = "NOTAHEXEUI000001"

// nonhexExpectation is an active open of the non-hex valve in zone.
func nonhexExpectation(zone int, state, transport string) string {
	return fmt.Sprintf(`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,reconciliation_state,created_at,transport_json)
 VALUES('nonhex-open','%s',%d,'nonhex-open','2026-01-02T06:00:00.000Z',480,'2026-01-02T06:08:00.000Z','unknown','%s','2026-01-02T06:00:00.000Z','%s')`, nonhexValve, zone, state, transport)
}

type nonhexCase struct {
	name, state, transport string
}

var nonhexCases = []nonhexCase{
	{name: "idle"},
	{name: "running", state: "OBSERVED_RUNNING", transport: `{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}`},
	{name: "unsent_intent", state: "PENDING_OBSERVATION", transport: `{"phase":"INTENT"}`},
	{name: "unsent_reservation", state: "PENDING_OBSERVATION", transport: `{}`},
	{name: "attempted_no_queue_id", state: "PENDING_OBSERVATION",
		transport: `{"phase":"ATTEMPTED","attempted_at":"2026-01-02T06:00:01.000Z","effect_snapshot":{"fPort":1,"bytes_hex":"01"}}`},
	{name: "accepted", state: "PENDING_OBSERVATION", transport: `{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}`},
}

func (c nonhexCase) seed(zone int) []string {
	if c.state == "" {
		return nil
	}
	return []string{nonhexExpectation(zone, c.state, c.transport)}
}

// nonhexState is every row the unclaim may write, in one string.
const nonhexState = `SELECT json_array(
	(SELECT json_group_array(json_array(deveui,user_id,irrigation_zone_id,gateway_device_eui,sync_version,updated_at,target_state)) FROM devices),
	(SELECT json_group_array(json_array(expectation_id,reconciliation_state,cancel_reason,transport_json)) FROM valve_actuation_expectations),
	(SELECT count(*) FROM valve_schedule_pushes),
	(SELECT count(*) FROM valve_settings),
	(SELECT json_group_array(json_array(schedule_uuid,enabled,deleted_at,sync_version)) FROM valve_schedules),
	(SELECT count(*) FROM sync_outbox))`

func nonhexRefused(t *testing.T, b *backend, radio *stockRadio, before string) {
	t.Helper()
	unclaimUnchanged(t, b, radio, nonhexState, before)
	if got := jwrDB(t, b, "SELECT IFNULL(user_id,'-') FROM devices WHERE deveui=?", nonhexValve); got == "-" {
		t.Error("the refused unclaim detached the valve")
	}
}

// unclaimUnchanged: the rows query reads are as before, nothing reached the
// radio and the write gate is free.
func unclaimUnchanged(t *testing.T, b *backend, radio *stockRadio, query, before string) {
	t.Helper()
	if after := jwrDB(t, b, query); after != before {
		t.Errorf("rows changed:\n%s\nwant\n%s", after, before)
	}
	if calls := radio.take(); len(calls) != 0 {
		t.Errorf("radio calls %q, want none", calls)
	}
	if !b.writes.TryLock() {
		t.Fatal("write gate held after the answer")
	}
	b.writes.Unlock()
}

const nonhexDevice = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
 VALUES('NOTAHEXEUI000001','Legacy valve','STREGA_VALVE',1,%d,'0016C001F1000001','2026-01-01','2026-01-01')`

// The local DELETE /api/devices/:deveui, legacy and scoped. The answers are
// the oracle's, byte for byte and decoded, with no other key: the legacy
// route (delete-device-unlink) adds the reason, the scoped router answers the
// message alone (probe-f7466016.jsonl, local-flagoff and local-scoped).
func TestUnclaimNonhexValveLocal(t *testing.T) {
	const message = `"device_eui must be 16 hexadecimal characters"`
	for _, mode := range []struct{ name, scoped, want string }{
		{"legacy", "", `{"message":` + message + `,"reason":"invalid_device_eui"}`},
		{"scoped", "1", `{"message":` + message + `}`},
	} {
		for _, c := range nonhexCases {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				b := membershipBackend(t, mode.scoped, append([]string{fmt.Sprintf(nonhexDevice, 11)}, c.seed(11)...)...)
				radio := startStockRadio(t)
				before := jwrDB(t, b, nonhexState)
				w := membershipCall(b, "DELETE", "/api/devices/"+nonhexValve, historySessionToken(t, 1, "farmer"), "")
				membershipExpect(t, w, 422, mode.want)
				got, err := jsvalue.Parse(w.Body.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				want, err := jsvalue.Parse([]byte(mode.want))
				if err != nil {
					t.Fatal(err)
				}
				if jwrJSON(t, got) != jwrJSON(t, want) || len(got.Fields) != len(want.Fields) {
					t.Fatalf("decoded answer %s, want %s", jwrJSON(t, got), jwrJSON(t, want))
				}
				nonhexRefused(t, b, radio, before)
			})
		}
	}
}

// The cloud UNCLAIM_DEVICE with the production cleanup adapter.
func TestUnclaimNonhexValveCloud(t *testing.T) {
	for _, c := range nonhexCases {
		t.Run(c.name, func(t *testing.T) {
			h := newUnclaimRig(t, false)
			historyRun(t, h.b, append([]string{fmt.Sprintf(nonhexDevice, 1)}, c.seed(1)...)...)
			radio := startStockRadio(t)
			before := jwrDB(t, h.b, nonhexState)
			ack := unclaimCloud(t, h, 92, `{"deviceEui":"`+nonhexValve+`"}`)
			jwrWant(t, ack, `"REJECTED_PERMANENT"`, "result")
			jwrWant(t, ack, `"invalid_device_eui"`, "reason")
			jwrWant(t, ack, `"not_attempted"`, "valveCleanup", "outcome")
			jwrWant(t, ack, `"invalid_device_eui"`, "valveCleanup", "reason")
			jwrWant(t, ack, "false", "valveCleanup", "attempted")
			if got := jwrDB(t, h.b, "SELECT count(*) FROM applied_commands WHERE result='REJECTED_PERMANENT'"); got != "1" {
				t.Errorf("terminal rows %s, want 1", got)
			}
			nonhexRefused(t, h.b, radio, before)
		})
	}
}

// unclaimCloud runs one polled UNCLAIM_DEVICE through the production cleanup
// adapter and returns its only ACK.
func unclaimCloud(t *testing.T, h *unclaimRig, id int, payload string) jsvalue.Value {
	t.Helper()
	cmd := flagsPoll(t, h.cycleRig, unclaimItem(id, payload))
	var acks []jsvalue.Value
	a := scheduleCommandAdapter{gateway: jwrTestGateway, now: h.commandClock, record: func(m jsvalue.Value) {
		acks = append(acks, m.Get("payload"))
	}}
	if err := h.b.applyUnclaimCleanup(context.Background(), cmd, h.b.unclaimCleanup(a)); err != nil {
		t.Fatal(err)
	}
	if len(acks) != 1 {
		t.Fatalf("%d acks", len(acks))
	}
	return acks[0]
}

const nonhexDetach = `UPDATE devices SET user_id=NULL,irrigation_zone_id=NULL WHERE deveui='` + nonhexValve + `'`

// A repeated removal of a non-hex valve that is already detached is refused
// too: retiredByEui lists the unclaimed valve whether or not this unclaim
// detaches it, and prepareValveClearTx checks the EUI before it finds that
// nothing is left to clear. The scoped route reaches it (the legacy route
// needs an owner), and so does a cloud command that advances the version or
// names none. A cloud replay of the stored version returns earlier.
func TestUnclaimNonhexDetached(t *testing.T) {
	for _, c := range nonhexCases {
		t.Run("scoped/"+c.name, func(t *testing.T) {
			b := membershipBackend(t, "1", append([]string{fmt.Sprintf(nonhexDevice, 11), nonhexDetach}, c.seed(11)...)...)
			radio := startStockRadio(t)
			before := jwrDB(t, b, nonhexState)
			w := membershipCall(b, "DELETE", "/api/devices/"+nonhexValve, historySessionToken(t, 1, "farmer"), "")
			membershipExpect(t, w, 422, `{"message":"device_eui must be 16 hexadecimal characters"}`)
			unclaimUnchanged(t, b, radio, nonhexState, before)
		})
	}
	for _, c := range []struct{ name, version, result string }{
		{"advancing version", `,"syncVersion":9`, "REJECTED_PERMANENT"},
		{"no version", "", "REJECTED_PERMANENT"},
		{"stored version", `,"syncVersion":7`, "APPLIED"},
	} {
		t.Run("cloud/"+c.name, func(t *testing.T) {
			h := newUnclaimRig(t, false)
			historyRun(t, h.b, fmt.Sprintf(nonhexDevice, 1), nonhexDetach, "UPDATE devices SET sync_version=7 WHERE deveui='"+nonhexValve+"'")
			h.check("SELECT sync_version FROM devices WHERE deveui='"+nonhexValve+"'", "7")
			radio := startStockRadio(t)
			before := jwrDB(t, h.b, nonhexState)
			ack := unclaimCloud(t, h, 92, `{"deviceEui":"`+nonhexValve+`"`+c.version+`}`)
			jwrWant(t, ack, `"`+c.result+`"`, "result")
			if c.result != "APPLIED" {
				jwrWant(t, ack, `"invalid_device_eui"`, "reason")
				jwrWant(t, ack, `"not_attempted"`, "valveCleanup", "outcome")
				jwrWant(t, ack, `"invalid_device_eui"`, "valveCleanup", "reason")
				jwrWant(t, ack, "false", "valveCleanup", "attempted")
			}
			unclaimUnchanged(t, h.b, radio, nonhexState, before)
		})
	}
}

// unclaimValveWork with fake callbacks: a non-hex valve gets its cancel
// outside the held set; a dispatchable valve outside the held set gets
// neither its cancel nor its clear, as 0.9 withValveWriter refuses to expand
// a held set; a held valve gets both.
func TestUnclaimValveWorkHeldSet(t *testing.T) {
	p, str := jsvalue.Property, jsvalue.Str
	mutation := func(eui string) jsvalue.Value {
		return jsvalue.Obj(p("device", jsvalue.Obj(p("deveui", str(strings.ToLower(eui))), p("type_id", str("strega_valve")))),
			p("clears", jsvalue.Arr(jsvalue.Obj(p("device_eui", str(eui)), p("revision", jsvalue.Num(3))))))
	}
	for _, c := range []struct {
		name, eui        string
		held             map[string]struct{}
		cancels, clears  string
		flight, clearWhy string
	}{
		{"nonhex_unheld", nonhexValve, map[string]struct{}{}, nonhexValve, "", "none_active", "valve_writer_expansion"},
		{"dispatchable_unheld", membershipValve, map[string]struct{}{membershipFree: {}}, "", "", "uncertain", "valve_writer_expansion"},
		{"dispatchable_held", membershipValve, map[string]struct{}{membershipValve: {}}, membershipValve, membershipValve, "none_active", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var cancels, clears []string
			released := 0
			a := unclaimCleanupAdapter{
				cancel: func(eui string) (jsvalue.Value, error) {
					cancels = append(cancels, eui)
					return jsvalue.Obj(p("state", str("none_active"))), nil
				},
				clear: func(eui string, _ jsvalue.Value) (jsvalue.Value, error) {
					clears = append(clears, eui)
					return jsvalue.Obj(p("device_eui", str(eui))), nil
				},
			}
			b := &backend{}
			valve, flight, results := b.unclaimValveWork(c.held, mutation(c.eui), a, func() { released++ })
			if !valve || released != 1 {
				t.Fatalf("valve %t released %d", valve, released)
			}
			if got := strings.Join(cancels, ","); got != c.cancels {
				t.Errorf("cancels %q, want %q", got, c.cancels)
			}
			if got := strings.Join(clears, ","); got != c.clears {
				t.Errorf("clears %q, want %q", got, c.clears)
			}
			if got := dispatchText(flight.Get("state")); got != c.flight {
				t.Errorf("flight %q, want %q", got, c.flight)
			}
			if len(results) != 1 || dispatchText(results[0].Get("reason")) != c.clearWhy {
				t.Errorf("clear result %v", results)
			}
		})
	}
}
