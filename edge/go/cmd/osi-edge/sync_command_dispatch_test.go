package main

// Item 5: the verified REST poll dispatches to the existing writers. Every
// fixture is synthetic: loopback-free transports, a disposable database and
// recorded MQTT notices. No radio client exists in these rigs, so a radio
// attempt could only show up as an attempt or expectation row.

import (
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

type dispatchJobs struct {
	*cycleRig
	mu        sync.Mutex
	pending   string
	onPoll    func()
	published []string
}

func newDispatchJobs(t *testing.T) *dispatchJobs {
	t.Helper()
	h := flagsFixture(t)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	d := &dispatchJobs{cycleRig: h, pending: "[]"}
	h.b.cloudJobs = &cloudJobs{clock: func() time.Time { return h.now }, transport: cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pending-commands") {
			d.mu.Lock()
			body, hook := d.pending, d.onPoll
			d.mu.Unlock()
			if hook != nil {
				hook()
			}
			return cycleReply(200, body), nil
		}
		return cycleReply(404, `{}`), nil
	})}
	h.b.cloudJobs.publish = func(topic string, payload []byte) error {
		d.mu.Lock()
		d.published = append(d.published, topic+" "+string(payload))
		d.mu.Unlock()
		return nil
	}
	return d
}

func (d *dispatchJobs) serve(body string) {
	d.mu.Lock()
	d.pending = body
	d.mu.Unlock()
}

func (d *dispatchJobs) notices() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.published...)
}

func (d *dispatchJobs) pollTick() {
	d.t.Helper()
	if err := d.tick("sync-pending-commands"); err != nil {
		d.t.Fatal(err)
	}
}

// No effect, no ledger row, no queued answer and no notice.
func (d *dispatchJobs) untouched(stage string) {
	d.t.Helper()
	for _, table := range []string{"applied_commands", "command_ack_outbox", "valve_actuation_expectations"} {
		if got := jwrDB(d.t, d.b, "SELECT count(*) FROM "+table); got != "0" {
			d.t.Fatalf("%s: %s has %s rows", stage, table, got)
		}
	}
	d.check(flagRow, "[0,0,0,0,0,9]")
	if n := d.notices(); len(n) != 0 {
		d.t.Fatalf("%s: published %v", stage, n)
	}
}

func TestSyncPendingDispatchFlags(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve("[" + flagItem + "]")
	d.pollTick()
	d.check(flagRow, "[1,1,1,1,1,12]")
	// The legacy flag path answers on MQTT only, as 0.9 does.
	d.check("SELECT count(*) FROM command_ack_outbox", "0")
	want := `devices/0016C001F1000001/command_ack {"commandId":84,"eventUuid":"event","aggregateType":"DEVICE","aggregateKey":"sensor","result":"SUCCESS","state":"APPLIED","commandType":"UPSERT_DEVICE_FLAGS","appliedSyncVersion":12,"error":null}`
	if n := d.notices(); len(n) != 1 || n[0] != want {
		t.Fatal(n)
	}
	// Without the MQTT password the notice is gated; the write is not.
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	d.pollTick()
	if n := d.notices(); len(n) != 1 {
		t.Fatal("gated notice", n)
	}
}

