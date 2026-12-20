package main

// UC512 Normalize + Write of the flows (6b28e0d879808dd9), osi-uc512-normalize
// and osi-device-writer: a stock Milesight UC512 uplink becomes one
// device_data row, and every decoded key outside the fixed map is quarantined.
// Storage only. Valve control, command acknowledgement and valve state stay
// unreachable (rul.0005).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// uc512Columns is FIELD_MAP of osi-uc512-normalize. Each target is an
// edge-channels.json key whose edgeField is the device_data column of the same
// name.
var uc512Columns = map[string]string{
	"battery":       "bat_pct",
	"valve_1":       "valve_1_state",
	"valve_2":       "valve_2_state",
	"valve_1_pulse": "valve_1_pulse",
	"valve_2_pulse": "valve_2_pulse",
	"pressure":      "pipe_pressure_kpa",
}

// The history lane calls this handler serially in broker arrival order.
type uc512Ingest struct {
	now func() time.Time // nil on a gateway
}

func (u *uc512Ingest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	// Strict profile id match, no name fallback, nothing without the id.
	if !event.Truthy() || !info.Truthy() ||
		!matchesProfileID(jsvalue.Trim(info.Get("deviceProfileId").OrEmpty().MustString()), "CHIRPSTACK_PROFILE_UC512") {
		return nil
	}
	decoded := event.Get("object")
	if !decoded.Truthy() || (decoded.Kind != jsvalue.Object && decoded.Kind != jsvalue.Array) {
		decoded = jsvalue.Obj()
	}
	eui := jsvalue.Trim(jsvalue.Upper(info.Get("devEui").OrEmpty().MustString()))
	if eui == "" {
		return errors.New("UC512: empty devEui")
	}
	clock := time.Now
	if u.now != nil {
		clock = u.now
	}
	now := time.UnixMilli(clock().UnixMilli())
	if b.dedup.IsDuplicate("uc512", event, eui, now.UnixMilli()) {
		return nil
	}

	// String() of a quarantined value runs before the transaction: a value
	// that cannot be converted fails the write before anything is stored.
	columns := []string{"deveui", "recorded_at"}
	var args []any
	var quarantine []watermarkColumn
	for _, field := range uc512Fields(decoded) {
		key := string(utf16.Decode(field.Key))
		if column, mapped := uc512Columns[key]; mapped {
			columns = append(columns, column)
			args = append(args, uc512Arg(field.Value))
			continue
		}
		var raw any
		if !zoneEnvNullish(field.Value) {
			text, err := field.Value.CoerceString()
			if err != nil {
				return fmt.Errorf("UC512 write failed: %w", err)
			}
			raw = text
		}
		quarantine = append(quarantine, watermarkColumn{key, raw})
	}
	recordedAt, clamped := sdi12RecordedAt(orNil(event.Get("time")), now)
	key := ingest.EventKey("uc512", event)

	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if key != "" {
			var id int64
			err := tx.QueryRowContext(ctx, "SELECT id FROM device_data WHERE deveui=? AND uplink_key=?", eui, key).Scan(&id)
			if err == nil || !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if clamped {
			log.Printf("ingest uc512: timestamp_clamped: implausible timestamp for %s clamped to %s", eui, recordedAt)
		}
		names := columns
		values := append([]any{eui, recordedAt}, args...)
		conflict := ""
		if key != "" {
			names = append(names[:len(names):len(names)], "uplink_key")
			values = append(values, key)
			conflict = " ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING"
		}
		var id int64
		err := tx.QueryRowContext(ctx, "INSERT INTO device_data ("+strings.Join(names, ", ")+") VALUES ("+
			strings.TrimSuffix(strings.Repeat("?, ", len(names)), ", ")+")"+conflict+" RETURNING id", values...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, q := range quarantine {
			if err := sdi12DeadLetter(ctx, tx, eui, q.name, "unknown_channel", q.value); err != nil {
				return err
			}
		}
		if len(quarantine) > 0 {
			if err := sdi12EvictQuarantine(ctx, tx); err != nil {
				return err
			}
			log.Printf("ingest uc512: UC512 dead-lettered %d channels for %s", len(quarantine), eui)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("UC512 write failed: %w", err)
	}
	return nil
}

// uc512Fields is the order of normalize's for-in loop: array indexes
// ascending, then the other keys in creation order.
func uc512Fields(decoded jsvalue.Value) []jsvalue.Field {
	if decoded.Kind != jsvalue.Array {
		return sdi12OwnKeys(decoded)
	}
	fields := make([]jsvalue.Field, len(decoded.List))
	for i, member := range decoded.List {
		fields[i] = jsvalue.Property(strconv.Itoa(i), member)
	}
	return fields
}

// uc512Arg is the value node-sqlite3 5.1.7 binds for a decoded value
// (Statement::BindParameter): a number that is an int32 binds as an integer
// and any other number as a double, a boolean as 1 or 0, and every object,
// an array too, as the text "[object Object]".
func uc512Arg(value jsvalue.Value) any {
	switch value.Kind {
	case jsvalue.Undefined, jsvalue.Null:
		return nil
	case jsvalue.Boolean:
		if value.Bool {
			return int64(1)
		}
		return int64(0)
	case jsvalue.Number:
		if n := value.Num; n == math.Trunc(n) && n >= math.MinInt32 && n <= math.MaxInt32 {
			return int64(n)
		}
		return value.Num
	case jsvalue.String:
		return string(utf16.Decode(value.Text))
	}
	return "[object Object]"
}
