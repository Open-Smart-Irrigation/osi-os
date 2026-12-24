package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// The queue expiry of a cloud valve command (osi-valve-control dispatch.js
// 583-593, 614, 1056-1061, 1159-1174; osi-chirpstack-helper attachExpiry).

const timedActionKey = "action:" + dispatchDevice + ":timed_action:" + ownerEvent

var expiryOpens = []string{valveOpen, "VALVE_COMMAND", "SET_STREGA_TIMED_ACTION"}

// expiryRig runs on the wall clock, which stamps the anchor of a reservation.
// now is the dispatcher's clock; a test replaces it to let time pass at a
// chosen point of one dispatch.
type expiryRig struct {
	*boundRig
	radio     *loopbackRadio
	published *[]string
	issued    time.Time
	clock     func() time.Time
}

func newExpiryRig(t *testing.T) *expiryRig {
	t.Helper()
	h, radio, published := freshValveRig(t)
	h.now = time.Now().UTC().Truncate(time.Millisecond)
	return &expiryRig{h, radio, published, h.now, h.commandClock}
}

func (r *expiryRig) after(d time.Duration) string { return valveISO(r.issued.Add(d)) }

// item is delivery 9 of kind with a five-minute duration. outer and payload
// are extra fields of the delivery and of its payload.
func (r *expiryRig) item(kind, outer, payload string) string {
	key, action := manualCloudKey, `"action":"OPEN_FOR_DURATION","duration_seconds":300,`
	switch kind {
	case "SET_STREGA_TIMED_ACTION":
		key, action = timedActionKey, `"action":"OPEN","duration_seconds":300,`
	case valveClose:
		action = `"action":"CLOSE",`
	}
	comma := func(s string) string {
		if s == "" {
			return ""
		}
		return s + ","
	}
	return `{"commandId":9,"eventUuid":"` + ownerEvent + `","commandType":"` + kind + `","aggregateType":"DEVICE","aggregateKey":"new",` +
		`"createdAt":"` + r.after(-time.Minute) + `","actorUserUuid":"` + grantAdmin + `","leasedToGateway":"` + jwrTestGateway + `","effectKey":"` + key + `",` +
		comma(outer) + `"payload":{` + comma(payload) + action + `"actor_user_uuid":"` + grantAdmin + `","zone_id":1,"device_eui":"` + dispatchDevice + `","effect_key":"` + key + `"}}`
}

func (r *expiryRig) both(kind, value string) string {
	return r.item(kind, `"expiresAt":"`+value+`"`, `"expires_at":"`+value+`"`)
}

func (r *expiryRig) send(raw string) {
	r.t.Helper()
	if err := r.b.dispatchPolled(r.t.Context(), r.poll(cycleAnswer(200, "["+raw+"]")), r.clock); err != nil {
		r.t.Fatal(err)
	}
}

func (r *expiryRig) restart() {
	r.published = restartBackend(r.cycleRig)
}

// delivered marks the waiting answers as taken by the cloud.
func (r *expiryRig) delivered() {
	historyRun(r.t, r.b, "UPDATE command_ack_outbox SET delivered_at='"+valveISO(r.issued)+"' WHERE command_id='9' AND delivered_at IS NULL")
}

func (r *expiryRig) transport() jsvalue.Value {
	r.t.Helper()
	return jwoTestParse(r.t, jwrDB(r.t, r.b, "SELECT transport_json FROM valve_actuation_expectations WHERE command_id='9'"))
}

func (r *expiryRig) wantFrame(kind, expires string) {
	r.t.Helper()
	frame := []byte{2, 0x41, 5}
	if kind == valveClose {
		frame = []byte{1, 0x30}
	}
	if r.radio.sent() != 1 || !bytes.Equal(r.radio.frames[0], frame) || r.radio.expires[0] != expires {
		r.t.Fatalf("%s: frames %x expire %q, want one %x expiring %q; answer %s", kind, r.radio.frames, r.radio.expires, frame, expires,
			jwrDB(r.t, r.b, "SELECT coalesce(max(payload_json),'none') FROM command_ack_outbox WHERE command_id='9'"))
	}
}

