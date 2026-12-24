package main

import (
	"bytes"
	"errors"
	"log"
	"reflect"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// The base proof R: the seeded reservation plus the three fields 0.9's
// provenRejection requires (osi-command-ledger/index.js:258-293 at
// de8abaa0): phase, an equal failure_code and a canonical failed_at.
const proofFailedAt = "2026-01-01T12:00:01.000Z"

func proofEdit(phase string) string {
	return `UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$.phase','` + phase + `','$.failure_code','` + phase + `','$.failed_at','` + proofFailedAt + `') WHERE expectation_id='reservation'`
}

var proofR = proofEdit("enqueue_rejected")

func transportEdit(expr string) string {
	return "UPDATE valve_actuation_expectations SET transport_json=" + expr + " WHERE expectation_id='reservation'"
}

// secondExpectation adds a copy of the reservation, changed by set, before
// or after it in rowid order.
func secondExpectation(set string, first bool) []string {
	steps := []string{"CREATE TEMP TABLE proof_copy AS SELECT * FROM valve_actuation_expectations", "UPDATE proof_copy SET expectation_id='second'" + set}
	if first {
		steps = append(steps, "CREATE TEMP TABLE proof_keep AS SELECT * FROM valve_actuation_expectations", "DELETE FROM valve_actuation_expectations",
			"INSERT INTO valve_actuation_expectations SELECT * FROM proof_copy", "INSERT INTO valve_actuation_expectations SELECT * FROM proof_keep", "DROP TABLE proof_keep")
	} else {
		steps = append(steps, "INSERT INTO valve_actuation_expectations SELECT * FROM proof_copy")
	}
	return append(steps, "DROP TABLE proof_copy")
}

// reseed restores newBoundRig's owner, reservation and queue, then edits them.
func (h *boundRig) reseed(edits ...string) {
	h.t.Helper()
	historyRun(h.t, h.b, "DELETE FROM command_ack_outbox", "DELETE FROM applied_commands", "DELETE FROM valve_actuation_expectations")
	seedOwner(h.t, h.cycleRig)
	historyRun(h.t, h.b, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	historyRun(h.t, h.b, edits...)
	h.pollItem.raw = jwoTestParse(h.t, boundInput)
}

// recovered checks one recovery and its pending replay: the answer, the
// ledger row, one undelivered outbox row equal to the answer, unchanged
// evidence, and a second delivery with the same bytes.
func (h *boundRig) recovered(result, phase string) jsvalue.Value {
	h.t.Helper()
	before := transportSnapshot(h.t, h.b, false)
	ack := h.answer(result)
	status, detail := "FAILED_RETRYABLE", "STREGA transport owner is unresolved"
	if result == "REJECTED_PERMANENT" {
		status, detail = "NACKED", "STREGA enqueue failed before acceptance"
	}
	dup := ack.Get("duplicate")
	if !stationString(ack.Get("status"), status) || !stationString(ack.Get("detail"), detail) || !stationString(ack.Get("transportPhase"), phase) ||
		!stationString(ack.Get("reason"), "transport_pending") || dup.Kind != jsvalue.Boolean || dup.Bool {
		h.t.Fatalf("want %s %s, got %s", result, phase, rainJSON(ack))
	}
	h.check("SELECT result||' '||last_error FROM applied_commands WHERE command_id='9'", result+" transport_pending")
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", rainJSON(ack))
	if !reflect.DeepEqual(before, transportSnapshot(h.t, h.b, false)) {
		h.t.Fatal("changed evidence or an unrelated row")
	}
	// A bound answer still undelivered does not stop the redelivery:
	// pending() admits it and terminal() replays the stored detail.
	if again := h.answer(result); rainJSON(again) != rainJSON(ack) {
		h.t.Fatalf("replay changed: %s", rainJSON(again))
	}
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", rainJSON(ack))
	if !reflect.DeepEqual(before, transportSnapshot(h.t, h.b, false)) {
		h.t.Fatal("replay changed evidence")
	}
	return ack
}

func quietLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestSyncBoundProvenRejection(t *testing.T) {
	quietLog(t)
	h := newBoundRig(t)
	t.Run("positive", func(t *testing.T) {
		h.t = t
		for _, tc := range []struct {
			id, phase string
			edits     []string
		}{
			{"P1", "enqueue_rejected", nil},
			{"P2", "enqueue_failed_before_acceptance", []string{proofEdit("enqueue_failed_before_acceptance")}},
			{"P3", "enqueue_rejected", []string{transportEdit(`json_set(transport_json,'$.accepted',json('false'))`)}},
			{"P4", "enqueue_rejected", []string{transportEdit(`json_set(transport_json,'$.accepted',NULL,'$.queue_id',NULL,'$.accepted_at',NULL,'$.unknown_at',NULL)`)}},
			{"P5", "enqueue_rejected", []string{transportEdit(`json_remove(transport_json,'$.effect_snapshot')`)}},
			{"P6", "enqueue_rejected", []string{transportEdit(`json_set(transport_json,'$.effect_snapshot',NULL)`)}},
			{"P7", "enqueue_rejected", []string{"UPDATE applied_commands SET command_type='OPEN_FOR_DURATION' WHERE command_id='9'"}},
			{"P8", "enqueue_rejected", []string{"UPDATE valve_actuation_expectations SET device_eui=lower(device_eui)"}},
		} {
			t.Run(tc.id, func(t *testing.T) {
				h.t = t
				h.reseed(append([]string{proofR}, tc.edits...)...)
				if tc.id == "P7" {
					h.change("VALVE_COMMAND", "OPEN_FOR_DURATION")
				}
				h.recovered("REJECTED_PERMANENT", tc.phase)
			})
		}
		// P9 (stock SET_STREGA_TIMED_ACTION) and P10 (0.9-carried
		// SET_STREGA_FLUSHING) use TestSyncBoundValves's action keys.
		for _, tc := range []struct{ id, kind, setting, phase string }{
			{"P9", "SET_STREGA_TIMED_ACTION", "timed_action", "enqueue_rejected"},
			{"P10", "SET_STREGA_FLUSHING", "flushing", "enqueue_failed_before_acceptance"},
		} {
			t.Run(tc.id, func(t *testing.T) {
				h.t = t
				key := "action:" + dispatchDevice + ":" + tc.setting + ":" + ownerEvent
				h.reseed(proofEdit(tc.phase), "UPDATE valve_actuation_expectations SET effect_key='"+key+"'")
				h.row("9", tc.kind, key, "IN_PROGRESS", "")
				raw := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(boundInput, "VALVE_COMMAND", tc.kind), manualCloudKey, key), "OPEN_FOR_DURATION", "OPEN")
				h.pollItem.raw = jwoTestParse(t, raw)
				h.recovered("REJECTED_PERMANENT", tc.phase)
			})
		}
	})
	t.Run("negative", func(t *testing.T) {
		h.t = t
		set := func(path, value string) string {
			return transportEdit("json_set(transport_json,'$." + path + "'," + value + ")")
		}
		cases := []struct {
			id    string
			edits []string
		}{
			{"N1", []string{transportEdit(`json_remove(transport_json,'$.failure_code','$.failed_at')`)}},
			{"N2", []string{transportEdit(`json_remove(transport_json,'$.failure_code')`)}},
			{"N3", []string{transportEdit(`json_remove(transport_json,'$.failed_at')`)}},
			{"N4", []string{set("failed_at", "'2026-02-30T10:00:01.000Z'")}},
			{"N5", []string{set("failure_code", "'other'")}},
			{"N6", []string{set("failed_at", "'2026-01-01T12:00:01Z'")}},
			{"N7", []string{set("failed_at", "'2026-01-01T13:00:01.000+01:00'")}},
			{"N8", []string{set("failed_at", "1767268801000")}},
			{"N9", []string{set("failure_code", "'ENQUEUE_REJECTED'")}},
			{"N10", []string{proofEdit("ENQUEUE_REJECTED")}},
			{"N11", []string{proofEdit(" enqueue_rejected ")}},
			{"N12 INTENT", []string{proofEdit("INTENT")}},
			{"N12 ATTEMPTED", []string{proofEdit("ATTEMPTED")}},
			{"N12 UNKNOWN", []string{proofEdit("UNKNOWN")}},
			{"N12 ACCEPTED", []string{proofEdit("ACCEPTED")}},
			{"N13", []string{set("accepted", "json('true')")}},
			{"N14", []string{set("accepted", "1")}},
			{"N15", []string{set("accepted", "0")}},
			{"N16", []string{set("accepted", "'false'")}},
			{"N17", []string{set("queue_id", "'q'")}},
			{"N18", []string{set("queue_id", "''")}},
			{"N19", []string{set("accepted_at", "'"+proofFailedAt+"'")}},
			{"N20", []string{set("unknown_at", "'"+proofFailedAt+"'")}},
			{"N21 lower", []string{set("effect_snapshot.device_eui", "lower(json_extract(transport_json,'$.effect_snapshot.device_eui'))")}},
			{"N21 other", []string{set("effect_snapshot.device_eui", "'A840410000000002'")}},
			{"N22", []string{set("effect_snapshot", "json('{}')")}},
			{"N23", []string{set("effect_snapshot", "'x'")}},
			{"N24 NULL", []string{transportEdit("NULL")}},
			{"N24 {", []string{transportEdit("'{'")}},
			{"N24 null", []string{transportEdit("'null'")}},
			{"N24 []", []string{transportEdit("'[]'")}},
			{"N24 string", []string{transportEdit(`'"enqueue_rejected"'`)}},
			{"N25", []string{"UPDATE valve_actuation_expectations SET reconciliation_state='OBSERVED_RUNNING'"}},
			{"N26", []string{"UPDATE valve_actuation_expectations SET observed_open_at='2026-01-01T12:00:30.000Z'"}},
			{"N27", []string{"UPDATE valve_actuation_expectations SET observed_close_at='2026-01-01T12:05:00.000Z'"}},
			{"N28", []string{"UPDATE valve_actuation_expectations SET effect_key=NULL"}},
			{"N29", []string{"UPDATE valve_actuation_expectations SET effect_key='other'"}},
			{"N30", []string{"UPDATE valve_actuation_expectations SET device_eui='A840410000000002'"}},
			{"N31 after", secondExpectation("", false)},
			{"N31 before", secondExpectation("", true)},
			{"N32 after", secondExpectation(`,transport_json=json_set(json_remove(transport_json,'$.failure_code','$.failed_at'),'$.phase','ACCEPTED','$.accepted',json('true'),'$.queue_id','q','$.accepted_at','`+proofFailedAt+`')`, false)},
			{"N32 before", secondExpectation(`,transport_json=json_set(json_remove(transport_json,'$.failure_code','$.failed_at'),'$.phase','ACCEPTED','$.accepted',json('true'),'$.queue_id','q','$.accepted_at','`+proofFailedAt+`')`, true)},
			{"N33", []string{"DELETE FROM valve_actuation_expectations"}},
			// The cancel rewrite as specified (S5.1): E5 and E11 both fail.
			{"N38", []string{transportEdit(`json_remove(json_set(transport_json,'$.phase','enqueue_failed_before_acceptance','$.cancelled_before_send_at','` + proofFailedAt + `'),'$.failure_code')`),
				"UPDATE valve_actuation_expectations SET reconciliation_state='CANCELLED'"}},
			// The same rewrite with an equal failure_code isolates E5.
			{"N38 E5 only", []string{proofEdit("enqueue_failed_before_acceptance"), set("cancelled_before_send_at", "'"+proofFailedAt+"'"),
				"UPDATE valve_actuation_expectations SET reconciliation_state='CANCELLED'"}},
			{"N39", []string{set("accepted_at", "''")}},
			{"N40", []string{set("unknown_at", "0")}},
			{"N41", []string{set("failed_at", "'+275761-01-01T00:00:00.000Z'")}},
			{"N42", []string{set("failed_at", `json('"`+proofFailedAt+`\u0000"')`)}},
		}
		for _, tc := range cases {
			t.Run(tc.id, func(t *testing.T) {
				h.t = t
				h.reseed(append([]string{proofR}, tc.edits...)...)
				if tc.id == "N42" {
					v := jwoTestParse(t, jwrDB(t, h.b, "SELECT transport_json FROM valve_actuation_expectations"))
					if v.Get("failed_at").MustString() != proofFailedAt+"\x00" {
						t.Fatal("N42 fixture lost the NUL")
					}
				}
				h.recovered("FAILED_RETRYABLE", "UNKNOWN")
			})
		}
		// 0.9 recovers IN_PROGRESS only (index.js:328). An UNKNOWN owner
		// with R stays FAILED_RETRYABLE (D2).
		t.Run("N36", func(t *testing.T) {
			u := newBoundUnknown(t)
			historyRun(t, u.b, proofR)
			u.recovered("FAILED_RETRYABLE", "UNKNOWN")
		})
		t.Run("N37", func(t *testing.T) {
			// No upgrade after settlement.
			h.t = t
			h.reseed(proofR, transportEdit(`json_remove(transport_json,'$.failure_code','$.failed_at')`))
			first := h.recovered("FAILED_RETRYABLE", "UNKNOWN")
			historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:02:30.000Z' WHERE command_id='9' AND delivered_at IS NULL", proofR)
			if again := h.answer("FAILED_RETRYABLE"); rainJSON(again) != rainJSON(first) {
				t.Fatal("settled row re-evaluated", rainJSON(again))
			}
			h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", rainJSON(first))
		})
	})
	t.Run("N34", func(t *testing.T) {
		// diagnose() notes the missing table; E1's table arm answers.
		m := newBoundRig(t)
		historyRun(t, m.b, proofR, "DROP TABLE valve_actuation_expectations")
		ack := m.answer("FAILED_RETRYABLE")
		if !stationString(ack.Get("transportPhase"), "UNKNOWN") || !stationString(ack.Get("detail"), "STREGA transport owner is unresolved") {
			t.Fatal(rainJSON(ack))
		}
		if again := m.answer("FAILED_RETRYABLE"); rainJSON(again) != rainJSON(ack) {
			t.Fatal("replay changed", rainJSON(again))
		}
	})
	t.Run("N35", func(t *testing.T) {
		// D5: a missing column aborts in diagnose(), before the predicate.
		m := newBoundRig(t)
		historyRun(t, m.b, proofR, "ALTER TABLE valve_actuation_expectations DROP COLUMN cancel_reason")
		m.stop("no such column")
	})
	// F1 writes nothing. F2 rolls back the owner UPDATE, which
	// total_changes() still counts, so it is checked as
	// TestSyncBoundRollback checks it: no answer, unchanged tables.
	t.Run("F1", func(t *testing.T) {
		h.t = t
		h.reseed(proofR, "CREATE TEMP TRIGGER bound_fault BEFORE UPDATE ON applied_commands BEGIN SELECT RAISE(IGNORE); END")
		defer historyRun(t, h.b, "DROP TRIGGER bound_fault")
		h.stop("owner write count")
	})
	t.Run("F2", func(t *testing.T) {
		h.t = t
		h.reseed(proofR, "CREATE TEMP TRIGGER bound_fault BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(IGNORE); END")
		defer historyRun(t, h.b, "DROP TRIGGER bound_fault")
		before := transportSnapshot(t, h.b, true)
		if ack, err := h.run(); err == nil || !strings.Contains(err.Error(), "queue postcondition") || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
			t.Fatal("F2", err, rainJSON(ack))
		}
		h.check("SELECT result FROM applied_commands WHERE command_id='9'", "IN_PROGRESS")
	})
	t.Run("F4", func(t *testing.T) {
		h.t = t
		// Without the key nothing proves the refusal: it stays unresolved.
		h.reseed(proofR, "UPDATE applied_commands SET effect_key=NULL")
		h.recovered("FAILED_RETRYABLE", "UNKNOWN")
	})
	for _, key := range []string{"''", "NULL"} {
		t.Run("F4 record key "+key, func(t *testing.T) {
			h.t = t
			// Neither an empty key nor a second missing one matches it.
			h.reseed(proofR, "UPDATE applied_commands SET effect_key=NULL", "UPDATE valve_actuation_expectations SET effect_key="+key)
			h.recovered("FAILED_RETRYABLE", "UNKNOWN")
			h.check("SELECT effect_key IS NULL FROM applied_commands WHERE command_id='9'", "1")
		})
	}
	t.Run("F5", func(t *testing.T) {
		h.t = t
		h.reseed(proofR, "UPDATE applied_commands SET binding_hash='x'")
		h.stop("protected owner")
	})
	t.Run("F3", func(t *testing.T) {
		// The foreign answer stops before any evidence read. h.stop
		// would read the poisoned view, so call run() directly.
		h.t = t
		h.reseed(proofR)
		h.queueAck("9", jwrDB(t, h.b, "SELECT result_detail FROM applied_commands"), 1)
		before := transportSnapshot(t, h.b, true)
		n := jwrDB(t, h.b, "SELECT total_changes()")
		historyRun(t, h.b, `CREATE TEMP VIEW valve_actuation_expectations AS SELECT abs(-9223372036854775808) AS device_eui,abs(-9223372036854775808) AS effect_key,
 abs(-9223372036854775808) AS observed_open_at,abs(-9223372036854775808) AS observed_close_at,abs(-9223372036854775808) AS reconciliation_state,
 abs(-9223372036854775808) AS transport_json,command_id FROM main.valve_actuation_expectations`)
		var x any
		if err := h.b.db.QueryRow("SELECT transport_json FROM valve_actuation_expectations").Scan(&x); err == nil || !strings.Contains(err.Error(), "integer overflow") {
			t.Fatal("view not poisoned", err)
		}
		ack, err := h.run()
		historyRun(t, h.b, "DROP VIEW temp.valve_actuation_expectations")
		if err == nil || !strings.Contains(err.Error(), "foreign pending answer") || strings.Contains(err.Error(), "integer overflow") || ack.Kind != jsvalue.Null {
			t.Fatal(err, rainJSON(ack))
		}
		if !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
			t.Fatal("foreign stop changed state")
		}
		h.check("SELECT total_changes()", n)
	})
	t.Run("X1", func(t *testing.T) {
		// D3: the cross-ID delivery first stops; after the exact
		// delivery recovers, it replays the rejection as a duplicate.
		h.t = t
		h.reseed(proofR)
		cross := strings.Replace(boundInput, `"commandId":9`, `"commandId":10`, 1)
		h.pollItem.raw = jwoTestParse(t, cross)
		h.stop("result not replayable")
		h.check("SELECT count(*) FROM applied_commands WHERE command_id='10'", "0")
		h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='10'", "0")
		h.pollItem.raw = jwoTestParse(t, boundInput)
		exact := h.answer("REJECTED_PERMANENT")
		nine := transportTables(t, h.b, true, "applied_commands", "valve_actuation_expectations")
		h.pollItem.raw = jwoTestParse(t, cross)
		ack, err := h.run()
		if err != nil || !stationString(ack.Get("result"), "REJECTED_PERMANENT") || !ack.Get("duplicate").Bool || ack.Get("commandId").Num != 10 {
			t.Fatal(err, rainJSON(ack))
		}
		h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='10' AND delivered_at IS NULL", rainJSON(ack))
		h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", rainJSON(exact))
		h.check("SELECT count(*) FROM applied_commands WHERE command_id='10'", "0")
		if !reflect.DeepEqual(nine, transportTables(t, h.b, true, "applied_commands", "valve_actuation_expectations")) {
			t.Fatal("cross replay changed the owner or evidence")
		}
	})
	t.Run("C1", func(t *testing.T) {
		// D7, R5: the first delivery rejects; the landed link
		// chronology fence then stops the replay, where 0.9 replays.
		c := newBoundRig(t)
		historyRun(t, c.b, proofR)
		ownerAccount(t, c.cycleRig, "42", "2026-01-01T12:01:00Z")
		c.pollItem.peer = c.poll(cycleAnswer(200, "["+boundInput+"]")).peer
		if ack := c.answer("REJECTED_PERMANENT"); !stationString(ack.Get("transportPhase"), "enqueue_rejected") {
			t.Fatal(rainJSON(ack))
		}
		c.stop("terminal chronology")
	})
}

