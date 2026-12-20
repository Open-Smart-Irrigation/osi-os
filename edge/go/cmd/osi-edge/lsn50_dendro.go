package main

// Dragino LSN50 uplinks other than MOD9: the flows' Decode LSN50, Apply Config
// (non-MOD9 branch) and LSN50 Normalize + Write nodes at de8abaa0 with
// osi-dendro-helper and osi-device-writer. Every such frame of a known device
// is stored, with or without a dendrometer or a Chameleon probe, and so is a
// frame of any profile whose name contains LSN50 or DRAGINO. The stem baseline,
// the device_data row, its dead letters and the dendrometer_readings row of the
// sync_dendro_to_readings trigger are one transaction. A node with both sensors
// gets one device_data row. The Chameleon values and diagnostic are
// lsn50_chameleon.go. MOD9 and WATERMARK frames are not handled here.

import (
	"context"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsnum"
	"osi-edge/internal/jsvalue"
)

// lsn50DendroSample is what dendro_delta_mm is measured from. The flows keep it
// in memory, so a restart starts over.
type lsn50DendroSample struct {
	positionMm      float64
	mode, signature string
}

type lsn50DendroIngest struct {
	mu       sync.Mutex
	previous map[string]lsn50DendroSample
}

func (s *lsn50DendroIngest) handle(b *backend, ctx context.Context, uplink ingest.Uplink) error {
	return s.ingestAt(b, ctx, uplink, time.UnixMilli(time.Now().UnixMilli()))
}

// ingestAt is the one LSN50 handler, as Decode LSN50 is the one node in front
// of both branches of Apply Config. It checks the in-memory guard once per
// uplink and records it there, so a redelivery inside ten minutes is dropped
// even when the first delivery rolled back, as in the flows. FPort 11 returns
// before the guard, because WATERMARK checks its own.
func (s *lsn50DendroIngest) ingestAt(b *backend, ctx context.Context, uplink ingest.Uplink, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	frame, err := readLSN50Uplink(uplink.Payload)
	if err != nil || frame == nil {
		return err
	}
	if b.dedup.IsDuplicate("lsn50", frame.event, frame.eui, now.UnixMilli()) {
		return nil
	}
	if frame.unreadChameleonV3() {
		log.Printf("ingest lsn50: IM6 V3 uplink of %s dropped, the profile codec does not decode V3", frame.eui)
		return nil
	}
	return s.store(b, ctx, frame, now)
}

// store is ingestAt after the guard. Holding the previous samples and the
// write lock, one transaction reads the device row once, as Read Device Config
// does, and that row alone routes the frame: MOD9 to the counter writer, any
// other mode to writeLSN50Dendro. A MOD9 frame drops the previous sample
// whatever its write does, as Apply Config's MOD9 branch does before the
// write. Any other frame moves the previous sample only after its row has
// committed; a replay or a failed write leaves it, and the baseline, as they
// were. A Chameleon diagnostic is stored after that, and its failure undoes
// neither.
func (s *lsn50DendroIngest) store(b *backend, ctx context.Context, frame *lsn50Uplink, now time.Time) (err error) {
	defer jsvalue.CatchConversion(&err)
	s.mu.Lock()
	defer s.mu.Unlock()
	var previous, next *lsn50DendroSample
	if sample, ok := s.previous[frame.eui]; ok {
		previous = &sample
	}
	counter, settled := false, false
	var diagnostic *lsn50ChameleonDiagnostic
	b.writes.RLock()
	defer b.writes.RUnlock()
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		row, err := rainRow(ctx, tx, lsn50DeviceQuery, frame.eui)
		if err != nil {
			return err
		}
		mode := lsn50Mode(frame, row)
		if counter = mode == 9; counter {
			return writeLSN50Counter(ctx, tx, frame, now)
		}
		next, settled, diagnostic, err = writeLSN50Dendro(ctx, tx, frame, row, mode, previous, now)
		return err
	})
	if counter {
		delete(s.previous, frame.eui)
	}
	if err != nil {
		return fmt.Errorf("rolled back: %w", err)
	}
	switch {
	case counter, !settled:
	case next == nil:
		delete(s.previous, frame.eui)
	default:
		if s.previous == nil {
			s.previous = map[string]lsn50DendroSample{}
		}
		s.previous[frame.eui] = *next
	}
	if diagnostic != nil {
		return b.storeLSN50Chameleon(ctx, diagnostic)
	}
	return nil
}

// lsn50DeviceQuery is the one devices read of an LSN50 uplink. An unknown
// device has no row.
const lsn50DeviceQuery = `SELECT dendro_enabled, temp_enabled, device_mode, dendro_force_legacy, dendro_stroke_mm,
	dendro_ratio_at_retracted, dendro_ratio_at_extended, dendro_ratio_zero, dendro_ratio_span, dendro_invert_direction,
	dendro_baseline_position_mm, dendro_baseline_mode_used, dendro_baseline_calibration_signature, chameleon_enabled
	FROM devices WHERE deveui = ? LIMIT 1`

