package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const rainIntervalEUI = "A840410000000001"

func rainIntervalPath(eui, query string) string {
	return "/api/devices/" + eui + "/sensor-history" + query
}

// rainIntervalValues requests a history and returns its amounts in order.
func rainIntervalValues(t *testing.T, b *backend, target, authorization string) []float64 {
	t.Helper()
	w := historyRequest(b, "GET", target, authorization)
	if w.Code != 200 {
		t.Fatalf("%s: got %d %s", target, w.Code, w.Body.String())
	}
	var points []struct {
		T     string  `json:"t"`
		Value float64 `json:"value"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &points); err != nil {
		t.Fatalf("%s: %v in %s", target, err, w.Body.String())
	}
	values := []float64{}
	previous := ""
	for _, point := range points {
		if point.T <= previous {
			t.Fatalf("%s: instant %q follows %q", target, point.T, previous)
		}
		previous = point.T
		values = append(values, point.Value)
	}
	return values
}

// rainIntervalBody runs the history over the 12 hours before 2026-06-10T12:00Z.
func rainIntervalBody(t *testing.T, b *backend, owner []any) (string, error) {
	t.Helper()
	start, end, ok := sensorHistoryWindow(12, time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC))
	if !ok {
		t.Fatal("invalid window")
	}
	points, err := b.rawSensorHistory(t.Context(), rainIntervalEUI, "dd.rain_mm_delta", start, end, owner)
	if err != nil {
		return "", err
	}
	body, err := jsvalue.Stringify(points)
	if err != nil {
		t.Fatal(err)
	}
	return string(body), nil
}

func TestRainIntervalWindow(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		hours float64
		want  time.Duration
	}{
		{12, 12 * time.Hour}, {24, 24 * time.Hour}, {12.5, 12*time.Hour + 30*time.Minute},
		{2400, 2400 * time.Hour}, {0, 24 * time.Hour}, {-1, 24 * time.Hour},
		{math.NaN(), 24 * time.Hour}, {math.Inf(1), 24 * time.Hour},
	} {
		start, end, ok := sensorHistoryWindow(test.hours, now)
		if !ok || !end.Equal(now) || end.Sub(start) != test.want {
			t.Errorf("%v hours: %s..%s %v", test.hours, start, end, ok)
		}
	}
	if _, _, ok := sensorHistoryWindow(1e300, now); ok {
		t.Error("1e300 hours: want an invalid start")
	}
}

// The window is [now - hours, now) on the row's instant, whatever its spelling.
func TestRainIntervalBounds(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	for _, row := range [][2]string{
		{"2026-06-09T23:59:59.999Z", "9"},              // a millisecond early
		{"2026-06-09T23:59:59.999999+00:00", "9"},      // SQLite rounds this up to the start
		{"2026-06-10T00:00:00.000Z", "0.1"},            // the start is included
		{"2026-06-10T02:00:00+01:00", "0.2"},           // 01:00
		{"2026-06-09T23:30:00-03:00", "0.3"},           // 02:30, dated the day before
		{"2026-06-10 03:00:00", "0.4"},                 // zone-less is UTC
		{"2026-06-10T11:59:59.999999999+00:00", "0.5"}, // digits below the millisecond drop
		{"2026-06-10T12:00:00.000Z", "9"},              // the end is excluded
		{"2026-06-10T13:00:00+01:00", "9"},             // the same end instant
		{"2026-06-10Tunreadable", "9"},
	} {
		rainHistoryRow(t, b, rainIntervalEUI, row[0], row[1])
	}
	body, err := rainIntervalBody(t, b, []any{1.0})
	want := `[{"t":"2026-06-10T00:00:00.000Z","value":0.1},{"t":"2026-06-10T01:00:00.000Z","value":0.2},` +
		`{"t":"2026-06-10T02:30:00.000Z","value":0.3},{"t":"2026-06-10T03:00:00.000Z","value":0.4},` +
		`{"t":"2026-06-10T11:59:59.999Z","value":0.5}]`
	if err != nil || body != want {
		t.Fatalf("body = %s, %v\nwant %s", body, err, want)
	}
}

// One point per instant from the highest id, then missing values are dropped.
func TestRainIntervalDedup(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	for _, row := range [][2]string{
		// The later row sorts first as text.
		{"2026-06-10T09:00:00+01:00", "1"}, {"2026-06-10 08:00:00", "2"},
		// A newer null hides the older amount.
		{"2026-06-10T08:05:00.000Z", "3"}, {"2026-06-10T09:05:00+01:00", "NULL"},
		// A newer zero replaces a null and stays.
		{"2026-06-10T08:10:00.000Z", "NULL"}, {"2026-06-10T08:10:00+00:00", "0"},
		{"2026-06-10T08:15:00.000Z", "'not-a-number'"},
		{"2026-06-10T08:20:00.000Z", "''"},
		{"2026-06-10T08:25:00.000Z", "0"},
	} {
		rainHistoryRow(t, b, rainIntervalEUI, row[0], row[1])
	}
	body, err := rainIntervalBody(t, b, []any{1.0})
	want := `[{"t":"2026-06-10T08:00:00.000Z","value":2},{"t":"2026-06-10T08:10:00.000Z","value":0},` +
		`{"t":"2026-06-10T08:25:00.000Z","value":0}]`
	if err != nil || body != want {
		t.Fatalf("body = %s, %v\nwant %s", body, err, want)
	}
}

// Every range lists the uplinks themselves: nothing is bucketed or rolled up.
func TestRainIntervalRanges(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	now := time.Now().UTC()
	for _, row := range []struct {
		age time.Duration
		mm  string
	}{
		{40 * 24 * time.Hour, "5"}, {30 * time.Hour, "4"}, {18 * time.Hour, "3"},
		{time.Hour, "2"}, {time.Hour - time.Second, "1"},
	} {
		rainHistoryRow(t, b, rainIntervalEUI, now.Add(-row.age).Format("2006-01-02T15:04:05.000Z"), row.mm)
	}
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for query, want := range map[string][]float64{
		"&hours=12": {2, 1}, "&hours=24": {3, 2, 1}, "": {3, 2, 1}, "&hours=abc": {3, 2, 1},
		"&hours=48": {4, 3, 2, 1}, "&hours=2400": {5, 4, 3, 2, 1},
	} {
		got := rainIntervalValues(t, b, rainIntervalPath(rainIntervalEUI, "?field=rain_mm_delta"+query), authorization)
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", query, got, want)
		}
	}
}

func TestRainIntervalPermissions(t *testing.T) {
	const other, deleted = "A840410000000002", "A840410000000003"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			rainHistoryZone(t, b, 2, 2, "Africa/Kampala")
			rainHistoryDevice(t, b, other, 2, "2")
			rainHistoryDevice(t, b, deleted, 1, "1")
			b.historyExec(t, "UPDATE devices SET deleted_at='2026-01-02' WHERE deveui='"+deleted+"'")
			at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
			for _, eui := range []string{rainIntervalEUI, other, deleted} {
				rainHistoryRow(t, b, eui, at, "0.2")
			}
			now := time.Now()
			farmer := rainHistoryToken(t, 1, "farmer", now)
			target := rainIntervalPath(rainIntervalEUI, "?field=rain_mm_delta")
			check := func(path, authorization string, status int, body string) {
				t.Helper()
				historyCheck(t, historyRequest(b, "GET", path, authorization), status, body)
			}
			count := func(eui string, want int) {
				t.Helper()
				path := rainIntervalPath(eui, "?field=rain_mm_delta")
				if got := rainIntervalValues(t, b, path, farmer); len(got) != want {
					t.Fatalf("%s: got %v, want %d points", eui, got, want)
				}
			}

			count(rainIntervalEUI, 1)
			count("a8:40:41:00:00:00:00:01", 1)
			count(deleted, 1)
			count("A840410000000099", 0)
			if scoped == "1" {
				count(other, 1)
			} else {
				count(other, 0)
			}

			check(target, "", 401, `{"message":"Unauthorized"}`)
			check(target, "Bearer synthetic.invalid", 401, `{"message":"Invalid token"}`)
			check(rainIntervalPath("%20", ""), "", 401, `{"message":"Unauthorized"}`)
			check(rainIntervalPath("%20", ""), farmer, 400, `{"message":"Missing deveui"}`)
			if w := historyRequest(b, "GET", target, rainHistoryToken(t, 1, "farmer", now.AddDate(-10, 0, 0))); w.Code != 401 {
				t.Fatalf("expired token: %d %s", w.Code, w.Body.String())
			}

			renamed := rainHistoryToken(t, 1, "renamed", now)
			// The missing field is reported before the account is looked up.
			check(rainIntervalPath(rainIntervalEUI, ""), renamed, 400, `{"message":"Missing field"}`)
			if scoped == "0" {
				// The legacy route filters by user id only.
				rainIntervalValues(t, b, target, renamed)
			} else {
				check(target, renamed, 403, `{"message":"forbidden"}`)
			}

			b.historyExec(t, "UPDATE users SET disabled_at='2026-01-02' WHERE id=1")
			if w := historyRequest(b, "GET", target, farmer); w.Code != 401 {
				t.Fatalf("disabled account: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestRainIntervalParameters(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	rainHistoryRow(t, b, rainIntervalEUI, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), "0.2")
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for _, test := range []struct {
		eui, query string
		status     int
		body       string
	}{
		{rainIntervalEUI, "", 400, `{"message":"Missing field"}`},
		{rainIntervalEUI, "?field=", 400, `{"message":"Missing field"}`},
		{rainIntervalEUI, "?field=%20", 400, `{"message":"Missing field"}`},
		{rainIntervalEUI, "?field=temperature", 400, `{"message":"Invalid field"}`},
		{rainIntervalEUI, "?field=RAIN_MM_DELTA", 400, `{"message":"Invalid field"}`},
		{rainIntervalEUI, "?field=rain_mm_delta%3BDROP", 400, `{"message":"Invalid field"}`},
		{rainIntervalEUI, "?field=rain_mm_delta&field=rain_mm_delta", 400, `{"message":"Invalid field"}`},
		{rainIntervalEUI, "?field=rain_mm_delta&hours=1e300", 500, `{"message":"Invalid time value"}`},
		{"not-a-device", "?field=temperature", 200, `[]`},
	} {
		t.Run(fmt.Sprintf("%s%s", test.eui, test.query), func(t *testing.T) {
			w := historyRequest(b, "GET", rainIntervalPath(test.eui, test.query), authorization)
			historyCheck(t, w, test.status, test.body)
		})
	}
	got := rainIntervalValues(t, b, rainIntervalPath(rainIntervalEUI, "?field=%20rain_mm_delta%20"), authorization)
	if !slices.Equal(got, []float64{0.2}) {
		t.Fatalf("padded field: %v", got)
	}
}

// The limit counts rows read, including ones later dropped as missing.
func TestRainIntervalLimit(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 29999)
		INSERT INTO device_data(deveui,recorded_at,rain_mm_delta)
		SELECT 'A840410000000001', strftime('%Y-%m-%dT%H:%M:%fZ', '2026-06-10 01:00:00', '+' || i || ' seconds'), 0 FROM n`)
	if _, err := rainIntervalBody(t, b, []any{1.0}); err != nil {
		t.Fatalf("30000 rows: %v", err)
	}
	rainHistoryRow(t, b, rainIntervalEUI, "2026-06-10T11:00:00.000Z", "NULL")
	if body, err := rainIntervalBody(t, b, []any{1.0}); !errors.Is(err, errSensorHistoryLimit) {
		t.Fatalf("30001 rows: %d bytes, %v", len(body), err)
	}
	// The route's window ends at the real clock, so it gets its own recent rows.
	b.historyExec(t, `UPDATE device_data SET recorded_at =
		strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 hour') WHERE deveui = 'A840410000000001'`)
	w := historyRequest(b, "GET", rainIntervalPath(rainIntervalEUI, "?field=rain_mm_delta&hours=12"),
		rainHistoryToken(t, 1, "farmer", time.Now()))
	historyCheck(t, w, 413, `{"message":"History raw row limit exceeded; select a shorter interval or fewer sources"}`)
}

