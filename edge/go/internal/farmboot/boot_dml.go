package farmboot

import (
	"context"
	"database/sql"
	"fmt"

	"osi-edge/internal/jsvalue"
)

// This file is the data half of the frozen boot node "Sync Init Schema +
// Triggers" (edge/boot/sync-init-fn.generated.json, decoded body SHA-256
// fc95ee3765f262acda8d06cfd2d20a8f35094bf65567e425ca631665fb41453e): the twenty
// reachable UPDATE statements, in the node's order, run in one transaction on
// the one connection the caller owns, under the triggers the staged database
// already has. Schema DDL, trigger replacement, the guarded devices rebuild,
// the devices_old repair and the swallowed statement errors are not part of
// it. The linked_users bootstrap INSERT (source line 149) is not ported because
// the supported catalog has no such table.
//
// It authorises nothing: the gateway value is taken as the caller gives it and
// does not establish an identity.

// BootDMLOutcome says what is known about the data after a refusal.
type BootDMLOutcome string

const (
	// BootDMLNoChange: nothing was written.
	BootDMLNoChange BootDMLOutcome = "no_change"
	// BootDMLRolledBack: the transaction was rolled back and the rollback succeeded.
	BootDMLRolledBack BootDMLOutcome = "rolled_back"
	// BootDMLUncertain: a commit failed, or a rollback failed; the data may or
	// may not have been written. The caller must dispose of the connection and
	// start over from a new strict preflight.
	BootDMLUncertain BootDMLOutcome = "uncertain"
	// BootDMLCommitted: the data was committed; only cleanup failed.
	BootDMLCommitted BootDMLOutcome = "committed"
)

// BootDMLRequest carries the one input the statements take. GatewayEUI is
// normalised as the source does (ECMAScript trim, upper case, sixteen hex
// digits, otherwise SQL NULL).
type BootDMLRequest struct {
	GatewayEUI string
}

// BootDMLError is a fixed-word refusal: a phase, a detail, what is known about
// the data and which cleanup steps failed. It carries no SQL, path, row value
// or underlying error text and has no cause to unwrap.
type BootDMLError struct {
	Phase          string
	Detail         string
	Outcome        BootDMLOutcome
	RollbackFailed bool
	RestoreFailed  bool
	CloseFailed    bool
}

func (e *BootDMLError) Error() string {
	return "farm boot data update refused: " + e.Phase + "/" + e.Detail + " (" + string(e.Outcome) + ")"
}

func bootRefuse(phase, detail string, outcome BootDMLOutcome) *BootDMLError {
	return &BootDMLError{Phase: phase, Detail: detail, Outcome: outcome}
}

type bootStatement struct {
	sql     string
	gateway bool // takes the normalised gateway as its one parameter
}

