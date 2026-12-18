package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type radioConfigurationScenario struct {
	Steps []struct {
		ID   string
		SQL  string
		HTTP *struct {
			Method string
			Path   string
			Auth   string
		}
	}
}

type radioConfigurationExpected struct {
	Status          int
	Body            string
	RevisionNumbers []int
}

// Measured by invoking the pinned network-api-handler function with its real
// modules and a synthetic SQLite database. The HTTP transport is not involved.
func TestRadioConfigurationReadOracle(t *testing.T) {
	var oracle struct {
		Legacy map[string]radioConfigurationExpected
		Scoped map[string]radioConfigurationExpected
	}
	readRadioConfigurationFixture(t, "testdata/radio-configuration-read.json", &oracle)
	expected := map[string]map[string]radioConfigurationExpected{
		"legacy": oracle.Legacy,
		"scoped": oracle.Scoped,
	}
	// The recorded responses are the route's. The sign-in gate in front of it
	// refuses these steps first.
	signInRefused := map[string]bool{"expired": true, "disabled-account": true}
	for _, mode := range []string{"legacy", "scoped"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("AUTH_TOKEN_SECRET", "synthetic-smoke-secret")
			scoped := "0"
			if mode == "scoped" {
				scoped = "1"
			}
			t.Setenv("OSI_SCOPED_ACCESS", scoped)
			var scenario radioConfigurationScenario
			readRadioConfigurationFixture(t, "../../../harness/scenarios/radio-configuration-read-"+mode+".json", &scenario)
			seed, err := os.ReadFile("../../../../database/seed-blank.sql")
			if err != nil {
				t.Fatal(err)
			}
			pool, err := sql.Open(nodeTextDriver, ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			pool.SetMaxOpenConns(1)
			t.Cleanup(func() { pool.Close() })
			b := &backend{db: &farmDB{pool: pool}}
			ctx := context.Background()
			exec := func(statement string) {
				t.Helper()
				if _, err := b.db.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			exec(string(seed))
			seen := 0
			for _, step := range scenario.Steps {
				if step.SQL != "" {
					exec("PRAGMA query_only=OFF")
					exec(step.SQL)
					exec("PRAGMA query_only=ON")
					continue
				}
				want, ok := expected[mode][step.ID]
				if !ok || step.HTTP == nil {
					t.Fatalf("missing HTTP step or oracle response for %q", step.ID)
				}
				seen++
				t.Run(step.ID, func(t *testing.T) {
					r := httptest.NewRequest(step.HTTP.Method, step.HTTP.Path, nil)
					if step.HTTP.Auth != "" {
						r.Header.Set("Authorization", step.HTTP.Auth)
					}
					w := httptest.NewRecorder()
					b.ServeHTTP(w, r)
					if signInRefused[step.ID] {
						checkSignInRefusal(t, w)
						return
					}
					if w.Code != want.Status {
						t.Fatalf("status = %d, want %d, body = %.1000s", w.Code, want.Status, w.Body.String())
					}
					if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
						t.Errorf("Content-Type = %q", got)
					}
					if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
						t.Errorf("Access-Control-Allow-Origin = %q, want absent", got)
					}
					if want.RevisionNumbers != nil {
						var rows []struct {
							RevisionNo int `json:"revision_no"`
						}
						if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
							t.Fatal(err)
						}
						numbers := make([]int, len(rows))
						for i, row := range rows {
							numbers[i] = row.RevisionNo
						}
						if !slices.Equal(numbers, want.RevisionNumbers) {
							t.Errorf("revision order = %v, want %v", numbers, want.RevisionNumbers)
						}
					} else if got := w.Body.String(); got != want.Body {
						t.Errorf("body = %s\nwant = %s", got, want.Body)
					}
				})
				if step.ID == "current-ignores-query-at" {
					t.Run("head", func(t *testing.T) {
						r := httptest.NewRequest(http.MethodHead, step.HTTP.Path, nil)
						r.Header.Set("Authorization", step.HTTP.Auth)
						w := httptest.NewRecorder()
						b.ServeHTTP(w, r)
						if w.Code != http.StatusMethodNotAllowed {
							t.Fatalf("HEAD status = %d, want 405", w.Code)
						}
					})
				}
			}
			if seen != len(expected[mode]) {
				t.Errorf("checked %d oracle responses, want %d", seen, len(expected[mode]))
			}
		})
	}
}

func readRadioConfigurationFixture(t *testing.T, name string, value any) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func TestRadioConfigurationReadAfterRestoreStarts(t *testing.T) {
	pool, err := sql.Open(nodeTextDriver, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	b := &backend{db: &farmDB{pool: pool}}
	ctx := context.Background()
	exec := func(query string) {
		t.Helper()
		if _, err := b.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`
		CREATE TABLE installation_identity (singleton_id INTEGER, installation_uuid TEXT, recovery_state TEXT);
		INSERT INTO installation_identity VALUES (1, 'previous-installation', 'ACTIVE');
		CREATE TABLE device_radio_configuration_revisions
			(device_eui TEXT, installation_uuid TEXT, revision_no INTEGER, revision_uuid TEXT,
			 effective_from TEXT, supersedes_revision_uuid TEXT);
		INSERT INTO device_radio_configuration_revisions VALUES
			('A8404100000000A1', 'previous-installation', 1, 'old-revision', '2000-01-01', NULL),
			('A8404100000000A1', 'next-installation', 1, 'next-revision', '2000-01-01', NULL);
	`)
	var authorizedInstallation storedValue
	if err := b.db.QueryRowContext(ctx, activeInstallationUUIDSQL).Scan(&authorizedInstallation); err != nil {
		t.Fatal(err)
	}
	checkRead := func(revisions bool, wantInstallation string) {
		t.Helper()
		rows, err := b.radioConfigurationRows(ctx, "A8404100000000A1", authorizedInstallation, revisions)
		if err != nil {
			t.Fatal(err)
		}
		if wantInstallation == "" {
			if len(rows) != 0 {
				t.Error("current read returned a revision during restore")
			}
			return
		}
		if len(rows) != 1 || rows[0].Get("installation_uuid").MustString() != wantInstallation {
			t.Errorf("expected one revision for %s", wantInstallation)
		}
	}
	checkRead(false, "previous-installation")
	// Commit the identity change after authorization has selected an installation.
	exec("UPDATE installation_identity SET recovery_state='RESTORING' WHERE singleton_id=1")
	checkRead(false, "")
	checkRead(true, "previous-installation")
	exec("UPDATE installation_identity SET recovery_state='ACTIVE', installation_uuid='next-installation' WHERE singleton_id=1")
	checkRead(false, "next-installation")
}

func TestRadioConfigurationReadInitializesAndReusesSecret(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	paths := authSecretPaths()
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	b := &backend{}
	checkRejected := func(suffix string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/devices/A8404100000000A1/radio-configuration"+suffix, nil)
		r.Header.Set("Authorization", "Bearer e30.invalid")
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized || w.Body.String() != `{"error":"Invalid token"}` {
			t.Errorf("status = %d, body = %s", w.Code, w.Body.String())
		}
	}
	checkRejected("")
	generated, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(generated) == 0 || info.Mode().Perm() != 0600 {
		t.Fatal("provisioned signing secret is empty or has unexpected permissions")
	}
	checkRejected("/revisions")
	reused, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, reused) {
		t.Fatal("revision read replaced the signing secret")
	}
	if _, err := os.Stat(paths[1]); !os.IsNotExist(err) {
		t.Errorf("fallback signing secret should be absent, stat error = %v", err)
	}
}
