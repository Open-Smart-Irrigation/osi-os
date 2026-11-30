package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// The flow's catalog-response node owns the ordered id/name list. Read its
// literal without running Node-RED and check the full wire body.
func catalogOracleBody(t *testing.T) string {
	t.Helper()
	const path = "../../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []struct {
		ID   string `json:"id"`
		Func string `json:"func"`
	}
	if err := json.Unmarshal(raw, &nodes); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if node.ID != "catalog-response" {
			continue
		}
		const prefix = "msg.statusCode = 200;\nmsg.payload = [\n"
		const suffix = "\n];\nreturn msg;"
		rows, found := strings.CutPrefix(node.Func, prefix)
		rows, closed := strings.CutSuffix(rows, suffix)
		if !found || !closed {
			t.Fatal("catalog-response no longer contains the expected payload literal")
		}
		rowPattern := regexp.MustCompile(`^  \{ id: '([A-Z0-9_]+)', name: '([^'\\]+)' \},?$`)
		type entry struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		var entries []entry
		for _, line := range strings.Split(rows, "\n") {
			m := rowPattern.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("unrecognized catalog row %q", line)
			}
			entries = append(entries, entry{ID: m[1], Name: m[2]})
		}
		body, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	t.Fatal("catalog-response node is missing")
	return ""
}

func checkCatalog(t *testing.T, b *backend, path, authorization string, status int, body string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	if w.Code != status || w.Body.String() != body {
		t.Fatalf("GET %s = %d %q, want %d %q", path, w.Code, w.Body.String(), status, body)
	}
	for name, want := range map[string]string{
		"Content-Type":                 "application/json; charset=utf-8",
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET,POST,PUT,DELETE,OPTIONS",
		"Access-Control-Allow-Headers": "Content-Type,Authorization",
	} {
		if got := w.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestDeviceCatalogPublic(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	b := &backend{}
	body := catalogOracleBody(t)
	checkCatalog(t, b, "/api/catalog", "", http.StatusOK, body)
	checkCatalog(t, b, "/api/CATALOG/?channels=true", "Bearer abc.def", http.StatusOK, body)
}

func TestDeviceCatalogScoped(t *testing.T) {
	const secret = "synthetic-device-catalog-secret"
	t.Setenv("OSI_SCOPED_ACCESS", "1")
	t.Setenv("AUTH_TOKEN_SECRET", secret)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id, username, password_hash, created_at, role, user_uuid, disabled_at)
		VALUES (1, 'catalog-farmer', 'synthetic-unused', '2026-01-01', 'viewer', 'catalog-disabled', '2026-01-02')`)
	token, err := auth.Issue(secret, jsvalue.Num(1), jsvalue.Str("catalog-farmer"), jsvalue.Obj(), 1)
	if err != nil {
		t.Fatal(err)
	}
	expired := "Bearer " + token
	token, err = auth.Issue(secret, jsvalue.Num(1), jsvalue.Str("catalog-farmer"), jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	bearer := "Bearer " + token
	const path = "/api/catalog"
	checkCatalog(t, b, path, "", http.StatusUnauthorized, `{"message":"Unauthorized"}`)
	checkCatalog(t, b, path, "Bearer abc.def", http.StatusUnauthorized, `{"message":"Invalid token"}`)
	checkCatalog(t, b, path, expired, http.StatusUnauthorized, `{"message":"Token expired"}`)
	checkCatalog(t, b, path, bearer, http.StatusForbidden, `{"message":"Forbidden"}`)
	exec(`UPDATE users SET user_uuid='' WHERE id=1`)
	checkCatalog(t, b, path, bearer, http.StatusUnauthorized, `{"message":"Unauthorized"}`)

	// Change the UUID to force a scope-cache miss without a timing dependency.
	exec(`UPDATE users SET user_uuid='catalog-enabled', disabled_at=NULL WHERE id=1`)
	checkCatalog(t, b, path, bearer, http.StatusOK, catalogOracleBody(t))
	exec(`UPDATE users SET username='catalog-renamed' WHERE id=1`)
	checkCatalog(t, b, path, bearer, http.StatusUnauthorized, `{"message":"Unauthorized"}`)
}