// wantBounds checks every time in the stored record against effects.js
// 143-171: only the queue cutoff follows the expiry. The physical horizons
// keep the anchor plus 31 minutes, since they bound what a frame already
// taken by the valve can still do.
func (r *expiryRig) wantBounds(expires string) {
	r.t.Helper()
	v := r.transport()
	s := v.Get("effect_snapshot")
	anchor := dailyInstant(s.Get("anchor_at").MustString())
	cutoff, end := valveISO(anchor.Add(31*time.Minute)), valveISO(anchor.Add(36*time.Minute))
	queue, first := cutoff, "effect_snapshot"
	explicit := jsvalue.Nil()
	if expires != "" {
		explicit, first = jsvalue.Str(expires), "explicit_expiry_at"
		if expires < queue {
			queue = expires
		}
		if !stationString(v.Get("explicit_expiry_at"), expires) {
			r.t.Fatal("transport expiry", rainJSON(v))
		}
	} else if v.Get("explicit_expiry_at").Kind != jsvalue.Undefined {
		r.t.Fatal("transport carries an expiry", rainJSON(v))
	}
	if !strings.HasPrefix(rainJSON(v), `{"`+first+`":`) {
		r.t.Fatal("transport order", rainJSON(v))
	}
	want := jsvalue.Obj()
	got := jsvalue.Obj()
	for _, f := range []struct {
		name  string
		value jsvalue.Value
	}{
		{"latest_physical_start_at", jsvalue.Str(cutoff)}, {"calculated_queue_expires_at", jsvalue.Str(cutoff)},
		{"explicit_expiry_at", explicit}, {"queue_expires_at", jsvalue.Str(queue)}, {"expires_at", jsvalue.Str(queue)},
		{"future_effect_end", jsvalue.Str(end)}, {"exclusion_end_at", jsvalue.Str(end)}, {"reservation_end_at", jsvalue.Str(end)},
	} {
		want.Set(jsvalue.Property(f.name, f.value))
		got.Set(jsvalue.Property(f.name, s.Get(f.name)))
	}
	if rainJSON(got) != rainJSON(want) {
		r.t.Fatalf("snapshot\n got %s\nwant %s", rainJSON(got), rainJSON(want))
	}
	if !validReleasableValveEffect(s, "SELF_CLOSING_OPEN") {
		r.t.Fatal("snapshot fails its own validator", rainJSON(s))
	}
}

const expiryAnswer = `SELECT json_extract(payload_json,'$.result')||' | '||coalesce(json_extract(payload_json,'$.reason'),'')||' | '||coalesce(json_extract(payload_json,'$.detail'),'')
 FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL`

// expiryObserver reads committed state on its own connection, so a clock can
// depend on how far a dispatch has come.
func expiryObserver(t *testing.T, r *expiryRig) func(query string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+r.b.db.path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return func(query string) string {
		var got sql.NullString
		if err := db.QueryRow(query).Scan(&got); err != nil && err != sql.ErrNoRows {
			t.Error(err)
		}
		return got.String
	}
}

// Case 1: with an expiry, ChirpStack gets it, and the stored cutoff is that
// expiry rather than the 31-minute fallback.
func TestSyncCloudValveExpiryPassedOn(t *testing.T) {
	for _, kind := range expiryOpens {
		for _, c := range []struct {
			name  string
			item  func(r *expiryRig, at string) string
			after time.Duration
		}{
			{"both", func(r *expiryRig, at string) string { return r.both(kind, at) }, 5 * time.Minute},
			{"payload expires_at", func(r *expiryRig, at string) string { return r.item(kind, "", `"expires_at":"`+at+`"`) }, 5 * time.Minute},
			{"payload expiresAt", func(r *expiryRig, at string) string { return r.item(kind, "", `"expiresAt":"`+at+`"`) }, 5 * time.Minute},
			{"empty expires_at", func(r *expiryRig, at string) string {
				return r.item(kind, "", `"expires_at":"","expiresAt":"`+at+`"`)
			}, 5 * time.Minute},
			{"outer only", func(r *expiryRig, at string) string { return r.item(kind, `"expiresAt":"`+at+`"`, "") }, 5 * time.Minute},
			{"past the fallback", func(r *expiryRig, at string) string { return r.both(kind, at) }, 2 * time.Hour},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				r := newExpiryRig(t)
				at := r.after(c.after)
				r.send(c.item(r, at))
				r.wantFrame(kind, at)
				r.wantBounds(at)
				r.check("SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='9'", "ACCEPTED")
				r.check(ackNine, "APPLIED transport_pending")
			})
		}
	}
}