// lsn50Mode is Apply Config's effectiveMode: the frame's own mode, else the
// configured one, else 1.
func lsn50Mode(f *lsn50Uplink, row jsvalue.Value) float64 {
	if f.mode != 0 {
		return float64(f.mode)
	}
	if configured := row.Get("device_mode"); configured.Truthy() {
		return configured.MustNumber()
	}
	return 1
}

// writeLSN50Dendro stores the row of one non-MOD9 uplink from the device row
// and mode ingestAt read. settled is false for a replay; otherwise next
// replaces the previous sample, and nil drops it. diagnostic is set for a new
// Chameleon row. The foreign key refuses the row of an unknown device, as it
// does in the flows.
func writeLSN50Dendro(ctx context.Context, tx *farmConn, f *lsn50Uplink, row jsvalue.Value, mode float64, previous *lsn50DendroSample, now time.Time) (next *lsn50DendroSample, settled bool, diagnostic *lsn50ChameleonDiagnostic, err error) {
	chameleon := f.chameleon()
	dendro := row.Truthy() && row.Get("dendro_enabled").MustNumber() == 1

	stamp, err := f.stamp(now)
	if err != nil {
		return nil, false, nil, err
	}
	timestamp := jsdate.ISOString(stamp)

	// The codec's values come first, the frame's bytes fill what it lacks.
	object := f.event.Get("object")
	temperature, battery := kiwiFinite(object.Get("TempC1")), kiwiFinite(object.Get("BatV"))
	signal, reference := kiwiFinite(object.Get("ADC_CH0V")), kiwiFinite(object.Get("ADC_CH1V"))
	if len(f.raw) >= 7 {
		// A Chameleon frame's temperature is the codec's alone (#840).
		if zoneEnvNullish(temperature) && !chameleon {
			temperature = f.temperature()
		}
		if zoneEnvNullish(battery) {
			battery = f.word(0)
		}
		if zoneEnvNullish(signal) {
			signal = f.word(4)
		}
		// Only a MOD3 frame carries the reference channel.
		if zoneEnvNullish(reference) && f.mode == 3 && len(f.raw) >= 9 {
			reference = f.word(7)
		}
	}
	if row.Get("temp_enabled").MustNumber() != 1 {
		temperature = jsvalue.Nil()
	}

	var reading lsn50DendroReading
	if dendro {
		reading = readLSN50Dendrometer(row, mode, signal, reference)
	}
	var probe lsn50Chameleon
	var tension [3]jsvalue.Value
	calibration := ""
	if chameleon {
		probe = readLSN50Chameleon(object)
		tension, calibration = probe.tension(ctx, tx, row.Get("chameleon_enabled").MustNumber() == 1)
	}
	delta, stem, rebase := jsvalue.Nil(), jsvalue.Nil(), false
	// Delta and stem change use the unclamped position.
	if !zoneEnvNullish(reading.raw) {
		position := reading.raw.Num
		next = &lsn50DendroSample{position, reading.mode, reading.signature}
		if previous != nil && previous.mode == reading.mode && previous.signature == reading.signature {
			delta = lsn50Round(float64(position-previous.positionMm), 1000)
		}
		baseline := kiwiFinite(row.Get("dendro_baseline_position_mm"))
		if zoneEnvNullish(baseline) || row.Get("dendro_baseline_mode_used").OrEmpty().MustString() != reading.mode ||
			row.Get("dendro_baseline_calibration_signature").OrEmpty().MustString() != reading.signature {
			stem, rebase = jsvalue.Num(0), true
		} else {
			stem = jsvalue.Num(jsnum.Round(float64((position - baseline.Num) * 1000)))
		}
	}

	label, observed := jsvalue.Nil(), jsvalue.Nil()
	if mode >= 1 && mode <= 9 {
		label = jsvalue.Str("MOD" + jsnum.String(mode))
	}
	if f.mode != 0 {
		observed = jsvalue.Str(timestamp)
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO device_data (deveui, recorded_at, ext_temperature_c, bat_v, adc_ch0v,
		adc_ch1v, dendro_ratio, dendro_mode_used, dendro_position_raw_mm, dendro_position_mm, dendro_valid, dendro_delta_mm,
		dendro_stem_change_um, dendro_saturated, dendro_saturation_side, lsn50_mode_code, lsn50_mode_label,
		lsn50_mode_observed_at, uplink_key, swt_1, swt_2, swt_3)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(deveui, uplink_key) WHERE uplink_key IS NOT NULL DO NOTHING`,
		f.eui, lsn50RecordedAt(f.eui, timestamp, now), rainArg(temperature), rainArg(battery), rainArg(signal),
		rainArg(reference), rainArg(reading.ratio), rainTextArg(reading.mode), rainArg(reading.raw), rainArg(reading.position),
		rainArg(reading.valid), rainArg(delta), rainArg(stem), reading.saturated, rainArg(reading.side), mode,
		rainArg(label), rainArg(observed), rainTextArg(ingest.EventKey("lsn50", f.event)),
		rainArg(tension[0]), rainArg(tension[1]), rainArg(tension[2]))
	if err != nil {
		return nil, false, nil, err
	}
	if count, err := inserted.RowsAffected(); err != nil || count == 0 {
		return nil, false, nil, err
	}
	if err := lsn50DeadLetter(ctx, tx, f.eui, false); err != nil {
		return nil, false, nil, err
	}
	if chameleon {
		id, err := inserted.LastInsertId()
		if err != nil {
			return nil, false, nil, err
		}
		diagnostic = probe.diagnostic(f, id, timestamp, calibration, battery, signal, reference)
	}
	if rebase {
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET dendro_baseline_position_mm = ?, dendro_baseline_mode_used = ?,
			dendro_baseline_calibration_signature = ?, dendro_baseline_pending = 0,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE deveui = ?`,
			next.positionMm, next.mode, next.signature, f.eui); err != nil {
			return nil, false, nil, err
		}
	}
	return next, true, diagnostic, nil
}

