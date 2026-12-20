package main

// Dendrometer cases of osi-dendro-helper and the LSN50 nodes on synthetic
// TestLSN50 uplinks and a disposable copy of the seed database.

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

const (
	lsn50DendroBaseline = `SELECT dendro_baseline_position_mm AS mm, dendro_baseline_mode_used AS mode,
		dendro_baseline_calibration_signature AS sig, dendro_baseline_pending AS pending FROM devices WHERE deveui='` + lsn50EUI + `'`
	lsn50DendroLast = `SELECT dendro_position_raw_mm AS raw, dendro_position_mm AS mm, dendro_delta_mm AS delta,
		dendro_stem_change_um AS stem, dendro_valid AS valid, dendro_mode_used AS mode, dendro_ratio AS ratio,
		dendro_saturated AS sat, dendro_saturation_side AS side FROM device_data ORDER BY id DESC LIMIT 1`
	lsn50DendroChange = `SELECT dendro_delta_mm AS delta, dendro_stem_change_um AS stem FROM device_data ORDER BY id DESC LIMIT 1`
	lsn50DendroCounts = `SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM dendrometer_readings) AS r`
)

type lsn50DendroHarness struct {
	*lsn50Harness
	dendro *lsn50DendroIngest
}

// newLSN50DendroHarness turns the counter node into an uncalibrated MOD1
// dendrometer with a temperature probe.
func newLSN50DendroHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	h := &lsn50DendroHarness{lsn50Harness: newLSN50Harness(t, "UTC", false), dendro: &lsn50DendroIngest{}}
	h.exec("UPDATE devices SET device_mode=1, dendro_enabled=1, temp_enabled=1")
	return h
}

// calibrate gives a 10 mm stroke from ratio 0.2 to ratio 0.8.
func (h *lsn50DendroHarness) calibrate() {
	h.t.Helper()
	h.exec("UPDATE devices SET dendro_stroke_mm=10, dendro_ratio_at_retracted=0.2, dendro_ratio_at_extended=0.8")
}

// lsn50DendroPayload is 3.3 V, 21.5 C and channel 0 in millivolts; MOD3 adds
// the reference channel.
func lsn50DendroPayload(mode int, signal, reference uint16) []byte {
	frame := make([]byte, 11)
	binary.BigEndian.PutUint16(frame[0:], 3300)
	binary.BigEndian.PutUint16(frame[2:], 215)
	binary.BigEndian.PutUint16(frame[4:], signal)
	frame[6] = byte(mode-1) << 2
	if mode == 3 {
		binary.BigEndian.PutUint16(frame[7:], reference)
	}
	return frame
}

func (h *lsn50DendroHarness) send(body string) error {
	return h.dendro.ingestAt(h.b, context.Background(), ingest.Uplink{Payload: []byte(body)}, h.instant(h.now))
}

func (h *lsn50DendroHarness) mustSend(body string) {
	h.t.Helper()
	if err := h.send(body); err != nil {
		h.t.Fatal(err)
	}
}

// uplink is a new frame on 8 October without delivering it.
func (h *lsn50DendroHarness) uplink(clock string, mode int, signal, reference uint16) string {
	h.seq++
	return lsn50Body("2026-10-08T"+clock+":00Z", lsn50DendroPayload(mode, signal, reference), lsn50ID(fmt.Sprintf("dendro-%d", h.seq)))
}

// read delivers a new frame and returns its body.
func (h *lsn50DendroHarness) read(clock string, mode int, signal, reference uint16) string {
	h.t.Helper()
	body := h.uplink(clock, mode, signal, reference)
	h.mustSend(body)
	return body
}

// everything is what a dendrometer uplink can change.
func (h *lsn50DendroHarness) everything() string {
	h.t.Helper()
	out := h.state()
	for _, table := range []string{"devices", "dendrometer_readings"} {
		out += "\n" + fmt.Sprint(daRows(h.t, h.b, "SELECT * FROM "+table+" ORDER BY 1, 2"))
	}
	return out
}

