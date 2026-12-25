package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// The exports run the real routes over a copy of the seed database with
// synthetic rows. Expected bytes follow osi-history-helper and
// osi-history-router at 86d3e16c by reading; no Node-RED recording backs them.

const (
	historyExportTestSite = "0016C001F1000001"
	historyExportBOM      = "\xef\xbb\xbf"
	historyExportTop      = historyExportBOM + "timestamp,site,zone,series_label,card_type,source_key,channel_key,depth_cm,array_id,unit,value\n"
	historyExportKiwiA    = "A840410000000001"
	historyExportKiwiB    = "A840410000000002"
)

const historyExportSeed = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid,disabled_at) VALUES
(2,'other','synthetic-unused','2026-01-01','researcher','uuid-other',NULL),
(3,'gone','synthetic-unused','2026-01-01','admin','uuid-gone','2026-02-01');
INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone,deleted_at) VALUES
(1,'=Plot, "A"',1,'zone-one','Europe/Zurich',NULL),
(2,'Second',2,'zone-two','UTC',NULL),
(3,'Removed',1,'zone-three','UTC','2026-02-01');
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000001','Row A','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01'),
('A840410000000002','Row B','KIWI_SENSOR',2,2,'2026-01-01','2026-01-01')`

func newHistoryExportBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("DEVICE_EUI", "0016c001f1000001")
	t.Setenv("GATEWAY_DEVICE_EUI", "")
	return newHistoryWorkspacesBackend(t, scoped, append([]string{historyExportSeed}, statements...)...)
}

func historyExportGet(t *testing.T, b *backend, target string) *httptest.ResponseRecorder {
	t.Helper()
	return historyRequest(b, http.MethodGet, target, historySessionToken(t, 1, "farmer"))
}

func historyExportZoneTarget(zone int, query string) string {
	return "/api/history/zones/" + strconv.Itoa(zone) + "/export.csv?" + query
}

func historyExportAllTarget(query string) string {
	return "/api/history/export.csv?scope=allZones&" + query
}

// historyExportCheck asserts a CSV answer: exact headers and exact bytes.
func historyExportCheck(t *testing.T, w *httptest.ResponseRecorder, filename, body string) {
	t.Helper()
	headers := historyContractHeaders.Clone()
	headers.Set("Content-Type", "text/csv; charset=utf-8")
	headers.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	if w.Code != 200 || w.Body.String() != body || !reflect.DeepEqual(w.Header(), headers) {
		t.Fatalf("response = %d %v\n%.2000q\nwant %v\n%.2000q", w.Code, w.Header(), w.Body.String(), headers, body)
	}
}

// historyExportLineOf is one expected row whose cells need no quoting beyond
// what the caller wrote.
func historyExportLineOf(cells ...string) string { return strings.Join(cells, ",") + "\n" }

func historyExportKey(card, eui string) string { return card + "-src-" + analysisChannelsHash(eui, 12) }

// historyExportReadOnly makes the connection refuse writes and returns a check
// that no row and no schema object changed.
func historyExportReadOnly(t *testing.T, b *backend) func() {
	t.Helper()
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
	return func() {
		t.Helper()
		if c, s := state(); c != changes || s != schema {
			t.Fatalf("total_changes %d->%d, schema_version %d->%d", changes, c, schema, s)
		}
	}
}

const historyExportRawSeed = `UPDATE devices SET chameleon_swt1_depth_cm=20 WHERE deveui='A840410000000001';
INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001','2026-06-01T10:00:00.000Z',1000),
('A840410000000001','2026-06-01 11:00:00',0),
('A840410000000001','2026-06-01T22:00:00.000Z',7),
('A840410000000002','2026-06-01T10:00:00.000Z',100);
INSERT INTO chameleon_readings(deveui,recorded_at,array_id) VALUES
('A840410000000001','2026-06-01T10:00:00.000Z','0A0B0C')`

// The raw bytes of one soil channel: BOM, formula guard, quoting, plain kPa,
// Java pF, the depth, the array and the end of the Zurich day.
func TestHistoryExportZoneRawBytesAndReadOnly(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryExportBackend(t, scoped, historyExportRawSeed)
			unchanged := historyExportReadOnly(t, b)
			row := func(at, label, channel, unit, value string) string {
				return historyExportLineOf(at, historyExportTestSite, `"'=Plot, ""A"""`, label, "soil",
					historyExportKey("soil", historyExportKiwiA), channel, "20", "0A0B0C", unit, value)
			}
			want := historyExportTop +
				row("2026-06-01T10:00:00.000Z", "Row A - Soil tension (S1)", "swt_1", "kPa", "1000") +
				row("2026-06-01T10:00:00.000Z", "Row A - Soil tension (S1) (pF)", "swt_1_pf", "pF", "4.0") +
				row("2026-06-01T11:00:00.000Z", "Row A - Soil tension (S1)", "swt_1", "kPa", "0")
			historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, "from=2026-06-01&channels=swt_wm1")),
				"zone-1-2026-06-01_2026-06-01-raw.csv", want)
			unchanged()
		})
	}
}

const historyExportTwoZoneSeed = `INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001','2026-06-01T10:05:00.000Z',999),
('A840410000000001','2026-06-01T10:35:00.000Z',1001),
('A840410000000002','2026-06-01T10:00:00.000Z',100)`

// Scoped access exports every zone in id order, daily by default; without it
// only the caller's own zones.
func TestHistoryExportAllZonesBytesAndReadOnly(t *testing.T) {
	zurich := func(at, channel, label, unit, value string) string {
		return historyExportLineOf(at, historyExportTestSite, `"'=Plot, ""A"""`, label, "soil",
			historyExportKey("soil", historyExportKiwiA), channel, "", "", unit, value)
	}
	own := zurich("2026-05-31T22:00:00.000Z", "swt_1", "Row A - Soil tension (S1)", "kPa", "1000") +
		zurich("2026-05-31T22:00:00.000Z", "swt_1_pf", "Row A - Soil tension (S1) (pF)", "pF", "4.0")
	second := func(channel, label, unit, value string) string {
		return historyExportLineOf("2026-06-01T00:00:00.000Z", historyExportTestSite, "Second", label, "soil",
			historyExportKey("soil", historyExportKiwiB), channel, "", "", unit, value)
	}
	others := second("swt_1", "Row B - Soil tension (S1)", "kPa", "100") +
		second("swt_1_pf", "Row B - Soil tension (S1) (pF)", "pF", "3.0")
	for scoped, want := range map[string]string{"0": own, "1": own + others} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryExportBackend(t, scoped, historyExportTwoZoneSeed)
			unchanged := historyExportReadOnly(t, b)
			historyExportCheck(t, historyExportGet(t, b, historyExportAllTarget("from=2026-06-01&to=2026-06-01&channels=swt_1")),
				"all-zones-2026-06-01_2026-06-01-daily.csv", historyExportTop+want)
			unchanged()
		})
	}
}

// Both routes take the same day as from and to, and a day without any zone
// data is the header alone.
func TestHistoryExportEmptyAndSkippedDay(t *testing.T) {
	b := newHistoryExportBackend(t, "0", "UPDATE irrigation_zones SET timezone='Pacific/Apia' WHERE id=1")
	for _, granularity := range []string{"raw", "hourly", "daily"} {
		query := "from=2011-12-30&to=2011-12-30&granularity=" + granularity
		historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, query)),
			"zone-1-2011-12-30_2011-12-30-"+granularity+".csv", historyExportTop)
		historyExportCheck(t, historyExportGet(t, b, historyExportAllTarget(query)),
			"all-zones-2011-12-30_2011-12-30-"+granularity+".csv", historyExportTop)
	}
}

// A listed family blanks only a day with no stored row; LoRain sums its rain
// amounts and keeps the latest daily total; a device without a soil family
// exports what it stored and never a blank.
func TestHistoryExportGranularities(t *testing.T) {
	b := newHistoryExportBackend(t, "0", `INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone) VALUES
