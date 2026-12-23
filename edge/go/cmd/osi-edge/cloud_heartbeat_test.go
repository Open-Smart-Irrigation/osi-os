package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// hbFiles writes image files under OSI_EDGE_DATA_ROOT.
func hbFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := os.Getenv("OSI_EDGE_DATA_ROOT")
	if root == "" {
		root = t.TempDir()
		t.Setenv("OSI_EDGE_DATA_ROOT", root)
	}
	for path, text := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

var hbNow = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func hbSample() map[string]jsvalue.Value {
	h := allNullHealth()
	h["schema_sig"] = jsvalue.Str("0123456789abcdef")
	h["sync_linked"] = jsvalue.Bool(true)
	h["sync_pending"] = jsvalue.Num(2)
	h["sync_oldest_age_s"] = jsvalue.Num(30)
	h["sync_rejected"] = jsvalue.Num(0)
	h["sync_rejected_recent"] = jsvalue.Num(0)
	h["sync_dirty_pending"] = jsvalue.Num(1)
	h["sync_dirty_rejected"] = jsvalue.Num(0)
	h["command_ack_dead_lettered"] = jsvalue.Num(0)
	h["disk_free_pct"] = jsvalue.Num(40)
	h["crash_count"] = jsvalue.Num(0)
	h["crash_looping"] = jsvalue.Bool(false)
	h["health_state"] = jsvalue.Str("healthy")
	h["rtc_present"] = jsvalue.Bool(false)
	return h
}

// Build Heartbeat's payload, field for field and in its order, from fixture
// procfs/sysfs files and a fresh edge_health.
func TestHeartbeatPayloadParity(t *testing.T) {
	hbFiles(t, map[string]string{
		"/sys/class/thermal/thermal_zone0/temp": "52345\n",
		"/proc/meminfo":                         "MemTotal:       1000 kB\nMemFree:  100 kB\nMemAvailable:    250 kB\n",
		"/proc/loadavg":                         "0.125 0.50 1.005 1/100 999\n",
	})
	t.Setenv("DEVICE_EUI", jwrTestGateway)
	t.Setenv("DEVICE_TYPE", "")
	t.Setenv("FIRMWARE_VERSION", "")
	s := &heartbeatState{health: &edgeHealth{at: float64(hbNow.UnixMilli() - 1000), fields: hbSample()}}
	s.health.fields["disk_free_pct"] = jsvalue.Num(math.NaN()) // not finite: null
	b := &backend{}
	topic, payload, err := b.buildHeartbeat(s.heartbeatHealth(hbNow), hbNow)
	if err != nil {
		t.Fatal(err)
	}
	if topic != "devices/"+jwrTestGateway+"/heartbeat" {
		t.Fatal(topic)
	}
	want := `{"deviceEui":"` + jwrTestGateway + `","deviceType":"GATEWAY","firmwareVersion":"1.0.0","timestamp":"2026-01-02T12:00:00.000Z","ip":null,` +
		`"cpu_temp_c":52.3,"mem_percent":75,"load_1":0.13,"load_5":0.5,"load_15":1,"fan_available":false,"fan_value":null,` +
		`"health":{"schema_sig":"0123456789abcdef","sync_linked":true,"sync_pending":2,"sync_oldest_age_s":30,"sync_rejected":0,"sync_rejected_recent":0,` +
		`"sync_dirty_pending":1,"sync_dirty_rejected":0,"disk_free_pct":null,"errors_total":null,"errors_last_at":null,"crash_count":0,"crash_looping":false,` +
		`"health_state":"healthy","rtc_present":false,"clock_source":null,"command_ack_dead_lettered":0}}`
	if string(payload) != want {
		t.Fatalf("payload\n%s\nwant\n%s", payload, want)
	}

	// Unreadable procfs and no DEVICE_EUI: nulls and UNKNOWN, as the flow.
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	t.Setenv("DEVICE_EUI", "")
	topic, payload, _ = b.buildHeartbeat(jsvalue.Obj(), hbNow)
	if topic != "devices/UNKNOWN/heartbeat" || !strings.Contains(string(payload), `"cpu_temp_c":null,"mem_percent":null,"load_1":null,"load_5":null,"load_15":null`) {
		t.Fatal(topic, string(payload))
	}
}

