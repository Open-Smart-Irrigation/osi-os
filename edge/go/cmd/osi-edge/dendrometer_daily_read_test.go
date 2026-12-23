package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
)

const dailyOwnedPath = "/api/dendrometer/a840410000000001/daily"
const dailyOtherPath = "/api/dendrometer/daily-other/daily"

// This is the pinned node's property order, with SQLite storage classes and
// the distinct nullish and falsy fallbacks applied only where specified.
const dailyOwnedJSON = `[{"id":11,"deveui":"A840410000000001","date":"zz-invalid-date","d_max_um":{"type":"Buffer","data":[0,255]},"d_min_um":0,"mds_um":"unparsed",` +
	`"tgr_um":null,"tgr_smoothed_um":null,"twd_um":null,"dr_um":null,"recovery_delta_um":null,"signal_intensity":null,"twd_night_um":null,"twd_day_um":null,` +
	`"twd_norm_night":null,"twd_norm_day":null,"mds_norm":null,"recovery_ratio":null,"recovery_ratio_smoothed":null,"r_delta_5day":null,"delta_twd_smoothed":null,` +
	`"d_max_running_um":null,"d_max_time":"09:02:03+03:00","d_min_time":"�","twd_episode_active":0,"twd_episode_start":null,"twd_episode_max_um":null,` +
	`"envelope_ref_um":null,"twd_method":{"type":"Buffer","data":[]},"confidence_score":null,"qa_flags_json":"[broken","low_confidence_day":"","tree_state_v5":"watch",` +
	`"baseline_complete":"","baseline_days":null,"mds_max_reference_um":{"type":"Buffer","data":[0,255]},"stress_level":"watch","data_quality":"insufficient",` +
	`"valid_readings_count":0,"computed_at":"1999-12-31 23:59:58"}]`

func dailyTestBackend(t *testing.T, scoped string) (*backend, map[string]string) {
	t.Helper()
	name := "wave2-dendrometer-daily"
	if scoped == "1" {
		name += "-scoped"
	}
	input, err := os.ReadFile("../../../harness/scenarios/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Steps []struct{ ID, SQL string }
	}
	if err := json.Unmarshal(input, &fixture); err != nil {
		t.Fatal(err)
	}
	sqlSteps := make(map[string]string)
	for _, step := range fixture.Steps {
		if step.SQL != "" {
			sqlSteps[step.ID] = step.SQL
		}
	}
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	historyRun(t, b, sqlSteps["seed-accounts"])
	return b, sqlSteps
}

func dailyCheck(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	headers := http.Header{
		"Access-Control-Allow-Origin": {"*"},
		"Content-Type":                {"application/json; charset=utf-8"},
	}
	if w.Code != status || w.Body.String() != body || !reflect.DeepEqual(w.Header(), headers) {
		t.Fatalf("response = %d %.1000q %v, want %d %.1000q %v", w.Code, w.Body.String(), w.Header(), status, body, headers)
	}
}

func dailyRead(t *testing.T, w *httptest.ResponseRecorder, count int) []map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode response %d %q: %v", w.Code, w.Body.String(), err)
	}
	if w.Code != http.StatusOK || rows == nil || len(rows) != count {
		t.Fatalf("status %d, length %d, want 200 and %d, body %.1000q", w.Code, len(rows), count, w.Body.String())
	}
	return rows
}

