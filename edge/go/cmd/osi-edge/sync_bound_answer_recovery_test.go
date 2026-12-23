package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Redelivery of a cloud valve command whose process ended between its
// reservation and its answer, for the commands that reserve no ledger owner:
// an open without an actor on a gateway without scoped access, and every CLOSE.

const recoveredOwner = "SELECT result||' '||command_type||' '||device_eui||' '||effect_key||' '||originator||' '||last_error FROM applied_commands WHERE command_id='9'"

func recoveryClose(input string) string {
	return strings.Replace(input, `"commandType":"VALVE_COMMAND"`, `"commandType":"CLOSE"`, 1)
}

func recoveryActorless(input string) string {
	return strings.Replace(input, `"actorUserUuid":"`+grantAdmin+`",`, "", 1)
}

type recoveryCommand struct {
	name, input, kind, scoped string
	frame                     []byte
}

func recoveryCommands() []recoveryCommand {
	return []recoveryCommand{
		{"open without an actor", recoveryActorless(boundInput), "VALVE_COMMAND", "0", []byte{2, 0x41, 5}},
		{"CLOSE with an actor", recoveryClose(actorInput), "CLOSE", "1", []byte{1, 0x30}},
		{"CLOSE without an actor", recoveryClose(recoveryActorless(boundInput)), "CLOSE", "0", []byte{1, 0x30}},
	}
}

// crash runs the real dispatcher up to a crash point and restarts. It returns
// the topic publisher of the new process.
func (c recoveryCommand) crash(t *testing.T, lost bool, reject string, crash ...string) (*boundRig, *loopbackRadio, *[]string) {
	t.Helper()
	respawnLog(t)
	newClockRig(t)
	h, radio, published := freshValveRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", c.scoped)
	historyRun(t, h.b, append(crash, respawnNoAnswer)...)
	radio.lost, radio.reject = lost, reject
	h.dispatchFresh(c.input)
	if len(*published) != 0 {
		t.Fatal("the crashed process answered", *published)
	}
	h.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id='9'", "1")
	h.check("SELECT count(*) FROM applied_commands WHERE command_id='9'", "0")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9'", "0")
	radio.lost, radio.reject = false, ""
	return h, radio, restartBackend(h.cycleRig)
}

// Whatever the crash point, the redelivery is answered and nothing is sent. A
// second redelivery gets the same bytes while the first answer is still queued,
// after another restart, and after the answer was delivered.
func TestSyncBoundInterruptedValveAnswered(t *testing.T) {
	for _, c := range recoveryCommands() {
		for _, tc := range []struct {
			name  string
			crash []string
			lost  bool
			sent  int
			phase string
		}{
			{"reserved", []string{respawnNoClaim}, false, 0, "none"},
			{"attempted", []string{respawnNoReply}, true, 1, "ATTEMPTED"},
			{"reply lost", nil, true, 1, "UNKNOWN"},
			{"accepted", nil, false, 1, "ACCEPTED"},
		} {
			t.Run(c.name+"/"+tc.name, func(t *testing.T) {
				h, radio, published := c.crash(t, tc.lost, "", tc.crash...)
				if radio.sent() != tc.sent || tc.sent == 1 && !bytes.Equal(radio.frames[0], c.frame) {
					t.Fatalf("crashed process sent %x", radio.frames)
				}
				h.check(syncExpectation+" WHERE command_id='9'", tc.phase)
				reservation := fmt.Sprint(transportTables(t, h.b, true, "valve_actuation_expectations"))
				at := jwrDB(t, h.b, "SELECT created_at FROM valve_actuation_expectations WHERE command_id='9'")
				event := jwoTestParse(t, c.input)
				want := `{"status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"` + at + `","appliedSyncVersion":null,"duplicate":false,` +
					`"reason":"transport_pending","detail":"STREGA transport owner is unresolved","transportPhase":"UNKNOWN","commandId":9,"eventUuid":"` + ownerEvent +
					`","commandType":"` + c.kind + `","effectKey":"` + manualCloudKey + `","aggregateType":` + rainJSON(event.Get("aggregateType")) +
					`,"aggregateKey":` + rainJSON(event.Get("aggregateKey")) + `}`
				redeliver := func(step string) {
					t.Helper()
					*published = nil
					h.dispatchFresh(c.input)
					if radio.sent() != tc.sent {
						t.Fatalf("%s: sent again: %x", step, radio.frames)
					}
					h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", want)
					h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", want)
					h.check(recoveredOwner, "FAILED_RETRYABLE "+c.kind+" "+dispatchDevice+" "+manualCloudKey+" edge transport_pending")
					if len(*published) != 1 || (*published)[0] != "devices/"+jwrTestGateway+"/command_ack "+want {
						t.Fatalf("%s: published %q", step, *published)
					}
				}
				redeliver("first")
				redeliver("second, first answer still queued")
				published = restartBackend(h.cycleRig)
				redeliver("after another restart")
				historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='9'")
				redeliver("after the answer was delivered")
				if got := fmt.Sprint(transportTables(t, h.b, true, "valve_actuation_expectations")); got != reservation {
					t.Fatal("the reservation changed", got)
				}

				// The same intent under another delivery ID is not a new command.
				h.dispatchFresh(strings.Replace(c.input, `"commandId":9`, `"commandId":10`, 1))
				if radio.sent() != tc.sent {
					t.Fatalf("reissued delivery sent %x", radio.frames)
				}
				if c.kind != "CLOSE" {
					return
				}
				// A new CLOSE is.
				h.dispatchFresh(strings.ReplaceAll(strings.Replace(c.input, `"commandId":9`, `"commandId":11`, 1), ownerEvent, boundOtherEvent))
				if radio.sent() != tc.sent+1 || !bytes.Equal(radio.frames[tc.sent], []byte{1, 0x30}) {
					t.Fatalf("new CLOSE: frames %x", radio.frames)
				}
			})
		}
	}
}

