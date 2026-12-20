package main

// The 60 s cloud heartbeat: inject 310dfe7cfe34a448 ("Every 60s", once after
// 5 s), wired to "Gather Edge Health" (osi-health-helper refreshGlobal) and
// "Build Heartbeat", then the account cloud guard and the QoS 1 "Heartbeat →
// Cloud" output. Node-RED runs the gather's synchronous part (the farm
// database state laid over the last sample) before Build Heartbeat, and the
// gather itself afterwards, so a heartbeat carries the gather of the tick
// before. cloudHeartbeatTick keeps that order.
//
// Differences from the flow:
//   - errors_total and errors_last_at come from b.errorCounts, read once
//     per tick as refreshGlobal reads global error_counts. Node fills it
//     from the tab-wide catch nodes record-error-catch-*; Go has no such
//     catch-all and counts only the errors its timer runner and ingest
//     worker already receive (error_counts.go).
//   - disk_free_pct comes from statfs only; Node falls back to df.
//   - A committed account change retires the MQTT client until restart.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

const (
	heartbeatFreshMS     = 180000 // Build Heartbeat's STALE_MS and GATHERED_FRESH_MS
	heartbeatGather      = 4 * time.Second
	crashFilePath        = "/data/node-red-crash-count"
	crashWindowMS        = 300 * 1000
	crashLoopThreshold   = 3
	rtcSysfsPath         = "/sys/class/rtc/rtc0"
	rtcEpochFloor        = 1704067200 // 2024-01-01T00:00:00Z
	payloadStatePath     = "/srv/node-red/payload-state.json"
	maxSafeInteger       = 9007199254740991
	edgeHealthDiskPath   = "/data"
	heartbeatTemperature = "/sys/class/thermal/thermal_zone0/temp"
)

// edgeHealthKeys is allNullHealth's key order.
var edgeHealthKeys = []string{"schema_sig", "sync_linked", "sync_pending", "sync_oldest_age_s", "sync_rejected",
	"sync_rejected_recent", "sync_dirty_pending", "sync_dirty_rejected", "command_ack_dead_lettered", "disk_free_pct",
	"crash_count", "crash_looping", "health_state", "rtc_present", "clock_source"}

// heartbeatHealthKeys is the order of Build Heartbeat's health object.
var heartbeatHealthKeys = []string{"schema_sig", "sync_linked", "sync_pending", "sync_oldest_age_s", "sync_rejected",
	"sync_rejected_recent", "sync_dirty_pending", "sync_dirty_rejected", "disk_free_pct", "errors_total",
	"errors_last_at", "crash_count", "crash_looping", "health_state", "rtc_present", "clock_source",
	"command_ack_dead_lettered"}

// edgeHealth is global edge_health: field values by key, and at (ms).
type edgeHealth struct {
	at     float64
	fields map[string]jsvalue.Value
}

func allNullHealth() map[string]jsvalue.Value {
	h := make(map[string]jsvalue.Value, len(edgeHealthKeys)+2)
	for _, key := range edgeHealthKeys {
		h[key] = jsvalue.Nil()
	}
	return h
}

// heartbeatState is the process memory of the heartbeat: edge_health and the
// last real gather with its monotonic time.
type heartbeatState struct {
	mu           sync.Mutex
	health       *edgeHealth
	gathered     map[string]jsvalue.Value
	gatheredTime time.Time
}

// crashState is readCrashState on /data/node-red-crash-count. It only reads.
func crashState(now time.Time) (count float64, looping bool) {
	count, _, started := readCrashFile(imagePath(crashFilePath))
	stable := 0.0
	if !math.IsNaN(started) {
		stable = float64(now.UnixMilli()) - started
	}
	return count, count >= crashLoopThreshold && stable >= 0 && stable < crashWindowMS
}

