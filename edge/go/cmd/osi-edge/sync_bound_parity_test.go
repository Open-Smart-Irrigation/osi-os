package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Only these three tables cross between the two disposable rigs. In particular,
// the link and poll come from the existing Go rig, never from a live gateway.
type parityCase struct {
	Name    string
	Command json.RawMessage
	Before  map[string][]map[string]any
	Answer  map[string]any
	Ledger  map[string]any
	// The JS answer exactly as queued, and the ledger row count after it.
	Wire       *string
	LedgerRows int
}

func (p parityCase) load(t *testing.T, h *boundRig) {
	t.Helper()
	for _, table := range []string{"command_ack_outbox", "valve_actuation_expectations", "applied_commands"} {
		rows, ok := p.Before[table]
		if !ok {
			t.Fatal("missing snapshot", table)
		}
		h.b.historyExec(t, "DELETE FROM "+table)
		for _, row := range rows {
			var columns, marks []string
			var args []any
			for col, v := range row {
				columns = append(columns, `"`+strings.ReplaceAll(col, `"`, `""`)+`"`)
				marks = append(marks, "?")
				args = append(args, v)
			}
			if _, err := h.b.db.Exec("INSERT INTO "+table+"("+strings.Join(columns, ",")+") VALUES("+strings.Join(marks, ",")+")", args...); err != nil {
				t.Fatal(table, err)
			}
		}
	}
}

func TestSyncBoundWriterParity(t *testing.T) {
	// Qualification stages the pinned reference alongside tree/. For a normal
	// checkout, compare with the repository's own safety harness.
	root := "../../../../../reference"
	if _, err := os.Stat(root); os.IsNotExist(err) {
		root = "../../../.."
	} else if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/node", "testdata/bound-parity.cjs", root)
	cmd.Env = []string{"TZ=UTC", "LANG=C.UTF-8"}
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("writer: %v %s", err, diagnostics.String())
	}
	var cases []parityCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	names := strings.Fields("mismatch open generic conflict missing keyless foreign pending timeout accepted rejected cross " +
		"crash-rejected crash-rejected-unproven crash-rejected-twice crash-rejected-go " +
		"crash-rejected-go-no-ms crash-rejected-go-snapshot-case crash-rejected-go-no-code crash-rejected-go-queue")
	if len(cases) < 2 {
		t.Fatal("missing unscoped captures", len(cases))
	}
	unscoped := cases[len(cases)-2:]
	cases = cases[:len(cases)-2]
	if len(cases) != len(names) {
		t.Fatal("incomplete writer corpus", len(cases))
	}
	var h *boundRig
	for i, p := range cases {
		if p.Name != names[i] {
			t.Fatal("unexpected case", i, p.Name)
		}
		t.Log("writer case", p.Name)
		// Redeliver the correct issuance immediately after the refused one on
		// the same peer, connection and unmodified queue.
		if p.Name == "open" {
			if !reflect.DeepEqual(cases[0].Before, p.Before) {
				t.Fatal("different reservations")
			}
		} else {
			h = newBoundRig(t)
			p.load(t, h)
		}
		h.pollItem.raw = jwoTestParse(t, string(p.Command))
		created, err := time.Parse(time.RFC3339Nano, h.pollItem.raw.Get("createdAt").MustString())
		if err != nil {
			t.Fatal(err)
		}
		h.now = created.Add(time.Minute)
		p.compare(t, h)
	}

	// Two snapshots from the same unscoped open, before and after acceptance.
	for i, name := range []string{"unscoped-attempt", "unscoped-success"} {
		p := unscoped[i]
		if p.Name != name {
			t.Fatal("unexpected capture", p.Name)
		}
		t.Log("unscoped capture", name)
		h := newBoundRig(t)
		p.load(t, h)
		h.pollItem.raw = jwoTestParse(t, string(p.Command))
		created, err := time.Parse(time.RFC3339Nano, h.pollItem.raw.Get("createdAt").MustString())
		if err != nil {
			t.Fatal(err)
		}
		h.now = created.Add(time.Minute)
		if name == "unscoped-success" {
			// The accepted row holds no key. Its answer goes out again as
			// stored, and nothing is sent.
			before := transportTables(t, h.b, true, "applied_commands", "valve_actuation_expectations")
			ack, err := h.run()
			if err != nil || !stationString(ack.Get("result"), "APPLIED") || rainJSON(ack) != p.Before["applied_commands"][0]["result_detail"] {
				t.Fatal(rainJSON(ack), err)
			}
			if !reflect.DeepEqual(before, transportTables(t, h.b, true, "applied_commands", "valve_actuation_expectations")) {
				t.Fatal("replay changed the owner")
			}
			continue
		}
		for _, age := range []time.Duration{time.Minute, 6 * time.Minute} {
			h.now = created.Add(age)
			if ack, err := h.run(); err != nil || !stationString(ack.Get("result"), "FAILED_RETRYABLE") || !stationString(ack.Get("transportPhase"), "UNKNOWN") {
				t.Fatal(age, rainJSON(ack), err)
			}
		}
	}
}

