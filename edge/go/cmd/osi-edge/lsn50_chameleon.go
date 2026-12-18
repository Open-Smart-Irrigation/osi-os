package main

// Dragino LSN50 Chameleon soil probes: the Chameleon parts of the flows' Decode
// LSN50, Apply Config and Insert Chameleon Reading nodes at 86d3e16c with
// osi-chameleon-helper. lsn50_dendro.go writes the device_data row, with the
// tension in kPa, in the same transaction as a dendrometer on the node. The
// chameleon_readings diagnostic and its link by row id follow in a second one,
// so a diagnostic that fails keeps the row. Calibrations are read from the local
// chameleon_calibrations table only.

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"

	"osi-edge/internal/jsvalue"
)

// lsn50Chameleon is the codec's Chameleon values; one the codec does not give is
// nullish.
type lsn50Chameleon struct {
	version, statusFlags, temperature                           jsvalue.Value
	dataInvalid, i2cMissing, timeout, temperatureFault, idFault jsvalue.Value
	open, ohmComp, ohmRaw                                       [3]jsvalue.Value
	// arrayID is "" unless the codec gives 16 hex digits.
	arrayID string
}

func readLSN50Chameleon(object jsvalue.Value) lsn50Chameleon {
	// The codecs write "NULL" for a value they do not have.
	absent := func(v jsvalue.Value) bool {
		return zoneEnvNullish(v) || v.Kind == jsvalue.String && (len(v.Text) == 0 || v.MustString() == "NULL")
	}
	number := func(key string) jsvalue.Value {
		if v := object.Get(key); !absent(v) {
			return kiwiFinite(v)
		}
		return jsvalue.Nil()
	}
	integer := func(key string) jsvalue.Value {
		n := number(key)
		if zoneEnvNullish(n) {
			return n
		}
		return jsvalue.Num(math.Trunc(n.Num))
	}
	flag := func(key string) jsvalue.Value {
		v := object.Get(key)
		switch {
		case v.Kind == jsvalue.Boolean:
			if v.Bool {
				return jsvalue.Num(1)
			}
			return jsvalue.Num(0)
		case v.Kind == jsvalue.Number && (v.Num == 0 || v.Num == 1):
			return v
		case v.Kind == jsvalue.String && (v.MustString() == "0" || v.MustString() == "1"):
			return jsvalue.Num(v.MustNumber())
		}
		return jsvalue.Nil()
	}

	out := lsn50Chameleon{
		version: integer("Chameleon_Payload_Version"), statusFlags: integer("Chameleon_Status_Flags"),
		temperature: number("Chameleon_TempC"), dataInvalid: flag("Chameleon_Data_Invalid"),
		i2cMissing: flag("Chameleon_I2C_Missing"), timeout: flag("Chameleon_Timeout"),
		temperatureFault: flag("Chameleon_Temp_Fault"), idFault: flag("Chameleon_ID_Fault"),
	}
	for i, channel := range []string{"1", "2", "3"} {
		out.open[i] = flag("Chameleon_CH" + channel + "_Open")
		out.ohmComp[i] = integer("Chameleon_R" + channel + "_Ohm_Comp")
		out.ohmRaw[i] = integer("Chameleon_R" + channel + "_Ohm_Raw")
	}
	if id := object.Get("Chameleon_Array_ID"); !absent(id) {
		out.arrayID = lsn50ChameleonArrayID(id.MustString())
	}
	return out
}

// lsn50ChameleonArrayID is normalizeArrayId: 16 hex digits in upper case, or "".
func lsn50ChameleonArrayID(text string) string {
	if upper := jsvalue.Upper(text); len(upper) == 16 && strings.Trim(upper, "0123456789ABCDEF") == "" {
		return upper
	}
	return ""
}

// lsn50ChameleonCalibration is the array's local calibration row, or an
// undefined value when there is none.
func lsn50ChameleonCalibration(ctx context.Context, tx *farmConn, arrayID string) (jsvalue.Value, error) {
	return rainRow(ctx, tx, `SELECT sensor1_a, sensor1_b, sensor1_c, sensor2_a, sensor2_b, sensor2_c,
		sensor3_a, sensor3_b, sensor3_c FROM chameleon_calibrations WHERE array_id = ?`, arrayID)
}

// lsn50ChameleonKPa is resistanceOhmsToKpa for channel "1", "2" or "3": kPa
// from 0 to 300, or an undefined value when the resistance is not usable.
func lsn50ChameleonKPa(calibration jsvalue.Value, channel string, ohms jsvalue.Value) jsvalue.Value {
	if zoneEnvNullish(ohms) || ohms.Kind == jsvalue.String && len(ohms.Text) == 0 {
		return jsvalue.Value{}
	}
	resistance := ohms.MustNumber()
	// The negated form also refuses text that is not a number.
	if !(resistance > 0 && resistance < 10000000) {
		return jsvalue.Value{}
	}
	coefficient := func(name string) float64 { return calibration.Get("sensor" + channel + "_" + name).MustNumber() }
	kOhm := resistance / 1000
	value := float64(coefficient("a")*math.Log(kOhm)) + float64(coefficient("b")*kOhm) + coefficient("c")
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return jsvalue.Value{}
	}
	return lsn50Round(math.Min(math.Max(value, 0), 300), 100)
}

// lsn50Set reports a flag that is present and 1.
func lsn50Set(flag jsvalue.Value) bool { return flag.Kind == jsvalue.Number && flag.Num == 1 }