(4,'Mixed',1,'zone-four','UTC');
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000004','Clover','TEKTELIC_CLOVER',1,4,'2026-01-01','2026-01-01'),
('A840410000000005','Gauge','AQUASCOPE_LORAIN',1,4,'2026-01-01','2026-01-01');
INSERT INTO device_data(deveui,recorded_at,swt_1,vwc_1,rain_mm_delta,rain_mm_today) VALUES
('A840410000000004','2026-06-01T10:00:00.000Z',100,12.3456,NULL,NULL),
('A840410000000005','2026-06-01T10:05:00.000Z',NULL,NULL,0.2,0.2),
('A840410000000005','2026-06-01T10:35:00.000Z',NULL,NULL,0.3,0.5)`)
	clover := func(at, channel, label, unit, value string) string {
		return historyExportLineOf(at, historyExportTestSite, "Mixed", "Clover - "+label, "soil",
			historyExportKey("soil", "A840410000000004"), channel, "", "", unit, value)
	}
	rain := func(at, channel, label, value string) string {
		return historyExportLineOf(at, historyExportTestSite, "Mixed", "Gauge - "+label, "environment",
			historyExportKey("environment", "A840410000000005"), channel, "", "", "mm", value)
	}
	soil := func(at string) string {
		return clover(at, "swt_1", "Soil tension (S1)", "kPa", "100") +
			clover(at, "swt_1_pf", "Soil tension (S1) (pF)", "pF", "3.0") +
			clover(at, "vwc_1", "VWC 1", "%", "12.346")
	}
	channels := "&channels=swt_1,vwc_1,rain_mm_delta,rain_mm_today"

	historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(4, "from=2026-06-01"+channels)),
		"zone-4-2026-06-01_2026-06-01-raw.csv", historyExportTop+
			soil("2026-06-01T10:00:00.000Z")+
			rain("2026-06-01T10:05:00.000Z", "rain_mm_delta", "Rainfall this interval", "0.2")+
			rain("2026-06-01T10:05:00.000Z", "rain_mm_today", "Rain today", "0.2")+
			rain("2026-06-01T10:35:00.000Z", "rain_mm_delta", "Rainfall this interval", "0.3")+
			rain("2026-06-01T10:35:00.000Z", "rain_mm_today", "Rain today", "0.5"))

	bucket := func(at, sum, today string) string {
		return rain(at, "rain_mm_delta", "Rainfall amount", sum) + rain(at, "rain_mm_today", "Rain today", today)
	}
	historyExportCheck(t, historyExportGet(t, b,
		historyExportZoneTarget(4, "from=2026-06-01&granularity=hourly"+channels)),
		"zone-4-2026-06-01_2026-06-01-hourly.csv", historyExportTop+
			bucket("2026-06-01T10:00:00.000Z", "0.5", "0.5")+soil("2026-06-01T10:00:00.000Z"))
	historyExportCheck(t, historyExportGet(t, b,
		historyExportZoneTarget(4, "from=2026-06-01&to=2026-06-02&granularity=daily"+channels)),
		"zone-4-2026-06-01_2026-06-02-daily.csv", historyExportTop+
			bucket("2026-06-01T00:00:00.000Z", "0.5", "0.5")+soil("2026-06-01T00:00:00.000Z")+
			bucket("2026-06-02T00:00:00.000Z", "", ""))
}

// The daily blank rule over two days: the second has no stored row.
func TestHistoryExportDailyBlanks(t *testing.T) {
	b := newHistoryExportBackend(t, "0", `INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001','2026-06-01T10:00:00.000Z',100)`)
	row := func(at, channel, label, unit, value string) string {
		return historyExportLineOf(at, historyExportTestSite, `"'=Plot, ""A"""`, "Row A - "+label, "soil",
			historyExportKey("soil", historyExportKiwiA), channel, "", "", unit, value)
	}
	historyExportCheck(t, historyExportGet(t, b,
		historyExportZoneTarget(1, "from=2026-06-01&to=2026-06-02&granularity=%20Daily%20&channels=swt_1")),
		"zone-1-2026-06-01_2026-06-02-daily.csv", historyExportTop+
			row("2026-05-31T22:00:00.000Z", "swt_1", "Soil tension (S1)", "kPa", "100")+
			row("2026-05-31T22:00:00.000Z", "swt_1_pf", "Soil tension (S1) (pF)", "pF", "3.0")+
			row("2026-06-01T22:00:00.000Z", "swt_1", "Soil tension (S1)", "kPa", ""))
}