// The payload's expiry decides whatever the delivery says. The first case is
// the cloud's own rounding: Instant.toString in the payload, a TIMESTAMPTZ on
// the delivery.
func TestSyncCloudValveExpiryPayloadDecides(t *testing.T) {
	for _, kind := range expiryOpens {
		for _, c := range []struct {
			name           string
			outer, payload func(second string) string
			millis         string
		}{
			{"rounded delivery", func(s string) string { return s + ".124Z" }, func(s string) string { return s + ".123999700Z" }, ".123Z"},
			{"rounded into the next second", func(s string) string { return s + ".999Z" }, func(s string) string { return s + ".998999999Z" }, ".998Z"},
			{"delivery elapsed", func(string) string { return "2020-01-01T00:00:00Z" }, func(s string) string { return s + "Z" }, ".000Z"},
			{"delivery later", func(string) string { return "2099-01-01T00:00:00Z" }, func(s string) string { return s + "Z" }, ".000Z"},
			{"delivery unreadable", func(string) string { return "bad" }, func(s string) string { return s + "Z" }, ".000Z"},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				r := newExpiryRig(t)
				second := r.after(5 * time.Minute)[:19]
				r.send(r.item(kind, `"expiresAt":"`+c.outer(second)+`"`, `"expires_at":"`+c.payload(second)+`"`))
				r.wantFrame(kind, second+c.millis)
				r.wantBounds(second + c.millis)
				r.check(ackNine, "APPLIED transport_pending")
			})
		}
		// An elapsed payload is not kept alive by a later delivery.
		r := newExpiryRig(t)
		r.send(r.item(kind, `"expiresAt":"`+r.after(5*time.Minute)+`"`, `"expires_at":"`+r.after(-time.Second)+`"`))
		if r.radio.sent() != 0 {
			t.Fatal(kind, "sent", r.radio.frames)
		}
		r.check(ackNine, "EXPIRED effect_expired")
	}
}

// A time without a zone is read as new Date reads it, in the process's zone,
// and the fence, the record and ChirpStack all get that one instant. Two
// readers would let a pair that is equal in one zone be sent in the other.
func TestSyncCloudValveExpiryProcessZone(t *testing.T) {
	for _, hours := range []int{-5, 3} {
		zone := time.FixedZone("test", hours*3600)
		rig := func(t *testing.T) (*expiryRig, time.Time) {
			r := newExpiryRig(t)
			before := jsdate.ConfiguredProcessZone()
			jsdate.SetProcessZone(zone)
			t.Cleanup(func() { jsdate.SetProcessZone(before) })
			return r, r.issued.Add(20 * time.Minute).Truncate(time.Minute)
		}
		for _, kind := range expiryOpens {
			for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
				name := fmt.Sprintf("%+d/%s/%s", hours, kind, layout)
				t.Run(name, func(t *testing.T) {
					r, at := rig(t)
					r.send(r.item(kind, "", `"expires_at":"`+at.In(zone).Format(layout)+`","expiresAt":"`+valveISO(at)+`"`))
					r.wantFrame(kind, valveISO(at))
					r.wantBounds(valveISO(at))
				})
				t.Run(name+"/equal only in UTC", func(t *testing.T) {
					r, at := rig(t)
					r.send(r.item(kind, "", `"expires_at":"`+at.Format(layout)+`","expiresAt":"`+valveISO(at)+`"`))
					if r.radio.sent() != 0 {
						t.Fatalf("sent expiring %q", r.radio.expires)
					}
					r.check(expiryAnswer, "REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at")
				})
			}
		}
	}
}

