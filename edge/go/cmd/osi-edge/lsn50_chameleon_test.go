package main

// The ingest cases of scripts/test-chameleon-reading-link-ingest.js, plus local
// calibration and frame routing, on synthetic TestLSN50 uplinks and a disposable
// copy of the seed database.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
)

const (
	lsn50ChameleonCounts = `SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM chameleon_readings) AS c,
		(SELECT COUNT(*) FROM chameleon_reading_links) AS l`
	lsn50ChameleonTension = `SELECT swt_1, swt_2, swt_3 FROM device_data ORDER BY id`
	lsn50ChameleonLinks   = `SELECT dd.swt_1 AS swt, cr.r1_ohm_comp AS r1, cr.deveui AS eui FROM chameleon_reading_links l
		JOIN device_data dd ON dd.id = l.device_data_id AND dd.deveui = '` + lsn50EUI + `'
		JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id ORDER BY dd.id`
)

// lsn50ChameleonCalibrate stores the test array's calibration, the same for all
// three channels: kPa = a*ln(kOhm) + b*kOhm + c.
func lsn50ChameleonCalibrate(h *lsn50DendroHarness, a, b, c float64) {
	h.t.Helper()
	channel := fmt.Sprintf("%g,%g,%g", a, b, c)
	h.exec(`INSERT OR REPLACE INTO chameleon_calibrations (array_id, sensor_id, sensor1_a, sensor1_b, sensor1_c, sensor2_a,
		sensor2_b, sensor2_c, sensor3_a, sensor3_b, sensor3_c, source, fetched_at)
		VALUES ('AABBCCDDEEFF0011','S-TEST',` + channel + `,` + channel + `,` + channel + `,'test','2026-01-01')`)
}

// newLSN50ChameleonHarness turns the counter node into a Chameleon node without
// a dendrometer; 20000 Ohm is 20 kPa.
func newLSN50ChameleonHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	h := newLSN50DendroHarness(t)
	h.exec("UPDATE devices SET dendro_enabled=0, chameleon_enabled=1")
	lsn50ChameleonCalibrate(h, 0, 1, 0)
	return h
}

// lsn50ChameleonBody is a MOD3 uplink with the codec's Chameleon object; change
// replaces members of the object.
func lsn50ChameleonBody(at, id string, signal uint16, change map[string]any) string {
	object := map[string]any{
		"Chameleon_Payload_Version": 2, "Chameleon_Status_Flags": 0, "Chameleon_I2C_Missing": false,
		"Chameleon_Timeout": false, "Chameleon_Temp_Fault": false, "Chameleon_ID_Fault": false,
		"Chameleon_CH1_Open": false, "Chameleon_CH2_Open": false, "Chameleon_CH3_Open": false, "Chameleon_TempC": 21.25,
		"Chameleon_R1_Ohm_Comp": 20000, "Chameleon_R2_Ohm_Comp": 30000, "Chameleon_R3_Ohm_Comp": 40000,
		"Chameleon_R1_Ohm_Raw": 20100, "Chameleon_R2_Ohm_Raw": 30100, "Chameleon_R3_Ohm_Raw": 40100,
		"Chameleon_Array_ID": "aabbccddeeff0011",
	}
	maps.Copy(object, change)
	data, err := json.Marshal(object)
	if err != nil {
		panic(err)
	}
	return lsn50Body(at, lsn50DendroPayload(3, signal, 2000), lsn50ID(id)+`,"fCnt":7,"object":`+string(data))
}

// lsn50ChameleonEverything is what a Chameleon uplink can change.
func lsn50ChameleonEverything(h *lsn50DendroHarness) string {
	h.t.Helper()
	out := h.everything()
	for _, table := range []string{"chameleon_readings", "chameleon_reading_links"} {
		out += "\n" + fmt.Sprint(daRows(h.t, h.b, "SELECT * FROM "+table+" ORDER BY 1, 2"))
	}
	return out
}