func TestHistoryExportAccess(t *testing.T) {
	notFound := `{"error":"Zone not found or access denied"}`
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryExportBackend(t, scoped)
			unchanged := historyExportReadOnly(t, b)
			zone := historyExportZoneTarget(1, "from=2026-06-01")
			all := historyExportAllTarget("from=2026-06-01&granularity=raw")

			historyCheck(t, historyRequest(b, http.MethodGet, zone, ""), 401, historyErrorUnauthorized)
			historyCheck(t, historyRequest(b, http.MethodGet, all, ""), 401, historyErrorUnauthorized)
			historyCheck(t, historyExportGet(t, b, historyExportZoneTarget(3, "from=2026-06-01")), 404, notFound)
			historyCheck(t, historyRequest(b, http.MethodHead, zone, historySessionToken(t, 1, "farmer")),
				404, historyErrorNotFound)
			historyCheck(t, historyRequest(b, http.MethodHead, all, historySessionToken(t, 1, "farmer")),
				404, `{"error":"Endpoint not found"}`)

			// A disabled account never reaches either route.
			for _, target := range []string{zone, all} {
				w := historyRequest(b, http.MethodGet, target, historySessionToken(t, 3, "gone"))
				if w.Code != 401 || w.Body.String() != `{"message":"Unauthorized"}` {
					t.Fatalf("disabled %s: %d %s", target, w.Code, w.Body.String())
				}
			}

			other := historyExportGet(t, b, historyExportZoneTarget(2, "from=2026-06-01"))
			renamed := historyRequest(b, http.MethodGet, all, historySessionToken(t, 1, "renamed"))
			if scoped == "1" {
				historyExportCheck(t, other, "zone-2-2026-06-01_2026-06-01-raw.csv", historyExportTop)
				historyCheck(t, renamed, 403, historyErrorForbidden)
			} else {
				historyCheck(t, other, 404, notFound)
				historyExportCheck(t, renamed, "all-zones-2026-06-01_2026-06-01-raw.csv", historyExportTop)
			}
			unchanged()
		})
	}
}

