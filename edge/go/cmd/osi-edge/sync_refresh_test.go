package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const refreshOK = `{"token":"synthetic-rotated","syncToken":"unused","syncTokenExpiresAt":1900000000000}`

func refreshRig(t *testing.T) *cycleRig {
	t.Helper()
	h := newCycleRig(t)
	h.b.historyExec(t, `UPDATE users SET auth_mode='server',cloud_user_id=42,server_sync_token_expires_at=NULL WHERE id=1`)
	return h
}

func (h *cycleRig) refresh(tr http.RoundTripper, prior jsvalue.Value) jsvalue.Value {
	h.t.Helper()
	result, err := h.b.runSyncTokenRefresh(h.t.Context(), tr, func() time.Time { return h.now }, prior)
	if err != nil {
		h.t.Fatal(err)
	}
	if result.followUp {
		h.t.Fatal("unexpected delivery follow-up")
	}
	return result.patch
}

func refreshHint(text string) string {
	return "synthetic." + base64.RawURLEncoding.EncodeToString([]byte(text)) + ".fixture"
}

func TestSyncTokenRefreshWindow(t *testing.T) {
	h := refreshRig(t)
	hourly := refreshHint(fmt.Sprintf(`{"iat":%d}`, h.now.Add(-time.Hour).Unix()))
	for i, c := range []struct {
		token     string
		remaining time.Duration
		due       bool
	}{
		{hourly, time.Hour + time.Millisecond, false}, {hourly, time.Hour, true},
		{cfToken, 84*time.Hour + time.Millisecond, false}, {cfToken, 84 * time.Hour, true},
		{"x.!.x", -time.Second, true}, {refreshHint(`{"iat":-2}`), 85 * time.Hour, false},
		{refreshHint(`{"iat":9999999999}`), 85 * time.Hour, false},
		{refreshHint(fmt.Sprintf(`{"iat":"%d"}`, h.now.Add(-100*time.Hour).Unix())), 100 * time.Hour, true},
	} {
		if _, err := h.b.db.Exec("UPDATE users SET server_sync_token=?,server_sync_token_expires_at=? WHERE id=1", c.token, h.now.Add(c.remaining).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		got := h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
		if got.Get("updatedAt").Truthy() != c.due {
			t.Fatalf("window %d", i)
		}
	}
}

func TestSyncTokenRefreshDelivery(t *testing.T) {
	h := refreshRig(t)
	h.seed("a")
	patch := h.refresh(cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != cfServer+"/auth/refresh-sync" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+cfToken || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-OSI-Sync-Protocol") != "" || jwrJSON(t, cycleBody(t, r)) != "{}" {
			t.Fatal("refresh request")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing deadline")
		}
		return cycleReply(200, refreshOK), nil
	}), refreshError(h.now, "prior", 401))
	jwrWant(t, patch, `"2026-01-02T12:00:00.000Z"`, "lastSyncTokenRefreshAt")
	jwrWant(t, patch, "null", "lastError")
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-rotated' AND server_sync_token_expires_at=1900000000000", "1")
	h.refresh(cfTransport(cycleUnexpected), patch)
	h.b.historyExec(t, "UPDATE users SET last_auth_sync_error='upstream echoed synthetic-rotated' WHERE id=1")
	state := h.state()
	jwrWant(t, state, "1", "pendingOutboxCount")
	jwrWant(t, state, "true", "linkedAuthStatus", "linked")
	jwrWant(t, state, `"[redacted]"`, "linkedAuthStatus", "lastAuthSyncError")
	for _, v := range []jsvalue.Value{state, patch, h.request(t, "GET", diagLink, h.admin, "", 200)} {
		s := jwrJSON(t, v)
		if strings.Contains(s, "synthetic-rotated") || strings.Contains(s, cfToken) {
			t.Fatal("credential in diagnostics")
		}
	}
	h.run(cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer synthetic-rotated" || strings.Contains(jwrJSON(t, cycleBody(t, r)), "synthetic-rotated") {
			t.Fatal("rotation not isolated to bearer")
		}
		return cycleReply(200, cycleOne), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncTokenRefreshExpiry(t *testing.T) {
	h := refreshRig(t)
	token := refreshHint(`{"exp":"1900000000"}`)
	prior := jsvalue.Obj(jsvalue.Property("lastError", jsvalue.Obj(jsvalue.Property("source", jsvalue.Str("other")))))
	p := h.refresh(cycleAnswer(201, `{"token":"","syncToken":" `+token+` "}`), prior)
	if p.Get("lastError").Kind != jsvalue.Undefined {
		t.Fatal("changed unrelated error")
	}
	h.check("SELECT server_sync_token_expires_at FROM users WHERE id=1", "1900000000000")
	h.b.historyExec(t, "UPDATE users SET server_sync_token_expires_at=1 WHERE id=1")
	h.refresh(cycleAnswer(200, `{"token":"opaque"}`), prior)
	h.check("SELECT count(*) FROM users WHERE server_sync_token='opaque' AND server_sync_token_expires_at IS NULL", "1")
}

