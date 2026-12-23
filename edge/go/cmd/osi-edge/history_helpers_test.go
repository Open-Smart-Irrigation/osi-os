package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const historyTestSecret = "synthetic-workspaces-test-secret"

const (
	historyErrorUnauthorized = `{"error":"Unauthorized"}`
	historyErrorInvalidToken = `{"error":"Invalid token"}`
	historyErrorNotFound     = `{"error":"History endpoint not found"}`
	historyErrorForbidden    = `{"error":"forbidden"}`
)

// historyContractHeaders is what the router's respond() leaves on the wire.
var historyContractHeaders = http.Header{
	"Content-Type":                 {"application/json; charset=utf-8"},
	"Access-Control-Allow-Origin":  {"*"},
	"Access-Control-Allow-Methods": {"GET,POST,PUT,DELETE,OPTIONS"},
	"Access-Control-Allow-Headers": {"Content-Type,Authorization"},
}

// newHistoryWorkspacesBackend serves the seed database with farmer registered,
// as /auth/register leaves it, plus the scenario statements given.
func newHistoryWorkspacesBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	b.historyExec(t, `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
		VALUES(1,'farmer','synthetic-unused','2026-01-01T00:00:00.000Z','researcher','owner-a-account')`)
	historyRun(t, b, statements...)
	return b
}

// historyRun runs a scenario step statement by statement.
func historyRun(t *testing.T, b *backend, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		for _, line := range strings.Split(strings.TrimSuffix(statement, ";"), ";\n") {
			b.historyExec(t, line)
		}
	}
}

func (b *backend) historyExec(t *testing.T, statement string) {
	t.Helper()
	if _, err := b.db.Exec(statement); err != nil {
		t.Fatalf("fixture %q: %v", statement, err)
	}
}

// historySignedToken is a token in the router's format over a raw payload.
func historySignedToken(payload string) string {
	part := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, []byte(historyTestSecret))
	mac.Write([]byte(part))
	return "Bearer " + part + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// testSessionIssuedAt returns an iat one hour ahead of wall clock so tests
// that seed users with DEFAULT CURRENT_TIMESTAMP cannot race a 1-second clock
// step against #876 session freshness. Tests that specifically exercise
// freshness or clock boundaries pass an explicit timestamp instead.
func testSessionIssuedAt() int64 {
	return time.Now().Add(time.Hour).UnixMilli()
}

func historySessionToken(t *testing.T, userID float64, username string) string {
	t.Helper()
	return historySessionTokenAt(t, userID, username, testSessionIssuedAt())
}

func historySessionTokenAt(t *testing.T, userID float64, username string, issuedAt int64) string {
	t.Helper()
	token, err := auth.Issue(historyTestSecret, jsvalue.Num(userID), jsvalue.Str(username), jsvalue.Obj(), issuedAt)
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func historyRequest(b *backend, method, target, authorization string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	b.ServeHTTP(w, r)
	return w
}

// historyCheck asserts an exact status, body and header set.
func historyCheck(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || w.Body.String() != body || !reflect.DeepEqual(w.Header(), historyContractHeaders) {
		t.Fatalf("response = %d %.200q %v, want %d %.200q %v", w.Code, w.Body.String(), w.Header(), status, body, historyContractHeaders)
	}
}
