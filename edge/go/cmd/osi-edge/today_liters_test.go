package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

const litersPath = "/api/v1/devices/" + membershipValve + "/today-liters"
const litersAt = "2026-03-29T01:30:00.000Z"
const litersEmpty = `{"liters":null,"source":"none"}`

func litersFixture(t *testing.T) grantFixture {
	t.Helper()
	g := newGrantFixture(t, "zone")
	historyRun(t, g.b, membershipRows, "UPDATE users SET role='viewer' WHERE id=2")
	g.b.todayLitersNow = func() time.Time { return time.Date(2026, 3, 29, 12, 0, 0, 0, time.UTC) }
	return g
}

func litersInsert(t *testing.T, g grantFixture, id, at, source string, volume any) {
	t.Helper()
	_, err := g.b.db.Exec(`INSERT INTO valve_actuation_expectations
(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,estimated_gross_liters,volume_source,created_at)
VALUES(?,?,?,60,?,?,?,?)`, id, membershipValve, at, at, volume, source, at)
	if err != nil {
		t.Fatal(err)
	}
}

func litersRead(t *testing.T, g grantFixture, path, token string, status int) jsvalue.Value {
	t.Helper()
	before := historyPreferenceChangeCount(t, g.b)
	result := g.request(t, "GET", path, token, "", status)
	if historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("today-liters wrote rows")
	}
	return result
}

func TestValveTodayLitersOptIn(t *testing.T) {
	g := newGrantFixture(t, "zone")
	for _, method := range []string{"GET", "HEAD", "OPTIONS", "POST"} {
		if w := historyPreferenceRequest(g.b, method, litersPath, g.admin, "", ""); w.Code != 404 {
			t.Fatalf("%s returned %d", method, w.Code)
		}
	}
	g.b.todayLitersNow = cfClock
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), litersEmpty)
	wantAllow(t, historyPreferenceRequest(g.b, "OPTIONS", litersPath, "", "", ""), "GET,HEAD")
	if w := historyPreferenceRequest(g.b, "POST", litersPath, g.admin, "", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestValveTodayLitersSession(t *testing.T) {
	g := litersFixture(t)
	for _, mode := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		jwrWant(t, litersRead(t, g, litersPath, "", 401), `{"message":"Unauthorized"}`)
		jwrWant(t, litersRead(t, g, litersPath, "Bearer bad", 401), `{"message":"Invalid token"}`)
		litersRead(t, g, litersPath, historySignedToken(`{"userId":1,"username":"farmer","exp":1}`), 401)
		wrong := historySessionToken(t, 1, "other")
		if mode == "1" {
			jwrWant(t, litersRead(t, g, litersPath, wrong, 403), `{"message":"forbidden"}`)
		} else {
			jwrWant(t, litersRead(t, g, litersPath, wrong, 200), litersEmpty)
		}
	}
	g.b.historyExec(t, "UPDATE users SET disabled_at='2026-01-01' WHERE id=2")
	litersRead(t, g, litersPath, g.collab, 401)
}

func TestValveTodayLitersScope(t *testing.T) {
	g := litersFixture(t)
	litersInsert(t, g, "one", litersAt, "measured_flow_meter", 7)
	path := strings.Replace(litersPath, membershipValve, "%20a840410000000001%20", 1)
	for _, mode := range []string{"1", "0"} {
		t.Setenv("OSI_SCOPED_ACCESS", mode)
		jwrWant(t, litersRead(t, g, path, g.collab, 200), `{"liters":7,"source":"measured_flow_meter"}`)
		g.b.historyExec(t, "UPDATE devices SET irrigation_zone_id=NULL WHERE name='Valve'")
		jwrWant(t, litersRead(t, g, litersPath, g.collab, 200), "7", "liters")
		jwrWant(t, litersRead(t, g, strings.Replace(litersPath, membershipValve, "unseen", 1), g.admin, 200), litersEmpty)
		jwrWant(t, litersRead(t, g, strings.Replace(litersPath, membershipValve, "%20", 1), g.admin, 400), `{"message":"deveui required"}`)
	}
}