func TestSyncPendingDispatchRefusals(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve(`[{"commandId":51,"commandType":"SET_NAME","eventUuid":"e1","payload":{}},
{"commandId":52,"commandType":"OPEN","eventUuid":"e2","payload":{"deviceEui":"A840410000000001"}},
{"commandId":53,"commandType":"VALVE_COMMAND","eventUuid":"e3","payload":{"action":"OPEN_FOR_DURATION","deviceEui":"A840410000000001"}},
{"commandId":54,"commandType":"VALVE_COMMAND","eventUuid":"e4","payload":{"action":"OPEN_FOR_DURATION","duration_seconds":15360,"deviceEui":"A840410000000001"}},
{"commandId":55,"commandType":"VALVE_COMMAND","eventUuid":"e5","payload":{"action":"CLOSE","deviceEui":"A840410000000001"}}]`)
	d.pollTick()
	want := map[string]string{"51": "unknown_command_type", "52": "indefinite_open_not_allowed", "53": "missing_or_invalid_duration",
		"54": "duration_out_of_range", "55": "valve_action_not_allowed"}
	for id, reason := range want {
		d.check("SELECT result||' '||json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='"+id+"'", "REJECTED_PERMANENT "+reason)
		d.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='"+id+"'", "1")
	}
	d.check("SELECT count(*) FROM valve_actuation_expectations", "0")
	if n := d.notices(); len(n) != 5 {
		t.Fatal(n)
	}
	// Duplicate delivery replays the stored answer without a new decision.
	ledger := jwrDB(t, d.b, "SELECT group_concat(command_id||result_detail) FROM applied_commands")
	d.pollTick()
	d.check("SELECT group_concat(command_id||result_detail) FROM applied_commands", ledger)
	d.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "5")
	if n := d.notices(); len(n) != 10 || n[5] != n[0] {
		t.Fatal(n)
	}
}

// Held families: no effect, no answer, no radio attempt. The journal is
// held (EB17/CL11); REBOOT has no executor under go test (reboot.go).
func TestSyncPendingDispatchHeld(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve(`[{"commandId":62,"commandType":"UPSERT_JOURNAL_ENTRY","eventUuid":"e2","payload":{}},
{"commandId":64,"commandType":"REBOOT","eventUuid":"e4","payload":{}}]`)
	d.pollTick()
	d.untouched("held")
	jwrWant(t, d.b.cloudJobs.prior(), "2", "lastPendingCommandCount")
}

func TestSyncPendingDispatchWorkStatus(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve(`[{"commandId":71,"commandType":"WORK_REQUEST_STATUS","eventUuid":"e1","payload":{"request_id":"r1","status":"DONE"}}]`)
	d.pollTick()
	d.check("SELECT result||' '||json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='71'", "REJECTED_PERMANENT request_not_found")
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='71' AND delivered_at IS NULL", "1")
	if n := d.notices(); len(n) != 1 || !strings.Contains(n[0], `"commandId":71`) {
		t.Fatal(n)
	}
}

// An account change during the poll reply dispatches nothing, and so does
// a token rotation: the reply is dropped and the next poll dispatches.
func TestSyncPendingDispatchAccountChange(t *testing.T) {
	d := newDispatchJobs(t)
	d.serve("[" + flagItem + `,{"commandId":51,"commandType":"SET_NAME","eventUuid":"e1","payload":{}}]`)
	d.onPoll = func() { d.b.historyExec(t, "UPDATE users SET server_linked_at='2025-06-01' WHERE id=1") }
	d.pollTick()
	d.untouched("relinked during the reply")
	d.onPoll = func() { d.b.historyExec(t, "UPDATE users SET server_sync_token='synthetic-third' WHERE id=1") }
	d.pollTick()
	d.untouched("token rotated during the reply")
	d.onPoll = nil
	d.pollTick()
	d.check(flagRow, "[1,1,1,1,1,12]")
	d.check("SELECT count(*) FROM applied_commands WHERE command_id='51'", "1")
}

