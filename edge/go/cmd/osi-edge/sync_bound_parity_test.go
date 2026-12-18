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
	names := strings.Fields("mismatch open generic conflict missing keyless foreign pending timeout accepted rejected")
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
			h.stop("owner key mismatch")
			continue
		}
		h.stopReserved()
		h.now = created.Add(6 * time.Minute)
		h.stopReserved()
	}
}

func (p parityCase) compare(t *testing.T, h *boundRig) {
	t.Helper()
	// Node-RED replayDelivery checks the owner on IN_PROGRESS but replays
	// settled UNKNOWN verbatim. Go refuses an unbound pending ACK first.
	stop, js, goResult := "", "FAILED_RETRYABLE", "FAILED_RETRYABLE"
	switch p.Name {
	case "mismatch", "keyless":
		stop, js = "owner key mismatch", ""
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
	case "rejected":
		js, goResult = "REJECTED_PERMANENT", "REJECTED_PERMANENT"
	}
	before := p.Before["applied_commands"][0]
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
	if got["result"] != goResult || got["commandId"] != float64(9) {
		t.Fatal(raw)
	}
	for _, field := range []string{"eventUuid", "effectKey", "commandType", "aggregateType", "aggregateKey"} {
		if got[field] != h.pollItem.raw.Get(field).MustString() {
			t.Fatal("wrong correlation", field, raw)
		}
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "1")
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", raw)
	h.check("SELECT result FROM applied_commands WHERE command_id='9'", goResult)
	h.check("SELECT applied_at FROM applied_commands WHERE command_id='9'", before["applied_at"].(string))
	if !reflect.DeepEqual(owners, transportTables(t, h.b, false, "applied_commands", "valve_actuation_expectations", "command_ack_outbox")) {
		t.Fatal("transport changed")
	}
	if goResult == "FAILED_RETRYABLE" {
		if got["reason"] != "transport_pending" || got["transportPhase"] != "UNKNOWN" {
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
		if got["status"] != p.Answer["status"] || p.Answer["commandId"] != "9" || p.Answer["eventUuid"] != nil {
			t.Fatal("unexpected terminal identity", p.Answer)
		}
	}
	t.Logf("JS=%s Go=%s equal bodies=%t", js, goResult, reflect.DeepEqual(got, p.Answer))
}