func TestLSN50ChameleonStoredRows(t *testing.T) {
	h := newLSN50ChameleonHarness(t)
	h.mustSend(lsn50ChameleonBody("2026-10-08T10:00:00Z", "stored", 1000, nil))
	h.rows(`SELECT recorded_at, swt_1, swt_2, swt_3, ext_temperature_c AS temp, bat_v, adc_ch0v AS ch0, adc_ch1v AS ch1,
		lsn50_mode_label AS label, lsn50_mode_observed_at AS observed, dendro_mode_used AS mode, dendro_saturated AS sat,
		dendro_position_mm AS mm, length(uplink_key) AS key FROM device_data`,
		`[{"recorded_at":"2026-10-08T10:00:00.000Z","swt_1":20,"swt_2":30,"swt_3":40,"temp":null,"bat_v":3.3,"ch0":1,"ch1":2,
		"label":"MOD3","observed":"2026-10-08T10:00:00.000Z","mode":null,"sat":0,"mm":null,"key":64}]`)
	h.rows(`SELECT deveui, recorded_at, payload_version AS version, status_flags AS status, data_invalid AS bad,
		comp_pending AS pending, i2c_missing AS i2c, timeout, temp_fault, id_fault, ch1_open, ch2_open, ch3_open, temp_c,
		r1_ohm_comp AS r1, r2_ohm_comp AS r2, r3_ohm_comp AS r3, r1_ohm_raw AS raw1, r2_ohm_raw AS raw2,
		r3_ohm_raw AS raw3, array_id, adc_ch0v AS ch0, adc_ch1v AS ch1, adc_ch4v AS ch4, bat_v, payload_b64, f_port, f_cnt,
		calibration_status AS calibration FROM chameleon_readings`,
		`[{"deveui":"`+lsn50EUI+`","recorded_at":"2026-10-08T10:00:00.000Z","version":2,"status":0,"bad":0,"pending":0,"i2c":0,
		"timeout":0,"temp_fault":0,"id_fault":0,"ch1_open":0,"ch2_open":0,"ch3_open":0,"temp_c":21.25,"r1":20000,"r2":30000,
		"r3":40000,"raw1":20100,"raw2":30100,"raw3":40100,"array_id":"AABBCCDDEEFF0011","ch0":1,"ch1":2,"ch4":0,"bat_v":3.3,
		"payload_b64":"`+base64.StdEncoding.EncodeToString(lsn50DendroPayload(3, 1000, 2000))+`","f_port":2,"f_cnt":7,
		"calibration":"calibrated"}]`)
	h.rows(lsn50ChameleonLinks, `[{"swt":20,"r1":20000,"eui":"`+lsn50EUI+`"}]`)
	h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
	h.rows(lsn50DendroCounts, `[{"d":1,"r":0}]`)
}

func TestLSN50ChameleonLocalCalibration(t *testing.T) {
	for _, c := range []struct {
		name          string
		a, b, c       float64
		setup         string
		change        map[string]any
		tension, want string
	}{
		{"log term rounded", 10, 1, 5, "", map[string]any{"Chameleon_R1_Ohm_Comp": 2000, "Chameleon_R2_Ohm_Comp": 1000,
			"Chameleon_R3_Ohm_Comp": 2000}, `"swt_1":13.93,"swt_2":6,"swt_3":13.93`, "calibrated"},
		{"clamped to 0 and 300", 0, 1, -25, "", map[string]any{"Chameleon_R3_Ohm_Comp": 500000},
			`"swt_1":0,"swt_2":5,"swt_3":300`, "calibrated"},
		{"disabled probe", 0, 1, 0, "UPDATE devices SET chameleon_enabled=0", nil,
			`"swt_1":null,"swt_2":null,"swt_3":null`, "calibrated"},
		{"no calibration", 0, 1, 0, "DELETE FROM chameleon_calibrations", nil,
			`"swt_1":null,"swt_2":null,"swt_3":null`, "pending"},
		{"another array", 0, 1, 0, "", map[string]any{"Chameleon_Array_ID": "0011223344556677"},
			`"swt_1":null,"swt_2":null,"swt_3":null`, "pending"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			lsn50ChameleonCalibrate(h, c.a, c.b, c.c)
			if c.setup != "" {
				h.exec(c.setup)
			}
			h.mustSend(lsn50ChameleonBody("2026-10-08T10:00:00Z", "calibration", 1000, c.change))
			h.rows(lsn50ChameleonTension, `[{`+c.tension+`}]`)
			h.rows(`SELECT calibration_status AS status FROM chameleon_readings`, `[{"status":"`+c.want+`"}]`)
			h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
		})
	}
}

