package main

// Synthetic vectors for dendro-history-fn, rawLegacyDendroHistory and
// aggregateLegacyDendroHistory.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const dendroHistoryLimitBody = `{"message":"History raw row limit exceeded; select a shorter interval or fewer sources"}`

// dendroHistoryDevice is an LSN50 with a dendrometer. zone is a zone id or NULL.
func dendroHistoryDevice(t *testing.T, b *backend, eui string, user int, zone string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,dendro_enabled,created_at,updated_at)
		VALUES('%s','Trunk','DRAGINO_LSN50',%d,%s,1,'2026-01-01','2026-01-01')`, eui, user, zone))
}

// newDendroHistoryBackend has a dendrometer in user 1's UTC zone 1.
func newDendroHistoryBackend(t *testing.T, scoped string) *backend {
	t.Helper()
	b := newRainHistoryBackend(t, scoped, "UPDATE irrigation_zones SET timezone = 'UTC' WHERE id = 1")
	dendroHistoryDevice(t, b, sensorHistoryA, 1, "1")
	return b
}

// values are SQL literals for columns.
func dendroHistoryInsert(t *testing.T, b *backend, eui, recordedAt, columns, values string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf("INSERT INTO device_data(deveui,recorded_at,%s) VALUES('%s','%s',%s)",
		columns, eui, recordedAt, values))
}

func dendroHistoryPath(eui, query string) string {
	return "/api/devices/" + eui + "/dendro-history" + query
}

// dendroHistoryBody runs the history over the hours before sensorHistoryNow.
func dendroHistoryBody(t *testing.T, b *backend, hours float64) (string, error) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, sensorHistoryNow)
	if err != nil {
		t.Fatal(err)
	}
	start, end, ok := sensorHistoryWindow(hours, at)
	if !ok {
		t.Fatal("invalid window")
	}
	points, err := b.dendroHistory(t.Context(), sensorHistoryA, hours, start, end, []any{1.0})
	if err != nil {
		return "", err
	}
	body, err := jsvalue.Stringify(points)
	if err != nil {
		t.Fatal(err)
	}
	return string(body), nil
}

// dendroHistoryPositions requests a history and returns its positions in order,
// with -1 for a point without one.
func dendroHistoryPositions(t *testing.T, b *backend, target, authorization string) []float64 {
	t.Helper()
	w := historyRequest(b, "GET", target, authorization)
	if w.Code != 200 {
		t.Fatalf("%s: got %d %s", target, w.Code, w.Body.String())
	}
	var points []struct {
		T        string   `json:"t"`
		Position *float64 `json:"position_mm"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &points); err != nil {
		t.Fatalf("%s: %v in %s", target, err, w.Body.String())
	}
	positions := []float64{}
	previous := ""
	for _, point := range points {
		if point.T <= previous {
			t.Fatalf("%s: instant %q follows %q", target, point.T, previous)
		}
		previous = point.T
		if point.Position == nil {
			positions = append(positions, -1)
		} else {
			positions = append(positions, *point.Position)
		}
	}
	return positions
}

