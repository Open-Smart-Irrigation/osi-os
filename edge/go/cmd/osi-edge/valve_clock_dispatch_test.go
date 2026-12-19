package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// unboundedGolden is effects.js buildUnboundedSafeCloseSnapshot output for
// the encoder's CLOSE frame, device A840410000000001 and receipt boot-a,
// produced by the de8abaa0 module and serialized with JSON.stringify.
func unboundedGolden(uptime int64) string {
	return `{"version":1,"snapshot_version":1,"timing_contract":"UNBOUNDED_SAFE_CLOSE_V1","effect_class":"CLOSE_ONLY",` +
		`"fPort":1,"data":"MA==","bytes_hex":"30","confirmed":false,"encrypted":false,"provenance":{"source":"local_encoder"},` +
		`"encoded_duration_seconds":0,"device_eui":"A840410000000001","finite_release":false,"interval_minutes":null,` +
		`"interval_source":"not_applicable","allowance_minutes":null,"anchor_at":null,"latest_physical_start_at":null,` +
		`"calculated_queue_expires_at":null,"explicit_expiry_at":null,"queue_expires_at":null,"future_effect_end":null,` +
		`"exclusion_end_at":null,"reservation_end_at":null,"expires_at":null,"minimum_gap_minutes":0,` +
		`"qualification":{"qualified":false,"identity":null,"margin_seconds":null,"reason":"clock_untrusted_safe_close"},` +
		`"qualification_context":{"device_eui":"A840410000000001","identity":null},` +
		`"reservation_receipt":{"boot_id":"boot-a","uptime_ms":` + strconv.FormatInt(uptime, 10) + `}}`
}

type valveClockRig struct {
	*clockRig
	b     *backend
	radio *loopbackRadio
}

func newValveClockRig(t *testing.T) *valveClockRig {
	t.Helper()
	b := newHistoryWorkspacesBackend(t, "0", `INSERT INTO devices(deveui,name,type_id,user_id,current_state,created_at,updated_at)
		VALUES ('`+dispatchDevice+`','Test valve','STREGA_VALVE',1,'CLOSED','2026-01-01','2026-01-01')`)
	return &valveClockRig{clockRig: newClockRig(t), b: b, radio: startLoopbackRadio(t)}
}

// dispatch runs one ordinary command and checks that it read the runtime
// clock at reservation, after the snapshot commit and at the claim.
func (r *valveClockRig) dispatch(id, action string, minutes int) jsvalue.Value {
	r.t.Helper()
	r.calls.Store(0)
	phase, _, err := r.b.dispatchValve(r.t.Context(), valveDevice{eui: dispatchDevice}, id, action, minutes, valveDispatchOptions{})
	if phase != "ACCEPTED" || err != nil {
		r.t.Fatalf("dispatch %s: %s %v", id, phase, err)
	}
	if calls := r.calls.Load(); calls != 3 {
		r.t.Fatalf("dispatch %s read the clock %d times, want 3", id, calls)
	}
	return r.transport(id)
}

func (r *valveClockRig) transport(id string) jsvalue.Value {
	r.t.Helper()
	state, err := valveStoredJSON(jwrDB(r.t, r.b, "SELECT transport_json FROM valve_actuation_expectations WHERE command_id='"+id+"'"))
	if err != nil {
		r.t.Fatal(err)
	}
	return state
}

func (r *valveClockRig) uptimeAt(calls map[int32]string) {
	r.before = func(call int32) {
		if text, ok := calls[call]; ok {
			r.write(r.paths.uptime, text)
		}
	}
}

func receiptJSON(uptime int64) string {
	return fmt.Sprintf(`{"boot_id":"boot-a","uptime_ms":%d}`, uptime)
}

