package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

func TestLinkedLoginLegacyFallbackWithNumericPassword(t *testing.T) {
	path := copySeed(t, t.TempDir())
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	hash, err := auth.HashPassword(jsvalue.Str("synthetic-linked-password"), "$2b$04$abcdefghijklmnopqrstuu")
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO users
		(username,password_hash,created_at,auth_mode,server_username,server_password_hash,server_offline_verifier,server_offline_verifier_version)
		VALUES ('fixture-local','','2026-01-01','server','fixture-linked',?,?,1)`, hash, hash)
	if err != nil {
		t.Fatal(err)
	}

	// Missing v1 identity selects the fallback despite a stored verifier.
	// flows.json auth-process-result:176–181 calls bcryptjs.compareSync
	// with the original number, so auth-catch-http500 answers 500.
	t.Setenv("LINK_GATEWAY_DEVICE_EUI", "")
	t.Setenv("DEVICE_EUI", "")
	b := &backend{db: db}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"fixture-linked","password":123}`))
	r.Header.Set("Content-Type", "application/json")
	b.ServeHTTP(w, r)
	if w.Code != http.StatusInternalServerError || w.Body.String() != `{"message":"Authentication request failed"}` {
		t.Fatalf("linked numeric login = %d %s, want auth 500", w.Code, w.Body.String())
	}
}

func TestFirstAccountAdmin(t *testing.T) {
	for _, mode := range []struct{ name, env, closed string }{
		{"scoped off", "", "Registration is closed: this gateway already has an account. Sign in with an existing account."},
		{"scoped on", "1", "Public registration is closed. Ask an administrator to create your account, or contact the gateway operator for account recovery."},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode.env)
			refused := `{"message":"` + mode.closed + `"}`
			open := func(t *testing.T) *backend {
				db, err := openDB(copySeed(t, t.TempDir()))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				return &backend{db: db}
			}
			register := func(b *backend, username string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{"username":"`+username+`","password":"synthetic-password"}`))
				r.Header.Set("Content-Type", "application/json")
				b.ServeHTTP(w, r)
				return w
			}
			onlyAccount := func(t *testing.T, b *backend, wantRole string) {
				t.Helper()
				var count int
				var role string
				if err := b.db.QueryRow("SELECT COUNT(*), MIN(role) FROM users").Scan(&count, &role); err != nil {
					t.Fatal(err)
				}
				if count != 1 || role != wantRole {
					t.Fatalf("users = %d with role %q, want 1 %q", count, role, wantRole)
				}
			}

			t.Run("fresh", func(t *testing.T) {
				b := open(t)
				if w := register(b, "fixture-first"); w.Code != http.StatusCreated {
					t.Fatalf("first registration = %d %s, want 201", w.Code, w.Body.String())
				}
				onlyAccount(t, b, "admin")
			})

			t.Run("concurrent", func(t *testing.T) {
				b := open(t)
				start := make(chan struct{})
				results := make([]*httptest.ResponseRecorder, 2)
				var done sync.WaitGroup
				for i, username := range []string{"fixture-one", "fixture-two"} {
					done.Add(1)
					go func() {
						defer done.Done()
						<-start
						results[i] = register(b, username)
					}()
				}
				close(start)
				done.Wait()
				created, rejected := 0, 0
				for _, w := range results {
					switch {
					case w.Code == http.StatusCreated:
						created++
					case w.Code == http.StatusForbidden && w.Body.String() == refused:
						rejected++
					default:
						t.Errorf("registration = %d %s", w.Code, w.Body.String())
					}
				}
				if created != 1 || rejected != 1 {
					t.Fatalf("created = %d, rejected = %d, want 1 and 1", created, rejected)
				}
				onlyAccount(t, b, "admin")
			})

			t.Run("existing researcher", func(t *testing.T) {
				b := open(t)
				if _, err := b.db.Exec("INSERT INTO users (username, password_hash, created_at, role) VALUES ('fixture-researcher', '', '2026-01-01', 'researcher')"); err != nil {
					t.Fatal(err)
				}
				if w := register(b, "fixture-other"); w.Code != http.StatusForbidden || w.Body.String() != refused {
					t.Fatalf("second account = %d %s, want 403 %s", w.Code, w.Body.String(), refused)
				}
				if w := register(b, "fixture-researcher"); w.Code != http.StatusBadRequest || w.Body.String() != `{"message":"Username already exists"}` {
					t.Fatalf("duplicate = %d %s, want 400", w.Code, w.Body.String())
				}
				onlyAccount(t, b, "researcher")
			})
		})
	}
}