// A stored expiry that cannot be read counts as passed, not as absent.
func TestSyncCloudValveExpiryUnreadableRecord(t *testing.T) {
	claim := &cloudValveClaim{clock: time.Now}
	for _, c := range []struct {
		stored       string
		set, expired bool
	}{
		{`null`, false, false}, {`"2099-01-01T00:00:00.000Z"`, true, false}, {`"2020-01-01T00:00:00.000Z"`, true, true},
		{`"+010000-01-01T00:59:59.000Z"`, true, true}, {`"bad"`, true, true}, {`""`, true, true},
	} {
		transport := jwoTestParse(t, `{"effect_snapshot":{"explicit_expiry_at":`+c.stored+`}}`)
		if _, set := explicitValveExpiry(transport); set != c.set || claim.expired(transport) != c.expired {
			t.Fatal(c.stored, set, claim.expired(transport))
		}
	}
	if _, set := explicitValveExpiry(jsvalue.Obj()); set {
		t.Fatal("no snapshot carries an expiry")
	}
}

// Case 2: without an expiry nothing changes.
func TestSyncCloudValveExpiryAbsent(t *testing.T) {
	for _, kind := range expiryOpens {
		for _, payload := range []string{"", `"expires_at":null,"expiresAt":""`} {
			t.Run(kind+"/"+payload, func(t *testing.T) {
				r := newExpiryRig(t)
				r.send(r.item(kind, "", payload))
				r.wantFrame(kind, "")
				r.wantBounds("")
			})
		}
	}
}

// A cloud CLOSE is sent whatever its expiry says, and never with a queue
// expiry: 0.9 leaves it out of the ledger fence (osi-command-ledger 589-608)
// and builds the encoder's command without it (live-transport.js 293-296).
func TestSyncCloudValveExpiryNeverStopsClose(t *testing.T) {
	for _, c := range []struct {
		name string
		at   func(r *expiryRig) string
	}{
		{"none", nil},
		{"ahead", func(r *expiryRig) string { return r.after(5 * time.Minute) }},
		{"elapsed", func(r *expiryRig) string { return r.after(-time.Hour) }},
		{"unreadable", func(*expiryRig) string { return "not-a-date" }},
	} {
		for _, untrusted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/untrusted=%t", c.name, untrusted), func(t *testing.T) {
				r := newExpiryRig(t)
				// Without a trusted clock the CLOSE carries no wall horizon.
				if clock := newClockRig(t); !untrusted {
					clock.trusted()
				}
				raw := r.item(valveClose, "", "")
				if c.at != nil {
					raw = r.both(valveClose, c.at(r))
				}
				r.send(raw)
				r.wantFrame(valveClose, "")
				v := r.transport()
				if v.Get("explicit_expiry_at").Kind != jsvalue.Undefined || v.Get("effect_snapshot").Get("explicit_expiry_at").Kind != jsvalue.Null ||
					!stationString(v.Get("effect_snapshot").Get("effect_class"), "CLOSE_ONLY") || !stationString(v.Get("phase"), "ACCEPTED") {
					t.Fatal(rainJSON(v))
				}
				if unbounded := v.Get("effect_snapshot").Get("timing_contract").Kind == jsvalue.String; unbounded != untrusted {
					t.Fatal("unbounded", unbounded, rainJSON(v))
				}
				// A repeat, also after a restart, sends no second frame.
				r.delivered()
				r.restart()
				r.send(raw)
				r.wantFrame(valveClose, "")
			})
		}
	}
}

