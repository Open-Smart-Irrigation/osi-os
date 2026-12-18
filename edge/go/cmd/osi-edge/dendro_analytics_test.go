package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	daContract = "../../../../docs/contracts/dendro"
	// The constants of scripts/capture-dendro-analytics-vectors.js.
	daFixedNow = "2026-07-11T12:00:00.000Z"
	daDate     = "2026-07-10"
	daTreeA    = "DENDRO0000000001"
	daTreeB    = "DENDRO0000000002"
)

func daFixture(t *testing.T, name string, into any) {
	t.Helper()
	if err := json.Unmarshal(readFixture(t, filepath.Join(daContract, name)), into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// daEqual compares got, as it serializes, with a decoded JSON value.
func daEqual(t *testing.T, label string, got jsvalue.Value, want any) {
	t.Helper()
	data, err := jsvalue.Stringify(got)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, want) {
		expected, _ := json.Marshal(want)
		t.Fatalf("%s\n got: %s\nwant: %s", label, data, expected)
	}
}

func daJSON(t *testing.T, text string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func daDirectory(t *testing.T, name string, want []string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(daContract, name))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s holds %v, the test covers %v", name, got, want)
	}
}

func daEnvelopeValues(dates []string, rows []daEnvelope) jsvalue.Value {
	p := jsvalue.Property
	var results []jsvalue.Value
	for i, row := range rows {
		results = append(results, jsvalue.Obj(p("date", jsvalue.Str(dates[i])), p("envelope_ref_um", row.ref),
			p("twd_night_um", row.twdNight), p("twd_day_um", row.twdDay), p("mds_um", row.mds)))
	}
	return jsvalue.Obj(p("results", jsvalue.Arr(results...)))
}

func TestDendroAnalyticsEnvelopeCases(t *testing.T) {
	var manifest struct {
		SchemaVersion int      `json:"schemaVersion"`
		Cases         []string `json:"cases"`
	}
	daFixture(t, "MANIFEST.json", &manifest)
	if manifest.SchemaVersion != 1 || len(manifest.Cases) == 0 {
		t.Fatalf("manifest %+v", manifest)
	}
	var files []string
	for _, name := range manifest.Cases {
		files = append(files, name+".input.json", name+".expected.json")
	}
	daDirectory(t, "cases", files)

	for _, name := range manifest.Cases {
		t.Run(name, func(t *testing.T) {
			var input struct {
				Method string `json:"method"`
				Points []struct {
					Date string   `json:"date"`
					DMax *float64 `json:"d_max_um"`
					DMin *float64 `json:"d_min_um"`
				} `json:"points"`
			}
			daFixture(t, "cases/"+name+".input.json", &input)
			var dates []string
			var sequence []daPoint
			for _, point := range input.Points {
				if point.DMax == nil || point.DMin == nil {
					t.Fatalf("%s: a point without both extremes", point.Date)
				}
				dates = append(dates, point.Date)
				sequence = append(sequence, daPoint{*point.DMax, *point.DMin})
			}
			var expected any
			daFixture(t, "cases/"+name+".expected.json", &expected)
			daEqual(t, name, daEnvelopeValues(dates, daComputeEnvelope(sequence, input.Method)), expected)
		})
	}
}

// No calibration selects linear and no shared case covers it.
func TestDendroAnalyticsLinearEnvelope(t *testing.T) {
	rows := daComputeEnvelope([]daPoint{{100, 70}, {90, 60}, {120, 90}}, "linear")
	daEqual(t, "linear", daEnvelopeValues([]string{"a", "b", "c"}, rows), daJSON(t, `{"results":[
		{"date":"a","envelope_ref_um":100,"twd_night_um":0,"twd_day_um":30,"mds_um":30},
		{"date":"b","envelope_ref_um":110,"twd_night_um":20,"twd_day_um":50,"mds_um":30},
		{"date":"c","envelope_ref_um":120,"twd_night_um":0,"twd_day_um":30,"mds_um":30}]}`))
}