func TestHistoryExportRefusals(t *testing.T) {
	b := newHistoryExportBackend(t, "0")
	for _, c := range []struct {
		query  string
		status int
		zone   string
		// all is the all-zones body when it differs.
		all string
	}{
		{"", 400, `{"error":"from must be YYYY-MM-DD"}`, ""},
		{"from=2026-02-30", 400, `{"error":"from must be YYYY-MM-DD"}`, ""},
		{"from=2026-06-01&to=2026-6-2", 400, `{"error":"to must be YYYY-MM-DD"}`, ""},
		{"from=2026-06-02&to=2026-06-01", 400, `{"error":"from must be before or equal to to"}`, ""},
		{"from=9999-01-01", 400, `{"error":"date range cannot include future days"}`, ""},
		{"from=2026-06-01&channels=swt_1,%20Nope", 400, `{"error":"unknown channel: nope"}`, ""},
		{"from=2026-06-01&granularity=weekly", 400, `{"error":"granularity must be raw, hourly, or daily"}`, ""},
		{"from=2026-01-01&to=2026-04-03&granularity=raw", 413,
			`{"error":"range too large for this granularity","suggestion":"choose a coarser granularity"}`,
			`{"error":"range too large for this granularity","suggestion":"choose a coarser granularity","code":"RANGE_TOO_LARGE"}`},
		{"from=2016-01-01&to=2026-01-08&granularity=daily", 413,
			`{"error":"range too large for this granularity","suggestion":"choose a shorter range (at most 3660 days)"}`,
			`{"error":"range too large for this granularity","suggestion":"choose a shorter range (at most 3660 days)","code":"RANGE_TOO_LARGE"}`},
	} {
		historyCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, c.query)), c.status, c.zone)
		all := c.all
		if all == "" {
			all = c.zone
		}
		historyCheck(t, historyExportGet(t, b, historyExportAllTarget(c.query)), c.status, all)
	}
	historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, "from=2026-01-01&to=2026-04-02")),
		"zone-1-2026-01-01_2026-04-02-raw.csv", historyExportTop)
	for _, query := range []string{"from=2026-06-01", "scope=all&from=2026-06-01", "scope=allZones&scope=allZones"} {
		historyCheck(t, historyExportGet(t, b, "/api/history/export.csv?"+query), 400,
			`{"error":"Unsupported export scope","detail":"use scope=allZones"}`)
	}
	historyCheck(t, historyExportGet(t, b, historyExportZoneTarget(0, "from=2026-06-01")), 404,
		`{"error":"Zone not found or access denied"}`)
}