// A CLOSE whose expiry passes while it is on its way is still sent, without a
// queue expiry. Time passes with the commit of the reservation, or with the
// commit of the claim. Each clock read of the dispatch and the entry of the
// enqueue call record the committed phase and whether the expiry had passed.
func TestSyncCloudValveExpiryCloseCrossesExpiry(t *testing.T) {
	const phase = "SELECT coalesce(json_extract(transport_json,'$.phase'),'reserved') FROM valve_actuation_expectations WHERE command_id='9'"
	for _, c := range []struct {
		from, reserved string // from: the commit that lets the expiry pass
	}{{"reserved", "reserved passed=true"}, {"ATTEMPTED", "reserved passed=false"}} {
		t.Run(c.from, func(t *testing.T) {
			r := newExpiryRig(t)
			look := expiryObserver(t, r)
			expires := r.issued.Add(5 * time.Minute)
			r.clock = func() time.Time {
				if at := look(phase); at == "" || at == "reserved" && c.from != "reserved" {
					return r.issued
				}
				return expires.Add(time.Hour)
			}
			seen := func() string { return fmt.Sprintf("%s passed=%t", look(phase), !r.clock().Before(expires)) }
			var reads []string
			var entry atomic.Value // written in the server's goroutine
			runtime := newClockRig(t)
			runtime.trusted()
			runtime.before = func(int32) { reads = append(reads, seen()) }
			r.radio.during = func() { entry.Store(seen()) }
			r.send(r.both(valveClose, valveISO(expires)))
			if !slices.Contains(reads, c.reserved) {
				t.Fatalf("between reservation and claim %q, want %q", reads, c.reserved)
			}
			if got := entry.Load(); got != "ATTEMPTED passed=true" {
				t.Fatalf("at the enqueue call: %v", got)
			}
			r.wantFrame(valveClose, "")
			r.check(phase, "ACCEPTED")
			r.check("SELECT result FROM applied_commands WHERE command_id='9'", "APPLIED")
			if v := r.transport(); v.Get("explicit_expiry_at").Kind != jsvalue.Undefined || v.Get("effect_snapshot").Get("explicit_expiry_at").Kind != jsvalue.Null {
				t.Fatal(rainJSON(v))
			}
		})
	}
}

// Case 3: an expiry that is not after now is answered EXPIRED by the ledger
// fence and leaves no reservation.
func TestSyncCloudValveExpiryAlreadyElapsed(t *testing.T) {
	for _, kind := range expiryOpens {
		for _, ago := range []time.Duration{0, time.Minute} {
			r := newExpiryRig(t)
			r.send(r.both(kind, r.after(-ago)))
			if r.radio.sent() != 0 {
				t.Fatal(kind, "sent", r.radio.frames)
			}
			r.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "0")
			r.check("SELECT result FROM applied_commands WHERE command_id='9'", "EXPIRED")
			r.check(ackNine, "EXPIRED effect_expired")
		}
	}
}

// Case 4: an expiry that is no date or lies past the year 9999, or two in the
// payload that disagree, is refused by the ledger fence. A date that Date.parse reads and nowIso does not passes that
// fence and is refused by the reservation (timestamps.js parseInstant).
func TestSyncCloudValveExpiryInvalid(t *testing.T) {
	for _, kind := range expiryOpens {
		for _, c := range []struct {
			name string
			item func(r *expiryRig) string
			want string
		}{
			{"no date", func(r *expiryRig) string { return r.both(kind, "not-a-date") }, "REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at"},
			{"past year 9999", func(r *expiryRig) string { return r.both(kind, "9999-12-31T23:59:59-01:00") },
				"REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at"},
			{"delivery past year 9999", func(r *expiryRig) string { return r.item(kind, `"expiresAt":"9999-12-31T23:59:59-01:00"`, "") },
				"REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at"},
			{"payload disagrees", func(r *expiryRig) string {
				return r.item(kind, "", `"expiresAt":"`+r.after(5*time.Minute)+`","expires_at":"`+r.after(6*time.Minute)+`"`)
			}, "REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at"},
			{"not ISO", func(r *expiryRig) string {
				return r.both(kind, r.issued.Add(time.Hour).Format("Mon, 02 Jan 2006 15:04:05 GMT"))
			}, "FAILED_RETRYABLE | now must be a valid timestamp | now must be a valid timestamp"},
			{"blank", func(r *expiryRig) string { return r.item(kind, "", `"expires_at":"  "`) },
				"FAILED_RETRYABLE | now must be a valid timestamp | now must be a valid timestamp"},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				r := newExpiryRig(t)
				r.send(c.item(r))
				if r.radio.sent() != 0 {
					t.Fatalf("sent %x expiring %q", r.radio.frames, r.radio.expires)
				}
				r.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "0")
				r.check(expiryAnswer, c.want)
			})
		}
	}
}

