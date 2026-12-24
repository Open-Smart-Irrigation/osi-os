package main

import (
	"bytes"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// Ledger rows without an effect key. 0.9 and Go store one for a cloud open
// without an actor in its payload and for every CLOSE, since the encoder's
// answer names no key (live-transport.js ack, osi-command-ledger
// index.js:1034-1044). 0.9 replays a terminal row by its command ID
// (index.js:325-331).

// keylessRig is an expiryRig on a gateway without scoped access, where an
// open without an actor is sent.
func keylessRig(t *testing.T) *expiryRig {
	t.Helper()
	r := newExpiryRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0") // the rig turns it on
	return r
}

func (r *expiryRig) actorless(kind string) string {
	raw := r.both(kind, r.after(5*time.Minute))
	out := strings.Replace(raw, `"actor_user_uuid":"`+grantAdmin+`",`, "", 1)
	if out == raw {
		r.t.Fatal("no actor removed")
	}
	return out
}

const ledgerNine = "SELECT json_array(result,result_detail,effect_key,applied_at,last_error) FROM applied_commands WHERE command_id='9'"

// A repeat of an accepted command queues its stored answer again, both while
// the first answer waits and after the cloud took it, and sends no frame.
func TestSyncBoundKeylessAnswerAgain(t *testing.T) {
	for _, kind := range []string{valveOpen, "VALVE_COMMAND", valveClose} {
		for _, taken := range []bool{false, true} {
			name := kind + "/waiting"
			if taken {
				name = kind + "/taken"
			}
			t.Run(name, func(t *testing.T) {
				r := keylessRig(t)
				raw := r.actorless(kind)
				r.send(raw)
				if r.radio.sent() != 1 {
					t.Fatal("first send", r.radio.sent())
				}
				r.check("SELECT result||' '||(effect_key IS NULL) FROM applied_commands WHERE command_id='9'", "APPLIED 1")
				ledger := jwrDB(t, r.b, ledgerNine)
				answer := jwrDB(t, r.b, "SELECT result_detail FROM applied_commands WHERE command_id='9'")
				for i := range 3 {
					if taken {
						r.delivered()
					}
					if i == 2 {
						// Also under a new process, after the expiry.
						r.restart()
						r.clock = func() time.Time { return r.issued.Add(time.Hour) }
					}
					before := len(*r.published)
					r.send(raw)
					if got := (*r.published)[before:]; len(got) != 1 || got[0] != "devices/"+jwrTestGateway+"/command_ack "+answer {
						t.Fatal("repeat", i, "published", got)
					}
					r.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", answer)
					r.check(ledgerNine, ledger)
				}
				if r.radio.sent() != 1 {
					t.Fatal("frames", r.radio.sent())
				}
				r.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "1")
			})
		}
	}
}

// A stored key that is present and differs still stops the delivery, the
// empty string included: 0.9 stores NULL for a missing key and never "".
func TestSyncBoundKeylessForeignKeyRefused(t *testing.T) {
	for _, key := range []string{"", " ", manualCloudKey + "x", strings.Replace(manualCloudKey, ownerEvent, boundOtherEvent, 1)} {
		for _, result := range []string{"APPLIED", "IN_PROGRESS", "UNKNOWN", "FAILED_RETRYABLE", "EXPIRED"} {
			h := newBoundRig(t)
			h.manual("9", result, "")
			if _, err := h.b.db.Exec("UPDATE applied_commands SET effect_key=? WHERE command_id='9'", key); err != nil {
				t.Fatal(err)
			}
			h.stop("owner key mismatch")
		}
	}
}

// The other bindings still hold for a row without a key.
func TestSyncBoundKeylessOtherBindings(t *testing.T) {
	for _, c := range []struct{ edit, stop string }{
		{"command_type='OPEN_FOR_DURATION'", "owner type mismatch"},
		{"device_eui='A840410000000009'", "owner device mismatch"},
		{"binding_hash='x'", "protected owner"},
	} {
		h := newBoundRig(t)
		h.manual("9", "APPLIED", "")
		h.b.historyExec(t, "UPDATE applied_commands SET effect_key=NULL,"+c.edit+" WHERE command_id='9'")
		h.stop(c.stop)
	}
}

// An unresolved row without a key stays unresolved whatever the transport
// says: never a success, never a proven refusal, and no second frame.
func TestSyncBoundKeylessUnresolved(t *testing.T) {
	for _, kind := range []string{valveOpen, "VALVE_COMMAND"} {
		for _, result := range []string{"IN_PROGRESS", "UNKNOWN"} {
			for _, phase := range []string{"ATTEMPTED", "UNKNOWN", "ACCEPTED", "enqueue_rejected"} {
				t.Run(kind+"/"+result+"/"+phase, func(t *testing.T) {
					r := newExpiryRig(t)
					raw := r.both(kind, r.after(5*time.Minute))
					switch phase {
					case "enqueue_rejected":
						r.radio.reject = "test rejected"
					case "ATTEMPTED", "UNKNOWN":
						r.radio.lost = true
					}
					r.send(raw)
					r.radio.lost, r.radio.reject = false, ""
					historyRun(t, r.b, "UPDATE applied_commands SET effect_key=NULL,result='"+result+"',result_detail=json_set(result_detail,'$.result','"+result+"') WHERE command_id='9'",
						"UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$.phase','"+phase+"') WHERE command_id='9'")
					transport := transportTables(t, r.b, true, "valve_actuation_expectations")
					var logs bytes.Buffer
					saved := log.Writer()
					log.SetOutput(&logs)
					defer log.SetOutput(saved)
					for i := range 3 {
						r.delivered()
						if i == 1 {
							r.restart()
						}
						r.send(raw)
						r.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason')||' '||json_extract(payload_json,'$.transportPhase') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL",
							"FAILED_RETRYABLE transport_pending UNKNOWN")
						r.check("SELECT result||' '||last_error||' '||(effect_key IS NULL) FROM applied_commands WHERE command_id='9'", "FAILED_RETRYABLE transport_pending 1")
					}
					if r.radio.sent() != 1 || !reflect.DeepEqual(transport, transportTables(t, r.b, true, "valve_actuation_expectations")) {
						t.Fatal("second frame or changed transport", r.radio.sent(), logs.String())
					}
				})
			}
		}
	}
}

// The same owner check serves the bound device settings.
func TestSyncBoundKeylessSetting(t *testing.T) {
	r := newSettingsRig(t)
	const id = 581
	raw := settingsItem(id, stregaIntervalKind, `"closedIntervalMinutes":10,"openIntervalMinutes":2`)
	r.deliver(raw)
	if r.radio.sent() != 1 {
		t.Fatal("first send", r.radio.sent())
	}
	historyRun(t, r.b, "UPDATE applied_commands SET effect_key=NULL WHERE command_id='581'",
		"UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='581'")
	got := r.deliver(raw)
	answer := jwrDB(t, r.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='581' AND delivered_at IS NULL")
	if r.radio.sent() != 1 || len(got) != 1 || !strings.HasSuffix(got[0], " "+answer) || jwoTestParse(t, answer).Get("result").Kind != jsvalue.String {
		t.Fatal(r.radio.sent(), got, answer)
	}
}
