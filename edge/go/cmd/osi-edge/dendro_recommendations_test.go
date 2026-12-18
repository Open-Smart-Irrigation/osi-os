package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const recommendationsPath = "/api/irrigation-zones/1/recommendations"

// newRecommendationsBackend has farmer's zone 1, another account's zone 2,
// farmer's deleted zone 3, farmer's zone 4 without a UUID and a row for the
// missing zone 99, each with one recommendation whose id is its zone id.
func newRecommendationsBackend(t *testing.T, scoped string) *backend {
	t.Helper()
	const at = "'2026-07-01T00:00:00.000Z'"
	return newHistoryWorkspacesBackend(t, scoped,
		`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
			VALUES(2,'other','synthetic-unused',`+at+`,'viewer','owner-b-account')`,
		`INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,zone_uuid,deleted_at) VALUES
			(1,'Own',1,`+at+`,`+at+`,'zone-a',NULL),
			(2,'Other',2,`+at+`,`+at+`,'zone-b',NULL),
			(3,'Deleted',1,`+at+`,`+at+`,'zone-c',`+at+`),
			(4,'No UUID',1,`+at+`,`+at+`,NULL,NULL)`,
		// The seed's insert trigger assigns a UUID.
		"UPDATE irrigation_zones SET zone_uuid=NULL WHERE id=4",
		`INSERT INTO zone_daily_recommendations(id,zone_id,date,computed_at) VALUES
			(1,1,'2026-07-01',`+at+`),(2,2,'2026-07-01',`+at+`),(3,3,'2026-07-01',`+at+`),
			(4,4,'2026-07-01',`+at+`),(99,99,'2026-07-01',`+at+`)`,
	)
}

// recommendationRow is the wire form of a row that stores only its key and
// computed_at with the column defaults.
func recommendationRow(id string) string {
	return `[{"id":` + id + `,"zone_id":` + id + `,"date":"2026-07-01","zone_stress_summary":"none","rainfall_mm":0,` +
		`"water_delivered_liters":0,"irrigation_action":"maintain","action_reasoning":"","recommendation_json":null,` +
		`"rain_suppression_active":0,"recovery_verification_active":0,"vpd_max_kpa":null,"vpd_source":null,` +
		`"usable_tree_count":0,"low_confidence_tree_count":0,"outlier_filtered_tree_count":0,` +
		`"zone_confidence_score":null,"computed_at":"2026-07-01T00:00:00.000Z"}]`
}

func TestDendroRecommendationsScope(t *testing.T) {
	const invalidZone = `{"error":"Invalid zone ID"}`
	const zoneNotFound = `{"error":"zone not found"}`
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRecommendationsBackend(t, scoped)
			farmer := historySessionToken(t, 1, "farmer")
			check := func(path, token string, status int, body string) {
				t.Helper()
				dailyCheck(t, historyRequest(b, "GET", path, token), status, body)
			}
			zone := func(id string) string { return "/api/irrigation-zones/" + id + "/recommendations" }

			check(recommendationsPath, farmer, 200, recommendationRow("1"))
			check("/API/IRRIGATION-ZONES/1/RECOMMENDATIONS/", farmer, 200, recommendationRow("1"))
			// parseInt(zone_id, 10) reads a numeric prefix.
			for _, id := range []string{"1abc", "1.9", "%201", "+1", "01"} {
				check(zone(id), farmer, 200, recommendationRow("1"))
			}
			for _, id := range []string{"abc", ".5", "-"} {
				check(zone(id), farmer, 400, invalidZone)
			}

			if scoped == "0" {
				for _, id := range []string{"2", "99", "100", "0", "-1", "0x1"} {
					check(zone(id), farmer, 200, `[]`)
				}
				// Legacy reads do not filter on deletion or the zone UUID, and
				// match the token's user id, not its name.
				check(zone("3"), farmer, 200, recommendationRow("3"))
				check(zone("4"), farmer, 200, recommendationRow("4"))
				check(recommendationsPath, historySessionToken(t, 1, "renamed"), 200, recommendationRow("1"))
				check(recommendationsPath, historySessionToken(t, 2, "other"), 200, `[]`)
			} else {
				check(zone("2"), farmer, 200, recommendationRow("2"))
				check(recommendationsPath, historySessionToken(t, 2, "other"), 200, recommendationRow("1"))
				for _, id := range []string{"3", "4", "99", "100", "0", "-1", "0x1"} {
					check(zone(id), farmer, 404, zoneNotFound)
				}
				check(recommendationsPath, historySessionToken(t, 1, "renamed"), 403, `{"error":"forbidden"}`)
				check(zone("100"), historySessionToken(t, 1, "renamed"), 403, `{"error":"forbidden"}`)
			}

			checkSignInRefusal(t, historyRequest(b, "GET", recommendationsPath, historySessionToken(t, 9, "nobody")))
			b.historyExec(t, disableFarmer)
			checkSignInRefusal(t, historyRequest(b, "GET", recommendationsPath, farmer))
			check(recommendationsPath, "", 401, `{"error":"Unauthorized"}`)
			check(recommendationsPath, "Bearer synthetic.invalid", 401, `{"error":"Invalid token"}`)
		})
	}
}

