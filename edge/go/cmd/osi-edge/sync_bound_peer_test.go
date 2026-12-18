package main

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

func TestSyncBoundPeerRelay(t *testing.T) {
	for _, tc := range []struct{ user, linked string }{
		{"43", ownerLinked},
		{"42", "2026-01-01T12:01:00Z"},
	} {
		h := newBoundRig(t)
		h.answer("FAILED_RETRYABLE")
		original := h.pollItem.peer
		if original == (dispatchPeer{}) || h.b.outboxDelivery.commandPeer != original {
			t.Fatal("committed answer did not bind the poll peer")
		}

		ownerAccount(t, h.cycleRig, tc.user, tc.linked)
		current, err := readRefreshTarget(t.Context(), h.b.db)
		if err != nil || current.peer.token == "" || dispatchPeerOf(current) == original {
			t.Fatal("expected a changed, usable peer", err)
		}
		// A new poll agrees with the database, but cannot take over the queue.
		h.pollItem.peer = dispatchPeerOf(current)
		h.stop("poll peer changed")
		if h.b.outboxDelivery.commandPeer != original {
			t.Fatal("refusal displaced the original binding")
		}

		before := transportSnapshot(t, h.b, true)
		calls := 0
		tr := cfTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			req.Body.Close()
			return cycleReply(503, "{}"), nil
		})
		h.flushAcks(tr)
		if calls != 0 || !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
			t.Fatal("relay contacted a changed peer or mutated queued answers")
		}

		// Model restart with fresh process state over the same disposable DB.
		// Like sync_dispatch.go, the fence is memory-only. The unchanged queue
		// can now reach this synthetic transport even with the changed link.
		fresh := &backend{db: h.b.db}
		if _, err := fresh.runCommandAcks(t.Context(), tr, h.commandClock, jsvalue.Value{}); err != nil || calls != 1 {
			t.Fatal("expected the restart to lose the fence", calls, err)
		}
	}
}

func TestSyncBoundPeerRollback(t *testing.T) {
	h := newBoundRig(t)
	h.change(`"duration_seconds":300`, `"duration_seconds":0`)
	h.stop("guard refused")
	if h.b.outboxDelivery.commandPeer != (dispatchPeer{}) {
		t.Fatal("refused delivery bound the peer")
	}
	h.pollItem.raw = jwoTestParse(t, boundInput)
	historyRun(t, h.b, "CREATE TEMP TABLE bound_parent(id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE bound_child(id INTEGER REFERENCES bound_parent(id) DEFERRABLE INITIALLY DEFERRED)")
	for _, tc := range []struct{ trigger, why string }{
		{"BEFORE UPDATE ON applied_commands BEGIN SELECT RAISE(ABORT,'ledger fault'); END", "ledger fault"},
		{"BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(IGNORE); END", "queue postcondition"},
		{"AFTER INSERT ON command_ack_outbox BEGIN INSERT INTO bound_child VALUES(1); END", "FOREIGN KEY"},
	} {
		h.b.historyExec(t, "CREATE TEMP TRIGGER peer_fault "+tc.trigger)
		before := transportSnapshot(t, h.b, true)
		ack, err := h.run()
		if err == nil || !strings.Contains(err.Error(), tc.why) || ack.Kind != jsvalue.Null ||
			h.b.outboxDelivery.commandPeer != (dispatchPeer{}) || !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
			t.Fatal("expected rollback without a peer binding", tc.why, err)
		}
		h.b.historyExec(t, "DROP TRIGGER peer_fault")
	}
	h.answer("FAILED_RETRYABLE")
	if h.b.outboxDelivery.commandPeer != h.pollItem.peer {
		t.Fatal("successful retry did not bind the peer")
	}
}

// Capture only the synthetic #108 batch. The steward takes the POST body
// from sealed logs. No headers, credentials or real transport are involved.
func TestSyncBoundPeerCapture(t *testing.T) {
	h := newBoundRig(t)
	checkBoundWire(t, h.answer("FAILED_RETRYABLE"))
	queued := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	const companion = `{"commandId":10,"result":"APPLIED"}`
	h.queueAck("10", companion, 0)
	var body []byte
	calls := 0
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		defer req.Body.Close()
		if req.Method != "POST" || req.URL.String() != cfServer+"/api/v1/sync/gateways/"+jwrTestGateway+"/command-acks" || req.Header.Get("X-OSI-Sync-Protocol") != "2" {
			t.Fatal("unexpected command ACK request")
		}
		var err error
		body, err = io.ReadAll(req.Body)
		return cycleReply(503, "{}"), err
	}))
	if calls != 1 || h.b.outboxDelivery.commandPeer != h.pollItem.peer {
		t.Fatal("expected one same-peer request", calls)
	}
	if string(body) != `{"acks":[`+companion+","+queued+`]}` && string(body) != `{"acks":[`+queued+","+companion+`]}` {
		t.Fatal("batch differs from queued entries")
	}
	target, err := readRefreshTarget(t.Context(), h.b.db)
	if err != nil || target.peer.token == "" || strings.Contains(string(body), target.peer.token) {
		t.Fatal("cannot safely log the synthetic batch")
	}
	t.Logf("S111_SYNTHETIC_ACK_BATCH %s", body)
}