// Raw rows keep their validity, saturation and ADC metadata. Eligibility is
// judged before an instant's highest id wins, whatever the timestamp spelling.
func TestDendroHistoryRawRows(t *testing.T) {
	b := newDendroHistoryBackend(t, "0")
	insert := func(recordedAt, columns, values string) {
		t.Helper()
		dendroHistoryInsert(t, b, sensorHistoryA, recordedAt, columns, values)
	}
	full := "dendro_position_raw_mm,dendro_position_mm,dendro_delta_mm,dendro_stem_change_um,adc_ch0v,adc_ch1v," +
		"dendro_ratio,dendro_mode_used,dendro_saturated,dendro_saturation_side,dendro_valid"
	insert("2026-06-09T11:59:59.999Z", "dendro_position_mm", "9") // a millisecond early
	// Zero is a value; a missing validity is 1; an empty mode is no mode.
	insert("2026-06-09T12:00:00.000Z", "dendro_position_mm,adc_ch0v,dendro_ratio,dendro_mode_used,dendro_saturated,dendro_saturation_side",
		"0,0,0,'',NULL,''")
	insert("2026-06-09T14:00:00+01:00", full, "1.5,1.25,-0.5,12.5,1.1,1.2,0.9167,'ratio_mod3',1,'high',0")
	// A newer row without position, voltage or ratio hides nothing.
	insert("2026-06-09T13:00:00.000Z", "dendro_position_raw_mm,dendro_delta_mm,dendro_stem_change_um", "99,99,99")
	// The later eligible row wins with its nulls, though it sorts first as text.
	insert("2026-06-10T09:00:00+01:00", "dendro_position_mm", "1")
	insert("2026-06-10 08:00:00", "adc_ch1v", "2")
	insert("2026-06-10T10:00:00Z", "dendro_stem_change_um", "7") // never eligible
	insert("2026-06-10T11:59:59.999999999+00:00", "adc_ch0v,adc_ch1v,dendro_valid", "1,'not-a-number','unknown'")
	insert("2026-06-10T12:00:00.000Z", "dendro_position_mm", "9") // the end is excluded

	want := `[{"t":"2026-06-09T12:00:00.000Z","position_raw_mm":null,"position_mm":0,"delta_mm":null,"stem_change_um":null,` +
		`"adc_v":0,"adc_ch0v":0,"adc_ch1v":null,"dendro_ratio":0,"dendro_mode_used":null,"saturated":null,"saturation_side":"","valid":1},` +
		`{"t":"2026-06-09T13:00:00.000Z","position_raw_mm":1.5,"position_mm":1.25,"delta_mm":-0.5,"stem_change_um":12.5,` +
		`"adc_v":1.1,"adc_ch0v":1.1,"adc_ch1v":1.2,"dendro_ratio":0.9167,"dendro_mode_used":"ratio_mod3","saturated":1,"saturation_side":"high","valid":0},` +
		`{"t":"2026-06-10T08:00:00.000Z","position_raw_mm":null,"position_mm":null,"delta_mm":null,"stem_change_um":null,` +
		`"adc_v":null,"adc_ch0v":null,"adc_ch1v":2,"dendro_ratio":null,"dendro_mode_used":null,"saturated":0,"saturation_side":null,"valid":1},` +
		`{"t":"2026-06-10T11:59:59.999Z","position_raw_mm":null,"position_mm":null,"delta_mm":null,"stem_change_um":null,` +
		`"adc_v":1,"adc_ch0v":1,"adc_ch1v":null,"dendro_ratio":null,"dendro_mode_used":null,"saturated":0,"saturation_side":null,"valid":0}]`
	if body, err := dendroHistoryBody(t, b, 24); err != nil || body != want {
		t.Fatalf("body = %s, %v\nwant %s", body, err, want)
	}
}

