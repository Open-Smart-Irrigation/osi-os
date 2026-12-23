package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/httpbody"
)

// The account half of the sign-in gate (settings.js signInStepGate, #824 F4).
// GET /api/catalog is the probe with scoped access off: the route ignores the
// token there, so a refusal can only come from the gate. A backend without a
// database refuses any account read with 503.

const (
	unauthorizedResponse     = `{"message":"Unauthorized"}`
	accountUnchecked         = `{"code":"account_check_unavailable","message":"The account could not be checked. Try again."}`
	environmentOptionsTarget = "/api/irrigation-zones/1/environment-summary"
	disableFarmer            = `UPDATE users SET disabled_at='2026-01-02T00:00:00.000Z' WHERE id=1`
)

func checkGate(t *testing.T, b *backend, method, target, authorization, body string, status int, response string) {
	t.Helper()
	w := callPasswordStep(b, method, target, authorization, body)
	if w.Code != status || (response != "" && w.Body.String() != response) {
		t.Fatalf("%s %s = %d %q, want %d %q", method, target, w.Code, w.Body.String(), status, response)
	}
}

// checkSignInRefusal asserts the gate's 401: its own body and no route CORS.
func checkSignInRefusal(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	want := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	if w.Code != http.StatusUnauthorized || w.Body.String() != unauthorizedResponse || !reflect.DeepEqual(w.Header(), want) {
		t.Fatalf("sign-in refusal = %d %q %v, want 401 %q %v", w.Code, w.Body.String(), w.Header(), unauthorizedResponse, want)
	}
}

// routeBehindGate calls a route handler without the gate, for route checks
// that the gate now answers first over HTTP.
func routeBehindGate(b *backend, handler handlerFunc, target, authorization string, p params) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("Authorization", authorization)
	handler(b, w, r, p, httpbody.Body{})
	return w
}

func TestAccountRevocationDisableEnableDelete(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, mode)
			token := historySessionToken(t, 1, "farmer")
			enabled := func() {
				t.Helper()
				checkGate(t, b, http.MethodGet, "/api/me", token, "", 200, "")
			}
			refused := func() {
				t.Helper()
				checkGate(t, b, http.MethodGet, "/api/me", token, "", 401, unauthorizedResponse)
				checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 401, unauthorizedResponse)
				// Refused before the body is parsed.
				checkGate(t, b, http.MethodPut, "/api/system/settings", token, "{", 401, unauthorizedResponse)
			}
			enabled()
			b.historyExec(t, disableFarmer)
			refused()
			b.historyExec(t, `UPDATE users SET disabled_at=NULL WHERE id=1`)
			// Clearing disabled_at alone, without advancing updated_at, lets the same
			// token pass again: nothing is cached (#876 revokes by updated_at).
			enabled()
			b.historyExec(t, `UPDATE users SET disabled_at='' WHERE id=1`)
			enabled()
			b.historyExec(t, `DELETE FROM users WHERE id=1`)
			refused()
		})
	}
}

func TestAccountRevocationTokenForms(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0", disableFarmer)
	token := historySessionToken(t, 1, "farmer")
	signed := strings.TrimPrefix(token, "Bearer ")
	for name, authorization := range map[string]string{
		"disabled":       token,
		"spaced":         "Bearer   " + signed + "  ",
		"extra segment":  token + ".extra",
		"missing":        historySessionToken(t, 99, "farmer"),
		"userId only":    historySignedToken(`{"iat":4102444800000,"userId":1}`),
		"text userId":    historySignedToken(`{"iat":4102444800000,"userId":"1"}`),
		"no userId":      historySignedToken(`{"username":"farmer"}`),
		"zero userId":    historySignedToken(`{"userId":0}`),
		"real userId":    historySignedToken(`{"userId":1.5}`),
		"signed number":  historySignedToken(`5`),
		"signed null":    historySignedToken(`null`),
		"signed no JSON": historySignedToken(`not json`),
	} {
		t.Run(name, func(t *testing.T) {
			checkGate(t, b, http.MethodGet, "/api/catalog", authorization, "", 401, unauthorizedResponse)
		})
	}
	// Expiry and the user id are decided without an account read.
	for _, payload := range []string{`{"userId":1,"exp":1}`, `{"userId":-1}`, `{"userId":"abc"}`} {
		checkGate(t, &backend{}, http.MethodGet, "/api/catalog", historySignedToken(payload), "", 401, unauthorizedResponse)
	}
	// A signature that does not verify is left to the route and reads nothing.
	for _, authorization := range []string{"", "Basic abc", token + "x", "Bearer " + strings.Split(signed, ".")[0]} {
		checkGate(t, &backend{}, http.MethodGet, "/api/catalog", authorization, "", 200, "")
	}
	// A token without exp does not expire, and is still checked.
	b.historyExec(t, `UPDATE users SET disabled_at=NULL WHERE id=1`)
	checkGate(t, b, http.MethodGet, "/api/catalog", historySignedToken(`{"iat":4102444800000,"userId":"1"}`), "", 200, "")
}

