package farmboot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The boot data statements against disposable copies of the pinned candidate
// seed. The reference for the SQL is extracted here from the pinned generated
// boot node, never from the Go list, and run on a separate copy. A match proves
// pinned-SQL and native parity on synthetic data; it is not a Node-RED oracle
// proof. Fixtures keep every constraint and trigger the seed has: rows are
// inserted while the farm is unlinked (the AFTER INSERT triggers fill their
// defaults) and then updated to the shape a predicate needs.

const (
	bootJSONPath = "../../../boot/sync-init-fn.generated.json"
	bootJSONSHA  = "e7b6d24d6e0c114467967da8196b0161722fb00fa9eb60af611429735be20031"
	bootFuncSHA  = "fc95ee3765f262acda8d06cfd2d20a8f35094bf65567e425ca631665fb41453e"
	dmlGateway   = "0016C001F1000001"
	dmlPeer      = "00AA00BB00CC00DD"
)

var dmlSourceLines = []int{76, 77, 78, 79, 89, 90, 91, 92, 93, 118, 119, 120, 121, 122, 123, 124, 125, 130, 131, 150}

type sourceUpdate struct {
	line int
	sql  string // the gateway splice is replaced by "?"
}

// dmlSource reads the pinned generated boot node and returns its UPDATE
// statements with their line numbers in the decoded body, the lines of the
// INSERT statements, and how many statements of each kind the array holds.
func dmlSource(t *testing.T) (updates []sourceUpdate, inserts []int, kinds map[string]int) {
	t.Helper()
	raw := readPinned(t, bootJSONPath, bootJSONSHA)
	var doc struct {
		Func   string `json:"func"`
		Sha256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(doc.Func))
	if hex.EncodeToString(sum[:]) != bootFuncSHA || doc.Sha256 != bootFuncSHA {
		t.Fatal("the pinned boot node body is not the recorded one")
	}
	lines := strings.Split(doc.Func, "\n")
	start, end := -1, -1
	for i, line := range lines {
		if start < 0 && line == "const stmts = [" {
			start = i
		} else if start >= 0 && line == "];" {
			end = i
			break
		}
	}
	if start < 0 || end < 0 {
		t.Fatal("the statement array was not found in the pinned boot node")
	}
	kinds = map[string]int{}
	for i := start + 1; i < end; i++ {
		text := strings.TrimSuffix(strings.TrimSpace(lines[i]), ",")
		parts := strings.Split(text, " + gatewaySql + ")
		if len(parts) > 2 {
			t.Fatalf("line %d splices the gateway more than once", i+1)
		}
		decoded := make([]string, len(parts))
		for j, part := range parts {
			if err := json.Unmarshal([]byte(part), &decoded[j]); err != nil {
				t.Fatalf("line %d is not a string literal: %v", i+1, err)
			}
		}
		statement := strings.Join(decoded, "?")
		kind := strings.Fields(statement)[0]
		kinds[kind]++
		switch kind {
		case "UPDATE":
			updates = append(updates, sourceUpdate{line: i + 1, sql: statement})
		case "INSERT":
			inserts = append(inserts, i+1)
		}
	}
	return updates, inserts, kinds
}

// ---- database access ----

func dmlOpen(t *testing.T, path, mode string, pragmas ...string) *sql.DB {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {mode}, "_pragma": pragmas}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// dmlRuntime opens a database the way the runtime does for this purpose:
// foreign keys on, synchronous NORMAL, a short busy timeout.
func dmlRuntime(t *testing.T, path string, extra ...string) *sql.DB {
	t.Helper()
	pragmas := []string{"foreign_keys(ON)", "synchronous(NORMAL)", "busy_timeout(100)"}
	return dmlOpen(t, path, "rw", append(pragmas, extra...)...)
}

func dmlApply(db *sql.DB, gateway string) error {
	return dmlApplyCtx(context.Background(), db, gateway)
}

func dmlApplyCtx(ctx context.Context, db *sql.DB, gateway string) error {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return ApplyBootDML(ctx, conn, BootDMLRequest{GatewayEUI: gateway})
}

func dmlSync(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("PRAGMA synchronous").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// dmlOne returns the single value of a query on a read-only connection.
func dmlOne(t *testing.T, path, query string) string {
	t.Helper()
	db := dmlOpen(t, path, "ro", "query_only(ON)")
	var out sql.NullString
	if err := db.QueryRow(query).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return out.String
}

func dmlCopy(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "farming.db")
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return out
}

// ---- typed snapshots ----

type (
	dmlCells map[string]string
	dmlTable map[int64]dmlCells
	dmlState map[string]dmlTable
)

