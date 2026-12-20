package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"osi-edge/internal/jsvalue"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (h *cycleRig) commandClock() time.Time { return h.now }
func (h *cycleRig) poll(tr http.RoundTripper) commandPollResult {
	h.t.Helper()
	r, err := h.b.runCommandPoll(h.t.Context(), tr, h.commandClock, jsvalue.Value{})
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}
func (h *cycleRig) flushAcks(tr http.RoundTripper) outboxResult {
	h.t.Helper()
	r, err := h.b.runCommandAcks(h.t.Context(), tr, h.commandClock, jsvalue.Value{})
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}
func (h *cycleRig) queueAck(id, raw string, retries int) {
	h.t.Helper()
	_, err := h.b.db.Exec(`INSERT INTO command_ack_outbox(command_id,payload_json,created_at,retry_count) VALUES(?,?,'2026-01-01',?)`, id, raw, retries)
	if err != nil {
		h.t.Fatal(err)
	}
}

const cmdAckA = `{"commandId":"a","status":"ACKED"}`
const cmdAckOK = `{"results":[` + cmdAckA + `]}`
const cmdPending = `[{"command_id":0,"command_type":" set_name ","eventUuid":"ev","actor_user_uuid":"actor","leaseGrantedAt":"at","effect_key":"effect","payload":{"commandId":99,"commandType":"WORK_REQUEST_STATUS","leaseGrantedAt":"other","effectKey":"spoof","data":true}},{"commandId":"b","commandType":" work_request_status ","payload":[]},{"commandId":"c","payload":{"action":"work_request_status"}}]`

func TestSyncCommandPollHandoff(t *testing.T) {
	h := refreshRig(t)
	h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
	base := cfServer + "/api/v1/sync/gateways/" + jwrTestGateway
	for _, raw := range []string{cmdPending, `{"commands":` + cmdPending + `}`} {
		r := h.poll(cfTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" || req.URL.String() != base+"/pending-commands?limit=50" || req.Body != nil || req.Header.Get("X-OSI-Sync-Protocol") != "2" || req.Header.Get("Authorization") != "Bearer synthetic-rotated" {
				t.Fatal("poll request")
			}
			return cycleReply(200, raw), nil
		}))
		if len(r.normal) != 1 || len(r.workStatus) != 2 {
			t.Fatal("handoff split")
		}
		v := r.normal[0]
		jwrWant(t, v, "0", "commandId")
		jwrWant(t, v, "0", "command_id")
		jwrWant(t, v, `"SET_NAME"`, "command_type")
		jwrWant(t, v, `"effect"`, "effectKey")
		jwrWant(t, v, `"at"`, "leaseGrantedAt")
		jwrWant(t, v, `"actor"`, "_pendingCommandEnvelope", "actorUserUuid")
		jwrWant(t, v, "99", "_pendingCommandEnvelope", "payload", "commandId")
		jwrWant(t, r.workStatus[0], "{}", "_pendingCommandEnvelope", "payload")
		jwrWant(t, r.workStatus[1], `"c"`, "commandId")
		jwrWant(t, h.state(), "3", "lastPendingCommandCount")
		jwrWant(t, h.state(), `"2026-01-02T12:00:00.000Z"`, "lastPendingCommandPollSuccessAt")
	}
	for _, table := range []string{"sync_inbox", "applied_commands", "command_ack_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	h.queueAck("a", cmdAckA, 0)
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != base+"/command-acks" || req.Header.Get("X-OSI-Sync-Protocol") != "2" || req.Header.Get("Authorization") != "Bearer synthetic-rotated" || jwrJSON(t, cycleBody(t, req)) != `{"acks":[`+cmdAckA+`]}` {
			t.Fatal("ACK request")
		}
		return cycleReply(200, cmdAckOK), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	h.flushAcks(cfTransport(cycleUnexpected))
}

func cmdOffline(*http.Request) (*http.Response, error) { return nil, errors.New("private-detail") }