// Only a transport that proves a refusal before acceptance turns the answer
// into REJECTED_PERMANENT, by the rule for a stored owner.
func TestSyncBoundInterruptedValveRejected(t *testing.T) {
	const failed = "enqueue_failed_before_acceptance"
	for _, c := range recoveryCommands() {
		for _, tc := range []struct{ name, edit, result, phase, detail string }{
			{"rejected", "", "REJECTED_PERMANENT", "enqueue_rejected", "STREGA enqueue failed before acceptance"},
			{"failed before acceptance", "transport_json=json_set(transport_json,'$.phase','" + failed + "','$.failure_code','" + failed + "')",
				"REJECTED_PERMANENT", failed, "STREGA enqueue failed before acceptance"},
			{"queue ID beside the rejection", "transport_json=json_set(transport_json,'$.queue_id','x')", "FAILED_RETRYABLE", "UNKNOWN", "STREGA transport owner is unresolved"},
			{"no failure code", "transport_json=json_remove(transport_json,'$.failure_code')", "FAILED_RETRYABLE", "UNKNOWN", "STREGA transport owner is unresolved"},
			{"valve seen open", "observed_open_at='2026-01-01T12:01:00.000Z'", "FAILED_RETRYABLE", "UNKNOWN", "STREGA transport owner is unresolved"},
		} {
			t.Run(c.name+"/"+tc.name, func(t *testing.T) {
				h, radio, published := c.crash(t, false, "synthetic refusal")
				h.check(syncExpectation+" WHERE command_id='9'", "enqueue_rejected")
				if tc.edit != "" {
					h.b.historyExec(t, "UPDATE valve_actuation_expectations SET "+tc.edit+" WHERE command_id='9'")
				}
				var first string
				for range 2 {
					h.dispatchFresh(c.input)
					h.check(`SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason')||' '||json_extract(payload_json,'$.transportPhase')||' '||json_extract(payload_json,'$.detail')
 FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL`, tc.result+" transport_pending "+tc.phase+" "+tc.detail)
					body := (*published)[len(*published)-1]
					if first == "" {
						first = body
					}
					if body != first {
						t.Fatalf("answers differ: %s and %s", first, body)
					}
				}
				if radio.sent() != 1 {
					t.Fatalf("sent again: %x", radio.frames)
				}
			})
		}
	}
}

