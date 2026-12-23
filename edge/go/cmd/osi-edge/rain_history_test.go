package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/auth"
	"osi-edge/internal/jsvalue"
)

const rainHistorySecret = "synthetic-rain-history-secret"

type rainHistoryView struct {
	Version       int     `json:"version"`
	Deveui        *string `json:"deveui"`
	Timezone      string  `json:"timezone"`
	TimezoneBasis string  `json:"timezone_basis"`
	PeriodStart   string  `json:"period_start"`
	PeriodEnd     string  `json:"period_end"`
	Days          []struct {
		Day         string   `json:"day"`
		PeriodStart string   `json:"period_start"`
		PeriodEnd   string   `json:"period_end"`
		TotalMM     *float64 `json:"total_mm"`
		Samples     int      `json:"samples"`
		Quality     string   `json:"quality"`
		Reasons     []string `json:"reasons"`
		SoFar       bool     `json:"so_far"`
	} `json:"days"`
}

// lines is one "day total samples quality reasons" line per day.
func (v rainHistoryView) lines() []string {
	var out []string
	for _, day := range v.Days {
		total := "null"
		if day.TotalMM != nil {
			total = strconv.FormatFloat(*day.TotalMM, 'f', -1, 64)
		}
		out = append(out, fmt.Sprintf("%s %s %d %s %q", day.Day, total, day.Samples, day.Quality, day.Reasons))
	}
	return out
}

func (v rainHistoryView) samples() (samples int, total float64) {
	for _, day := range v.Days {
		samples += day.Samples
		if day.TotalMM != nil {
			total += *day.TotalMM
		}
	}
	return samples, total
}

// newRainHistoryBackend serves a copy of the seed with two synthetic accounts,
// the farmer's Zurich zone with one gauge, and the statements given.
func newRainHistoryBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("AUTH_TOKEN_SECRET", rainHistorySecret)
	t.Setenv("OSI_SCOPED_ACCESS", scoped)
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	b.historyExec(t, `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
		(1,'farmer','synthetic-unused','2026-01-01','admin','rain-farmer'),
		(2,'neighbour','synthetic-unused','2026-01-01','admin','rain-neighbour')`)
	rainHistoryZone(t, b, 1, 1, "Europe/Zurich")
	rainHistoryDevice(t, b, "A840410000000001", 1, "1")
	for _, statement := range statements {
		b.historyExec(t, statement)
	}
	return b
}

func rainHistoryZone(t *testing.T, b *backend, id, user int, timezone string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO irrigation_zones(id,name,user_id,timezone,zone_uuid)
		VALUES(%d,'Zone %d',%d,'%s','rain-zone-%d')`, id, id, user, timezone, id))
}

// zone is a zone id or NULL.
func rainHistoryDevice(t *testing.T, b *backend, eui string, user int, zone string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
		VALUES('%s','Gauge','AQUASCOPE_LORAIN',%d,%s,'2026-01-01','2026-01-01')`, eui, user, zone))
}

func rainHistoryRow(t *testing.T, b *backend, eui, recordedAt, mm string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO device_data(deveui,recorded_at,rain_mm_delta) VALUES('%s','%s',%s)`,
		eui, recordedAt, mm))
}

func rainHistoryInstrumentDay(t *testing.T, b *backend, eui, date, timezone, coverage, reasons string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO rain_instrument_days(deveui,date,timezone,amount_mm,coverage,reasons,policy_version,computed_at)
		VALUES('%s','%s','%s',99,'%s','%s',1,'2026-01-01T00:00:00.000Z')`, eui, date, timezone, coverage, reasons))
}

// rainHistoryAt runs the history at a fixed instant.
func rainHistoryAt(t *testing.T, b *backend, eui string, days int, owner []any, now string) (rainHistoryView, string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, now)
	if err != nil {
		t.Fatal(err)
	}
	value, err := b.rainDailyHistory(t.Context(), eui, days, owner, at)
	if err != nil {
		t.Fatal(err)
	}
	body, err := jsvalue.Stringify(value)
	if err != nil {
		t.Fatal(err)
	}
	var view rainHistoryView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	return view, string(body)
}