// Ported from composition-4c2.test.js:140, :246, :268, :293, :313 and the
// trusted counterparts; each reads the clock fresh at R1, R2 and R3.
func TestValveClockCloseVariant(t *testing.T) {
	for text, uptime := range map[string]int64{"2.01 0.00\n": 2010, "1.12 0.00\n": 1120, "1.13 0.00\n": 1130} {
		t.Run("untrusted "+strings.TrimSpace(text), func(t *testing.T) {
			r := newValveClockRig(t)
			r.write(r.paths.uptime, text)
			state := r.dispatch("close-1", valveClose, 0)
			if got := valveJSON(state.Get("effect_snapshot")); got != unboundedGolden(uptime) {
				t.Fatalf("snapshot %s", got)
			}
			if valveJSON(state.Get("attempt_receipt")) != receiptJSON(uptime) || state.Get("attempt_trusted_at").Kind != jsvalue.Undefined ||
				state.Get("phase").MustString() != "ACCEPTED" || r.radio.sent() != 1 || !bytes.Equal(r.radio.frames[0], []byte{1, 0x30}) {
				t.Fatalf("transport %s frames %x", valveJSON(state), r.radio.frames)
			}
		})
	}
	receipts := func(t *testing.T, calls map[int32]string, reserved, attempted int64) *valveClockRig {
		r := newValveClockRig(t)
		r.uptimeAt(calls)
		state := r.dispatch("close-1", valveClose, 0)
		if valveJSON(state.Get("effect_snapshot").Get("reservation_receipt")) != receiptJSON(reserved) ||
			valveJSON(state.Get("attempt_receipt")) != receiptJSON(attempted) || r.radio.sent() != 1 {
			t.Fatal(valveJSON(state))
		}
		return r
	}
	t.Run("rising uptimes", func(t *testing.T) {
		receipts(t, map[int32]string{1: "2.01 0.00\n", 2: "2.03 0.00\n", 3: "4.02 0.00\n"}, 2010, 4020)
	})
	t.Run("attempt receipt behind the reservation receipt", func(t *testing.T) {
		r := receipts(t, map[int32]string{1: "8.04 0.00\n", 2: "8.03 0.00\n", 3: "2.01 0.00\n"}, 8040, 2010)
		r.before = nil
		// observeClosedEvidence (dispatch.js:1393-1400) checks later CLOSED
		// evidence against the attempt receipt and the marker only; the
		// reservation receipt plays no part. Evidence read behind the attempt
		// receipt is not credited.
		now := time.Now().UnixMilli()
		r.setUptime(2000)
		r.setMarker(now-1000, 1000)
		r.uplink("behind-attempt", 0, time.UnixMilli(now-500))
		if got := r.settled("close-1"); strings.Contains(got, "OBSERVED_CLOSED") {
			t.Fatal("evidence behind the attempt receipt settled the owner:", got)
		}
		// Evidence at or past the attempt receipt, after a marker taken after
		// the attempt, is credited although it is behind the reservation receipt.
		now = time.Now().UnixMilli()
		r.setUptime(5000)
		r.setMarker(now-2000, 3000)
		at := time.UnixMilli(now - 1000)
		r.uplink("past-attempt", 0, at)
		if got := r.settled("close-1"); got != "OBSERVED_CLOSED "+valveISO(at) {
			t.Fatal(got)
		}
		if got := valveJSON(r.transport("close-1").Get("closed_observation").Get("receipt")); got != receiptJSON(5000) {
			t.Fatal(got)
		}
	})
	for _, c := range []struct{ name, boot, uptime string }{
		{"missing uptime", "boot-a\n", ""}, {"non-numeric uptime", "boot-a\n", "abc 0.00\n"}, {"NaN uptime", "boot-a\n", "NaN 0.00\n"},
		{"infinite uptime", "boot-a\n", "Infinity 0.00\n"}, {"negative uptime", "boot-a\n", "-2.00 0.00\n"},
		{"sub-millisecond uptime", "boot-a\n", "2.0001 0.00\n"}, {"missing boot id", "", "2.01 0.00\n"}, {"empty boot id", "\n", "2.01 0.00\n"},
	} {
		t.Run("no receipt: "+c.name, func(t *testing.T) {
			r := newValveClockRig(t)
			for path, text := range map[string]string{r.paths.boot: c.boot, r.paths.uptime: c.uptime} {
				r.write(path, text)
				if text == "" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			state := r.dispatch("close-1", valveClose, 0)
			snapshot := state.Get("effect_snapshot")
			if snapshot.Get("timing_contract").Kind != jsvalue.Undefined || snapshot.Get("anchor_at").Kind != jsvalue.String ||
				state.Get("attempt_receipt").Kind != jsvalue.Undefined || state.Get("attempt_trusted_at").Kind != jsvalue.Undefined || r.radio.sent() != 1 {
				t.Fatal(valveJSON(state))
			}
		})
	}
	t.Run("untrusted at reservation, trusted at the claim", func(t *testing.T) {
		r := newValveClockRig(t)
		r.before = func(call int32) {
			if call == 3 {
				r.trusted()
			}
		}
		state := r.dispatch("close-1", valveClose, 0)
		if valveJSON(state.Get("effect_snapshot")) != unboundedGolden(r.uptime) ||
			state.Get("attempt_trusted_at").MustString() != state.Get("attempted_at").MustString() {
			t.Fatal(valveJSON(state))
		}
	})
	t.Run("trusted at reservation, jump before the claim", func(t *testing.T) {
		r := newValveClockRig(t)
		r.trusted()
		var signature string
		r.before = func(call int32) {
			if call == 3 {
				signature = r.jumped()
			}
		}
		state := r.dispatch("close-1", valveClose, 0)
		if state.Get("effect_snapshot").Get("timing_contract").Kind != jsvalue.Undefined ||
			valveJSON(state.Get("attempt_receipt")) != receiptJSON(r.uptime) || state.Get("attempt_trusted_at").Kind != jsvalue.Undefined {
			t.Fatal(valveJSON(state))
		}
		if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_jump") {
			t.Fatal(primary)
		}
	})
	t.Run("trusted", func(t *testing.T) {
		r := newValveClockRig(t)
		r.trusted()
		state := r.dispatch("close-1", valveClose, 0)
		if state.Get("effect_snapshot").Get("timing_contract").Kind != jsvalue.Undefined ||
			valveJSON(state.Get("attempt_receipt")) != receiptJSON(r.uptime) ||
			state.Get("attempt_trusted_at").MustString() != state.Get("attempted_at").MustString() {
			t.Fatal(valveJSON(state))
		}
	})
	t.Run("untrusted open", func(t *testing.T) {
		r := newValveClockRig(t)
		state := r.dispatch("open-1", valveOpen, 2)
		if state.Get("effect_snapshot").Get("effect_class").MustString() != "SELF_CLOSING_OPEN" ||
			valveJSON(state.Get("attempt_receipt")) != receiptJSON(r.uptime) || state.Get("attempt_trusted_at").Kind != jsvalue.Undefined ||
			!bytes.Equal(r.radio.frames[0], []byte{2, 0x41, 2}) {
			t.Fatal(valveJSON(state))
		}
	})
}