// Only the all-zones route takes the slot.
func TestHistoryExportBusy(t *testing.T) {
	b := newHistoryExportBackend(t, "0")
	historyExportInFlight.Store(true)
	t.Cleanup(func() { historyExportInFlight.Store(false) })
	all := historyExportAllTarget("from=2026-06-01&granularity=raw")
	w := historyExportGet(t, b, all)
	headers := historyContractHeaders.Clone()
	headers.Set("Retry-After", "30")
	body := `{"error":"export already running","suggestion":"try again when the current export finishes","code":"EXPORT_BUSY"}`
	if w.Code != 429 || w.Body.String() != body || !reflect.DeepEqual(w.Header(), headers) {
		t.Fatalf("busy: %d %s %v", w.Code, w.Body.String(), w.Header())
	}
	historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, "from=2026-06-01")),
		"zone-1-2026-06-01_2026-06-01-raw.csv", historyExportTop)
	historyExportInFlight.Store(false)
	for range 2 {
		historyExportCheck(t, historyExportGet(t, b, all), "all-zones-2026-06-01_2026-06-01-raw.csv", historyExportTop)
	}
}

func historyExportLimitBody(t *testing.T, b *backend, query, text, code string) {
	t.Helper()
	body := `{"error":"` + text + `","suggestion":"choose a shorter range, a coarser granularity, or fewer channels"`
	historyCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, query)), 413, body+"}")
	historyCheck(t, historyExportGet(t, b, historyExportAllTarget(query)), 413, body+`,"code":"`+code+`"}`)
}

// Ten LSN50 Chameleon nodes over ten years reserve more cells than the row
// limit before any sample is read.
func TestHistoryExportRowLimit(t *testing.T) {
	b := newHistoryExportBackend(t, "0", `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10)
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,chameleon_enabled,created_at,updated_at)
SELECT printf('A8404100000001%02X',i),'Node '||i,'DRAGINO_LSN50',1,1,1,'2026-01-01','2026-01-01' FROM n`)
	historyExportLimitBody(t, b, "from=2016-01-01&to=2026-01-07&granularity=daily",
		"export exceeds 200000 rows", "EXPORT_TOO_LARGE")
}

func TestHistoryExportInputLimit(t *testing.T) {
	b := newHistoryExportBackend(t, "0", `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<30000)
INSERT INTO device_data(deveui,recorded_at,swt_1)
SELECT 'A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','2026-06-01 00:00:00','+'||i||' seconds'),10 FROM n`)
	historyExportLimitBody(t, b, "from=2026-06-01&granularity=raw&channels=swt_1",
		"export exceeds the input work or per-read memory budget", "EXPORT_INPUT_TOO_LARGE")
}

// A hundred rows carrying a 100 kB zone name pass 8 MiB.
func TestHistoryExportByteLimit(t *testing.T) {
	b := newHistoryExportBackend(t, "0",
		"UPDATE irrigation_zones SET name=printf('%.*c',100000,'z') WHERE id=1",
		`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<99)
INSERT INTO device_data(deveui,recorded_at,swt_1)
SELECT 'A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','2026-06-01 00:00:00','+'||i||' seconds'),10 FROM n`)
	historyExportLimitBody(t, b, "from=2026-06-01&granularity=raw&channels=swt_1",
		"export exceeds the CSV byte budget", "EXPORT_BYTES_TOO_LARGE")
}

// V8's Math.log10, on values where its text is known.
func TestHistoryExportLog10(t *testing.T) {
	for x, want := range map[float64]float64{
		1: 0, 10: 1, 1000: 3, 2: 0.3010299956639812, 3: 0.47712125471966244,
		0.5: -0.3010299956639812, 7: 0.8450980400142568,
	} {
		if got := historyExportLog10(x); math.Float64bits(got) != math.Float64bits(want) {
			t.Errorf("log10(%v) = %v, want %v", x, got, want)
		}
	}

	// String(Math.log10(kPa) + 1) from Node 20.18.3 and 22.23.1.
	// Check the final pF cell, where a one-bit difference changes the CSV.
	row := historyExportRow{zone: &historyExportZone{}, channel: historyExportChannel{id: "swt_1", unit: "kPa"}}
	for kPa, want := range map[float64]string{
		52:  "2.716003343634799",
		92:  "2.963787827345555",
		94:  "2.9731278535996983",
		113: "3.0530784434834195",
		119: "3.075546961392531",
		121: "3.08278537031645",
		160: "3.204119982655925",
		177: "3.2479732663618064",
	} {
		lines := row.lines("2026-06-01T00:00:00.000Z", jsvalue.Num(kPa))
		if len(lines) != 2 || !strings.HasSuffix(lines[1].text, ",pF,"+want+"\n") {
			t.Errorf("%g kPa: want pF cell %s, got %v", kPa, want, lines)
		}
	}
}

