package main

// osi-device-writer for SDI-12 readings, its dead letters, and the Tensiomark
// observation writer of osi-sdi12-commissioning. Every function runs inside the
// caller's transaction.

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const sdi12QuarantineCap = 1000

type sdi12Written struct {
	inserted, duplicate bool
	id                  int64
	deadLettered        int
}

// sdi12Claim is claimEffect. An event without identity is never suppressed.
func sdi12Claim(ctx context.Context, tx *farmConn, eui, key, effect string) (bool, error) {
	if key == "" {
		return true, nil
	}
	var claimed string
	err := tx.QueryRowContext(ctx, `INSERT INTO uplink_effect_receipts(deveui,uplink_key,effect)
		VALUES(?,?,?) ON CONFLICT(deveui,uplink_key,effect) DO NOTHING RETURNING uplink_key`,
		upperTrim(eui), key, effect).Scan(&claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func sdi12DeadLetter(ctx context.Context, tx *farmConn, eui, channel, reason string, raw any) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO ingest_quarantine (deveui, channel, reason, raw_value) VALUES (?, ?, ?, ?)",
		eui, channel, reason, raw)
	return err
}

func sdi12EvictQuarantine(ctx context.Context, tx *farmConn) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM ingest_quarantine WHERE id NOT IN (SELECT id FROM ingest_quarantine ORDER BY id DESC LIMIT ?)",
		sdi12QuarantineCap)
	return err
}

func sdi12WriteDeviceData(ctx context.Context, tx *farmConn, reading sdi12Reading, deveui, key string, now time.Time) (sdi12Written, error) {
	var written sdi12Written
	eui := upperTrim(deveui)
	if eui == "" {
		log.Print("ingest sdi12: osi-device-writer: empty deveui")
		return written, nil
	}
	duplicate := func() (sdi12Written, error) {
		out := sdi12Written{duplicate: true}
		err := tx.QueryRowContext(ctx, "SELECT id FROM device_data WHERE deveui=? AND uplink_key=?", eui, key).Scan(&out.id)
		return out, err
	}
	if key != "" {
		out, err := duplicate()
		if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}
	recordedAt, clamped := sdi12RecordedAt(reading.recordedAt, now)
	if clamped {
		log.Printf("ingest sdi12: timestamp_clamped: implausible timestamp for %s clamped to %s", eui, recordedAt)
	}
	columns := []string{"deveui", "recorded_at"}
	args := []any{eui, recordedAt}
	for _, channel := range reading.channels {
		columns = append(columns, channel.name)
		args = append(args, channel.value)
	}
	conflict := ""
	if key != "" {
		columns = append(columns, "uplink_key")
		args = append(args, key)
		conflict = " ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING"
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")
	err := tx.QueryRowContext(ctx, "INSERT INTO device_data ("+strings.Join(columns, ", ")+") VALUES ("+marks+")"+conflict+" RETURNING id",
		args...).Scan(&written.id)
	if errors.Is(err, sql.ErrNoRows) {
		return duplicate()
	}
	if err != nil {
		return sdi12Written{}, err
	}
	written.inserted = true
	for _, unknown := range reading.unknown {
		var raw any
		if !zoneEnvNullish(unknown.value) {
			raw = unknown.value.MustString()
		}
		if err := sdi12DeadLetter(ctx, tx, eui, unknown.name, "unknown_channel", raw); err != nil {
			return sdi12Written{}, err
		}
		written.deadLettered++
	}
	if written.deadLettered > 0 {
		if err := sdi12EvictQuarantine(ctx, tx); err != nil {
			return sdi12Written{}, err
		}
	}
	return written, nil
}

func sdi12ChannelFields(channels []sdi12Channel) []jsvalue.Field {
	fields := make([]jsvalue.Field, len(channels))
	for i, channel := range channels {
		fields[i] = jsvalue.Property(channel.name, jsvalue.Num(channel.value))
	}
	return fields
}

// sdi12WriteTensiomark is writeTensiomarkObservation: the canonical row, its
// outbox event and the native evidence commit together.
func sdi12WriteTensiomark(ctx context.Context, tx *farmConn, reading sdi12Reading, up *sdi12Uplink, key string, now time.Time) (sdi12Written, error) {
	var none sdi12Written
	evidence := reading.tensiomark
	at := reading.recordedAt
	if !at.Truthy() {
		at = up.recordedAt
	}
	recordedAt, _ := sdi12RecordedAt(at, now)
	var high int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(rowid),0) FROM sync_outbox").Scan(&high); err != nil {
		return none, err
	}
	reading.recordedAt = jsvalue.Str(recordedAt)
	written, err := sdi12WriteDeviceData(ctx, tx, reading, up.eui, key, now)
	if err != nil || written.duplicate {
		return written, err
	}
	if !written.inserted || written.deadLettered != 0 {
		return none, errors.New("canonical observation write failed")
	}
	// SQLite's json_object shortens some REAL values. Rebuild this insert's new
	// event with round-trippable numbers before the transaction commits.
	eui := upperTrim(up.eui)
	events, err := rainRows(ctx, tx, `SELECT event_uuid,payload_json FROM sync_outbox WHERE rowid>? AND aggregate_type='DEVICE_DATA'
		AND op='DEVICE_DATA_APPENDED' AND aggregate_key=?`, high, eui+"|"+recordedAt)
	if err != nil {
		return none, err
	}
	if len(events) > 1 {
		return none, errors.New("ambiguous observation event")
	}
	for _, event := range events {
		payload, err := jsvalue.Parse([]byte(event.Get("payload_json").MustString()))
		if err != nil {
			return none, err
		}
		for _, field := range sdi12ChannelFields(reading.channels) {
			payload.Set(field)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sync_outbox SET payload_json=? WHERE event_uuid=?",
			sdi12JSON(payload), event.Get("event_uuid").MustString()); err != nil {
			return none, err
		}
	}
	p := jsvalue.Property
	channels := jsvalue.Obj(sdi12ChannelFields(evidence.channels)...)
	normalized := sdi12JSON(jsvalue.Obj(p("normalization_version", jsvalue.Num(2)),
		p("conversion", jsvalue.Str("matric-potential-hpa-v1")), p("native_pf", jsvalue.Obj(evidence.nativePf...)),
		p("channels", channels), p("disposition", jsvalue.Str(evidence.disposition))))
	var payload any
	if up.payloadBase64.Kind == jsvalue.String {
		payload = up.payloadBase64.MustString()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO tensiomark_observations (device_data_id,deveui,recorded_at,received_at,raw_response,
		payload_base64,configuration_hash,configuration_json,disposition,normalized_json) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		written.id, eui, recordedAt, jsdate.ISOString(now), evidence.raw, payload, evidence.hash, evidence.configuration,
		evidence.disposition, normalized)
	if err != nil {
		return none, err
	}
	return written, nil
}
