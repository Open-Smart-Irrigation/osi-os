package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// Capture the request before any response. The stub has no server verdict.
func captureBoundWire(t *testing.T, h *boundRig) jsvalue.Value {
	t.Helper()
	// Correlation is checked by checkBoundWire, not here: a stored answer
	// is replayed as stored.
	if ack, err := h.run(); err != nil || !stationString(ack.Get("result"), "FAILED_RETRYABLE") {
		t.Fatal(rainJSON(ack), err)
	}
	queued := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	const companion = `{"commandId":10,"result":"APPLIED"}`
	h.queueAck("10", companion, 0)

	var body []byte
	calls := 0
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		defer req.Body.Close()
		if req.Method != "POST" || req.URL.String() != cfServer+"/api/v1/sync/gateways/"+jwrTestGateway+"/command-acks" || req.Header.Get("X-OSI-Sync-Protocol") != "2" {
			t.Fatal("wrong command ACK request")
		}
		var err error
		body, err = io.ReadAll(req.Body)
		return cycleReply(503, "{}"), err
	}))
	if calls != 1 {
		t.Fatalf("got %d requests", calls)
	}
	// Keep each entry's original bytes. Parsing and re-encoding could hide a change.
	var batch map[string][]json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		t.Fatal(err)
	}
	entries := batch["acks"]
	if len(entries) != 2 {
		t.Fatalf("expected two ACKs, got %s", body)
	}
	first, second := string(entries[0]), string(entries[1])
	if first == companion {
		first, second = second, first
	}
	if first != queued || second != companion {
		t.Fatalf("batch differs from queue: %s, want %s and %s", body, queued, companion)
	}
	return jwoTestParse(t, first)
}

// CommandAckController.java at osi-server 229799d3, lines 352-358 and 723-738.
// Mirror just the five optional identity comparisons for this ASCII fixture.
// Lines 715-722 concern protected applied or rejected commands, not this result.
func boundWireCorrelation(entry, issued jsvalue.Value) string {
	for _, field := range []string{"eventUuid", "commandType", "aggregateType", "aggregateKey", "effectKey"} {
		v := entry.Get(field)
		// optionalEquals (786-793) and the explicit effectKey null guard (735).
		if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
			continue
		}
		want := issued.Get(field).MustString()
		// Only commandType and aggregateType ignore case (726, 729).
		if v.Kind == jsvalue.String && (field == "commandType" || field == "aggregateType") && strings.EqualFold(v.MustString(), want) {
			continue
		}
		if !stationString(v, want) {
			return "CORRELATION_MISMATCH"
		}
	}
	return ""
}

func checkBoundWire(t *testing.T, entry jsvalue.Value) {
	t.Helper()
	issued := jwoTestParse(t, boundInput)
	if mismatch := boundWireCorrelation(entry, issued); mismatch != "" {
		t.Fatal(mismatch, rainJSON(entry))
	}
	// Require explicit values even where the controller accepts omissions.
	jwrWant(t, entry, "9", "commandId")
	for _, field := range []string{"eventUuid", "commandType", "aggregateType", "aggregateKey", "effectKey"} {
		if !stationString(entry.Get(field), issued.Get(field).MustString()) {
			t.Fatal(field, rainJSON(entry))
		}
	}
	// Lines 592-593 prefer result and reason over status and detail. The
	// transport phase is a separate edge field, not part of the detail.
	jwrWant(t, entry, `"FAILED_RETRYABLE"`, "result")
	jwrWant(t, entry, `"transport_pending"`, "reason")
	jwrWant(t, entry, `"UNKNOWN"`, "transportPhase")
}

func TestSyncBoundWireBatch(t *testing.T) {
	checkBoundWire(t, captureBoundWire(t, newBoundRig(t)))
}

func TestSyncBoundWireCorrelation(t *testing.T) {
	entry := captureBoundWire(t, newBoundRig(t))
	issued := jwoTestParse(t, boundInput)
	checkBoundWire(t, entry)
	for _, tc := range []struct{ field, value, want string }{
		{"eventUuid", boundOtherEvent, "CORRELATION_MISMATCH"},
		{"eventUuid", strings.ToUpper(ownerEvent), "CORRELATION_MISMATCH"},
		{"commandType", "CLOSE", "CORRELATION_MISMATCH"},
		{"commandType", "valve_command", ""},
		{"aggregateType", "ZONE", "CORRELATION_MISMATCH"},
		{"aggregateType", "device", ""},
		{"aggregateKey", "NEW", "CORRELATION_MISMATCH"},
		{"effectKey", strings.ToUpper(manualCloudKey), "CORRELATION_MISMATCH"},
	} {
		changed := jwoTestParse(t, rainJSON(entry))
		changed.Set(jsvalue.Property(tc.field, jsvalue.Str(tc.value)))
		if got := boundWireCorrelation(changed, issued); got != tc.want {
			t.Fatalf("%s=%s: got %q, want %q", tc.field, tc.value, got, tc.want)
		}
		changed.Set(jsvalue.Property(tc.field, jsvalue.Nil()))
		if got := boundWireCorrelation(changed, issued); got != "" {
			t.Fatal(tc.field, "optional null", got)
		}
	}
}

func TestSyncBoundWireRecovered(t *testing.T) {
	h := newBoundRig(t)
	const detail = `{"commandId":9,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"commandType":"VALVE_COMMAND","effectKey":"` + manualCloudKey + `","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"` + dispatchDate + `","appliedSyncVersion":null,"duplicate":false,"reason":"transport_pending","detail":"STREGA transport owner is unresolved","transportPhase":"UNKNOWN"}`
	h.b.historyExec(t, "UPDATE applied_commands SET result='FAILED_RETRYABLE',result_detail='"+detail+"' WHERE command_id='9'")
	h.queueAck("9", detail, 1)
	// The stored answer goes out as stored (index.js:186-190); the null
	// correlation passes the controller's optional comparisons.
	entry := captureBoundWire(t, h)
	if rainJSON(entry) != detail {
		t.Fatal(rainJSON(entry))
	}
	if mismatch := boundWireCorrelation(entry, jwoTestParse(t, boundInput)); mismatch != "" {
		t.Fatal(mismatch)
	}
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", detail)
}
