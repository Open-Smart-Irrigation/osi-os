package main

import (
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// bumping answers like next after the account commit hook has run: a
// relink to the same account that leaves every peer field reading the same.
func bumping(h *cycleRig, next http.RoundTripper) cfTransport {
	return func(r *http.Request) (*http.Response, error) {
		h.b.fences.accountCommitted()
		return next.RoundTrip(r)
	}
}

// A result that outlives a relink to the same account marks nothing, in
// every job, although the peer reads the same before and after.
func TestSyncFenceAccount(t *testing.T) {
	h := refreshRig(t)
	h.seed("a")
	if h.run(bumping(h, cycleAnswer(200, cycleOne))).followUp {
		t.Fatal("outbox follow-up")
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NULL", "1")

	stale := h.bootstrap(bumping(h, cycleAnswer(200, bootstrapOK)))
	jwrWant(t, stale.patch, "409", "lastError", "statusCode")
	if stale.patch.Get("lastBootstrapSuccessAt").Truthy() {
		t.Fatal("stale bootstrap marked")
	}

	h.b.historyExec(t, "UPDATE users SET server_sync_token_expires_at=NULL WHERE id=1")
	token := jwrDB(t, h.b, "SELECT server_sync_token FROM users WHERE id=1")
	if p := h.refresh(bumping(h, cycleAnswer(200, `{"token":"late"}`)), jsvalue.Value{}); p.Kind != jsvalue.Undefined {
		t.Fatal("stale refresh applied", p)
	}
	h.check("SELECT server_sync_token FROM users WHERE id=1", token)

	if r := h.poll(bumping(h, cycleAnswer(200, cmdPending))); r.peer.gateway != "" || len(r.normal) != 0 {
		t.Fatal("stale poll verified")
	}

	h.queueAck("a", cmdAckA, 0)
	h.flushAcks(bumping(h, cycleAnswer(200, cmdAckOK)))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='a' AND delivered_at IS NULL AND retry_count=0", "1")

	// The next run of each job, in the new generation, marks.
	h.run(cycleAnswer(200, cycleOne))
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
	h.flushAcks(cycleAnswer(200, cmdAckOK))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='a' AND delivered_at IS NOT NULL", "1")
}

func TestSyncFenceHistoryAccount(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	h.b.historyExec(t, "UPDATE device_data SET swt_1=swt_1+1 WHERE id=1")
	h.b.outboxDelivery.history.next = 0
	if p := h.historyTurn(false, bumping(h, historyAnswer("correction"))); p.Kind != jsvalue.Undefined {
		t.Fatal("stale history patch", p)
	}
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'", "0")
	h.b.outboxDelivery.history.next = 0
	h.historyTurn(false, historyAnswer("correction"))
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'", "1")
}

// A history batch and a manifest on the same peer: the manifest marks
// while the batch is out, and the batch still marks. A newer batch fences
// the older batch only.
func TestSyncFenceHistoryKinds(t *testing.T) {
	h := syncHistoryRig(t)
	h.historyTail()
	h.b.historyExec(t, "UPDATE device_data SET swt_1=swt_1+1 WHERE id=1")
	h.b.outboxDelivery.history.next = 0
	repairs := "SELECT count(*) FROM app_settings WHERE key LIKE 'history_repair_segment:%'"
	h.historyTurn(false, cfTransport(func(r *http.Request) (*http.Response, error) {
		h.historyTurn(true, cycleAnswer(200, historyMismatch))
		if jwrDB(t, h.b, repairs) == "0" {
			t.Fatal("manifest did not mark during the batch")
		}
		return historyAnswer("correction")(r)
	}))
	h.check("SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'", "1")

	historyRun(t, h.b, "UPDATE device_data SET swt_1=swt_1+1 WHERE id=1", "DELETE FROM app_settings WHERE key LIKE 'history_repair_segment:%'")
	h.b.outboxDelivery.history.next = 0
	done := "SELECT count(*) FROM sync_history_dirty_keys WHERE status='done'"
	before := jwrDB(t, h.b, done)
	var inner jsvalue.Value
	outer := h.historyTurn(false, cfTransport(func(r *http.Request) (*http.Response, error) {
		h.b.outboxDelivery.history.next = 0
		inner = h.historyTurn(false, historyAnswer("correction"))
		return historyAnswer("correction")(r)
	}))
	if outer.Kind != jsvalue.Undefined || jwrDB(t, h.b, done) == before {
		t.Fatal("older batch marked or newer did not", outer, inner)
	}
}

// The commit hook wired by wireCloud fences every job that started before
// a committed account change.
func TestSyncFenceCommitHook(t *testing.T) {
	b := &backend{}
	b.wireCloud(t.TempDir()+"/farming.db", nil)
	running := b.fences.start("sync-pending-commands")
	b.accountChanges.committed()
	if running.current() || running.accountCurrent() {
		t.Fatal("hook did not fence")
	}
	if next := b.fences.start("sync-pending-commands"); !next.current() {
		t.Fatal("new generation fenced")
	}
}

// A dispatched command checks the poll's account generation before every
// effect: an account change between two commands stops the second one,
// SET_FAN included, before the fan is touched.
func TestSyncFenceBetweenCommands(t *testing.T) {
	d := newDispatchJobs(t)
	rig := newFanRig(t)
	d.b.fan.sysfs, d.b.fan.write = rig.b.fan.sysfs, rig.b.fan.write
	poll := d.poll(cycleAnswer(200, "["+flagItem+`,{"commandId":69,"commandType":"SET_FAN","eventUuid":"e9","payload":{"speed":10}}]`))
	if poll.peer.gateway == "" || len(poll.normal) != 2 {
		t.Fatal("verified poll")
	}
	d.b.recordValve = nil
	// The flag command commits; the hook fires before SET_FAN.
	write := d.b.fan.write
	d.b.fan.write = func(path, value string) error {
		t.Fatal("fan written after an account change", path)
		return nil
	}
	d.b.cloudJobs.publish = func(topic string, payload []byte) error {
		if strings.Contains(string(payload), `"UPSERT_DEVICE_FLAGS"`) {
			d.b.fences.accountCommitted()
		}
		return nil
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check(flagRow, "[1,1,1,1,1,12]")
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='69'", "0")
	if len(rig.writes) != 0 {
		t.Fatal(rig.writes)
	}
	// An account change in progress stops it too.
	d.b.fan.write = write
	d.b.accountChanges = &accountChanges{}
	d.b.accountChanges.active.Store(true)
	poll = d.poll(cycleAnswer(200, `[{"commandId":70,"commandType":"SET_FAN","eventUuid":"e10","payload":{"speed":10}}]`))
	d.b.fan.write = func(path, value string) error {
		t.Fatal("fan written during an account change", path)
		return nil
	}
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='70'", "0")
}
