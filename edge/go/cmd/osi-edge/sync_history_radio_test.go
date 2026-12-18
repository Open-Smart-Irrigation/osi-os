package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"osi-edge/internal/jsvalue"
)

const radioSyncKey = "RADIO_UPLINK|" + jwrTestGateway + "|1"
const radioSyncMismatch = `{"segments":[{"tableName":"radio_uplinks","segmentKey":"` + radioTestKiwi + `|2026-09-22","repairRequested":true}]}`

func radioSyncRig(t *testing.T) (*cycleRig, *radioHarness) {
	t.Helper()
	h := syncHistoryRig(t)
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "true")
	path := filepath.Join(filepath.Dir(h.b.db.path), "radio.db")
	r := &radioHarness{t: t, b: h.b, radio: &h.b.radio, path: path}
	t.Cleanup(func() { h.b.radio.close() })
	return h, r
}

func radioSyncBody(id string, receiver int) string {
	return radioBody(id, radioTestKiwi, radioReceiver("000000000000000a", receiver))
}

func radioSyncAnswer(phase string) cfTransport {
	return cycleAnswer(200, `{"phase":"`+phase+`","durableMirrorConfirmed":true,"ackedThroughId":1,"results":[{"historyKey":"`+radioSyncKey+`","status":"DUPLICATE"}]}`)
}

// Select the next radio slot without spending nine other turns.
func (h *cycleRig) radioTurn(tr http.RoundTripper) jsvalue.Value {
	h.b.outboxDelivery.history.radioServed = false
	return h.firstHistory(tr)
}
func (h *cycleRig) radioTail() {
	h.radioTurn(radioSyncAnswer("shadow"))
	h.radioTurn(radioSyncAnswer("backfill"))
	h.check("SELECT state FROM sync_history_cursors WHERE table_name='radio_uplinks'", "tail")
}

func TestSyncRadioHistoryOptIn(t *testing.T) {
	h, r := radioSyncRig(t)
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "")
	h.historyTail()
	h.b.historyExec(t, `INSERT INTO sync_history_segments(peer_node,table_name,segment_key,hash_version,canonical_row_count,syncable_row_count,syncable_payload_hash,computed_at) VALUES('cloud','radio_uplinks','other|2026-01-01',1,0,0,'hash','a')`)
	h.historyTurn(true, cfTransport(func(req *http.Request) (*http.Response, error) {
		segments := cycleBody(t, req).Get("segments").List
		if len(segments) != 1 || dispatchText(segments[0].Get("tableName")) != "device_data" {
			t.Fatal("radio was not excluded")
		}
		return cycleReply(200, historyMatched), nil
	}))
	if _, err := os.Stat(r.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("radio file created")
	}
	h.check("SELECT count(*) FROM radio_store_identity", "0")
	h.check("SELECT count(*) FROM sync_history_cursors", "9")
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "1")
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	h.radioTurn(cfTransport(cycleUnexpected))
	h.check("SELECT count(*) FROM radio_store_identity", "0")
}

func TestSyncRadioHistoryCaptureToRepair(t *testing.T) {
	h, r := radioSyncRig(t)
	r.mustDeliver(radioSyncBody("first", 1))
	r.mustDeliver(radioSyncBody("first", 1))
	h.radioTail()
	r.expect("SELECT generation,status FROM radio_history_dirty", `[{"generation":1,"status":"transferred"}]`)
	h.check("SELECT generation FROM radio_history_bridge WHERE status='transferred'", "1")
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		body := cycleBody(t, req)
		jwrWant(t, body, `"correction"`, "phase")
		jwrWant(t, body, `"radio_uplinks"`, "tableName")
		rows := body.Get("rows").List
		if len(rows) != 1 || dispatchText(rows[0].Get("historyKey")) != radioSyncKey || dispatchText(rows[0].Get("naturalKey")) != grantAdmin+"|first" {
			t.Fatal("radio identities")
		}
		jwrWant(t, rows[0], "1", "payload", "dirty_generation")
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys WHERE table_name='radio_uplinks'", "done")
	hash := jwrDB(t, h.b, "SELECT syncable_payload_hash FROM sync_history_segments WHERE table_name='radio_uplinks'")
	if len(hash) != 64 {
		t.Fatal("radio digest")
	}
	h.historyTurn(true, cfTransport(func(req *http.Request) (*http.Response, error) {
		segments := cycleBody(t, req).Get("segments").List
		if len(segments) != 1 || dispatchText(segments[0].Get("syncablePayloadHash")) != hash {
			t.Fatal("radio manifest")
		}
		return cycleReply(200, radioSyncMismatch), nil
	}))
	jwrWant(t, h.state(), "1", "historyRepairPendingByTable", "radio_uplinks")
	h.radioTurn(radioSyncAnswer("repair"))
	jwrWant(t, h.state(), "0", "historyRepairPendingByTable", "radio_uplinks")
	h.check("SELECT status FROM sync_history_dirty_keys WHERE change_kind='repair'", "done")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncRadioHistoryConcurrentCapture(t *testing.T) {
	h, r := radioSyncRig(t)
	r.mustDeliver(radioSyncBody("first", 1))
	h.radioTail()
	before := jwrDB(t, h.b, "SELECT syncable_payload_hash FROM sync_history_segments")
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		// Wait for the ordered capture while the old request is in flight.
		finished := make(chan error, 1)
		go func() { finished <- r.deliver(radioSyncBody("first", 2)) }()
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "pending")
	r.expect("SELECT generation,status FROM radio_history_dirty", `[{"generation":2,"status":"pending"}]`)
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		rows := cycleBody(t, req).Get("rows").List
		if len(rows) != 1 || len(rainStoredJSON(rows[0].Get("payload").Get("metadata_json")).Get("receivers").List) != 2 {
			t.Fatal("missing merged receivers")
		}
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "done")
	h.check("SELECT generation FROM radio_history_bridge", "2")
	if before == jwrDB(t, h.b, "SELECT syncable_payload_hash FROM sync_history_segments") {
		t.Fatal("stale digest")
	}
}