func TestAccountRevocationExemptions(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			b := newHistoryWorkspacesBackend(t, mode, disableFarmer)
			token := historySessionToken(t, 1, "farmer")
			// No database: none of these reads the account.
			public := &backend{}
			checkGate(t, public, http.MethodGet, systemFeaturesPath, token, "", 200, "")
			checkGate(t, public, http.MethodPost, "/auth/login", token, "{}", 400, "")
			checkGate(t, public, http.MethodPost, "/auth/login/", token, "{}", 400, "")
			checkGate(t, public, http.MethodPost, "/auth/register", token, "{}", 400, "")
			checkGate(t, public, http.MethodOptions, environmentOptionsTarget, token, "", 204, "")
			checkGate(t, public, http.MethodOptions, "/api/users", token, "", 200, "")
			// Only the exact public method and path are exempt.
			checkGate(t, b, http.MethodHead, systemFeaturesPath, token, "", 401, "")
			checkGate(t, b, http.MethodGet, systemFeaturesPath+"/", token, "", 401, unauthorizedResponse)
			checkGate(t, b, http.MethodPost, "/AUTH/login", token, "{}", 401, unauthorizedResponse)
		})
	}
}

func TestAccountRevocationStepOrdering(t *testing.T) {
	b := newHistoryWorkspacesBackend(t, "0")
	step := issuePasswordStep(t, historyTestSecret, time.Now())
	checkGate(t, b, http.MethodGet, "/api/catalog", step, "", 403, passwordStepResponse)
	checkGate(t, b, http.MethodGet, "/api/me", step, "", 200, "")
	b.historyExec(t, disableFarmer)
	// The account is refused before the step rule, on the step route too.
	checkGate(t, b, http.MethodGet, "/api/catalog", step, "", 401, unauthorizedResponse)
	checkGate(t, b, http.MethodGet, "/api/me", step, "", 401, unauthorizedResponse)
	// Public routes read no account and keep the step rule.
	checkGate(t, &backend{}, http.MethodGet, systemFeaturesPath, step, "", 403, passwordStepResponse)
	checkGate(t, &backend{}, http.MethodPost, "/auth/register", step, "{}", 403, passwordStepResponse)
	checkGate(t, &backend{}, http.MethodPost, "/auth/login", step, "{}", 400, "")
}

func TestAccountRevocationLookupFaults(t *testing.T) {
	t.Run("database", func(t *testing.T) {
		b := newHistoryWorkspacesBackend(t, "0")
		token := historySessionToken(t, 1, "farmer")
		checkGate(t, &backend{}, http.MethodGet, "/api/catalog", token, "", 503, accountUnchecked)
		if err := b.db.Close(); err != nil {
			t.Fatal(err)
		}
		checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 503, accountUnchecked)
		checkGate(t, b, http.MethodGet, systemFeaturesPath, token, "", 200, "")
	})
	t.Run("users table before migration 0044", func(t *testing.T) {
		b := newHistoryWorkspacesBackend(t, "0",
			`PRAGMA foreign_keys=OFF;
DROP TABLE users;
CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT);
INSERT INTO users VALUES (1,'farmer')`)
		checkGate(t, b, http.MethodGet, "/api/catalog", historySessionToken(t, 1, "farmer"), "", 200, "")
		checkGate(t, b, http.MethodGet, "/api/catalog", historySessionToken(t, 99, "farmer"), "", 401, unauthorizedResponse)
	})
	t.Run("secret", func(t *testing.T) {
		b := newHistoryWorkspacesBackend(t, "0")
		token := historySessionToken(t, 1, "farmer")
		t.Setenv("AUTH_TOKEN_SECRET", "")
		t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
		paths := authSecretPaths()
		// No secret anywhere is not a fault, and the gate writes none.
		checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 200, "")
		for _, path := range paths {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("secret path should be absent: %v", err)
			}
		}
		// A directory in place of the first secret file cannot be read.
		if err := os.MkdirAll(paths[0], 0o700); err != nil {
			t.Fatal(err)
		}
		checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 503, accountUnchecked)
		writeFixture(t, paths[1], []byte("separate-fixture-key\n"))
		checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 503, accountUnchecked)
		writeFixture(t, paths[1], []byte(historyTestSecret+"\n"))
		checkGate(t, b, http.MethodGet, "/api/catalog", token, "", 200, "")
	})
}