func TestSyncCommandPollFailures(t *testing.T) {
	h := refreshRig(t)
	h.poll(cycleAnswer(200, cmdPending))
	for _, tr := range []cfTransport{cycleAnswer(401, cmdPending), cycleAnswer(403, "private-detail"), cycleAnswer(503, ""), cmdOffline, cycleAnswer(200, "{"), cycleAnswer(200, `{"commands":{}}`), cycleAnswer(200, `[{},null]`)} {
		r := h.poll(tr)
		if len(r.normal)+len(r.workStatus) != 0 {
			t.Fatal("unexpected handoff")
		}
		state := h.state()
		jwrWant(t, state, `"pending-commands"`, "lastError", "source")
		jwrWant(t, state, "3", "lastPendingCommandCount")
		if strings.Contains(jwrJSON(t, state), "private-detail") {
			t.Fatal("leaked remote detail")
		}
	}
	h.poll(cycleAnswer(200, "[]"))
	jwrWant(t, h.state(), "0", "lastPendingCommandCount")
	jwrWant(t, h.state(), "null", "lastError")
}

func TestSyncCommandAckMixed(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 0)
	h.queueAck("a", cmdAckA, 0)
	for _, key := range []string{"b", "c", "d", "e", "f", "g", "h"} {
		h.queueAck(key, `{"commandId":"`+key+`"}`, 0)
	}
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		acks := cycleBody(t, req).Get("acks").List
		if len(acks) != 8 || jwrJSON(t, acks[0]) != cmdAckA {
			t.Fatal("duplicate correlation")
		}
		return cycleReply(201, `{"results":[{"commandId":"a","status":"pending"},{"commandId":"c","status":"UNKNOWN_RESULT"},{"commandId":"d","terminal":true},{"commandId":"e","terminal":"true","status":"ERROR"},{"commandId":"f","status":"ACKED"},{"commandId":"f","status":"NACKED"},{"commandId":"g","status":"LEASE_MISMATCH"},{"commandId":"h","status":"STALE"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL AND last_error IS NULL", "4")
	for key, want := range map[string]string{"b": "missing_result_entry", "e": "ERROR", "f": "AMBIGUOUS_RESULT", "g": "LEASE_MISMATCH"} {
		h.check("SELECT last_error FROM command_ack_outbox WHERE retry_count=1 AND delivered_at IS NULL AND command_id='"+key+"'", want)
	}
	h.check("SELECT last_error FROM command_ack_outbox WHERE command_id='c' AND delivered_at IS NOT NULL", "dead_letter: UNKNOWN_RESULT")
	h.poll(cycleAnswer(200, "[]"))
	jwrWant(t, h.state(), `"commandAck"`, "lastError", "source")
}

func TestSyncCommandAckBatchLimit(t *testing.T) {
	h := refreshRig(t)
	for i := 0; i < 51; i++ {
		key := fmt.Sprint(i)
		h.queueAck(key, `{"commandId":"`+key+`"}`, 0)
	}
	h.b.historyExec(t, "UPDATE command_ack_outbox SET created_at='2025-01-01' WHERE command_id='50'")
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		list := cycleBody(t, req).Get("acks").List
		if len(list) != 50 {
			t.Fatal(len(list))
		}
		jwrWant(t, list[0], `"50"`, "commandId")
		jwrWant(t, list[49], `"48"`, "commandId")
		return cycleReply(422, "{}"), nil
	}))
	h.check("SELECT command_id FROM command_ack_outbox WHERE delivered_at IS NULL", "49")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE last_error LIKE 'dead_letter: http 422%' AND retry_count=0", "50")
}

func TestSyncCommandAckConflict(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("bad", "{", 0)
	h.queueAck("a", cmdAckA, 19)
	h.queueAck("a", " "+cmdAckA, 0)
	h.flushAcks(cfTransport(cycleUnexpected))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL AND retry_count=20", "1")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE last_error LIKE 'conflicting_local_acks:%' AND retry_count=1", "1")
	h.check("SELECT retry_count FROM command_ack_outbox WHERE command_id='bad'", "0")
	jwrWant(t, h.state(), `"commandAck"`, "lastError", "source")
}

func TestSyncCommandAckFailures(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 18)
	for _, tr := range []cfTransport{cmdOffline, cycleAnswer(401, cmdAckOK), cycleAnswer(403, cmdAckOK), cycleAnswer(429, ""), cycleAnswer(500, "private-detail")} {
		h.flushAcks(tr)
		h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL AND retry_count=18 AND last_error LIKE 'transport:%' AND last_error NOT LIKE '%private-detail%'", "1")
	}
	h.flushAcks(cycleAnswer(200, "{"))
	h.check("SELECT retry_count FROM command_ack_outbox WHERE delivered_at IS NULL", "19")
	h.flushAcks(cycleAnswer(200, `{"results":[{"commandId":"a","status":"RETRYABLE"}]}`))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL AND retry_count=20 AND last_error LIKE 'dead_letter: retry_cap_exceeded%'", "1")
}

func TestSyncCommandAckRollback(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 0)
	h.queueAck("a", cmdAckA, 0)
	h.b.historyExec(t, `CREATE TRIGGER fail_second BEFORE UPDATE ON command_ack_outbox WHEN OLD.id=(SELECT max(id) FROM command_ack_outbox) BEGIN SELECT RAISE(ABORT,'forced'); END`)
	_, err := h.b.runCommandAcks(t.Context(), cycleAnswer(400, "{}"), h.commandClock, jsvalue.Value{})
	if err == nil {
		t.Fatal("expected rollback")
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL AND last_error IS NULL", "2")
	jwrWant(t, h.state(), "null", "lastError")
	h.b.historyExec(t, "DROP TRIGGER fail_second")
	h.flushAcks(cycleAnswer(200, cmdAckOK))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "2")
}

func TestSyncCommandGates(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 0)
	skip := func() {
		h.poll(cfTransport(cycleUnexpected))
		h.flushAcks(cfTransport(cycleUnexpected))
	}
	h.poll(nil)
	h.flushAcks(nil)
	for _, key := range []string{"DEVICE_EUI", "DEVICE_EUI_CONFIDENCE", "DEVICE_MQTT_PASSWORD"} {
		old := os.Getenv(key)
		t.Setenv(key, "")
		skip()
		t.Setenv(key, old)
	}
	marker := imagePath(statsRestartPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	skip()
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	skip()
	h.check("SELECT retry_count FROM command_ack_outbox", "0")
}

func TestSyncCommandPeerChange(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 0)
	r := h.poll(cfTransport(func(*http.Request) (*http.Response, error) {
		h.b.historyExec(t, "UPDATE users SET server_sync_token='synthetic-other' WHERE id=1")
		return cycleReply(200, cmdPending), nil
	}))
	if len(r.normal)+len(r.workStatus) != 0 {
		t.Fatal("foreign handoff")
	}
	jwrWant(t, h.state(), "null", "lastPendingCommandPollSuccessAt")
	h.flushAcks(cfTransport(func(*http.Request) (*http.Response, error) {
		h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
		return cycleReply(200, cmdAckOK), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL AND last_error IS NULL", "1")
}

func TestSyncCommandOverlap(t *testing.T) {
	h := refreshRig(t)
	h.queueAck("a", cmdAckA, 0)
	// No lease between the poll and the ACK flush: each timer excludes only
	// a second run of itself, and neither asks for an outbox follow-up.
	r := h.poll(cfTransport(func(*http.Request) (*http.Response, error) {
		if h.flushAcks(cycleAnswer(200, cmdAckOK)).followUp {
			t.Fatal("ACK flush asked for a follow-up")
		}
		return cycleReply(200, "[]"), nil
	}))
	if r.followUp {
		t.Fatal("poll asked for a follow-up")
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	// A poll during an ACK flush records its count, and the flush marks.
	h.queueAck("b", `{"commandId":"b","status":"ACKED"}`, 0)
	h.flushAcks(cfTransport(func(*http.Request) (*http.Response, error) {
		h.poll(cycleAnswer(200, cmdPending))
		return cycleReply(200, `{"results":[{"commandId":"b","status":"ACKED"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NULL", "0")
	jwrWant(t, h.state(), "3", "lastPendingCommandCount")
}