// Over 24 hours the sparse series merge by instant, from rollups, recovered
// buckets and today's rows. Every point is valid and carries no metadata.
func TestDendroHistoryLongMerge(t *testing.T) {
	b := newDendroHistoryBackend(t, "0")
	insert := func(recordedAt, columns, values string) {
		t.Helper()
		dendroHistoryInsert(t, b, sensorHistoryA, recordedAt, columns, values)
	}
	insert("2026-06-08T10:15:00.000Z", "dendro_position_mm,dendro_valid,dendro_saturated,dendro_mode_used", "1.23456,0,1,'ratio_mod3'")
	insert("2026-06-08T10:45:00.000Z", "adc_ch0v", "0")
	insert("2026-06-10T09:30:00.000Z", "dendro_position_raw_mm,dendro_delta_mm,dendro_stem_change_um,adc_ch1v", "2,0,-4.5,1.1")
	sensorHistoryRollup(t, b, sensorHistorySourceKey("dendro", sensorHistoryA), "dendro_ratio", "hourly",
		"2026-06-09T00:00:00.000Z", "2026-06-09T01:00:00.000Z", "0.5", "0.4", "100", "2")

	want := `[{"t":"2026-06-08T10:00:00.000Z","position_raw_mm":null,"position_mm":1.235,"delta_mm":null,"stem_change_um":null,` +
		`"adc_v":0,"adc_ch0v":0,"adc_ch1v":null,"dendro_ratio":null,"dendro_mode_used":null,"saturated":null,"saturation_side":null,"valid":1},` +
		`{"t":"2026-06-09T00:00:00.000Z","position_raw_mm":null,"position_mm":null,"delta_mm":null,"stem_change_um":null,` +
		`"adc_v":null,"adc_ch0v":null,"adc_ch1v":null,"dendro_ratio":0.5,"dendro_mode_used":null,"saturated":null,"saturation_side":null,"valid":1},` +
		`{"t":"2026-06-10T09:00:00.000Z","position_raw_mm":2,"position_mm":null,"delta_mm":0,"stem_change_um":-4.5,` +
		`"adc_v":null,"adc_ch0v":null,"adc_ch1v":1.1,"dendro_ratio":null,"dendro_mode_used":null,"saturated":null,"saturation_side":null,"valid":1}]`
	if body, err := dendroHistoryBody(t, b, 168); err != nil || body != want {
		t.Fatalf("body = %s, %v\nwant %s", body, err, want)
	}
}

// The GUI's five windows, over HTTP.
func TestDendroHistoryWindows(t *testing.T) {
	b := newDendroHistoryBackend(t, "0")
	now := time.Now().UTC()
	insert := func(age time.Duration, position string) {
		t.Helper()
		dendroHistoryInsert(t, b, sensorHistoryA, windIntervalStamp(now.Add(-age)), "dendro_position_mm", position)
	}
	const day = 24 * time.Hour
	authorization := rainHistoryToken(t, 1, "farmer", now)
	check := func(query string, want ...float64) {
		t.Helper()
		got := dendroHistoryPositions(t, b, dendroHistoryPath(sensorHistoryA, query), authorization)
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", query, got, want)
		}
	}
	// Each row has its own calendar day, so no daily bucket holds two.
	insert(2*time.Hour, "1")
	insert(3*day, "2")
	insert(20*day, "3")
	insert(60*day, "4")
	insert(100*day, "5")
	check("?hours=168", 2, 1)
	check("?hours=720", 3, 2, 1)
	check("?hours=2160", 4, 3, 2, 1)
	insert(18*time.Hour, "6")
	check("?hours=12", 1)
	check("?hours=24", 6, 1)
	check("", 6, 1)
	check("?hours=abc", 6, 1)
}

// The raw limit counts eligible rows before deduplication. A longer range
// counts every row of the device, as its field histories do.
func TestDendroHistoryLimit(t *testing.T) {
	b := newDendroHistoryBackend(t, "0")
	b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 29999)
		INSERT INTO device_data(deveui,recorded_at,dendro_position_mm)
		SELECT 'A840410000000002', strftime('%Y-%m-%dT%H:%M:%fZ', '2026-06-10 01:00:00', '+' || i || ' seconds'), 1 FROM n`)
	for range 3 {
		dendroHistoryInsert(t, b, sensorHistoryA, "2026-06-10T11:00:00.000Z", "dendro_stem_change_um", "1")
	}
	if _, err := dendroHistoryBody(t, b, 24); err != nil {
		t.Fatalf("30000 eligible rows: %v", err)
	}
	// A duplicate instant still counts.
	dendroHistoryInsert(t, b, sensorHistoryA, "2026-06-10T01:00:00.000Z", "dendro_position_mm", "2")
	if body, err := dendroHistoryBody(t, b, 24); !errors.Is(err, errSensorHistoryLimit) {
		t.Fatalf("30001 eligible rows: %d bytes, %v", len(body), err)
	}
	// The route's window ends at the real clock, so it gets its own recent rows.
	b.historyExec(t, `UPDATE device_data SET recorded_at =
		strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 hour') WHERE deveui = 'A840410000000002'`)
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for _, query := range []string{"?hours=12", "?hours=168"} {
		historyCheck(t, historyRequest(b, "GET", dendroHistoryPath(sensorHistoryA, query), authorization),
			413, dendroHistoryLimitBody)
	}
}