// bootStatements are the source statements verbatim, in order, with the two
// gateway assignments parameterised (the source splices a quoted literal or
// NULL there). The comment on each is its line in the decoded body.
var bootStatements = [...]bootStatement{
	// sync-init-fn line 76
	{sql: `UPDATE users SET user_uuid = lower(hex(randomblob(16))) WHERE user_uuid IS NULL OR user_uuid = ''`},
	// sync-init-fn line 77
	{sql: `UPDATE users SET server_offline_verifier_version = 0 WHERE server_offline_verifier_version IS NULL`},
	// sync-init-fn line 78
	{sql: `UPDATE users SET last_auth_sync_status = 'up_to_date' WHERE auth_mode = 'server' AND server_offline_verifier IS NOT NULL AND trim(server_offline_verifier) <> '' AND COALESCE(server_offline_verifier_version, 0) >= 1 AND (last_auth_sync_status IS NULL OR last_auth_sync_status = '')`},
	// sync-init-fn line 79
	{sql: `UPDATE users SET last_auth_sync_status = 'repair_required' WHERE auth_mode = 'server' AND (server_offline_verifier IS NULL OR trim(server_offline_verifier) = '' OR COALESCE(server_offline_verifier_version, 0) <= 0) AND (last_auth_sync_status IS NULL OR last_auth_sync_status = '' OR last_auth_sync_status = 'up_to_date')`},
	// sync-init-fn line 89
	{sql: `UPDATE irrigation_zones SET zone_uuid = lower(hex(randomblob(16))) WHERE zone_uuid IS NULL OR zone_uuid = ''`},
	// sync-init-fn line 90
	{sql: `UPDATE irrigation_zones SET gateway_device_eui = ? WHERE gateway_device_eui IS NULL OR gateway_device_eui = ''`, gateway: true},
	// sync-init-fn line 91
	{sql: `UPDATE irrigation_zones SET sync_version = 1 WHERE COALESCE(sync_version,0) = 0`},
	// sync-init-fn line 92
	{sql: `UPDATE irrigation_zones SET scheduling_mode = 'local' WHERE scheduling_mode IS NULL OR scheduling_mode = ''`},
	// sync-init-fn line 93
	{sql: `UPDATE irrigation_zones SET prediction_card_enabled = 0 WHERE prediction_card_enabled IS NULL`},
	// sync-init-fn line 118
	{sql: `UPDATE devices SET gateway_device_eui = ? WHERE gateway_device_eui IS NULL OR gateway_device_eui = ''`, gateway: true},
	// sync-init-fn line 119
	{sql: `UPDATE devices SET sync_version = 1 WHERE COALESCE(sync_version,0) = 0`},
	// sync-init-fn line 120
	{sql: `UPDATE devices SET soil_moisture_probe_depths_configured = 0 WHERE soil_moisture_probe_depths_configured IS NULL`},
	// sync-init-fn line 121
	{sql: `UPDATE devices SET dendro_ratio_at_retracted = CASE WHEN COALESCE(dendro_invert_direction, 0) = 1 THEN dendro_ratio_span ELSE dendro_ratio_zero END WHERE dendro_ratio_at_retracted IS NULL AND dendro_ratio_zero IS NOT NULL AND dendro_ratio_span IS NOT NULL`},
	// sync-init-fn line 122
	{sql: `UPDATE devices SET dendro_ratio_at_extended = CASE WHEN COALESCE(dendro_invert_direction, 0) = 1 THEN dendro_ratio_zero ELSE dendro_ratio_span END WHERE dendro_ratio_at_extended IS NULL AND dendro_ratio_zero IS NOT NULL AND dendro_ratio_span IS NOT NULL`},
	// sync-init-fn line 123
	{sql: `UPDATE devices SET dendro_ratio_zero = dendro_ratio_at_retracted WHERE dendro_ratio_at_retracted IS NOT NULL`},
	// sync-init-fn line 124
	{sql: `UPDATE devices SET dendro_ratio_span = dendro_ratio_at_extended WHERE dendro_ratio_at_extended IS NOT NULL`},
	// sync-init-fn line 125
	{sql: `UPDATE devices SET dendro_baseline_position_mm = NULL, dendro_baseline_mode_used = NULL, dendro_baseline_calibration_signature = NULL, dendro_baseline_pending = 1 WHERE dendro_baseline_calibration_signature LIKE '%|%|%|%' AND dendro_ratio_at_retracted IS NOT NULL AND dendro_ratio_at_extended IS NOT NULL`},
	// sync-init-fn line 130
	{sql: `UPDATE irrigation_schedules SET sync_version = 1 WHERE COALESCE(sync_version,0) = 0`},
	// sync-init-fn line 131
	{sql: `UPDATE irrigation_schedules SET response_mode = 'proportional' WHERE response_mode IS NULL OR response_mode = ''`},
	// sync-init-fn line 150
	{sql: `UPDATE irrigation_events SET event_uuid = 'irrig-' || COALESCE( NULLIF(trim((SELECT gateway_device_eui FROM irrigation_zones WHERE irrigation_zones.id = irrigation_events.irrigation_zone_id AND deleted_at IS NULL)), ''), NULLIF(trim((SELECT gateway_device_eui FROM sync_link_state WHERE peer_node = 'cloud')), '') ) || '-' || printf('%015d', id) WHERE (event_uuid IS NULL OR event_uuid = '') AND COALESCE( NULLIF(trim((SELECT gateway_device_eui FROM irrigation_zones WHERE irrigation_zones.id = irrigation_events.irrigation_zone_id AND deleted_at IS NULL)), ''), NULLIF(trim((SELECT gateway_device_eui FROM sync_link_state WHERE peer_node = 'cloud')), '') ) IS NOT NULL;`},
}