func TestLSN50DendroLegacyStoredRow(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.read("10:00", 1, 1234, 0)
	h.rows(`SELECT recorded_at, ext_temperature_c AS temp, bat_v, adc_ch0v AS ch0, adc_ch1v AS ch1, lsn50_mode_code AS code,
		lsn50_mode_label AS label, lsn50_mode_observed_at AS observed, length(uplink_key) AS key, rain_delta_status AS rain,
		swt_1 AS swt FROM device_data`,
		`[{"recorded_at":"2026-10-08T10:00:00.000Z","temp":21.5,"bat_v":3.3,"ch0":1.234,"ch1":null,"code":1,"label":"MOD1",
		"observed":"2026-10-08T10:00:00.000Z","key":64,"rain":null,"swt":null}]`)
	h.rows(lsn50DendroLast, `[{"raw":12.34,"mm":12.34,"delta":null,"stem":0,"valid":1,"mode":"legacy_single_adc","ratio":null,
		"sat":0,"side":null}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":12.34,"mode":"legacy_single_adc","sig":"null|null|null","pending":0}]`)
	h.rows(`SELECT position_um AS um, adc_ch0v AS ch0, dendro_mode_used AS mode, is_valid AS valid, recorded_at
		FROM dendrometer_readings`,
		`[{"um":12340,"ch0":1.234,"mode":"legacy_single_adc","valid":1,"recorded_at":"2026-10-08T10:00:00.000Z"}]`)

	h.read("10:10", 1, 1250, 0)
	h.rows(lsn50DendroChange, `[{"delta":0.16,"stem":160}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":12.34,"mode":"legacy_single_adc","sig":"null|null|null","pending":0}]`)
	h.rows(lsn50DendroCounts, `[{"d":2,"r":2}]`)
	// Fifteen dead letters per row and no rain or zone day work.
	h.rows(lsn50Counts, `[{"d":2,"o":0,"q":30}]`)
	h.rows(lsn50ZoneRows, `[{"n":0}]`)
}

func TestLSN50DendroLegacyValidity(t *testing.T) {
	for _, c := range []struct {
		name     string
		signal   uint16
		want, mm string
		readings int
	}{
		{"zero volts", 0, `"raw":0,"mm":0,"stem":0,"valid":1`, "0", 1},
		{"upper limit", 2600, `"raw":26,"mm":26,"stem":0,"valid":1`, "26", 1},
		{"above the range", 2601, `"raw":null,"mm":null,"stem":null,"valid":0`, "null", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			h.read("10:00", 1, c.signal, 0)
			h.rows(lsn50DendroLast, `[{`+c.want+`,"delta":null,"mode":"legacy_single_adc","ratio":null,"sat":0,"side":null}]`)
			h.rows(lsn50DendroCounts, fmt.Sprintf(`[{"d":1,"r":%d}]`, c.readings))
			h.rows(`SELECT dendro_baseline_position_mm AS mm FROM devices`, `[{"mm":`+c.mm+`}]`)
		})
	}
	t.Run("an invalid reading restarts the delta", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		h.read("10:00", 1, 1000, 0)
		h.read("10:10", 1, 3000, 0)
		h.read("10:20", 1, 1100, 0)
		h.rows(lsn50DendroChange, `[{"delta":null,"stem":1000}]`)
	})
	t.Run("no ADC value at all", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		h.mustSend(`{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"Dragino node"},
			"time":"2026-10-08T10:00:00Z","object":{"BatV":3.1},"deduplicationId":"no-adc"}`)
		h.rows(lsn50DendroLast, `[{"raw":null,"mm":null,"delta":null,"stem":null,"valid":null,"mode":"legacy_single_adc",
			"ratio":null,"sat":0,"side":null}]`)
		h.rows(lsn50DendroCounts, `[{"d":1,"r":0}]`)
	})
}