// readCrashFile is osi-health-helper's readCrashFile: a missing, unreadable
// or corrupt file is no crash history. Each field is Number(parsed &&
// parsed.key). If any of the three conversions throws (a JSON object whose
// own toString or valueOf is not callable), the helper's catch returns no
// history at all: count 0 and both times NaN, as here. Otherwise a count that
// is not a finite number of at least 0 is 0, and lastCrashAt and startedAt
// are NaN where the helper has null.
func readCrashFile(file string) (count, lastCrashAt, startedAt float64) {
	var parsed jsvalue.Value
	if data, err := os.ReadFile(file); err == nil {
		if v, err := jsvalue.Parse([]byte(jsvalue.DecodeUTF8(string(data)))); err == nil {
			parsed = v
		}
	}
	field := func(key string) (float64, error) {
		if !parsed.Truthy() {
			return parsed.CoerceNumber() // Number(parsed && parsed.key)
		}
		return parsed.Get(key).CoerceNumber()
	}
	var errs [3]error
	count, errs[0] = field("count")
	lastCrashAt, errs[1] = field("lastCrashAt")
	startedAt, errs[2] = field("startedAt")
	if errs[0] != nil || errs[1] != nil || errs[2] != nil {
		return 0, math.NaN(), math.NaN()
	}
	finite := func(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }
	if !finite(count) || count < 0 {
		count = 0
	}
	if !finite(lastCrashAt) {
		lastCrashAt = math.NaN()
	}
	if !finite(startedAt) {
		startedAt = math.NaN()
	}
	return count, lastCrashAt, startedAt
}

// jsNumber is Number(v) on parsed JSON, where no conversion can throw.
func jsNumber(v jsvalue.Value) float64 {
	n, err := v.CoerceNumber()
	if err != nil {
		return math.NaN()
	}
	return n
}

func crashFields(h map[string]jsvalue.Value, now time.Time) {
	count, looping := crashState(now)
	h["crash_count"], h["crash_looping"] = jsvalue.Num(count), jsvalue.Bool(looping)
}

// readPayloadState is "unverified" or "held" from the deploy's payload state
// file (format 1), else "".
func readPayloadState() string {
	data, err := os.ReadFile(imagePath(payloadStatePath))
	if err != nil {
		return ""
	}
	v, err := jsvalue.Parse([]byte(jsvalue.DecodeUTF8(string(data))))
	if err != nil || v.Kind != jsvalue.Object {
		return ""
	}
	format, state := v.Get("format"), v.Get("state")
	if format.Kind != jsvalue.Number || format.Num != 1 || state.Kind != jsvalue.String {
		return ""
	}
	if s := state.MustString(); s == "unverified" || s == "held" {
		return s
	}
	return ""
}

// rtcHealth without a hwclock runner, as the image calls it.
func rtcHealth() (present, source jsvalue.Value) {
	root := imagePath(rtcSysfsPath)
	if _, err := os.Stat(root); err != nil {
		return jsvalue.Bool(false), jsvalue.Nil()
	}
	raw, err := os.ReadFile(filepath.Join(root, "since_epoch"))
	if errors.Is(err, fs.ErrNotExist) {
		return jsvalue.Bool(false), jsvalue.Nil()
	}
	if err != nil {
		return jsvalue.Nil(), jsvalue.Nil()
	}
	epoch := jsNumber(jsvalue.Str(jsvalue.Trim(jsvalue.DecodeUTF8(string(raw)))))
	if epoch > rtcEpochFloor {
		if hctosys, err := os.ReadFile(filepath.Join(root, "hctosys")); err == nil && jsvalue.Trim(jsvalue.DecodeUTF8(string(hctosys))) == "1" {
			return jsvalue.Bool(true), jsvalue.Str("rtc")
		}
	}
	return jsvalue.Bool(true), jsvalue.Nil()
}

// diskFreePct is roundedFreePct over statfs(2).
func diskFreePct() (jsvalue.Value, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(imagePath(edgeHealthDiskPath), &st) != nil || st.Blocks == 0 {
		return jsvalue.Value{}, false
	}
	pct := jsnum.Round(float64(st.Bavail) / float64(st.Blocks) * 100)
	return jsvalue.Num(math.Max(0, math.Min(100, pct))), true
}

func compareUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

