package main

// A legacy STREGA valve whose stored EUI is not sixteen hex digits (imported
// or hand-written data; claim and dispatch do not write one) keeps its 0.9
// in-flight cancel on unclaim. In 0.9 lifecycle.js uniqueEuis drops such an
// EUI from the held writer set, the transaction commits, and
// cancelForUnclaim runs cancel.js cancelActuation without a writer (the
// writer is taken only for a 16-hex key): no active row answers
// none_active, a running open already_running, a never-sent reservation is
// cancelled in SQLite, and nothing reaches the radio. A dispatchable valve
// outside the held set is still refused with valve_writer_expansion.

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
	cancel                 string // the in_flight_cancel answer
	row                    string // the expectation afterwards
}

var nonhexCases = []nonhexCase{
	{name: "idle", cancel: "none_active", row: "none"},
	{name: "running", state: "OBSERVED_RUNNING", transport: `{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}`,
		cancel: "already_running", row: "OBSERVED_RUNNING"},
	{name: "unsent_intent", state: "PENDING_OBSERVATION", transport: `{"phase":"INTENT"}`, cancel: "cancelled", row: "CANCELLED:device_unclaimed"},
	{name: "unsent_reservation", state: "PENDING_OBSERVATION", transport: `{}`, cancel: "cancelled", row: "CANCELLED:device_unclaimed"},
	// An enqueue answer that was lost: 0.9 reads the queue here with the
	// malformed EUI; the edge does not, and answers as 0.9 does when that
	// read fails (handed_off, nothing flushed).
	{name: "attempted_no_queue_id", state: "PENDING_OBSERVATION",
		transport: `{"phase":"ATTEMPTED","attempted_at":"2026-01-02T06:00:01.000Z","effect_snapshot":{"fPort":1,"bytes_hex":"01"}}`,
		cancel:    "handed_off", row: "PENDING_OBSERVATION"},
	// A flush: flushValveQueue refuses the EUI before any radio call.
	{name: "accepted", state: "PENDING_OBSERVATION", transport: `{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}`,
		cancel: "uncertain", row: "PENDING_OBSERVATION"},
}

func (c nonhexCase) seed(zone int) []string {
	if c.state == "" {
		return nil
	}
	return []string{nonhexExpectation(zone, c.state, c.transport)}
}

func nonhexWant(t *testing.T, b *backend, radio *stockRadio, c nonhexCase, cleanup jsvalue.Value) {
	t.Helper()
	t.Logf("valve_cleanup %s", jwrJSON(t, cleanup))
	if got := dispatchText(cleanup.Get("in_flight_cancel")); got != c.cancel {
		t.Errorf("in_flight_cancel = %q, want %q (error %s)", got, c.cancel, jwrJSON(t, cleanup.Get("in_flight_cancel_error")))
	}
	if c.cancel != "uncertain" && cleanup.Get("in_flight_cancel_error").Truthy() {
		t.Errorf("in_flight_cancel_error = %s", jwrJSON(t, cleanup.Get("in_flight_cancel_error")))
	}
	if got := jwrDB(t, b, "SELECT IFNULL((SELECT reconciliation_state||IFNULL(':'||cancel_reason,'') FROM valve_actuation_expectations WHERE expectation_id='nonhex-open'),'none')"); got != c.row {
		t.Errorf("expectation = %s, want %s", got, c.row)
	}
	if c.row == "CANCELLED:device_unclaimed" {
		if got := jwrDB(t, b, "SELECT target_state FROM devices WHERE deveui=?", nonhexValve); got != "CLOSED" {
			t.Errorf("target_state = %s", got)
		}
	}
	if calls := radio.take(); len(calls) != 0 {
		t.Errorf("radio calls %q, want none", calls)
	}
	if got := jwrDB(t, b, "SELECT IFNULL(user_id,'-') FROM devices WHERE deveui=?", nonhexValve); got != "-" {
		t.Errorf("not unclaimed: user_id=%s", got)
	}
	if !b.writes.TryLock() {
		t.Fatal("write gate held after the answer")
	}
	b.writes.Unlock()
}

const nonhexDevice = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,created_at,updated_at)
 VALUES('NOTAHEXEUI000001','Legacy valve','STREGA_VALVE',1,%d,'0016C001F1000001','2026-01-01','2026-01-01')`

// The local DELETE /api/devices/:deveui.
func TestUnclaimNonhexValveLocal(t *testing.T) {
	for _, c := range nonhexCases {
		t.Run(c.name, func(t *testing.T) {
			b := membershipBackend(t, "", append([]string{fmt.Sprintf(nonhexDevice, 11)}, c.seed(11)...)...)
			radio := startStockRadio(t)
			w := membershipCall(b, "DELETE", "/api/devices/"+nonhexValve, historySessionToken(t, 1, "farmer"), "")
			if w.Code != 200 {
				t.Fatalf("status %d %s", w.Code, w.Body.String())
			}
			got, err := jsvalue.Parse(w.Body.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			nonhexWant(t, b, radio, c, got.Get("valve_cleanup"))
		})
	}
}

// The cloud UNCLAIM_DEVICE with the production cleanup adapter.
func TestUnclaimNonhexValveCloud(t *testing.T) {
	for _, c := range nonhexCases {
		t.Run(c.name, func(t *testing.T) {
			h := newUnclaimRig(t, false)
			historyRun(t, h.b, append([]string{fmt.Sprintf(nonhexDevice, 1)}, c.seed(1)...)...)
			radio := startStockRadio(t)
			cmd := flagsPoll(t, h.cycleRig, unclaimItem(92, `{"deviceEui":"`+nonhexValve+`"}`))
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
			nonhexWant(t, h.b, radio, c, acks[0].Get("valveCleanup"))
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