// The GUI asks for 1, 7 and 30 days; the limit counts rows, not calendar days.
func TestDendroRecommendationsDaysAndOrder(t *testing.T) {
	b := newRecommendationsBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	// 370 days, stored in an order unrelated to the date.
	b.historyExec(t, "DELETE FROM zone_daily_recommendations")
	b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<369)
		INSERT INTO zone_daily_recommendations(zone_id,date,computed_at)
		SELECT 1, date('2025-01-01','+'||((i*7)%370)||' days'), '2026-07-01T00:00:00.000Z' FROM n`)
	newest := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 369)
	for query, want := range map[string]int{
		"": 30, "?days=1": 1, "?days=7": 7, "?days=30": 30, "?days=14": 14,
		"?days=": 30, "?days=0": 30, "?days=-0": 30, "?days=abc": 30, "?days=0x": 30,
		"?days=-5": 1, "?days=7.9": 7, "?days=%207d": 7, "?days=0x10": 16, "?days=1&days=7": 1,
		"?days=365": 365, "?days=366": 365, "?days=999999999999999999999999": 365,
	} {
		rows := dailyRead(t, historyRequest(b, "GET", recommendationsPath+query, farmer), want)
		for i, row := range rows {
			if date := newest.AddDate(0, 0, -i).Format(time.DateOnly); row["date"] != date {
				t.Fatalf("days %q: row %d is %v, want %s", query, i, row["date"], date)
			}
		}
	}
}

func TestDendroRecommendationsValues(t *testing.T) {
	b := newRecommendationsBackend(t, "0")
	farmer := historySessionToken(t, 1, "farmer")
	b.historyExec(t, "DELETE FROM zone_daily_recommendations")
	b.historyExec(t, `INSERT INTO zone_daily_recommendations(id,zone_id,date,zone_stress_summary,rainfall_mm,
		water_delivered_liters,irrigation_action,action_reasoning,recommendation_json,rain_suppression_active,
		recovery_verification_active,vpd_max_kpa,vpd_source,usable_tree_count,low_confidence_tree_count,
		outlier_filtered_tree_count,zone_confidence_score,computed_at) VALUES
		(10,1,'2026-07-03','severe',2.5,12,'increase','why "x"','{"zone_id":1,"ok":true}',1,1,1.25,'station',3,2,1,0.75,'at-3'),
		(11,1,'2026-07-02','',NULL,NULL,'',NULL,'[broken',NULL,NULL,NULL,'',NULL,NULL,NULL,NULL,'at-2'),
		(12,1,'2026-07-01',NULL,0,0,NULL,'','',0,0,0,NULL,0,0,0,0,'at-1')`)
	dailyCheck(t, historyRequest(b, "GET", recommendationsPath, farmer), 200,
		`[{"id":10,"zone_id":1,"date":"2026-07-03","zone_stress_summary":"severe","rainfall_mm":2.5,"water_delivered_liters":12,`+
			`"irrigation_action":"increase","action_reasoning":"why \"x\"","recommendation_json":"{\"zone_id\":1,\"ok\":true}",`+
			`"rain_suppression_active":1,"recovery_verification_active":1,"vpd_max_kpa":1.25,"vpd_source":"station",`+
			`"usable_tree_count":3,"low_confidence_tree_count":2,"outlier_filtered_tree_count":1,"zone_confidence_score":0.75,"computed_at":"at-3"},`+
			`{"id":11,"zone_id":1,"date":"2026-07-02","zone_stress_summary":"none","rainfall_mm":null,"water_delivered_liters":0,`+
			`"irrigation_action":"maintain","action_reasoning":"","recommendation_json":"[broken",`+
			`"rain_suppression_active":0,"recovery_verification_active":0,"vpd_max_kpa":null,"vpd_source":"",`+
			`"usable_tree_count":0,"low_confidence_tree_count":0,"outlier_filtered_tree_count":0,"zone_confidence_score":null,"computed_at":"at-2"},`+
			`{"id":12,"zone_id":1,"date":"2026-07-01","zone_stress_summary":"none","rainfall_mm":0,"water_delivered_liters":0,`+
			`"irrigation_action":"maintain","action_reasoning":"","recommendation_json":"",`+
			`"rain_suppression_active":0,"recovery_verification_active":0,"vpd_max_kpa":0,"vpd_source":null,`+
			`"usable_tree_count":0,"low_confidence_tree_count":0,"outlier_filtered_tree_count":0,"zone_confidence_score":0,"computed_at":"at-1"}]`)
}

func TestDendroRecommendationsNoWrites(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRecommendationsBackend(t, scoped)
			farmer := historySessionToken(t, 1, "farmer")
			b.historyExec(t, "PRAGMA query_only = ON")
			changes, schema := analysisSeriesChanges(t, b)
			dailyCheck(t, historyRequest(b, "GET", recommendationsPath, farmer), 200, recommendationRow("1"))
			missing := historyRequest(b, "GET", "/api/irrigation-zones/100/recommendations", farmer)
			if scoped == "1" {
				dailyCheck(t, missing, 404, `{"error":"zone not found"}`)
			} else {
				dailyCheck(t, missing, 200, `[]`)
			}
			if after, version := analysisSeriesChanges(t, b); after != changes || version != schema {
				t.Fatalf("changes %d -> %d, schema %d -> %d", changes, after, schema, version)
			}
		})
	}
}

// The reference generates and stores a missing secret. This route only reads.
func TestDendroRecommendationsNoSecretCreation(t *testing.T) {
	b := newRecommendationsBackend(t, "0")
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	// Both destinations allow writes, so a generating lookup would be caught.
	for _, path := range authSecretPaths() {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dailyCheck(t, historyRequest(b, "GET", recommendationsPath, "Bearer synthetic.invalid"), 500,
		`{"error":"AUTH_TOKEN_SECRET or JWT_SECRET must be configured"}`)
	for _, path := range authSecretPaths() {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("secret file %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatalf("fixture path is not writable: %v", err)
		}
	}
}

// The route answers the row that the registered daily timer stores on the
// virtual calendar clock. The unchanged 08:00 run keeps the startup timestamp.
func TestDendroRecommendationsScheduledReadback(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, name := range []string{"OPENAGRI_WEATHER_URL", "OPENAGRI_WEATHER_BASE_URL", "JWT_SECRET"} {
		t.Setenv(name, "")
	}
	t.Setenv("AUTH_TOKEN_SECRET", historyTestSecret)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	runs := dendroRuns(t)
	b := daSeeded(t)
	clock, stop := dendroStart(t, b, "2026-07-11T07:59:00Z")
	clock.advanceTo(30 * time.Second)
	dendroRan(t, runs)
	clock.advanceTo(time.Minute)
	dendroRan(t, runs)
	stop()

	const stored = `SELECT id, zone_id, date, zone_stress_summary, irrigation_action, action_reasoning,
		recommendation_json, computed_at FROM zone_daily_recommendations`
	want := daRows(t, b, stored).List
	if len(want) != 1 || want[0].Get("date").MustString() != daDate ||
		want[0].Get("computed_at").MustString() != "2026-07-11T07:59:30.000Z" {
		t.Fatalf("stored recommendations: %d", len(want))
	}
	for _, scoped := range []string{"0", "1"} {
		t.Setenv("OSI_SCOPED_ACCESS", scoped)
		for _, days := range []string{"1", "7", "30"} {
			rows := dailyRead(t, historyRequest(b, "GET", recommendationsPath+"?days="+days,
				historySessionToken(t, 1, "fixture")), 1)
			for _, field := range []string{"date", "zone_stress_summary", "irrigation_action",
				"action_reasoning", "recommendation_json", "computed_at"} {
				if rows[0][field] != want[0].Get(field).MustString() {
					t.Errorf("scoped=%s days=%s %s = %v", scoped, days, field, rows[0][field])
				}
			}
			for _, field := range []string{"id", "zone_id"} {
				if rows[0][field] != want[0].Get(field).MustNumber() {
					t.Errorf("scoped=%s days=%s %s = %v", scoped, days, field, rows[0][field])
				}
			}
		}
	}
}
