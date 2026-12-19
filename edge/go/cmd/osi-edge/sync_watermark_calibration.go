package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"strings"

	"osi-edge/internal/jsvalue"
)

func wmCalibrationInput(v jsvalue.Value) (jsvalue.Value, bool) {
	out, field := wmCalibrationFields(v)
	return out, field == ""
}

func wmCalibrationFields(v jsvalue.Value) (jsvalue.Value, string) {
	out := jsvalue.Obj()
	for i, key := range watermarkCalibrationFields {
		x := v.Get(key)
		if i >= 8 {
			if x.Kind == jsvalue.Undefined {
				continue
			}
			if x.Kind == jsvalue.Null || x.Kind == jsvalue.String && len(x.Text) == 0 {
				out.Set(jsvalue.Property(key, jsvalue.Nil()))
				continue
			}
		}
		switch key {
		case "measured_at":
			iso := wmISO(x.MustString(), true)
			if iso == "" {
				return out, key
			}
			x = jsvalue.Str(iso)
		case "method", "notes":
			limit := 64
			if key == "notes" {
				limit = 500
			}
			if x.Kind != jsvalue.String {
				x = jsvalue.Str(x.MustString())
			}
			x.Text = x.Text[:min(limit, len(x.Text))]
		default:
			if x.Kind != jsvalue.Number && (x.Kind != jsvalue.String || jsvalue.Trim(x.MustString()) == "") {
				return out, key
			}
			n := x.MustNumber()
			low, high := 25000., 65000.
			if strings.HasPrefix(key, "series_") {
				low, high = 0, 500
			}
			if key == "worst_residual_pct" {
				low, high = 0, 100
			}
			if math.IsNaN(n) || n < low || n > high || n != 0 && n < 2.2250738585072014e-308 {
				return out, key
			}
			x = jsvalue.Num(n)
		}
		out.Set(jsvalue.Property(key, x))
	}
	return out, ""
}

// One cursor per save. The local route and protected command share
// the version check, calibration write and initial batch transaction.
type wmBackfill struct {
	version     int64
	calibration jsvalue.Value
	more        bool
	cursorTime  string
	cursorID    int64
	converted   int
}

func (c localDelivery) wmSaveCalibration(ctx context.Context, tx *farmConn) (string, error) {
	return c.wm.save(ctx, tx, c.wm.device, float64(c.base), c.wm.intent, c.kind == wmDelete)
}

func (w *wmBackfill) save(ctx context.Context, tx *farmConn, device string, expected float64, intent jsvalue.Value, deleting bool) (string, error) {
	prev, found, err := networkWriteRow(ctx, tx, "SELECT * FROM watermark_calibrations WHERE deveui=?", device)
	if err != nil {
		return "", err
	}
	live := found && !prev.Get("deleted_at").Truthy()
	if deleting && !live {
		return "calibration_not_found", nil
	}
	w.version = int64(prev.Get("sync_version").Num)
	if float64(w.version) != expected {
		return "stale_sync_version", nil
	}
	w.version++
	if deleting {
		_, err = tx.ExecContext(ctx, `UPDATE watermark_calibrations SET deleted_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),
 updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),sync_version=sync_version+1 WHERE deveui=?`, device)
		return "", err
	}
	// Missing metadata preserves a live row's value. Explicit null clears it.
	args := []any{device}
	var updates []string
	for _, key := range watermarkCalibrationFields {
		x := intent.Get(key)
		if x.Kind == jsvalue.Undefined && live {
			x = prev.Get(key)
		}
		args = append(args, rainArg(x))
		updates = append(updates, key+"=excluded."+key)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO watermark_calibrations(deveui,"+strings.Join(watermarkCalibrationFields, ",")+
		",sync_version,updated_at) VALUES(?,"+strings.Repeat("?,", len(updates))+
		`?,strftime('%Y-%m-%dT%H:%M:%fZ','now')) ON CONFLICT(deveui) DO UPDATE SET `+
		strings.Join(updates, ",")+",sync_version=excluded.sync_version,updated_at=excluded.updated_at,deleted_at=NULL", append(args, w.version)...)
	if err != nil {
		return "", err
	}
	return "", w.batch(ctx, tx, device)
}

// The initial batch is part of the receipt transaction. A later failure
// leaves the receipt intact and unconverted readings for the next save.
func (c localDelivery) finishWatermark(ctx context.Context, b *backend, peer dispatchPeer) error {
	for c.wm.more {
		c.wm.more = false
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			current, e := readRefreshTarget(ctx, tx)
			if e != nil || dispatchPeerOf(current) != peer {
				return e
			}
			return c.wm.batch(ctx, tx, c.wm.device)
		})
		if err != nil {
			return fmt.Errorf("WATERMARK committed, backfill incomplete: %w", err)
		}
	}
	return nil
}

