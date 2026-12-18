package main

import (
	"database/sql"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The recorder models atomic receipt replacement, nullable UCI options and
// one restart request per operation. No file or process adapter exists.
type unlinkRecorder struct {
	config  accountMQTT
	journal *accountJournal
	queued  bool
	name    string
	request jsvalue.Value
	fail    string
	calls   []string
}

func (f *unlinkRecorder) step(name string) error {
	f.calls = append(f.calls, name)
	if f.fail == name {
		f.fail = ""
		return errors.New("private fixture detail")
	}
	return nil
}
func (f *unlinkRecorder) readConfig() (accountMQTT, error) { return f.config, f.step("read") }
func (f *unlinkRecorder) writeConfig(v accountMQTT) error {
	f.config = v
	if f.fail == "mismatch" {
		f.fail = ""
		f.config.host = sql.NullString{}
	}
	return f.step("write")
}
func (f *unlinkRecorder) loadJournal() (*accountJournal, error) {
	if f.journal == nil {
		return nil, nil
	}
	j := *f.journal
	return &j, f.step("load")
}
func (f *unlinkRecorder) saveJournal(j accountJournal) error {
	step := "save"
	if j.restartPending {
		step = "stamp"
	}
	if err := f.step(step); err != nil {
		return err
	}
	f.journal = &j
	return nil
}
func (f *unlinkRecorder) removeJournal() error {
	if err := f.step("remove"); err != nil {
		return err
	}
	f.journal = nil
	return nil
}
func (f *unlinkRecorder) syncDatabase() error { return f.step("sync") }
func (f *unlinkRecorder) restartQueued() bool { return f.queued }
func (f *unlinkRecorder) publishRestart(name string, v jsvalue.Value) error {
	if err := f.step("publish"); err != nil {
		return err
	}
	f.name, f.request, f.queued = name, v, true
	return nil
}

func unlinkFixture(t *testing.T) (*cycleRig, *unlinkRecorder) {
	t.Helper()
	h := newCycleRig(t)
	h.seed("retained")
	historyRun(t, h.b,
		`UPDATE users SET auth_mode='server',server_username='remote',server_password_hash='synthetic',server_offline_verifier='synthetic',
 server_offline_verifier_version=2,server_linked_at='a',server_url='https://cloud.invalid',server_sync_token='synthetic',
 server_sync_token_expires_at=123,cloud_user_id=42,last_auth_sync_at='a',last_auth_sync_status='ok',last_auth_sync_error='old'`,
		`UPDATE sync_link_state SET peer_capabilities_json='[]',peer_capabilities_request_id='n',peer_capabilities_context_json='{}',link_attempt_json='{}'`,
		`INSERT INTO sync_link_state(peer_node,linked,updated_at) VALUES('other',1,'a')`,
		`INSERT INTO sync_history_dirty_keys(peer_node,table_name,row_key,changed_at) VALUES('cloud','device_data','1','a'),('other','device_data','1','a')`)
	f := &unlinkRecorder{config: accountMQTT{host: sql.NullString{String: "cloud.invalid", Valid: true}, password: sql.NullString{String: "synthetic", Valid: true}}}
	h.b.accountChanges = &accountChanges{io: f, now: func() time.Time { return h.now }, operationID: func() string { return "op1" }}
	return h, f
}

func (h *cycleRig) unlink(token string, status int) jsvalue.Value {
	h.t.Helper()
	return h.request(h.t, "DELETE", accountLinkPath, token, "", status)
}

func TestAccountUnlinkGuard(t *testing.T) {
	h, f := unlinkFixture(t)
	seam := h.b.accountChanges
	h.b.accountChanges = nil
	for _, method := range []string{"DELETE", "OPTIONS"} {
		if w := historyPreferenceRequest(h.b, method, accountLinkPath, h.admin, "", ""); w.Code != 404 {
			t.Fatal(method, w.Code)
		}
	}
	h.b.accountChanges = seam
	w := historyPreferenceRequest(h.b, "OPTIONS", accountLinkPath, "", "", "")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,DELETE,OPTIONS" ||
		w.Header().Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
		t.Fatal(w.Code, w.Header())
	}
	if w := historyPreferenceRequest(h.b, "POST", accountLinkPath, h.admin, "", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	h.unlink("", 401)
	h.unlink("Bearer malformed", 401)
	jwrWant(t, h.unlink(h.collab, 403), `{"message":"Forbidden","code":"forbidden"}`)
	h.b.historyExec(t, "UPDATE users SET disabled_at='a' WHERE id=1")
	h.unlink(h.admin, 401)
	if len(f.calls) != 0 {
		t.Fatal("configuration touched before authorization")
	}
}

func TestAccountUnlinkLegacy(t *testing.T) {
	h, f := unlinkFixture(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.unlink(h.collab, 403)
	h.b.historyExec(t, "UPDATE users SET disabled_at='a' WHERE id=1")
	h.b.historyExec(t, "UPDATE users SET role='viewer' WHERE id=2")
	h.unlink(h.collab, 403)
	h.b.historyExec(t, "UPDATE users SET role='researcher',server_url=' ' WHERE id=2")
	h.unlink(h.collab, 403)
	if len(f.calls) != 0 {
		t.Fatal("legacy refusal wrote config")
	}
	h.b.historyExec(t, "UPDATE users SET server_url='https://cloud.invalid' WHERE id=2")
	jwrWant(t, h.request(t, "GET", diagLink, h.collab, "", 200), "true", "canUnlink")
	h.unlink(h.collab, 200)
	jwrWant(t, h.request(t, "GET", diagLink, h.collab, "", 200), "false", "canUnlink")
	h.check("SELECT count(*) FROM users WHERE auth_mode='server'", "0")
}

func TestAccountUnlinkGateway(t *testing.T) {
	h, f := unlinkFixture(t)
	jwrWant(t, h.request(t, "GET", diagLink, h.admin, "", 200), "true", "gatewayLinked")
	jwrWant(t, h.unlink(h.admin, 200), `{"success":true}`)
	h.check(`SELECT count(*) FROM users WHERE auth_mode='local' AND password_hash='synthetic-unused' AND server_username IS NULL
 AND server_password_hash IS NULL AND server_offline_verifier IS NULL AND server_offline_verifier_version=0
 AND server_linked_at IS NULL AND server_url IS NULL AND server_sync_token IS NULL AND server_sync_token_expires_at IS NULL
 AND cloud_user_id IS NULL AND last_auth_sync_at IS NULL AND last_auth_sync_status IS NULL AND last_auth_sync_error IS NULL`, "2")
	h.check(`SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=0 AND server_url IS NULL AND cloud_user_id IS NULL
 AND gateway_device_eui IS NULL AND peer_capabilities_json IS NULL AND peer_capabilities_context_json IS NULL
 AND peer_capabilities_request_id IS NULL AND link_attempt_json IS NULL AND updated_at='2026-01-02T12:00:00.000Z'
 AND installation_uuid=(SELECT installation_uuid FROM installation_identity)`, "1")
	h.check("SELECT linked FROM sync_link_state WHERE peer_node='other'", "1")
	h.check("SELECT group_concat(peer_node) FROM sync_history_dirty_keys", "other")
	h.check("SELECT group_concat(event_uuid) FROM sync_outbox", "retained")
	h.run(cfTransport(cycleUnexpected))
	status := h.request(t, "GET", diagLink, h.admin, "", 200)
	for _, key := range []string{"linked", "gatewayLinked", "linkedAuthPackageValid"} {
		jwrWant(t, status, "false", key)
	}
	jwrWant(t, status, "true", "canUnlink")
	jwrWant(t, h.state(), "true", "gatewayIdentity", "restartPending")
	empty := sql.NullString{Valid: true}
	if f.config != (accountMQTT{empty, empty, empty, empty}) || f.journal != nil || f.name != "account_unlink-6f7031.json" {
		t.Fatal("bad config or restart")
	}
	jwrWant(t, f.request, `{"reason":"account_unlink","delaySeconds":2,"requestedAtEpoch":1767355200}`)
	if got := strings.Join(f.calls, ","); got != "read,save,write,read,sync,stamp,load,write,read,sync,publish,remove" {
		t.Fatal(got)
	}
}

func TestAccountUnlinkLocalAdmin(t *testing.T) {
	h, _ := unlinkFixture(t)
	h.b.historyExec(t, "UPDATE users SET auth_mode='local',server_url=NULL WHERE id=1")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.unlink(h.admin, 200)
	h.check("SELECT count(*) FROM users WHERE server_sync_token IS NOT NULL", "0")
}

func TestAccountUnlinkBusy(t *testing.T) {
	h, f := unlinkFixture(t)
	a := h.b.accountChanges
	a.active.Store(true)
	jwrWant(t, h.state(), "true", "gatewayIdentity", "restartPending")
	jwrWant(t, h.unlink(h.admin, 409), `"link_in_progress"`, "reason")
	a.active.Store(false)
	f.queued = true
	jwrWant(t, h.unlink(h.admin, 503), "false", "applied")
	if len(f.calls) != 0 {
		t.Fatal("changed while queued")
	}
	f.queued = false
	h.unlink(h.admin, 200)
	jwrWant(t, h.unlink(h.admin, 503), `"account_restart_queued"`, "reason")
}

func TestAccountUnlinkConfig(t *testing.T) {
	h, f := unlinkFixture(t)
	before := f.config
	for _, step := range []string{"read", "save", "write", "mismatch"} {
		f.fail = step
		result := h.unlink(h.admin, 500)
		if strings.Contains(rainJSON(result), "private fixture detail") || f.journal != nil || f.config != before || f.queued || f.fail != "" {
			t.Fatal(step)
		}
		h.check("SELECT count(*) FROM users WHERE auth_mode='server'", "2")
		h.check("SELECT linked FROM sync_link_state WHERE peer_node='cloud'", "1")
		h.check("SELECT count(*) FROM sync_history_dirty_keys", "2")
	}
	h.unlink(h.admin, 200)
}

func TestAccountUnlinkRollback(t *testing.T) {
	h, f := unlinkFixture(t)
	before := f.config
	h.b.historyExec(t, `CREATE TRIGGER unlink_abort BEFORE DELETE ON sync_history_dirty_keys BEGIN SELECT RAISE(ABORT,'stop'); END`)
	h.unlink(h.admin, 500)
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic'", "2")
	h.check("SELECT linked FROM sync_link_state WHERE peer_node='cloud'", "1")
	if f.config != before || f.queued || f.journal != nil {
		t.Fatal("rollback failed")
	}
	f.fail = "write"
	jwrWant(t, h.unlink(h.admin, 503), `"link_recovery_required"`, "reason")
	if f.journal == nil {
		t.Fatal("lost recovery journal")
	}
	h.b.historyExec(t, "DROP TRIGGER unlink_abort")
	jwrWant(t, h.unlink(h.admin, 503), "false", "applied")
	if f.config != before || !f.queued || f.journal != nil {
		t.Fatal("did not restore prior config on retry")
	}
}

func TestAccountUnlinkCommitFailure(t *testing.T) {
	h, f := unlinkFixture(t)
	before := f.config
	historyRun(t, h.b, `CREATE TABLE unlink_fault(ref INTEGER REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED)`,
		`CREATE TRIGGER unlink_commit AFTER UPDATE OF linked ON sync_link_state BEGIN INSERT INTO unlink_fault VALUES(-1); END`)
	h.unlink(h.admin, 500)
	if f.config != before || f.journal != nil || f.queued || !strings.Contains(strings.Join(f.calls, ","), "write,read,load,write,read") {
		t.Fatal(f.calls)
	}
	h.check("SELECT count(*) FROM sync_history_dirty_keys", "2")
	h.check("SELECT count(*) FROM users WHERE auth_mode='server'", "2")
}

func TestAccountUnlinkRestart(t *testing.T) {
	for _, step := range []string{"sync", "stamp", "publish", "remove"} {
		h, f := unlinkFixture(t)
		f.fail = step
		response := h.unlink(h.admin, 503)
		jwrWant(t, response, "true", "applied")
		jwrWant(t, response, `"account_restart_pending"`, "reason")
		h.check("SELECT linked FROM sync_link_state WHERE peer_node='cloud'", "0")
		if f.journal == nil || f.journal.restartPending != (step == "publish" || step == "remove") {
			t.Fatal(step)
		}
		jwrWant(t, h.state(), "true", "gatewayIdentity", "restartPending")
		h.now = h.now.Add(time.Minute)
		h.unlink(h.admin, 200)
		h.check("SELECT updated_at FROM sync_link_state WHERE peer_node='cloud'", "2026-01-02T12:00:00.000Z")
		if !f.queued || f.journal != nil || f.name != "account_unlink-6f7031.json" {
			t.Fatal(step)
		}
	}
}

func TestAccountUnlinkRecoveryFence(t *testing.T) {
	h, f := unlinkFixture(t)
	f.fail = "publish"
	h.unlink(h.admin, 503)
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=1 WHERE peer_node='cloud'")
	jwrWant(t, h.unlink(h.admin, 500), `"Account restart recovery context changed; keeping its receipt"`, "message")
	if f.journal == nil || f.queued {
		t.Fatal("mismatched recovery")
	}
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'")
	h.b.historyExec(t, "UPDATE users SET role='admin' WHERE id=2")
	jwrWant(t, h.unlink(h.collab, 503), "true", "applied")
	if !f.queued || f.journal != nil {
		t.Fatal("prior operation restart missing")
	}
}

func TestAccountUnlinkReaders(t *testing.T) {
	h, _ := unlinkFixture(t)
	a := h.b.accountChanges
	// Concurrent status probes must see an idle gateway, even while
	// another reader holds the journal lock.
	a.ioMu.Lock()
	results := make(chan bool, 8)
	for range cap(results) {
		go func() { results <- a.restartPending() }()
	}
	runtime.Gosched()
	a.ioMu.Unlock()
	for range cap(results) {
		if <-results {
			t.Fatal("idle reader reported a restart")
		}
	}
	jwrWant(t, h.state(), "false", "gatewayIdentity", "restartPending")

	// Simulate a slow journal read. DELETE must claim the operation and
	// wait for the reader, while only another mutation sees a conflict.
	a.ioMu.Lock()
	done := make(chan int, 1)
	go func() { done <- historyPreferenceRequest(h.b, "DELETE", accountLinkPath, h.admin, "", "").Code }()
	for !a.active.Load() && len(done) == 0 {
		runtime.Gosched()
	}
	claimed := a.active.Load()
	a.ioMu.Unlock()
	if status := <-done; !claimed || status != 200 || a.active.Load() {
		t.Fatal("writer claim", claimed, status)
	}
}