func TestLSN50DendroRatioMod3(t *testing.T) {
	const zeroSpan = "dendro_stroke_mm=10, dendro_ratio_zero=0.2, dendro_ratio_span=0.8"
	const calibrated = "dendro_stroke_mm=10, dendro_ratio_at_retracted=0.2, dendro_ratio_at_extended=0.8"
	for _, c := range []struct {
		name              string
		columns           string
		signal, reference uint16
		want              string
		readings          int
	}{
		{"middle", calibrated, 1000, 2000, `"raw":5,"mm":5,"valid":1,"mode":"ratio_mod3","ratio":0.5,"sat":0,"side":null`, 1},
		{"retracted end", calibrated, 400, 2000, `"raw":0,"mm":0,"valid":1,"mode":"ratio_mod3","ratio":0.2,"sat":0,"side":null`, 1},
		{"extended end", calibrated, 1600, 2000, `"raw":10,"mm":10,"valid":1,"mode":"ratio_mod3","ratio":0.8,"sat":0,"side":null`, 1},
		{"saturated low", calibrated, 200, 2000,
			`"raw":-1.667,"mm":0,"valid":1,"mode":"ratio_mod3","ratio":0.1,"sat":1,"side":"low"`, 1},
		{"saturated high", calibrated, 1800, 2000,
			`"raw":11.667,"mm":10,"valid":1,"mode":"ratio_mod3","ratio":0.9,"sat":1,"side":"high"`, 1},
		{"uncalibrated", "dendro_stroke_mm=NULL", 1000, 3000,
			`"raw":null,"mm":null,"valid":1,"mode":"ratio_mod3","ratio":0.333333,"sat":0,"side":null`, 0},
		{"zero stroke", "dendro_stroke_mm=0, dendro_ratio_at_retracted=0.2, dendro_ratio_at_extended=0.8", 1000, 2000,
			`"raw":null,"mm":null,"valid":1,"mode":"ratio_mod3","ratio":0.5,"sat":0,"side":null`, 0},
		{"zero and span", zeroSpan, 600, 2000, `"raw":1.667,"mm":1.667,"valid":1,"mode":"ratio_mod3","ratio":0.3,"sat":0,"side":null`, 1},
		{"zero and span inverted", zeroSpan + ", dendro_invert_direction=1", 600, 2000,
			`"raw":8.333,"mm":8.333,"valid":1,"mode":"ratio_mod3","ratio":0.3,"sat":0,"side":null`, 1},
		{"reference too small", calibrated, 1000, 50,
			`"raw":10,"mm":10,"valid":1,"mode":"legacy_single_adc","ratio":null,"sat":0,"side":null`, 1},
		{"forced legacy", calibrated + ", dendro_force_legacy=1", 1000, 2000,
			`"raw":10,"mm":10,"valid":1,"mode":"legacy_single_adc","ratio":null,"sat":0,"side":null`, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			h.exec("UPDATE devices SET " + c.columns)
			h.read("10:00", 3, c.signal, c.reference)
			stem := "0"
			if c.readings == 0 {
				stem = "null"
			}
			h.rows(lsn50DendroLast, `[{`+c.want+`,"delta":null,"stem":`+stem+`}]`)
			h.rows(lsn50DendroCounts, fmt.Sprintf(`[{"d":1,"r":%d}]`, c.readings))
			h.rows(`SELECT adc_ch1v AS ch1, lsn50_mode_label AS label FROM device_data`,
				fmt.Sprintf(`[{"ch1":%g,"label":"MOD3"}]`, float64(c.reference)/1000))
		})
	}
}

func TestLSN50DendroBaselineAndCalibrationReset(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.calibrate()
	// A baseline the flows stored is kept, not re-established.
	h.exec(`UPDATE devices SET dendro_baseline_position_mm=4, dendro_baseline_mode_used='ratio_mod3',
		dendro_baseline_calibration_signature='10|0.2|0.8', updated_at='2026-01-01'`)
	h.read("10:00", 3, 1000, 2000)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":1000}]`)
	h.rows(`SELECT dendro_baseline_position_mm AS mm, updated_at FROM devices`, `[{"mm":4,"updated_at":"2026-01-01"}]`)
	h.read("10:10", 3, 1120, 2000)
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":2000}]`)

	h.exec("UPDATE devices SET dendro_stroke_mm=20")
	h.read("10:20", 3, 1000, 2000)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":0}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":10,"mode":"ratio_mod3","sig":"20|0.2|0.8","pending":0}]`)
	h.rows(`SELECT COUNT(*) AS n FROM devices WHERE updated_at='2026-01-01'`, `[{"n":0}]`)

	h.exec("UPDATE devices SET dendro_force_legacy=1")
	h.read("10:30", 3, 1000, 2000)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":0}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":10,"mode":"legacy_single_adc","sig":"20|0.2|0.8","pending":0}]`)
	h.read("10:40", 3, 1100, 2000)
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":1000}]`)

	// The baseline reset route clears the stored baseline, not the delta.
	h.exec("UPDATE devices SET dendro_baseline_position_mm=NULL, dendro_baseline_pending=1")
	h.read("10:50", 3, 1200, 2000)
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":0}]`)
	h.rows(lsn50DendroBaseline, `[{"mm":12,"mode":"legacy_single_adc","sig":"20|0.2|0.8","pending":0}]`)
}