// Late writers check the poll peer inside their own transactions,
// including the queue of a refusal and the support status write.
func TestSyncPendingDispatchFence(t *testing.T) {
	d := newDispatchJobs(t)
	poll := d.poll(cycleAnswer(200, "["+flagItem+`,{"commandId":51,"commandType":"SET_NAME","eventUuid":"e1","payload":{}},{"commandId":71,"commandType":"WORK_REQUEST_STATUS","payload":{"request_id":"r1","status":"DONE"}}]`))
	if poll.peer.gateway == "" || len(poll.sources) != 2 {
		t.Fatal("verified poll", len(poll.sources))
	}
	d.b.historyExec(t, "UPDATE users SET server_linked_at='2025-06-01' WHERE id=1")
	if err := d.b.dispatchPolled(t.Context(), poll, d.commandClock); err != nil {
		t.Fatal(err)
	}
	d.untouched("stale peer")
	// Each writer refuses on its own, not only through the loop's stop.
	ctx := withCommandPeer(t.Context(), poll.peer)
	if err := d.b.applyDeviceFlags(ctx, poll.normal[0], deviceFlagsAdapter{gateway: jwrTestGateway, now: d.commandClock, record: func(jsvalue.Value) { t.Fatal("recorded") }}); err == nil {
		t.Fatal("device flags crossed the fence")
	}
	if err := d.b.applySupportStatus(ctx, poll.workStatus[0], supportStatusAdapter{gateway: jwrTestGateway, now: d.commandClock, record: func(jsvalue.Value) { t.Fatal("recorded") }}); err == nil {
		t.Fatal("support status crossed the fence")
	}
	refusal := jwoTestParse(t, `{"commandId":51,"commandType":"SET_NAME","result":"REJECTED_PERMANENT","reason":"unknown_command_type"}`)
	if err := d.b.queueRecordedAck(ctx, refusal, ackQueueAdapter{now: d.commandClock, record: func(string) { t.Fatal("recorded") }}); err == nil {
		t.Fatal("ACK queue crossed the fence")
	}
	d.untouched("direct writers")
}

// The contention proof: one outbox POST is held open. A second flush
// coalesces, and a poll and a queued ACK complete before the POST returns.
func TestSyncOutboxContention(t *testing.T) {
	d := newDispatchJobs(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var posts, acks atomic.Int32
	var sentMu sync.Mutex
	sent := map[string]int{}
	d.b.cloudJobs.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == cyclePath:
			if posts.Add(1) == 1 {
				close(entered)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
					t.Error("the held POST was never released")
				}
			}
			var results []string
			for _, event := range cycleBody(t, r).Get("events").List {
				sentMu.Lock()
				sent[event.Get("eventUuid").MustString()]++
				sentMu.Unlock()
				results = append(results, `{"eventUuid":"`+event.Get("eventUuid").MustString()+`","status":"APPLIED"}`)
			}
			return cycleReply(200, `{"results":[`+strings.Join(results, ",")+`]}`), nil
		case strings.HasSuffix(r.URL.Path, "/pending-commands"):
			return cycleReply(200, "["+flagItem+"]"), nil
		case strings.HasSuffix(r.URL.Path, "/command-acks"):
			acks.Add(1)
			return cycleReply(200, cmdAckOK), nil
		}
		return cycleReply(404, `{}`), nil
	})
	d.seed("a")
	d.queueAck("a", cmdAckA, 0)
	done := make(chan error, 1)
	go func() { done <- d.b.tick(t.Context(), "sync-outbox-flush") }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no outbox POST")
	}
	// A second outbox flush finds the lease and coalesces into one follow-up.
	if d.run(cfTransport(cycleUnexpected)).followUp {
		t.Fatal("the waiting flush took the follow-up")
	}
	ob := &d.b.outboxDelivery
	ob.mu.Lock()
	queued := ob.follow
	ob.mu.Unlock()
	if !queued {
		t.Fatal("no coalesced follow-up")
	}
	// The poll dispatches and the ACK flush delivers while the POST is open.
	for _, name := range []string{"sync-pending-commands", "command-ack-flush"} {
		finished := make(chan error, 1)
		go func() { finished <- d.b.tick(t.Context(), name) }()
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal(name, "waited for the outbox POST")
		}
	}
	d.check(flagRow, "[1,1,1,1,1,12]")
	if acks.Load() != 1 || posts.Load() != 1 {
		t.Fatal("before release", acks.Load(), posts.Load())
	}
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='a' AND delivered_at IS NOT NULL", "1")
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("outbox tick did not finish")
	}
	// One mark for the held row, and the coalesced follow-up delivers the
	// event the flag command wrote meanwhile. No event is sent twice.
	d.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
	d.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL", "0")
	sentMu.Lock()
	defer sentMu.Unlock()
	if posts.Load() != 2 || len(sent) != 2 || sent["a"] != 1 {
		t.Fatal("deliveries", posts.Load(), sent)
	}
	for id, n := range sent {
		if n != 1 {
			t.Fatal("duplicate delivery", id, n)
		}
	}
	ob.mu.Lock()
	queued = ob.follow
	ob.mu.Unlock()
	if queued {
		t.Fatal("follow-up not drained")
	}
}

