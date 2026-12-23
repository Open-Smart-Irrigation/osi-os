package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The rollup job runs over a copy of the seed database with synthetic rows
// (DML only) and writes only below a test directory. Expected values follow
// osi-history-helper at 86d3e16c by reading; no Node-RED recording backs them.

const (
	historyRollupDevices = `INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone) VALUES(1,'Plot',1,'zone-one','UTC');
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000001','Row A','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01')`
	historyRollupSecond = `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000002','Row B','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01')`
	// One sample on the last completed UTC day, relative to the real clock.
	historyRollupYesterday = `INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001',strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 day','start of day','+10 hours'),100)`
)

var historyRollupTestNow = time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)

func newHistoryRollupBackend(t *testing.T, scoped string, statements ...string) *backend {
	t.Helper()
	t.Setenv("DEVICE_EUI", "0016c001f1000001")
	t.Setenv("GATEWAY_DEVICE_EUI", "")
	t.Setenv("HISTORY_CSV_RAW_RETENTION_DAYS", "")
	return newHistoryWorkspacesBackend(t, scoped, statements...)
}

type historyRollupResult struct {
	Zones, CardsProcessed, BucketsUpserted, CsvZonesWritten, CsvRowsWritten int
	Errors                                                                  []struct {
		ZoneID  int `json:"zoneId"`
		Message string
	}
}