func rainHistoryToken(t *testing.T, id int, username string, issued time.Time) string {
	t.Helper()
	token, err := auth.Issue(rainHistorySecret, jsvalue.Num(float64(id)), jsvalue.Str(username), jsvalue.Obj(), issued.Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func rainHistoryGet(t *testing.T, b *backend, target, authorization string) rainHistoryView {
	t.Helper()
	w := historyRequest(b, "GET", target, authorization)
	if w.Code != 200 {
		t.Fatalf("%s: got %d %s", target, w.Code, w.Body.String())
	}
	var view rainHistoryView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func rainHistoryCheckLines(t *testing.T, view rainHistoryView, want ...string) {
	t.Helper()
	if got := view.lines(); !slices.Equal(got, want) {
		t.Fatalf("days:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The autumn window has a 25-hour day. The body is compared whole, so field
// order, number spelling and the request-time end are covered too.
func TestRainHistoryDSTFallBack(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	for _, row := range [][2]string{
		{"2026-10-23T21:59:59.999Z", "9"},              // before the window
		{"2026-10-23T22:00:00.000Z", "0.1"},            // first instant of the 24th
		{"2026-10-24 21:59:59", "0.2"},                 // zone-less is UTC
		{"2026-10-24T22:00:00+00:00", "0.4"},           // first instant of the 25th
		{"2026-10-25T22:30:00.123456789+00:00", "0.8"}, // its 25th hour
		{"2026-10-26T00:15:00+01:00", "1"},             // offset spelling, the 26th
		{"2026-10-26T09:00:00.000Z", "5"},              // the request instant is excluded
	} {
		rainHistoryRow(t, b, "A840410000000001", row[0], row[1])
	}
	_, body := rainHistoryAt(t, b, "A840410000000001", 3, []any{1.0}, "2026-10-26T09:00:00Z")
	want := `{"version":2,"deveui":"A840410000000001","timezone":"Europe/Zurich","timezone_basis":"zone",` +
		`"period_start":"2026-10-23T22:00:00.000Z","period_end":"2026-10-26T09:00:00.000Z","days":[` +
		`{"day":"2026-10-24","period_start":"2026-10-23T22:00:00.000Z","period_end":"2026-10-24T22:00:00.000Z","total_mm":0.3,"samples":2,"quality":"received_only","reasons":[],"so_far":false},` +
		`{"day":"2026-10-25","period_start":"2026-10-24T22:00:00.000Z","period_end":"2026-10-25T23:00:00.000Z","total_mm":1.2,"samples":2,"quality":"received_only","reasons":[],"so_far":false},` +
		`{"day":"2026-10-26","period_start":"2026-10-25T23:00:00.000Z","period_end":"2026-10-26T09:00:00.000Z","total_mm":1,"samples":1,"quality":"received_only","reasons":[],"so_far":true}]}`
	if body != want {
		t.Fatalf("body:\n%s\nwant:\n%s", body, want)
	}
}

func TestRainHistoryDSTGap(t *testing.T) {
	// Zurich skips 02:00 (23-hour day); Santiago skips local midnight.
	for _, test := range []struct {
		name, zone, now string
		rows            []string
		days            []string
	}{
		{"spring", "Europe/Zurich", "2026-03-30T12:00:00Z",
			[]string{"2026-03-29T21:45:00Z", "2026-03-29T22:00:00Z"},
			[]string{
				"2026-03-28 2026-03-27T23:00:00.000Z 2026-03-28T23:00:00.000Z 0",
				"2026-03-29 2026-03-28T23:00:00.000Z 2026-03-29T22:00:00.000Z 1",
				"2026-03-30 2026-03-29T22:00:00.000Z 2026-03-30T12:00:00.000Z 1",
			}},
		{"missing midnight", "America/Santiago", "2026-09-07T12:00:00Z",
			[]string{"2026-09-06T03:59:59.999Z", "2026-09-06T04:00:00.000Z"},
			[]string{
				"2026-09-05 2026-09-05T04:00:00.000Z 2026-09-06T04:00:00.000Z 1",
				"2026-09-06 2026-09-06T04:00:00.000Z 2026-09-07T03:00:00.000Z 1",
				"2026-09-07 2026-09-07T03:00:00.000Z 2026-09-07T12:00:00.000Z 0",
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newRainHistoryBackend(t, "0",
				"UPDATE irrigation_zones SET timezone='"+test.zone+"' WHERE id=1")
			for _, at := range test.rows {
				rainHistoryRow(t, b, "A840410000000001", at, "0.2")
			}
			view, _ := rainHistoryAt(t, b, "A840410000000001", 3, []any{1.0}, test.now)
			var got []string
			for _, day := range view.Days {
				got = append(got, fmt.Sprintf("%s %s %s %d", day.Day, day.PeriodStart, day.PeriodEnd, day.Samples))
			}
			if !slices.Equal(got, test.days) || view.PeriodStart != view.Days[0].PeriodStart {
				t.Fatalf("days:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(test.days, "\n"))
			}
		})
	}
}

// A day without rows is null, an observed zero is 0, and the instrument day
// supplies only quality and reasons, never the amount.
func TestRainHistoryCoverage(t *testing.T) {
	const eui, zone = "A840410000000001", "Europe/Zurich"
	b := newRainHistoryBackend(t, "0")
	rainHistoryDevice(t, b, "A840410000000002", 1, "1")
	rainHistoryRow(t, b, eui, "2026-06-06T08:00:00Z", "0")
	rainHistoryRow(t, b, eui, "2026-06-06T09:00:00Z", "0")
	rainHistoryRow(t, b, eui, "2026-06-07T08:00:00Z", "NULL")
	rainHistoryRow(t, b, eui, "2026-06-08T08:00:00Z", "0.0004")
	rainHistoryRow(t, b, eui, "2026-06-08T08:05:00Z", "0.0004")
	rainHistoryRow(t, b, eui, "2026-06-09T08:00:00Z", "1.25")
	rainHistoryRow(t, b, eui, "2026-06-10T08:00:00Z", "0.5")
	rainHistoryRow(t, b, "A840410000000002", "2026-06-05T08:00:00Z", "7")

	rainHistoryInstrumentDay(t, b, eui, "2026-06-05", "UTC", "complete", `["other_timezone"]`)
	rainHistoryInstrumentDay(t, b, "A840410000000002", "2026-06-05", zone, "complete", `["other_device"]`)
	rainHistoryInstrumentDay(t, b, eui, "2026-06-06", zone, "complete", "")
	rainHistoryInstrumentDay(t, b, eui, "2026-06-07", zone, "unknown", `["no_reports"]`)
	rainHistoryInstrumentDay(t, b, eui, "2026-06-08", zone, "partial", `["gap",2,null]`)
	rainHistoryInstrumentDay(t, b, eui, "2026-06-09", zone, "partial", "not json")
	rainHistoryInstrumentDay(t, b, eui, "2026-06-10", zone, "complete_so_far", `{"a":1}`)

	view, _ := rainHistoryAt(t, b, eui, 6, []any{1.0}, "2026-06-10T12:00:00Z")
	rainHistoryCheckLines(t, view,
		`2026-06-05 null 0 received_only []`,
		`2026-06-06 0 2 complete []`,
		`2026-06-07 null 0 unknown ["no_reports"]`,
		`2026-06-08 0.001 2 partial ["gap" "2" "null"]`,
		`2026-06-09 1.25 1 partial ["quality_reasons_unreadable"]`,
		`2026-06-10 0.5 1 complete_so_far []`,
	)
}

func TestRainHistoryTimezone(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	for id, timezone := range map[int]string{2: "Africa/Kampala", 3: "CET", 4: "Mars/Base", 5: "", 6: "Asia/Tokyo"} {
		rainHistoryZone(t, b, id, 1, timezone)
	}
	b.historyExec(t, "UPDATE irrigation_zones SET deleted_at='2026-01-02' WHERE id=6")
	for eui, zone := range map[string]string{
		"A840410000000011": "NULL", "A840410000000012": "NULL", "A840410000000013": "3",
		"A840410000000014": "4", "A840410000000015": "5", "A840410000000016": "6", "A840410000000017": "NULL",
	} {
		rainHistoryDevice(t, b, eui, 1, zone)
	}
	// The lowest zone id wins, whatever the insert order.
	b.historyExec(t, `INSERT INTO weather_station_zones(deveui,zone_id) VALUES
		('A840410000000011',3),('A840410000000011',2),('A840410000000015',2),('A840410000000017',3)`)

	for _, test := range []struct{ eui, timezone, basis string }{
		{"A840410000000001", "Europe/Zurich", "zone"},
		{"A840410000000011", "Africa/Kampala", "weather_station_zone"},
		{"A840410000000012", "UTC", "unassigned_default"},
		{"A840410000000013", "CET", "abbreviation"},
		{"A840410000000014", "UTC", "invalid"},
		{"A840410000000015", "Africa/Kampala", "weather_station_zone"},
		{"A840410000000016", "UTC", "unassigned_default"},
		{"A840410000000017", "CET", "abbreviation"},
	} {
		view, _ := rainHistoryAt(t, b, test.eui, 1, []any{1.0}, "2026-06-10T12:00:00Z")
		if view.Timezone != test.timezone || view.TimezoneBasis != test.basis {
			t.Errorf("%s: got %s/%s, want %s/%s", test.eui, view.Timezone, view.TimezoneBasis, test.timezone, test.basis)
		}
	}
}

func TestRainHistoryOwnership(t *testing.T) {
	const own, other, deleted = "A840410000000001", "A840410000000002", "A840410000000003"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			rainHistoryZone(t, b, 2, 2, "Africa/Kampala")
			rainHistoryDevice(t, b, other, 2, "2")
			rainHistoryDevice(t, b, deleted, 1, "1")
			b.historyExec(t, "UPDATE devices SET deleted_at='2026-01-02' WHERE deveui='"+deleted+"'")
			at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
			for _, eui := range []string{own, other, deleted} {
				rainHistoryRow(t, b, eui, at, "0.2")
			}
			authorization := rainHistoryToken(t, 1, "farmer", time.Now())
			get := func(eui string) rainHistoryView {
				return rainHistoryGet(t, b, "/api/devices/"+eui+"/rain-history?days=3", authorization)
			}
			check := func(view rainHistoryView, timezone, basis string, want int) {
				t.Helper()
				if samples, _ := view.samples(); samples != want || view.Timezone != timezone || view.TimezoneBasis != basis {
					t.Fatalf("got %d samples in %s/%s, want %d in %s/%s",
						samples, view.Timezone, view.TimezoneBasis, want, timezone, basis)
				}
			}

			check(get(own), "Europe/Zurich", "zone", 1)
			if scoped == "1" {
				check(get(other), "Africa/Kampala", "zone", 1)
			} else {
				view := get(other)
				check(view, "UTC", "unassigned_default", 0)
				if view.Deveui == nil || *view.Deveui != other {
					t.Fatalf("deveui = %v", view.Deveui)
				}
			}
			// A soft-deleted device keeps its rows, in UTC: the reference's
			// sum does not filter deleted_at, its timezone lookup does.
			check(get(deleted), "UTC", "unassigned_default", 1)
			check(get("A840410000000099"), "UTC", "unassigned_default", 0)

			// The owner filter also guards the instrument days.
			rainHistoryInstrumentDay(t, b, other, "2026-06-10", "UTC", "complete", "[]")
			rainHistoryInstrumentDay(t, b, deleted, "2026-06-10", "UTC", "complete", "[]")
			for _, eui := range []string{other, deleted} {
				view, _ := rainHistoryAt(t, b, eui, 1, []any{1.0}, "2026-06-10T12:00:00Z")
				rainHistoryCheckLines(t, view, `2026-06-10 null 0 received_only []`)
			}

			// Separators are dropped; anything but 16 hex digits is no device.
			check(get("a8:40:41:00:00:00:00:01"), "Europe/Zurich", "zone", 1)
			view := get("not-a-device")
			check(view, "UTC", "unassigned_default", 0)
			if view.Deveui != nil || view.Version != 2 || len(view.Days) != 3 {
				t.Fatalf("invalid deveui: %+v", view)
			}
		})
	}
}

func TestRainHistoryBounds(t *testing.T) {
	b := newRainHistoryBackend(t, "0")
	authorization := rainHistoryToken(t, 1, "farmer", time.Now())
	for query, want := range map[string]int{
		"": 7, "?days=1": 1, "?days=0": 7, "?days=-3": 7, "?days=": 7, "?days=abc": 7,
		"?days=0.2": 1, "?days=2.5": 3, "?days=366": 366, "?days=10000": 366, "?days=Infinity": 7,
		"?days=0x10": 16, "?days=%205%20": 5, "?days=1&days=2": 7, "?days[]=3": 3,
		"?days=2&tz_offset_min=600": 2,
	} {
		view := rainHistoryGet(t, b, "/api/devices/A840410000000001/rain-history"+query, authorization)
		if len(view.Days) != want {
			t.Errorf("%q: %d days, want %d", query, len(view.Days), want)
			continue
		}
		last := view.Days[want-1]
		if view.Timezone != "Europe/Zurich" || view.PeriodStart != view.Days[0].PeriodStart ||
			view.PeriodEnd != last.PeriodEnd || !last.SoFar || (want > 1 && view.Days[0].SoFar) {
			t.Errorf("%q: window %s..%s, last %+v", query, view.PeriodStart, view.PeriodEnd, last)
		}
		for i := 1; i < want; i++ {
			if view.Days[i].PeriodStart != view.Days[i-1].PeriodEnd || view.Days[i].Day <= view.Days[i-1].Day {
				t.Errorf("%q: day %d does not follow day %d", query, i, i-1)
				break
			}
		}
	}
}

func TestRainHistoryHTTPAuth(t *testing.T) {
	const target = "/api/devices/A840410000000001/rain-history"
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			now := time.Now()
			farmer := rainHistoryToken(t, 1, "farmer", now)
			check := func(path, authorization string, status int, body string) {
				t.Helper()
				historyCheck(t, historyRequest(b, "GET", path, authorization), status, body)
			}
			check(target, "", 401, `{"message":"Unauthorized"}`)
			check(target, "Bearer synthetic.invalid", 401, `{"message":"Invalid token"}`)
			check("/api/devices/%20/rain-history", farmer, 400, `{"message":"Missing deveui"}`)
			check("/api/devices/%20/rain-history", "", 401, `{"message":"Unauthorized"}`)
			if w := historyRequest(b, "GET", target, rainHistoryToken(t, 1, "farmer", now.AddDate(-10, 0, 0))); w.Code != 401 {
				t.Fatalf("expired token: %d %s", w.Code, w.Body.String())
			}

			renamed := rainHistoryToken(t, 1, "renamed", now)
			if scoped == "0" {
				// The legacy route filters by user id only.
				rainHistoryGet(t, b, target, renamed)
			} else {
				check(target, renamed, 403, `{"message":"forbidden"}`)
				b.historyExec(t, "UPDATE users SET user_uuid=NULL WHERE id=1")
				check(target, farmer, 403, `{"message":"forbidden"}`)
			}

			b.historyExec(t, "UPDATE users SET disabled_at='2026-01-02' WHERE id=1")
			if w := historyRequest(b, "GET", target, farmer); w.Code != 401 {
				t.Fatalf("disabled account: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// The reference generates and stores a missing secret. This route only reads.
func TestRainHistoryNoSecretCreation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("AUTH_TOKEN_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	db, err := openDB(copySeed(t, root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}

	w := historyRequest(b, "GET", "/api/devices/A840410000000001/rain-history", "Bearer synthetic.invalid")
	historyCheck(t, w, 500, `{"message":"AUTH_TOKEN_SECRET or JWT_SECRET must be configured"}`)
	for _, path := range authSecretPaths() {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("secret file %s: %v", path, err)
		}
	}
}

func TestRainHistoryNoWrites(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			rainHistoryRow(t, b, "A840410000000001", time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), "0.2")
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
			view := rainHistoryGet(t, b, "/api/devices/A840410000000001/rain-history?days=3",
				rainHistoryToken(t, 1, "farmer", time.Now()))
			if samples, total := view.samples(); samples != 1 || total != 0.2 {
				t.Fatalf("got %d samples, %v mm", samples, total)
			}
			if c, s := state(); c != changes || s != schema {
				t.Fatalf("total_changes %d->%d, schema_version %d->%d", changes, c, schema, s)
			}
		})
	}
}
