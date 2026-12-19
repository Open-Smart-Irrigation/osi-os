package main

// The LSN50 rows that are neither a dendrometer's nor a Chameleon probe's, the
// dead letters osi-device-writer writes for every LSN50 row, and the one
// in-memory guard check of Decode LSN50 (de8abaa0), on synthetic uplinks and a
// disposable copy of the seed database.

import (
	"fmt"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

// lsn50DeadLetterRows lists the quarantine rows in id order.
const lsn50DeadLetterRows = `SELECT deveui, channel, reason, raw_value AS raw FROM ingest_quarantine ORDER BY id`

// lsn50PlainDeadLetters are the dead letters of one row in any mode but MOD9:
// the rain and flow keys DEFAULT_MAP has no column for, all null.
func lsn50PlainDeadLetters(eui string) string {
	var rows []string
	for _, key := range []string{"rainCountCumulative", "rainTipsDelta", "rainMmDelta", "rainMmPerHour", "rainMmPer10Min",
		"rainMmToday", "rainDeltaStatus", "flowCountCumulative", "flowPulsesDelta", "flowLitersDelta", "flowLitersPerMin",
		"flowLitersPer10Min", "flowLitersToday", "flowDeltaStatus", "counterIntervalSeconds"} {
		rows = append(rows, `{"deveui":"`+eui+`","channel":"`+key+`","reason":"unknown_channel","raw":null}`)
	}
	return "[" + strings.Join(rows, ",") + "]"
}

// newLSN50PlainHarness is a MOD1 node with neither sensor and no temperature probe.
func newLSN50PlainHarness(t *testing.T) *lsn50DendroHarness {
	t.Helper()
	h := newLSN50DendroHarness(t)
	h.exec("UPDATE devices SET dendro_enabled=0, temp_enabled=0, chameleon_enabled=0")
	return h
}

func TestLSN50PlainStoredRow(t *testing.T) {
	h := newLSN50PlainHarness(t)
	h.read("10:00", 1, 1234, 0)
	h.rows(`SELECT recorded_at, ext_temperature_c AS temp, bat_v, adc_ch0v AS ch0, adc_ch1v AS ch1, swt_1, swt_2, swt_3,
		dendro_ratio AS ratio, dendro_mode_used AS mode, dendro_position_raw_mm AS raw, dendro_position_mm AS mm,
		dendro_valid AS valid, dendro_delta_mm AS delta, dendro_stem_change_um AS stem, dendro_saturated AS sat,
		dendro_saturation_side AS side, lsn50_mode_code AS code, lsn50_mode_label AS label, lsn50_mode_observed_at AS observed,
		length(uplink_key) AS key, rain_count_cumulative AS rain, rain_delta_status AS rs FROM device_data`,
		`[{"recorded_at":"2026-10-08T10:00:00.000Z","temp":null,"bat_v":3.3,"ch0":1.234,"ch1":null,"swt_1":null,"swt_2":null,
		"swt_3":null,"ratio":null,"mode":null,"raw":null,"mm":null,"valid":null,"delta":null,"stem":null,"sat":0,"side":null,
		"code":1,"label":"MOD1","observed":"2026-10-08T10:00:00.000Z","key":64,"rain":null,"rs":null}]`)
	h.rows(lsn50DeadLetterRows, lsn50PlainDeadLetters(lsn50EUI))
	h.rows(lsn50DendroCounts, `[{"d":1,"r":0}]`)
	// The baseline stays untouched without a dendrometer.
	h.rows(lsn50DendroBaseline, `[{"mm":null,"mode":null,"sig":null,"pending":0}]`)

	// A temperature probe stores the frame's temperature; MOD3 adds the
	// reference channel. Every row has its own fifteen dead letters.
	h.exec("UPDATE devices SET temp_enabled=1")
	h.read("10:10", 3, 1000, 2000)
	h.rows(`SELECT ext_temperature_c AS temp, adc_ch0v AS ch0, adc_ch1v AS ch1, lsn50_mode_label AS label, dendro_ratio AS ratio,
		dendro_saturated AS sat FROM device_data ORDER BY id DESC LIMIT 1`,
		`[{"temp":21.5,"ch0":1,"ch1":2,"label":"MOD3","ratio":null,"sat":0}]`)
	h.rows(lsn50Counts, `[{"d":2,"o":0,"q":30}]`)
}

// The flows' Decode LSN50 takes any profile whose name contains DRAGINO, an
// SDI-12 node's included: the item 8 acceptance step of
// edge/harness/scenarios/item8-sdi12-dragino-name.json.
func TestLSN50DraginoNamedProfile(t *testing.T) {
	h := newLSN50DendroHarness(t)
	h.now = "2026-11-20T10:20:05.000Z"
	h.exec("DELETE FROM devices", `INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at,claimed_at,
		chirpstack_app_id,sdi12_probe_profile,sdi12_probe_status) VALUES ('`+lsn50EUI+`','Probe','DRAGINO_SDI12',1,
		'2026-11-20T00:00:00.000Z','2026-11-20T00:00:00.000Z','2026-11-20T00:00:00.000Z','synthetic-sensors-app',
		'SENTEK_ENVIROSCAN','manual')`)
	body := `{"deduplicationId":"sdi12-linked-2","time":"2026-11-20T10:20:00.000Z","fCnt":2,"fPort":2,
		"deviceInfo":{"devEui":"a840410000000001","deviceProfileId":"22222222-2222-4222-8222-222222222222",
		"applicationId":"synthetic-sensors-app","deviceProfileName":"Dragino SDI-12"},
		"object":{"BatV":3.408,"EXTI_Trigger":"FALSE","Payver":1,"Node_type":"SDI12",
		"data_sum":"+0.732840+28.27938+37.45271+41.05683+0.969157+46.21098+38.87460+44.38053+1615.877+4237.622"},
		"data":"DVABKzAuNzMyODQwKzI4LjI3OTM4KzM3LjQ1MjcxKzQxLjA1NjgzKzAuOTY5MTU3KzQ2LjIxMDk4KzM4Ljg3NDYwKzQ0LjM4MDUzKzE2MTUuODc3KzQyMzcuNjIy"}`
	h.mustSend(body)
	h.rows(`SELECT deveui, recorded_at, ext_temperature_c AS temp, bat_v, adc_ch0v AS ch0, adc_ch1v AS ch1, swt_1,
		dendro_valid AS valid, dendro_saturated AS sat, lsn50_mode_code AS code, lsn50_mode_label AS label,
		lsn50_mode_observed_at AS observed, uplink_key AS key FROM device_data`,
		`[{"deveui":"`+lsn50EUI+`","recorded_at":"2026-11-20T10:20:00.000Z","temp":null,"bat_v":3.408,"ch0":12.334,"ch1":null,
		"swt_1":null,"valid":null,"sat":0,"code":1,"label":"MOD1","observed":null,
		"key":"f42ba5920acea85bd49ea13bfed21d4f87f5c2492bc75c4f60c5deda6cd73e77"}]`)
	h.rows(lsn50DeadLetterRows, lsn50PlainDeadLetters(lsn50EUI))
}

func TestLSN50DeadLetterRollback(t *testing.T) {
	const reject = "CREATE TRIGGER test_reject BEFORE INSERT ON ingest_quarantine BEGIN SELECT RAISE(ABORT,'quarantine rejected'); END"
	for _, c := range []struct{ name, setup, clock string }{
		{"plain row", "UPDATE devices SET dendro_enabled=0", "10:10"},
		{"dendrometer row", "", "10:10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50DendroHarness(t)
			if c.setup != "" {
				h.exec(c.setup)
			}
			h.read("10:00", 1, 1000, 0)
			h.exec(reject)
			before := h.everything()
			if err := h.send(h.uplink(c.clock, 1, 1500, 0)); err == nil || !strings.Contains(err.Error(), "quarantine rejected") {
				t.Fatalf("expected the rejection, got %v", err)
			}
			if after := h.everything(); after != before {
				t.Errorf("a failed dead letter changed the database:\n%s\n%s", before, after)
			}
		})
	}
	t.Run("counter row", func(t *testing.T) {
		h := newLSN50DendroHarness(t)
		h.exec(reject)
		before := h.everything()
		err := h.send(lsn50Body("2026-10-08T10:00:00Z", lsn50Payload(5, 5), lsn50ID("counter-rejected")))
		if err == nil || !strings.Contains(err.Error(), "quarantine rejected") {
			t.Fatalf("expected the rejection, got %v", err)
		}
		if after := h.everything(); after != before {
			t.Errorf("a failed dead letter changed the database:\n%s\n%s", before, after)
		}
	})
}

