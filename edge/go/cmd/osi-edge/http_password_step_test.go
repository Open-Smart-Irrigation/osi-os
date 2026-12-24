package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const passwordStepResponse = `{"code":"password_change_required","message":"Set a new password to continue."}`

func issuePasswordStep(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	claims := jsvalue.Obj(jsvalue.Property("mustChangePassword", jsvalue.Bool(true)))
	token, err := auth.Issue(secret, jsvalue.Num(1), jsvalue.Str("farmer"), claims, now.Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func callPasswordStep(b *backend, method, target, header, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", header)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	return w
}

func callPasswordStepWithWriterHeld(t *testing.T, b *backend, method, target, header, body string) *httptest.ResponseRecorder {
	t.Helper()
	// A rejection must finish with the writer held. A backend without a
	// database shows that the refusal read no account.
	b.writes.Lock()
	defer b.writes.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- callPasswordStep(b, method, target, header, body) }()
	select {
	case w := <-done:
		return w
	case <-time.After(3 * time.Second):
		t.Fatal("request did not return while the writer was held")
		return nil
	}
}

func TestPasswordStepRequiresValidSignature(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	invalid := issuePasswordStep(t, "separate-fixture-key", time.Now())
	w := callPasswordStepWithWriterHeld(t, &backend{}, http.MethodGet, "/api/users", invalid, "")
	if w.Code != http.StatusUnauthorized || w.Body.String() != `{"message":"Invalid token"}` {
		t.Fatalf("invalid signature status = %d, want 401, body = %q", w.Code, w.Body.String())
	}
	w = callPasswordStepWithWriterHeld(t, &backend{}, http.MethodPut, "/api/system/settings", invalid, "{}")
	if w.Code != http.StatusUnauthorized || w.Body.String() != `{"error":"unauthorized","message":"Unauthorized"}` {
		t.Fatalf("invalid signature on write = %d %q", w.Code, w.Body.String())
	}
	forged := "Bearer eyJtdXN0Q2hhbmdlUGFzc3dvcmQiOnRydWV9.invalid"
	w = callPasswordStepWithWriterHeld(t, &backend{}, http.MethodGet, "/api/users", forged, "")
	if w.Code != http.StatusUnauthorized || w.Body.String() != `{"message":"Invalid token"}` {
		t.Fatalf("forged unsigned token on protected route = %d %q, want 401", w.Code, w.Body.String())
	}
	w = callPasswordStepWithWriterHeld(t, &backend{}, http.MethodGet, "/api/system/features", forged, "")
	if w.Code != http.StatusOK {
		t.Fatalf("forged unsigned token on public route = %d %q, want 200", w.Code, w.Body.String())
	}
}

func TestPasswordStepChecksExpiryBeforeWriter(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	now := time.Now()
	for _, tc := range []struct {
		name  string
		token string
		code  int
		body  string
	}{
		{"valid limited session", issuePasswordStep(t, historyTestSecret, now), 403, passwordStepResponse},
		{"expired limited session", issuePasswordStep(t, historyTestSecret, now.Add(-8*24*time.Hour)), 401, `{"message":"Unauthorized"}`},
		{"missing expiry", historySignedToken(`{"userId":1,"username":"farmer","mustChangePassword":true}`), 401, `{"message":"Unauthorized"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &backend{}
			token := tc.token
			if tc.code == http.StatusForbidden {
				// The step refusal follows the account check. Issue the
				// session after the account row exists: its updated_at is
				// the insert second, and an earlier iat would be stale.
				b = newHistoryWorkspacesBackend(t, "1")
				token = issuePasswordStep(t, historyTestSecret, time.Now())
			}
			w := callPasswordStepWithWriterHeld(t, b, http.MethodPut, "/api/system/settings", token, "{")
			if w.Code != tc.code || w.Body.String() != tc.body ||
				w.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
				w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("password step = %d %q %v, want %d %q", w.Code, w.Body.String(), w.Header(), tc.code, tc.body)
			}
		})
	}
}

func TestPasswordStepPreservesRouting(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0")
	now := time.Now()
	valid := issuePasswordStep(t, historyTestSecret, now)
	invalid := issuePasswordStep(t, "separate-fixture-key", now)
	for _, tc := range []struct {
		method, path, token, body string
		code                      int
	}{
		{http.MethodGet, systemFeaturesPath, invalid, "", 200},
		{http.MethodGet, "/api/catalog", invalid, "", 200},
		{http.MethodGet, "/api/me", valid, "", 200},
		{http.MethodGet, "/api/me/", valid, "", 200},
		{http.MethodHead, "/api/me", valid, "", 403},
		{http.MethodGet, "/API/me", valid, "", 403},
		{http.MethodPost, "/auth/login", invalid, "{}", 400},
		{http.MethodPost, "/auth/login/", valid, "{}", 400},
		{http.MethodPost, "/AUTH/login", valid, "{}", 403},
		{http.MethodOptions, "/api/users", valid, "", 200},
		{http.MethodGet, "/api/password-step-unregistered", valid, "", 404},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := callPasswordStep(b, tc.method, tc.path, tc.token, tc.body)
			if w.Code != tc.code {
				t.Fatalf("routing status = %d, want %d, body = %q", w.Code, tc.code, w.Body.String())
			}
			if tc.method == http.MethodOptions && w.Header().Get("Allow") != "GET,HEAD,POST" {
				t.Fatalf("Allow = %q, want GET,HEAD,POST", w.Header().Get("Allow"))
			}
			if tc.code == 404 && !routerMiss(w, tc.method, tc.path) {
				t.Fatalf("unmatched body = %q", w.Body.String())
			}
		})
	}
}

func TestPasswordStepReadOnlySecretLookup(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	paths := authSecretPaths()
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	token := issuePasswordStep(t, historyTestSecret, time.Now())
	w := callPasswordStep(&backend{}, http.MethodGet, systemFeaturesPath, token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("public discovery without a secret = %d %q", w.Code, w.Body.String())
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("secret path should be absent: %v", err)
		}
	}
	const stored = historyTestSecret + "\n"
	if err := os.WriteFile(paths[0], []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	w = callPasswordStep(&backend{}, http.MethodGet, systemFeaturesPath, token, "")
	if w.Code != http.StatusForbidden || w.Body.String() != passwordStepResponse {
		t.Fatalf("existing file did not authenticate the limited session: %d %q", w.Code, w.Body.String())
	}
	data, err := os.ReadFile(paths[0])
	if err != nil || string(data) != stored {
		t.Fatalf("verification changed the existing secret file: %v", err)
	}
}