func quoteIdentifier(name string) string {
	out := []byte{'"'}
	for i := 0; i < len(name); i++ {
		if name[i] == '"' {
			out = append(out, '"')
		}
		out = append(out, name[i])
	}
	return string(append(out, '"'))
}

func healthNullable(s sql.NullString) jsvalue.Value {
	if !s.Valid {
		return jsvalue.Nil()
	}
	return jsvalue.Str(s.String)
}

// structuralSignature is the first 16 hex digits of the SHA-256 of the
// projected schema: tables with their columns and indexes, then triggers.
func structuralSignature(ctx context.Context, db farmReadQueries) (string, error) {
	p := jsvalue.Property
	names := func(query string) ([]string, error) {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			out = append(out, name)
		}
		return out, rows.Err()
	}
	tableNames, err := names("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return "", err
	}
	tables := make([]jsvalue.Value, 0, len(tableNames))
	for _, table := range tableNames {
		var columns []jsvalue.Value
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+quoteIdentifier(table)+")")
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var cid, notnull, pk int64
			var name, kind string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &kind, &notnull, &dflt, &pk); err != nil {
				rows.Close()
				return "", err
			}
			columns = append(columns, jsvalue.Obj(p("name", jsvalue.Str(name)), p("type", jsvalue.Str(kind)),
				p("notnull", jsvalue.Num(float64(notnull))), p("dflt_value", healthNullable(dflt)), p("pk", jsvalue.Num(float64(pk)))))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return "", err
		}
		type index struct {
			name            string
			unique, partial int64
		}
		var list []index
		rows, err = db.QueryContext(ctx, "PRAGMA index_list("+quoteIdentifier(table)+")")
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var seq int64
			var x index
			var origin string
			if err := rows.Scan(&seq, &x.name, &x.unique, &origin, &x.partial); err != nil {
				rows.Close()
				return "", err
			}
			list = append(list, x)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return "", err
		}
		slices.SortStableFunc(list, func(a, b index) int { return compareUTF16(a.name, b.name) })
		indexes := make([]jsvalue.Value, 0, len(list))
		for _, x := range list {
			var cols []jsvalue.Value
			rows, err := db.QueryContext(ctx, "PRAGMA index_info("+quoteIdentifier(x.name)+")")
			if err != nil {
				return "", err
			}
			for rows.Next() {
				var seqno, cid int64
				var name sql.NullString
				if err := rows.Scan(&seqno, &cid, &name); err != nil {
					rows.Close()
					return "", err
				}
				cols = append(cols, jsvalue.Obj(p("seqno", jsvalue.Num(float64(seqno))), p("name", healthNullable(name))))
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return "", err
			}
			indexes = append(indexes, jsvalue.Obj(p("name", jsvalue.Str(x.name)), p("unique", jsvalue.Num(float64(x.unique))),
				p("partial", jsvalue.Num(float64(x.partial))), p("columns", jsvalue.Arr(cols...))))
		}
		tables = append(tables, jsvalue.Obj(p("name", jsvalue.Str(table)), p("columns", jsvalue.Arr(columns...)), p("indexes", jsvalue.Arr(indexes...))))
	}
	triggerNames, err := names("SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name")
	if err != nil {
		return "", err
	}
	triggers := make([]jsvalue.Value, 0, len(triggerNames))
	for _, name := range triggerNames {
		triggers = append(triggers, jsvalue.Obj(p("name", jsvalue.Str(name))))
	}
	input, err := jsvalue.Stringify(jsvalue.Obj(p("version", jsvalue.Num(1)), p("tables", jsvalue.Arr(tables...)), p("triggers", jsvalue.Arr(triggers...))))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])[:16], nil
}

// sqlTruthy is !!value for a column read without a declared type.
func sqlTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case int64:
		return x != 0
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	case []byte:
		return len(x) != 0
	case bool:
		return x
	}
	return true
}