func daStatements(t *testing.T, b *backend, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := b.db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// daSeeded is seedDb of the capture script on a disposable copy of the seed.
func daSeeded(t *testing.T) *backend {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	const now = "'" + daFixedNow + "'"
	daStatements(t, b,
		`INSERT INTO users(id, username, password_hash, created_at) VALUES (1, 'fixture', 'not-a-real-password', `+now+`)`,
		`INSERT INTO irrigation_zones(id, name, user_id, created_at, updated_at, timezone, phenological_stage, calibration_key)
			VALUES (1, 'Fixture Zone', 1, `+now+`, `+now+`, 'UTC', 'default', 'default')`,
		`INSERT INTO devices(deveui, name, type_id, user_id, created_at, updated_at, irrigation_zone_id, dendro_enabled, is_reference_tree) VALUES
			('DENDRO0000000001', 'Fixture Tree A', 'DRAGINO_LSN50', 1, `+now+`, `+now+`, 1, 1, 0),
			('DENDRO0000000002', 'Fixture Tree B', 'DRAGINO_LSN50', 1, `+now+`, `+now+`, 1, 1, 0),
			('WEATHER000000001', 'Fixture Weather', 'SENSECAP_S2120', 1, `+now+`, `+now+`, NULL, 0, 0)`,
		`INSERT INTO weather_station_zones(deveui, zone_id, created_at) VALUES ('WEATHER000000001', 1, `+now+`)`,
		`INSERT INTO device_data(deveui, recorded_at, ambient_temperature, relative_humidity)
			VALUES ('WEATHER000000001', '2026-07-10T12:00:00.000Z', 30, 45)`,
		`INSERT INTO zone_daily_environment(zone_id, date, rainfall_mm, flow_liters, rain_source, computed_at)
			VALUES (1, '2026-07-10', 0, 120, 'none', `+now+`)`,
		`INSERT INTO irrigation_schedules(irrigation_zone_id, trigger_metric, threshold_kpa, enabled, duration_minutes, created_at, updated_at)
			VALUES (1, 'DENDRO', 2, 1, 30, `+now+`, `+now+`)`,
		`INSERT INTO dendro_baselines(deveui, mds_max_reference_um, mds_mean_um, baseline_days, baseline_complete, computed_at) VALUES
			('DENDRO0000000001', 45, 38, 14, 1, `+now+`),
			('DENDRO0000000002', 65, 52, 14, 1, `+now+`)`,
		`INSERT INTO dendrometer_daily(deveui, date, d_max_um, d_min_um, mds_um, data_quality, valid_readings_count, computed_at, twd_night_um, twd_day_um, tree_state_v5, low_confidence_day) VALUES
			('DENDRO0000000001', '2026-07-08', 100, 70, 30, 'good', 80, `+now+`, 0, 30, 'mild', 0),
			('DENDRO0000000001', '2026-07-09', 112, 82, 30, 'good', 80, `+now+`, 0, 30, 'mild', 0),
			('DENDRO0000000002', '2026-07-08', 110, 70, 40, 'good', 80, `+now+`, 0, 40, 'moderate', 0),
			('DENDRO0000000002', '2026-07-09', 118, 68, 50, 'good', 80, `+now+`, 0, 50, 'moderate', 0)`,
	)
	readings := []struct {
		deveui   string
		position float64
		clock    string
	}{
		{daTreeA, 121, "05:05:00"}, {daTreeA, 124, "05:35:00"}, {daTreeA, 122, "06:10:00"},
		{daTreeA, 92, "13:05:00"}, {daTreeA, 90, "14:00:00"}, {daTreeA, 93, "15:30:00"},
		{daTreeA, 108, "09:00:00"}, {daTreeA, 101, "18:00:00"},
		{daTreeB, 118, "05:10:00"}, {daTreeB, 120, "05:50:00"}, {daTreeB, 119, "06:30:00"},
		{daTreeB, 58, "13:15:00"}, {daTreeB, 56, "14:15:00"}, {daTreeB, 60, "15:45:00"},
		{daTreeB, 100, "10:00:00"}, {daTreeB, 96, "19:00:00"},
	}
	for _, reading := range readings {
		if _, err := b.db.ExecContext(t.Context(), "INSERT INTO dendrometer_readings(deveui, position_um, is_valid, recorded_at) VALUES (?,?,1,?)",
			reading.deveui, reading.position, daDate+"T"+reading.clock+".000Z"); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func daRows(t *testing.T, b *backend, query string, args ...any) jsvalue.Value {
	t.Helper()
	rows, err := queryZones(t.Context(), b.db, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	return jsvalue.Arr(rows...)
}

func daRun(t *testing.T, b *backend, at string) daResult {
	t.Helper()
	now, ok := jsdate.Parse(at, time.UTC)
	if !ok {
		t.Fatalf("instant %q", at)
	}
	result, err := b.computeDendroAnalytics(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// daSnapshot is what runNodeFixture returns.
func daSnapshot(t *testing.T, b *backend, result daResult) jsvalue.Value {
	t.Helper()
	p := jsvalue.Property
	texts := func(lines []string) jsvalue.Value {
		var out []jsvalue.Value
		for _, line := range lines {
			out = append(out, jsvalue.Str(line))
		}
		return jsvalue.Arr(out...)
	}
	return jsvalue.Obj(
		p("fixedNow", jsvalue.Str(daFixedNow)),
		p("resultPayload", result.payload),
		p("nodeLogs", texts(result.logs)),
		p("nodeWarnings", texts(result.warnings)),
		p("finalStatus", result.status),
		p("dendrometer_daily", daRows(t, b, `SELECT deveui, date, d_max_um, d_min_um, mds_um, twd_night_um, twd_day_um,
			envelope_ref_um, twd_method, confidence_score, low_confidence_day,
			tree_state_v5, stress_level, data_quality, valid_readings_count
			FROM dendrometer_daily WHERE date = ? ORDER BY deveui`, daDate)),
		p("zone_daily_recommendations", daRows(t, b, `SELECT zone_id, date, zone_stress_summary, rainfall_mm, water_delivered_liters,
			irrigation_action, action_reasoning, vpd_max_kpa, vpd_source,
			usable_tree_count, low_confidence_tree_count, outlier_filtered_tree_count,
			zone_confidence_score FROM zone_daily_recommendations WHERE date = ? ORDER BY zone_id`, daDate)),
		p("zone_irrigation_state", daRows(t, b, `SELECT zone_id, rain_suppression_active, recovery_verification_active,
			consecutive_increases, current_volume_liters FROM zone_irrigation_state ORDER BY zone_id`)),
	)
}

func daBaselines(t *testing.T, b *backend) jsvalue.Value {
	t.Helper()
	return daRows(t, b, `SELECT deveui, mds_max_reference_um, mds_mean_um, baseline_days, baseline_complete,
		sd_vpd_r2_baseline, sd_vpd_n_days, computed_at FROM dendro_baselines ORDER BY deveui`)
}

const daSeededBaselines = `[
	{"deveui":"DENDRO0000000001","mds_max_reference_um":45,"mds_mean_um":38,"baseline_days":14,"baseline_complete":1,"sd_vpd_r2_baseline":null,"sd_vpd_n_days":0,"computed_at":"2026-07-11T12:00:00.000Z"},
	{"deveui":"DENDRO0000000002","mds_max_reference_um":65,"mds_mean_um":52,"baseline_days":14,"baseline_complete":1,"sd_vpd_r2_baseline":null,"sd_vpd_n_days":0,"computed_at":"2026-07-11T12:00:00.000Z"}]`

func TestDendroAnalyticsEdgeNodeFixture(t *testing.T) {
	daDirectory(t, "edge-node-cases", []string{"daily-analytics.input.json", "daily-analytics.expected.json"})
	var input struct {
		FixedNow      string `json:"fixedNow"`
		AnalyticsDate string `json:"analyticsDate"`
	}
	daFixture(t, "edge-node-cases/daily-analytics.input.json", &input)
	if input.FixedNow != daFixedNow || input.AnalyticsDate != daDate {
		t.Fatalf("the seed is for %s and %s, the fixture for %+v", daFixedNow, daDate, input)
	}
	var expected any
	daFixture(t, "edge-node-cases/daily-analytics.expected.json", &expected)

	b := daSeeded(t)
	result := daRun(t, b, input.FixedNow)
	daEqual(t, "daily-analytics", daSnapshot(t, b, result), expected)
	daEqual(t, "baselines", daBaselines(t, b), daJSON(t, daSeededBaselines))
}

// A rerun of the same day rewrites the trees and keeps the unchanged advice.
func TestDendroAnalyticsRerunKeepsRecommendation(t *testing.T) {
	b := daSeeded(t)
	daRun(t, b, daFixedNow)
	daRun(t, b, "2026-07-11T13:00:00.000Z")
	daEqual(t, "recommendation", daRows(t, b, "SELECT sync_version, computed_at FROM zone_daily_recommendations"),
		daJSON(t, `[{"sync_version":0,"computed_at":"2026-07-11T12:00:00.000Z"}]`))
	daEqual(t, "daily", daRows(t, b, "SELECT sync_version, computed_at FROM dendrometer_daily WHERE date = ? ORDER BY deveui", daDate),
		daJSON(t, `[{"sync_version":1,"computed_at":"2026-07-11T13:00:00.000Z"},{"sync_version":1,"computed_at":"2026-07-11T13:00:00.000Z"}]`))
}

// A tree without readings stores nulls and leaves the zone to the other tree.
func TestDendroAnalyticsUnreadTreeStoresNulls(t *testing.T) {
	b := daSeeded(t)
	daStatements(t, b, "DELETE FROM dendrometer_readings WHERE deveui='DENDRO0000000002'")
	daRun(t, b, daFixedNow)
	daEqual(t, "daily", daRows(t, b, `SELECT d_max_um, d_min_um, mds_um, tgr_um, twd_um, twd_night_um, twd_day_um, mds_norm,
		envelope_ref_um, d_max_time, confidence_score, low_confidence_day, tree_state_v5, stress_level, data_quality,
		valid_readings_count FROM dendrometer_daily WHERE date = ? AND deveui = ?`, daDate, daTreeB),
		daJSON(t, `[{"d_max_um":null,"d_min_um":null,"mds_um":null,"tgr_um":null,"twd_um":null,"twd_night_um":null,"twd_day_um":null,
			"mds_norm":null,"envelope_ref_um":null,"d_max_time":null,"confidence_score":0,"low_confidence_day":1,
			"tree_state_v5":"unknown","stress_level":"unknown","data_quality":"insufficient","valid_readings_count":0}]`))
	daEqual(t, "recommendation", daRows(t, b, `SELECT zone_stress_summary, rainfall_mm, irrigation_action, usable_tree_count,
		low_confidence_tree_count, outlier_filtered_tree_count, zone_confidence_score FROM zone_daily_recommendations`),
		daJSON(t, `[{"zone_stress_summary":"none","rainfall_mm":null,"irrigation_action":"decrease_10","usable_tree_count":1,
			"low_confidence_tree_count":1,"outlier_filtered_tree_count":0,"zone_confidence_score":0.5}]`))
	daEqual(t, "baselines", daBaselines(t, b), daJSON(t, daSeededBaselines))
}

// Twelve more good days complete tree A's baseline: MDS 30, 30 and 31..42.
func TestDendroAnalyticsBaselineCompletion(t *testing.T) {
	b := daSeeded(t)
	daStatements(t, b, "DELETE FROM dendro_baselines WHERE deveui='DENDRO0000000001'")
	for i := range 12 {
		date := time.Date(2026, 6, 26+i, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		if _, err := b.db.ExecContext(t.Context(), `INSERT INTO dendrometer_daily(deveui, date, mds_um, data_quality, computed_at, low_confidence_day)
			VALUES (?,?,?,'good',?,0)`, daTreeA, date, 31+i, daFixedNow); err != nil {
			t.Fatal(err)
		}
	}
	result := daRun(t, b, daFixedNow)
	want := []string{"Baseline complete DENDRO0000000001: MDS_ref=41µm", "Zone Fixture Zone [2026-07-10]: mild → decrease_10"}
	if !slices.Equal(result.logs, want) || len(result.warnings) != 0 {
		t.Fatalf("logs %q, warnings %q", result.logs, result.warnings)
	}
	daEqual(t, "baseline", daBaselines(t, b), daJSON(t, `[
		{"deveui":"DENDRO0000000001","mds_max_reference_um":41,"mds_mean_um":36,"baseline_days":14,"baseline_complete":1,"sd_vpd_r2_baseline":null,"sd_vpd_n_days":0,"computed_at":"2026-07-11T12:00:00.000Z"},
		{"deveui":"DENDRO0000000002","mds_max_reference_um":65,"mds_mean_um":52,"baseline_days":14,"baseline_complete":1,"sd_vpd_r2_baseline":null,"sd_vpd_n_days":0,"computed_at":"2026-07-11T12:00:00.000Z"}]`))
	daEqual(t, "mds_norm", daRows(t, b, "SELECT mds_norm FROM dendrometer_daily WHERE date = ? AND deveui = ?", daDate, daTreeA),
		daJSON(t, `[{"mds_norm":0.78}]`))
}

func TestDendroAnalyticsZoneDayWindowAcrossDST(t *testing.T) {
	date, start, end := daZoneDayWindow(time.Date(2026, 3, 30, 6, 0, 0, 0, time.UTC), "Europe/Zurich")
	if date != "2026-03-29" || jsdate.ISOString(start) != "2026-03-28T23:00:00.000Z" || jsdate.ISOString(end) != "2026-03-29T22:00:00.000Z" {
		t.Fatalf("%s %s %s", date, jsdate.ISOString(start), jsdate.ISOString(end))
	}
}

func TestDendroAnalyticsRainSuppression(t *testing.T) {
	p := jsvalue.Property
	entered := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	state := jsvalue.Obj(p("rain_suppression_active", jsvalue.Num(0)))
	decide := func(rain jsvalue.Value, after time.Duration) daDecision {
		now := entered.Add(after)
		decision, _ := daIrrigationDecision([]string{"mild"}, rain, &state, nil, jsdate.ISOString(now), now)
		return decision
	}
	dry := jsvalue.Obj(p("daily_mm", jsvalue.Nil()), p("suppression_mm", jsvalue.Nil()))
	for _, step := range []struct {
		name  string
		rain  jsvalue.Value
		after time.Duration
		want  daDecision
	}{
		{"entry from a lower bound", jsvalue.Obj(p("daily_mm", jsvalue.Nil()), p("suppression_mm", jsvalue.Num(16))), 0,
			daDecision{"maintain_rain_suppression", "New rain: at least 16mm received by the local gauge (day incomplete)"}},
		{"held", dry, 10 * time.Hour, daDecision{"maintain_rain_suppression", "Rain suppression (10h/72h)"}},
		{"timed out", dry, 73 * time.Hour, daDecision{"decrease_10", "No stress ≥2 of 3 days"}},
	} {
		if got := decide(step.rain, step.after); got != step.want {
			t.Fatalf("%s: %+v, want %+v", step.name, got, step.want)
		}
	}
}