func TestRainIntervalNoWrites(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			rainHistoryRow(t, b, rainIntervalEUI, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), "0.2")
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
			got := rainIntervalValues(t, b, rainIntervalPath(rainIntervalEUI, "?field=rain_mm_delta&hours=12"),
				rainHistoryToken(t, 1, "farmer", time.Now()))
			if !slices.Equal(got, []float64{0.2}) {
				t.Fatalf("got %v", got)
			}
			if c, s := state(); c != changes || s != schema {
				t.Fatalf("total_changes %d->%d, schema_version %d->%d", changes, c, schema, s)
			}
		})
	}
}

var windIntervalFields = []string{"wind_speed_mps", "wind_gust_mps", "wind_direction_deg"}

func windIntervalPath(eui, field, query string) string {
	return rainIntervalPath(eui, "?field="+field+query)
}

// windIntervalStamp spells an instant as the history lists it.
func windIntervalStamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

// Each value is an SQL literal.
func windIntervalRow(t *testing.T, b *backend, eui, recordedAt, speed, gust, direction string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO device_data(deveui,recorded_at,wind_speed_mps,wind_gust_mps,wind_direction_deg)
		VALUES('%s','%s',%s,%s,%s)`, eui, recordedAt, speed, gust, direction))
}

// Each field drops only its own missing points; calm and north are values.
func TestWindIntervalMissingPoints(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	var stamps [4]string
	for i, row := range [][3]string{
		{"0", "NULL", "0"},
		{"NULL", "2.5", "NULL"},
		{"1.5", "''", "359.5"},
		{"'not-a-number'", "0", "NULL"},
	} {
		stamps[i] = windIntervalStamp(at.Add(time.Duration(i) * time.Minute))
		windIntervalRow(t, b, rainIntervalEUI, stamps[i], row[0], row[1], row[2])
	}
	point := func(i int, value string) string { return `{"t":"` + stamps[i] + `","value":` + value + `}` }
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for field, want := range map[string]string{
		"wind_speed_mps":     "[" + point(0, "0") + "," + point(2, "1.5") + "]",
		"wind_gust_mps":      "[" + point(1, "2.5") + "," + point(3, "0") + "]",
		"wind_direction_deg": "[" + point(0, "0") + "," + point(2, "359.5") + "]",
	} {
		w := historyRequest(b, "GET", windIntervalPath(rainIntervalEUI, field, "&hours=12"), authorization)
		historyCheck(t, w, 200, want)
	}
}

// The highest id wins an instant per field, so a newer null hides older wind.
func TestWindIntervalDedup(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	// The later row sorts first as text.
	windIntervalRow(t, b, rainIntervalEUI, at.In(time.FixedZone("", 3600)).Format(time.RFC3339), "1", "4", "90")
	windIntervalRow(t, b, rainIntervalEUI, at.Format("2006-01-02 15:04:05"), "2", "NULL", "0")
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	point := `[{"t":"` + windIntervalStamp(at) + `","value":`
	for field, want := range map[string]string{
		"wind_speed_mps":     point + "2}]",
		"wind_gust_mps":      "[]",
		"wind_direction_deg": point + "0}]",
	} {
		w := historyRequest(b, "GET", windIntervalPath(rainIntervalEUI, field, ""), authorization)
		historyCheck(t, w, 200, want)
	}
}

// Wind is raw up to 24 hours, including the default; longer ranges reach back
// further, one value per bucket.
func TestWindIntervalHours(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	now := time.Now()
	for _, row := range []struct {
		age   time.Duration
		value string
	}{{30 * time.Hour, "9"}, {18 * time.Hour, "3"}, {time.Hour, "1"}} {
		windIntervalRow(t, b, rainIntervalEUI, windIntervalStamp(now.Add(-row.age)), row.value, row.value, row.value)
	}
	authorization := rainHistoryToken(t, 1, "farmer", now)
	for _, field := range windIntervalFields {
		for _, query := range []string{"", "&hours=24", "&hours=abc", "&hours=0", "&hours=-1",
			"&hours=Infinity", "&hours=-Infinity", "&hours=12"} {
			want := []float64{3, 1}
			if query == "&hours=12" {
				want = []float64{1}
			}
			got := rainIntervalValues(t, b, windIntervalPath(rainIntervalEUI, field, query), authorization)
			if !slices.Equal(got, want) {
				t.Errorf("%s %q: got %v, want %v", field, query, got, want)
			}
		}
		for query, want := range map[string][]float64{
			"&hours=24.5": {3, 1}, "&hours=48": {9, 3, 1}, "&hours=168": {9, 3, 1},
		} {
			got := rainIntervalValues(t, b, windIntervalPath(rainIntervalEUI, field, query), authorization)
			if !slices.Equal(got, want) {
				t.Errorf("%s %q: got %v, want %v", field, query, got, want)
			}
		}
		w := historyRequest(b, "GET", windIntervalPath(rainIntervalEUI, field, "&hours=1e300"), authorization)
		historyCheck(t, w, 500, `{"message":"Invalid time value"}`)
	}
}

func TestWindIntervalRefusals(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	windIntervalRow(t, b, rainIntervalEUI, windIntervalStamp(time.Now().Add(-time.Minute)), "1", "2", "3")
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for _, field := range []string{"wind_speed", "WIND_SPEED_MPS", "dd.wind_speed_mps", "wind_speed_mps%3BDROP",
		"wind_speed_mps,wind_gust_mps", "wind_speed_mps&field=wind_gust_mps", "et0_mm"} {
		w := historyRequest(b, "GET", windIntervalPath(rainIntervalEUI, field, ""), authorization)
		historyCheck(t, w, 400, `{"message":"Invalid field"}`)
	}
	// As the reference, a malformed device is empty at any range.
	w := historyRequest(b, "GET", windIntervalPath("not-a-device", "wind_speed_mps", "&hours=168"), authorization)
	historyCheck(t, w, 200, `[]`)
	got := rainIntervalValues(t, b, windIntervalPath(rainIntervalEUI, "%20wind_gust_mps%20", ""), authorization)
	if !slices.Equal(got, []float64{2}) {
		t.Fatalf("padded field: %v", got)
	}
}

// Wind admits the same accounts and devices as rain, and reads without writing.
func TestWindIntervalPermissions(t *testing.T) {
	const other, deleted = "A840410000000002", "A840410000000003"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			rainHistoryZone(t, b, 2, 2, "Africa/Kampala")
			rainHistoryDevice(t, b, other, 2, "2")
			rainHistoryDevice(t, b, deleted, 1, "1")
			b.historyExec(t, "UPDATE devices SET deleted_at='2026-01-02' WHERE deveui='"+deleted+"'")
			at := windIntervalStamp(time.Now().Add(-time.Minute))
			for _, eui := range []string{rainIntervalEUI, other, deleted} {
				windIntervalRow(t, b, eui, at, "1", "2", "3")
			}
			b.historyExec(t, "PRAGMA query_only = ON")
			changes := func() (total int) {
				t.Helper()
				var readOnly int
				if err := b.db.QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 1 {
					t.Fatalf("query_only = %d, want 1 (%v)", readOnly, err)
				}
				if err := b.db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&total); err != nil {
					t.Fatal(err)
				}
				return total
			}
			before := changes()

			now := time.Now()
			farmer := rainHistoryToken(t, 1, "farmer", now)
			renamed := rainHistoryToken(t, 1, "renamed", now)
			others := 0
			if scoped == "1" {
				others = 1
			}
			for _, field := range windIntervalFields {
				for eui, want := range map[string]int{rainIntervalEUI: 1, deleted: 1, other: others} {
					got := rainIntervalValues(t, b, windIntervalPath(eui, field, ""), farmer)
					if len(got) != want {
						t.Fatalf("%s %s: got %v, want %d points", eui, field, got, want)
					}
				}
				target := windIntervalPath(rainIntervalEUI, field, "")
				// The bearer is judged before the range.
				historyCheck(t, historyRequest(b, "GET", target+"&hours=168", ""), 401, `{"message":"Unauthorized"}`)
				historyCheck(t, historyRequest(b, "GET", target, "Bearer synthetic.invalid"), 401, `{"message":"Invalid token"}`)
				if scoped == "1" {
					historyCheck(t, historyRequest(b, "GET", target, renamed), 403, `{"message":"forbidden"}`)
				}
			}
			if after := changes(); after != before {
				t.Fatalf("total_changes %d->%d", before, after)
			}

			b.historyExec(t, "PRAGMA query_only = OFF")
			b.historyExec(t, "UPDATE users SET disabled_at='2026-01-02' WHERE id=1")
			for _, field := range windIntervalFields {
				w := historyRequest(b, "GET", windIntervalPath(rainIntervalEUI, field, ""), farmer)
				if w.Code != 401 {
					t.Fatalf("disabled account %s: %d %s", field, w.Code, w.Body.String())
				}
			}
		})
	}
}