// edge_health older than 180 s is not used; the crash file fills in.
func TestHeartbeatStaleHealth(t *testing.T) {
	hbFiles(t, map[string]string{crashFilePath: `{"count":4,"lastCrashAt":1,"startedAt":` + itoaMS(hbNow.Add(-time.Minute)) + `}`})
	s := &heartbeatState{health: &edgeHealth{at: float64(hbNow.UnixMilli() - heartbeatFreshMS), fields: hbSample()}}
	health := s.heartbeatHealth(hbNow)
	jwrWant(t, health, "null", "schema_sig")
	jwrWant(t, health, "4", "crash_count")
	jwrWant(t, health, "true", "crash_looping")
	jwrWant(t, health, `"crash_looping"`, "health_state")
	if len(health.Fields) != 17 {
		t.Fatal("health fields", len(health.Fields))
	}
	s.health = nil
	hbFiles(t, map[string]string{crashFilePath: "{broken"})
	jwrWant(t, s.heartbeatHealth(hbNow), `"healthy"`, "health_state")
}

func itoaMS(at time.Time) string { return strconv.FormatInt(at.UnixMilli(), 10) }

// A farm database state is laid over the last fresh sample before the
// heartbeat is built: a fault replaces the state, "checking" only healthy.
func TestHeartbeatDatabaseState(t *testing.T) {
	hbFiles(t, nil)
	s := &heartbeatState{gathered: hbSample(), gatheredTime: time.Now()}
	s.overlayDatabaseState("database_damaged", heartbeatErrors{}, hbNow)
	health := s.heartbeatHealth(hbNow)
	jwrWant(t, health, `"database_damaged"`, "health_state")
	jwrWant(t, health, `"0123456789abcdef"`, "schema_sig")
	jwrWant(t, health, "2", "sync_pending")

	for _, c := range []struct{ base, database, want string }{
		{"healthy", "database_checking", "database_checking"},
		{"degraded", "database_checking", "degraded"},
		{"degraded", "database_not_checked", "degraded"},
		{"crash_looping", "database_missing", "database_missing"},
		{"healthy", "", "healthy"},
	} {
		if got := withDatabaseState(jsvalue.Str(c.base), c.database); got.MustString() != c.want {
			t.Errorf("%+v = %s", c, got.MustString())
		}
	}
	if withDatabaseState(jsvalue.Nil(), "database_not_checked").MustString() != "database_not_checked" {
		t.Error("no state")
	}

	// A sample older than 180 s is dropped; recent rejections degrade.
	s = &heartbeatState{gathered: hbSample(), gatheredTime: time.Now().Add(-4 * time.Minute)}
	s.overlayDatabaseState("database_checking", heartbeatErrors{}, hbNow)
	jwrWant(t, s.heartbeatHealth(hbNow), "null", "schema_sig")
	sample := hbSample()
	sample["sync_rejected_recent"] = jsvalue.Num(3)
	s = &heartbeatState{gathered: sample, gatheredTime: time.Now()}
	s.overlayDatabaseState("database_checking", heartbeatErrors{}, hbNow)
	jwrWant(t, s.heartbeatHealth(hbNow), `"degraded"`, "health_state")
	hbFiles(t, map[string]string{payloadStatePath: `{"format":1,"state":"held"}`})
	s.overlayDatabaseState("database_checking", heartbeatErrors{}, hbNow)
	jwrWant(t, s.heartbeatHealth(hbNow), `"held"`, "health_state")
	s.overlayDatabaseState("", heartbeatErrors{}, hbNow) // no database state: nothing laid over
	jwrWant(t, s.heartbeatHealth(hbNow), `"held"`, "health_state")

	// A timed-out gather (all null) is no sample; the state still overlays.
	s = &heartbeatState{}
	s.store(allNullHealth(), "database_damaged", heartbeatErrors{}, hbNow, hbNow)
	if s.gathered != nil {
		t.Fatal("an all-null gather became a sample")
	}
	jwrWant(t, s.heartbeatHealth(hbNow), `"database_damaged"`, "health_state")
}