func TestSyncTokenRefreshFailures(t *testing.T) {
	h := refreshRig(t)
	for _, code := range []int{401, 403, 429, 503} {
		patch := h.refresh(cycleAnswer(code, refreshOK), jsvalue.Value{})
		jwrWant(t, patch, fmt.Sprint(code), "lastError", "statusCode")
		jwrWant(t, patch, `"sync-token-refresh"`, "lastError", "source")
	}
	for _, tr := range []cfTransport{cycleAnswer(200, "{"), cycleAnswer(204, ""), cycleAnswer(200, `{"token":true}`), cycleAnswer(200, `{"token":" "}`), func(*http.Request) (*http.Response, error) { return nil, errors.New(cfToken) }} {
		p := h.refresh(tr, jsvalue.Value{})
		jwrWant(t, p, "null", "lastError", "statusCode")
		jwrWant(t, p, `"Sync token refresh returned no token"`, "lastError", "message")
		if strings.Contains(jwrJSON(t, p), cfToken) {
			t.Fatal("transport error leaked")
		}
	}
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-stored-token' AND server_sync_token_expires_at IS NULL", "1")
}

func TestSyncTokenRefreshRollback(t *testing.T) {
	h := refreshRig(t)
	h.b.historyExec(t, `CREATE TRIGGER refuse_refresh AFTER UPDATE OF server_sync_token ON users BEGIN SELECT RAISE(ABORT,'fixture failure'); END`)
	result, err := h.b.runSyncTokenRefresh(t.Context(), cycleAnswer(200, refreshOK), func() time.Time { return h.now }, jsvalue.Value{})
	p := result.patch
	if err == nil || p.Get("updatedAt").Truthy() {
		t.Fatal("failed update marked successful")
	}
	jwrWant(t, p, `"Sync token refresh store failed"`, "lastError", "message")
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-stored-token' AND server_sync_token_expires_at IS NULL", "1")
	h.b.historyExec(t, "DROP TRIGGER refuse_refresh")
	if !h.refresh(cycleAnswer(200, refreshOK), p).Get("updatedAt").Truthy() {
		t.Fatal("retry")
	}
}

func TestSyncTokenRefreshGates(t *testing.T) {
	h := refreshRig(t)
	skip := func() {
		t.Helper()
		if h.refresh(cfTransport(cycleUnexpected), jsvalue.Value{}).Kind != jsvalue.Undefined {
			t.Fatal("unexpected state")
		}
	}
	h.refresh(nil, jsvalue.Value{})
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
	for _, q := range []string{"UPDATE users SET auth_mode='local'", "UPDATE users SET auth_mode='server',server_sync_token=NULL", "UPDATE users SET server_sync_token='synthetic-stored-token',cloud_user_id=43", "UPDATE users SET cloud_user_id=42,server_url='https://other.invalid'", "UPDATE sync_link_state SET linked=0"} {
		h.b.historyExec(t, q)
		skip()
	}
	historyRun(t, h.b, "UPDATE users SET server_url='http://cloud.invalid' WHERE id=1", "UPDATE sync_link_state SET linked=1,server_url='http://cloud.invalid'")
	jwrWant(t, h.refresh(cfTransport(cycleUnexpected), jsvalue.Value{}), "null", "lastError", "statusCode")
}