func TestDendrometerDailyLegacyRead(t *testing.T) {
	b, sqlSteps := dailyTestBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	read := func(path, bearer string) *httptest.ResponseRecorder {
		return historyRequest(b, http.MethodGet, path, bearer)
	}
	dailyCheck(t, read(dailyOwnedPath, farmer), 200, `[]`)
	historyRun(t, b, sqlSteps["seed-daily"])
	dailyCheck(t, read(dailyOwnedPath+"?days=1", farmer), 200, dailyOwnedJSON)
	dailyCheck(t, read("/API/DENDROMETER/a840410000000001/DAILY/?days=1", farmer), 200, dailyOwnedJSON)
	dailyCheck(t, read(dailyOwnedPath+"?days=1", historySessionToken(t, 1, "different-name")), 200, dailyOwnedJSON)
	dailyCheck(t, read(dailyOtherPath, farmer), 200, `[]`)
	checkSignInRefusal(t, read(dailyOwnedPath, historySessionToken(t, 4, "disabled")))
	historyRun(t, b, sqlSteps["disable-owner"])
	checkSignInRefusal(t, read(dailyOwnedPath+"?days=1", farmer))
	b.historyExec(t, "UPDATE users SET disabled_at=NULL WHERE id=1")
	dailyCheck(t, read("/api/dendrometer/daily-orphan/daily", farmer), 200, `[]`)
	dailyCheck(t, read("/api/dendrometer/%20a840410000000001%20/daily", farmer), 200, `[]`)
	foreign := dailyRead(t, read(dailyOtherPath, historySessionToken(t, 2, "observer")), 1)[0]
	for key, want := range map[string]any{
		"tree_state_v5": map[string]any{"type": "Buffer", "data": []any{}},
		"stress_level":  "none", "data_quality": "measured", "twd_episode_active": "",
		"baseline_complete": float64(0), "baseline_days": nil, "mds_max_reference_um": nil,
	} {
		if got, exists := foreign[key]; !exists || !reflect.DeepEqual(got, want) {
			t.Errorf("other device %s = %v, want %v", key, got, want)
		}
	}
	quoted := dailyRead(t, read("/api/dendrometer/lab%27stra%C3%9Fe/daily", farmer), 1)[0]
	if quoted["deveui"] != "LAB'STRASSE" {
		t.Fatalf("quoted and uppercased EUI = %q", quoted["deveui"])
	}
	// An id above the safe integer range names no account.
	wide := historySignedToken(`{"userId":123456789012345696,"username":"ghost"}`)
	checkSignInRefusal(t, read("/api/dendrometer/daily-spelled/daily", wide))

	for _, tc := range []struct {
		query string
		count int
	}{
		{"", 7},
		{"?days=0", 7},
		{"?days=bogus", 7},
		{"?days=-2", 1},
		{"?days=0x", 7},
		{"?days=-0x10", 1},
		{"?days=0xAignored", 10},
		{"?days=%EF%BB%BF%2B0002.75", 2},
		{"?days=999999999999999999999", 90},
		{"?days=-999999999999999999999", 1},
		{"?days=3&days=4", 3},
		{"?days%5B1%5D=8&days%5B0%5D=2tail", 2},
		{"?days%5Bvalue%5D=3", 7},
		{"?days=2&from=2099-01-01&to=2099-01-02", 2},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rows := dailyRead(t, read(dailyOwnedPath+tc.query, farmer), tc.count)
			if rows[0]["date"] != "zz-invalid-date" {
				t.Fatalf("first row date = %q, want malformed date in SQLite sort order", rows[0]["date"])
			}
			if len(rows) > 1 && (rows[1]["date"] != "2000-04-02" || rows[1]["qa_flags_json"] != `{"flag":true}`) {
				t.Fatalf("second row = %v, want April 2 followed by older dates and raw QA flags", rows[1])
			}
			for i := 2; i < len(rows); i++ {
				if rows[i-1]["date"].(string) <= rows[i]["date"].(string) {
					t.Fatalf("row %d date %s does not descend after %s", i, rows[i]["date"], rows[i-1]["date"])
				}
			}
		})
	}

	dailyCheck(t, read(dailyOwnedPath+"?days%5BtoString%5D=3", farmer), 500,
		`{"error":"Cannot convert object to primitive value"}`)
	dailyCheck(t, read("/api/dendrometer/lab%27strasse%00suffix/daily", farmer), 500,
		`{"error":"SQLITE_ERROR: unrecognized token: \"'LAB''STRASSE\""}`)
	historyRun(t, b, sqlSteps["baseline-unavailable"])
	dailyCheck(t, read(dailyOwnedPath, farmer), 500, `{"error":"SQLITE_ERROR: no such table: dendro_baselines"}`)
	dailyCheck(t, read(dailyOwnedPath, ""), 401, `{"error":"Unauthorized"}`)
}