func TestLSN50ChameleonInvalidChannels(t *testing.T) {
	const none = `"swt_1":null,"swt_2":null,"swt_3":null`
	const all = `"swt_1":20,"swt_2":30,"swt_3":40`
	const array = `"array_id":"AABBCCDDEEFF0011"`
	const kept = `"r1":20000,"r2":30000,"r3":40000,"raw1":20100`
	const valid = `"bad":0,"pending":0,"temp_c":21.25,"status":"calibrated",`
	const cleared = `"bad":1,"pending":0,"temp_c":null,"status":"calibrated","array_id":null,
		"r1":null,"r2":null,"r3":null,"raw1":null`
	for _, c := range []struct {
		name          string
		change        map[string]any
		tension, want string
	}{
		{"open channel", map[string]any{"Chameleon_CH2_Open": true, "Chameleon_R2_Ohm_Comp": "NULL"},
			`"swt_1":20,"swt_2":null,"swt_3":40`, valid + array + `,"r1":20000,"r2":null,"r3":40000,"raw1":20100`},
		{"open flag beats a resistance", map[string]any{"Chameleon_CH3_Open": 1},
			`"swt_1":20,"swt_2":30,"swt_3":null`, valid + array + `,` + kept},
		{"resistance out of range", map[string]any{"Chameleon_R1_Ohm_Comp": 0, "Chameleon_R2_Ohm_Comp": 10000000,
			"Chameleon_R3_Ohm_Comp": "NULL"}, none, valid + array + `,"r1":0,"r2":10000000,"r3":null,"raw1":20100`},
		{"I2C missing", map[string]any{"Chameleon_I2C_Missing": true}, none, cleared},
		{"timeout", map[string]any{"Chameleon_Timeout": true}, none, cleared},
		{"temperature fault", map[string]any{"Chameleon_Temp_Fault": true}, all,
			`"bad":0,"pending":0,"temp_c":null,"status":"calibrated",` + array + `,` + kept},
		{"compensation pending", map[string]any{"Chameleon_Status_Flags": 128}, all,
			`"bad":0,"pending":1,"temp_c":21.25,"status":"calibrated",` + array + `,` + kept},
		{"short array id", map[string]any{"Chameleon_Array_ID": "AABB"}, none,
			`"bad":0,"pending":0,"temp_c":21.25,"status":"pending","array_id":null,` + kept},
		{"no array id", map[string]any{"Chameleon_Array_ID": "NULL"}, none,
			`"bad":0,"pending":0,"temp_c":21.25,"status":"pending","array_id":null,` + kept},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			h.mustSend(lsn50ChameleonBody("2026-10-08T10:00:00Z", "invalid", 1000, c.change))
			h.rows(lsn50ChameleonTension, `[{`+c.tension+`}]`)
			h.rows(`SELECT data_invalid AS bad, comp_pending AS pending, temp_c, array_id, r1_ohm_comp AS r1, r2_ohm_comp AS r2,
				r3_ohm_comp AS r3, r1_ohm_raw AS raw1, calibration_status AS status FROM chameleon_readings`, `[{`+c.want+`}]`)
			h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
		})
	}
}