// gatherEdgeHealth is gatherWork: each figure independently, null when its
// read fails. errorsTotal is the errorCount option: a positive count is
// degraded.
func gatherEdgeHealth(ctx context.Context, db farmReadQueries, now time.Time, errorsTotal jsvalue.Value) map[string]jsvalue.Value {
	h := allNullHealth()
	if db != nil {
		gatherDatabaseHealth(ctx, db, h)
	}
	if pct, ok := diskFreePct(); ok {
		h["disk_free_pct"] = pct
	}
	crashFields(h, now)
	h["rtc_present"], h["clock_source"] = rtcHealth()
	state := "healthy"
	if h["crash_looping"].Bool {
		state = "crash_looping"
	} else if recent := h["sync_rejected_recent"]; positiveCount(errorsTotal) || recent.Kind == jsvalue.Number && recent.Num > 0 {
		state = "degraded"
	}
	if payload := readPayloadState(); payload != "" && !h["crash_looping"].Bool {
		state = payload
	}
	h["health_state"] = jsvalue.Str(state)
	return h
}

func gatherDatabaseHealth(ctx context.Context, db farmReadQueries, h map[string]jsvalue.Value) {
	if sig, err := structuralSignature(ctx, db); err == nil {
		h["schema_sig"] = jsvalue.Str(sig)
	}
	var linked any
	switch err := db.QueryRowContext(ctx, "SELECT linked FROM sync_link_state WHERE peer_node='cloud'").Scan(&linked); {
	case err == nil:
		h["sync_linked"] = jsvalue.Bool(sqlTruthy(linked))
	case errors.Is(err, sql.ErrNoRows):
		h["sync_linked"] = jsvalue.Bool(false)
	}
	for _, c := range []struct{ key, query string }{
		{"sync_pending", "SELECT COUNT(*) c FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL"},
		{"sync_rejected", "SELECT COUNT(*) c FROM sync_outbox WHERE rejected_at IS NOT NULL"},
		{"sync_rejected_recent", "SELECT COUNT(*) c FROM sync_outbox WHERE rejected_at IS NOT NULL AND rejected_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-24 hours')"},
		{"sync_dirty_pending", "SELECT COUNT(*) c FROM sync_history_dirty_keys WHERE status='pending'"},
		{"sync_dirty_rejected", "SELECT COUNT(*) c FROM sync_history_dirty_keys WHERE status='rejected'"},
		{"command_ack_dead_lettered", "SELECT COUNT(*) c FROM command_ack_outbox WHERE delivered_at IS NOT NULL AND last_error LIKE 'dead_letter:%'"},
	} {
		var n int64
		if db.QueryRowContext(ctx, c.query).Scan(&n) == nil {
			h[c.key] = jsvalue.Num(float64(n))
		}
	}
	var pending int64
	var oldest sql.NullInt64
	if db.QueryRowContext(ctx, "SELECT COUNT(*) c, CAST((julianday('now') - julianday(MIN(occurred_at))) * 86400 AS INTEGER) s "+
		"FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL").Scan(&pending, &oldest) == nil {
		switch {
		case pending > 0 && !oldest.Valid:
			h["sync_oldest_age_s"] = jsvalue.Num(maxSafeInteger)
		default:
			h["sync_oldest_age_s"] = jsvalue.Num(math.Max(0, float64(oldest.Int64)))
		}
	}
}

// withDatabaseState: a database fault replaces the gathered state; the weak
// states (checking, not checked) replace only healthy or none.
func withDatabaseState(gathered jsvalue.Value, database string) jsvalue.Value {
	if database == "" {
		return gathered
	}
	if database != "database_checking" && database != "database_not_checked" {
		return jsvalue.Str(database)
	}
	if gathered.Kind == jsvalue.Null || gathered.Kind == jsvalue.Undefined || gathered.Kind == jsvalue.String && gathered.MustString() == "healthy" {
		return jsvalue.Str(database)
	}
	return gathered
}