func wmStoredFrame(payload string) []byte {
	// Buffer.from(hex) keeps the complete bytes preceding a malformed tail.
	frame, _ := hex.DecodeString(payload)
	if wmFrameReject(frame) != "" {
		return nil
	}
	return frame
}

// wmFrameReject is the reject reason of parseProfile3, checked in its order,
// or "" for a profile 3 frame.
func wmFrameReject(frame []byte) string {
	switch {
	case len(frame) != 27:
		return "length"
	case frame[0] != 0xa2:
		return "tag"
	case frame[1] != 3:
		return "profile"
	case frame[8]&0xf0 != 0:
		return "reserved_status_bits"
	case frame[8]&3 == 3:
		return "reserved_source"
	case (frame[9]|frame[18])&0xc0 != 0:
		return "reserved_flag_bits"
	}
	return ""
}

var wmChannelColumns = []string{"r_fwd", "r_rev", "r_solved", "offset_mv", "r_upper_bound", "kpa_upper_bound", "status", "kpa"}

func (w *wmBackfill) batch(ctx context.Context, tx *farmConn, device string) error {
	w.more = false
	cal, ok, err := networkWriteRow(ctx, tx, "SELECT * FROM watermark_calibrations WHERE deveui=? AND deleted_at IS NULL AND sync_version=?", device, w.version)
	if err != nil || !ok {
		return err
	}
	if w.cursorTime == "" {
		w.calibration = cal
	}
	const query = `SELECT id,recorded_at,device_data_id,payload_hex,ch1_status,ch2_status
 FROM watermark_readings WHERE deveui=? AND frame_status='accepted'
 AND (ch1_status='calibration_required' OR ch2_status='calibration_required')
 AND (? IS NULL OR (recorded_at,id)>(?,?)) ORDER BY recorded_at,id LIMIT 500`
	rows, err := rainRows(ctx, tx, query, device, rainTextArg(w.cursorTime), w.cursorTime, w.cursorID)
	if err != nil {
		return err
	}
	w.more = len(rows) == 500
	for _, row := range rows {
		w.cursorTime, w.cursorID = row.Get("recorded_at").MustString(), int64(row.Get("id").Num)
		frame := wmStoredFrame(row.Get("payload_hex").MustString())
		if frame == nil {
			continue
		}
		w.converted++
		for i, n := range []string{"1", "2"} {
			prefix := "ch" + n + "_"
			if row.Get(prefix+"status").MustString() != "calibration_required" {
				continue
			}
			values := wmChannel(frame, i, cal)
			cols := make([]string, len(wmChannelColumns))
			for j, k := range wmChannelColumns {
				cols[j] = prefix + k + "=?"
			}
			_, err = tx.ExecContext(ctx, "UPDATE watermark_readings SET "+strings.Join(cols, ",")+
				",calibration_sync_version=?,conversion_version='wm-lsn50-p3-v3' WHERE id=?", append(values, w.version, w.cursorID)...)
			if err != nil {
				return err
			}
			if values[7] != nil && row.Get("device_data_id").Kind != jsvalue.Null {
				_, err = tx.ExecContext(ctx, "UPDATE device_data SET swt_"+n+"=? WHERE id=? AND deveui=? AND swt_"+n+" IS NULL", values[7], rainArg(row.Get("device_data_id")), device)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}