// bootPostcheck is the intended state after the statements: no row still
// violates a single-boot invariant. Later mirrors can make an earlier fill
// predicate match for the next boot; a partial dendro row is therefore valid.
// The two gateway fills are checked only when a
// gateway was bound; with none, the source leaves those columns NULL on every
// boot by design. An event with no zone and no peer gateway keeps no event
// UUID, which its own predicate already allows. It returns 1 on a violation.
const bootPostcheck = `WITH g(eui) AS (SELECT ?)
SELECT
  EXISTS (SELECT 1 FROM users WHERE user_uuid IS NULL OR user_uuid = '')
  OR EXISTS (SELECT 1 FROM users WHERE server_offline_verifier_version IS NULL)
  OR EXISTS (SELECT 1 FROM users WHERE auth_mode = 'server' AND server_offline_verifier IS NOT NULL AND trim(server_offline_verifier) <> '' AND COALESCE(server_offline_verifier_version, 0) >= 1 AND (last_auth_sync_status IS NULL OR last_auth_sync_status = ''))
  OR EXISTS (SELECT 1 FROM users WHERE auth_mode = 'server' AND (server_offline_verifier IS NULL OR trim(server_offline_verifier) = '' OR COALESCE(server_offline_verifier_version, 0) <= 0) AND (last_auth_sync_status IS NULL OR last_auth_sync_status = '' OR last_auth_sync_status = 'up_to_date'))
  OR EXISTS (SELECT 1 FROM irrigation_zones WHERE zone_uuid IS NULL OR zone_uuid = '')
  OR EXISTS (SELECT 1 FROM irrigation_zones WHERE (gateway_device_eui IS NULL OR gateway_device_eui = '') AND (SELECT eui FROM g) IS NOT NULL)
  OR EXISTS (SELECT 1 FROM irrigation_zones WHERE COALESCE(sync_version,0) = 0)
  OR EXISTS (SELECT 1 FROM irrigation_zones WHERE scheduling_mode IS NULL OR scheduling_mode = '')
  OR EXISTS (SELECT 1 FROM irrigation_zones WHERE prediction_card_enabled IS NULL)
  OR EXISTS (SELECT 1 FROM devices WHERE (gateway_device_eui IS NULL OR gateway_device_eui = '') AND (SELECT eui FROM g) IS NOT NULL)
  OR EXISTS (SELECT 1 FROM devices WHERE COALESCE(sync_version,0) = 0)
  OR EXISTS (SELECT 1 FROM devices WHERE soil_moisture_probe_depths_configured IS NULL)
  OR EXISTS (SELECT 1 FROM devices WHERE dendro_ratio_at_retracted IS NULL AND dendro_ratio_at_extended IS NULL AND dendro_ratio_zero IS NOT NULL AND dendro_ratio_span IS NOT NULL)
  OR EXISTS (SELECT 1 FROM devices WHERE dendro_ratio_at_retracted IS NOT NULL AND dendro_ratio_zero IS NOT dendro_ratio_at_retracted)
  OR EXISTS (SELECT 1 FROM devices WHERE dendro_ratio_at_extended IS NOT NULL AND dendro_ratio_span IS NOT dendro_ratio_at_extended)
  OR EXISTS (SELECT 1 FROM devices WHERE dendro_baseline_calibration_signature LIKE '%|%|%|%' AND dendro_ratio_at_retracted IS NOT NULL AND dendro_ratio_at_extended IS NOT NULL)
  OR EXISTS (SELECT 1 FROM irrigation_schedules WHERE COALESCE(sync_version,0) = 0)
  OR EXISTS (SELECT 1 FROM irrigation_schedules WHERE response_mode IS NULL OR response_mode = '')
  OR EXISTS (SELECT 1 FROM irrigation_events WHERE (event_uuid IS NULL OR event_uuid = '') AND COALESCE(NULLIF(trim((SELECT gateway_device_eui FROM irrigation_zones WHERE irrigation_zones.id = irrigation_events.irrigation_zone_id AND deleted_at IS NULL)), ''), NULLIF(trim((SELECT gateway_device_eui FROM sync_link_state WHERE peer_node = 'cloud')), '')) IS NOT NULL)`

// execBootSQL runs every write of the sequence, so one test seam can fail any
// of them.
var execBootSQL = func(ctx context.Context, conn *sql.Conn, query string, args ...any) error {
	_, err := conn.ExecContext(ctx, query, args...)
	return err
}