// Anything short of one matching reservation stops: no answer, no owner row, no
// frame.
func TestSyncBoundInterruptedValveMismatchStops(t *testing.T) {
	set := func(edit string) string {
		return "UPDATE valve_actuation_expectations SET " + edit + " WHERE command_id='9'"
	}
	transport := func(edit string) string { return set("transport_json=" + edit) }
	for _, c := range recoveryCommands() {
		for name, edit := range map[string]string{
			"other effect key":        set("effect_key='irrigation:manual:other'"),
			"effect key as a BLOB":    set("effect_key=CAST(effect_key AS BLOB)"),
			"reserved before linking": set("created_at='2025-01-01T00:00:00.000Z'"),
			"unreadable time":         set("created_at='then'"),
			"second row": `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,effect_key,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,transport_json)
 SELECT 'second',device_eui,command_id,effect_key,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,transport_json FROM valve_actuation_expectations WHERE command_id='9'`,
			"no transport":              transport("NULL"),
			"broken transport":          transport("'{'"),
			"transport is not a record": transport("'[]'"),
			"empty transport":           transport("'{}'"),
			"unknown phase":             transport("json_set(transport_json,'$.phase','SETTLED')"),
			"phase is not text":         transport("json_set(transport_json,'$.phase',1)"),
			"snapshot of other device":  transport("json_set(transport_json,'$.effect_snapshot.device_eui','" + respawnProbe + "')"),
		} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				h, radio, published := c.crash(t, true, "", respawnNoReply)
				h.b.historyExec(t, edit)
				h.pollItem.raw = jwoTestParse(t, c.input)
				h.stop(string(boundOwnerless))
				h.dispatchFresh(c.input)
				if radio.sent() != 1 || len(*published) != 0 {
					t.Fatalf("frames %x, published %q", radio.frames, *published)
				}
			})
		}
	}
}

// A reservation of another device under the same command ID is none of this
// command's: the delivery is fresh and is sent once, also when its own
// reservation is then found beside the old row.
func TestSyncBoundInterruptedValveOtherDevice(t *testing.T) {
	for _, c := range recoveryCommands() {
		t.Run(c.name, func(t *testing.T) {
			h, radio, published := c.crash(t, true, "", respawnNoReply)
			// An open's reservation uses the command ID as its primary key, so
			// the old row needs its own to leave room for the new one.
			h.b.historyExec(t, "UPDATE valve_actuation_expectations SET device_eui='"+respawnProbe+"', expectation_id='old' WHERE command_id='9'")
			old := jwrDB(t, h.b, "SELECT transport_json FROM valve_actuation_expectations WHERE expectation_id='old'")
			historyRun(t, h.b, respawnNoReply, respawnNoAnswer)
			radio.lost = true
			h.dispatchFresh(c.input)
			if radio.sent() != 2 || !bytes.Equal(radio.frames[1], c.frame) || len(*published) != 0 {
				t.Fatalf("fresh command: frames %x, published %q", radio.frames, *published)
			}
			published = restartBackend(h.cycleRig)
			h.dispatchFresh(c.input)
			h.check(ackNine, "FAILED_RETRYABLE transport_pending")
			h.check(recoveredOwner, "FAILED_RETRYABLE "+c.kind+" "+dispatchDevice+" "+manualCloudKey+" edge transport_pending")
			h.check("SELECT transport_json FROM valve_actuation_expectations WHERE expectation_id='old'", old)
			if radio.sent() != 2 || len(*published) != 1 {
				t.Fatalf("redelivery: frames %x, published %q", radio.frames, *published)
			}
		})
	}
}

// A reservation without an effect key is matched by its command ID and device.
func TestSyncBoundInterruptedValveKeylessReservation(t *testing.T) {
	for _, c := range recoveryCommands() {
		for _, key := range []string{"NULL", "''"} {
			h, radio, _ := c.crash(t, true, "", respawnNoReply)
			h.b.historyExec(t, "UPDATE valve_actuation_expectations SET effect_key="+key+" WHERE command_id='9'")
			h.dispatchFresh(c.input)
			h.check(recoveredOwner, "FAILED_RETRYABLE "+c.kind+" "+dispatchDevice+" "+manualCloudKey+" edge transport_pending")
			if radio.sent() != 1 {
				t.Fatalf("%s: frames %x", c.name, radio.frames)
			}
		}
	}
}

// The owner row and the queued answer are one transaction: when the answer
// cannot be queued, no owner row stays behind, and the next delivery recovers.
func TestSyncBoundInterruptedValveRollsBack(t *testing.T) {
	c := recoveryCommands()[1]
	h, radio, published := c.crash(t, true, "", respawnNoReply)
	h.b.historyExec(t, respawnNoAnswer)
	h.pollItem.raw = jwoTestParse(t, c.input)
	before := fmt.Sprint(transportSnapshot(t, h.b, true))
	if ack, err := h.run(); err == nil || ack.Kind != jsvalue.Null || fmt.Sprint(transportSnapshot(t, h.b, true)) != before {
		t.Fatal("half a recovery", err, rainJSON(ack))
	}
	h.b.historyExec(t, "DROP TRIGGER respawn_answer")
	h.dispatchFresh(c.input)
	h.check(ackNine, "FAILED_RETRYABLE transport_pending")
	if radio.sent() != 1 || len(*published) != 1 {
		t.Fatalf("frames %x, published %q", radio.frames, *published)
	}
}