// dmlSnapshot reads every table, keyed by rowid, each cell as typeof() and
// quote(), as edge/boot/db-compare.js does.
func dmlSnapshot(t *testing.T, path string) dmlState {
	t.Helper()
	db := dmlOpen(t, path, "ro", "query_only(ON)")
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	state := dmlState{}
	for _, table := range tables {
		colRows, err := db.Query("SELECT name FROM pragma_table_xinfo(?)", table)
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for colRows.Next() {
			var name string
			if err := colRows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			cols = append(cols, name)
		}
		if err := colRows.Close(); err != nil {
			t.Fatal(err)
		}
		selects := make([]string, len(cols))
		for i, c := range cols {
			selects[i] = "typeof(" + quoteIdent(c) + ") || ':' || quote(" + quoteIdent(c) + ")"
		}
		data, err := db.Query("SELECT rowid, " + strings.Join(selects, ", ") + " FROM " + quoteIdent(table) + " ORDER BY rowid")
		if err != nil {
			t.Fatalf("snapshot of %s: %v", table, err)
		}
		state[table] = dmlTable{}
		for data.Next() {
			var rowid int64
			values := make([]string, len(cols))
			dest := make([]any, 0, len(cols)+1)
			dest = append(dest, &rowid)
			for i := range values {
				dest = append(dest, &values[i])
			}
			if err := data.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			cells := dmlCells{}
			for i, c := range cols {
				cells[c] = values[i]
			}
			state[table][rowid] = cells
		}
		if err := data.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

var (
	dmlHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)
	dmlStamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z`)
)

func dmlText(cell string) string {
	return strings.TrimSuffix(strings.TrimPrefix(cell, "text:'"), "'")
}

// dmlRandoms finds the values SQLite generated with randomblob: new user and
// zone UUIDs and new outbox event ids. Each is named by its owning row, so two
// runs compare by relationship and nothing else is waived.
func dmlRandoms(before, after dmlState) map[string]string {
	random := map[string]string{}
	known := map[string]bool{}
	for _, tc := range []struct{ table, col, tag string }{{"users", "user_uuid", "user"}, {"irrigation_zones", "zone_uuid", "zone"}} {
		for _, row := range before[tc.table] {
			known[dmlText(row[tc.col])] = true
		}
		for id, row := range after[tc.table] {
			if v := dmlText(row[tc.col]); dmlHex32.MatchString(v) && !known[v] {
				random[v] = fmt.Sprintf("<%s:%d>", tc.tag, id)
			}
		}
	}
	old := map[string]bool{}
	for _, row := range before["sync_outbox"] {
		old[dmlText(row["event_uuid"])] = true
	}
	for id, row := range after["sync_outbox"] {
		if v := dmlText(row["event_uuid"]); !old[v] {
			random[v] = fmt.Sprintf("<outbox:%d>", id)
		}
	}
	return random
}

// dmlNormalize replaces the correlated random values by their row names and
// the SQLite 'now' stamps that fall inside [lo, hi] by a marker. A stamp
// outside the window stays as it is and will not match.
func dmlNormalize(state dmlState, random map[string]string, lo, hi time.Time) dmlState {
	out := dmlState{}
	for table, rows := range state {
		out[table] = dmlTable{}
		for id, row := range rows {
			cells := dmlCells{}
			for col, cell := range row {
				for value, token := range random {
					cell = strings.ReplaceAll(cell, value, token)
				}
				cell = dmlStamp.ReplaceAllStringFunc(cell, func(s string) string {
					if ts, err := time.Parse("2006-01-02T15:04:05.000Z", s); err == nil && !ts.Before(lo) && !ts.After(hi) {
						return "<ts>"
					}
					return s
				})
				cells[col] = cell
			}
			out[table][id] = cells
		}
	}
	return out
}

func dmlDiff(a, b dmlState) []string {
	var out []string
	tables := map[string]bool{}
	for k := range a {
		tables[k] = true
	}
	for k := range b {
		tables[k] = true
	}
	for table := range tables {
		ids := map[int64]bool{}
		for id := range a[table] {
			ids[id] = true
		}
		for id := range b[table] {
			ids[id] = true
		}
		for id := range ids {
			x, okx := a[table][id]
			y, oky := b[table][id]
			if !okx || !oky {
				out = append(out, fmt.Sprintf("%s/%d: present on one side only", table, id))
				continue
			}
			for col := range x {
				if x[col] != y[col] {
					out = append(out, fmt.Sprintf("%s/%d/%s: %s != %s", table, id, col, x[col], y[col]))
				}
			}
			for col := range y {
				if _, ok := x[col]; !ok {
					out = append(out, fmt.Sprintf("%s/%d/%s: column on one side only", table, id, col))
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func requireSame(t *testing.T, what string, a, b dmlState) {
	t.Helper()
	if diff := dmlDiff(a, b); len(diff) != 0 {
		if len(diff) > 12 {
			diff = diff[:12]
		}
		t.Fatalf("%s differs:\n%s", what, strings.Join(diff, "\n"))
	}
}

// dmlTargets lists, per table the statements update, the only columns they
// may change. Every other table, and every other column, must be untouched,
// except the two outbox tables the triggers write when the farm is linked.
var dmlTargets = map[string][]string{
	"users":                {"user_uuid", "server_offline_verifier_version", "last_auth_sync_status"},
	"irrigation_zones":     {"zone_uuid", "gateway_device_eui", "sync_version", "scheduling_mode", "prediction_card_enabled"},
	"irrigation_schedules": {"sync_version", "response_mode"},
	"irrigation_events":    {"event_uuid"},
	"devices": {"gateway_device_eui", "sync_version", "soil_moisture_probe_depths_configured", "dendro_ratio_at_retracted",
		"dendro_ratio_at_extended", "dendro_ratio_zero", "dendro_ratio_span", "dendro_baseline_position_mm",
		"dendro_baseline_mode_used", "dendro_baseline_calibration_signature", "dendro_baseline_pending"},
}

// requireOnlyTargets fails on any change outside dmlTargets. A table in
// writable may change freely (the trigger-written ones).
func requireOnlyTargets(t *testing.T, before, after dmlState, writable ...string) {
	t.Helper()
	var bad []string
	for table, rows := range before {
		if slices.Contains(writable, table) {
			continue
		}
		allowed := dmlTargets[table]
		if len(after[table]) != len(rows) {
			bad = append(bad, table+": row count changed")
			continue
		}
		for id, row := range rows {
			for col, cell := range row {
				if after[table][id][col] != cell && !slices.Contains(allowed, col) {
					bad = append(bad, fmt.Sprintf("%s/%d/%s changed", table, id, col))
				}
			}
		}
	}
	slices.Sort(bad)
	if len(bad) != 0 {
		t.Fatalf("columns outside the statements' targets changed:\n%s", strings.Join(bad, "\n"))
	}
}

// ---- fixtures ----

var (
	dmlU7 = strings.Repeat("a", 31) + "7"
	dmlU8 = strings.Repeat("a", 31) + "8"
	dmlZ3 = strings.Repeat("b", 31) + "3"
	dmlZ4 = strings.Repeat("b", 31) + "4"
)

// These partial rows need a second source boot to fill the other endpoint:
// L123/L124 create a legacy pair only after L121/L122 have already run.
var dmlPartialRows = []string{
	`INSERT INTO devices(id, deveui, name, type_id, created_at, updated_at, user_id, irrigation_zone_id) VALUES
		(7,'A840410000000007','partial-retracted','DRAGINO_LSN50','t','t',3,3),
		(8,'A840410000000008','partial-extended','DRAGINO_LSN50','t','t',3,3)`,
	`UPDATE devices SET dendro_ratio_at_retracted = 0.3, dendro_ratio_at_extended = NULL, dendro_ratio_zero = NULL, dendro_ratio_span = 0.8 WHERE id = 7`,
	`UPDATE devices SET dendro_ratio_at_retracted = NULL, dendro_ratio_at_extended = 0.9, dendro_ratio_zero = 0.2, dendro_ratio_span = NULL WHERE id = 8`,
}

// dmlRich reaches every predicate: NULL and empty identifiers, the verifier
// states, both dendro directions, a baseline reset, schedule defaults and the
// event cases (zone gateway, tombstoned zone, empty and preserved UUIDs).
func dmlRich() []string {
	return []string{
		`INSERT INTO users(id, username, password_hash, created_at, auth_mode, server_offline_verifier, server_offline_verifier_version, last_auth_sync_status) VALUES
			(1,'u1','h','2026-01-01T00:00:00Z','local',NULL,0,NULL),
			(2,'u2','h','2026-01-01T00:00:00Z','local',NULL,0,NULL),
			(3,'u3','h','2026-01-01T00:00:00Z','server','verifier-3',1,NULL),
			(4,'u4','h','2026-01-01T00:00:00Z','server','   ',0,NULL),
			(5,'u5','h','2026-01-01T00:00:00Z','server',NULL,0,'up_to_date'),
			(6,'u6','h','2026-01-01T00:00:00Z','server','verifier-6',2,''),
			(7,'u7','h','2026-01-01T00:00:00Z','local',NULL,0,NULL),
			(8,'u8','h','2026-01-01T00:00:00Z','server','verifier-8',1,'drift')`,
		`UPDATE users SET user_uuid = NULL, server_offline_verifier_version = NULL WHERE id = 1`,
		`UPDATE users SET user_uuid = '' WHERE id = 2`,
		`UPDATE users SET user_uuid = NULL WHERE id IN (3, 4, 5, 6)`,
		`UPDATE users SET server_offline_verifier_version = NULL WHERE id = 5`,
		`UPDATE users SET user_uuid = '` + dmlU7 + `' WHERE id = 7`,
		`UPDATE users SET user_uuid = '` + dmlU8 + `' WHERE id = 8`,
		`INSERT INTO irrigation_zones(id, name, user_id) VALUES (1,'z1',1),(2,'z2',1),(3,'z3',3),(4,'z4',3)`,
		`UPDATE irrigation_zones SET zone_uuid = NULL, gateway_device_eui = NULL, sync_version = 0, scheduling_mode = NULL, prediction_card_enabled = NULL WHERE id = 1`,
		`UPDATE irrigation_zones SET zone_uuid = '', gateway_device_eui = '', sync_version = NULL, scheduling_mode = '', prediction_card_enabled = 1 WHERE id = 2`,
		`UPDATE irrigation_zones SET zone_uuid = '` + dmlZ3 + `', gateway_device_eui = 'FFFFFFFFFFFFFFFF', sync_version = 5, scheduling_mode = 'cloud', prediction_card_enabled = 1 WHERE id = 3`,
		`UPDATE irrigation_zones SET zone_uuid = '` + dmlZ4 + `', gateway_device_eui = NULL, sync_version = 2, scheduling_mode = 'local', prediction_card_enabled = 0, deleted_at = '2026-02-01T00:00:00Z' WHERE id = 4`,
		`INSERT INTO devices(id, deveui, name, type_id, created_at, updated_at, user_id, irrigation_zone_id) VALUES
			(1,'A840410000000001','d1','DRAGINO_LSN50','t','t',1,1),
			(2,'A840410000000002','d2','DRAGINO_LSN50','t','t',1,1),
			(3,'A840410000000003','d3','DRAGINO_LSN50','t','t',3,3),
			(4,'A840410000000004','d4','DRAGINO_LSN50','t','t',3,3),
			(5,'A840410000000005','d5','KIWI_SENSOR','t','t',1,2),
			(6,'A840410000000006','d6','DRAGINO_LSN50','t','t',3,4)`,
		`UPDATE devices SET gateway_device_eui = NULL, sync_version = 0, dendro_ratio_zero = 0.2, dendro_ratio_span = 0.8, dendro_ratio_at_retracted = NULL, dendro_ratio_at_extended = NULL, dendro_invert_direction = 0 WHERE id = 1`,
		`UPDATE devices SET gateway_device_eui = '', sync_version = NULL, soil_moisture_probe_depths_configured = NULL, dendro_ratio_zero = 0.2, dendro_ratio_span = 0.8, dendro_invert_direction = 1 WHERE id = 2`,
		`UPDATE devices SET gateway_device_eui = 'EEEEEEEEEEEEEEEE', dendro_ratio_at_retracted = 0.3, dendro_ratio_at_extended = 0.9, dendro_ratio_zero = 0.1, dendro_ratio_span = 0.5 WHERE id = 3`,
		`UPDATE devices SET dendro_ratio_at_retracted = 0.4, dendro_ratio_at_extended = 0.6, dendro_ratio_zero = 0.4, dendro_ratio_span = 0.6, dendro_baseline_calibration_signature = 'a|b|c|d', dendro_baseline_position_mm = 1.5, dendro_baseline_mode_used = 'm', dendro_baseline_pending = 0 WHERE id = 4`,
		`UPDATE devices SET gateway_device_eui = NULL, sync_version = 0, soil_moisture_probe_depths_configured = NULL WHERE id = 5`,
		`UPDATE devices SET dendro_ratio_zero = 0.5, dendro_baseline_calibration_signature = 'x|y|z|w' WHERE id = 6`,
		`INSERT INTO irrigation_schedules(id, irrigation_zone_id, trigger_metric, threshold_kpa) VALUES (1,1,'SWT_1',30),(2,3,'SWT_2',40),(3,2,'SWT_AVG',50)`,
		`UPDATE irrigation_schedules SET sync_version = 0, response_mode = NULL WHERE id = 1`,
		`UPDATE irrigation_schedules SET sync_version = 3, response_mode = 'fixed' WHERE id = 2`,
		`UPDATE irrigation_schedules SET sync_version = NULL, response_mode = '' WHERE id = 3`,
		`INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at) VALUES
			(1,1,1,'OPEN','2026-03-01 00:00:00'),
			(2,3,3,'OPEN','2026-03-01 00:00:00'),
			(3,3,3,'CLOSE','2026-03-01 00:00:00'),
			(4,3,4,'OPEN','2026-03-01 00:00:00')`,
		`UPDATE irrigation_events SET event_uuid = NULL WHERE id = 3`,
		`INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at, event_uuid) VALUES
			(5,1,2,'OPEN','2026-03-01 00:00:00',''),
			(6,1,1,'OPEN','2026-03-01 00:00:00','preserved-event-6')`,
		`INSERT INTO sync_outbox(event_uuid, aggregate_type, aggregate_key, op, payload_json, sync_version, occurred_at, delivered_at, retry_count) VALUES ('old-outbox-1','ZONE','k','ZONE_UPSERTED','{"p":1}',3,'2026-01-02T00:00:00.000Z','2026-01-02T00:00:01.000Z',2)`,
		`INSERT INTO sync_cursor(peer_node, last_event_at, last_event_uuid) VALUES ('cloud','2026-01-03T00:00:00Z','x')`,
		`INSERT INTO sync_inbox(event_uuid, processed_at, source_node) VALUES ('in-1','2026-01-03T00:00:00Z','cloud')`,
		`INSERT INTO applied_commands(command_id, device_eui, command_type, applied_at, result) VALUES ('c1','A840410000000001','T','2026-01-04T00:00:00Z','ok')`,
		`INSERT INTO command_ack_outbox(command_id, payload_json, created_at) VALUES ('c1','{}','2026-01-04T00:00:00Z')`,
		`INSERT INTO sync_history_dirty_keys(peer_node, table_name, row_key, changed_at) VALUES ('cloud','device_data','k1','2026-01-05T00:00:00.000Z')`,
	}
}

// dmlMinimal is one row per statement group, so the outbox sequence a linked
// farm produces can be written down by hand.
func dmlMinimal() []string {
	return []string{
		`INSERT INTO users(id, username, password_hash, created_at) VALUES (1,'m1','h','2026-01-01T00:00:00Z')`,
		`UPDATE users SET user_uuid = NULL, server_offline_verifier_version = NULL WHERE id = 1`,
		`INSERT INTO irrigation_zones(id, name, user_id) VALUES (1,'mz',1)`,
		`UPDATE irrigation_zones SET zone_uuid = NULL, gateway_device_eui = NULL, sync_version = 0, scheduling_mode = '', prediction_card_enabled = NULL WHERE id = 1`,
		`INSERT INTO irrigation_schedules(id, irrigation_zone_id, trigger_metric, threshold_kpa) VALUES (1,1,'SWT_1',30)`,
		`UPDATE irrigation_schedules SET sync_version = 0, response_mode = NULL WHERE id = 1`,
		`INSERT INTO devices(id, deveui, name, type_id, created_at, updated_at, user_id, irrigation_zone_id) VALUES (1,'A840410000000001','md','DRAGINO_LSN50','t','t',1,1)`,
		`UPDATE devices SET gateway_device_eui = NULL, sync_version = 0, soil_moisture_probe_depths_configured = NULL, dendro_ratio_zero = 0.2, dendro_ratio_span = 0.8 WHERE id = 1`,
		`INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at) VALUES (1,1,1,'OPEN','2026-03-01 00:00:00')`,
	}
}

// dmlLinkStatements sets the link row and the user-emission gate last, after
// every AFTER INSERT default has been consumed. linked < 0 leaves no row.
func dmlLinkStatements(linked int, peer string, emit int) []string {
	var out []string
	if linked >= 0 {
		gateway := "NULL"
		if peer != "" {
			gateway = "'" + peer + "'"
		}
		out = append(out, fmt.Sprintf("INSERT INTO sync_link_state(peer_node, linked, gateway_device_eui, updated_at) VALUES ('cloud', %d, %s, 'fixture')", linked, gateway))
	}
	return append(out, fmt.Sprintf("UPDATE scoped_access_emit SET enabled = %d WHERE id = 1", emit))
}

type dmlScenario struct {
	name    string
	linked  int
	peer    string
	emit    int
	input   string // the caller's gateway text
	literal string // what the source would splice for it
}

func dmlStage(t *testing.T, statements []string, sc dmlScenario) string {
	t.Helper()
	path := seedCopy(t)
	mutate(t, path, append(slices.Clone(statements), dmlLinkStatements(sc.linked, sc.peer, sc.emit)...)...)
	return path
}

// ---- the reference run ----

// dmlReference executes the extracted source statements one at a time, in
// autocommit as the node does, with the gateway spliced as a literal. It
// returns the rows each statement matched.
func dmlReference(t *testing.T, path, literal string) []int64 {
	t.Helper()
	updates, _, _ := dmlSource(t)
	db := dmlOpen(t, path, "rw", "foreign_keys(ON)", "busy_timeout(5000)")
	affected := make([]int64, len(updates))
	for i, u := range updates {
		result, err := db.Exec(strings.Replace(u.sql, "?", literal, 1))
		if err != nil {
			t.Fatalf("reference statement at source line %d failed: %v", u.line, err)
		}
		affected[i], _ = result.RowsAffected()
	}
	return affected
}

func TestBootDMLPinnedSQLParity(t *testing.T) {
	updates, inserts, kinds := dmlSource(t)

	t.Run("the Go statements are the twenty pinned source statements in source order", func(t *testing.T) {
		if len(updates) != 20 || len(bootStatements) != 20 {
			t.Fatalf("source has %d UPDATEs, Go has %d statements, want 20 each", len(updates), len(bootStatements))
		}
		for i, u := range updates {
			if u.line != dmlSourceLines[i] {
				t.Fatalf("UPDATE %d is at source line %d, want %d", i+1, u.line, dmlSourceLines[i])
			}
			if bootStatements[i].sql != u.sql {
				t.Fatalf("Go statement %d differs from source line %d", i+1, u.line)
			}
			if bootStatements[i].gateway != strings.Contains(u.sql, "?") || strings.Count(u.sql, "?") > 1 {
				t.Fatalf("statement %d: gateway parameter does not match the source splice", i+1)
			}
		}
		for kind := range kinds {
			if !slices.Contains([]string{"ALTER", "CREATE", "UPDATE", "INSERT"}, kind) {
				t.Fatalf("the source array holds a %s statement this port does not account for", kind)
			}
		}
		if !slices.Equal(inserts, []int{149}) {
			t.Fatalf("source INSERT statements are at lines %v, want only the linked_users bootstrap at 149", inserts)
		}
	})
	t.Run("the linked_users bootstrap is excluded because the supported catalog has no such table", func(t *testing.T) {
		if got := dmlOne(t, seedCopy(t), "SELECT count(*) FROM sqlite_master WHERE name = 'linked_users'"); got != "0" {
			t.Fatalf("the seed has a linked_users object (%s rows in sqlite_master)", got)
		}
	})
	t.Run("the gateway is normalised as the source does", func(t *testing.T) {
		for _, c := range []struct {
			in   string
			want any
		}{
			{dmlGateway, dmlGateway},
			{" 0016c001f1000001\n", dmlGateway},
			{"\ufeff0016C001F1000001\u00a0", dmlGateway},
			{"\u20280016C001F1000001\u2029", dmlGateway},
			{"\u00850016C001F1000001", nil}, // U+0085 is not ECMAScript white space
			{"", nil},
			{"   ", nil},
			{"0016C001F100000", nil},
			{"0016C001F10000011", nil},
			{"0016C001F100000G", nil},
			{"0016C001F100 001", nil},
			{"\uff10016C001F1000001", nil},
		} {
			if got := bootGateway(c.in); got != c.want {
				t.Fatalf("bootGateway(%q) = %v, want %v", c.in, got, c.want)
			}
		}
	})

	ref := pinnedReference(t)
	for _, sc := range []dmlScenario{
		{name: "unlinked, no peer, messy but valid gateway", linked: -1, input: "\ufeff 0016c001f1000001 \n", literal: "'" + dmlGateway + "'"},
		{name: "linked with a peer and user emission on", linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway, literal: "'" + dmlGateway + "'"},
		{name: "unlinked peer fallback and an empty gateway", linked: 0, peer: dmlPeer, input: "", literal: "NULL"},
		{name: "linked and a seventeen character gateway", linked: 1, peer: dmlPeer, input: "0016c001f10000011", literal: "NULL"},
	} {
		t.Run(sc.name, func(t *testing.T) {
			fixture := append(dmlRich(), dmlPartialRows...)
			if sc.linked == 1 {
				// UUID fill emits NEW.sync_version before the version default runs.
				// NULL would violate the outbox constraint; retain that as a refusal below.
				fixture = append(fixture, "UPDATE irrigation_zones SET sync_version = 0 WHERE id = 2")
			}
			staged := dmlStage(t, fixture, sc)
			goPath, refPath := dmlCopy(t, staged), dmlCopy(t, staged)
			before := dmlSnapshot(t, staged)
			started := time.Now().UTC()

			goDB := dmlRuntime(t, goPath)
			if err := dmlApply(goDB, sc.input); err != nil {
				t.Fatalf("ApplyBootDML: %v", err)
			}
			if got := dmlSync(t, goDB); got != 1 {
				t.Fatalf("synchronous after the run = %d, want the prior NORMAL (1)", got)
			}
			affected := dmlReference(t, refPath, sc.literal)
			finished := time.Now().UTC()

			for i, n := range affected {
				if n == 0 {
					t.Fatalf("source line %d matched no row: the fixture does not reach that predicate", dmlSourceLines[i])
				}
			}
			goAfter, refAfter := dmlSnapshot(t, goPath), dmlSnapshot(t, refPath)
			lo, hi := started.Add(-2*time.Second), finished.Add(2*time.Second)
			goNorm := dmlNormalize(goAfter, dmlRandoms(before, goAfter), lo, hi)
			refNorm := dmlNormalize(refAfter, dmlRandoms(before, refAfter), lo, hi)
			requireSame(t, "the native run and the extracted-SQL run", goNorm, refNorm)
			if err := Preflight(context.Background(), goPath, ref); err != nil {
				t.Fatalf("the catalog or ledger changed: %v", err)
			}
		})
	}
	t.Run("a linked NULL-version zone refuses UUID fill and rolls back all earlier effects", func(t *testing.T) {
		sc := dmlScenario{linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway}
		staged := dmlStage(t, dmlRich(), sc)
		goPath, refPath := dmlCopy(t, staged), dmlCopy(t, staged)
		before := dmlSnapshot(t, staged)
		db := dmlRuntime(t, goPath)
		failure := wantBootError(t, dmlApply(db, sc.input), "update", "statement_05", BootDMLRolledBack)
		if failure.RollbackFailed || failure.RestoreFailed || failure.CloseFailed || dmlSync(t, db) != 1 {
			t.Fatal("the linked constraint refusal did not cleanly roll back and restore policy")
		}
		requireSame(t, "all data and outbox effects after the linked constraint refusal", before, dmlSnapshot(t, goPath))

		// The independently extracted SQL encounters the same trigger constraint.
		// Its earlier autocommit statements stand; the native transaction rolls them back.
		updates, _, _ := dmlSource(t)
		reference := dmlRuntime(t, refPath)
		for _, statement := range updates[:4] {
			if _, err := reference.Exec(statement.sql); err != nil {
				t.Fatalf("the source statement before the zone fill failed: %v", err)
			}
		}
		if dmlOne(t, refPath, "SELECT count(*) FROM sync_outbox WHERE aggregate_type = 'USER' AND event_uuid <> 'old-outbox-1'") == "0" {
			t.Fatal("the source prefix produced no user outbox effects")
		}
		prefix := dmlSnapshot(t, refPath)
		if _, err := reference.Exec(updates[4].sql); err == nil {
			t.Fatal("the extracted zone UUID fill accepted NULL sync_version in a linked outbox")
		}
		requireSame(t, "the failed extracted source statement", prefix, dmlSnapshot(t, refPath))
	})

}

func TestBootDMLFixturesAndPreservation(t *testing.T) {
	check := func(t *testing.T, path string, want map[string]string) {
		t.Helper()
		for query, expected := range want {
			if got := dmlOne(t, path, query); got != expected {
				t.Errorf("%s\n  got  %s\n  want %s", query, got, expected)
			}
		}
	}
	tq := func(column, table, where string) string {
		return "SELECT typeof(" + column + ") || ':' || quote(" + column + ") FROM " + table + " WHERE " + where
	}
	uuid := func(table, column, where string) string {
		return "SELECT " + column + " FROM " + table + " WHERE " + where
	}

	t.Run("a valid gateway fills every predicate and touches nothing else", func(t *testing.T) {
		sc := dmlScenario{linked: -1, input: dmlGateway}
		path := dmlStage(t, append(dmlRich(), dmlPartialRows...), sc)
		before := dmlSnapshot(t, path)
		if err := dmlApply(dmlRuntime(t, path), sc.input); err != nil {
			t.Fatal(err)
		}
		after := dmlSnapshot(t, path)
		requireOnlyTargets(t, before, after)

		for _, q := range []string{
			uuid("users", "user_uuid", "id = 1"), uuid("users", "user_uuid", "id = 2"),
			uuid("users", "user_uuid", "id = 3"), uuid("irrigation_zones", "zone_uuid", "id = 1"), uuid("irrigation_zones", "zone_uuid", "id = 2"),
		} {
			if got := dmlOne(t, path, q); !dmlHex32.MatchString(got) {
				t.Errorf("%s = %q, want a new 32 hex UUID", q, got)
			}
		}
		if dmlOne(t, path, "SELECT count(DISTINCT user_uuid) FROM users") != "8" || dmlOne(t, path, "SELECT count(DISTINCT zone_uuid) FROM irrigation_zones") != "4" {
			t.Error("generated UUIDs collide with each other or with preserved ones")
		}
		check(t, path, map[string]string{
			uuid("users", "user_uuid", "id = 7"):                                                  dmlU7,
			uuid("users", "user_uuid", "id = 8"):                                                  dmlU8,
			uuid("irrigation_zones", "zone_uuid", "id = 3"):                                       dmlZ3,
			uuid("irrigation_zones", "zone_uuid", "id = 4"):                                       dmlZ4,
			tq("server_offline_verifier_version", "users", "id = 1"):                              "integer:0",
			tq("server_offline_verifier_version", "users", "id = 5"):                              "integer:0",
			tq("last_auth_sync_status", "users", "id = 3"):                                        "text:'up_to_date'",
			tq("last_auth_sync_status", "users", "id = 4"):                                        "text:'repair_required'",
			tq("last_auth_sync_status", "users", "id = 5"):                                        "text:'repair_required'",
			tq("last_auth_sync_status", "users", "id = 6"):                                        "text:'up_to_date'",
			tq("last_auth_sync_status", "users", "id = 7"):                                        "null:NULL",
			tq("last_auth_sync_status", "users", "id = 8"):                                        "text:'drift'",
			tq("gateway_device_eui", "irrigation_zones", "id = 1"):                                "text:'" + dmlGateway + "'",
			tq("gateway_device_eui", "irrigation_zones", "id = 2"):                                "text:'" + dmlGateway + "'",
			tq("gateway_device_eui", "irrigation_zones", "id = 3"):                                "text:'FFFFFFFFFFFFFFFF'",
			tq("gateway_device_eui", "irrigation_zones", "id = 4"):                                "text:'" + dmlGateway + "'",
			tq("sync_version", "irrigation_zones", "id = 1"):                                      "integer:1",
			tq("sync_version", "irrigation_zones", "id = 2"):                                      "integer:1",
			tq("sync_version", "irrigation_zones", "id = 3"):                                      "integer:5",
			tq("scheduling_mode", "irrigation_zones", "id = 1"):                                   "text:'local'",
			tq("scheduling_mode", "irrigation_zones", "id = 2"):                                   "text:'local'",
			tq("scheduling_mode", "irrigation_zones", "id = 3"):                                   "text:'cloud'",
			tq("prediction_card_enabled", "irrigation_zones", "id = 1"):                           "integer:0",
			tq("prediction_card_enabled", "irrigation_zones", "id = 2"):                           "integer:1",
			tq("gateway_device_eui", "devices", "id = 3"):                                         "text:'EEEEEEEEEEEEEEEE'",
			tq("gateway_device_eui", "devices", "id = 2"):                                         "text:'" + dmlGateway + "'",
			tq("gateway_device_eui", "devices", "id = 5"):                                         "text:'" + dmlGateway + "'",
			tq("sync_version", "devices", "id = 1"):                                               "integer:1",
			tq("sync_version", "devices", "id = 2"):                                               "integer:1",
			tq("soil_moisture_probe_depths_configured", "devices", "id = 2"):                      "integer:0",
			tq("soil_moisture_probe_depths_configured", "devices", "id = 5"):                      "integer:0",
			tq("dendro_ratio_at_retracted", "devices", "id = 1"):                                  "real:0.2",
			tq("dendro_ratio_at_extended", "devices", "id = 1"):                                   "real:0.8",
			tq("dendro_ratio_zero", "devices", "id = 1"):                                          "real:0.2",
			tq("dendro_ratio_span", "devices", "id = 1"):                                          "real:0.8",
			tq("dendro_ratio_at_retracted", "devices", "id = 2"):                                  "real:0.8",
			tq("dendro_ratio_at_extended", "devices", "id = 2"):                                   "real:0.2",
			tq("dendro_ratio_zero", "devices", "id = 2"):                                          "real:0.8",
			tq("dendro_ratio_span", "devices", "id = 2"):                                          "real:0.2",
			tq("dendro_ratio_at_retracted", "devices", "id = 3"):                                  "real:0.3",
			tq("dendro_ratio_zero", "devices", "id = 3"):                                          "real:0.3",
			tq("dendro_ratio_at_extended", "devices", "id = 3"):                                   "real:0.9",
			tq("dendro_ratio_span", "devices", "id = 3"):                                          "real:0.9",
			tq("dendro_baseline_calibration_signature", "devices", "id = 4"):                      "null:NULL",
			tq("dendro_baseline_position_mm", "devices", "id = 4"):                                "null:NULL",
			tq("dendro_baseline_mode_used", "devices", "id = 4"):                                  "null:NULL",
			tq("dendro_baseline_pending", "devices", "id = 4"):                                    "integer:1",
			tq("dendro_ratio_at_retracted", "devices", "id = 6"):                                  "null:NULL",
			tq("dendro_ratio_zero", "devices", "id = 6"):                                          "real:0.5",
			tq("dendro_baseline_calibration_signature", "devices", "id = 6"):                      "text:'x|y|z|w'",
			tq("dendro_ratio_at_retracted", "devices", "id = 7"):                                  "real:0.3",
			tq("dendro_ratio_at_extended", "devices", "id = 7"):                                   "null:NULL",
			tq("dendro_ratio_zero", "devices", "id = 7"):                                          "real:0.3",
			tq("dendro_ratio_span", "devices", "id = 7"):                                          "real:0.8",
			tq("dendro_ratio_at_retracted", "devices", "id = 8"):                                  "null:NULL",
			tq("dendro_ratio_at_extended", "devices", "id = 8"):                                   "real:0.9",
			tq("dendro_ratio_zero", "devices", "id = 8"):                                          "real:0.2",
			tq("dendro_ratio_span", "devices", "id = 8"):                                          "real:0.9",
			tq("sync_version", "irrigation_schedules", "id = 1"):                                  "integer:1",
			tq("response_mode", "irrigation_schedules", "id = 1"):                                 "text:'proportional'",
			tq("sync_version", "irrigation_schedules", "id = 2"):                                  "integer:3",
			tq("response_mode", "irrigation_schedules", "id = 2"):                                 "text:'fixed'",
			tq("sync_version", "irrigation_schedules", "id = 3"):                                  "integer:1",
			tq("response_mode", "irrigation_schedules", "id = 3"):                                 "text:'proportional'",
			tq("event_uuid", "irrigation_events", "id = 1"):                                       "text:'irrig-" + dmlGateway + "-000000000000001'",
			tq("event_uuid", "irrigation_events", "id = 2"):                                       "text:'irrig-FFFFFFFFFFFFFFFF-000000000000002'",
			tq("event_uuid", "irrigation_events", "id = 3"):                                       "text:'irrig-FFFFFFFFFFFFFFFF-000000000000003'",
			tq("event_uuid", "irrigation_events", "id = 4"):                                       "null:NULL",
			tq("event_uuid", "irrigation_events", "id = 5"):                                       "text:'irrig-" + dmlGateway + "-000000000000005'",
			tq("event_uuid", "irrigation_events", "id = 6"):                                       "text:'preserved-event-6'",
			"SELECT count(*) FROM sync_outbox WHERE event_uuid <> 'old-outbox-1'":                 "0",
			"SELECT count(*) FROM sync_history_dirty_keys WHERE table_name = 'irrigation_events'": "0",
		})
	})

	t.Run("an empty gateway leaves the fills NULL and an event takes the cloud peer's gateway without a link", func(t *testing.T) {
		sc := dmlScenario{linked: 0, peer: dmlPeer, input: ""}
		path := dmlStage(t, dmlRich(), sc)
		before := dmlSnapshot(t, path)
		if err := dmlApply(dmlRuntime(t, path), sc.input); err != nil {
			t.Fatalf("the postcheck refused the intended NULL-gateway state: %v", err)
		}
		requireOnlyTargets(t, before, dmlSnapshot(t, path))
		check(t, path, map[string]string{
			tq("gateway_device_eui", "irrigation_zones", "id = 1"): "null:NULL",
			tq("gateway_device_eui", "irrigation_zones", "id = 2"): "null:NULL",
			tq("gateway_device_eui", "devices", "id = 2"):          "null:NULL",
			tq("event_uuid", "irrigation_events", "id = 1"):        "text:'irrig-" + dmlPeer + "-000000000000001'",
			tq("event_uuid", "irrigation_events", "id = 3"):        "text:'irrig-FFFFFFFFFFFFFFFF-000000000000003'",
			tq("event_uuid", "irrigation_events", "id = 4"):        "text:'irrig-" + dmlPeer + "-000000000000004'",
			tq("event_uuid", "irrigation_events", "id = 5"):        "text:'irrig-" + dmlPeer + "-000000000000005'",
		})
	})

	t.Run("with no gateway and no peer an event keeps no UUID and that is accepted", func(t *testing.T) {
		sc := dmlScenario{linked: -1, input: "not a gateway"}
		path := dmlStage(t, dmlRich(), sc)
		if err := dmlApply(dmlRuntime(t, path), sc.input); err != nil {
			t.Fatalf("the postcheck refused the intended no-EUI state: %v", err)
		}
		check(t, path, map[string]string{
			tq("event_uuid", "irrigation_events", "id = 1"): "null:NULL",
			tq("event_uuid", "irrigation_events", "id = 4"): "null:NULL",
			tq("event_uuid", "irrigation_events", "id = 5"): "text:''",
			tq("event_uuid", "irrigation_events", "id = 3"): "text:'irrig-FFFFFFFFFFFFFFFF-000000000000003'",
		})
	})
}

// dmlOutbox lists what the triggers wrote, oldest first, other than the
// fixture's own earlier row.
func dmlOutbox(t *testing.T, path string) (types, ops []string, versions []string, gateways []string) {
	t.Helper()
	db := dmlOpen(t, path, "ro", "query_only(ON)")
	rows, err := db.Query("SELECT aggregate_type, op, sync_version, COALESCE(gateway_device_eui, '-') FROM sync_outbox WHERE event_uuid <> 'old-outbox-1' ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, op, gateway string
		var version int
		if err := rows.Scan(&typ, &op, &version, &gateway); err != nil {
			t.Fatal(err)
		}
		types, ops, versions, gateways = append(types, typ), append(ops, op), append(versions, fmt.Sprint(version)), append(gateways, gateway)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return
}

func TestBootDMLTriggerAndOutboxEffects(t *testing.T) {
	const (
		linkedWithUser = "USER ZONE ZONE ZONE ZONE DEVICE SCHEDULE SCHEDULE IRRIGATION_EVENT"
		linkedNoUser   = "ZONE ZONE ZONE ZONE DEVICE SCHEDULE SCHEDULE IRRIGATION_EVENT"
	)
	for _, c := range []struct {
		name  string
		sc    dmlScenario
		types string
		dirty string
	}{
		{"linked with user emission", dmlScenario{linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway}, linkedWithUser, "1"},
		{"linked without user emission", dmlScenario{linked: 1, peer: dmlPeer, emit: 0, input: dmlGateway}, linkedNoUser, "1"},
		{"user emission is gated by the flag, not by the link", dmlScenario{linked: 0, peer: dmlPeer, emit: 1, input: dmlGateway}, "USER", "0"},
		{"neither linked nor emitting", dmlScenario{linked: -1, emit: 0, input: dmlGateway}, "", "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := dmlStage(t, dmlMinimal(), c.sc)
			if err := dmlApply(dmlRuntime(t, path), c.sc.input); err != nil {
				t.Fatal(err)
			}
			types, ops, versions, gateways := dmlOutbox(t, path)
			if got := strings.Join(types, " "); got != c.types {
				t.Fatalf("outbox aggregate types = %q, want %q", got, c.types)
			}
			if dmlOne(t, path, "SELECT count(*) FROM sync_history_dirty_keys") != c.dirty {
				t.Fatalf("dirty keys = %s, want %s", dmlOne(t, path, "SELECT count(*) FROM sync_history_dirty_keys"), c.dirty)
			}
			if c.types == linkedWithUser || c.types == linkedNoUser {
				wantOps := "ZONE_UPSERTED ZONE_UPSERTED ZONE_UPSERTED ZONE_CONFIG_UPSERTED DEVICE_FLAGS_UPDATED SCHEDULE_UPSERTED SCHEDULE_UPSERTED IRRIGATION_EVENT_APPENDED"
				wantVersions := "0 0 1 1 1 1 1 0"
				wantGateways := dmlPeer + " " + strings.TrimSpace(strings.Repeat(dmlGateway+" ", 7))
				if c.types == linkedWithUser {
					wantOps = "USER_UPSERTED " + wantOps
					wantVersions = "1 " + wantVersions
					wantGateways = dmlPeer + " " + wantGateways
				}
				if got := strings.Join(ops, " "); got != wantOps {
					t.Fatalf("outbox ops = %q, want %q", got, wantOps)
				}
				if got := strings.Join(versions, " "); got != wantVersions {
					t.Fatalf("outbox versions = %q, want %q", got, wantVersions)
				}
				if got := strings.Join(gateways, " "); got != wantGateways {
					t.Fatalf("outbox gateway column = %q, want %q", got, wantGateways)
				}
				uuid := dmlOne(t, path, "SELECT event_uuid FROM irrigation_events WHERE id = 1")
				if uuid != "irrig-"+dmlGateway+"-000000000000001" {
					t.Fatalf("event UUID = %q", uuid)
				}
				if dmlOne(t, path, "SELECT aggregate_key FROM sync_outbox WHERE aggregate_type = 'IRRIGATION_EVENT'") != uuid {
					t.Fatal("the event outbox row is keyed by another UUID")
				}
				key := dmlOne(t, path, "SELECT row_key || '|' || change_kind || '|' || status || '|' || attempts || '|' || source_row_id FROM sync_history_dirty_keys")
				if key != "IRRIGATION_EVENT|"+uuid+"|1|correction|pending|0|1" {
					t.Fatalf("dirty key = %q, want the one linked event correction", key)
				}
				// Equal-version rows are legal and carry evolving payloads: the
				// two zone rows at version 0 differ in the gateway, the two at
				// version 1 in the scheduling mode, the two schedule rows in the
				// response mode.
				zone := func(n int, field string) string {
					return dmlOne(t, path, fmt.Sprintf("SELECT json_extract(payload_json, '$.%s') FROM sync_outbox WHERE aggregate_type = 'ZONE' ORDER BY rowid LIMIT 1 OFFSET %d", field, n))
				}
				if zone(0, "gateway_device_eui") != dmlPeer || zone(1, "gateway_device_eui") != dmlGateway {
					t.Fatal("the first two zone rows do not show the gateway evolving from the peer's to the bound one")
				}
				if zone(2, "scheduling_mode") != "" || zone(3, "scheduling_mode") != "local" {
					t.Fatal("the zone rows at version 1 do not show the scheduling mode evolving")
				}
				schedule := func(n int) string {
					return dmlOne(t, path, fmt.Sprintf("SELECT COALESCE(json_extract(payload_json, '$.response_mode'), 'null') FROM sync_outbox WHERE aggregate_type = 'SCHEDULE' ORDER BY rowid LIMIT 1 OFFSET %d", n))
				}
				if schedule(0) != "null" || schedule(1) != "proportional" {
					t.Fatal("the schedule rows do not show the response mode evolving")
				}
				if dmlOne(t, path, "SELECT count(*) FROM sync_outbox WHERE aggregate_type = 'DEVICE'") != "1" {
					t.Fatal("the unconditional dendro mirrors or the gateway fill emitted a device row")
				}
			}
			if c.types == "USER" {
				if got := strings.Join(ops, " ") + "|" + strings.Join(versions, " ") + "|" + strings.Join(gateways, " "); got != "USER_UPSERTED|1|"+dmlPeer {
					t.Fatalf("user row = %q", got)
				}
			}
		})
	}
	t.Run("the shipped trigger text is untouched", func(t *testing.T) {
		staged := dmlStage(t, dmlMinimal(), dmlScenario{linked: 1, peer: dmlPeer, emit: 1})
		path := dmlCopy(t, staged)
		if err := dmlApply(dmlRuntime(t, path), dmlGateway); err != nil {
			t.Fatal(err)
		}
		const triggers = "SELECT group_concat(name || ':' || sql, char(10)) FROM (SELECT name, sql FROM sqlite_master WHERE type = 'trigger' ORDER BY name)"
		if dmlOne(t, staged, triggers) != dmlOne(t, path, triggers) {
			t.Fatal("the run changed a trigger")
		}
		if got := dmlOne(t, path, "SELECT count(*) FROM sqlite_master"); got != dmlOne(t, staged, "SELECT count(*) FROM sqlite_master") {
			t.Fatalf("the run changed the catalog: %s objects", got)
		}
	})
}

func TestBootDMLRepeatAndCollision(t *testing.T) {
	t.Run("a second run keeps published UUIDs and emits nothing new", func(t *testing.T) {
		sc := dmlScenario{linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway}
		path := dmlStage(t, dmlMinimal(), sc)
		db := dmlRuntime(t, path)
		if err := dmlApply(db, sc.input); err != nil {
			t.Fatal(err)
		}
		first := dmlSnapshot(t, path)
		if len(first["sync_outbox"]) != 9 {
			t.Fatalf("first run wrote %d outbox rows, want the 9 of the linked sequence", len(first["sync_outbox"]))
		}
		if err := dmlApply(db, sc.input); err != nil {
			t.Fatalf("second run: %v", err)
		}
		// The unconditional dendro mirrors match the device again and rewrite its
		// own values; the device trigger ignores those columns, so the second run
		// leaves every table, outbox and dirty key included, exactly as it was.
		requireSame(t, "the state after the second run", first, dmlSnapshot(t, path))
	})
	t.Run("repeated NULL-gateway fills and a no-EUI event stay stable", func(t *testing.T) {
		sc := dmlScenario{linked: -1, input: ""}
		path := dmlStage(t, dmlRich(), sc)
		db := dmlRuntime(t, path)
		if err := dmlApply(db, sc.input); err != nil {
			t.Fatal(err)
		}
		first := dmlSnapshot(t, path)
		if err := dmlApply(db, sc.input); err != nil {
			t.Fatalf("second run: %v", err)
		}
		requireSame(t, "the state after the second run", first, dmlSnapshot(t, path))
	})
	t.Run("an event UUID collision rolls back every earlier update and outbox row", func(t *testing.T) {
		sc := dmlScenario{linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway}
		fixture := append(dmlMinimal(),
			`INSERT INTO irrigation_events(id, user_id, irrigation_zone_id, action, created_at, event_uuid) VALUES (2,1,1,'OPEN','2026-03-01 00:00:00','irrig-`+dmlGateway+`-000000000000001')`)
		path := dmlStage(t, fixture, sc)
		before := dmlSnapshot(t, path)
		db := dmlRuntime(t, path)
		err := dmlApply(db, sc.input)
		var failure *BootDMLError
		if !errors.As(err, &failure) || failure.Phase != "update" || failure.Detail != "statement_20" || failure.Outcome != BootDMLRolledBack || failure.RollbackFailed || failure.RestoreFailed {
			t.Fatalf("collision returned %v, want update/statement_20 rolled_back", err)
		}
		if got := dmlSync(t, db); got != 1 {
			t.Fatalf("synchronous after the refusal = %d, want 1", got)
		}
		requireSame(t, "the database after the rolled-back run", before, dmlSnapshot(t, path))
		// A separately reopened, preflighted invocation succeeds once the
		// collision is gone.
		mutate(t, path, `UPDATE irrigation_events SET event_uuid = 'freed' WHERE id = 2`)
		if err := Preflight(context.Background(), path, pinnedReference(t)); err != nil {
			t.Fatalf("the refused database no longer preflights: %v", err)
		}
		if err := dmlApply(dmlRuntime(t, path), sc.input); err != nil {
			t.Fatalf("the retry on a reopened connection failed: %v", err)
		}
		if dmlOne(t, path, "SELECT event_uuid FROM irrigation_events WHERE id = 1") != "irrig-"+dmlGateway+"-000000000000001" {
			t.Fatal("the retry did not fill the event UUID")
		}
	})
}

// ---- faults ----

var errDMLSkip = errors.New("skip this statement")

const dmlCanary = "FAULT-CANARY-/secret/path"

// dmlFault wraps execBootSQL for one test. The hook sees every write; it may
// return errDMLSkip to run nothing and report success, or another error to
// fail the statement without running it.
func dmlFault(t *testing.T, hook func(ctx context.Context, conn *sql.Conn, query string) error) {
	t.Helper()
	original := execBootSQL
	execBootSQL = func(ctx context.Context, conn *sql.Conn, query string, args ...any) error {
		if err := hook(ctx, conn, query); err != nil {
			if errors.Is(err, errDMLSkip) {
				return nil
			}
			return err
		}
		return original(ctx, conn, query, args...)
	}
	t.Cleanup(func() { execBootSQL = original })
}

func dmlStatementIndex(query string) int {
	for i, s := range bootStatements {
		if s.sql == query {
			return i
		}
	}
	return -1
}

func wantBootError(t *testing.T, err error, phase, detail string, outcome BootDMLOutcome) *BootDMLError {
	t.Helper()
	var failure *BootDMLError
	if !errors.As(err, &failure) || failure.Phase != phase || failure.Detail != detail || failure.Outcome != outcome {
		t.Fatalf("error = %v, want %s/%s (%s)", err, phase, detail, outcome)
	}
	text := fmt.Sprintf("%v|%+v|%#v", err, err, err)
	for _, leak := range []string{dmlCanary, "UPDATE", "SELECT", "irrigation_", string(filepath.Separator) + "tmp"} {
		if strings.Contains(text, leak) {
			t.Fatalf("the refusal text leaks %q", leak)
		}
	}
	if errors.Unwrap(err) != nil {
		t.Fatal("the refusal exposes a cause")
	}
	return failure
}

func TestBootDMLFaultsAndOutcomes(t *testing.T) {
	sc := dmlScenario{linked: 1, peer: dmlPeer, emit: 1, input: dmlGateway}
	stage := func(t *testing.T) (path string, before dmlState) {
		t.Helper()
		path = dmlStage(t, dmlMinimal(), sc)
		return path, dmlSnapshot(t, path)
	}
	fault := errors.New(dmlCanary)

	t.Run("request and prepare refusals change nothing", func(t *testing.T) {
		path, before := stage(t)
		db := dmlRuntime(t, path)
		wantBootError(t, ApplyBootDML(context.Background(), nil, BootDMLRequest{}), "request", "connection", BootDMLNoChange)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		wantBootError(t, dmlApplyCtx(ctx, db, sc.input), "request", "context", BootDMLNoChange)
		off := dmlOpen(t, path, "rw", "foreign_keys(OFF)", "synchronous(NORMAL)")
		wantBootError(t, dmlApply(off, sc.input), "prepare", "foreign_keys", BootDMLNoChange)
		if dmlSync(t, db) != 1 || dmlSync(t, off) != 1 {
			t.Fatal("a prepare refusal changed the synchronous setting")
		}
		requireSame(t, "the database after the refusals", before, dmlSnapshot(t, path))
	})
	t.Run("a busy writer and a read-only database refuse without data changes", func(t *testing.T) {
		path, before := stage(t)
		holder := dmlOpen(t, path, "rw", "busy_timeout(100)")
		hold, err := holder.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hold.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = hold.ExecContext(context.Background(), "ROLLBACK")
			_ = hold.Close()
		}()
		db := dmlRuntime(t, path)
		wantBootError(t, dmlApply(db, sc.input), "begin", "refused", BootDMLNoChange)
		if dmlSync(t, db) != 1 {
			t.Fatal("the synchronous setting was not restored after the busy refusal")
		}
		if _, err := hold.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		hold.Close()
		readOnly := dmlOpen(t, path, "ro", "foreign_keys(ON)", "synchronous(NORMAL)")
		failure := wantBootError(t, dmlApply(readOnly, sc.input), "update", "statement_01", BootDMLRolledBack)
		if failure.RollbackFailed || failure.RestoreFailed || failure.CloseFailed || dmlSync(t, readOnly) != 1 {
			t.Fatal("the read-only refusal did not cleanly roll back and restore policy")
		}
		requireSame(t, "the database after the refusals", before, dmlSnapshot(t, path))
	})
	t.Run("a cancelled context during the statements rolls back and still restores", func(t *testing.T) {
		// The sequence runs on an uncancellable context and checks the caller's
		// between steps, so statement 7 still runs and statement 8 is refused.
		path, before := stage(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dmlFault(t, func(_ context.Context, _ *sql.Conn, query string) error {
			if dmlStatementIndex(query) == 6 {
				cancel()
			}
			return nil
		})
		db := dmlRuntime(t, path)
		wantBootError(t, dmlApplyCtx(ctx, db, sc.input), "update", "statement_08", BootDMLRolledBack)
		if dmlSync(t, db) != 1 {
			t.Fatal("the synchronous setting was not restored under the cleanup context")
		}
		requireSame(t, "the database after the cancelled run", before, dmlSnapshot(t, path))
	})
	t.Run("a later statement fails after earlier updates and outbox rows existed in the transaction", func(t *testing.T) {
		path, before := stage(t)
		var inside, uuids string
		dmlFault(t, func(ctx context.Context, conn *sql.Conn, query string) error {
			if dmlStatementIndex(query) != 19 {
				return nil
			}
			if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM sync_outbox").Scan(&inside); err != nil {
				return err
			}
			if err := conn.QueryRowContext(ctx, "SELECT user_uuid FROM users WHERE id = 1").Scan(&uuids); err != nil {
				return err
			}
			return fault
		})
		db := dmlRuntime(t, path)
		wantBootError(t, dmlApply(db, sc.input), "update", "statement_20", BootDMLRolledBack)
		if inside != "8" || !dmlHex32.MatchString(uuids) {
			t.Fatalf("before statement 20 the transaction held %s outbox rows and user UUID %q, want 8 and a new UUID", inside, uuids)
		}
		if dmlSync(t, db) != 1 {
			t.Fatal("the synchronous setting was not restored")
		}
		requireSame(t, "the database after the rolled-back run", before, dmlSnapshot(t, path))
	})
	t.Run("a postcheck violation rolls back", func(t *testing.T) {
		path, before := stage(t)
		dmlFault(t, func(_ context.Context, _ *sql.Conn, query string) error {
			if dmlStatementIndex(query) == 4 { // the zone UUID fill never runs
				return errDMLSkip
			}
			return nil
		})
		wantBootError(t, dmlApply(dmlRuntime(t, path), sc.input), "postcheck", "state", BootDMLRolledBack)
		requireSame(t, "the database after the refused postcheck", before, dmlSnapshot(t, path))
	})
	t.Run("a commit failure is uncertain even when the rollback succeeds", func(t *testing.T) {
		path, before := stage(t)
		dmlFault(t, func(_ context.Context, _ *sql.Conn, query string) error {
			if query == "COMMIT" {
				return fault
			}
			return nil
		})
		db := dmlRuntime(t, path)
		failure := wantBootError(t, dmlApply(db, sc.input), "commit", "failed", BootDMLUncertain)
		if failure.RollbackFailed || failure.RestoreFailed {
			t.Fatalf("flags = %+v, want a clean best-effort rollback and restore", failure)
		}
		if dmlSync(t, db) != 1 {
			t.Fatal("the synchronous setting was not restored")
		}
		requireSame(t, "the database after the failed commit and rollback", before, dmlSnapshot(t, path))
	})
	t.Run("a failing rollback after a failed commit and after a failed statement is uncertain", func(t *testing.T) {
		for _, c := range []struct{ name, phase, detail string }{
			{"COMMIT", "commit", "failed"},
			{"statement", "update", "statement_04"},
		} {
			t.Run(c.name, func(t *testing.T) {
				path, _ := stage(t)
				dmlFault(t, func(_ context.Context, _ *sql.Conn, query string) error {
					if query == "ROLLBACK" || query == c.name || (c.name == "statement" && dmlStatementIndex(query) == 3) {
						return fault
					}
					return nil
				})
				db := dmlRuntime(t, path)
				failure := wantBootError(t, dmlApply(db, sc.input), c.phase, c.detail, BootDMLUncertain)
				if !failure.RollbackFailed {
					t.Fatal("RollbackFailed is not set")
				}
				db.Close() // disposing the connection rolls the open transaction back
			})
		}
	})
	t.Run("a restore failure after a successful commit is committed and holds startup", func(t *testing.T) {
		path, _ := stage(t)
		dmlFault(t, func(_ context.Context, _ *sql.Conn, query string) error {
			if query == "PRAGMA synchronous = 1" {
				return fault
			}
			return nil
		})
		failure := wantBootError(t, dmlApply(dmlRuntime(t, path), sc.input), "restore", "synchronous", BootDMLCommitted)
		if !failure.RestoreFailed || failure.RollbackFailed {
			t.Fatalf("flags = %+v, want only RestoreFailed", failure)
		}
		if got := dmlOne(t, path, "SELECT count(*) FROM sync_outbox"); got != "9" {
			t.Fatalf("a committed run left %s outbox rows, want 9", got)
		}
	})
	t.Run("each prior synchronous policy is restored", func(t *testing.T) {
		for name, want := range map[string]int{"OFF": 0, "NORMAL": 1, "FULL": 2, "EXTRA": 3} {
			path, _ := stage(t)
			db := dmlOpen(t, path, "rw", "foreign_keys(ON)", "busy_timeout(100)", "synchronous("+name+")")
			if err := dmlApply(db, sc.input); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := dmlSync(t, db); got != want {
				t.Fatalf("prior %s: synchronous after the run = %d, want %d", name, got, want)
			}
		}
	})
	t.Run("a committed run leaves the catalog and ledger as the reference has them", func(t *testing.T) {
		path, _ := stage(t)
		if err := dmlApply(dmlRuntime(t, path), sc.input); err != nil {
			t.Fatal(err)
		}
		if err := Preflight(context.Background(), path, pinnedReference(t)); err != nil {
			t.Fatalf("preflight after the run: %v", err)
		}
	})
}