// Decode LSN50 calls the in-memory guard once per uplink, before the IM6 V3
// drop and the mode branch. FPort 11 and other profiles return before it, so
// the WATERMARK handler's own check of an FPort 11 uplink is its first.
func TestLSN50GuardOncePerUplink(t *testing.T) {
	const at = "2026-10-08T10:00:00Z"
	recorded := func(h *lsn50DendroHarness, body string) bool {
		h.t.Helper()
		event, err := jsvalue.Parse([]byte(body))
		if err != nil {
			h.t.Fatal(err)
		}
		// This check records the uplink if it was not recorded yet.
		return h.b.dedup.IsDuplicate("lsn50", event, lsn50EUI, h.instant(h.now).UnixMilli())
	}
	t.Run("a repeat stores nothing in either mode", func(t *testing.T) {
		h := newLSN50PlainHarness(t)
		plain := lsn50Body(at, lsn50DendroPayload(1, 1000, 0), lsn50ID("plain"))
		counter := lsn50Body("2026-10-08T10:10:00Z", lsn50Payload(5, 5), lsn50ID("counter"))
		for range 2 {
			h.mustSend(plain)
			h.mustSend(counter)
		}
		h.rows(lsn50Counts, `[{"d":2,"o":1,"q":29}]`)
		if !recorded(h, plain) || !recorded(h, counter) {
			t.Error("a stored uplink is not in the guard")
		}
	})
	t.Run("a dropped IM6 V3 frame is recorded", func(t *testing.T) {
		h := newLSN50PlainHarness(t)
		v3 := make([]byte, 41)
		copy(v3, lsn50DendroPayload(3, 1000, 0))
		v3[8] = 3
		body := lsn50Body(at, v3, lsn50ID("v3"))
		h.mustSend(body)
		h.rows(lsn50Counts, `[{"d":0,"o":0,"q":0}]`)
		if !recorded(h, body) {
			t.Error("the V3 frame is not in the guard")
		}
	})
	for _, c := range []struct{ name, body string }{
		{"WATERMARK port", strings.Replace(lsn50Body(at, lsn50DendroPayload(1, 1000, 0), lsn50ID("shared")),
			`"fPort":2`, `"fPort":11`, 1)},
		{"other profile", strings.Replace(lsn50Body(at, lsn50DendroPayload(1, 1000, 0), lsn50ID("kiwi")),
			"TestLSN50 profile", "KIWI", 1)},
	} {
		t.Run(c.name+" is neither stored nor recorded", func(t *testing.T) {
			h := newLSN50PlainHarness(t)
			before := h.everything()
			h.mustSend(c.body)
			if after := h.everything(); after != before {
				t.Errorf("the uplink changed the database:\n%s\n%s", before, after)
			}
			if recorded(h, c.body) {
				t.Error("the LSN50 handler checked the guard")
			}
		})
	}
	t.Run("an FPort 11 uplink leaves a later frame of the same identity", func(t *testing.T) {
		h := newLSN50PlainHarness(t)
		frame := lsn50Body(at, lsn50DendroPayload(1, 1000, 0), lsn50ID("shared"))
		h.mustSend(strings.Replace(frame, `"fPort":2`, `"fPort":11`, 1))
		h.mustSend(frame)
		h.rows(lsn50Counts, `[{"d":1,"o":0,"q":15}]`)
	})
	t.Run("the guard forgets after ten minutes", func(t *testing.T) {
		h := newLSN50PlainHarness(t)
		h.exec("CREATE TRIGGER test_reject BEFORE INSERT ON device_data BEGIN SELECT RAISE(ABORT,'test rejection'); END")
		body := lsn50Body(at, lsn50DendroPayload(1, 1000, 0), lsn50ID("retry"))
		if err := h.send(body); err == nil {
			t.Fatal("expected the rejection")
		}
		h.exec("DROP TRIGGER test_reject")
		h.mustSend(body)
		h.rows(lsn50Counts, `[{"d":0,"o":0,"q":0}]`)
		h.now = "2026-10-10T00:10:01.000Z"
		h.mustSend(body)
		h.rows(lsn50Counts, `[{"d":1,"o":0,"q":15}]`)
	})
}

// A Chameleon frame's temperature is the codec's TempC1 alone; the frame's
// bytes 2 and 3 are not a temperature there (#840).
func TestLSN50ChameleonTemperatureFromCodecOnly(t *testing.T) {
	for _, c := range []struct {
		name   string
		change map[string]any
		want   string
	}{
		{"no codec temperature", nil, "null"},
		{"codec temperature", map[string]any{"TempC1": 18.25}, "18.25"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLSN50ChameleonHarness(t)
			body := lsn50ChameleonBody("2026-10-08T10:00:00Z", "temp", 1000, nil)
			if c.change != nil {
				body = strings.Replace(body, `"object":{`, fmt.Sprintf(`"object":{"TempC1":%v,`, c.change["TempC1"]), 1)
			}
			h.mustSend(body)
			h.rows(`SELECT ext_temperature_c AS temp FROM device_data`, `[{"temp":`+c.want+`}]`)
		})
	}
}