func (p parityCase) compare(t *testing.T, h *boundRig) {
	t.Helper()
	if p.Name == "cross" {
		p.compareCross(t, h)
		return
	}
	// Node-RED replayDelivery checks the owner on IN_PROGRESS but replays
	// settled UNKNOWN verbatim. Go refuses an unbound pending ACK first.
	stop, js, goResult := "", "FAILED_RETRYABLE", "FAILED_RETRYABLE"
	switch p.Name {
	case "mismatch":
		stop, js = "owner key mismatch", ""
	case "keyless":
		// 0.9 refuses an unresolved owner without a key and answers nothing
		// (index.js:218-256). Go sends nothing either and says so.
		js = ""
	case "foreign":
		stop, js = "foreign pending answer", ""
	case "conflict":
		stop = "identity alias conflict"
	case "pending":
		stop, js = "foreign pending answer", "UNKNOWN"
	case "timeout":
		js = "UNKNOWN"
	case "accepted":
		js, goResult = "APPLIED", "APPLIED"
	case "rejected", "crash-rejected", "crash-rejected-go":
		js, goResult = "REJECTED_PERMANENT", "REJECTED_PERMANENT"
	}
	before := p.Before["applied_commands"][0]
	// Only an unresolved owner is recovered; a settled one is replayed.
	recovered := before["result"] == "IN_PROGRESS" || before["result"] == "UNKNOWN"
	if js == "" {
		if p.Answer != nil || !reflect.DeepEqual(before, p.Ledger) {
			t.Fatal("JS refusal changed state")
		}
	} else if p.Answer["result"] != js || p.Ledger["result"] != js {
		t.Fatal("JS answer or ledger", p.Answer, p.Ledger["result"])
	}
	if js == "UNKNOWN" && !reflect.DeepEqual(before, p.Ledger) {
		t.Fatal("JS changed UNKNOWN")
	}
	if stop != "" {
		var messages bytes.Buffer
		saved := log.Writer()
		log.SetOutput(&messages)
		defer log.SetOutput(saved)
		h.stop(stop)
		if !strings.Contains(messages.String(), "stopped: "+stop) {
			t.Fatal("missing local reason", messages.String())
		}
		t.Logf("JS=%s Go=stop (%s)", js, stop)
		return
	}
	owners := transportTables(t, h.b, false, "applied_commands", "valve_actuation_expectations", "command_ack_outbox")
	ack, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	raw := rainJSON(ack)
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got["result"] != goResult {
		t.Fatal(raw)
	}
	// An unresolved owner is answered with the delivery's correlation; a
	// complete terminal answer is replayed exactly as stored
	// (osi-command-ledger/index.js:186-190).
	if recovered {
		if got["commandId"] != float64(9) {
			t.Fatal(raw)
		}
		for _, field := range []string{"eventUuid", "effectKey", "commandType", "aggregateType", "aggregateKey"} {
			if got[field] != h.pollItem.raw.Get(field).MustString() {
				t.Fatal("wrong correlation", field, raw)
			}
		}
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "1")
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", raw)
	h.check("SELECT result FROM applied_commands WHERE command_id='9'", goResult)
	h.check("SELECT applied_at FROM applied_commands WHERE command_id='9'", before["applied_at"].(string))
	if !reflect.DeepEqual(owners, transportTables(t, h.b, false, "applied_commands", "valve_actuation_expectations", "command_ack_outbox")) {
		t.Fatal("transport changed")
	}
	if recovered {
		// A proven rejection carries the stored phase
		// (osi-command-ledger/index.js:295-323); anything else is unresolved.
		phase, status, detail := any("UNKNOWN"), "FAILED_RETRYABLE", "STREGA transport owner is unresolved"
		if goResult == "REJECTED_PERMANENT" {
			var stored map[string]any
			if json.Unmarshal([]byte(p.Before["valve_actuation_expectations"][0]["transport_json"].(string)), &stored) != nil {
				t.Fatal("stored transport")
			}
			phase, status, detail = stored["phase"], "NACKED", "STREGA enqueue failed before acceptance"
		}
		if got["reason"] != "transport_pending" || got["transportPhase"] != phase || got["status"] != status || got["detail"] != detail {
			t.Fatal(raw)
		}
		h.check("SELECT result_detail FROM applied_commands WHERE last_error='transport_pending'", raw)
		if js == goResult {
			var detail map[string]any
			if json.Unmarshal([]byte(p.Ledger["result_detail"].(string)), &detail) != nil || !reflect.DeepEqual(got, detail) || !reflect.DeepEqual(got, p.Answer) || p.Ledger["last_error"] != "transport_pending" {
				t.Fatal("different uncertain answers", raw, p.Answer)
			}
		}
	} else {
		h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", before["result_detail"].(string))
		if !reflect.DeepEqual(before, p.Ledger) {
			t.Fatal("JS rewrote terminal owner")
		}
		if raw != before["result_detail"].(string) || !reflect.DeepEqual(got, p.Answer) || p.Answer["commandId"] != "9" {
			t.Fatal("different terminal answers", raw, p.Answer)
		}
	}
	t.Logf("JS=%s Go=%s equal bodies=%t", js, goResult, reflect.DeepEqual(got, p.Answer))
}

