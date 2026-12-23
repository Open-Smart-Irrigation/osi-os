package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func TestJournalCatalogRetriesInvalidatedScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		twice bool
	}{
		{name: "single_invalidation"},
		{name: "repeated_invalidation", twice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openTestFarmDB("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			b := &backend{db: db}
			historyRun(t, b,
				"CREATE TABLE users(id INTEGER, user_uuid TEXT, role TEXT, disabled_at TEXT)",
				"INSERT INTO users VALUES(1, 'actor', 'researcher', NULL)",
				"CREATE TABLE irrigation_zones(user_id INTEGER, zone_uuid TEXT, deleted_at TEXT)",
				"CREATE TABLE user_zone_assignments(user_uuid TEXT, zone_uuid TEXT, deleted_at TEXT)",
				"CREATE TABLE journal_plots(owner_user_uuid TEXT, plot_uuid TEXT, deleted_at TEXT)",
				"CREATE TABLE user_plot_assignments(user_uuid TEXT, plot_uuid TEXT, deleted_at TEXT)",
			)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			hold, _ := db.gate.enqueue()
			release := func() {
				if hold != nil {
					db.gate.remove(hold)
					hold = nil
				}
			}
			defer release()

			actor := storedOf("actor")
			done := make(chan *journalReadProblem, 1)
			go func() {
				_, failure := b.journalCatalogOwner(ctx, journalReadPrincipal{actor: "actor", owner: actor}, jsvalue.Obj())
				done <- failure
			}()
			waitForFarmQueue(t, ctx, db, 2)
			b.invalidateScope(actor)
			if tc.twice {
				// Advance the held gate past each query in the first scope
				// load, then hold the first query of the retry.
				for range 3 {
					next, ready := db.gate.enqueue()
					release()
					hold = next
					select {
					case <-ready:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					waitForFarmQueue(t, ctx, db, 2)
				}
				b.invalidateScope(actor)
			}
			release()
			select {
			case failure := <-done:
				if tc.twice {
					want := journalReadProblem{503, "internal_error", "scope changed during read"}
					if failure == nil || *failure != want {
						t.Fatalf("repeated invalidation gave %v, want %v", failure, want)
					}
				} else {
					key, _ := actor.key()
					if _, ok := b.scopes.Load(key); failure != nil || !ok {
						t.Fatalf("single invalidation did not retry and cache the new scope: %v", failure)
					}
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestJournalCatalogControls(t *testing.T) {
	var fixture struct {
		Steps []struct {
			ID, SQL string
			HTTP    struct{ Method, Path, Auth string }
		}
	}
	data, err := os.ReadFile("../../../harness/scenarios/wp15-journal-catalog-controls.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", scoped)
			t.Setenv("AUTH_TOKEN_SECRET", "synthetic-smoke-secret")
			t.Setenv("DEVICE_EUI", "00:16:c0:01:f1:00:00:01")
			t.Setenv("DEVICE_EUI_CONFIDENCE", " Authoritative ")
			db, err := openDB(copySeed(t, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			b := &backend{db: db}
			responses := make(map[string]*httptest.ResponseRecorder)
			for _, step := range fixture.Steps {
				if step.SQL != "" {
					historyRun(t, b, step.SQL)
					continue
				}
				responses[step.ID] = journalReadRequest(b, step.HTTP.Method, step.HTTP.Path, step.HTTP.Auth)
				// The gate answers this step over HTTP; the route's own
				// farm-wide hint must still be fresh behind it.
				if step.ID == "fresh-farm-wide-hint-for-disabled-cached-account" {
					responses["route-farm-wide-hint"] = routeBehindGate(b, openJournal((*backend).serveJournalCatalog), step.HTTP.Path, step.HTTP.Auth, nil)
				}
			}
			for _, name := range []string{"missing-bearer", "wrong-signature", "missing-expiry", "wrong-username"} {
				checkJournalHTTP(t, responses[name], 401, `{"error":"unauthorized","message":"Unauthorized","details":null}`)
			}
			for _, name := range []string{"expired-bearer", "fractional-user-id", "unknown-principal",
				"disabled-account", "fresh-farm-wide-hint-for-disabled-cached-account"} {
				checkSignInRefusal(t, responses[name])
			}
			checkJournalHTTP(t, responses["missing-catalog-state"], 500, `{"error":"internal_error","message":"Journal request failed"}`)
			for _, name := range []string{"case-variant", "trailing-slash"} {
				checkJournalHTTP(t, responses[name], 404, `{"error":"not_found","message":"Journal endpoint was not found"}`)
			}
			// The paired HTTP replay checks the wire body. ResponseRecorder does not suppress it.
			checkJournalHTTP(t, responses["head"], http.StatusNotFound, "")

			type term struct {
				Code          string
				Labels        json.RawMessage
				Constraints   json.RawMessage
				CatalogErrors []string `json:"catalog_errors"`
			}
			type catalog struct {
				Version     int    `json:"catalog_version"`
				CatalogHash string `json:"catalog_hash"`
				Vocab       []term
				Templates   []struct {
					Code       string
					Version    int
					Definition json.RawMessage
				}
				Products []struct {
					ProductUUID string `json:"product_uuid"`
					Active      int
				}
				Mappings []map[string]json.RawMessage
				Capture  struct {
					FarmWide bool `json:"farm_wide"`
				} `json:"capture_permissions"`
			}
			read := func(name string) catalog {
				t.Helper()
				w := responses[name]
				checkJournalHTTP(t, w, 200, "")
				var body catalog
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Version <= 0 || body.CatalogHash == "" || len(body.Vocab) == 0 || len(body.Templates) == 0 {
					t.Fatalf("%s lacks the seeded core catalog", name)
				}
				return body
			}
			customCodes := func(body catalog) []string {
				var codes []string
				for _, item := range body.Vocab {
					if strings.HasPrefix(item.Code, "fixture-") {
						codes = append(codes, item.Code)
					}
				}
				return codes
			}
			owner := read("owner-summary")
			ownerCodes := customCodes(owner)
			if len(ownerCodes) != 2 || !owner.Capture.FarmWide {
				t.Fatalf("owner catalog codes %v, farm-wide %t", ownerCodes, owner.Capture.FarmWide)
			}
			for _, item := range owner.Vocab {
				if item.Labels != nil || item.Constraints != nil {
					t.Fatal("summary exposed definitions")
				}
			}
			definitions := read("owner-definitions")
			for _, item := range definitions.Vocab {
				if item.Code == "fixture-Z-owner" && (string(item.Labels) != `"Scalar label"` || string(item.Constraints) != "null" ||
					!reflect.DeepEqual(item.CatalogErrors, []string{"labels_json", "constraints_json"})) {
					t.Fatalf("scalar definition shape: %#v", item)
				}
			}
			for _, item := range definitions.Mappings {
				if _, exists := item["id"]; exists {
					t.Fatal("catalog exposed a mapping's storage id")
				}
			}
			var versions []int
			for _, item := range definitions.Templates {
				if item.Code == "fixture-versioned-template" {
					versions = append(versions, item.Version)
					if item.Version == 2 && string(item.Definition) != "42" {
						t.Fatalf("scalar definition = %s", item.Definition)
					}
				}
			}
			if !reflect.DeepEqual(versions, []int{1, 2}) {
				t.Fatalf("template versions = %v", versions)
			}
			if scoped == "1" {
				if read("viewer-own-summary").Capture.FarmWide || read("viewer-granted-plot").Capture.FarmWide ||
					read("neighbor-summary").Capture.FarmWide || !read("admin-summary").Capture.FarmWide {
					t.Fatal("farm-wide hint differs from the original actor's role")
				}
				for name, want := range map[string][]string{
					"viewer-granted-plot": ownerCodes, "plot-priority": ownerCodes,
					"viewer-granted-zone": {"fixture-neighbor"}, "viewer-own-summary": {"fixture-viewer"},
				} {
					if got := customCodes(read(name)); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s custom terms = %v, want %v", name, got, want)
					}
				}
				checkJournalHTTP(t, responses["admin-no-plot-grant"], 404, `{"error":"internal_error","message":"plot not found","details":null}`)
				checkJournalHTTP(t, responses["filtered-plot-from-other-gateway"], 404, `{"error":"not_found","message":"Plot was not found","details":null}`)
				checkJournalHTTP(t, responses["invalid-filter"], 400, `{"error":"invalid_uuid","message":"plot_uuid must be a UUID","details":null}`)
				if read("route-farm-wide-hint").Capture.FarmWide {
					t.Fatal("fresh hint allowed the newly disabled account")
				}
			} else {
				if !read("viewer-own-summary").Capture.FarmWide ||
					!reflect.DeepEqual(customCodes(read("viewer-granted-plot")), []string{"fixture-viewer"}) {
					t.Fatal("legacy owner or hint changed")
				}
			}
		})
	}
}

func TestJournalCatalogRejectsUnreadyIdentityAndMissingSecret(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("DEVICE_EUI_CONFIDENCE", "provisional")
	b := &backend{}
	const path = "/api/journal/catalog"
	checkJournalHTTP(t, historyRequest(b, "GET", path, ""), 401, `{"error":"unauthorized","message":"Unauthorized","details":null}`)
	token := historySessionToken(t, 1, "owner")
	checkJournalHTTP(t, historyRequest(b, "GET", path, token), 503, `{"error":"auth_unavailable","message":"Journal authentication is unavailable","details":null}`)
	for _, name := range []string{"data/db/osi_auth_token_secret", "var/lib/node-red/.node-red/osi_auth_token_secret"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected secret file status %v", err)
		}
	}
	// Signed sessions reach the gate's account check, so seed an enabled account.
	b = newHistoryWorkspacesBackend(t, "0")
	mustChange := historySignedToken(`{"iat":4102444800000,"userId":1,"username":"owner","exp":4102444800000,"mustChangePassword":true}`)
	passwordGate := historyRequest(b, "GET", path, mustChange)
	if passwordGate.Code != 403 || passwordGate.Body.String() !=
		`{"code":"password_change_required","message":"Set a new password to continue."}` ||
		passwordGate.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("password-change gate: %d %s", passwordGate.Code, passwordGate.Body)
	}
	checkJournalHTTP(t, journalReadRequest(b, "GET", path, historySessionToken(t, 1, "owner")), 503, `{"error":"gateway_identity_unavailable","message":"Gateway identity is not ready","details":null}`)
}

func checkJournalHTTP(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || body != "" && body != w.Body.String() ||
		w.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,PUT,OPTIONS" ||
		w.Header().Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
		t.Fatalf("Journal response: %d %.400s %v; want %d %q", w.Code, w.Body.String(), w.Header(), status, body)
	}
}

func TestJournalCatalogStateRetry(t *testing.T) {
	state := func(version int) journalCatalogState {
		return journalCatalogState{version: storedOf(int64(version)), hash: storedOf("fixture-hash")}
	}
	for _, tc := range []struct {
		name        string
		versions    []int
		wantReads   int
		wantVersion int
	}{
		{"stabilizes on the second load", []int{1, 2, 2}, 2, 2},
		{"drifts three times", []int{1, 2, 3, 4}, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stateReads, coreReads int
			got, rows, err := stableJournalCore(func() (journalCatalogState, error) {
				current := state(tc.versions[stateReads])
				stateReads++
				return current, nil
			}, func() (journalCatalogRows, error) {
				coreReads++
				return journalCatalogRows{vocab: []jsvalue.Value{jsvalue.Num(float64(coreReads))}}, nil
			})
			if coreReads != tc.wantReads || stateReads != coreReads+1 || (err == nil) != (tc.wantVersion > 0) {
				t.Fatalf("state reads %d, core reads %d, error %v", stateReads, coreReads, err)
			}
			if err == nil && (got.version.number() != float64(tc.wantVersion) || len(rows.vocab) != 1 ||
				rows.vocab[0].Num != float64(tc.wantReads)) {
				t.Fatalf("stable state or rows came from the wrong attempt")
			}
		})
	}
}