func TestLSN50DendroReplayAndRestart(t *testing.T) {
	for _, c := range []struct{ name, identity string }{
		{"deduplication id", `,"deduplicationId":"dendro-replay-%d"`},
		{"frame counter", `,"devAddr":"01000001","fCnt":%d`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			count := 0
			body := func(clock string, signal uint16) string {
				count++
				return lsn50Body("2026-10-08T"+clock+":00Z", lsn50DendroPayload(1, signal, 0), fmt.Sprintf(c.identity, count))
			}
			first, second := body("10:00", 1000), body("10:10", 1100)
			h.mustSend(first)
			h.mustSend(second)
			before := h.everything()
			h.mustSend(first)
			h.mustSend(second)
			if after := h.everything(); after != before {
				t.Errorf("a replay changed the database:\n%s\n%s", before, after)
			}
			// Neither replay moved the previous sample.
			h.mustSend(body("10:20", 1300))
			h.rows(lsn50DendroChange, `[{"delta":2,"stem":3000}]`)
			h.mustSend(first)
			last := body("10:30", 1400)
			h.mustSend(last)
			h.rows(lsn50DendroChange, `[{"delta":1,"stem":4000}]`)

			h.restart()
			h.dendro = &lsn50DendroIngest{}
			before = h.everything()
			h.mustSend(last)
			if after := h.everything(); after != before {
				t.Errorf("a replay after restart changed the database:\n%s\n%s", before, after)
			}
			// As in the flows, the delta starts over; the baseline is stored.
			h.mustSend(body("10:40", 1500))
			h.rows(lsn50DendroChange, `[{"delta":null,"stem":5000}]`)

			// A replay under a new calibration does not move the baseline.
			h.calibrate()
			h.exec("UPDATE devices SET dendro_stroke_mm=20")
			before = h.everything()
			h.mustSend(last)
			if after := h.everything(); after != before {
				t.Errorf("a replay rebased the device:\n%s\n%s", before, after)
			}
		})
	}
	t.Run("in flight together", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		body := h.uplink("10:00", 1, 1000, 0)
		errs := make([]error, 8)
		start := make(chan struct{})
		var wait sync.WaitGroup
		for i := range errs {
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				errs[i] = h.send(body)
			}()
		}
		close(start)
		wait.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("delivery %d: %v", i, err)
			}
		}
		h.rows(lsn50DendroCounts, `[{"d":1,"r":1}]`)
	})
}

func TestLSN50DendroRollback(t *testing.T) {
	for _, c := range []struct{ name, event string }{
		{"data row", "BEFORE INSERT ON device_data"},
		{"analytics reading", "BEFORE INSERT ON dendrometer_readings"},
		{"baseline", "BEFORE UPDATE OF dendro_baseline_position_mm ON devices"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			h.read("10:00", 1, 1000, 0)
			// A new calibration makes the next frame rebase.
			h.exec("UPDATE devices SET dendro_stroke_mm=10",
				"CREATE TRIGGER test_reject "+c.event+" BEGIN SELECT RAISE(ABORT,'test rejection'); END")
			failed := h.uplink("10:10", 1, 1500, 0)
			before := h.everything()
			if err := h.send(failed); err == nil || !strings.Contains(err.Error(), "test rejection") {
				t.Fatalf("expected the rejection, got %v", err)
			}
			if after := h.everything(); after != before {
				t.Fatalf("a failed uplink changed the database:\n%s\n%s", before, after)
			}
			// The previous sample is still the first frame's.
			h.exec("DROP TRIGGER test_reject", "UPDATE devices SET dendro_stroke_mm=NULL")
			h.read("10:20", 1, 1100, 0)
			h.rows(lsn50DendroChange, `[{"delta":1,"stem":1000}]`)
			// Decode LSN50's guard recorded the failed uplink, so a redelivery is
			// dropped until the guard forgets it ten minutes on.
			h.mustSend(failed)
			h.rows(lsn50DendroCounts, `[{"d":2,"r":2}]`)
			h.now = "2026-10-10T00:10:01.000Z"
			h.mustSend(failed)
			h.rows(lsn50DendroCounts, `[{"d":3,"r":3}]`)
			h.rows(lsn50DendroChange, `[{"delta":4,"stem":5000}]`)
		})
	}
}

