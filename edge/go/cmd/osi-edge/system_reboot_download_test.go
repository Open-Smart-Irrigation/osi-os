package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Every executor here is a test double: nothing in these tests reboots,
// and the production executor is nil in a test binary
// (TestRebootExecutorDisabledInTests).

const systemBoss = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
VALUES(5,'boss','synthetic-unused','2026-01-01','admin','uuid-boss')`

const systemViewer = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
VALUES(6,'viewer','synthetic-unused','2026-01-01','viewer','uuid-viewer')`

func systemCall(b *backend, method, target, authorization string) *httptest.ResponseRecorder {
	return historyRequest(b, method, target, authorization)
}

func systemExpect(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || w.Body.String() != body {
		t.Fatalf("response = %d %s, want %d %s", w.Code, w.Body.String(), status, body)
	}
}

// rebootRouteDouble counts the reboots the route schedules and the times
// they come due; it never reboots anything.
func rebootRouteDouble(b *backend) (*atomic.Int32, chan time.Time) {
	var calls atomic.Int32
	fired := make(chan time.Time, 4)
	b.systemReboot = func() {
		calls.Add(1)
		fired <- time.Now()
	}
	return &calls, fired
}

// sys-reboot-fn at de8abaa0: any signed-in account when scoped access is
// off, only an admin when it is on; the answer comes before the reboot,
// which is due rebootDelay later through the one guarded executor. A token
// without iat never reaches the route (#876), whatever the account's role.
func TestSystemRebootRoute(t *testing.T) {
	const target = "/api/system/reboot"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped, systemBoss, systemViewer)
			calls, fired := rebootRouteDouble(b)
			farmer := historySessionToken(t, 1, "farmer")
			for _, payload := range []string{"null", "{}", `{"userId":1,"exp":1}`,
				`{"exp":4102444800000,"userId":1,"username":"farmer"}`,
				`{"exp":4102444800000,"userId":6,"username":"viewer"}`} {
				checkSignInRefusal(t, systemCall(b, http.MethodPost, target, historySignedToken(payload)))
			}
			refusals := []struct {
				token, body string
				status      int
			}{
				{"", `{"error":"Unauthorized"}`, 401},
				{"Bearer x.y", `{"error":"Invalid token"}`, 401},
			}
			user, name := farmer, "farmer"
			if scoped == "1" {
				// farmer is a researcher.
				for _, token := range []string{farmer, historySessionToken(t, 6, "viewer")} {
					refusals = append(refusals, struct {
						token, body string
						status      int
					}{token, `{"error":"Forbidden"}`, 403})
				}
				user, name = historySessionToken(t, 5, "boss"), "boss"
			}
			for _, c := range refusals {
				w := systemCall(b, http.MethodPost, target, c.token)
				systemExpect(t, w, c.status, c.body)
				if w.Header().Get("Access-Control-Allow-Origin") != "*" {
					t.Fatal("refusal without CORS headers")
				}
			}
			if b.rebootsScheduled.Load() != 0 {
				t.Fatal("a refused request scheduled a reboot")
			}
			asked := time.Now()
			w := systemCall(b, http.MethodPost, target, user)
			systemExpect(t, w, 200, `{"status":"rebooting","message":"System will reboot in 3 seconds","requested_by":"`+name+`"}`)
			if got := w.Header().Get("Access-Control-Allow-Methods"); got != "GET,POST,PUT,OPTIONS" {
				t.Fatalf("methods header %q", got)
			}
			if b.rebootsScheduled.Load() != 1 || calls.Load() != 0 {
				t.Fatal("the reboot must be scheduled, not run")
			}
			select {
			case at := <-fired:
				if at.Sub(asked) < rebootDelay {
					t.Fatalf("reboot due after %v, want at least %v", at.Sub(asked), rebootDelay)
				}
			case <-time.After(rebootDelay + 5*time.Second):
				t.Fatal("scheduled reboot never came due")
			}
			if calls.Load() != 1 {
				t.Fatal("reboot count")
			}
		})
	}
}

// Where no executor exists (tests, the harness, off OpenWrt) the route
// still answers 0.9's 200 and schedules nothing.
func TestSystemRebootWithoutExecutor(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "")
	if b.systemReboot != nil {
		t.Fatal("test backend has an executor")
	}
	w := systemCall(b, http.MethodPost, "/api/system/reboot", historySessionToken(t, 1, "farmer"))
	systemExpect(t, w, 200, `{"status":"rebooting","message":"System will reboot in 3 seconds","requested_by":"farmer"}`)
	if b.rebootsScheduled.Load() != 0 {
		t.Fatal("scheduled without an executor")
	}
}

// GET /download/database never sends the database. With scoped access the
// Admin Read Guard answers first; Set Download Headers sets no CORS headers.
func TestDownloadDatabaseRefused(t *testing.T) {
	const target = "/download/database"
	const disabled = `{"error":"Database download is disabled"}`
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, scoped, systemBoss)
			farmer := historySessionToken(t, 1, "farmer")
			boss := historySessionToken(t, 5, "boss")
			cases := []struct {
				token, body string
				status      int
			}{
				{"", disabled, 403}, {"Bearer x.y", disabled, 403}, {farmer, disabled, 403}, {boss, disabled, 403},
			}
			if scoped == "1" {
				cases = cases[:0]
				cases = append(cases, []struct {
					token, body string
					status      int
				}{
					{"", `{"message":"Unauthorized"}`, 401},
					{"Bearer x.y", `{"message":"Invalid token"}`, 401},
					{farmer, `{"message":"Forbidden"}`, 403},
					{boss, disabled, 403},
				}...)
			}
			for _, c := range cases {
				w := systemCall(b, http.MethodGet, target, c.token)
				systemExpect(t, w, c.status, c.body)
				if w.Header().Get("Access-Control-Allow-Origin") != "" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") ||
					w.Header().Get("Content-Disposition") != "" {
					t.Fatalf("headers %v", w.Header())
				}
				// No database bytes: the answer is the refusal alone.
				if strings.Contains(w.Body.String(), "SQLite format 3") {
					t.Fatal("database bytes in the answer")
				}
			}
		})
	}
}