// The image-file figures of gatherWork without a database.
func TestHeartbeatGatherFiles(t *testing.T) {
	hbFiles(t, map[string]string{
		crashFilePath:                    `{"count":1,"lastCrashAt":1,"startedAt":1}`,
		rtcSysfsPath + "/since_epoch":    "1767355200\n",
		rtcSysfsPath + "/hctosys":        "1\n",
		edgeHealthDiskPath + "/.present": "",
	})
	h := gatherEdgeHealth(t.Context(), nil, hbNow, jsvalue.Nil())
	for key, want := range map[string]string{"crash_count": "1", "crash_looping": "false", "rtc_present": "true", "clock_source": `"rtc"`, "health_state": `"healthy"`, "schema_sig": "null", "sync_linked": "null"} {
		if got := jwrJSON(t, h[key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}
	if pct := h["disk_free_pct"]; pct.Kind != jsvalue.Number || pct.Num < 0 || pct.Num > 100 {
		t.Error("disk_free_pct", jwrJSON(t, pct))
	}
	hbFiles(t, map[string]string{rtcSysfsPath + "/since_epoch": "1000\n", payloadStatePath: `{"format":1,"state":"unverified"}`})
	h = gatherEdgeHealth(t.Context(), nil, hbNow, jsvalue.Nil())
	if jwrJSON(t, h["clock_source"]) != "null" || jwrJSON(t, h["rtc_present"]) != "true" || h["health_state"].MustString() != "unverified" {
		t.Error("implausible RTC or payload state", jwrJSON(t, h["clock_source"]), h["health_state"].MustString())
	}
	if err := os.Remove(filepath.Join(os.Getenv("OSI_EDGE_DATA_ROOT"), rtcSysfsPath, "since_epoch")); err != nil {
		t.Fatal(err)
	}
	if present, _ := rtcHealth(); jwrJSON(t, present) != "false" {
		t.Error("an RTC directory without since_epoch is absent")
	}
}

// The structural signature hashes the projection osi-health-helper builds.
func TestStructuralSignatureProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "schema.db")
	db, err := sql.Open(nodeTextDriver, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x', "c""q" REAL)`,
		`CREATE INDEX ib ON t(b) WHERE b<>''`,
		`CREATE UNIQUE INDEX ia ON t(b, "c""q")`,
		`CREATE TRIGGER tg AFTER INSERT ON t BEGIN SELECT 1; END`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := structuralSignature(t.Context(), farmReadSnapshot{tx: tx})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"version":1,"tables":[{"name":"t","columns":[` +
		`{"name":"a","type":"INTEGER","notnull":0,"dflt_value":null,"pk":1},` +
		`{"name":"b","type":"TEXT","notnull":1,"dflt_value":"'x'","pk":0},` +
		`{"name":"c\"q","type":"REAL","notnull":0,"dflt_value":null,"pk":0}],` +
		`"indexes":[{"name":"ia","unique":1,"partial":0,"columns":[{"seqno":0,"name":"b"},{"seqno":1,"name":"c\"q"}]},` +
		`{"name":"ib","unique":0,"partial":1,"columns":[{"seqno":0,"name":"b"}]}]}],"triggers":[{"name":"tg"}]}`
	sum := sha256.Sum256([]byte(input))
	if want := hex.EncodeToString(sum[:])[:16]; got != want {
		t.Fatalf("signature %s, want %s of\n%s", got, want, input)
	}
}

// A linked gateway: the first heartbeat carries the cached database fault,
// the second the gathered figures of the tick before.
func TestHeartbeatTick(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a b")
	var published []string
	h.b.cloudJobs = &cloudJobs{transport: cfTransport(cycleUnexpected), clock: func() time.Time { return h.now },
		publish: func(topic string, payload []byte) error { published = append(published, string(payload)); return nil }}
	h.b.db.startup = &startupHealth{result: startupResult{status: "damaged", detail: "synthetic", finished: true, attempts: 1}, cancel: func() {}, done: make(chan struct{})}
	if err := h.tick("cloud-heartbeat"); err != nil {
		t.Fatal(err)
	}
	if err := h.tick("cloud-heartbeat"); err != nil {
		t.Fatal(err)
	}
	if len(published) != 2 {
		t.Fatal("published", published)
	}
	first, _ := jsvalue.Parse([]byte(published[0]))
	second, _ := jsvalue.Parse([]byte(published[1]))
	jwrWant(t, first, `"database_damaged"`, "health", "health_state")
	jwrWant(t, first, "null", "health", "schema_sig")
	jwrWant(t, second, `"database_damaged"`, "health", "health_state")
	jwrWant(t, second, "true", "health", "sync_linked")
	jwrWant(t, second, "2", "health", "sync_pending")
	if sig := second.Get("health").Get("schema_sig"); sig.Kind != jsvalue.String || len(sig.MustString()) != 16 {
		t.Fatal("schema_sig", jwrJSON(t, sig))
	}

	// An account-link journal on disk: still linked in the database, the
	// heartbeat is built and not sent; removing the journal sends again.
	journal := imagePath(accountJournalPath)
	if err := os.MkdirAll(filepath.Dir(journal), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.tick("cloud-heartbeat"); err != nil {
		t.Fatal(err)
	}
	if len(published) != 2 {
		t.Fatal("published with an account-link journal on disk", len(published))
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	if err := h.tick("cloud-heartbeat"); err != nil {
		t.Fatal(err)
	}
	if len(published) != 3 {
		t.Fatal("no heartbeat after the journal was removed", len(published))
	}

	// Unlinked: built and gathered, never sent.
	t.Setenv("DEVICE_MQTT_PASSWORD", "")
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'")
	if err := h.tick("cloud-heartbeat"); err != nil {
		t.Fatal(err)
	}
	if len(published) != 3 {
		t.Fatal("an unlinked gateway published a heartbeat")
	}
}