func TestLSN50DendroOwnership(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	frame := lsn50DendroPayload(1, 1000, 0)
	modeless := `{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"Dragino node"},"time":"` + at +
		`","object":{"ADC_CH0V":1},"deduplicationId":"modeless"}`
	v3 := make([]byte, 41)
	copy(v3, lsn50DendroPayload(3, 1000, 0))
	v3[8] = 3
	for _, c := range []struct{ name, setup, body string }{
		{"WATERMARK port", "", strings.Replace(lsn50Body(at, frame, lsn50ID("wm")), `"fPort":2`, `"fPort":11`, 1)},
		{"undecoded Chameleon V3", "", lsn50Body(at, v3, lsn50ID("v3"))},
		{"other profile", "", strings.Replace(lsn50Body(at, frame, lsn50ID("kiwi")), "TestLSN50 profile", "KIWI", 1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			if c.setup != "" {
				h.exec(c.setup)
			}
			before := h.everything()
			h.mustSend(c.body)
			if after := h.everything(); after != before {
				t.Errorf("the uplink changed the database:\n%s\n%s", before, after)
			}
		})
	}
	// The flows' insert fails on the foreign key and nothing is stored.
	t.Run("unknown device", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		before := h.everything()
		err := h.send(strings.Replace(lsn50Body(at, frame, lsn50ID("unknown")), lsn50EUI, "A840410000000009", 1))
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("expected the foreign key to refuse the row, got %v", err)
		}
		if after := h.everything(); after != before {
			t.Errorf("the uplink changed the database:\n%s\n%s", before, after)
		}
	})
	t.Run("a short tagged frame is stock MOD3", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		h.mustSend(lsn50Body(at, v3[:40], lsn50ID("short-v3")))
		h.rows(lsn50DendroCounts, `[{"d":1,"r":1}]`)
	})
	t.Run("each mode goes to its writer", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		for _, body := range []string{lsn50Body(at, frame, lsn50ID("both-mod1")),
			lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(1, 1), lsn50ID("both-mod9")),
			strings.Replace(modeless, "modeless", "configured-mod1", 1)} {
			h.mustSend(body)
		}
		h.exec("UPDATE devices SET device_mode=9")
		h.mustSend(modeless)
		h.rows(`SELECT lsn50_mode_code AS mode, dendro_position_mm AS mm, rain_count_cumulative AS rain, rain_delta_status AS rs
			FROM device_data ORDER BY id`,
			`[{"mode":1,"mm":10,"rain":null,"rs":null},{"mode":9,"mm":null,"rain":1,"rs":"first_sample"},
			{"mode":1,"mm":10,"rain":null,"rs":null},{"mode":9,"mm":null,"rain":null,"rs":"missing_current"}]`)
	})
}

func TestLSN50DendroDeltaResets(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.read("10:00", 1, 1000, 0)
	// A Chameleon frame is read by the dendrometer too, and moves the sample.
	h.mustSend(lsn50Body("2026-10-08T10:05:00Z", lsn50DendroPayload(1, 1050, 0),
		lsn50ID("cham")+`,"object":{"Chameleon_Payload_Version":2}`))
	h.read("10:10", 1, 1100, 0)
	h.rows(lsn50DendroChange, `[{"delta":0.5,"stem":1000}]`)

	// A MOD9 frame is the counter writer's and drops the previous sample.
	h.mustSend(lsn50Body("2026-10-08T10:20:00Z", lsn50Payload(1, 1), lsn50ID("to-mod9")))
	h.read("10:30", 1, 1200, 0)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":2000}]`)

	// A frame without the dendrometer is stored without its channels.
	h.exec("UPDATE devices SET dendro_enabled=0")
	h.read("10:40", 1, 1300, 0)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":null}]`)
	h.exec("UPDATE devices SET dendro_enabled=1")
	h.read("10:50", 1, 1400, 0)
	h.rows(lsn50DendroChange, `[{"delta":null,"stem":4000}]`)
	h.rows(lsn50DendroCounts, `[{"d":7,"r":5}]`)
}

