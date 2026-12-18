package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func recoveryFixture(t *testing.T, ids string) *cycleRig {
	t.Helper()
	h := newCycleRig(t)
	h.b.recoveryNow = func() time.Time { return h.now }
	h.seed(ids)
	h.b.historyExec(t, `UPDATE sync_outbox SET gateway_device_eui='A840410000000001',rejected_at='2026-01-01',rejection_reason='missing owner',
 rejection_code='ownership_precondition_missing',rejection_class='REPAIRABLE',retry_count=4,last_retryable_failure_at='2099-01-01'`)
	return h
}

func recoveryProof(id string) string {
	return fmt.Sprintf(`{"request":{"eventUuid":"%[1]s","expectedGatewayEui":" a840410000000001 ","expectedReason":"ownership_precondition_missing"},"response":{"eventUuid":"%[1]s","outcome":"APPLIED","reason":null,"attemptedAt":"2026-01-01T12:00:00.000Z","replayAttemptCount":1}}`, id)
}

func recoveryBody(ids ...string) string {
	var keys, proofs []string
	for _, id := range ids {
		keys = append(keys, fmt.Sprintf("%q", id))
		proofs = append(proofs, recoveryProof(id))
	}
	return `{"execute":true,"eventUuids":[` + strings.Join(keys, ",") + `],"receipts":[` + strings.Join(proofs, ",") + `]}`
}

func (h *cycleRig) recoverRequest(body string, status int) jsvalue.Value {
	h.t.Helper()
	return h.request(h.t, "POST", recoveryPath, h.admin, body, status)
}

func TestSyncRecoveryGuard(t *testing.T) {
	h := recoveryFixture(t, "a")
	body := recoveryBody("a")
	h.b.recoveryNow = nil
	for _, method := range []string{"POST", "OPTIONS"} {
		if w := historyPreferenceRequest(h.b, method, recoveryPath, h.admin, "application/json", body); w.Code != 404 {
			t.Fatal(method, w.Code)
		}
	}
	h.b.recoveryNow = func() time.Time { return h.now }
	for _, token := range []string{"", "Bearer malformed"} {
		h.request(t, "POST", recoveryPath, token, body, 401)
	}
	jwrWant(t, h.request(t, "POST", recoveryPath, h.collab, body, 403), `{"message":"Forbidden"}`)
	h.b.historyExec(t, "UPDATE users SET role='researcher' WHERE id=1")
	h.recoverRequest(body, 403)
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "0")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.request(t, "POST", recoveryPath, h.collab, body, 200)
	h.check("SELECT actor FROM sync_outbox_recovery_audit", "collab")
}

func TestSyncRecoverySelection(t *testing.T) {
	h := recoveryFixture(t, "a")
	for _, tc := range [][2]string{
		{`{"dryRun":false,"execute":1}`, "execute must be true when dryRun is false"},
		{`[]`, "at least one exact event UUID is required"},
		{`{"eventUuids":[` + strings.Repeat(`"a",`, 100) + `"a"]}`, "at most 100 event UUIDs may be supplied"},
		{`{"eventUuids":["a"," a "]}`, "duplicate event UUID: a"},
		{`{"eventUuids":["a*"]}`, "invalid exact event UUID: a*"},
		{`{"eventUuids":[null]}`, "invalid exact event UUID: <empty>"},
		{`{"eventUuids":["a"]}`, "receipts must be an array of complete receipt objects"},
		{`{"eventUuids":["a"],"receipts":[` + recoveryProof("a") + "," + recoveryProof("a") + "]}", "receipts must contain one complete receipt per selected event UUID"},
		{`{"eventUuids":["a"],"receipts":[` + recoveryProof("b") + "]}", "receipts must exactly cover the selected event UUIDs"},
		{recoveryBody("b"), "event UUID not found: b"},
	} {
		if got := h.recoverRequest(tc[0], 400).Get("message").MustString(); got != tc[1] {
			t.Fatalf("got %s want %s", got, tc[1])
		}
	}
	h.check("SELECT recovery_generation FROM sync_outbox", "0")
}

func TestSyncRecoveryDryRun(t *testing.T) {
	h := recoveryFixture(t, "a b")
	for _, prefix := range []string{"", `"execute":"true",`, `"dryRun":true,`} {
		body := "{" + prefix + `"event_uuids":[" b ","a"],"receipts":[` + recoveryProof("a") + "," + recoveryProof("b") + "]}"
		jwrWant(t, h.recoverRequest(body, 200), `{"dryRun":true,"execute":false,"selected":2,"changed":0,"rows":[{"eventUuid":"b","generationBefore":0,"eligible":true},{"eventUuid":"a","generationBefore":0,"eligible":true}]}`)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE rejected_at IS NOT NULL AND retry_count=4 AND recovery_generation=0", "2")
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "0")
}

func TestSyncRecoveryReceipt(t *testing.T) {
	h := recoveryFixture(t, "a")
	for _, pair := range [][2]string{
		{`"response":{`, `"response":null,"other":{`},
		{`"eventUuid":"a"`, `"eventUuid":" a "`},
		{`"a","outcome"`, `"b","outcome"`},
		{"a840410000000001", "other"}, {"ownership_precondition_missing", "parent_missing"}, {"APPLIED", "FAILED"},
		{`"reason":null,`, ""}, {`"reason":null`, `"reason":" "`},
		{"2026-01-01T12:00:00.000Z", "2026-01-01"}, {"2026-01-01T12:00:00.000Z", "2026-13-01T12:00:00Z"},
		{`"replayAttemptCount":1`, `"replayAttemptCount":-1`}, {`"replayAttemptCount":1`, `"replayAttemptCount":1.5`},
		{`"replayAttemptCount":1`, `"replayAttemptCount":9007199254740992`},
	} {
		h.recoverRequest(strings.Replace(recoveryBody("a"), pair[0], pair[1], 1), 400)
	}
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "0")
	h.check("SELECT recovery_generation FROM sync_outbox", "0")
}