// Scoped access off keeps another user's device in the caller's zone out of
// both zone and all-zones CSV exports; scoped access on includes it, and the
// daily archive stays complete even with scoped access off (#438).
func TestHistoryExportLegacyOwnerDevices(t *testing.T) {
	const foreignEUI = "A840410000000003"
	const seed = `UPDATE irrigation_zones SET timezone='UTC' WHERE id=1;
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000003','Row C','KIWI_SENSOR',2,1,'2026-01-01','2026-01-01');
INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001','2026-06-02T10:00:00.000Z',100),
('A840410000000003','2026-06-02T10:00:00.000Z',1000)`
	line := func(at, eui, label, channel, unit, value string) string {
		return historyExportLineOf(at, historyExportTestSite, `"'=Plot, ""A"""`, label, "soil",
			historyExportKey("soil", eui), channel, "", "", unit, value)
	}
	own := func(at string) string {
		return line(at, historyExportKiwiA, "Row A - Soil tension (S1)", "swt_1", "kPa", "100") +
			line(at, historyExportKiwiA, "Row A - Soil tension (S1) (pF)", "swt_1_pf", "pF", "3.0")
	}
	foreign := func(at string) string {
		return line(at, foreignEUI, "Row C - Soil tension (S1)", "swt_1", "kPa", "1000") +
			line(at, foreignEUI, "Row C - Soil tension (S1) (pF)", "swt_1_pf", "pF", "4.0")
	}
	rawAt := "2026-06-02T10:00:00.000Z"
	dayAt := "2026-06-02T00:00:00.000Z"
	query := "from=2026-06-02&to=2026-06-02&granularity=raw&channels=swt_1"

	for _, tc := range []struct {
		scoped string
		want   string
	}{
		{"0", own(rawAt)},
		{"1", foreign(rawAt) + own(rawAt)},
	} {
		t.Run("scoped="+tc.scoped, func(t *testing.T) {
			b := newHistoryExportBackend(t, tc.scoped, seed)
			unchanged := historyExportReadOnly(t, b)
			t.Run("zone", func(t *testing.T) {
				historyExportCheck(t, historyExportGet(t, b, historyExportZoneTarget(1, query)),
					"zone-1-2026-06-02_2026-06-02-raw.csv", historyExportTop+tc.want)
			})
			t.Run("allZones", func(t *testing.T) {
				historyExportCheck(t, historyExportGet(t, b, historyExportAllTarget(query)),
					"all-zones-2026-06-02_2026-06-02-raw.csv", historyExportTop+tc.want)
			})
			unchanged()
		})
	}

	t.Run("daily_archive_complete_when_scoped_off", func(t *testing.T) {
		b := newHistoryExportBackend(t, "0", seed)
		b.exportDir = filepath.Join(t.TempDir(), "exports")
		result := historyRollupRun(t, b, historyRollupTestNow)
		if result.CsvZonesWritten != 2 || len(result.Errors) != 0 {
			t.Fatalf("summary = %+v", result)
		}
		zone := filepath.Join(b.exportDir, "zone-one")
		for name, want := range map[string]string{
			"raw/2026-06-02.csv":    historyExportTop + foreign(rawAt) + own(rawAt),
			"hourly/2026-06-02.csv": historyExportTop + foreign(rawAt) + own(rawAt),
			"daily.csv":             historyExportTop + foreign(dayAt) + own(dayAt),
		} {
			if got := historyRollupRead(t, filepath.Join(zone, name)); got != want {
				t.Errorf("%s =\n%q\nwant\n%q", name, got, want)
			}
		}
	})
}