// Only text is an expiry. A JSON number is refused, alone or beside text that
// names a later time: the fence must not take 2030 for the year while the
// reservation takes it for milliseconds. An array or object that converts to
// blank text, or not at all, is refused too: it is not absent, and a payload
// that holds one does not yield to the delivery.
func TestSyncCloudValveExpiryNotText(t *testing.T) {
	const later = `"2099-01-01T00:00:00Z"`
	for _, kind := range expiryOpens {
		type sent struct{ name, outer, payload string }
		cases := []sent{
			{"expires_at", "", `"expires_at":2030`},
			{"expiresAt", "", `"expiresAt":2030`},
			{"delivery", `"expiresAt":2030`, ""},
			{"live delivery", `"expiresAt":` + later, `"expires_at":2030`},
			{"both numbers", "", `"expires_at":2030,"expiresAt":2030`},
			{"year in text", "", `"expires_at":2030,"expiresAt":"2030"`},
			{"text first", "", `"expires_at":"2030-01-01T00:00:00Z","expiresAt":2030`},
			{"same year in text", "", `"expires_at":2030,"expiresAt":"2030-01-01T00:00:00Z"`},
			{"later text", "", `"expires_at":2030,"expiresAt":` + later},
			{"milliseconds ahead", "", `"expires_at":4070908800000`},
		}
		for _, value := range []string{`[]`, `[null]`, `[" "]`, `{}`, `{"toString":0}`, `{"toString":null}`, `false`, `true`, `0`} {
			cases = append(cases, sent{"delivery " + value, `"expiresAt":` + value, ""}, sent{"payload " + value, "", `"expires_at":` + value},
				sent{"payload " + value + " live delivery", `"expiresAt":` + later, `"expiresAt":` + value},
				sent{"payload " + value + " later text", `"expiresAt":` + later, `"expires_at":` + value + `,"expiresAt":` + later})
		}
		for _, c := range cases {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				r := newExpiryRig(t)
				r.send(r.item(kind, c.outer, c.payload))
				if r.radio.sent() != 0 {
					t.Fatalf("sent %x expiring %q", r.radio.frames, r.radio.expires)
				}
				r.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "0")
				r.check(expiryAnswer, "REJECTED_PERMANENT | invalid_expires_at | invalid_expires_at")
			})
		}
	}
}

// Case 5: the expiry elapses while the open is on its way. Nothing is sent
// from any point, and a later delivery sends nothing either.
func TestSyncCloudValveExpiryElapsesBeforeEnqueue(t *testing.T) {
	// The answers are those of 0.9's own nodes with the time passing at the
	// same two points.
	const stored = "SELECT coalesce(json_extract(transport_json,'$.phase'),'reserved') FROM valve_actuation_expectations WHERE command_id='9'"
	for _, kind := range expiryOpens {
		for _, c := range []struct {
			name, reached, phase, ledger, answer string
		}{
			{"after the reservation", "reserved", "reserved", "UNKNOWN command_expired",
				"FAILED_RETRYABLE | immutable queue cutoff has elapsed | immutable queue cutoff has elapsed"},
			{"after the claim", "ATTEMPTED", "enqueue_failed_before_acceptance", "REJECTED_PERMANENT enqueue_failed_before_acceptance",
				"FAILED_RETRYABLE | Command expired | Command expired"},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				r := newExpiryRig(t)
				at := r.after(5 * time.Minute)
				look := expiryObserver(t, r)
				r.clock = func() time.Time {
					if look(stored) == c.reached {
						return r.issued.Add(5 * time.Minute)
					}
					return r.issued
				}
				raw := r.both(kind, at)
				r.send(raw)
				if r.radio.sent() != 0 {
					t.Fatalf("sent %x expiring %q", r.radio.frames, r.radio.expires)
				}
				r.check(stored, c.phase)
				r.wantBounds(at)
				r.check("SELECT result||' '||json_extract(result_detail,'$.transportPhase') FROM applied_commands WHERE command_id='9'", c.ledger)
				r.check(expiryAnswer, c.answer)
				if c.phase != "reserved" {
					v := r.transport()
					if !stationString(v.Get("failure_code"), c.phase) || v.Get("failed_at").Kind != jsvalue.String || v.Get("queue_id").Kind != jsvalue.Undefined {
						t.Fatal(rainJSON(v))
					}
					r.check("SELECT json_extract(result_detail,'$.error') FROM applied_commands WHERE command_id='9'", "Command expired")
				}
				// Repeats on either side of the expiry, and after a restart.
				r.clock = func() time.Time { return r.issued }
				r.delivered()
				r.send(raw)
				r.delivered()
				r.restart()
				r.clock = func() time.Time { return r.issued.Add(time.Hour) }
				r.send(raw)
				if r.radio.sent() != 0 {
					t.Fatalf("repeat sent %x", r.radio.frames)
				}
			})
		}
	}
}

