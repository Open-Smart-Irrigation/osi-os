package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

func init() {
	registerUplink("strega", (*backend).ingestSTREGA)
}

func (b *backend) ingestSTREGA(ctx context.Context, uplink ingest.Uplink) error {
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return err
	}
	info := event.Get("deviceInfo")
	app := envValveValue("CHIRPSTACK_APP_FIELD_TESTER")
	if app != "" && strings.EqualFold(app, jsvalue.Trim(info.Get("applicationId").OrEmpty().ToString())) {
		return nil
	}
	profile := jsvalue.Trim(info.Get("deviceProfileId").OrEmpty().ToString())
	name := strings.ToUpper(info.Get("deviceProfileName").OrEmpty().ToString())
	strega, gen2 := envValveValue("CHIRPSTACK_PROFILE_STREGA"), envValveValue("CHIRPSTACK_PROFILE_STREGA_GEN2")
	if !strings.Contains(name, "STREGA") && (profile == "" || (profile != strega && profile != gen2)) {
		return nil
	}
	eui := strings.ToUpper(jsvalue.Trim(info.Get("devEui").OrEmpty().ToString()))
	decoded := event.Get("object")
	// The cassette carries decoded Gen1 status reports. Schedule and clock
	// ACKs and raw Gen2 frames take their own paths in the oracle.
	if eui == "" || len(decoded.Fields) == 0 || strings.Contains(name, "GEN2") || gen2 != "" && profile == gen2 {
		return nil
	}
	state := ""
	bit := decoded.Get("Valve")
	if bit.Kind == jsvalue.Undefined || bit.Kind == jsvalue.Null {
		bit = decoded.Get("Actuator")
	}
	switch jsvalue.Trim(bit.ToString()) {
	case "1":
		state = "OPEN"
	case "0":
		state = "CLOSED"
	}

	report := makeValveReport(event, uplink.Received)
	temp, humidity, battery := valveEnvironment(decoded)
	b.writes.RLock()
	defer b.writes.RUnlock()
	valveWriter.Lock()
	defer valveWriter.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind string
	err = tx.QueryRowContext(ctx, "SELECT type_id FROM devices WHERE deveui=? AND deleted_at IS NULL", eui).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && kind != valveType) {
		return nil
	}
	if err != nil {
		return err
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO device_data(deveui, recorded_at, ambient_temperature, relative_humidity, bat_pct, uplink_key)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING`,
		eui, report.recordedAt, temp, humidity, battery, report.key)
	if err != nil {
		return err
	}
	count, err := inserted.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	if state != "" && !report.at.IsZero() && !report.at.After(time.Now()) {
		if err := recordValveObservation(ctx, tx, eui, state, report); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func envValveValue(key string) string {
	return jsvalue.Trim(os.Getenv(key))
}

type valveReport struct {
	at         time.Time
	recordedAt string
	identity   jsvalue.Value
	key        any
}

func makeValveReport(event jsvalue.Value, received time.Time) valveReport {
	report := valveReport{recordedAt: valveISO(received)}
	raw := event.Get("time")
	if raw.Kind != jsvalue.Undefined && raw.Kind != jsvalue.Null {
		var err error
		report.at, err = time.Parse(time.RFC3339Nano, raw.ToString())
		if err == nil {
			report.recordedAt = valveISO(report.at)
		}
		raw = jsvalue.Str(raw.ToString())
	} else {
		raw = jsvalue.Nil()
	}
	id, count, port := event.Get("deduplicationId"), event.Get("fCnt"), event.Get("fPort")
	if !id.Truthy() {
		id = jsvalue.Nil()
	}
	if count.Kind == jsvalue.Undefined {
		count = jsvalue.Nil()
	}
	if port.Kind == jsvalue.Undefined {
		port = jsvalue.Nil()
	}
	report.identity = jsvalue.Obj(
		jsvalue.Property("deduplicationId", id),
		jsvalue.Property("fCnt", count),
		jsvalue.Property("fPort", port),
		jsvalue.Property("reportedAtRaw", raw),
	)
	var dedup jsvalue.Value
	if key := jsvalue.Trim(id.ToString()); id.Kind == jsvalue.String && key != "" {
		dedup = jsvalue.Arr(jsvalue.Str("id"), jsvalue.Str(key))
	} else if count.Kind == jsvalue.Number && math.Trunc(count.Num) == count.Num && count.Num >= 0 && !report.at.IsZero() {
		dedup = jsvalue.Arr(jsvalue.Str("frame"), jsvalue.Nil(), count, port, raw)
	}
	if dedup.Kind == jsvalue.Array {
		digest := sha256.Sum256([]byte(valveJSON(jsvalue.Arr(jsvalue.Str("strega"), dedup))))
		report.key = hex.EncodeToString(digest[:])
	}
	return report
}

func valveEnvironment(decoded jsvalue.Value) (temperature, humidity, battery sql.NullFloat64) {
	number := func(field string) float64 {
		value := decoded.Get(field)
		if value.Kind == jsvalue.Null || (value.Kind == jsvalue.String && !value.Truthy()) {
			return math.NaN()
		}
		return value.ToNumber()
	}
	temp, rh, batt := number("Temperature"), number("Hygrometry"), number("Battery")
	if temp != 125 || rh != 100 {
		if temp >= -50 && temp <= 100 {
			temperature = sql.NullFloat64{Float64: math.Floor(temp*10+0.5) / 10, Valid: true}
		}
		if !math.IsNaN(rh) && !math.IsInf(rh, 0) {
			humidity = sql.NullFloat64{Float64: math.Floor(math.Max(0, math.Min(100, rh))*10+0.5) / 10, Valid: true}
		}
	}
	if batt >= 0 && !math.IsInf(batt, 0) {
		battery = sql.NullFloat64{Float64: math.Min(100, math.Floor(batt+0.5)), Valid: true}
	}
	return
}

func recordValveObservation(ctx context.Context, tx *sql.Tx, eui, state string, report valveReport) error {
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT conditional_control_json FROM valve_settings WHERE device_eui=?", eui).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	control, err := valveStoredJSON(raw.String)
	if err != nil {
		return fmt.Errorf("parse valve observation control: %w", err)
	}
	if control.Get("mode").ToString() == "CONDITIONAL" {
		return errors.New("conditional valve observation is outside this spike")
	}
	observation := control.Get("observation")
	if observation.Kind != jsvalue.Object {
		observation = jsvalue.Obj()
	}
	if previous, err := time.Parse(time.RFC3339Nano, observation.Get("last_reported_at").ToString()); err == nil && !report.at.After(previous) {
		return nil
	}

	reportAt := jsvalue.Str(report.recordedAt)
	observation.Set(jsvalue.Property("last_reported_at", reportAt))
	observation.Set(jsvalue.Property("state", jsvalue.Str(state)))
	observation.Set(jsvalue.Property("event_identity", jsvalue.Str(valveJSON(report.identity))))
	observation.Set(jsvalue.Property("uncertain", jsvalue.Bool(false)))
	receipt := readValveReceipt()
	proof := jsvalue.Obj(append([]jsvalue.Field{jsvalue.Property("checked_at", jsvalue.Str(valveISO(time.Now())))}, receipt.fields()...)...)
	openRun := observation.Get("physical_run_id")
	if state == "OPEN" && !openRun.Truthy() {
		id, err := openValveObservation(ctx, tx, eui, report, receipt, proof)
		if err != nil {
			return err
		}
		observation.Set(jsvalue.Property("physical_run_id", jsvalue.Str(id)))
	}
	if state == "CLOSED" {
		if openRun.Truthy() {
			if err := closeValveObservation(ctx, tx, eui, openRun.ToString(), reportAt, proof); err != nil {
				return err
			}
			observation.Set(jsvalue.Property("last_physical_run_id", openRun))
			observation.Set(jsvalue.Property("physical_run_id", jsvalue.Nil()))
		}
		// Resolve a timed OPEN target only after its last live expectation ends.
		_, err = tx.ExecContext(ctx, `UPDATE devices SET target_state='CLOSED',
			sync_version=COALESCE(sync_version,0)+(UPPER(current_state)='CLOSED')
			WHERE deveui=? AND target_state='OPEN' AND NOT EXISTS
			(SELECT 1 FROM valve_actuation_expectations WHERE UPPER(device_eui)=?
			AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING'))`, eui, eui)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE devices SET current_state=?, updated_at=?, sync_version=COALESCE(sync_version,0)+1
		WHERE deveui=? AND COALESCE(UPPER(current_state),'')<>?`, state, report.recordedAt, eui, state)
	if err != nil {
		return err
	}
	control.Set(jsvalue.Property("observation", observation))
	_, err = tx.ExecContext(ctx, `INSERT INTO valve_settings(device_eui, conditional_control_json) VALUES (?,?)
		ON CONFLICT(device_eui) DO UPDATE SET conditional_control_json=excluded.conditional_control_json, updated_at=datetime('now')`,
		eui, valveJSON(control))
	return err
}

func openValveObservation(ctx context.Context, tx *sql.Tx, eui string, report valveReport, receipt valveClockReceipt, proof jsvalue.Value) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT expectation_id, transport_json FROM valve_actuation_expectations
		WHERE UPPER(device_eui)=? AND command_id IS NOT NULL AND observed_open_at IS NULL
		AND reconciliation_state<>'OBSERVED_COMPLETE'`, eui)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ownerID string
	var transport jsvalue.Value
	eligible := 0
	for rows.Next() {
		var id string
		var raw sql.NullString
		if err := rows.Scan(&id, &raw); err != nil {
			return "", err
		}
		candidate, err := valveStoredJSON(raw.String)
		if err == nil && valveObservationFits(candidate, eui, report.at, receipt) {
			ownerID, transport = id, candidate
			eligible++
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if eligible == 1 {
		transport.Set(jsvalue.Property("observation", jsvalue.Obj(
			jsvalue.Property("source", jsvalue.Str("explicit_report")),
			jsvalue.Property("report_only", jsvalue.Bool(false)),
			jsvalue.Property("proof", proof),
			jsvalue.Property("observed_at", jsvalue.Str(report.recordedAt)),
		)))
		_, err := tx.ExecContext(ctx, `UPDATE valve_actuation_expectations SET observed_open_at=?,
			reconciliation_state='OBSERVED_RUNNING', transport_json=? WHERE expectation_id=?`,
			report.recordedAt, valveJSON(transport), ownerID)
		return ownerID, err
	}

	reason := "no_owner"
	if eligible > 1 {
		reason = "ambiguous_owner"
	}
	transport = jsvalue.Obj(
		jsvalue.Property("physical_run", jsvalue.Obj(
			jsvalue.Property("version", jsvalue.Num(1)),
			jsvalue.Property("source", jsvalue.Str("explicit_report")),
			jsvalue.Property("earliest_possible_start_at", jsvalue.Nil()),
			jsvalue.Property("latest_possible_end_at", jsvalue.Nil()),
		)),
		jsvalue.Property("observation", jsvalue.Obj(
			jsvalue.Property("source", jsvalue.Str("explicit_report")),
			jsvalue.Property("proof", proof),
			jsvalue.Property("untrusted", jsvalue.Nil()),
			jsvalue.Property("unattributed", jsvalue.Str(reason)),
		)),
	)
	id := uuid.NewString()
	_, err = tx.ExecContext(ctx, `INSERT INTO valve_actuation_expectations(
		expectation_id, device_eui, zone_id, commanded_at, commanded_duration_seconds, expected_close_at,
		volume_source, observed_open_at, reconciliation_state, created_at, trigger, transport_json)
		SELECT ?, deveui, irrigation_zone_id, ?, -1, '', 'unknown', ?, 'OBSERVED_RUNNING', ?, 'unexplained', ?
		FROM devices WHERE deveui=?`, id, report.recordedAt, report.recordedAt, report.recordedAt, valveJSON(transport), eui)
	return id, err
}

func valveObservationFits(transport jsvalue.Value, eui string, reported time.Time, receipt valveClockReceipt) bool {
	switch transport.Get("phase").ToString() {
	case "ATTEMPTED", "ACCEPTED", "UNKNOWN":
	default:
		return false
	}
	snapshot := transport.Get("effect_snapshot")
	if snapshot.Get("effect_class").ToString() != "SELF_CLOSING_OPEN" || snapshot.Get("device_eui").ToString() != eui ||
		transport.Get("untrusted_report").Get("closed").Truthy() {
		return false
	}
	attempt := transport.Get("attempt_trusted_at")
	if !attempt.Truthy() {
		attempt = transport.Get("attempted_at")
	}
	attempted, aerr := time.Parse(time.RFC3339Nano, attempt.ToString())
	end, eerr := time.Parse(time.RFC3339Nano, snapshot.Get("future_effect_end").ToString())
	if aerr != nil || eerr != nil {
		return false
	}
	prior := transport.Get("attempt_receipt")
	// The valve's report time may precede the gateway wall time before a clock
	// correction. Use elapsed uptime while both receipts belong to this boot.
	if prior.Get("boot_id").ToString() == receipt.bootID && receipt.bootID != "" && prior.Get("uptime_ms").Kind == jsvalue.Number {
		anchor, err := time.Parse(time.RFC3339Nano, snapshot.Get("anchor_at").ToString())
		elapsed := receipt.uptimeMS - int64(prior.Get("uptime_ms").Num)
		return err == nil && elapsed >= 0 && elapsed <= end.Sub(anchor).Milliseconds()
	}
	return !reported.Before(attempted) && !reported.After(end)
}

func closeValveObservation(ctx context.Context, tx *sql.Tx, eui, id string, at, proof jsvalue.Value) error {
	var command, trigger, opened, raw sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT command_id, trigger, observed_open_at, transport_json
		FROM valve_actuation_expectations WHERE expectation_id=? AND UPPER(device_eui)=? AND observed_close_at IS NULL`,
		id, eui).Scan(&command, &trigger, &opened, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	transport, err := valveStoredJSON(raw.String)
	if err != nil {
		return err
	}
	observation := transport.Get("observation")
	if observation.Kind != jsvalue.Object {
		observation = jsvalue.Obj()
	}
	if !command.Valid {
		run := transport.Get("physical_run")
		run.Set(jsvalue.Property("latest_possible_end_at", at))
		transport.Set(jsvalue.Property("physical_run", run))
	}
	observation.Set(jsvalue.Property("observed_at", at))
	observation.Set(jsvalue.Property("proof", proof))
	transport.Set(jsvalue.Property("observation", observation))
	_, err = tx.ExecContext(ctx, `UPDATE valve_actuation_expectations SET observed_close_at=?,
		reconciliation_state='OBSERVED_COMPLETE', transport_json=? WHERE expectation_id=?`,
		at.ToString(), valveJSON(transport), id)
	if err != nil || command.Valid || trigger.String != "unexplained" {
		return err
	}
	payload := jsvalue.Obj(
		jsvalue.Property("expectation_id", jsvalue.Str(id)),
		jsvalue.Property("trigger", jsvalue.Str(trigger.String)),
		jsvalue.Property("observed_open_at", valveText(opened)),
		jsvalue.Property("observed_close_at", at),
		jsvalue.Property("duration_minutes", jsvalue.Nil()),
	)
	_, err = tx.ExecContext(ctx, `INSERT INTO irrigation_events(user_id, irrigation_zone_id, action, reason, valve_deveui, payload_json)
		SELECT user_id, irrigation_zone_id, 'IRRIGATE', 'unexplained_on_valve_run', deveui, ?
		FROM devices WHERE deveui=? AND deleted_at IS NULL AND user_id IS NOT NULL AND irrigation_zone_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM irrigation_events WHERE action='IRRIGATE' AND valve_deveui=?
			AND json_extract(CASE WHEN json_valid(payload_json) THEN payload_json ELSE '{}' END, '$.expectation_id')=?)`,
		valveJSON(payload), eui, eui, id)
	return err
}