func TestDendrometerDailyBearer(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run(scoped, func(t *testing.T) {
			b, _ := dailyTestBackend(t, scoped)
			for _, tc := range []struct {
				auth   string
				status int
				body   string
			}{
				{"", 401, `{"error":"Unauthorized"}`},
				{"bearer abc.def", 401, `{"error":"Unauthorized"}`},
				{"Bearer abc.def", 401, `{"error":"Invalid token"}`},
				{historySignedToken(`{"iat":4102444800000,"userId":"1","username":["farmer"],"exp":"nan"}`), 200, `[]`},
			} {
				dailyCheck(t, historyRequest(b, http.MethodGet, dailyOwnedPath, tc.auth), tc.status, tc.body)
			}
			// Signed claims that name no current session stop at the sign-in gate.
			for _, payload := range []string{
				`{"userId":1,"username":"farmer","exp":1}`,
				`{"userId":"not-numeric","username":"farmer"}`,
				`null`,
				`undefined`,
				`{"userId":{"toString":1},"username":"farmer"}`,
			} {
				checkSignInRefusal(t, historyRequest(b, http.MethodGet, dailyOwnedPath, historySignedToken(payload)))
			}
		})
	}
}

func TestDendrometerDailyScopedRead(t *testing.T) {
	b, sqlSteps := dailyTestBackend(t, "1")
	historyRun(t, b, sqlSteps["seed-daily"])
	farmer := historySessionToken(t, 1, "farmer")
	viewer := historySessionToken(t, 2, "observer")
	admin := historySessionToken(t, 3, "administrator")
	read := func(path, bearer string) *httptest.ResponseRecorder {
		return historyRequest(b, http.MethodGet, path, bearer)
	}
	for _, bearer := range []string{
		historySessionToken(t, 1, "different-name"),
		historySessionToken(t, 5, "unbound"),
	} {
		dailyCheck(t, read(dailyOwnedPath, bearer), 403, `{"error":"forbidden"}`)
	}
	ghost := historySessionToken(t, 99, "ghost")
	checkSignInRefusal(t, read(dailyOwnedPath, ghost))
	checkSignInRefusal(t, read(dailyOwnedPath, historySessionToken(t, 4, "disabled")))
	dailyRead(t, read(dailyOtherPath, farmer), 1)
	dailyCheck(t, read(dailyOwnedPath, viewer), 200, dailyOwnedJSON)
	dailyCheck(t, read(dailyOwnedPath, admin), 200, dailyOwnedJSON)
	dailyRead(t, read(dailyOtherPath, historySessionToken(t, 6, "blob-owner")), 1)
	dailyCheck(t, read("/api/dendrometer/daily-orphan/daily", farmer), 200, `[]`)
	// The gate reads the account on every request; behind it the route's scope
	// stays cached until the account's UUID changes.
	behindGate := func() *httptest.ResponseRecorder {
		return routeBehindGate(b, (*backend).readDendrometerDaily, dailyOwnedPath, viewer, params{"deveui": "a840410000000001"})
	}
	historyRun(t, b, sqlSteps["disable-viewer-in-place"])
	checkSignInRefusal(t, read(dailyOwnedPath, viewer))
	dailyCheck(t, behindGate(), 200, dailyOwnedJSON)
	historyRun(t, b, sqlSteps["change-viewer-uuid"])
	checkSignInRefusal(t, read(dailyOwnedPath, viewer))
	dailyCheck(t, behindGate(), 403, `{"error":"account disabled"}`)

	historyRun(t, b, sqlSteps["change-admin-uuid"], sqlSteps["scope-load-unavailable"])
	dailyCheck(t, read(dailyOwnedPath, admin), 500, `{"error":"SQLITE_ERROR: no such table: user_plot_assignments"}`)
	dailyRead(t, read(dailyOtherPath, farmer), 1)
	// days is converted before the route looks the account up.
	dailyCheck(t, read(dailyOwnedPath+"?days%5BtoString%5D=x", historySessionToken(t, 1, "different-name")), 500,
		`{"error":"Cannot convert object to primitive value"}`)
	checkSignInRefusal(t, read(dailyOwnedPath+"?days%5BtoString%5D=x", ghost))
}