func TestValveTodayLitersTotals(t *testing.T) {
	g := litersFixture(t)
	litersInsert(t, g, "first", litersAt, "z", 1)
	litersInsert(t, g, "second", litersAt, "a", 4)
	litersInsert(t, g, "third", litersAt, "z", 3)
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), `{"liters":4,"source":"z"}`)
	litersInsert(t, g, "fourth", litersAt, "a", 0.04)
	litersInsert(t, g, "fifth", litersAt, "a", 0.04)
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), `{"liters":4.1,"source":"a"}`)
	litersInsert(t, g, "half", litersAt, "estimated_duration_flow_rate", 5.25)
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), `{"liters":5.3,"source":"estimated_duration_flow_rate"}`)
}

func TestValveTodayLitersZero(t *testing.T) {
	g := litersFixture(t)
	for i, v := range []any{nil, "invalid", "Infinity", "-Infinity"} {
		litersInsert(t, g, fmt.Sprint(i), litersAt, "meter", v)
	}
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), litersEmpty)
	litersInsert(t, g, "zero", litersAt, "", 0)
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), `{"liters":0,"source":"unknown"}`)
}

func TestValveTodayLitersFilters(t *testing.T) {
	g := litersFixture(t)
	for _, id := range []string{"cancel", "stale", "other", "report", "broken", "badMarker"} {
		litersInsert(t, g, id, litersAt, "meter", 99)
	}
	litersInsert(t, g, "command", litersAt, "meter", 2)
	litersInsert(t, g, "legacy", litersAt, "meter", 3)
	historyRun(t, g.b,
		"UPDATE valve_actuation_expectations SET reconciliation_state='CANCELLED' WHERE expectation_id='cancel'",
		"UPDATE valve_actuation_expectations SET reconciliation_state='STALE_NO_OBSERVATION' WHERE expectation_id='stale'",
		"UPDATE valve_actuation_expectations SET device_eui='"+membershipSensor+"' WHERE expectation_id='other'",
		`UPDATE valve_actuation_expectations SET transport_json='{"physical_run":{"version":1,"source":"explicit_report","earliest_possible_start_at":null,"latest_possible_end_at":null}}' WHERE expectation_id='report'`,
		`UPDATE valve_actuation_expectations SET transport_json='{"physical_run":false}' WHERE expectation_id='badMarker'`,
		`UPDATE valve_actuation_expectations SET transport_json='{' WHERE expectation_id IN ('broken','command')`,
		"UPDATE valve_actuation_expectations SET command_id='stored' WHERE expectation_id='command'",
		`UPDATE valve_actuation_expectations SET transport_json='{"physical_run":null}', reconciliation_state='OBSERVED_COMPLETE' WHERE expectation_id='legacy'`)
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), `{"liters":5,"source":"meter"}`)
}

// Both transition days from the pinned X3 run-projection cases. The last
// instant is already tomorrow locally and still counts in the reference.
func TestValveTodayLitersMidnight(t *testing.T) {
	g := litersFixture(t)
	for _, c := range []struct {
		now  string
		rows []string
	}{
		{"2026-03-29T01:30:00Z", []string{"2026-03-28T22:59:59.999Z", "2026-03-28T23:00:00.000Z", "2026-03-29T00:59:59Z", "2026-03-29T01:00:00Z", "2026-03-29T22:00:00Z"}},
		{"2026-10-25T00:30:00Z", []string{"2026-10-24T21:59:59.999Z", "2026-10-24T22:00:00.000Z", "2026-10-25T00:59:59Z", "2026-10-25T01:00:00Z", "2026-10-25T23:00:00Z"}},
	} {
		now, err := time.Parse(time.RFC3339, c.now)
		if err != nil {
			t.Fatal(err)
		}
		g.b.historyExec(t, "DELETE FROM valve_actuation_expectations")
		for i, at := range c.rows {
			litersInsert(t, g, fmt.Sprint(i), at, "meter", (i+1)*10)
		}
		g.b.todayLitersNow = func() time.Time { return now.In(jstimezone.Location("Europe/Zurich")) }
		jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), "140", "liters")
		g.b.todayLitersNow = func() time.Time { return now.UTC() }
		jwrWant(t, litersRead(t, g, litersPath, g.admin, 200), "120", "liters")
	}
}

func TestValveTodayLitersFailure(t *testing.T) {
	g := litersFixture(t)
	// A temporary view masks the disposable fixture's table on this connection.
	g.b.historyExec(t, "CREATE TEMP VIEW valve_actuation_expectations AS SELECT 1 AS incomplete")
	jwrWant(t, litersRead(t, g, litersPath, g.admin, 500), `{"message":"Internal error"}`)
}