// bootGateway is the source's gateway normalisation: ECMAScript trim, ASCII
// upper case, exactly sixteen hex digits, otherwise NULL (nil).
func bootGateway(raw string) any {
	g := []byte(jsvalue.Trim(raw))
	if len(g) != 16 {
		return nil
	}
	for i, c := range g {
		if c >= 'a' && c <= 'f' {
			c -= 'a' - 'A'
			g[i] = c
		}
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
			return nil
		}
	}
	return string(g)
}

// ApplyBootDML runs the twenty statements on conn, which the caller owns and
// has opened with foreign_keys ON, outside any transaction. In order: read the
// synchronous setting, set FULL, BEGIN IMMEDIATE, the statements, the
// postcheck, COMMIT, then restore the prior setting (the setting cannot change
// inside a transaction, so every exit restores after the transaction ended).
// It never closes conn.
//
// Cancellation is honoured before the sequence starts and between its steps,
// never inside one: modernc.org/sqlite v1.29.0 skips a statement without an
// error when its context is already cancelled (stmt.exec stops looping once
// its interrupt flag is set), which would let a COMMIT or BEGIN silently not
// run. The whole sequence therefore runs on a context that is not cancelled.
//
// A statement or postcheck failure with a successful ROLLBACK is rolled_back.
// A failed ROLLBACK, and any COMMIT failure even if a best-effort ROLLBACK then
// succeeds, is uncertain. A restore failure after a successful COMMIT is
// committed with RestoreFailed. The caller must treat every error as holding
// startup and must dispose of the connection.
func ApplyBootDML(ctx context.Context, conn *sql.Conn, req BootDMLRequest) error {
	if conn == nil {
		return bootRefuse("request", "connection", BootDMLNoChange)
	}
	if ctx.Err() != nil {
		return bootRefuse("request", "context", BootDMLNoChange)
	}
	gateway := bootGateway(req.GatewayEUI)
	work := context.WithoutCancel(ctx)

	var foreignKeys int
	if err := conn.QueryRowContext(work, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		return bootRefuse("prepare", "foreign_keys", BootDMLNoChange)
	}
	var prior int
	if err := conn.QueryRowContext(work, "PRAGMA synchronous").Scan(&prior); err != nil || prior < 0 || prior > 3 {
		return bootRefuse("prepare", "synchronous", BootDMLNoChange)
	}
	restore := func() bool { // reports a failure
		return execBootSQL(work, conn, fmt.Sprintf("PRAGMA synchronous = %d", prior)) != nil
	}
	fail := func(phase, detail string, outcome BootDMLOutcome, rollbackFailed bool) error {
		e := bootRefuse(phase, detail, outcome)
		e.RollbackFailed = rollbackFailed
		e.RestoreFailed = restore()
		return e
	}
	abort := func(phase, detail string) error {
		if execBootSQL(work, conn, "ROLLBACK") != nil {
			return fail(phase, detail, BootDMLUncertain, true)
		}
		return fail(phase, detail, BootDMLRolledBack, false)
	}

	if err := execBootSQL(work, conn, "PRAGMA synchronous = 2"); err != nil {
		return fail("prepare", "synchronous", BootDMLNoChange, false)
	}
	if ctx.Err() != nil {
		return fail("begin", "canceled", BootDMLNoChange, false)
	}
	if err := execBootSQL(work, conn, "BEGIN IMMEDIATE"); err != nil {
		return fail("begin", "refused", BootDMLNoChange, false)
	}
	for i, statement := range bootStatements {
		detail := fmt.Sprintf("statement_%02d", i+1)
		if ctx.Err() != nil {
			return abort("update", detail)
		}
		var args []any
		if statement.gateway {
			args = []any{gateway}
		}
		if err := execBootSQL(work, conn, statement.sql, args...); err != nil {
			return abort("update", detail)
		}
	}
	var violated int
	if err := conn.QueryRowContext(work, bootPostcheck, gateway).Scan(&violated); err != nil {
		return abort("postcheck", "query")
	}
	if violated != 0 {
		return abort("postcheck", "state")
	}
	if ctx.Err() != nil {
		return abort("commit", "canceled")
	}
	if err := execBootSQL(work, conn, "COMMIT"); err != nil {
		rollbackFailed := execBootSQL(work, conn, "ROLLBACK") != nil
		return fail("commit", "failed", BootDMLUncertain, rollbackFailed)
	}
	if restore() {
		e := bootRefuse("restore", "synchronous", BootDMLCommitted)
		e.RestoreFailed = true
		return e
	}
	return nil
}