func TestSyncRecoveryRowGuards(t *testing.T) {
	h := recoveryFixture(t, "a")
	for _, set := range []string{"delivered_at='done'", "rejected_at=NULL", "rejection_code='other'", "rejection_class='PERMANENT'", "recovery_generation=1", "gateway_device_eui=NULL", "op=' '", "aggregate_key=x'61'", "sync_version=-1", "sync_version='x'", "payload_json=''", "payload_json='{'", "payload_json='[]'"} {
		h.b.historyExec(t, "UPDATE sync_outbox SET "+set)
		h.recoverRequest(recoveryBody("a"), 400)
		h.b.historyExec(t, `UPDATE sync_outbox SET delivered_at=NULL,rejected_at='a',rejection_code='ownership_precondition_missing',rejection_class='REPAIRABLE',recovery_generation=0,gateway_device_eui='A840410000000001',op='UPSERT',aggregate_key='key',sync_version=2,payload_json='{}'`)
	}
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "0")
}

func TestSyncRecoveryAudit(t *testing.T) {
	h := recoveryFixture(t, "a b")
	h.b.historyExec(t, `UPDATE sync_outbox SET aggregate_type='SAMPLE',occurred_at='2026-01-01T00:00:00Z',payload_json='{"z":"a840410000000001","a":[{"2":false,"10":1e-7},null]}' WHERE event_uuid='a'`)
	aliases := strings.NewReplacer(`"request"`, `"cloudReplayRequest"`, `"response"`, `"cloudReplayResponse"`, "APPLIED", "ALREADY_APPLIED")
	jwrWant(t, h.recoverRequest(aliases.Replace(recoveryBody("a", "b")), 200), `{"dryRun":false,"execute":true,"selected":2,"changed":2,"rows":[{"eventUuid":"a","generationBefore":0,"eligible":true},{"eventUuid":"b","generationBefore":0,"eligible":true}]}`)
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit WHERE generation=1 AND actor='farmer' AND attempted_at='2026-01-02T12:00:00.000Z' AND previous_rejection_code='ownership_precondition_missing' AND previous_rejection_class='REPAIRABLE' AND previous_rejection_reason='missing owner'", "2")
	h.check("SELECT receipt_json FROM sync_outbox_recovery_audit WHERE event_uuid='a'", aliases.Replace(recoveryProof("a")))
	h.check("SELECT envelope_sha256 FROM sync_outbox_recovery_audit WHERE event_uuid='a'", "ba852a3c5a3cdf2d6ce2f47fc1d693091b53d0af5a8282405c5e1c8abbf7212b")
	h.check("SELECT count(*) FROM sync_outbox WHERE recovery_generation=1 AND retry_count=0 AND rejected_at IS NULL AND rejection_reason IS NULL AND rejection_code IS NULL AND rejection_class IS NULL AND last_retryable_failure_at IS NULL AND delivered_at IS NULL", "2")
}

func TestSyncRecoveryRollback(t *testing.T) {
	h := recoveryFixture(t, "a b")
	h.b.historyExec(t, `CREATE TRIGGER lose_second BEFORE UPDATE ON sync_outbox WHEN OLD.event_uuid='b' BEGIN SELECT RAISE(IGNORE); END`)
	jwrWant(t, h.recoverRequest(recoveryBody("a", "b"), 400), `"event changed while recovery was running: b"`, "message")
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "0")
	h.b.historyExec(t, "DROP TRIGGER lose_second")
	h.b.historyExec(t, `INSERT INTO sync_outbox_recovery_audit(event_uuid,generation,actor,attempted_at,envelope_sha256,receipt_json) VALUES ('b',1,'prior','a','hash','{}')`)
	h.recoverRequest(recoveryBody("a", "b"), 400)
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "1")
	h.check("SELECT count(*) FROM sync_outbox WHERE rejected_at IS NOT NULL AND recovery_generation=0 AND retry_count=4", "2")
}

func TestSyncRecoveryRedelivery(t *testing.T) {
	h := recoveryFixture(t, "a b")
	jwrWant(t, h.state(), "2", "rejectedOutboxCount")
	h.run(cfTransport(cycleUnexpected))
	h.recoverRequest(recoveryBody("a"), 200)
	h.recoverRequest(recoveryBody("a"), 400)
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	jwrWant(t, h.state(), "1", "rejectedOutboxCount")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 || events[0].Get("eventUuid").MustString() != "a" {
			t.Fatal("unexpected batch")
		}
		return cycleReply(200, cycleOne), nil
	}))
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL AND recovery_generation=1", "1")
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "1")
}

func TestSyncRecoveryOnce(t *testing.T) {
	h := recoveryFixture(t, "a")
	h.recoverRequest(recoveryBody("a"), 200)
	h.run(cycleAnswer(200, `{"results":[{"eventUuid":"a","status":"REJECTED","reason":"again","rejectionCode":"ownership_precondition_missing","rejectionClass":"REPAIRABLE"}]}`))
	jwrWant(t, h.recoverRequest(recoveryBody("a"), 400), `"event a has already consumed recovery generation 1"`, "message")
	h.check("SELECT count(*) FROM sync_outbox_recovery_audit", "1")
	h.check("SELECT count(*) FROM sync_outbox WHERE rejected_at IS NOT NULL AND recovery_generation=1", "1")
}