// live-wrapper-4c2.test.js:93, :123: the shipped manual route and the cloud
// bridge each take the unbounded variant under an untrusted clock.
func TestValveClockCloseRoutes(t *testing.T) {
	t.Run("manual", func(t *testing.T) {
		r := newValveClockRig(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/valve/"+dispatchDevice, strings.NewReader(`{"action":"CLOSE"}`))
		req.Header.Set("Authorization", historySessionToken(t, 1, "farmer"))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		r.b.ServeHTTP(response, req)
		if response.Code != http.StatusAccepted || r.radio.sent() != 1 {
			t.Fatalf("HTTP %d %s", response.Code, response.Body)
		}
		state, err := valveStoredJSON(jwrDB(t, r.b, "SELECT transport_json FROM valve_actuation_expectations WHERE device_eui='"+dispatchDevice+"'"))
		if err != nil || valveJSON(state.Get("effect_snapshot")) != unboundedGolden(r.uptime) {
			t.Fatal(valveJSON(state), err)
		}
	})
	t.Run("cloud", func(t *testing.T) {
		h, radio, _ := freshValveRig(t)
		h.b.testHooks = false
		r := newClockRig(t)
		h.dispatchFresh(strings.Replace(actorInput, `"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`, 1))
		if radio.sent() != 1 || !bytes.Equal(radio.frames[0], []byte{1, 0x30}) {
			t.Fatalf("frames %x", radio.frames)
		}
		state, err := valveStoredJSON(jwrDB(t, h.b, "SELECT transport_json FROM valve_actuation_expectations WHERE command_id='9'"))
		if err != nil || valveJSON(state.Get("effect_snapshot")) != unboundedGolden(r.uptime) {
			t.Fatal(valveJSON(state), err)
		}
	})
}

func (r *valveClockRig) uplink(id string, valve int, at time.Time) {
	r.t.Helper()
	payload := fmt.Appendf(nil, `{"deduplicationId":%q,"time":%q,"fPort":4,"deviceInfo":{"deviceProfileName":"STREGA","devEui":%q},"object":{"Valve":%d}}`,
		id, valveISO(at), dispatchDevice, valve)
	write, err := r.b.ingestSTREGA(r.t.Context(), ingest.Uplink{Received: at, Payload: payload})
	if err != nil || write == nil {
		r.t.Fatalf("prepare report: %v", err)
	}
	if err := write(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *valveClockRig) settled(id string) string {
	r.t.Helper()
	return jwrDB(r.t, r.b, "SELECT reconciliation_state||' '||COALESCE(observed_close_at,'-') FROM valve_actuation_expectations WHERE command_id='"+id+"'")
}

// composition-4c2.test.js:140, :168, :341, workers.test.js (report trust),
// and the uplink's two reads (D2).
func TestValveClockCloseEvidence(t *testing.T) {
	// unboundedOwner dispatches a CLOSE under a missing marker, then moves
	// uptime on 100 s and writes a trusted marker 40 s after the attempt.
	unboundedOwner := func(t *testing.T) *valveClockRig {
		r := newValveClockRig(t)
		r.dispatch("close-1", valveClose, 0)
		r.setUptime(r.uptime + 100_000)
		r.trusted()
		return r
	}
	t.Run("marker branch", func(t *testing.T) {
		r := unboundedOwner(t)
		before := time.Now().Add(-61 * time.Second).Truncate(time.Millisecond)
		r.uplink("before-marker", 0, before)
		if got := r.settled("close-1"); strings.Contains(got, "OBSERVED_CLOSED") {
			t.Fatal("evidence older than the marker settled the owner:", got)
		}
		at := time.Now().Add(-time.Second).Truncate(time.Millisecond)
		r.uplink("after-marker", 0, at)
		if got := r.settled("close-1"); got != "OBSERVED_CLOSED "+valveISO(at) {
			t.Fatal(got)
		}
		state := r.transport("close-1")
		if valveJSON(state.Get("closed_observation").Get("receipt")) != receiptJSON(r.uptime) {
			t.Fatal(valveJSON(state))
		}
	})
	t.Run("trusted-at branch", func(t *testing.T) {
		r := newValveClockRig(t)
		r.before = func(call int32) {
			if call == 3 {
				r.trusted()
			}
		}
		state := r.dispatch("close-1", valveClose, 0)
		r.before = nil
		stamp := valveInstant(state.Get("attempt_trusted_at").MustString())
		if stamp.IsZero() || state.Get("effect_snapshot").Get("timing_contract").MustString() != "UNBOUNDED_SAFE_CLOSE_V1" {
			t.Fatal(valveJSON(state))
		}
		r.uplink("before-stamp", 0, stamp.Add(-time.Millisecond))
		if got := r.settled("close-1"); strings.Contains(got, "OBSERVED_CLOSED") {
			t.Fatal("evidence before attempt_trusted_at settled the owner:", got)
		}
		r.uplink("at-stamp", 0, stamp)
		if got := r.settled("close-1"); got != "OBSERVED_CLOSED "+valveISO(stamp) {
			t.Fatal(got)
		}
	})
	t.Run("no attempt receipt", func(t *testing.T) {
		r := unboundedOwner(t)
		state := r.transport("close-1")
		for _, field := range []string{"phase", "attempted_at", "attempt_receipt", "attempt_trusted_at", "queue_id"} {
			state = valveWithout(state, field)
		}
		historyRun(t, r.b, "UPDATE valve_actuation_expectations SET reconciliation_state='PENDING_OBSERVATION', transport_json='"+
			valveJSON(state)+"' WHERE command_id='close-1'")
		r.uplink("closed", 0, time.Now().Add(-time.Second))
		if got := r.settled("close-1"); strings.Contains(got, "OBSERVED_CLOSED") {
			t.Fatal(got)
		}
	})
	t.Run("record written between the report and the evidence", func(t *testing.T) {
		r := unboundedOwner(t)
		r.calls.Store(0)
		r.before = func(call int32) {
			if call == 2 {
				r.jumped()
			}
		}
		r.uplink("closed", 0, time.Now().Add(-time.Second))
		if r.calls.Load() != 2 {
			t.Fatalf("%d clock reads, want 2", r.calls.Load())
		}
		if got := r.settled("close-1"); strings.Contains(got, "OBSERVED_CLOSED") {
			t.Fatal("evidence used the report's verdict:", got)
		}
		r.check(t, "SELECT current_state||' '||COALESCE(json_extract(s.conditional_control_json,'$.observation.untrusted_reports'),'trusted') FROM devices d LEFT JOIN valve_settings s ON s.device_eui=d.deveui WHERE d.deveui='"+dispatchDevice+"'", "CLOSED trusted")
	})
	t.Run("report under a rejection", func(t *testing.T) {
		r := newValveClockRig(t)
		r.write(r.paths.rejection, r.record(r.trusted(), "clock_untrusted_jump"))
		r.uplink("open", 1, time.Now().Add(-time.Second))
		r.check(t, "SELECT json_extract(conditional_control_json,'$.observation.untrusted_reports[0].reason') FROM valve_settings WHERE device_eui='"+dispatchDevice+"'",
			"clock_untrusted_invalidated")
	})
	t.Run("report under a trusted clock", func(t *testing.T) {
		r := newValveClockRig(t)
		r.trusted()
		at := time.Now().Add(-time.Second).Truncate(time.Millisecond)
		r.uplink("open", 1, at)
		r.check(t, "SELECT COALESCE(json_extract(conditional_control_json,'$.observation.untrusted_reports'),'none')||' '||json_extract(conditional_control_json,'$.observation.last_reported_at') FROM valve_settings WHERE device_eui='"+dispatchDevice+"'",
			"none "+valveISO(at))
	})
}

func (r *valveClockRig) check(t *testing.T, query, want string) {
	t.Helper()
	if got := jwrDB(t, r.b, query); got != want {
		t.Fatalf("%s = %q, want %q", query, got, want)
	}
}

func valveWithout(value jsvalue.Value, key string) jsvalue.Value {
	out := jsvalue.Obj()
	for _, field := range value.Fields {
		if (jsvalue.Value{Kind: jsvalue.String, Text: field.Key}).MustString() != key {
			out.Fields = append(out.Fields, field)
		}
	}
	return out
}

// effects.js validateEffectSnapshot's UNBOUNDED_SAFE_CLOSE_V1 rules, Go's two
// stricter rules, and the consumers of a Go-written owner.
func TestValveClockUnboundedValidator(t *testing.T) {
	built := valveUnboundedCloseSnapshot(dispatchDevice, valveClockReceipt{bootID: "boot-a", uptimeMS: 2010})
	if valveJSON(built) != unboundedGolden(2010) {
		t.Fatal(valveJSON(built))
	}
	parse := func() jsvalue.Value {
		s, err := jsvalue.Parse([]byte(unboundedGolden(2010)))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	transport := jsvalue.Obj(jsvalue.Property("attempted_at", jsvalue.Str("2026-10-18T10:00:00.000Z")))
	closed := valveDevice{eui: dispatchDevice, state: sql.NullString{String: "CLOSED", Valid: true},
		updated: sql.NullString{String: "2026-10-18T10:00:01.000Z", Valid: true}}
	holds := func(s jsvalue.Value) bool {
		return valveEffectHolds(s, transport, closed, time.Time{}, time.Time{}, false, false)
	}
	if s := parse(); !validReleasableValveEffect(s, "CLOSE_ONLY") || holds(s) {
		t.Fatal("the 0.9 owner is not valid")
	}
	set := func(key string, value jsvalue.Value) func(*jsvalue.Value) {
		return func(s *jsvalue.Value) { s.Set(jsvalue.Property(key, value)) }
	}
	drop := func(key string) func(*jsvalue.Value) {
		return func(s *jsvalue.Value) { *s = valveWithout(*s, key) }
	}
	receipt := func(text string) func(*jsvalue.Value) {
		value, err := jsvalue.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return set("reservation_receipt", value)
	}
	stamp := jsvalue.Str("2026-10-18T10:00:00.000Z")
	mutations := map[string]func(*jsvalue.Value){
		"provenance with another key":  set("provenance", jsvalue.Obj(jsvalue.Property("source", jsvalue.Str("local_encoder")), jsvalue.Property("encoder", jsvalue.Str("strega-v1")))),
		"duration as text":             set("encoded_duration_seconds", jsvalue.Str("0")),
		"finite_release missing":       drop("finite_release"),
		"finite_release true":          set("finite_release", jsvalue.Bool(true)),
		"interval_minutes set":         set("interval_minutes", jsvalue.Num(10)),
		"interval_minutes missing":     drop("interval_minutes"),
		"allowance_minutes set":        set("allowance_minutes", jsvalue.Num(31)),
		"anchor_at set":                set("anchor_at", stamp),
		"latest start set":             set("latest_physical_start_at", stamp),
		"calculated expiry set":        set("calculated_queue_expires_at", stamp),
		"explicit expiry set":          set("explicit_expiry_at", stamp),
		"queue expiry set":             set("queue_expires_at", stamp),
		"future end set":               set("future_effect_end", stamp),
		"exclusion end set":            set("exclusion_end_at", stamp),
		"reservation end set":          set("reservation_end_at", stamp),
		"expires_at set":               set("expires_at", stamp),
		"interval_source policy":       set("interval_source", jsvalue.Str("documented_default")),
		"minimum gap one":              set("minimum_gap_minutes", jsvalue.Num(1)),
		"minimum gap missing":          drop("minimum_gap_minutes"),
		"qualification reason":         set("qualification", parseJSON(t, `{"qualified":false,"identity":null,"margin_seconds":null,"reason":"qualification_unavailable"}`)),
		"qualification key order":      set("qualification", parseJSON(t, `{"identity":null,"qualified":false,"margin_seconds":null,"reason":"clock_untrusted_safe_close"}`)),
		"receipt missing":              drop("reservation_receipt"),
		"receipt blank boot id":        receipt(`{"boot_id":"  ","uptime_ms":2010}`),
		"receipt fractional uptime":    receipt(`{"boot_id":"boot-a","uptime_ms":2010.5}`),
		"receipt negative uptime":      receipt(`{"boot_id":"boot-a","uptime_ms":-1}`),
		"receipt uptime as text":       receipt(`{"boot_id":"boot-a","uptime_ms":"2010"}`),
		"timing contract in an array":  set("timing_contract", jsvalue.Arr(jsvalue.Str("UNBOUNDED_SAFE_CLOSE_V1"))),
		"qualification context absent": drop("qualification_context"),
		"lower-case device": func(s *jsvalue.Value) {
			s.Set(jsvalue.Property("device_eui", jsvalue.Str(strings.ToLower(dispatchDevice))))
			s.Set(jsvalue.Property("qualification_context", parseJSON(t, `{"device_eui":"`+strings.ToLower(dispatchDevice)+`","identity":null}`)))
		},
	}
	for name, mutate := range mutations {
		s := parse()
		mutate(&s)
		if validReleasableValveEffect(s, "CLOSE_ONLY") || !holds(s) {
			t.Errorf("%s: accepted %s", name, valveJSON(s))
		}
	}

	// Consumers: an owner holds until CLOSED evidence after its attempt,
	// never by a horizon; an unclaimed one holds whatever is observed.
	s := parse()
	state := jsvalue.Obj(jsvalue.Property("effect_snapshot", s), jsvalue.Property("phase", jsvalue.Str("ACCEPTED")),
		jsvalue.Property("attempted_at", jsvalue.Str("2026-10-18T10:00:00.000Z")))
	row := func(close string) jsvalue.Value {
		r := jsvalue.Obj(jsvalue.Property("reconciliation_state", jsvalue.Str("PENDING_OBSERVATION")),
			jsvalue.Property("observed_open_at", jsvalue.Nil()), jsvalue.Property("observed_close_at", jsvalue.Nil()))
		if close != "" {
			r.Set(jsvalue.Property("observed_close_at", jsvalue.Str(close)))
		}
		return r
	}
	for _, c := range []struct {
		name  string
		state jsvalue.Value
		close string
		want  bool
	}{
		{"claimed, no evidence", state, "", true},
		{"claimed, closed after the attempt", state, "2026-10-18T10:00:05.000Z", false},
		{"claimed, closed before the attempt", state, "2026-10-18T09:59:59.000Z", true},
		{"unclaimed, closed", jsvalue.Obj(jsvalue.Property("effect_snapshot", s)), "2026-10-18T10:00:05.000Z", true},
	} {
		at := valveInstant(c.close)
		got := []bool{
			planEffectBlocks(s, c.state, row(c.close)),
			planOwnerBlocks("expectation", row(c.close), c.state),
			(*policyHorizon)(nil).holds(s, c.state, valveDevice{}, time.Time{}, at, false, c.close != ""),
		}
		for i, blocks := range got {
			if blocks != c.want {
				t.Errorf("%s: consumer %d blocks=%v", c.name, i, blocks)
			}
		}
	}
}

func parseJSON(t *testing.T, text string) jsvalue.Value {
	t.Helper()
	value, err := jsvalue.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// D1(a): a Gen1 clock push and a plan push read the clock at their claim.
// The read keeps rejection persistence; neither push gets a receipt or a
// trusted stamp.
func TestValveClockOpaquePushes(t *testing.T) {
	t.Run("gen1 clock push", func(t *testing.T) {
		r := newValveClockRig(t)
		signature := r.jumped()
		r.calls.Store(0)
		if err := r.b.syncValveClock(t.Context(), dispatchDevice, "GEN1", time.Now(), time.Time{}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if r.calls.Load() != 1 || r.radio.sent() != 1 || r.radio.frames[0][0] != 12 {
			t.Fatalf("reads %d frames %x", r.calls.Load(), r.radio.frames)
		}
		state, err := valveStoredJSON(jwrDB(t, r.b, "SELECT transport_json FROM valve_schedule_pushes WHERE purpose='CLOCK_SYNC'"))
		if err != nil || !state.Get("attempted_at").Truthy() || state.Get("attempt_receipt").Kind != jsvalue.Undefined ||
			state.Get("attempt_trusted_at").Kind != jsvalue.Undefined {
			t.Fatal(valveJSON(state), err)
		}
		if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_jump") {
			t.Fatal(primary)
		}
	})
	t.Run("plan push", func(t *testing.T) {
		r := newValveClockRig(t)
		historyRun(t, r.b, `INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES ('push-1','`+dispatchDevice+`','WEEKDAY_PLAN',11,'01')`)
		radio, err := openValveRadio()
		if err != nil {
			t.Fatal(err)
		}
		defer radio.conn.Close()
		signature := r.jumped()
		r.calls.Store(0)
		row := jsvalue.Obj(jsvalue.Property("push_id", jsvalue.Str("push-1")), jsvalue.Property("fport", jsvalue.Num(11)),
			jsvalue.Property("payload_hex", jsvalue.Str("01")), jsvalue.Property("transport_json", jsvalue.Nil()))
		phase, _, problem, claimErr, persistErr := enqueuePlanPushAttempt(t.Context(), r.b, radio, dispatchDevice, row)
		if phase != "ACCEPTED" || problem != nil || claimErr != nil || persistErr != nil || r.calls.Load() != 1 {
			t.Fatal(phase, problem, claimErr, persistErr, r.calls.Load())
		}
		state, err := valveStoredJSON(jwrDB(t, r.b, "SELECT transport_json FROM valve_schedule_pushes WHERE push_id='push-1'"))
		if err != nil || !state.Get("attempted_at").Truthy() || state.Get("attempt_receipt").Kind != jsvalue.Undefined ||
			state.Get("attempt_trusted_at").Kind != jsvalue.Undefined {
			t.Fatal(valveJSON(state), err)
		}
		if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_jump") {
			t.Fatal(primary)
		}
	})
	// enqueueValveCommand reads claimContext before the owner transaction
	// (dispatch.js:1135), so a replay and a claim refusal read it as well.
	t.Run("opaque dispatch", func(t *testing.T) {
		r := newValveClockRig(t)
		radio, err := openValveRadio()
		if err != nil {
			t.Fatal(err)
		}
		defer radio.conn.Close()
		signature := r.jumped()
		send := func(claim func(context.Context, *farmTx) error) (string, bool, error) {
			r.calls.Store(0)
			phase, _, replayed, err := r.b.dispatchValveOpaque(t.Context(), radio, dispatchDevice, "owner-1", 2, []byte{0x40, 5}, claim)
			if r.calls.Load() != 1 {
				t.Fatalf("%d clock reads, want 1", r.calls.Load())
			}
			return phase, replayed, err
		}
		refused := errors.New("refused before the claim")
		if _, _, err := send(func(context.Context, *farmTx) error { return refused }); !errors.Is(err, refused) ||
			jwrDB(t, r.b, "SELECT COUNT(*) FROM valve_settings") != "0" || r.radio.sent() != 0 {
			t.Fatal("claim refusal wrote or sent:", err)
		}
		if phase, replayed, err := send(nil); phase != "ACCEPTED" || replayed || err != nil || r.radio.sent() != 1 {
			t.Fatal(phase, replayed, err)
		}
		owner, err := valveStoredJSON(jwrDB(t, r.b, "SELECT json_extract(conditional_control_json,'$.opaque[0]') FROM valve_settings WHERE device_eui='"+dispatchDevice+"'"))
		if err != nil || !owner.Get("attempted_at").Truthy() || owner.Get("attempt_receipt").Kind != jsvalue.Undefined ||
			owner.Get("attempt_trusted_at").Kind != jsvalue.Undefined {
			t.Fatal(valveJSON(owner), err)
		}
		if phase, replayed, err := send(nil); phase != "ACCEPTED" || !replayed || err != nil || r.radio.sent() != 1 {
			t.Fatal("replay:", phase, replayed, err, r.radio.sent())
		}
		if primary, _ := r.files(); primary != r.record(signature, "clock_untrusted_jump") {
			t.Fatal(primary)
		}
	})
}