// Case 5, first check: the command waited for the valve writer until its
// expiry had passed. The reservation refuses it and rolls back.
func TestSyncCloudValveExpiryElapsesBeforeReservation(t *testing.T) {
	for _, kind := range expiryOpens {
		r := newExpiryRig(t)
		at := r.after(5 * time.Minute)
		source := jwoTestParse(t, r.both(kind, at))
		request := parseCloudValve(kind, source.Get("payload"), source)
		request.expires = cloudValveExpiry(source)
		clock := func() time.Time { return r.issued.Add(5 * time.Minute) }
		phase, queueID, _, err := r.b.sendCloudValve(t.Context(), request, source, clock)
		if phase != "write_failed" || queueID != "" || r.radio.sent() != 0 {
			t.Fatal(kind, phase, queueID, err, r.radio.sent())
		}
		if code, detail := valveEncoderFault(err); code != "command_expired" || detail != "command expiry must be after now" {
			t.Fatal(kind, code, detail)
		}
		r.check("SELECT (SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9')||' '||(SELECT count(*) FROM applied_commands WHERE command_id='9')", "0 0")
	}
}

// Case 6: a repeat after a restart replays the stored answer. A crash between
// the reservation and the claim is answered as unresolved, before and after
// the expiry. No frame goes out twice.
func TestSyncCloudValveExpiryRestart(t *testing.T) {
	for _, kind := range expiryOpens {
		t.Run(kind+"/accepted", func(t *testing.T) {
			r := newExpiryRig(t)
			at := r.after(5 * time.Minute)
			raw := r.both(kind, at)
			r.send(raw)
			r.wantFrame(kind, at)
			ledger := jwrDB(t, r.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'")
			for _, later := range []time.Duration{time.Minute, time.Hour} {
				r.delivered()
				r.restart()
				r.clock = func() time.Time { return r.issued.Add(later) }
				r.send(raw)
				r.wantFrame(kind, at)
				r.wantBounds(at)
				r.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", ledger)
			}
		})
		t.Run(kind+"/reserved", func(t *testing.T) {
			r := newExpiryRig(t)
			at := r.after(5 * time.Minute)
			raw := r.both(kind, at)
			historyRun(t, r.b, respawnNoClaim, respawnNoAnswer, respawnNoSettle)
			_ = r.b.dispatchPolled(t.Context(), r.poll(cycleAnswer(200, "["+raw+"]")), r.clock)
			r.wantBounds(at)
			for _, later := range []time.Duration{time.Minute, time.Hour} {
				r.restart()
				r.clock = func() time.Time { return r.issued.Add(later) }
				r.send(raw)
				r.check(ackNine, "FAILED_RETRYABLE transport_pending")
				r.delivered()
			}
			if r.radio.sent() != 0 {
				t.Fatal("sent after the crash", r.radio.frames)
			}
		})
	}
}

// Case 7: the enqueue result is unknown. The stored expiry stays, and no
// repeat sends again, before or after the expiry; each is answered as
// unresolved, a CLOSE included.
func TestSyncCloudValveExpiryUnknownEnqueue(t *testing.T) {
	for _, kind := range append([]string{valveClose}, expiryOpens...) {
		t.Run(kind, func(t *testing.T) {
			r := newExpiryRig(t)
			at := r.after(5 * time.Minute)
			sent := at
			if kind == valveClose {
				sent = ""
			}
			raw := r.both(kind, at)
			r.radio.lost = true
			r.send(raw)
			r.wantFrame(kind, sent)
			r.check("SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='9'", "UNKNOWN")
			r.check(expiryAnswer, "FAILED_RETRYABLE | test response lost | test response lost")
			r.radio.lost = false
			for _, later := range []time.Duration{time.Minute, time.Hour} {
				r.delivered()
				r.restart()
				r.clock = func() time.Time { return r.issued.Add(later) }
				r.send(raw)
				r.wantFrame(kind, sent)
				if kind != valveClose {
					r.wantBounds(at)
				}
				r.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason')||' '||json_extract(payload_json,'$.transportPhase') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL",
					"FAILED_RETRYABLE transport_pending UNKNOWN")
				r.check("SELECT count(*) FROM applied_commands WHERE command_id='9' AND result='APPLIED'", "0")
			}
		})
	}
}

