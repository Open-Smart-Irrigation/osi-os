package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

// The expected status, headers, and JSON field order come from the pinned
// zone-rain-source-fn and osi-rain.zoneRainSourceView.
func TestZoneRainSourceRead(t *testing.T) {
	const (
		unauthorized = `{"error":"Unauthorized"}`
		invalidToken = `{"error":"Invalid token"}`
		missing      = `{"error":"Zone not found"}`
		forbidden    = `{"error":"Forbidden"}`
		invalidID    = `{"error":"Invalid zone ID"}`
		noGauges     = `{"state":"none","selected_deveui":null,"basis":null,"candidates":[],"suggested_deveui":null}`
		single       = `{"state":"selected","selected_deveui":"A840410000000001","basis":"only_candidate","candidates":[{"deveui":"A840410000000001","name":"Station only","type_id":"SENSECAP_S2120","via":"weather_station"}],"suggested_deveui":null}`
		scopedSingle = `{"state":"selected","selected_deveui":"A840410000000001","basis":"only_candidate","candidates":[{"deveui":"A840410000000001","name":"Gauge","type_id":"AQUASCOPE_LORAIN","via":"direct"}],"suggested_deveui":null}`
		nameMissing  = `{"state":"selected","selected_deveui":"A840410000000010","basis":"only_candidate","candidates":[{"deveui":"A840410000000010","name":null,"type_id":"AQUASCOPE_LORAIN","via":"direct"}],"suggested_deveui":null}`
		multiple     = `[{"deveui":"A840410000000005","name":"Direct LoRain","type_id":"AQUASCOPE_LORAIN","via":"direct"},` +
			`{"deveui":"A840410000000009","name":"Another LoRain","type_id":"AQUASCOPE_LORAIN","via":"direct"},` +
			`{"deveui":"A840410000000004","name":"K�","type_id":"SENSECAP_S2120","via":"direct"},` +
			`{"deveui":"A840410000000003","name":"Counter","type_id":"DRAGINO_LSN50","via":"direct"},` +
			`{"deveui":"A840410000000002","name":"Station","type_id":"AQUASCOPE_LORAIN","via":"weather_station"}]`
		ambiguous = `{"state":"ambiguous","selected_deveui":null,"basis":null,"candidates":` + multiple + `,"suggested_deveui":"A840410000000005"}`
		explicit  = `{"state":"selected","selected_deveui":"A840410000000002","basis":"explicit","candidates":` + multiple + `,"suggested_deveui":null}`
	)

	// The sign-in gate refuses these before the route.
	signInRefused := zoneRainExpectation{401, unauthorizedResponse}
	t.Run("legacy", func(t *testing.T) {
		testZoneRainScenario(t, "0", "wave2-zone-rain-source.json", map[string]zoneRainExpectation{
			"missing-token":        {401, unauthorized},
			"bad-token":            {401, invalidToken},
			"signed-null":          signInRefused,
			"absent-selection-row": {200, ambiguous},
			"no-gauges":            {200, noGauges},
			"only-station":         {200, single},
			"other-owner":          {404, missing},
			"deleted-zone":         {404, missing},
			"uuid-missing-legacy":  {200, noGauges},
			"name-lookup-miss":     {200, nameMissing},
			"fractional-id":        {400, invalidID},
			"null-selection":       {200, ambiguous},
			"explicit-station":     {200, explicit},
			"stale-selection":      {200, ambiguous},
		})
	})
	t.Run("scoped", func(t *testing.T) {
		b, authorization := testZoneRainScenario(t, "1", "wave2-zone-rain-source-scoped.json", map[string]zoneRainExpectation{
			"cross-owner-no-grant":           {200, scopedSingle},
			"missing-uuid":                   {404, missing},
			"deleted-zone":                   {404, missing},
			"unknown-account-missing-zone":   {403, forbidden},
			"disabled-account-missing-zone":  signInRefused,
			"disabled-account-existing-zone": signInRefused,
			"invalid-id-precedes-account":    signInRefused,
		})
		// The id check still precedes the route's account check: an enabled
		// account under another name passes the gate.
		b.historyExec(t, "UPDATE users SET disabled_at=NULL, username='renamed' WHERE id=1")
		w := historyRequest(b, "GET", "/api/irrigation-zones/16junk/rain-source", authorization)
		if w.Code != 400 || w.Body.String() != invalidID {
			t.Fatalf("got %d %s, want 400 %s", w.Code, w.Body.String(), invalidID)
		}
	})
}

type zoneRainExpectation struct {
	status int
	body   string
}

func testZoneRainScenario(t *testing.T, scoped, file string, expected map[string]zoneRainExpectation) (*backend, string) {
	t.Helper()
	const fixtureSecret = "synthetic-smoke-secret"
	t.Setenv("AUTH_TOKEN_SECRET", fixtureSecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}

	// Stand in for harness registration and login with the equivalent user
	// row and a session produced by the shared token issuer.
	if _, err := db.Exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
		VALUES(1,'farmer','synthetic-unused','2026-01-01','admin','rain-farmer')`); err != nil {
		t.Fatal(err)
	}
	token, err := auth.Issue(fixtureSecret, jsvalue.Num(1), jsvalue.Str("farmer"), jsvalue.Obj(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}

	path := "../../../harness/scenarios/" + file
	fixture, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var scenario struct {
		Steps []struct {
			ID, SQL string
			HTTP    struct {
				Method, Path, Auth string
			}
		}
	}
	if err := json.Unmarshal(fixture, &scenario); err != nil {
		t.Fatal(err)
	}

	for _, step := range scenario.Steps {
		if step.ID == "register" || step.ID == "login" {
			continue
		}
		if step.SQL != "" {
			for _, statement := range strings.Split(strings.TrimSuffix(step.SQL, ";"), ";\n") {
				if _, err := db.Exec(statement); err != nil {
					t.Fatalf("%s: %v", step.ID, err)
				}
			}
			continue
		}
		want, ok := expected[step.ID]
		if !ok {
			t.Fatalf("no expectation for %s", step.ID)
		}
		delete(expected, step.ID)
		t.Run(step.ID, func(t *testing.T) {
			authorization := step.HTTP.Auth
			if authorization == "token" {
				authorization = "Bearer " + token
			}
			r := httptest.NewRequest(step.HTTP.Method, step.HTTP.Path, nil)
			r.Header.Set("Authorization", authorization)
			w := httptest.NewRecorder()
			b.ServeHTTP(w, r)
			if want.body == unauthorizedResponse {
				checkSignInRefusal(t, w)
				return
			}
			if w.Code != want.status || w.Body.String() != want.body {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), want.status, want.body)
			}
			h := w.Header()
			if h.Get("Content-Type") != "application/json; charset=utf-8" ||
				h.Get("Access-Control-Allow-Origin") != "*" ||
				h.Get("Access-Control-Allow-Methods") != "" ||
				h.Get("Access-Control-Allow-Headers") != "" {
				t.Fatalf("unexpected response headers %v", h)
			}
		})
	}
	if len(expected) != 0 {
		t.Fatalf("missing fixture steps: %v", expected)
	}
	return b, "Bearer " + token
}