// baseState is the gathered state of a tick whose own gather has not
// finished: crash loop, then the payload state, then degraded, then healthy.
func baseState(crashLooping bool, errorsTotal jsvalue.Value, sample map[string]jsvalue.Value) jsvalue.Value {
	if crashLooping {
		return jsvalue.Str("crash_looping")
	}
	if payload := readPayloadState(); payload != "" {
		return jsvalue.Str(payload)
	}
	if recent := sample["sync_rejected_recent"]; positiveCount(errorsTotal) || recent.Kind == jsvalue.Number && recent.Num > 0 {
		return jsvalue.Str("degraded")
	}
	return jsvalue.Str("healthy")
}

// overlayDatabaseState is refreshGlobal's synchronous part: with a farm
// database state, edge_health becomes the last fresh sample, the crash state
// and that database state.
func (s *heartbeatState) overlayDatabaseState(database string, errs heartbeatErrors, now time.Time) {
	if database == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := allNullHealth()
	var sample map[string]jsvalue.Value
	if s.gathered != nil && time.Since(s.gatheredTime) < heartbeatFreshMS*time.Millisecond {
		sample = s.gathered
		for k, v := range sample {
			h[k] = v
		}
	}
	h["errors_total"], h["errors_last_at"] = errs.fields()
	crashFields(h, now)
	h["health_state"] = withDatabaseState(baseState(h["crash_looping"].Bool, errs.total, sample), database)
	s.health = &edgeHealth{at: float64(now.UnixMilli()), fields: h}
}

// store is refreshGlobal after its gather: a gather that timed out (all
// null) is not a sample, and the database state is laid over the result.
func (s *heartbeatState) store(h map[string]jsvalue.Value, database string, errs heartbeatErrors, at, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h["crash_count"].Kind != jsvalue.Null || h["schema_sig"].Kind != jsvalue.Null {
		s.gathered, s.gatheredTime = maps.Clone(h), time.Now()
	}
	if database != "" {
		if h["crash_count"].Kind == jsvalue.Null {
			crashFields(h, now)
		}
		state := h["health_state"]
		if !state.Truthy() {
			state = baseState(h["crash_looping"].Bool, errs.total, h)
		}
		h["health_state"] = withDatabaseState(state, database)
	}
	h["errors_total"], h["errors_last_at"] = errs.fields()
	s.health = &edgeHealth{at: float64(at.UnixMilli()), fields: h}
}

// snapshot is edge_health exactly as stored, for a reader such as the
// support snapshot: its sample time in epoch milliseconds and a copy of its
// fields, neither aged, filled nor reset. ok is false before the first store.
func (s *heartbeatState) snapshot() (at float64, fields map[string]jsvalue.Value, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.health == nil {
		return 0, nil, false
	}
	return s.health.at, maps.Clone(s.health.fields), true
}

// heartbeatHealth is Build Heartbeat's health object: edge_health while it
// is fresh, else all null; a null crash count is read from the crash file.
func (s *heartbeatState) heartbeatHealth(now time.Time) jsvalue.Value {
	s.mu.Lock()
	var h map[string]jsvalue.Value
	if s.health != nil && float64(now.UnixMilli())-s.health.at < heartbeatFreshMS {
		h = maps.Clone(s.health.fields)
	}
	s.mu.Unlock()
	health := make(map[string]jsvalue.Value, len(heartbeatHealthKeys))
	for _, key := range heartbeatHealthKeys {
		v := h[key]
		switch {
		case v.Kind == jsvalue.String || v.Kind == jsvalue.Boolean:
		case v.Kind == jsvalue.Number && !math.IsNaN(v.Num) && !math.IsInf(v.Num, 0):
		default:
			v = jsvalue.Nil()
		}
		health[key] = v
	}
	if health["crash_count"].Kind == jsvalue.Null {
		count, looping := crashState(now)
		health["crash_count"], health["crash_looping"] = jsvalue.Num(count), jsvalue.Bool(looping)
		health["health_state"] = jsvalue.Str("healthy")
		if looping {
			health["health_state"] = jsvalue.Str("crash_looping")
		}
	}
	fields := make([]jsvalue.Field, 0, len(heartbeatHealthKeys))
	for _, key := range heartbeatHealthKeys {
		fields = append(fields, jsvalue.Property(key, health[key]))
	}
	return jsvalue.Obj(fields...)
}

