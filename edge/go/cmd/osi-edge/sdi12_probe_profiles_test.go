package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const (
	sdi12TestPath   = "/api/sdi12/probe-profiles"
	sdi12TestSecret = "synthetic-sdi12-profiles-test"
)

func TestSDI12ProbeProfilesRoute(t *testing.T) {
	for _, mode := range []struct{ name, flag string }{{"legacy", "0"}, {"scoped", "1"}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode.flag)
			b := newSDI12ProfileBackend(t, mode.flag)
			viewer := sdi12ProfileTestBearer(t, 910001, "sdi12-test-viewer", 0)
			part, _, _ := strings.Cut(viewer, ".")
			for _, example := range []struct {
				name, method, path, bearer string
				status                     int
				message                    string
				scopedStatus               int
				scopedMessage              string
			}{
				{"enabled-viewer", http.MethodGet, sdi12TestPath, viewer, 200, "", 200, ""},
				{"mixed-case", http.MethodGet, "/api/SDI12/Probe-Profiles", viewer, 200, "", 200, ""},
				{"trailing-slash", http.MethodGet, sdi12TestPath + "/?unused=1", viewer, 200, "", 200, ""},
				{"head", http.MethodHead, sdi12TestPath, viewer, 200, "", 200, ""},
				{"missing-bearer", http.MethodGet, sdi12TestPath, "", 401, "Unauthorized", 401, "Unauthorized"},
				{"head-missing-bearer", http.MethodHead, sdi12TestPath, "", 401, "Unauthorized", 401, "Unauthorized"},
				{"bad-signature", http.MethodGet, sdi12TestPath, part + ".invalid", 401, "Invalid token", 401, "Invalid token"},
				{"wrong-username", http.MethodGet, sdi12TestPath, sdi12ProfileTestBearer(t, 910001, "sdi12-test-other", 0), 200, "", 401, "Unauthorized"},
				{"missing-uuid", http.MethodGet, sdi12TestPath, sdi12ProfileTestBearer(t, 910004, "sdi12-test-no-uuid", 0), 200, "", 401, "Unauthorized"},
			} {
				t.Run(example.name, func(t *testing.T) {
					status, message := example.status, example.message
					if mode.flag == "1" {
						status, message = example.scopedStatus, example.scopedMessage
					}
					checkSDI12ProfileResponse(t, b, example.method, example.path, example.bearer, status, message)
				})
			}
			// The sign-in gate refuses these before the route, in both modes.
			for name, bearer := range map[string]string{
				"expired":         sdi12ProfileTestBearer(t, 910001, "sdi12-test-viewer", 1),
				"disabled-viewer": sdi12ProfileTestBearer(t, 910002, "sdi12-test-disabled", 0),
				"unknown-account": sdi12ProfileTestBearer(t, 910003, "sdi12-test-unknown", 0),
			} {
				t.Run(name, func(t *testing.T) {
					checkSignInRefusal(t, historyRequest(b, http.MethodGet, sdi12TestPath, bearer))
				})
			}
		})
	}
}

func TestSDI12ProbeProfilesUnavailable(t *testing.T) {
	// Simulate an unavailable asset without changing the checked-in bytes.
	pinned := sdi12PublicProbeProfilesCatalog
	t.Cleanup(func() { sdi12PublicProbeProfilesCatalog = pinned })
	for _, mode := range []struct{ name, flag string }{{"legacy", "0"}, {"scoped", "1"}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode.flag)
			b := newSDI12ProfileBackend(t, mode.flag)
			viewer := sdi12ProfileTestBearer(t, 910001, "sdi12-test-viewer", 0)
			for _, asset := range []string{"", "[]"} {
				sdi12PublicProbeProfilesCatalog = asset
				checkSDI12ProfileResponse(t, b, http.MethodGet, sdi12TestPath, viewer, 503, "profile registry unavailable")
				checkSDI12ProfileResponse(t, b, http.MethodGet, sdi12TestPath, "", 401, "Unauthorized")
			}
		})
	}
}