func TestSyncRadioHistoryGenerationFence(t *testing.T) {
	h, r := radioSyncRig(t)
	r.mustDeliver(radioSyncBody("first", 1))
	h.radioTail()
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		h.b.historyExec(t, "UPDATE radio_history_bridge SET generation=2")
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "pending")
	h.b.historyExec(t, "UPDATE radio_history_bridge SET generation=1")
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		// The generation itself is deliberately outside the v1 payload hash.
		r.exec("UPDATE radio_uplinks SET dirty_generation=2")
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "pending")
}

func TestSyncRadioHistoryHandoffLimit(t *testing.T) {
	h, r := radioSyncRig(t)
	for i := 0; i < 101; i++ {
		r.mustDeliver(radioSyncBody(fmt.Sprint("event-", i), 1))
	}
	h.radioTurn(cycleAnswer(503, "{}"))
	h.check("SELECT count(*) FROM radio_history_bridge", "100")
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE table_name='radio_uplinks'", "100")
	r.expect("SELECT count(*) AS n FROM radio_history_dirty WHERE status='pending'", `[{"n":1}]`)
	// Transfer precedes the cursor backoff check.
	h.radioTurn(cfTransport(cycleUnexpected))
	h.check("SELECT count(*) FROM radio_history_bridge", "101")
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "101")
	r.expect("SELECT count(*) AS n FROM radio_history_dirty WHERE status='pending'", `[{"n":0}]`)
}

func TestSyncRadioHistoryHandoffRecovery(t *testing.T) {
	h, r := radioSyncRig(t)
	r.mustDeliver(radioSyncBody("first", 1))
	fail := func() {
		h.b.outboxDelivery.history.radioServed = false
		_, err := h.b.runSyncHistory(t.Context(), cfTransport(cycleUnexpected), h.commandClock, jsvalue.Value{}, false)
		if err == nil {
			t.Fatal("expected bridge failure")
		}
		r.expect("SELECT status FROM radio_history_dirty", `[{"status":"pending"}]`)
	}
	h.b.historyExec(t, `CREATE TRIGGER broken BEFORE INSERT ON radio_history_bridge BEGIN SELECT raise(ABORT,'stop'); END`)
	fail()
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "0")
	h.check("SELECT count(*) FROM radio_history_bridge", "0")
	h.b.historyExec(t, "DROP TRIGGER broken")
	r.exec(`CREATE TRIGGER broken BEFORE UPDATE ON radio_history_dirty BEGIN SELECT raise(ABORT,'stop'); END`)
	fail()
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "1")
	h.check("SELECT count(*) FROM radio_history_bridge", "1")
	r.exec("DROP TRIGGER broken")
	h.radioTail()
	h.radioTurn(radioSyncAnswer("correction"))
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'", "1")
	h.check("SELECT count(*) FROM radio_history_bridge", "1")
}

func TestSyncRadioHistoryUnavailable(t *testing.T) {
	h, r := radioSyncRig(t)
	if err := os.WriteFile(r.path, []byte("unmarked"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := h.b.runSyncHistory(t.Context(), cfTransport(cycleUnexpected), h.commandClock, jsvalue.Value{}, false)
	if err == nil {
		t.Fatal("unmarked store opened")
	}
	h.check("SELECT count(*) FROM sync_history_cursors", "0")
	for _, source := range durableSources {
		h.historyTurn(false, cfTransport(func(req *http.Request) (*http.Response, error) {
			if dispatchText(cycleBody(t, req).Get("tableName")) != source.table {
				t.Fatal("farm rotation")
			}
			if source.table == "device_data" {
				return historyAnswer("shadow")(req)
			}
			return cycleReply(200, `{"phase":"shadow","durableMirrorConfirmed":true}`), nil
		}))
	}
	h.check("SELECT count(*) FROM sync_history_cursors WHERE state='backfill'", "9")
	if _, err = h.b.runSyncHistory(t.Context(), cfTransport(cycleUnexpected), h.commandClock, jsvalue.Value{}, false); err == nil {
		t.Fatal("unmarked store accepted on retry")
	}
	h.historyTurn(false, historyAnswer("backfill"))
	h.check("SELECT state FROM sync_history_cursors WHERE table_name='device_data'", "tail")
	h.historyTurn(true, cycleAnswer(200, historyMismatch))
	jwrWant(t, h.state(), "1", "historyRepairPendingByTable", "device_data")
	if data, err := os.ReadFile(r.path); err != nil || string(data) != "unmarked" {
		t.Fatal("store modified")
	}
}

func TestSyncRadioHistoryPeerFence(t *testing.T) {
	h, r := radioSyncRig(t)
	r.mustDeliver(radioSyncBody("first", 1))
	h.radioTail()
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "pending")
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=1")
	h.radioTurn(cfTransport(func(req *http.Request) (*http.Response, error) {
		t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "0")
		return radioSyncAnswer("correction")(req)
	}))
	h.check("SELECT status FROM sync_history_dirty_keys", "pending")
}
