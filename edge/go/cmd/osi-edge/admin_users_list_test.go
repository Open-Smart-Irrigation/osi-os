package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

func TestAdminUsersList(t *testing.T) {
	const key = "synthetic-admin-users-test"
	t.Setenv("AUTH_TOKEN_SECRET", key)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`
		INSERT INTO users (id, username, password_hash, user_uuid, role, disabled_at,
			created_at, auth_mode, server_password_hash, server_offline_verifier, server_sync_token)
		VALUES
			(1, 'admin-user', 'local-hash-fixture', 'admin-uuid', 'admin', '', '2026-01-01', 'local', NULL, NULL, NULL),
			(2, 'Z-linked', 'placeholder-hash', 'linked-uuid', 'viewer', NULL, '2026-01-02', 'server',
			 'server-hash-fixture', 'offline-verifier-fixture', 'sync-token-fixture'),
			(3, 'imported', 'imported-hash', x'ff', 'admin', x'', x'0031', CAST('local' AS BLOB), NULL, NULL, NULL),
			(4, 'legacy', 'legacy-hash', 'legacy-uuid', 'admin', NULL, '2026-01-04', 'legacy', NULL, NULL, NULL);
		UPDATE users SET user_uuid = NULL WHERE id = 4;
	`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	issue := func(id float64, username string, at time.Time, claims jsvalue.Value) string {
		t.Helper()
		token, err := auth.Issue(key, jsvalue.Num(id), jsvalue.Str(username), claims, at.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + token
	}
	admin := issue(1, "admin-user", now, jsvalue.Value{})
	expired := issue(1, "admin-user", now.Add(-8*24*time.Hour), jsvalue.Value{})
	passwordStep := issue(1, "admin-user", now, jsvalue.Obj(jsvalue.Property("mustChangePassword", jsvalue.Bool(true))))
	b := &backend{db: db}
	check := func(path, bearer string, status int, body string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if bearer != "" {
			r.Header.Set("Authorization", bearer)
		}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if w.Code != status || w.Body.String() != body {
			t.Errorf("%s: want %d %s, got %d %s", path, status, body, w.Code, w.Body.String())
		}
	}

	t.Setenv("OSI_SCOPED_ACCESS", "true")
	check("/api/users", "", 404, `{"message":"Not found"}`)
	check("/api/users", admin, 404, `{"message":"Not found"}`)
	check("/api/users", passwordStep, 403, `{"code":"password_change_required","message":"Set a new password to continue."}`)

	t.Setenv("OSI_SCOPED_ACCESS", "1")
	check("/api/users", "", 401, `{"message":"Unauthorized"}`)
	check("/api/users", "Bearer invalid", 401, `{"message":"Invalid token"}`)
	check("/api/users", expired, 401, `{"message":"Token expired"}`)
	check("/api/users", issue(1, "Z-linked", now, jsvalue.Value{}), 401, `{"message":"Unauthorized"}`)
	check("/api/users", issue(4, "legacy", now, jsvalue.Value{}), 401, `{"message":"Unauthorized"}`)
	check("/api/users", issue(2, "Z-linked", now, jsvalue.Value{}), 403, `{"message":"Forbidden"}`)
	check("/api/users", issue(3, "imported", now, jsvalue.Value{}), 403, `{"message":"Forbidden"}`)
	check("/api/users/", "", 401, `{"message":"Unauthorized"}`)
	check("/api/users/", admin, 404, `{"message":"Not found"}`)
	check("/API/USERS", admin, 404, `{"message":"Not found"}`)

	// Assert the complete JSON projection, including NULL and Buffer values.
	const want = `{"users":[` +
		`{"username":"Z-linked","user_uuid":"linked-uuid","role":"viewer","disabled_at":null,"created_at":"2026-01-02","auth_mode":"server"},` +
		`{"username":"admin-user","user_uuid":"admin-uuid","role":"admin","disabled_at":"","created_at":"2026-01-01","auth_mode":"local"},` +
		`{"username":"imported","user_uuid":{"type":"Buffer","data":[255]},"role":"admin","disabled_at":{"type":"Buffer","data":[]},"created_at":{"type":"Buffer","data":[0,49]},"auth_mode":"unknown"},` +
		`{"username":"legacy","user_uuid":null,"role":"admin","disabled_at":null,"created_at":"2026-01-04","auth_mode":"unknown"}]}`
	check("/api/users?role=viewer", admin, 200, want)

	// A prior success must neither cache the role nor mask failures in the fresh scope read.
	if _, err := db.Exec("UPDATE users SET role = 'researcher' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	check("/api/users", admin, 403, `{"message":"Forbidden"}`)
	if _, err := db.Exec("DROP TABLE user_plot_assignments"); err != nil {
		t.Fatal(err)
	}
	check("/api/users", admin, 500, `{"message":"SQLITE_ERROR: no such table: user_plot_assignments"}`)
}
