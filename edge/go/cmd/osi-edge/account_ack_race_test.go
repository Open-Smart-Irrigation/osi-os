package main

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/jsvalue"
)

func TestAccountUnlinkAckConcurrent(t *testing.T) {
	// A separate, uninterrupted delivery supplies the complete committed state.
	control := newBoundRig(t)
	want := rainJSON(control.answer("FAILED_RETRYABLE"))
	committed := transportTables(t, control.b, true, "applied_commands")

	h := newBoundRig(t)
	h.b.accountChanges = &accountChanges{io: &unlinkRecorder{}, now: h.commandClock, operationID: func() string { return "unlink" }}
	h.b.historyExec(t, `UPDATE command_ack_outbox SET payload_json='{"commandId":8,"result":"APPLIED"}' WHERE command_id='8'`)
	before := transportTables(t, h.b, true, "applied_commands")
	ctx := t.Context()
	old, err := readRefreshTarget(ctx, h.b.db)
	if err != nil || old.peer.token == "" || dispatchPeerOf(old) != h.pollItem.peer {
		t.Fatal("missing original peer", err)
	}

	// Unlink may win before the relay builds a batch. A request already
	// built for the old peer can also reach the transport after the commit.
	tr := cfTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.URL.String() != commandEndpoint(old, "/command-acks") || r.Header.Get("Authorization") != "Bearer "+old.peer.token {
			t.Error("request escaped the original peer")
		}
		return cycleReply(200, `{"results":[{"commandId":8,"status":"ACKED"},{"commandId":9,"status":"ACKED"}]}`), nil
	})
	var status int
	var ack jsvalue.Value
	var deliveryErr, relayErr error
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Go(func() {
		<-start
		status = historyPreferenceRequest(h.b, "DELETE", accountLinkPath, h.admin, "", "").Code
	})
	wg.Go(func() {
		<-start
		_, relayErr = h.b.runCommandAcks(ctx, tr, h.commandClock, jsvalue.Value{})
	})
	wg.Go(func() {
		<-start
		ack, deliveryErr = h.b.answerBoundDelivery(ctx, h.pollItem, h.now)
	})
	close(start)
	wg.Wait()

	if status != 200 || relayErr != nil {
		t.Fatal("unlink or relay failed", status, relayErr)
	}
	h.check("SELECT linked"+linkCloud, "0")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "0")
	after := transportTables(t, h.b, true, "applied_commands")
	const answers = " FROM command_ack_outbox WHERE command_id='9' AND payload_json<>'history'"
	if deliveryErr != nil {
		if (!errors.Is(deliveryErr, boundStop("poll peer changed")) && !errors.Is(deliveryErr, boundStop("transaction peer changed"))) ||
			ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, after) {
			t.Fatal("unexpected refusal or partial ledger write", deliveryErr)
		}
		h.check("SELECT count(*)"+answers, "0")
		return
	}
	if rainJSON(ack) != want || !reflect.DeepEqual(committed, after) {
		t.Fatal("incomplete delivery commit")
	}
	h.check("SELECT count(*)"+answers, "1")
	h.check("SELECT payload_json"+answers, want)
}

func refreshAckOwner(h *cycleRig) {
	h.b.accountChanges.link.transport = cycleAnswer(200, strings.Replace(linkAccepted, `"user_id":73`, `"user_id":42`, 1))
	h.postAccount(strings.Replace(linkInput, "/path/", "/", 1), 200)
}

func TestAccountLinkAckNullOwner(t *testing.T) {
	for _, field := range []string{"server_url", "cloud_user_id", "gateway_device_eui", "installation_uuid"} {
		h, _, check := accountAckFixture(t)
		h.b.historyExec(t, "UPDATE sync_link_state SET "+field+"=NULL WHERE peer_node='cloud'")
		h.check("SELECT "+field+" IS NULL"+linkCloud, "1")
		refreshAckOwner(h)
		check("account_owner_changed")
	}
}

func TestAccountLinkAckTimestamp(t *testing.T) {
	h, _, check := accountAckFixture(t)
	const linked = "SELECT server_linked_at FROM users WHERE id=1"
	h.check(linked, "a")
	refreshAckOwner(h)
	h.check(linked, "2026-01-02T12:00:00.000Z")
	h.check("SELECT updated_at"+linkCloud, "2026-01-02T12:00:00.000Z")
	check("")
}