// buildHeartbeat is Build Heartbeat: the topic and the JSON payload.
func (b *backend) buildHeartbeat(health jsvalue.Value, now time.Time) (string, []byte, error) {
	eui := cmp.Or(os.Getenv("DEVICE_EUI"), "UNKNOWN")
	cpu, memory := jsvalue.Nil(), jsvalue.Nil()
	load := [3]jsvalue.Value{jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()}
	if text, err := statsRead(heartbeatTemperature); err == nil {
		cpu = jsvalue.Num(jsnum.Round(statsParseInt(text)/100) / 10)
	}
	if total, free, err := statsMemory(); err == nil {
		memory = jsvalue.Num(jsnum.Round((total - free) / total * 100))
	} else {
		log.Printf("Heartbeat memory: %v", err)
	}
	if la, err := statsLoad(); err == nil {
		for i := range load {
			load[i] = jsvalue.Num(jsnum.Round(la[i]*100) / 100)
		}
	} else {
		log.Printf("Heartbeat load: %v", err)
	}
	fanAvailable, fanValue := false, jsvalue.Nil()
	if available, reading := b.fan.stats(); available && reading.value.Kind != jsvalue.Null && reading.value.Kind != jsvalue.Undefined {
		fanAvailable, fanValue = true, reading.value
	}
	p := jsvalue.Property
	payload, err := jsvalue.Stringify(jsvalue.Obj(
		p("deviceEui", jsvalue.Str(eui)),
		p("deviceType", jsvalue.Str(cmp.Or(os.Getenv("DEVICE_TYPE"), "GATEWAY"))),
		p("firmwareVersion", jsvalue.Str(cmp.Or(os.Getenv("FIRMWARE_VERSION"), "0.9.0"))),
		p("timestamp", jsvalue.Str(jsdate.ISOString(now))),
		p("ip", jsvalue.Nil()),
		p("cpu_temp_c", cpu),
		p("mem_percent", memory),
		p("load_1", load[0]),
		p("load_5", load[1]),
		p("load_15", load[2]),
		p("fan_available", jsvalue.Bool(fanAvailable)),
		p("fan_value", fanValue),
		p("health", health)))
	return "devices/" + eui + "/heartbeat", payload, err
}

// cloudHeartbeatTick: database overlay, heartbeat, gated publish, then the gather
// the next heartbeat reads.
func (b *backend) cloudHeartbeatTick(ctx context.Context) error {
	j := b.cloudJobs
	if j == nil || b.db == nil {
		return nil
	}
	now := j.clock()
	var database string
	if state := b.statsDatabase().Get("health_state"); state.Kind == jsvalue.String {
		database = state.MustString()
	}
	errs := b.errorCounts.heartbeat()
	j.heartbeat.overlayDatabaseState(database, errs, now)
	topic, payload, err := b.buildHeartbeat(j.heartbeat.heartbeatHealth(now), now)
	if err != nil {
		return err
	}
	// A nil client publishes nothing. Written as a call, so the dispatch
	// scan sees this cloud publish.
	publish := func(topic string, payload []byte) error { return b.cloud.Publish(topic, payload) }
	if j.publish != nil {
		publish = j.publish
	}
	if b.cloudLinked() {
		if err := publish(topic, payload); err != nil {
			log.Printf("heartbeat publish: %v", err)
		}
	}
	gatherCtx, cancel := context.WithTimeout(ctx, heartbeatGather)
	defer cancel()
	var h map[string]jsvalue.Value
	if err := b.db.withReadSnapshot(gatherCtx, func(db farmReadQueries) error {
		h = gatherEdgeHealth(gatherCtx, db, now, errs.total)
		return nil
	}); err != nil && h == nil {
		// Each database figure fails on its own in Node; the files still count.
		h = gatherEdgeHealth(gatherCtx, nil, now, errs.total)
	}
	if gatherCtx.Err() != nil {
		h = allNullHealth() // a gather past its bound answers all null
	}
	j.heartbeat.store(h, database, errs, now, j.clock())
	return nil
}