// Both auth modes admit the same accounts and devices as sensor history, at
// raw and long ranges, without writing.
func TestDendroHistoryPermissionsReadOnly(t *testing.T) {
	const other, deleted = "A840410000000003", "A840410000000004"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newDendroHistoryBackend(t, scoped)
			rainHistoryZone(t, b, 2, 2, "Africa/Kampala")
			dendroHistoryDevice(t, b, other, 2, "2")
			dendroHistoryDevice(t, b, deleted, 1, "1")
			b.historyExec(t, "UPDATE devices SET deleted_at='2026-01-02' WHERE deveui='"+deleted+"'")
			at := windIntervalStamp(time.Now().Add(-time.Minute))
			for _, eui := range []string{sensorHistoryA, other, deleted} {
				dendroHistoryInsert(t, b, eui, at, "dendro_position_mm", "1")
			}
			b.historyExec(t, "PRAGMA query_only = ON")
			state := func() (changes, schema int) {
				t.Helper()
				var readOnly int
				if err := b.db.QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 1 {
					t.Fatalf("query_only = %d, want 1 (%v)", readOnly, err)
				}
				if err := b.db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&changes); err != nil {
					t.Fatal(err)
				}
				if err := b.db.QueryRowContext(t.Context(), "PRAGMA schema_version").Scan(&schema); err != nil {
					t.Fatal(err)
				}
				return changes, schema
			}
			changes, schema := state()

			now := time.Now()
			farmer := rainHistoryToken(t, 1, "farmer", now)
			renamed := rainHistoryToken(t, 1, "renamed", now)
			others := 0
			if scoped == "1" {
				others = 1
			}
			for _, query := range []string{"", "?hours=12", "?hours=168", "?hours=2160"} {
				for eui, want := range map[string]int{
					sensorHistoryA: 1, "a8:40:41:00:00:00:00:02": 1, deleted: 1, other: others, "A840410000000099": 0,
				} {
					got := dendroHistoryPositions(t, b, dendroHistoryPath(eui, query), farmer)
					if len(got) != want {
						t.Fatalf("%s %q: got %v, want %d points", eui, query, got, want)
					}
				}
				target := dendroHistoryPath(sensorHistoryA, query)
				historyCheck(t, historyRequest(b, "GET", target, ""), 401, `{"message":"Unauthorized"}`)
				historyCheck(t, historyRequest(b, "GET", target, "Bearer synthetic.invalid"), 401, `{"message":"Invalid token"}`)
				if scoped == "1" {
					historyCheck(t, historyRequest(b, "GET", target, renamed), 403, `{"message":"forbidden"}`)
				} else {
					// The legacy route filters by user id only.
					dendroHistoryPositions(t, b, target, renamed)
				}
			}
			historyCheck(t, historyRequest(b, "GET", dendroHistoryPath("%20", ""), farmer), 400, `{"message":"Missing deveui"}`)
			historyCheck(t, historyRequest(b, "GET", dendroHistoryPath("not-a-device", "?hours=168"), farmer), 200, `[]`)
			// The window is judged before a malformed device answers empty.
			historyCheck(t, historyRequest(b, "GET", dendroHistoryPath("not-a-device", "?hours=1e300"), farmer),
				500, `{"message":"Invalid time value"}`)
			if c, s := state(); c != changes || s != schema {
				t.Fatalf("total_changes %d->%d, schema_version %d->%d", changes, c, schema, s)
			}

			b.historyExec(t, "PRAGMA query_only = OFF")
			b.historyExec(t, "UPDATE users SET disabled_at='2026-01-02' WHERE id=1")
			for _, query := range []string{"", "?hours=168"} {
				w := historyRequest(b, "GET", dendroHistoryPath(sensorHistoryA, query), farmer)
				if w.Code != 401 {
					t.Fatalf("disabled account %q: %d %s", query, w.Code, w.Body.String())
				}
			}
		})
	}
}