func TestLSN50DendroCodecValuesAndModeFields(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.calibrate()
	h.exec("UPDATE devices SET temp_enabled=0")
	// The codec's values win over the frame's bytes.
	h.mustSend(lsn50Body("2026-10-08T10:00:00Z", lsn50DendroPayload(3, 1000, 2000),
		lsn50ID("codec")+`,"object":{"TempC1":19,"BatV":3.1,"ADC_CH0V":1.2,"ADC_CH1V":"2"}`))
	h.rows(`SELECT ext_temperature_c AS temp, bat_v, adc_ch0v AS ch0, adc_ch1v AS ch1, dendro_ratio AS ratio FROM device_data`,
		`[{"temp":null,"bat_v":3.1,"ch0":1.2,"ch1":2,"ratio":0.6}]`)

	// Without a frame mode the configured one applies and nothing was observed.
	h.exec("UPDATE devices SET device_mode=3")
	h.mustSend(`{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"Dragino node"},"time":"2026-10-08T10:10:00Z",
		"object":{"ADC_CH0V":1,"ADC_CH1V":2},"deduplicationId":"configured"}`)
	h.rows(`SELECT lsn50_mode_code AS code, lsn50_mode_label AS label, lsn50_mode_observed_at AS observed,
		dendro_mode_used AS mode, dendro_position_mm AS mm FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"code":3,"label":"MOD3","observed":null,"mode":"ratio_mod3","mm":5}]`)

	h.now = "2026-10-08T10:20:00.000Z"
	h.read("12:00", 3, 1000, 2000)
	h.rows(`SELECT recorded_at, lsn50_mode_observed_at AS observed FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"recorded_at":"2026-10-08T10:20:00.000Z","observed":"2026-10-08T12:00:00.000Z"}]`)

	invalid := strings.Replace(h.uplink("10:30", 3, 1000, 2000), "2026-10-08T10:30:00Z", "not a time", 1)
	before := h.everything()
	if err := h.send(invalid); err == nil || !strings.Contains(err.Error(), "invalid uplink time") {
		t.Fatalf("expected the invalid time, got %v", err)
	}
	if h.everything() != before {
		t.Fatal("an invalid uplink changed the database")
	}

	// The profile id alone selects the writer.
	t.Setenv("CHIRPSTACK_PROFILE_LSN50", "test-lsn50-profile-id")
	h.mustSend(strings.Replace(h.uplink("10:15", 3, 1000, 2000), `"deviceProfileName":"TestLSN50 profile"`,
		`"deviceProfileId":"test-lsn50-profile-id"`, 1))
	h.rows(lsn50DendroCounts, `[{"d":4,"r":4}]`)
}

func TestLSN50DendroHistoryAndDailyReadback(t *testing.T) {
	h := newLSN50DendroHarness(t)
	for _, c := range []struct {
		clock  string
		signal uint16
	}{{"05:00", 1200}, {"05:30", 1200}, {"06:00", 1200}, {"13:00", 1190}, {"14:00", 1190}, {"15:00", 1190}} {
		h.read(c.clock, 1, c.signal, 0)
	}

	start, end, ok := sensorHistoryWindow(24, h.instant("2026-10-09T00:00:00Z"))
	if !ok {
		t.Fatal("invalid window")
	}
	history, err := h.b.dendroHistory(context.Background(), lsn50EUI, 24, start, end, []any{1.0})
	if err != nil {
		t.Fatal(err)
	}
	if history.Kind != jsvalue.Array || len(history.List) != 6 {
		t.Fatalf("history %v", history)
	}
	daEqual(t, "first afternoon point", history.List[3], daJSON(t, `{"t":"2026-10-08T13:00:00.000Z","position_raw_mm":11.9,
		"position_mm":11.9,"delta_mm":-0.1,"stem_change_um":-100,"adc_v":1.19,"adc_ch0v":1.19,"adc_ch1v":null,
		"dendro_ratio":null,"dendro_mode_used":"legacy_single_adc","saturated":0,"saturation_side":null,"valid":1}`))

	if _, err := h.b.computeDendroAnalytics(context.Background(), h.instant("2026-10-09T10:00:00Z")); err != nil {
		t.Fatal(err)
	}
	h.rows(`SELECT date, d_max_um AS max, d_min_um AS min, mds_um AS mds, valid_readings_count AS n, d_max_time AS at_max,
		d_min_time AS at_min FROM dendrometer_daily WHERE deveui='`+lsn50EUI+`'`,
		`[{"date":"2026-10-08","max":12000,"min":11900,"mds":100,"n":6,"at_max":"05:00","at_min":"13:00"}]`)
}

// On a linked gateway each stored dendrometer row is one append event.
func TestLSN50DendroLinkedOutbox(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	h.read("10:00", 1, 1234, 0)
	h.read("10:10", 1, 1250, 0)
	h.rows(lsn50DendroCounts, `[{"d":2,"r":2}]`)
	h.rows(`SELECT (SELECT COUNT(*) FROM device_data) AS d,
		(SELECT COUNT(*) FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED') AS o`, `[{"d":2,"o":2}]`)
}
