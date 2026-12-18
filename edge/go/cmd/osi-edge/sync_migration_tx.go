package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

// The flow normalizes candidates but compares the stored EUI literally
// in SQL. Historical tombstones and unrelated gateways keep their keys.
func migrateGatewayTx(ctx context.Context, tx *farmConn, current string, old jsvalue.Value, at string) error {
	args := migrationArgs(old)
	in := "(" + journalPlaceholders(len(args)) + ")"
	for _, table := range []string{"irrigation_zones", "devices"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET gateway_device_eui=? WHERE deleted_at IS NULL AND gateway_device_eui IN "+in, append([]any{current}, args...)...); err != nil {
			return err
		}
	}
	if err := mergeGatewayLocation(ctx, tx, current, append(args, current), at); err != nil {
		return err
	}
	events, err := queryValues(ctx, tx, `SELECT event_uuid,aggregate_type,aggregate_key,payload_json FROM sync_outbox
 WHERE delivered_at IS NULL AND rejected_at IS NULL AND gateway_device_eui IN `+in+" ORDER BY occurred_at ASC", args...)
	if err != nil {
		return err
	}
	replace := map[string]bool{}
	for _, v := range old.List {
		replace[v.MustString()] = true
	}
	for _, event := range events {
		id := event.Get("event_uuid").MustString()
		payload, err := jsvalue.Parse([]byte(event.Get("payload_json").MustString()))
		if err != nil {
			return fmt.Errorf("Malformed sync_outbox payload_json for %s", id)
		}
		if payload.Kind != jsvalue.Object {
			return fmt.Errorf("sync_outbox payload_json must be an object for %s", id)
		}
		rewriteMigrationFields(payload, replace, current)
		raw, err := jsvalue.Stringify(payload)
		if err != nil {
			return err
		}
		key := event.Get("aggregate_key").MustString()
		if upperTrim(event.Get("aggregate_type").MustString()) == "GATEWAY_LOCATION" && replace[diagnosticEUI(key).MustString()] {
			key = current
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sync_outbox SET gateway_device_eui=?,aggregate_key=?,payload_json=? WHERE event_uuid=?", current, key, string(raw), id); err != nil {
			return err
		}
	}
	return nil
}

func rewriteMigrationFields(v jsvalue.Value, replace map[string]bool, current string) {
	for i := range v.Fields {
		f := &v.Fields[i]
		key := string(utf16.Decode(f.Key))
		if f.Value.Kind == jsvalue.String && (key == "gateway_device_eui" || key == "gatewayDeviceEui") {
			if replace[diagnosticEUI(f.Value.MustString()).MustString()] {
				f.Value = jsvalue.Str(current)
			}
		} else {
			rewriteMigrationFields(f.Value, replace, current)
		}
	}
	for _, item := range v.List {
		rewriteMigrationFields(item, replace, current)
	}
}

func mergeGatewayLocation(ctx context.Context, tx *farmConn, current string, keys []any, at string) error {
	const fields = `latitude,longitude,altitude_m,accuracy_m,hdop,satellites,fix_mode,status,source,native_concentratord_status,chirpstack_mirror_status,last_fix_at,last_good_fix_at,sync_version,updated_at`
	where := " WHERE gateway_device_eui IN (" + journalPlaceholders(len(keys)) + ")"
	// Preserve SQLite NULLs and the winning row's sync_version. A location
	// alone cannot nominate a predecessor.
	var latitude, longitude, altitude, accuracy, hdop, satellites, fix, native, mirror, last, good any
	var status, source, updated string
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT "+fields+" FROM gateway_locations"+where+" ORDER BY updated_at DESC LIMIT 1", keys...).Scan(&latitude, &longitude, &altitude, &accuracy, &hdop, &satellites, &fix, &status, &source, &native, &mirror, &last, &good, &version, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status == "" {
		status = "no_fix"
	}
	if source == "" {
		source = "gpsd"
	}
	if updated == "" {
		updated = at
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM gateway_locations"+where, keys...); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO gateway_locations(gateway_device_eui,"+fields+") VALUES ("+journalPlaceholders(16)+")", current, latitude, longitude, altitude, accuracy, hdop, satellites, fix, status, source, native, mirror, last, good, version, updated)
	return err
}