// compareCross pins the second delivery ID of an accepted issuance to the
// bytes 0.9 queued for it: replayAck(row, 10, false) keeps the stored facts,
// including the stored string commandId's position, and overlays the poll's
// numeric commandId, commandType, effectKey, appliedAt, status, result and
// duplicate:true. Neither side adds a ledger row or sends a frame.
func (p parityCase) compareCross(t *testing.T, h *boundRig) {
	t.Helper()
	before := p.Before["applied_commands"][0]
	if p.Wire == nil || p.LedgerRows != 1 || !reflect.DeepEqual(before, p.Ledger) || p.Answer["commandId"] != float64(10) {
		t.Fatal("JS cross replay", p.Wire, p.LedgerRows, p.Answer)
	}
	var stored map[string]any
	if json.Unmarshal([]byte(before["result_detail"].(string)), &stored) != nil || stored["commandId"] != "9" {
		t.Fatal("JS owner detail", before["result_detail"])
	}
	owners := transportTables(t, h.b, false, "applied_commands", "valve_actuation_expectations")
	ack, err := h.run()
	if err != nil {
		t.Fatal(err)
	}
	raw := rainJSON(ack)
	if raw != *p.Wire {
		t.Fatalf("cross replay bytes differ\nGo=%s\nJS=%s", raw, *p.Wire)
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "1")
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='10' AND delivered_at IS NULL", raw)
	h.check("SELECT count(*) FROM applied_commands WHERE command_id='10'", "0")
	if !reflect.DeepEqual(owners, transportTables(t, h.b, false, "applied_commands", "valve_actuation_expectations")) {
		t.Fatal("transport changed")
	}
	t.Logf("JS=APPLIED Go=APPLIED cross bytes equal=%t %s", raw == *p.Wire, raw)
}