func TestSyncTokenRefreshPeerChange(t *testing.T) {
	for _, q := range []string{
		"UPDATE sync_link_state SET linked=0",
		"UPDATE sync_link_state SET cloud_user_id='43'",
		"UPDATE users SET auth_mode='local',server_sync_token=NULL",
		"UPDATE users SET server_sync_token='replacement'",
		"UPDATE users SET server_sync_token_expires_at=1",
		"UPDATE users SET server_url='https://other.invalid'",
	} {
		h := refreshRig(t)
		p := h.refresh(cfTransport(func(*http.Request) (*http.Response, error) {
			h.b.historyExec(t, q)
			return cycleReply(200, refreshOK), nil
		}), jsvalue.Value{})
		if p.Kind != jsvalue.Undefined {
			t.Fatal("stale response")
		}
		h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-rotated' OR server_sync_token_expires_at=1900000000000", "0")
	}
}

// A bootstrap or flush captures a new peer request at any time. In 0.9 only
// the answer to an older bootstrap or flush is stale then, not a refresh.
func TestSyncTokenRefreshPeerRequest(t *testing.T) {
	h := refreshRig(t)
	h.refresh(cfTransport(func(*http.Request) (*http.Response, error) {
		h.run(cfTransport(cycleUnexpected))
		return cycleReply(200, refreshOK), nil
	}), jsvalue.Value{})
	h.check("SELECT count(*) FROM users WHERE server_sync_token='synthetic-rotated'", "1")
	h.check("SELECT count(*) FROM sync_link_state WHERE peer_capabilities_request_id IS NOT NULL", "1")
}

func TestSyncTokenRefreshNoLease(t *testing.T) {
	h := refreshRig(t)
	h.seed("a")
	clock := func() time.Time { return h.now }
	// In 0.9 only the outbox reads outboxFlushInFlightAt. A delivery during a
	// refresh runs at once and leaves the refresh no follow-up to hand back.
	result, err := h.b.runSyncTokenRefresh(t.Context(), cfTransport(func(*http.Request) (*http.Response, error) {
		if h.run(cycleAnswer(200, cycleOne)).followUp {
			t.Fatal("delivery asked for a follow-up")
		}
		return cycleReply(503, ""), nil
	}), clock, jsvalue.Value{})
	if err != nil || result.followUp {
		t.Fatal("refresh took a delivery follow-up", err)
	}
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	// A refresh during a delivery runs too, and the delivery still marks.
	h.seed("b")
	if h.run(cfTransport(func(*http.Request) (*http.Response, error) {
		h.refresh(cycleAnswer(503, ""), jsvalue.Value{})
		return cycleReply(200, `{"results":[{"eventUuid":"b","status":"APPLIED"}]}`), nil
	})).followUp {
		t.Fatal("spurious delivery follow-up")
	}
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	// Without a lease the stale answer is fenced by the peer: a newer
	// refresh rotates the token, and the older answer is dropped.
	p := h.refresh(cfTransport(func(*http.Request) (*http.Response, error) {
		newer, err := h.b.runSyncTokenRefresh(t.Context(), cycleAnswer(200, `{"token":"newer"}`), clock, jsvalue.Value{})
		if err != nil || newer.followUp || !newer.patch.Get("updatedAt").Truthy() {
			t.Fatal("newer refresh", err)
		}
		return cycleReply(200, refreshOK), nil
	}), jsvalue.Value{})
	if p.Kind != jsvalue.Undefined {
		t.Fatal("stale refresh answer applied")
	}
	h.check("SELECT count(*) FROM users WHERE server_sync_token='newer'", "1")
}