func TestSDI12ProbeProfilesScopedQueryFailure(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	viewer := sdi12ProfileTestBearer(t, 910001, "sdi12-test-viewer", 0)
	for name, statement := range map[string]string{
		"journal_plots":       "DROP TABLE journal_plots",
		"users scope columns": "ALTER TABLE users DROP COLUMN user_uuid",
	} {
		t.Run(name, func(t *testing.T) {
			b := newSDI12ProfileBackend(t, "1")
			b.historyExec(t, statement)
			checkSDI12ProfileResponse(t, b, http.MethodGet, sdi12TestPath, viewer, 500, "Unable to authorize SDI-12 profiles")
		})
	}
	// Without a users table the sign-in gate cannot check the account.
	t.Run("users", func(t *testing.T) {
		b := newSDI12ProfileBackend(t, "1")
		b.historyExec(t, "DROP TABLE users")
		checkGate(t, b, http.MethodGet, sdi12TestPath, viewer, "", http.StatusServiceUnavailable, accountUnchecked)
	})
}

// newSDI12ProfileBackend cuts the legacy database down to what the sign-in
// gate reads, so a scope lookup by the legacy route would fail the request.
func newSDI12ProfileBackend(t *testing.T, scoped string) *backend {
	t.Helper()
	b := &backend{db: newSDI12ProfileTestDB(t)}
	if scoped == "0" {
		for _, statement := range []string{
			"ALTER TABLE users DROP COLUMN username",
			"ALTER TABLE users DROP COLUMN user_uuid",
			"ALTER TABLE users DROP COLUMN role",
			"DROP TABLE irrigation_zones",
			"DROP TABLE user_zone_assignments",
			"DROP TABLE journal_plots",
			"DROP TABLE user_plot_assignments",
		} {
			b.historyExec(t, statement)
		}
	}
	return b
}

func newSDI12ProfileTestDB(t *testing.T) *farmDB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "farming.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, user_uuid TEXT, role TEXT, disabled_at TEXT, updated_at TEXT)",
		"CREATE TABLE irrigation_zones (zone_uuid TEXT, user_id INTEGER, deleted_at TEXT)",
		"CREATE TABLE user_zone_assignments (zone_uuid TEXT, user_uuid TEXT, deleted_at TEXT)",
		"CREATE TABLE journal_plots (plot_uuid TEXT, owner_user_uuid TEXT, deleted_at TEXT)",
		"CREATE TABLE user_plot_assignments (plot_uuid TEXT, user_uuid TEXT, deleted_at TEXT)",
		`INSERT INTO users(id,username,user_uuid,role,disabled_at,updated_at) VALUES
			(910001, 'sdi12-test-viewer', 'viewer-uuid', 'viewer', NULL, '2026-01-01T00:00:00.000Z'),
			(910002, 'sdi12-test-disabled', 'disabled-uuid', 'viewer', '2026-01-02T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
			(910004, 'sdi12-test-no-uuid', NULL, 'viewer', NULL, '2026-01-01T00:00:00.000Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func sdi12ProfileTestBearer(t *testing.T, userID float64, username string, expiry float64) string {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", sdi12TestSecret)
	claims := jsvalue.Obj(jsvalue.Property("exp", jsvalue.Num(expiry)))
	// The gate needs a positive iat (#876); the exp claim still sets the expiry.
	token, err := auth.Issue(sdi12TestSecret, jsvalue.Num(userID), jsvalue.Str(username), claims, testSessionIssuedAt())
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func checkSDI12ProfileResponse(t *testing.T, b *backend, method, path, bearer string, status int, message string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		r.Header.Set("Authorization", bearer)
	}
	b.ServeHTTP(w, r)

	if w.Code != status {
		t.Fatalf("status = %d, want %d (body %.180q)", w.Code, status, w.Body.String())
	}
	headers := http.Header{
		"Content-Type":                 {"application/json; charset=utf-8"},
		"Access-Control-Allow-Origin":  {"*"},
		"Access-Control-Allow-Methods": {"GET,POST,PUT,DELETE,OPTIONS"},
		"Access-Control-Allow-Headers": {"Content-Type,Authorization"},
	}
	if !reflect.DeepEqual(w.Header(), headers) {
		t.Fatalf("headers = %v, want %v", w.Header(), headers)
	}
	// The recorder does not suppress writes on HEAD. The paired scenario
	// checks the empty wire body through the normal HTTP server.
	if method == http.MethodHead {
		return
	}
	want := `{"profiles":` + sdi12PublicProbeProfilesCatalog + "}"
	if message != "" {
		want = `{"message":` + strconv.Quote(message) + "}"
	}
	if w.Body.String() != want {
		t.Fatalf("body = %q, want %q", w.Body.String(), want)
	}
}