// The expiry passes inside the enqueue call, after the last check. The frame
// already carries its expiry, so ChirpStack drops it if it is still queued.
// With the reply the open is accepted; without one it stays unresolved. No
// repeat sends again.
func TestSyncCloudValveExpiryPassesDuringEnqueue(t *testing.T) {
	const answer = "SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason')||' '||json_extract(payload_json,'$.transportPhase') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL"
	for _, kind := range expiryOpens {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost=%t", kind, lost), func(t *testing.T) {
				r := newExpiryRig(t)
				at := r.after(5 * time.Minute)
				var passed atomic.Bool
				r.clock = func() time.Time {
					if passed.Load() {
						return r.issued.Add(5*time.Minute + time.Second)
					}
					return r.issued
				}
				r.radio.during = func() { passed.Store(true) }
				r.radio.lost = lost
				phase, repeat := "ACCEPTED", "APPLIED transport_pending ACCEPTED"
				if lost {
					phase, repeat = "UNKNOWN", "FAILED_RETRYABLE transport_pending UNKNOWN"
				}
				raw := r.both(kind, at)
				r.send(raw)
				if !passed.Load() {
					t.Fatal("no enqueue call")
				}
				r.wantFrame(kind, at)
				r.wantBounds(at)
				r.check("SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations WHERE command_id='9'", phase)
				if lost {
					r.check(expiryAnswer, "FAILED_RETRYABLE | test response lost | test response lost")
				} else {
					r.check(answer, repeat)
				}
				r.radio.lost = false
				for i := range 2 {
					r.delivered()
					if i == 1 {
						r.restart()
					}
					r.send(raw)
					r.wantFrame(kind, at)
					r.check(answer, repeat)
				}
			})
		}
	}
}

// Control: a local open and CLOSE reach ChirpStack without a queue expiry and
// keep the calculated bounds.
func TestSyncCloudValveExpiryLocalUnchanged(t *testing.T) {
	for _, action := range []string{valveOpen, valveClose} {
		r := newExpiryRig(t)
		minutes := 5
		if action == valveClose {
			minutes = 0
		}
		phase, _, err := r.b.dispatchValve(context.Background(), valveDevice{eui: dispatchDevice}, "9", action, minutes, valveDispatchOptions{})
		if phase != "ACCEPTED" || err != nil {
			t.Fatal(action, phase, err)
		}
		r.wantFrame(action, "")
		if action == valveOpen {
			r.wantBounds("")
		}
	}
}

// The recorded answers carry the bytes the queue stored.
func TestSyncCloudValveExpiryAnswerPublished(t *testing.T) {
	r := newExpiryRig(t)
	r.send(r.both(valveOpen, r.issued.Add(time.Hour).Format("Mon, 02 Jan 2006 15:04:05 GMT")))
	var got, want map[string]any
	if len(*r.published) != 1 {
		t.Fatal(*r.published)
	}
	_, body, _ := strings.Cut((*r.published)[0], " ")
	if json.Unmarshal([]byte(body), &got) != nil ||
		json.Unmarshal([]byte(jwrDB(t, r.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")), &want) != nil ||
		!reflect.DeepEqual(got, want) || got["result"] != "FAILED_RETRYABLE" {
		t.Fatal(got, want)
	}
}