type lsn50DendroReading struct {
	mode, signature             string
	ratio, raw, position, valid jsvalue.Value
	saturated                   float64
	side                        jsvalue.Value
}

// readLSN50Dendrometer is buildDendroDerivedMetrics of osi-dendro-helper over
// the device's calibration columns.
func readLSN50Dendrometer(row jsvalue.Value, mode float64, signal, reference jsvalue.Value) lsn50DendroReading {
	stroke := kiwiFinite(row.Get("dendro_stroke_mm"))
	retracted := kiwiFinite(row.Get("dendro_ratio_at_retracted"))
	extended := kiwiFinite(row.Get("dendro_ratio_at_extended"))
	// The older zero and span pair fills a missing end.
	zero, span := kiwiFinite(row.Get("dendro_ratio_zero")), kiwiFinite(row.Get("dendro_ratio_span"))
	if !zoneEnvNullish(zero) && !zoneEnvNullish(span) {
		if row.Get("dendro_invert_direction").OrEmpty().MustNumber() == 1 {
			zero, span = span, zero
		}
		if zoneEnvNullish(retracted) {
			retracted = zero
		}
		if zoneEnvNullish(extended) {
			extended = span
		}
	}
	part := func(value jsvalue.Value) string {
		if zoneEnvNullish(value) {
			return "null"
		}
		return jsnum.String(value.Num)
	}
	finite := func(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }
	out := lsn50DendroReading{mode: "legacy_single_adc", signature: part(stroke) + "|" + part(retracted) + "|" + part(extended),
		ratio: jsvalue.Nil(), raw: jsvalue.Nil(), position: jsvalue.Nil(), valid: jsvalue.Nil(), side: jsvalue.Nil()}

	forced := row.Get("dendro_force_legacy").OrEmpty().MustNumber() == 1
	if !forced && mode == 3 && !zoneEnvNullish(signal) && !zoneEnvNullish(reference) && reference.Num > 0.05 {
		out.mode, out.valid = "ratio_mod3", jsvalue.Num(0)
		ratio := signal.Num / reference.Num
		if !finite(ratio) {
			return out
		}
		out.ratio, out.valid = lsn50Round(ratio, 1000000), jsvalue.Num(1)
		if zoneEnvNullish(stroke) || zoneEnvNullish(retracted) || zoneEnvNullish(extended) || stroke.Num <= 0 ||
			extended.Num == retracted.Num {
			return out
		}
		position := float64(stroke.Num*float64(out.ratio.Num-retracted.Num)) / float64(extended.Num-retracted.Num)
		if !finite(position) {
			return out
		}
		out.raw = lsn50Round(position, 1000)
		out.position = lsn50Round(math.Min(math.Max(out.raw.Num, 0), stroke.Num), 1000)
		switch {
		case out.raw.Num < 0:
			out.saturated, out.side = 1, jsvalue.Str("low")
		case out.raw.Num > stroke.Num:
			out.saturated, out.side = 1, jsvalue.Str("high")
		}
		return out
	}

	// Legacy: 0 to 2.6 V is 0 to 26 mm.
	if !zoneEnvNullish(signal) {
		out.valid = jsvalue.Num(0)
		if signal.Num >= 0 && signal.Num <= 2.6 {
			out.valid = jsvalue.Num(1)
			out.raw = lsn50Round(float64(signal.Num*10), 1000)
			out.position = out.raw
		}
	}
	return out
}