func TestLSN50ChameleonUnreadV3(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	v3 := make([]byte, 41)
	copy(v3, lsn50DendroPayload(3, 1000, 2000))
	v3[8] = 3
	for _, c := range []struct{ name, object string }{
		{"no object", ""},
		{"stock object", `,"object":{"TempC1":20,"BatV":3}`},
		{"decoded as version 2", `,"object":{"Chameleon_Payload_Version":2}`},
		{"version as text", `,"object":{"Chameleon_Payload_Version":"3"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			// Nothing of the frame is stored, the dendrometer's channels included.
			h.exec("UPDATE devices SET dendro_enabled=1")
			before := lsn50ChameleonEverything(h)
			h.mustSend(lsn50Body(at, v3, lsn50ID("v3")+c.object))
			if after := lsn50ChameleonEverything(h); after != before {
				t.Errorf("an unread V3 frame changed the database:\n%s\n%s", before, after)
			}
		})
	}
	t.Run("decoded as version 3", func(t *testing.T) {
		h := newLSN50ChameleonHarness(t)
		h.mustSend(lsn50Body(at, v3, lsn50ID("v3")+`,"object":{"Chameleon_Payload_Version":3,"Chameleon_R1_Ohm_Comp":20000,
			"Chameleon_Array_ID":"AABBCCDDEEFF0011"}`))
		h.rows(lsn50ChameleonTension, `[{"swt_1":20,"swt_2":null,"swt_3":null}]`)
		h.rows(`SELECT payload_version AS version FROM chameleon_readings`, `[{"version":3}]`)
		h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
	})
}

func TestLSN50ChameleonFrameRouting(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	const object = `,"object":{"Chameleon_Payload_Version":2}`
	// A MOD9 frame is the counter writer's, configured or observed, and stores
	// no Chameleon reading.
	for _, c := range []struct{ name, setup, body string }{
		{"observed MOD9", "", lsn50Body(at, lsn50Payload(1, 1), lsn50ID("mod9")+object)},
		{"configured MOD9 without a frame mode", "UPDATE devices SET device_mode=9",
			`{"deviceInfo":{"devEui":"` + lsn50EUI + `","deviceProfileName":"Dragino node"},"time":"` + at + `"` + object + `}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			if c.setup != "" {
				h.exec(c.setup)
			}
			h.mustSend(c.body)
			h.rows(lsn50ChameleonCounts, `[{"d":1,"c":0,"l":0}]`)
			h.rows(`SELECT lsn50_mode_code AS mode, swt_1 FROM device_data`, `[{"mode":9,"swt_1":null}]`)
		})
	}
	for _, c := range []struct{ name, setup, body string }{
		{"WATERMARK port", "",
			strings.Replace(lsn50ChameleonBody(at, "watermark", 1000, nil), `"fPort":2`, `"fPort":11`, 1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			if c.setup != "" {
				h.exec(c.setup)
			}
			before := lsn50ChameleonEverything(h)
			h.mustSend(c.body)
			if after := lsn50ChameleonEverything(h); after != before {
				t.Errorf("the uplink changed the database:\n%s\n%s", before, after)
			}
		})
	}
}

func TestLSN50ChameleonClampedTimestampLinksByID(t *testing.T) {
	h := newLSN50ChameleonHarness(t)
	h.mustSend(lsn50ChameleonBody("2020-01-01T00:00:00Z", "clamped", 1000, nil))
	h.rows(`SELECT dd.recorded_at AS data_at, cr.recorded_at AS reading_at FROM chameleon_reading_links l
		JOIN device_data dd ON dd.id = l.device_data_id JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id`,
		`[{"data_at":"`+lsn50Later+`","reading_at":"2020-01-01T00:00:00.000Z"}]`)
}