// tension is buildChameleonSwtMetrics over the array's local calibration: kPa
// from 0 to 300 for each channel that has a usable resistance, and the status
// the diagnostic records. A disabled probe has a status and no tension.
func (c lsn50Chameleon) tension(ctx context.Context, tx *farmConn, enabled bool) (kpa [3]jsvalue.Value, status string) {
	var calibration jsvalue.Value
	if c.arrayID != "" {
		var err error
		calibration, err = lsn50ChameleonCalibration(ctx, tx, c.arrayID)
		// As in the flows, a failed lookup stores the uplink without tension.
		if err != nil {
			log.Printf("ingest lsn50: chameleon calibration lookup failed: %v", err)
			calibration = jsvalue.Value{}
		}
	}
	if !calibration.Truthy() {
		return kpa, "pending"
	}
	if !enabled || lsn50Set(c.i2cMissing) || lsn50Set(c.timeout) {
		return kpa, "calibrated"
	}
	for i, channel := range []string{"1", "2", "3"} {
		if !lsn50Set(c.open[i]) {
			kpa[i] = lsn50ChameleonKPa(calibration, channel, c.ohmComp[i])
		}
	}
	return kpa, "calibrated"
}

// lsn50ChameleonDiagnostic is one chameleon_readings row and the device_data row
// of the same uplink.
type lsn50ChameleonDiagnostic struct {
	deviceDataID int64
	args         []any
}

// diagnostic is buildReadingRow. A frame whose I2C read failed keeps no
// temperature, array or resistance.
func (c lsn50Chameleon) diagnostic(f *lsn50Uplink, deviceDataID int64, timestamp, status string,
	battery, adc0, adc1 jsvalue.Value) *lsn50ChameleonDiagnostic {
	invalid := lsn50Set(c.dataInvalid) || lsn50Set(c.i2cMissing) || lsn50Set(c.timeout)
	temperature, ohmComp, ohmRaw, arrayID := c.temperature, c.ohmComp, c.ohmRaw, c.arrayID
	dataInvalid, pending := 0, 0
	if invalid {
		dataInvalid, ohmComp, ohmRaw, arrayID = 1, [3]jsvalue.Value{}, [3]jsvalue.Value{}, ""
	}
	if invalid || lsn50Set(c.temperatureFault) {
		temperature = jsvalue.Nil()
	}
	if !zoneEnvNullish(c.statusFlags) && int64(math.Mod(c.statusFlags.Num, 256))&0x80 != 0 {
		pending = 1
	}

	object := f.event.Get("object")
	adc4 := kiwiFinite(object.Get("ADC_CH4V"))
	if zoneEnvNullish(adc4) && f.mode == 3 && len(f.raw) >= 11 {
		adc4 = f.word(9)
	}
	payload := ""
	if data := f.event.Get("data"); data.Truthy() {
		payload = data.MustString()
	}
	integer := func(key string) any {
		n := kiwiFinite(f.event.Get(key))
		if zoneEnvNullish(n) {
			return nil
		}
		return math.Trunc(n.Num)
	}

	return &lsn50ChameleonDiagnostic{deviceDataID: deviceDataID, args: []any{
		f.eui, timestamp, rainArg(c.version), rainArg(c.statusFlags), dataInvalid, pending,
		rainArg(c.i2cMissing), rainArg(c.timeout), rainArg(c.temperatureFault), rainArg(c.idFault),
		rainArg(c.open[0]), rainArg(c.open[1]), rainArg(c.open[2]), rainArg(temperature),
		rainArg(ohmComp[0]), rainArg(ohmComp[1]), rainArg(ohmComp[2]),
		rainArg(ohmRaw[0]), rainArg(ohmRaw[1]), rainArg(ohmRaw[2]),
		rainTextArg(arrayID), rainArg(adc0), rainArg(adc1), rainArg(adc4), rainArg(battery),
		rainTextArg(payload), integer("fPort"), integer("fCnt"), status,
	}}
}

// storeLSN50Chameleon is insertReadingWithLink: the diagnostic and its link are
// one transaction, and a refused link keeps the diagnostic. The device_data row
// is already committed, and a replay of its uplink writes no diagnostic.
func (b *backend) storeLSN50Chameleon(ctx context.Context, d *lsn50ChameleonDiagnostic) error {
	var readingID int64
	var linkErr error
	if err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		inserted, err := tx.ExecContext(ctx, `INSERT INTO chameleon_readings (deveui, recorded_at, payload_version, status_flags,
			data_invalid, comp_pending, i2c_missing, timeout, temp_fault, id_fault, ch1_open, ch2_open, ch3_open, temp_c,
			r1_ohm_comp, r2_ohm_comp, r3_ohm_comp, r1_ohm_raw, r2_ohm_raw, r3_ohm_raw, array_id, adc_ch0v, adc_ch1v, adc_ch4v,
			bat_v, payload_b64, f_port, f_cnt, calibration_status)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, d.args...)
		if err != nil {
			return err
		}
		if readingID, err = inserted.LastInsertId(); err != nil {
			return err
		}
		_, linkErr = tx.ExecContext(ctx, "INSERT INTO chameleon_reading_links (chameleon_reading_id, device_data_id) VALUES (?, ?)",
			readingID, d.deviceDataID)
		return nil
	}); err != nil {
		return fmt.Errorf("chameleon diagnostic not stored, device_data %d kept: %w", d.deviceDataID, err)
	}
	if linkErr != nil {
		return fmt.Errorf("chameleon link failed for reading %d and device_data %d: %w", readingID, d.deviceDataID, linkErr)
	}
	return nil
}