// Token refresh and the ACK flush at the same moment: the refresh is not
// blocked by the open ACK POST. The rotated token drops that reply unmarked
// and unretried, and the next flush delivers the answer once.
func TestSyncRefreshDuringAck(t *testing.T) {
	d := newDispatchJobs(t)
	d.queueAck("a", cmdAckA, 0)
	entered, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	d.b.cloudJobs.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/command-acks") {
			if held.Swap(true) {
				return cycleReply(200, cmdAckOK), nil
			}
			close(entered)
			select {
			case <-release:
			case <-time.After(10 * time.Second):
				t.Error("ACK never released")
			}
			return cycleReply(200, cmdAckOK), nil
		}
		return cycleReply(200, `{"token":"synthetic-fourth","syncTokenExpiresAt":1900000000000}`), nil
	})
	done := make(chan error, 1)
	go func() { done <- d.b.tick(t.Context(), "command-ack-flush") }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no ACK POST")
	}
	d.b.historyExec(t, "UPDATE users SET server_sync_token_expires_at=NULL WHERE id=1")
	if err := d.tick("sync-token-refresh"); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT server_sync_token FROM users WHERE id=1", "synthetic-fourth")
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ACK tick did not finish")
	}
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='a' AND delivered_at IS NULL AND retry_count=0", "1")
	if err := d.tick("command-ack-flush"); err != nil {
		t.Fatal(err)
	}
	d.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='a' AND delivered_at IS NOT NULL AND retry_count=0", "1")
}

// A bound valve command with an owner is answered by answerBoundDelivery. An
// unresolved owner is answered FAILED_RETRYABLE transport_pending and never
// resent; a duplicate delivery repeats that answer. A fresh miss alone sends
// nothing (sync_cloud_valve_test.go covers the authorized send).
func TestSyncPendingDispatchBound(t *testing.T) {
	h := newBoundRig(t)
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	var published []string
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		published = append(published, topic+" "+string(payload))
		return nil
	}}
	radio := transportTables(t, h.b, true, "valve_actuation_expectations")
	poll := h.poll(cycleAnswer(200, "["+boundInput+"]"))
	if len(poll.sources) != 1 || poll.sources[0].Get("payload").Get("duration_seconds").MustString() != "300" {
		t.Fatal("source envelope")
	}
	for i := 0; i < 2; i++ {
		if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
			t.Fatal(err)
		}
	}
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "FAILED_RETRYABLE transport_pending")
	if !reflect.DeepEqual(radio, transportTables(t, h.b, true, "valve_actuation_expectations")) {
		t.Fatal("radio state changed")
	}
	if len(published) != 2 || published[0] != published[1] || !strings.HasPrefix(published[0], "devices/"+jwrTestGateway+"/command_ack ") {
		t.Fatal(published)
	}
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM valve_actuation_expectations WHERE command_id='9'",
		"DELETE FROM command_ack_outbox WHERE command_id='9'")
	// A fresh miss alone sends nothing: without the actuators app the
	// encoder answers FAILED before any reservation, as 0.9 does.
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
	radio = transportTables(t, h.b, true, "valve_actuation_expectations")
	if err := h.b.dispatchPolled(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(radio, transportTables(t, h.b, true, "valve_actuation_expectations")) || len(published) != 3 {
		t.Fatal("a fresh miss sent", published)
	}
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL",
		"FAILED_RETRYABLE Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink")
}