func TestLSN50ChameleonSameTimestampLinksOwnRows(t *testing.T) {
	h := newLSN50ChameleonHarness(t)
	errs := make([]error, 8)
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i := range errs {
		body := lsn50ChameleonBody("2026-10-08T10:00:00Z", fmt.Sprintf("together-%d", i), 1000,
			map[string]any{"Chameleon_R1_Ohm_Comp": 1000 * (i + 1)})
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
	h.rows(lsn50ChameleonCounts, `[{"d":8,"c":8,"l":8}]`)
	h.rows(`SELECT COUNT(DISTINCT dd.id) AS n, SUM(dd.swt_1 * 1000 = cr.r1_ohm_comp) AS paired,
		SUM(dd.swt_1) AS total FROM chameleon_reading_links l JOIN device_data dd ON dd.id = l.device_data_id
		JOIN chameleon_readings cr ON cr.id = l.chameleon_reading_id`, `[{"n":8,"paired":8,"total":36}]`)
}

func TestLSN50ChameleonReplayAndRestart(t *testing.T) {
	for _, c := range []struct{ name, identity string }{
		{"deduplication id", `,"deduplicationId":"chameleon-replay"`},
		{"frame counter", `,"devAddr":"01000001","fCnt":12`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			body := lsn50Body("2026-10-08T10:00:00Z", lsn50DendroPayload(3, 1000, 2000),
				c.identity+`,"object":{"Chameleon_Payload_Version":2,"Chameleon_R1_Ohm_Comp":20000,
				"Chameleon_Array_ID":"AABBCCDDEEFF0011"}`)
			h.mustSend(body)
			before := lsn50ChameleonEverything(h)
			h.mustSend(body)
			if after := lsn50ChameleonEverything(h); after != before {
				t.Errorf("a replay changed the database:\n%s\n%s", before, after)
			}
			h.restart()
			h.dendro = &lsn50DendroIngest{}
			h.mustSend(body)
			if after := lsn50ChameleonEverything(h); after != before {
				t.Errorf("a replay after restart changed the database:\n%s\n%s", before, after)
			}
			h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
			h.mustSend(lsn50ChameleonBody("2026-10-08T10:10:00Z", "after-restart", 1000, nil))
			h.rows(lsn50ChameleonCounts, `[{"d":2,"c":2,"l":2}]`)
		})
	}
}

func TestLSN50ChameleonFailures(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	reject := func(h *lsn50DendroHarness, table string) {
		h.t.Helper()
		h.exec("CREATE TRIGGER test_reject BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'test rejection'); END")
	}
	failed := func(h *lsn50DendroHarness, body, message string) {
		h.t.Helper()
		if err := h.send(body); err == nil || !strings.Contains(err.Error(), message) ||
			!strings.Contains(err.Error(), "test rejection") {
			h.t.Fatalf("expected %q with the rejection, got %v", message, err)
		}
	}
	t.Run("a failed canonical write stores nothing", func(t *testing.T) {
		h := newLSN50ChameleonHarness(t)
		reject(h, "device_data")
		body := lsn50ChameleonBody(at, "canonical", 1000, nil)
		before := lsn50ChameleonEverything(h)
		failed(h, body, "rolled back")
		if after := lsn50ChameleonEverything(h); after != before {
			t.Fatalf("a failed uplink changed the database:\n%s\n%s", before, after)
		}
		h.exec("DROP TRIGGER test_reject")
		// Decode LSN50's guard drops a redelivery for ten minutes.
		h.mustSend(body)
		h.rows(lsn50ChameleonCounts, `[{"d":0,"c":0,"l":0}]`)
		h.now = "2026-10-10T00:10:01.000Z"
		h.mustSend(body)
		h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)
	})
	t.Run("an unknown device stores nothing", func(t *testing.T) {
		h := newLSN50ChameleonHarness(t)
		body := strings.Replace(lsn50ChameleonBody(at, "unknown", 1000, nil), lsn50EUI, "A840410000000009", 1)
		before := lsn50ChameleonEverything(h)
		if err := h.send(body); err == nil {
			t.Fatal("expected the foreign key to refuse the row")
		}
		if after := lsn50ChameleonEverything(h); after != before {
			t.Errorf("the uplink changed the database:\n%s\n%s", before, after)
		}
	})
	t.Run("a failed diagnostic keeps the canonical row", func(t *testing.T) {
		h := newLSN50ChameleonHarness(t)
		reject(h, "chameleon_readings")
		body := lsn50ChameleonBody(at, "diagnostic", 1000, nil)
		failed(h, body, "chameleon diagnostic not stored")
		h.rows(lsn50ChameleonTension, `[{"swt_1":20,"swt_2":30,"swt_3":40}]`)
		h.rows(lsn50ChameleonCounts, `[{"d":1,"c":0,"l":0}]`)
		// The canonical row is the uplink's receipt: a replay adds no diagnostic.
		h.exec("DROP TRIGGER test_reject")
		h.mustSend(body)
		h.rows(lsn50ChameleonCounts, `[{"d":1,"c":0,"l":0}]`)
	})
	t.Run("a refused link keeps the diagnostic", func(t *testing.T) {
		h := newLSN50ChameleonHarness(t)
		reject(h, "chameleon_reading_links")
		failed(h, lsn50ChameleonBody(at, "link", 1000, nil), "chameleon link failed")
		h.rows(lsn50ChameleonTension, `[{"swt_1":20,"swt_2":30,"swt_3":40}]`)
		h.rows(`SELECT r1_ohm_comp AS r1 FROM chameleon_readings`, `[{"r1":20000}]`)
		h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":0}]`)
	})
}

