package main

// The calibration-persist and calibration-local-backfill nodes of the flows at
// 86d3e16c: a decoded calibration lookup response is stored locally, and the
// arrays it calibrated are then backfilled. fetchChameleonCalibrations calls
// applyChameleonCalibrations.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"osi-edge/internal/jsvalue"
)

// applyChameleonCalibrations persists the response and hands the array ids of
// its calibrations to the backfill. The two are separate transactions: a failed
// persist writes nothing and backfills nothing, and a failed backfill keeps the
// persisted calibrations, misses and statuses.
func (b *backend) applyChameleonCalibrations(ctx context.Context, response jsvalue.Value, now time.Time) error {
	return b.applyPeerCalibrations(ctx, response, now, nil)
}

// applyPeerCalibrations is applyChameleonCalibrations for an answer of peer:
// with a peer, the persist transaction first requires that peer to be still
// current (refreshTarget.current) and otherwise writes nothing.
func (b *backend) applyPeerCalibrations(ctx context.Context, response jsvalue.Value, now time.Time, peer *refreshTarget) error {
	calibrated, err := b.persistPeerCalibrations(ctx, response, now, peer)
	if err != nil {
		return err
	}
	return b.backfillChameleonCalibration(ctx, calibrated)
}

// persistChameleonCalibrations replaces the calibration of each array in
// "calibrations", records each "not_found" id as a miss and sets the status of
// their diagnostics, all in one transaction. It returns one id per calibration
// row, "" where the row's id is not 16 hex digits.
func (b *backend) persistChameleonCalibrations(ctx context.Context, response jsvalue.Value, now time.Time) ([]string, error) {
	return b.persistPeerCalibrations(ctx, response, now, nil)
}

func (b *backend) persistPeerCalibrations(ctx context.Context, response jsvalue.Value, now time.Time, peer *refreshTarget) ([]string, error) {
	var calibrations, notFound []jsvalue.Value
	if list := response.Get("calibrations"); list.Kind == jsvalue.Array {
		calibrations = list.List
	}
	if list := response.Get("not_found"); list.Kind == jsvalue.Array {
		notFound = list.List
	}
	at := rainISO(now.UnixMilli())
	var calibrated []string

	b.writes.RLock()
	defer b.writes.RUnlock()
	if err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if peer != nil {
			if err := peer.current(ctx, tx); err != nil {
				return err
			}
		}
		for _, row := range calibrations {
			// The flow reads row.array_id, which throws on null.
			if row.Kind == jsvalue.Null {
				return errors.New("calibration row is null")
			}
			arrayID := chameleonResponseArrayID(row.Get("array_id"))
			calibrated = append(calibrated, arrayID)
			if arrayID == "" {
				continue
			}
			args := []any{arrayID}
			for _, key := range []string{"sensor_id",
				"sensor1_a", "sensor1_b", "sensor1_c", "sensor1_r2",
				"sensor2_a", "sensor2_b", "sensor2_c", "sensor2_r2",
				"sensor3_a", "sensor3_b", "sensor3_c", "sensor3_r2"} {
				args = append(args, chameleonResponseArg(row.Get(key)))
			}
			var runStart any
			if value := row.Get("test_rig_run_start_date"); value.Truthy() {
				runStart = chameleonResponseArg(value)
			}
			source := any("via_api")
			if value := row.Get("source"); value.Truthy() {
				source = chameleonResponseArg(value)
			}
			args = append(args, runStart, source, at)
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO chameleon_calibrations(array_id, sensor_id,
				sensor1_a, sensor1_b, sensor1_c, sensor1_r2, sensor2_a, sensor2_b, sensor2_c, sensor2_r2,
				sensor3_a, sensor3_b, sensor3_c, sensor3_r2, test_rig_run_start_date, source, fetched_at)
				VALUES(?,?, ?,?,?,?, ?,?,?,?, ?,?,?,?, ?,?,?)`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE chameleon_readings SET calibration_status = 'calibrated' WHERE array_id = ?",
				arrayID); err != nil {
				return err
			}
		}
		for _, raw := range notFound {
			arrayID := chameleonResponseArrayID(raw)
			if arrayID == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO chameleon_calibration_misses(array_id, last_tried, reason)
				VALUES(?, ?, 'not_found')`, arrayID, at); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE chameleon_readings SET calibration_status = 'unknown'
				WHERE array_id = ? AND calibration_status IS NULL`, arrayID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("chameleon calibration persist: %w", err)
	}
	return calibrated, nil
}

// chameleonResponseArrayID is normalizeArrayId: only a string can be an id.
func chameleonResponseArrayID(value jsvalue.Value) string {
	if value.Kind != jsvalue.String {
		return ""
	}
	return lsn50ChameleonArrayID(value.MustString())
}

// chameleonResponseArg binds a response value as node-sqlite3 5.1 does: an
// int32 number as INTEGER and any other number as REAL, a boolean as 0 or 1,
// an object or array as "[object Object]", and null or an absent value as NULL.
// The difference shows in the TEXT columns, where 5 is stored as "5".
func chameleonResponseArg(value jsvalue.Value) any {
	switch value.Kind {
	case jsvalue.String:
		return value.MustString()
	case jsvalue.Number:
		if value.Num == float64(int32(value.Num)) {
			return int64(value.Num)
		}
		return value.Num
	case jsvalue.Boolean:
		if value.Bool {
			return int64(1)
		}
		return int64(0)
	case jsvalue.Object, jsvalue.Array:
		return "[object Object]"
	}
	return nil
}
