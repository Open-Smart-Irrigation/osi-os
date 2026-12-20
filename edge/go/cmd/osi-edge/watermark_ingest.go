package main

// WATERMARK Ingest of the flows (watermark-ingest-fn), the FPort 11 branch of
// Decode LSN50 before it, and ingestProfile3 and buildContactPayload of
// osi-watermark-helper. One LSN50 uplink on FPort 11 writes one device_data
// row and one watermark_readings row in one transaction; a rejected frame
// writes only its raw watermark_readings row. The contact message to the
// cloud does not depend on storage: a rejected, unknown, repeated or failed
// write still sends it.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const watermarkConversionVersion = "wm-lsn50-p3-v3"

var (
	watermarkHexEUI      = regexp.MustCompile(`^[0-9A-F]{16}$`)
	watermarkContactTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$`)
	// PROBE_CODE_COLUMNS of ingest.js; wmChannelColumns follow them.
	watermarkProbeColumns = []string{"flags", "fwd_early", "fwd", "rev_early", "rev"}
)

// The history lane calls this handler serially in broker arrival order.
type watermarkIngest struct {
	// Both are nil on a gateway, which publishes with its cloud client.
	now     func() time.Time
	publish func(topic string, payload []byte) error
}

// watermarkUplink is msg.formattedData of Decode LSN50 for FPort 11.
type watermarkUplink struct {
	eui        string
	event      jsvalue.Value // msg.uplinkIdentity
	recordedAt jsvalue.Value // data.time || null
	payload    jsvalue.Value // data.data || null
	fCnt       any           // an integer, or nil
}

func (w *watermarkIngest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) (err error) {
	defer jsvalue.CatchConversion(&err)
	event, err := jsvalue.Parse(uplink.Payload)
	if err != nil {
		return fmt.Errorf("parse uplink: %w", err)
	}
	info := event.Get("deviceInfo")
	if !event.Truthy() || !info.Truthy() || !isLSN50Profile(info) {
		return nil
	}
	eui := upperTrim(info.Get("devEui").OrEmpty().MustString())
	// readLSN50Uplink reports a missing devEui for every port. Every other
	// port, and its duplicate check, belongs to the LSN50 writers.
	if eui == "" || event.Get("fPort").MustNumber() != 11 {
		return nil
	}
	clock := time.Now
	if w.now != nil {
		clock = w.now
	}
	now := time.UnixMilli(clock().UnixMilli())
	if b.dedup.IsDuplicate("lsn50", event, eui, now.UnixMilli()) {
		return nil
	}
	up := watermarkUplink{eui: eui, event: event, recordedAt: orNil(event.Get("time")), payload: orNil(event.Get("data"))}
	if count := event.Get("fCnt").MustNumber(); jsInteger(count) {
		up.fCnt = count
	}

	topic, contact := watermarkContact(up)
	reason, storeErr := w.store(b, ctx, up, now)
	if storeErr != nil {
		storeErr = fmt.Errorf("WATERMARK ingest failed for %s: %w", eui, storeErr)
	} else if reason != "" {
		log.Printf("ingest watermark: WATERMARK frame from %s not stored: %s", eui, reason)
	}
	if contact == nil || !b.cloudLinked() {
		return storeErr
	}
	if w.publish != nil {
		return errors.Join(storeErr, w.publish(topic, contact))
	}
	if b.cloud == nil {
		return storeErr
	}
	return errors.Join(storeErr, b.cloud.Publish(topic, contact))
}

// jsInteger is Number.isInteger.
func jsInteger(n float64) bool {
	return !math.IsInf(n, 0) && math.Trunc(n) == n
}

// watermarkContact is the contact message, or a nil payload when the gateway
// identity, the device identity or the uplink time is not canonical. It names
// the device and the instant only; measurements reach the cloud through sync.
func watermarkContact(up watermarkUplink) (string, []byte) {
	gateway := upperTrim(os.Getenv("DEVICE_EUI"))
	if !watermarkHexEUI.MatchString(gateway) {
		return "", nil
	}
	if !watermarkHexEUI.MatchString(up.eui) {
		log.Print("ingest watermark: WATERMARK contact attribution failed: WATERMARK contact identity must be a canonical 16-hex EUI")
		return "", nil
	}
	text := ""
	if up.recordedAt.Kind == jsvalue.String {
		text = up.recordedAt.MustString()
	}
	if jsvalue.Trim(text) == "" {
		log.Print("ingest watermark: WATERMARK contact attribution failed: WATERMARK contact timestamp must be a scalar ISO-8601 string")
		return "", nil
	}
	at, ok := jsdate.Parse(text, time.UTC)
	if !watermarkContactTime.MatchString(text) || !ok {
		log.Print("ingest watermark: WATERMARK contact attribution failed: WATERMARK contact timestamp is invalid")
		return "", nil
	}
	payload, err := jsvalue.Stringify(jsvalue.Obj(
		jsvalue.Property("deviceEui", jsvalue.Str(up.eui)),
		jsvalue.Property("gatewayDeviceEui", jsvalue.Str(gateway)),
		jsvalue.Property("deviceType", jsvalue.Str("DRAGINO_LSN50")),
		jsvalue.Property("fPort", jsvalue.Num(11)),
		jsvalue.Property("timestamp", jsvalue.Str(jsdate.ISOString(at))),
	))
	if err != nil {
		log.Printf("ingest watermark: WATERMARK contact attribution failed: %v", err)
		return "", nil
	}
	return "devices/" + gateway + "/telemetry", payload
}

// store is ingestProfile3. reason says why nothing, or only the raw row, was
// stored; it is "" for an accepted frame.
func (w *watermarkIngest) store(b *backend, ctx context.Context, up watermarkUplink, now time.Time) (reason string, err error) {
	defer jsvalue.CatchConversion(&err)
	frame := loRainBase64(up.payload.OrEmpty().MustString())
	recordedAt, _ := sdi12RecordedAt(up.recordedAt, now)
	key := ingest.EventKey("watermark", up.event)
	base := []watermarkColumn{
		{"deveui", up.eui}, {"recorded_at", recordedAt}, {"f_cnt", up.fCnt},
		{"device_data_id", nil}, {"payload_hex", hex.EncodeToString(frame)},
	}
	if key != "" {
		base = append(base, watermarkColumn{"uplink_key", key})
	}
	reject := wmFrameReject(frame)

	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		reason = ""
		// device_data has a foreign key to devices: a frame from a DevEUI
		// that is not registered is skipped, not half-written.
		var known int
		err := tx.QueryRowContext(ctx, "SELECT 1 AS known FROM devices WHERE UPPER(deveui) = ? AND deleted_at IS NULL", up.eui).Scan(&known)
		if errors.Is(err, sql.ErrNoRows) {
			reason = "unknown_device"
			return nil
		}
		if err != nil {
			return err
		}
		if key != "" {
			err = tx.QueryRowContext(ctx, "SELECT 1 AS present FROM watermark_readings WHERE deveui=? AND uplink_key=?", up.eui, key).Scan(&known)
			if err == nil {
				reason = "duplicate"
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if reject != "" {
			reason = reject
			return insertWatermarkReading(ctx, tx, append(slices.Clone(base),
				watermarkColumn{"frame_status", "frame_rejected"}, watermarkColumn{"reject_reason", reject},
				watermarkColumn{"conversion_version", watermarkConversionVersion}), key != "")
		}
		calibration, found, err := networkWriteRow(ctx, tx, "SELECT * FROM watermark_calibrations WHERE deveui = ? AND deleted_at IS NULL", up.eui)
		if err != nil {
			return err
		}
		var syncVersion any
		if found {
			syncVersion = rainArg(calibration.Get("sync_version"))
		}
		channels := [2][]any{wmChannel(frame, 0, calibration), wmChannel(frame, 1, calibration)}
		var deviceDataID int64
		err = tx.QueryRowContext(ctx, "INSERT INTO device_data (deveui, recorded_at, swt_1, swt_2, ext_temperature_c) VALUES (?, ?, ?, ?, ?) RETURNING id",
			up.eui, recordedAt, channels[0][7], channels[1][7], watermarkSoilTemperature(frame)).Scan(&deviceDataID)
		if err != nil {
			return err
		}
		row := append(slices.Clone(base), watermarkReadingColumns(frame, channels, syncVersion)...)
		row[3].value = deviceDataID
		return insertWatermarkReading(ctx, tx, row, key != "")
	})
	return reason, err
}

type watermarkColumn struct {
	name  string
	value any
}

func insertWatermarkReading(ctx context.Context, tx *farmConn, row []watermarkColumn, keyed bool) error {
	names := make([]string, len(row))
	args := make([]any, len(row))
	for i, column := range row {
		names[i], args[i] = column.name, column.value
	}
	query := "INSERT INTO watermark_readings (" + strings.Join(names, ", ") + ") VALUES (" +
		strings.TrimSuffix(strings.Repeat("?, ", len(row)), ", ") + ")"
	if keyed {
		query += " ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING"
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

// watermarkTemperature is a signed centidegree word, or nil for -32768.
func watermarkTemperature(frame []byte, at int) any {
	raw := int16(uint16(frame[at])<<8 | uint16(frame[at+1]))
	if raw == -32768 {
		return nil
	}
	return float64(raw) / 100
}

// watermarkSoilTemperature is measuredSoilTemperature: the soil temperature
// only when the DS18B20 measured it.
func watermarkSoilTemperature(frame []byte) any {
	if frame[8]&7 != 2 {
		return nil
	}
	return watermarkTemperature(frame, 4)
}

// watermarkReadingColumns is readingRow of ingest.js after the base columns.
func watermarkReadingColumns(frame []byte, channels [2][]any, syncVersion any) []watermarkColumn {
	word := func(at int) int64 { return int64(frame[at])<<8 | int64(frame[at+1]) }
	row := []watermarkColumn{
		{"frame_status", "accepted"}, {"reject_reason", nil},
		{"tag", int64(frame[0])}, {"profile", int64(frame[1])}, {"supply_mv", word(2)},
		{"soil_temp_c", watermarkTemperature(frame, 4)}, {"soil_temp_source", int64(frame[8] & 3)},
		{"die_temp_c", watermarkTemperature(frame, 6)}, {"status_byte", int64(frame[8])},
		{"calibration_sync_version", syncVersion}, {"conversion_version", watermarkConversionVersion},
	}
	for i, values := range channels {
		prefix := fmt.Sprintf("ch%d_", i+1)
		probe := 9 + 9*i
		codes := []any{int64(frame[probe]), word(probe + 1), word(probe + 3), word(probe + 5), word(probe + 7)}
		for j, name := range watermarkProbeColumns {
			row = append(row, watermarkColumn{prefix + name, codes[j]})
		}
		for j, name := range wmChannelColumns {
			row = append(row, watermarkColumn{prefix + name, values[j]})
		}
	}
	return row
}