func historyRollupRun(t *testing.T, b *backend, now time.Time) historyRollupResult {
	t.Helper()
	fields, err := b.historyRollupJob(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	body, err := jsvalue.Stringify(jsvalue.Obj(fields...))
	if err != nil {
		t.Fatal(err)
	}
	var result historyRollupResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func historyRollupQuery(t *testing.T, b *backend, query string) []analysisChannelsRow {
	t.Helper()
	rows, err := analysisChannelsRows(t.Context(), b.db, query)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// historyRollupStored is every stored row as one line, sorted.
func historyRollupStored(t *testing.T, b *backend) []string {
	t.Helper()
	sources := map[string]string{
		"root-zone": "pooled",
		historyExportKey("soil", historyExportKiwiA): "A",
		historyExportKey("soil", historyExportKiwiB): "B",
	}
	var lines []string
	for _, row := range historyRollupQuery(t, b, "SELECT * FROM history_channel_rollups") {
		parts := []string{sources[row["logical_source_key"].jsString()]}
		for _, column := range []string{"card_type", "channel_id", "bucket_level", "bucket_start", "bucket_end",
			"min_value", "max_value", "mean_value", "median_value", "latest_value", "sample_count",
			"coverage_pct", "coverage_confidence", "unit"} {
			parts = append(parts, row[column].jsString())
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	slices.Sort(lines)
	return lines
}

func historyRollupRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// historyRollupTree lists every entry below root, links not followed.
func historyRollupTree(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		name, err := filepath.Rel(root, path)
		names = append(names, filepath.ToSlash(name))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// The pooled rows count both sources, each source has its own rows and
// cadence, and a second run updates the same rows.
func TestHistoryRollupUpsertsPooledAndPerSource(t *testing.T) {
	b := newHistoryRollupBackend(t, "0", historyRollupDevices, historyRollupSecond,
		`INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES
('A840410000000001','2026-06-02T10:00:00.000Z',10),
('A840410000000002','2026-06-02 10:00:00',40),
('A840410000000001','2026-06-02T10:30:00.000Z',20),
('A840410000000002','2026-06-02T11:00:00.000Z',50),
('A840410000000001','2026-06-03T00:00:00.000Z',999)`)
	result := historyRollupRun(t, b, historyRollupTestNow)
	// Soil and environment; the environment card has no value to store.
	if result.Zones != 1 || result.CardsProcessed != 2 || result.BucketsUpserted != 11 ||
		result.CsvZonesWritten != 0 || result.CsvRowsWritten != 0 || len(result.Errors) != 0 {
		t.Fatalf("summary = %+v", result)
	}
	const (
		day  = " 2026-06-02T00:00:00.000Z 2026-06-03T00:00:00.000Z "
		week = " 2026-05-28T00:00:00.000Z 2026-06-03T00:00:00.000Z "
		ten  = " 2026-06-02T10:00:00.000Z 2026-06-02T11:00:00.000Z "
		next = " 2026-06-02T11:00:00.000Z 2026-06-02T12:00:00.000Z "
	)
	want := []string{
		"A soil swt_1 daily" + day + "10 20 15 15 20 2 4.167 derived kPa",
		"A soil swt_1 hourly" + ten + "10 20 15 15 20 2 100 derived kPa",
		"A soil swt_1 weekly" + week + "10 20 15 15 20 2 0.694 derived kPa",
		"B soil swt_1 daily" + day + "40 50 45 45 50 2 8.333 derived kPa",
		"B soil swt_1 hourly" + ten + "40 40 40 40 40 1 100 derived kPa",
		"B soil swt_1 hourly" + next + "50 50 50 50 50 1 100 derived kPa",
		"B soil swt_1 weekly" + week + "40 50 45 45 50 2 1.389 derived kPa",
		"pooled soil swt_1 daily" + day + "10 50 30 30 50 4 null unknown kPa",
		"pooled soil swt_1 hourly" + ten + "10 40 23.333333333333332 20 20 3 null unknown kPa",
		"pooled soil swt_1 hourly" + next + "50 50 50 50 50 1 null unknown kPa",
		"pooled soil swt_1 weekly" + week + "10 50 30 30 50 4 null unknown kPa",
	}
	if got := historyRollupStored(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	ids := func() (out []string) {
		for _, row := range historyRollupQuery(t, b, "SELECT id FROM history_channel_rollups ORDER BY id") {
			out = append(out, row["id"].jsString())
		}
		return out
	}
	before := ids()
	if again := historyRollupRun(t, b, historyRollupTestNow); again.BucketsUpserted != 11 {
		t.Fatalf("second summary = %+v", again)
	}
	if got := historyRollupStored(t, b); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(ids(), before) {
		t.Fatalf("second run rows = %v ids = %v", got, ids())
	}
	b.historyExec(t, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000001','2026-06-02T10:45:00.000Z',60)")
	historyRollupRun(t, b, historyRollupTestNow)
	updated := "A soil swt_1 hourly" + ten + "10 60 30 20 60 3 "
	if got := historyRollupStored(t, b); len(got) != len(want) ||
		!slices.ContainsFunc(got, func(line string) bool { return strings.HasPrefix(line, updated) }) ||
		!reflect.DeepEqual(ids(), before) {
		t.Fatalf("updated rows = %s", strings.Join(got, "\n"))
	}
}

// The completed day is the local date that ended at the last midnight, 23 or
// 25 hours long at a clock change.
func TestHistoryRollupLocalDayAcrossDST(t *testing.T) {
	for _, c := range []struct {
		name, day, previous, first, last, today, lastHour, start, end string
		now                                                           time.Time
	}{
		{"spring", "2026-03-29", "2026-03-28T22:30:00.000Z", "2026-03-28T23:00:00.000Z", "2026-03-29T21:30:00.000Z",
			"2026-03-29T22:00:00.000Z", "2026-03-29T21:00:00.000Z", "2026-03-28T23:00:00.000Z", "2026-03-29T22:00:00.000Z",
			time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)},
		{"autumn", "2026-10-25", "2026-10-24T21:30:00.000Z", "2026-10-24T22:00:00.000Z", "2026-10-25T22:30:00.000Z",
			"2026-10-25T23:00:00.000Z", "2026-10-25T22:00:00.000Z", "2026-10-24T22:00:00.000Z", "2026-10-25T23:00:00.000Z",
			time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newHistoryRollupBackend(t, "0", historyRollupDevices,
				"UPDATE irrigation_zones SET timezone='Europe/Zurich' WHERE id=1",
				"INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES"+
					"('A840410000000001','"+c.previous+"',1),('A840410000000001','"+c.first+"',100),"+
					"('A840410000000001','"+c.last+"',10),('A840410000000001','"+c.today+"',999)")
			b.exportDir = t.TempDir()
			if result := historyRollupRun(t, b, c.now); result.CsvZonesWritten != 1 || len(result.Errors) != 0 {
				t.Fatalf("summary = %+v", result)
			}
			instants := func(file string) (out []string) {
				for _, line := range strings.Split(historyRollupRead(t, filepath.Join(b.exportDir, "zone-one", file)), "\n") {
					if cells := strings.Split(line, ","); len(cells) > 6 && cells[6] == "swt_1" {
						out = append(out, cells[0])
					}
				}
				return out
			}
			for file, want := range map[string][]string{
				"raw/" + c.day + ".csv":    {c.first, c.last},
				"hourly/" + c.day + ".csv": {c.first, c.lastHour},
				"daily.csv":                {c.start},
			} {
				if got := instants(file); !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", file, got, want)
				}
			}
			want := " soil swt_1 daily " + c.start + " " + c.end + " 10 100 55 55 10 2 "
			if got := historyRollupStored(t, b); !slices.ContainsFunc(got, func(line string) bool { return strings.Contains(line, want) }) {
				t.Errorf("no daily row %q in\n%s", want, strings.Join(got, "\n"))
			}
		})
	}
}

// Raw and hourly files are replaced, daily.csv keeps its other days, and only
// dated raw and hourly files older than the retention are removed.
func TestHistoryRollupFilesAndRetention(t *testing.T) {
	b := newHistoryRollupBackend(t, "0", historyRollupDevices,
		"INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000001','2026-06-02T10:00:00.000Z',100)")
	b.exportDir = filepath.Join(t.TempDir(), "exports")
	zone := filepath.Join(b.exportDir, "zone-one")
	kept := "2026-05-01T00:00:00.000Z,site,\"old\nplot\",label,soil,key,swt_1,,,kPa,7"
	for name, data := range map[string]string{
		"raw/2026-03-04.csv":    "old",
		"raw/2026-03-05.csv":    "cutoff",
		"raw/notes.txt":         "note",
		"hourly/2020-01-01.csv": "old",
		"daily.csv":             historyExportTop + kept + "\r\n2026-06-02T00:00:00.000Z,stale\n",
	} {
		writeFixture(t, filepath.Join(zone, name), []byte(data))
	}
	line := func(at, label, channel, unit, value string) string {
		return historyExportLineOf(at, historyExportTestSite, "Plot", label, "soil",
			historyExportKey("soil", historyExportKiwiA), channel, "", "", unit, value)
	}
	day := func(at string) string {
		return line(at, "Row A - Soil tension (S1)", "swt_1", "kPa", "100") +
			line(at, "Row A - Soil tension (S1) (pF)", "swt_1_pf", "pF", "3.0")
	}
	files := map[string]string{
		"raw/2026-06-02.csv":    historyExportTop + day("2026-06-02T10:00:00.000Z"),
		"hourly/2026-06-02.csv": historyExportTop + day("2026-06-02T10:00:00.000Z"),
		"daily.csv":             historyExportTop + kept + "\n" + day("2026-06-02T00:00:00.000Z"),
	}
	tree := []string{"zone-one", "zone-one/daily.csv", "zone-one/hourly", "zone-one/hourly/2026-06-02.csv",
		"zone-one/raw", "zone-one/raw/2026-03-05.csv", "zone-one/raw/2026-06-02.csv", "zone-one/raw/notes.txt"}
	for run := range 2 {
		result := historyRollupRun(t, b, historyRollupTestNow)
		if result.CsvZonesWritten != 1 || result.CsvRowsWritten != 6 || len(result.Errors) != 0 {
			t.Fatalf("run %d summary = %+v", run, result)
		}
		for name, want := range files {
			if got := historyRollupRead(t, filepath.Join(zone, name)); got != want {
				t.Errorf("run %d %s =\n%q\nwant\n%q", run, name, got, want)
			}
		}
		if got := historyRollupTree(t, b.exportDir); !reflect.DeepEqual(got, tree) {
			t.Fatalf("run %d tree = %v", run, got)
		}
	}
	t.Setenv("HISTORY_CSV_RAW_RETENTION_DAYS", "1")
	historyRollupRun(t, b, historyRollupTestNow)
	tree = slices.DeleteFunc(tree, func(name string) bool { return name == "zone-one/raw/2026-03-05.csv" })
	if got := historyRollupTree(t, b.exportDir); !reflect.DeepEqual(got, tree) {
		t.Fatalf("one day retention tree = %v", got)
	}

	// A malformed daily file fails the zone and stays as it was.
	broken := historyExportTop + "2026-05-01T00:00:00.000Z,\"open\n"
	writeFixture(t, filepath.Join(zone, "daily.csv"), []byte(broken))
	if result := historyRollupRun(t, b, historyRollupTestNow); result.CsvZonesWritten != 0 || len(result.Errors) != 1 ||
		result.Errors[0].Message != "daily CSV contains an unterminated quoted field" {
		t.Fatalf("malformed daily summary = %+v", result)
	}
	if got := historyRollupRead(t, filepath.Join(zone, "daily.csv")); got != broken {
		t.Errorf("malformed daily.csv = %q", got)
	}
	if got := historyRollupTree(t, b.exportDir); !reflect.DeepEqual(got, tree) {
		t.Fatalf("malformed daily tree = %v", got)
	}
}

// A zone_uuid with a path or a symlink out of the zone's folder fails that
// zone alone; nothing outside is written or removed.
func TestHistoryRollupConfinesExportPaths(t *testing.T) {
	b := newHistoryRollupBackend(t, "0", `INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone) VALUES
(1,'Traversal',1,'../escape','UTC'),(2,'Good',1,'zone-good','UTC'),(3,'Linked',1,'zone-link','UTC'),
(4,'Linked raw',1,'zone-raw','UTC'),(5,'Sibling link',1,'zone-sibling','UTC');
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
('A840410000000001','Row A','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01');
INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000001','2026-06-02T10:00:00.000Z',100)`)
	root := t.TempDir()
	b.exportDir = filepath.Join(root, "exports")
	outside := filepath.Join(root, "outside")
	writeFixture(t, filepath.Join(outside, "2020-01-01.csv"), []byte("outside"))
	for link, target := range map[string]string{"zone-link": "../outside", "zone-sibling": "zone-good", "zone-raw/raw": outside} {
		path := filepath.Join(b.exportDir, link)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	result := historyRollupRun(t, b, historyRollupTestNow)
	var failed []int
	for _, problem := range result.Errors {
		failed = append(failed, problem.ZoneID)
	}
	slices.Sort(failed)
	if !reflect.DeepEqual(failed, []int{1, 3, 4, 5}) || result.CsvZonesWritten != 1 || result.BucketsUpserted != 6 {
		t.Fatalf("summary = %+v", result)
	}
	if got := historyRollupTree(t, outside); !reflect.DeepEqual(got, []string{"2020-01-01.csv"}) {
		t.Errorf("outside = %v", got)
	}
	if _, err := os.Lstat(filepath.Join(root, "escape")); !os.IsNotExist(err) {
		t.Errorf("escape exists: %v", err)
	}
}

// deviceExportGuard is the production guard as an OpenWrt device sees it.
func deviceExportGuard(root string) exportGuard {
	return exportGuard{
		inTest: func() bool { return false },
		getenv: func(key string) string { return map[string]string{"OSI_EDGE_DATA_ROOT": root}[key] },
		stat: func(path string) (os.FileInfo, error) {
			if path != openwrtRelease {
				return nil, fs.ErrNotExist
			}
			return nil, nil
		},
	}
}

func TestRuntimeExportDirGuards(t *testing.T) {
	root := t.TempDir()
	under := filepath.Join(root, "data", "exports")
	for _, c := range []struct {
		name, root, want string
		change           func(*exportGuard)
	}{
		{"device", "", "/data/exports", nil},
		{"test hooks", "", "", func(g *exportGuard) { g.testHooks = true }},
		{"go test", "", "", func(g *exportGuard) { g.inTest = func() bool { return true } }},
		{"off OpenWrt", "", "", func(g *exportGuard) {
			g.stat = func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist }
		}},
		{"device with a root", root, under, nil},
		// The harness: test hooks with its own root keep the files below it.
		{"test hooks with a root", root, under, func(g *exportGuard) { g.testHooks = true }},
		{"relative root", "image", "", nil},
		{"root directory", "/", "", nil},
		{"unclean root directory", "/tmp/..", "", nil},
	} {
		g := deviceExportGuard(c.root)
		if c.change != nil {
			c.change(&g)
		}
		if got := g.dir(); got != c.want {
			t.Errorf("%s: export dir = %q, want %q", c.name, got, c.want)
		}
	}
	// The production setter in this test binary, with and without test hooks.
	t.Setenv("OSI_EDGE_DATA_ROOT", "")
	for _, hooks := range []string{"", "1"} {
		t.Setenv("OSI_EDGE_TEST_HOOKS", hooks)
		if got := runtimeExportDir(); got != "" {
			t.Errorf("test binary, hooks %q: export dir = %q", hooks, got)
		}
	}
}

// The folder the setter selects is the one both entry points write and rotate.
func TestRuntimeExportDirWritesAndRotates(t *testing.T) {
	entries := map[string]func(*testing.T, *backend){
		"timer": func(t *testing.T, b *backend) {
			if err := b.tick(t.Context(), historyRollupCron); err != nil {
				t.Fatal(err)
			}
		},
		"route": func(t *testing.T, b *backend) {
			w := historyRequest(b, http.MethodPost, "/api/history/rollups/run", historySessionToken(t, 1, "farmer"))
			if w.Code != 200 {
				t.Fatalf("response = %d %s", w.Code, w.Body.String())
			}
		},
	}
	setters := map[string]struct {
		set    func(root string) string
		writes bool
	}{
		"device":     {func(root string) string { return deviceExportGuard(root).dir() }, true},
		"runtime":    {func(string) string { return runtimeExportDir() }, true},
		"test hooks": {func(string) string { g := deviceExportGuard(""); g.testHooks = true; return g.dir() }, false},
		"go test":    {func(string) string { g := deviceExportGuard(""); g.inTest = testing.Testing; return g.dir() }, false},
		"off OpenWrt": {func(string) string {
			g := deviceExportGuard("")
			g.stat = func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist }
			return g.dir()
		}, false},
	}
	for name, setter := range setters {
		for entry, run := range entries {
			t.Run(name+"/"+entry, func(t *testing.T) {
				b := newHistoryRollupBackend(t, "0", historyRollupDevices, historyRollupYesterday)
				root := t.TempDir()
				t.Setenv("OSI_EDGE_DATA_ROOT", root)
				zone := filepath.Join(root, "data", "exports", "zone-one")
				old := []string{filepath.Join(zone, "raw", "2020-01-01.csv"), filepath.Join(zone, "hourly", "2020-01-01.csv")}
				for _, path := range old {
					writeFixture(t, path, []byte("old"))
				}
				before := historyRollupTree(t, root)

				want := ""
				if setter.writes {
					want = filepath.Dir(zone)
				}
				// Checked before the run, so a broken guard never writes to this host.
				if b.exportDir = setter.set(root); b.exportDir != want {
					t.Fatalf("export dir = %q, want %q", b.exportDir, want)
				}
				run(t, b)

				if rows := historyRollupQuery(t, b, "SELECT id FROM history_channel_rollups"); len(rows) != 6 {
					t.Fatalf("rollup rows = %d", len(rows))
				}
				if !setter.writes {
					if after := historyRollupTree(t, root); !reflect.DeepEqual(after, before) {
						t.Fatalf("tree = %v, was %v", after, before)
					}
					return
				}
				for _, path := range old {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Errorf("%s was not rotated: %v", path, err)
					}
				}
				for _, pattern := range []string{"raw/*.csv", "hourly/*.csv", "daily.csv"} {
					files, err := filepath.Glob(filepath.Join(zone, pattern))
					if err != nil || len(files) != 1 || !strings.Contains(historyRollupRead(t, files[0]), "swt_1") {
						t.Errorf("%s = %v, %v", pattern, files, err)
					}
				}
			})
		}
	}
}

// Without OSI_EDGE_DATA_ROOT a test run has no export folder.
func TestHistoryRollupExportDirNeedsATestRoot(t *testing.T) {
	t.Setenv("OSI_EDGE_DATA_ROOT", "")
	if got := runtimeExportDir(); got != "" {
		t.Fatalf("export dir without a root = %q", got)
	}
	root := t.TempDir()
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	if got, want := runtimeExportDir(), filepath.Join(root, "data", "exports"); got != want {
		t.Fatalf("export dir = %q, want %q", got, want)
	}
}

// The route and the 02:00 timer run the same job.
func TestHistoryRollupEntrypoints(t *testing.T) {
	b := newHistoryRollupBackend(t, "0", historyRollupDevices, historyRollupYesterday)
	b.exportDir = t.TempDir()
	stored := func() int { return len(historyRollupQuery(t, b, "SELECT id FROM history_channel_rollups")) }

	w := historyRequest(b, http.MethodPost, "/api/history/rollups/run", historySessionToken(t, 1, "farmer"))
	var result historyRollupResult
	if w.Code != 200 || !reflect.DeepEqual(w.Header(), historyContractHeaders) ||
		!strings.HasPrefix(w.Body.String(), `{"success":true,"generatedAt":"`) ||
		json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("response = %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	// One source: three levels under the card's key and three under its own.
	if result.CardsProcessed != 2 || result.BucketsUpserted != 6 || result.CsvZonesWritten != 1 ||
		len(result.Errors) != 0 || stored() != 6 {
		t.Fatalf("summary = %+v, rows = %d", result, stored())
	}

	b.historyExec(t, "DELETE FROM history_channel_rollups")
	// A fresh export directory, so the timer's own CSV write is what is found.
	b.exportDir = t.TempDir()
	if err := b.tick(t.Context(), historyRollupCron); err != nil || stored() != 6 {
		t.Fatalf("timer: %v, rows = %d", err, stored())
	}
	var exported []string
	if err := filepath.WalkDir(b.exportDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			exported = append(exported, path)
		}
		return err
	}); err != nil || len(exported) == 0 {
		t.Fatalf("timer CSV files: %v %v", exported, err)
	}

	i := slices.IndexFunc(nodeRedCrons, func(cron nodeRedCron) bool { return cron.name == historyRollupCron })
	if i < 0 || timers[historyRollupCron] == nil || timers[historyRollupCron].next == nil {
		t.Fatal("the schedule is not registered")
	}
	at := time.Date(2026, 6, 3, 2, 0, 0, 0, time.UTC)
	if got := nodeRedCronNext(nodeRedCrons[i], time.UTC)(at); !got.Equal(at.AddDate(0, 0, 1)) {
		t.Fatalf("next after %v = %v", at, got)
	}
}

// With scoped access only an enabled admin may run the job. Without it any
// enabled account may.
func TestHistoryRollupAdmission(t *testing.T) {
	const target = "/api/history/rollups/run"
	const boss = `INSERT INTO users(id,username,password_hash,created_at,role,user_uuid)
VALUES(5,'boss','synthetic-unused','2026-01-01','admin','uuid-boss')`
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newHistoryRollupBackend(t, scoped, historyRollupDevices, historyRollupYesterday, boss)
			farmer := historySessionToken(t, 1, "farmer")
			type refusal struct {
				token  string
				status int
				body   string
			}
			refusals := []refusal{
				{"", 401, `{"error":"Unauthorized"}`},
				{"Bearer x.y", 401, `{"error":"Invalid token"}`},
			}
			// The shared sign-in gate rejects missing accounts and expiry before the handler.
			for _, payload := range []string{"null", "{}", `{"userId":1,"exp":1}`} {
				checkSignInRefusal(t, historyRequest(b, http.MethodPost, target, historySignedToken(payload)))
			}
			allowed := []string{farmer}
			if scoped == "1" {
				refusals = []refusal{
					{"", 401, `{"message":"Unauthorized"}`},
					{"Bearer x.y", 401, `{"message":"Invalid token"}`},
					{farmer, 403, `{"message":"Forbidden"}`},
				}
				allowed = []string{historySessionToken(t, 5, "boss")}
			}
			for _, c := range refusals {
				historyCheck(t, historyRequest(b, http.MethodPost, target, c.token), c.status, c.body)
			}
			if rows := historyRollupQuery(t, b, "SELECT id FROM history_channel_rollups"); len(rows) != 0 {
				t.Fatalf("a refused request wrote %d rows", len(rows))
			}
			for _, token := range allowed {
				if w := historyRequest(b, http.MethodPost, target, token); w.Code != 200 {
					t.Fatalf("response = %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