// Direct subtests of the predicate (S5.2). Each runs inside a transaction
// that is rolled back.
func TestSyncBoundProvenRejectionUnit(t *testing.T) {
	quietLog(t)
	h := newBoundRig(t)
	rollback := errors.New("rollback")
	prove := func(t *testing.T, device string) (string, error) {
		t.Helper()
		c := boundDelivery{boundPoll: h.pollItem, now: h.now}
		if err := c.admit(); err != nil {
			t.Fatal(err)
		}
		var phase string
		var perr error
		err := h.b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
			var o boundOwner
			if err := o.scan(tx.QueryRowContext(t.Context(), boundColumns+"command_id=?", c.id)); err != nil {
				return err
			}
			if device != "" {
				o.device = device
			}
			phase, perr = c.provenRejection(t.Context(), tx, o)
			return rollback
		})
		if !errors.Is(err, rollback) {
			t.Fatal(err)
		}
		return phase, perr
	}
	const cols = "device_eui,effect_key,observed_open_at,observed_close_at,reconciliation_state"
	const poison = "abs(-9223372036854775808)"
	for _, tc := range []struct {
		id, device, want, fault string
		edits                   []string
	}{
		{id: "R", want: "enqueue_rejected"},
		{id: "U1", edits: []string{"CREATE TEMP VIEW valve_actuation_expectations AS SELECT " + cols + ",command_id FROM main.valve_actuation_expectations"}},
		{id: "U2", fault: "integer overflow", edits: []string{"CREATE TEMP VIEW valve_actuation_expectations AS SELECT " + cols + ",transport_json,command_id FROM main.valve_actuation_expectations UNION ALL SELECT " + cols + "," + poison + ",command_id FROM main.valve_actuation_expectations"}},
		{id: "U3", edits: []string{"CREATE TEMP VIEW valve_actuation_expectations AS SELECT " + cols + ",transport_json,command_id FROM main.valve_actuation_expectations UNION ALL SELECT " + cols + ",transport_json,command_id FROM main.valve_actuation_expectations UNION ALL SELECT " + cols + "," + poison + ",command_id FROM main.valve_actuation_expectations"}},
		{id: "U4", device: "FF00000000000001", want: "enqueue_rejected", edits: []string{"UPDATE valve_actuation_expectations SET device_eui='ﬀ00000000000001',transport_json=json_set(transport_json,'$.effect_snapshot.device_eui','FF00000000000001')"}},
		{id: "U5", edits: []string{"UPDATE valve_actuation_expectations SET effect_key=CAST(effect_key AS BLOB)"}},
		{id: "U6", edits: []string{"UPDATE valve_actuation_expectations SET reconciliation_state=CAST('PENDING_OBSERVATION' AS BLOB)"}},
		{id: "U7", want: "enqueue_rejected", edits: []string{"UPDATE valve_actuation_expectations SET transport_json=CAST(transport_json AS BLOB),device_eui=CAST(device_eui AS BLOB)"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			h.t = t
			h.reseed(append([]string{proofR}, tc.edits...)...)
			defer historyRun(t, h.b, "DROP VIEW IF EXISTS temp.valve_actuation_expectations")
			if tc.id == "U5" || tc.id == "U6" || tc.id == "U7" {
				h.check("SELECT typeof(effect_key)||typeof(reconciliation_state)||typeof(transport_json)||typeof(device_eui) FROM valve_actuation_expectations",
					map[string]string{"U5": "blobtexttexttext", "U6": "textblobtexttext", "U7": "texttextblobblob"}[tc.id])
			}
			got, err := prove(t, tc.device)
			if tc.fault != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fault) || got != "" {
					t.Fatal(tc.id, got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatal(tc.id, got, err)
			}
		})
	}
}
