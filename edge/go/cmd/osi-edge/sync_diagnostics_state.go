package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"time"

	"osi-edge/internal/jsvalue"
)

// Object.keys(TABLE_DEFINITIONS) in osi-history-sync-helper, including zeros.
var diagnosticTables = []string{"radio_uplinks", "device_data", "chameleon_readings", "dendrometer_readings", "dendrometer_daily", "zone_daily_environment", "zone_daily_recommendations", "irrigation_events", "valve_actuation_expectations", "tensiomark_observations"}

func diagnosticCounts(ctx context.Context, db farmReadQueries, query string) (jsvalue.Value, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var table string
		var count int64
		if err := rows.Scan(&table, &count); err != nil {
			return jsvalue.Value{}, err
		}
		counts[table] = count
	}
	var fields []jsvalue.Field
	for _, table := range diagnosticTables {
		fields = append(fields, jsvalue.Property(table, jsvalue.Num(float64(counts[table]))))
	}
	return jsvalue.Obj(fields...), rows.Err()
}

func diagnosticInstallation(ctx context.Context, db farmReadQueries) (jsvalue.Value, error) {
	var id, eui, previous, state, operation, started, reconciled storedValue
	err := db.QueryRowContext(ctx, `SELECT installation_uuid,current_gateway_device_eui,previous_gateway_device_euis_json,
 recovery_state,recovery_operation_uuid,restore_started_at,reconciled_at FROM installation_identity WHERE singleton_id=1`).Scan(&id, &eui, &previous, &state, &operation, &started, &reconciled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, err
	}
	history, err := jsvalue.Parse([]byte(previous.orString("[]")))
	if err != nil || history.Kind != jsvalue.Array {
		history = jsvalue.Arr()
	}
	return jsvalue.Obj(
		jsvalue.Property("installationUuid", id.orNull()),
		jsvalue.Property("currentGatewayDeviceEui", eui.orNull()),
		jsvalue.Property("previousGatewayDeviceEuis", history),
		jsvalue.Property("recoveryState", jsvalue.Str(state.orString("BLOCKED"))),
		jsvalue.Property("recoveryOperationUuid", operation.orNull()),
		jsvalue.Property("restoreStartedAt", started.orNull()),
		jsvalue.Property("reconciledAt", reconciled.orNull())), nil
}

var accountRestartFile = regexp.MustCompile(`^account_(link|unlink)-.+\.json$`)

