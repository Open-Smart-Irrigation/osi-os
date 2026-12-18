package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type recentActuationsFixtureStep struct {
	ID   string
	SQL  string
	HTTP struct {
		Method  string
		Path    string
		Headers map[string]string
	}
}

func newRecentActuationsFixture(t *testing.T, suffix, scoped string) (*backend, map[string]recentActuationsFixtureStep) {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", "synthetic-smoke-secret")
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	body, err := os.ReadFile("../../../harness/scenarios/wave2-recent-actuations" + suffix + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct{ Steps []recentActuationsFixtureStep }
	if err := json.Unmarshal(body, &scenario); err != nil {
		t.Fatal(err)
	}
	steps := make(map[string]recentActuationsFixtureStep)
	for _, step := range scenario.Steps {
		steps[step.ID] = step
	}
	return &backend{db: db}, steps
}

func (step recentActuationsFixtureStep) seed(t *testing.T, b *backend) {
	t.Helper()
	for _, statement := range strings.Split(step.SQL, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := b.db.Exec(statement); err != nil {
			t.Fatalf("%s fixture: %v", step.ID, err)
		}
	}
}

func (step recentActuationsFixtureStep) serve(b *backend) *httptest.ResponseRecorder {
	r := httptest.NewRequest(step.HTTP.Method, step.HTTP.Path, nil)
	for name, value := range step.HTTP.Headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}

func (step recentActuationsFixtureStep) request(t *testing.T, b *backend, status int) string {
	t.Helper()
	w := step.serve(b)
	if w.Code != status || w.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Methods") != "GET,POST,PUT,DELETE,OPTIONS" ||
		w.Header().Get("Access-Control-Allow-Headers") != "Content-Type,Authorization" {
		t.Fatalf("%s: status %d (want %d), headers %v, body %s", step.ID, w.Code, status, w.Header(), w.Body.String())
	}
	return w.Body.String()
}

func recentActuationsResponseRows(t *testing.T, body string) []json.RawMessage {
	t.Helper()
	var response struct {
		GeneratedAt string
		Actuations  []json.RawMessage
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", response.GeneratedAt); err != nil || response.Actuations == nil {
		t.Fatalf("bad success envelope: %s", body)
	}
	return response.Actuations
}

func checkRecentActuation(t *testing.T, row json.RawMessage, id, status string) {
	t.Helper()
	var actuation struct{ ExpectationID, Status string }
	if err := json.Unmarshal(row, &actuation); err != nil {
		t.Fatal(err)
	}
	if actuation.ExpectationID != id || actuation.Status != status {
		t.Fatalf("want (%s, %s), got %s", id, status, row)
	}
}

func TestRecentActuationsLegacy(t *testing.T) {
	b, steps := newRecentActuationsFixture(t, "", "")
	steps["accounts"].seed(t, b)
	if rows := recentActuationsResponseRows(t, steps["empty"].request(t, b, 200)); len(rows) != 0 {
		t.Fatalf("expected empty actuations: %s", rows)
	}
	for _, test := range []struct {
		id, body string
	}{
		{"missing", `{"message":"Unauthorized"}`},
		{"invalid", `{"message":"Invalid token"}`},
		{"wrong-name", `{"message":"User not found"}`},
	} {
		if got := steps[test.id].request(t, b, 401); got != test.body {
			t.Fatalf("%s: got %s, want %s", test.id, got, test.body)
		}
	}

	// The sign-in gate refuses these before the route.
	for _, id := range []string{"expired", "unknown", "signed-null", "claim-coercion"} {
		t.Run(id, func(t *testing.T) { checkSignInRefusal(t, steps[id].serve(b)) })
	}

	steps["seed"].seed(t, b)
	rows := recentActuationsResponseRows(t, steps["owner-and-status"].request(t, b, 200))
	expected := [][2]string{
		{"cancelled", "CANCELLED"}, {"failed", "COMMAND_FAILED"}, {"complete", "COMPLETED"},
		{"running", "RUNNING"}, {"close-timeout", "CLOSE_TIMEOUT"}, {"pending", "PENDING_OPEN"},
		{"open-timeout", "OPEN_TIMEOUT"},
	}
	if len(rows) != len(expected) {
		t.Fatalf("want %d actuations, got %s", len(expected), rows)
	}
	for i, check := range expected {
		checkRecentActuation(t, rows[i], check[0], check[1])
	}
	const cancelled = `{"expectationId":"cancelled","deviceEui":"A840410000000001","deviceName":"Valve A","zoneId":71,"zoneName":"Historical zone","commandId":"failed-command","commandedAt":"2026-01-01T00:00:09Z","commandedDurationSeconds":120,"expectedCloseAt":"2000-01-01T00:00:00Z","observedOpenAt":null,"observedCloseAt":null,"estimatedGrossLiters":25,"flowRateLpm":12.5,"reconciliationState":"CANCELLED","cancelReason":"operator","trigger":"manual","commandResult":"REJECTED","commandResultDetail":"synthetic cause","commandAppliedAt":"2026-01-01T00:00:01Z","status":"CANCELLED"}`
	if got := string(rows[0]); got != cancelled {
		t.Fatalf("cancelled wire row: got %s, want %s", got, cancelled)
	}
	if got := string(rows[5]); !strings.Contains(got, `"commandedDurationSeconds":null`) ||
		!strings.Contains(got, `"estimatedGrossLiters":null`) || !strings.Contains(got, `"observedOpenAt":null`) {
		t.Fatalf("pending row should preserve JS numeric and empty-string serialization: %s", got)
	}
	checkSignInRefusal(t, steps["disabled-owner-in-legacy"].serve(b))
	// Enabled again, the second owner sees only its own actuation.
	if _, err := b.db.Exec("UPDATE users SET disabled_at=NULL WHERE id=72"); err != nil {
		t.Fatal(err)
	}
	other := recentActuationsResponseRows(t, steps["disabled-owner-in-legacy"].request(t, b, 200))
	if len(other) != 1 {
		t.Fatalf("want one actuation for the second owner, got %s", other)
	}
	checkRecentActuation(t, other[0], "other-owner", "PENDING_OPEN")
	variant := recentActuationsResponseRows(t, steps["case-and-ignored-query"].request(t, b, 200))
	if len(variant) != len(expected) {
		t.Fatalf("query parameters narrowed the result: %s", variant)
	}

	steps["limit-seed"].seed(t, b)
	rows = recentActuationsResponseRows(t, steps["limit-after-filter"].request(t, b, 200))
	if len(rows) != 50 {
		t.Fatalf("want 50 after dropping report-only rows, got %d", len(rows))
	}
	checkRecentActuation(t, rows[0], "cancelled", "CANCELLED")
	checkRecentActuation(t, rows[49], "older-13", "PENDING_OPEN")
	var state string
	if err := b.db.QueryRowContext(t.Context(), "SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id='close-timeout'").Scan(&state); err != nil || state != "PENDING_OBSERVATION" {
		t.Fatalf("read changed reconciliation state: %q, err %v", state, err)
	}

	if _, err := b.db.Exec("DROP TABLE valve_actuation_expectations"); err != nil {
		t.Fatal(err)
	}
	if got := steps["owner-and-status"].request(t, b, 500); got != `{"message":"SQLITE_ERROR: no such table: valve_actuation_expectations"}` {
		t.Fatalf("query failure envelope: %s", got)
	}
}

func TestRecentActuationsScoped(t *testing.T) {
	b, steps := newRecentActuationsFixture(t, "-scoped", "1")
	steps["seed"].seed(t, b)
	for _, test := range []struct {
		id     string
		status int
		body   string
	}{
		{"missing-uuid", 401, `{"message":"Unauthorized"}`},
	} {
		if got := steps[test.id].request(t, b, test.status); got != test.body {
			t.Fatalf("%s: got %s, want %s", test.id, got, test.body)
		}
	}
	checkSignInRefusal(t, steps["disabled"].serve(b))
	checkSignInRefusal(t, steps["unknown"].serve(b))
	rows := recentActuationsResponseRows(t, steps["viewer-all-devices-no-zone-grants"].request(t, b, 200))
	if len(rows) != 2 {
		t.Fatalf("enabled viewer should see both actuations, got %s", rows)
	}
	checkRecentActuation(t, rows[0], "scoped-other", "PENDING_OPEN")
	checkRecentActuation(t, rows[1], "scoped-own", "PENDING_OPEN")
}

func TestRecentActuationGrace(t *testing.T) {
	closeAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	row := recentActuationRow{expectedClose: storedOf("2026-01-01T13:00:00+01:00")}
	boundary := closeAt.Add(30 * time.Minute)
	for _, test := range []struct {
		open any
		at   time.Time
		want string
	}{
		{nil, boundary, "PENDING_OPEN"},
		{nil, boundary.Add(time.Millisecond), "OPEN_TIMEOUT"},
		{"seen", boundary, "RUNNING"},
		{"seen", boundary.Add(time.Millisecond), "CLOSE_TIMEOUT"},
	} {
		row.opened = storedOf(test.open)
		if got := row.status(test.at, time.UTC); got != test.want {
			t.Errorf("opened %v at %s: got %s, want %s", test.open, test.at, got, test.want)
		}
	}
}
