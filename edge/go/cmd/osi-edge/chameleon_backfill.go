package main

// backfillLocalCalibration of osi-chameleon-helper at 86d3e16c: device_data rows
// stored before their array's calibration was local get their tension from the
// stored diagnostics. applyChameleonCalibrations calls it.

import (
	"context"
	"fmt"

	"osi-edge/internal/jsvalue"
)

const (
	// A linked row takes values only from its own linked diagnostic.
	chameleonBackfillLinked = `SELECT dd.id AS id, cr.r1_ohm_comp AS r1, cr.r2_ohm_comp AS r2, cr.r3_ohm_comp AS r3
		FROM chameleon_reading_links l
		JOIN device_data dd ON dd.id = l.device_data_id
		JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id AND cr.deveui = dd.deveui
		WHERE cr.array_id = ? AND dd.swt_1 IS NULL AND dd.swt_2 IS NULL AND dd.swt_3 IS NULL
		ORDER BY dd.id`
	// Rows stored before links existed keep the device and time fill. A linked
	// row or a linked diagnostic never takes part. Of several diagnostics for
	// one row, the one with the highest id is written last.
	chameleonBackfillUnlinked = `SELECT dd.id AS id, cr.r1_ohm_comp AS r1, cr.r2_ohm_comp AS r2, cr.r3_ohm_comp AS r3
		FROM device_data dd
		JOIN chameleon_readings cr ON cr.deveui = dd.deveui AND cr.recorded_at = dd.recorded_at
		WHERE cr.array_id = ? AND dd.swt_1 IS NULL AND dd.swt_2 IS NULL AND dd.swt_3 IS NULL
		AND NOT EXISTS (SELECT 1 FROM chameleon_reading_links l WHERE l.device_data_id = dd.id)
		AND NOT EXISTS (SELECT 1 FROM chameleon_reading_links l WHERE l.chameleon_reading_id = cr.id)
		ORDER BY dd.id, cr.id`
)

// backfillChameleonCalibration fills device_data rows that have no tension, by
// row id, for each calibrated array id, and leaves the links as they are. All
// arrays are one transaction: on an error nothing is written. An id that is not
// 16 hex digits and an array without a local calibration are skipped.
func (b *backend) backfillChameleonCalibration(ctx context.Context, arrayIDs []string) error {
	if len(arrayIDs) == 0 {
		return nil
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	if err := b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		for _, raw := range arrayIDs {
			arrayID := lsn50ChameleonArrayID(raw)
			if arrayID == "" {
				continue
			}
			calibration, err := lsn50ChameleonCalibration(ctx, tx, arrayID)
			if err != nil {
				return err
			}
			if !calibration.Truthy() {
				continue
			}
			// Both selections are read before the array's first update.
			linked, err := rainRows(ctx, tx, chameleonBackfillLinked, arrayID)
			if err != nil {
				return err
			}
			unlinked, err := rainRows(ctx, tx, chameleonBackfillUnlinked, arrayID)
			if err != nil {
				return err
			}
			for _, row := range append(linked, unlinked...) {
				var kpa [3]any
				for i, channel := range []string{"1", "2", "3"} {
					kpa[i] = rainArg(lsn50ChameleonKPa(calibration, channel, row.Get("r"+channel)))
				}
				if _, err := tx.ExecContext(ctx, "UPDATE device_data SET swt_1 = ?, swt_2 = ?, swt_3 = ? WHERE id = ?",
					kpa[0], kpa[1], kpa[2], rainArg(row.Get("id"))); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("chameleon calibration backfill: %w", err)
	}
	return nil
}