// Inspect only the handoff markers, in publication order. Do not consume a
// request, parse credentials or use a candidate EUI from the daemon cache.
func diagnosticRestartPending() bool {
	if _, err := os.Stat(imagePath("/data/db/osi-account-link-config.json")); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	requests, err := os.ReadDir(imagePath("/var/run/osi-node-red-restart-requests"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return true
	}
	for _, entry := range requests {
		if accountRestartFile.MatchString(entry.Name()) {
			return true
		}
	}
	_, err = os.Stat(imagePath(statsRestartPath))
	return !errors.Is(err, os.ErrNotExist)
}

var diagnosticNonHex = regexp.MustCompile("[^0-9a-fA-F]")

func diagnosticEUI(raw string) jsvalue.Value {
	eui := jsvalue.Upper(diagnosticNonHex.ReplaceAllString(raw, ""))
	if len(eui) == 12 {
		eui = eui[:6] + "FFFE" + eui[6:]
	}
	if len(eui) != 16 || eui == "0101010101010101" {
		return jsvalue.Nil()
	}
	return jsvalue.Str(eui)
}

func diagnosticGateway() jsvalue.Value {
	return jsvalue.Obj(
		jsvalue.Property("currentEui", diagnosticEUI(os.Getenv("DEVICE_EUI"))),
		jsvalue.Property("restartPending", jsvalue.Bool(diagnosticRestartPending())),
		jsvalue.Property("source", storedOf(jsvalue.Trim(os.Getenv("DEVICE_EUI_SOURCE"))).orNull()),
		jsvalue.Property("confidence", storedOf(jsvalue.Lower(jsvalue.Trim(os.Getenv("DEVICE_EUI_CONFIDENCE")))).orNull()),
		jsvalue.Property("lastVerifiedAt", storedOf(jsvalue.Trim(os.Getenv("DEVICE_EUI_LAST_VERIFIED_AT"))).orNull()),
		jsvalue.Property("linkGatewayDeviceEui", diagnosticEUI(os.Getenv("LINK_GATEWAY_DEVICE_EUI"))),
		jsvalue.Property("migrationPending", jsvalue.Bool(false)),
		jsvalue.Property("migrationInProgress", jsvalue.Bool(false)),
		jsvalue.Property("migrationPaused", jsvalue.Bool(false)),
		jsvalue.Property("previousGatewayDeviceEuis", jsvalue.Arr()),
		jsvalue.Property("lastMigratedFrom", jsvalue.Nil()),
		jsvalue.Property("lastMigratedTo", jsvalue.Nil()),
		jsvalue.Property("lastMigrationResult", jsvalue.Nil()))
}

func (db *farmDB) syncDiagnosticState(ctx context.Context, now time.Time, user diagnosticUser) (jsvalue.Value, error) {
	runtime, err := db.readSyncRuntimeStatus(ctx, now)
	if err != nil {
		return jsvalue.Value{}, err
	}
	installation, err := diagnosticInstallation(ctx, db)
	if err != nil {
		return jsvalue.Value{}, err
	}
	pending, err := diagnosticCounts(ctx, db, `SELECT table_name,count(*) FROM sync_history_dirty_keys INDEXED BY idx_sync_history_pending
 WHERE peer_node='cloud' AND change_kind='repair' AND status='pending' GROUP BY table_name`)
	if err != nil {
		return jsvalue.Value{}, err
	}
	unresolved, err := diagnosticCounts(ctx, db, `SELECT table_name,count(*) FROM sync_history_quarantine INDEXED BY idx_sync_history_repair_unresolved
 WHERE peer_node='cloud' AND reason='manifest_repair_exhausted' GROUP BY table_name`)
	if err != nil {
		return jsvalue.Value{}, err
	}
	raw, err := json.Marshal(runtime.dbHealth)
	if err != nil {
		return jsvalue.Value{}, err
	}
	health, err := jsvalue.Parse(raw)
	if err != nil {
		return jsvalue.Value{}, err
	}
	fields := []jsvalue.Field{
		jsvalue.Property("historyRepairPendingByTable", pending),
		jsvalue.Property("historyRepairUnresolvedByTable", unresolved)}
	outbox := jsvalue.Obj(runtime.outbox...)
	rejection := outbox.Get("lastRejection")
	if rejection.Kind == jsvalue.Object {
		for _, key := range []string{"op", "reason"} {
			field := rejection.Get(key)
			if field.Kind == jsvalue.String {
				value := storedOf(field.MustString())
				if err := protectDiagnosticError(ctx, db, &value); err != nil {
					return jsvalue.Value{}, err
				}
				rejection.Set(jsvalue.Property(key, value.orNull()))
			} else if field.Truthy() {
				rejection.Set(jsvalue.Property(key, jsvalue.Str("[redacted]")))
			}
		}
		outbox.Set(jsvalue.Property("lastRejection", rejection))
	}
	fields = append(fields, outbox.Fields...)
	// Delivery, poll and migration fields belong to flow sync_state: the
	// node's empty-state defaults here, the cloud timers' state laid over
	// them by the handler (cloudJobs.diagnostics).
	fields = append(fields,
		jsvalue.Property("lastOutboxDeliverySuccessAt", jsvalue.Nil()),
		jsvalue.Property("lastOutboxBatchCount", jsvalue.Num(0)),
		jsvalue.Property("lastPendingCommandPollSuccessAt", jsvalue.Nil()),
		jsvalue.Property("lastPendingCommandCount", jsvalue.Num(0)),
		jsvalue.Property("lastError", jsvalue.Nil()),
		jsvalue.Property("gatewayIdentity", diagnosticGateway()),
		jsvalue.Property("installationIdentity", installation),
		jsvalue.Property("linkedAuthPackageValid", jsvalue.Bool(user.valid)),
		jsvalue.Property("linkedAuthRepairRequired", jsvalue.Bool(user.repair)),
		jsvalue.Property("linkedAuthStatus", user.syncAuth()),
		jsvalue.Property("migrationCandidateSources", jsvalue.Arr()),
		jsvalue.Property("rejectedMigrationCandidates", jsvalue.Arr()),
		jsvalue.Property("dbHealth", health),
		jsvalue.Property("updatedAt", jsvalue.Nil()))
	return jsvalue.Obj(fields...), nil
}
