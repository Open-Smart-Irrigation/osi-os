package main

import (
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
					if w.Code != want.Status {
						t.Fatalf("status = %d, want %d, body = %.1000s", w.Code, want.Status, w.Body.String())
					}
					if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
						t.Errorf("Content-Type = %q", got)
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

func TestRadioConfigurationReadDoesNotProvisionSecret(t *testing.T) {
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	for _, secret := range authSecretPaths() {
		if err := os.MkdirAll(filepath.Dir(secret), 0700); err != nil {
			t.Fatal(err)
		}
	}
	b := &backend{}
	r := httptest.NewRequest(http.MethodGet, "/api/devices/A8404100000000A1/radio-configuration", nil)
	r.Header.Set("Authorization", "Bearer abc.def")
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	if w.Code != 500 || w.Body.String() != `{"error":"AUTH_TOKEN_SECRET or JWT_SECRET must be configured"}` {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	for _, secret := range authSecretPaths() {
		if _, err := os.Stat(secret); !os.IsNotExist(err) {
			t.Errorf("expected %s to be absent, stat error = %v", secret, err)
		}
	}
}