func TestLSN50ChameleonCombinedDendrometer(t *testing.T) {
	h := newLSN50ChameleonHarness(t)
	h.calibrate()
	h.exec("UPDATE devices SET dendro_enabled=1")
	// The dendrometer reads 5, 6, 7 and 8 mm.
	first := lsn50ChameleonBody("2026-10-08T10:00:00Z", "combined-1", 1000, nil)
	h.mustSend(first)
	h.rows(`SELECT swt_1, swt_2, swt_3, dendro_position_mm AS mm, dendro_mode_used AS mode, dendro_delta_mm AS delta,
		dendro_stem_change_um AS stem FROM device_data`,
		`[{"swt_1":20,"swt_2":30,"swt_3":40,"mm":5,"mode":"ratio_mod3","delta":null,"stem":0}]`)
	h.rows(lsn50DendroCounts, `[{"d":1,"r":1}]`)
	h.rows(lsn50ChameleonCounts, `[{"d":1,"c":1,"l":1}]`)

	h.mustSend(lsn50ChameleonBody("2026-10-08T10:10:00Z", "combined-2", 1120, nil))
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":1000}]`)
	before := lsn50ChameleonEverything(h)
	h.mustSend(first)
	if after := lsn50ChameleonEverything(h); after != before {
		t.Errorf("a replay changed the database:\n%s\n%s", before, after)
	}

	// A failed diagnostic does not undo the sample of the committed row.
	h.exec("CREATE TRIGGER test_reject BEFORE INSERT ON chameleon_readings BEGIN SELECT RAISE(ABORT,'test rejection'); END")
	if err := h.send(lsn50ChameleonBody("2026-10-08T10:20:00Z", "combined-3", 1240, nil)); err == nil {
		t.Fatal("expected the rejected diagnostic")
	}
	h.exec("DROP TRIGGER test_reject")
	h.mustSend(lsn50ChameleonBody("2026-10-08T10:30:00Z", "combined-4", 1360, nil))
	h.rows(lsn50DendroChange, `[{"delta":1,"stem":3000}]`)
	h.rows(lsn50DendroCounts, `[{"d":4,"r":4}]`)
	h.rows(lsn50ChameleonCounts, `[{"d":4,"c":3,"l":3}]`)
}
