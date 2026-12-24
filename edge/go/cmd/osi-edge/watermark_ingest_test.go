package main

// WATERMARK ingest and contact on synthetic LSN50 FPort 11 uplinks and a
// disposable copy of the seed database. Every EUI and value is synthetic.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

const (
	wmTestEUI     = "A840410000000011"
	wmTestGateway = "0016C001F1000011"
	wmTestAt      = "2026-10-28T10:00:00.123456Z"
	// wmTestFrame is 3300 mV, 24.00 C from the DS18B20, die 0 C and both
	// probes at forward 100 and reverse 3995.
	wmTestFrame = "a2030ce40960000002" + "00006400640f9b0f9b" + "00006400640f9b0f9b"
)

type wmPublish struct {
	topic   string
	payload string
}

type wmRig struct {
	*s2120Harness
	w         *watermarkIngest
	published []wmPublish
	seq       int
}

// newWMRig registers one LSN50 by profile id, linked to the cloud by its
// broker password, with no calibration.
func newWMRig(t *testing.T) *wmRig {
	t.Helper()
	t.Setenv("CHIRPSTACK_PROFILE_LSN50", "test-lsn50-profile")
	t.Setenv("DEVICE_EUI", strings.ToLower(wmTestGateway)+" ")
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-mqtt-password")
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &wmRig{s2120Harness: &s2120Harness{t: t, b: &backend{db: db, testHooks: true}}}
	r.w = &watermarkIngest{
		now: func() time.Time { return time.Date(2026, 10, 28, 10, 5, 0, 0, time.UTC) },
		publish: func(topic string, payload []byte) error {
			r.published = append(r.published, wmPublish{topic, string(payload)})
			return nil
		},
	}
	daStatements(t, r.b,
		`INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (1,'owner','synthetic-unused','2026-01-01','u-owner')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,timezone,scheduling_mode) VALUES (1,'Z One',1,'z-1','UTC','local')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,chameleon_enabled,created_at,updated_at)
			VALUES ('`+wmTestEUI+`','WATERMARK node','DRAGINO_LSN50',1,1,1,'2026-01-01','2026-01-01')`)
	return r
}

func (r *wmRig) calibrate() {
	daStatements(r.t, r.b, `INSERT INTO watermark_calibrations(deveui,pullup_1_ohm,pulldown_1_ohm,series_fwd_1_ohm,series_rev_1_ohm,
		pullup_2_ohm,pulldown_2_ohm,series_fwd_2_ohm,series_rev_2_ohm,sync_version,updated_at)
		VALUES ('`+wmTestEUI+`',47000,47000,0,0,47000,47000,0,0,4,'2026-01-01')`)
}

// body is one FPort 11 uplink; frame is hex, extra adds or replaces members.
func (r *wmRig) body(frame, extra string) string {
	r.seq++
	raw, err := hex.DecodeString(frame)
	if err != nil {
		r.t.Fatal(err)
	}
	return `{"deduplicationId":"wm-` + strconv.Itoa(r.seq) + `","time":"` + wmTestAt + `","fCnt":` + strconv.Itoa(r.seq) +
		`,"fPort":11,"data":"` + base64.StdEncoding.EncodeToString(raw) + `","deviceInfo":{"devEui":"` + strings.ToLower(wmTestEUI) +
		` ","deviceProfileId":"test-lsn50-profile","deviceProfileName":"Sensor"}` + extra + `}`
}

func (r *wmRig) hear(body string) error {
	return r.w.handle(r.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (r *wmRig) mustHear(body string) {
	r.t.Helper()
	if err := r.hear(body); err != nil {
		r.t.Fatal(err)
	}
}

func (r *wmRig) contacts(want int) {
	r.t.Helper()
	if len(r.published) != want {
		r.t.Fatalf("%d contact messages, want %d: %v", len(r.published), want, r.published)
	}
	for _, p := range r.published {
		if p.topic != "devices/"+wmTestGateway+"/telemetry" || p.payload != `{"deviceEui":"`+wmTestEUI+`","gatewayDeviceEui":"`+
			wmTestGateway+`","deviceType":"DRAGINO_LSN50","fPort":11,"timestamp":"2026-10-28T10:00:00.123Z"}` {
			r.t.Fatalf("contact %+v", p)
		}
	}
}

const wmCounts = `SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM watermark_readings) AS w,
	(SELECT COUNT(*) FROM ingest_quarantine) AS q`

// An accepted calibrated frame: one device_data row with both tensions and
// the measured soil temperature, one linked reading with every column.
func TestWatermarkIngestAccepted(t *testing.T) {
	r := newWMRig(t)
	r.calibrate()
	body := r.body(wmTestFrame, "")
	r.mustHear(body)
	r.contacts(1)
	r.rows(`SELECT id, deveui, recorded_at, swt_1, swt_2, swt_3, ext_temperature_c, uplink_key FROM device_data`,
		`[{"id":1,"deveui":"`+wmTestEUI+`","recorded_at":"2026-10-28T10:00:00.123Z","swt_1":11.3,"swt_2":11.3,"swt_3":null,
		"ext_temperature_c":24,"uplink_key":null}]`)
	key := ingest.EventKey("watermark", must(jsvalue.Parse([]byte(body))))
	r.rows(`SELECT deveui, recorded_at, f_cnt, device_data_id, payload_hex, uplink_key, frame_status, reject_reason, tag, profile,
		supply_mv, soil_temp_c, soil_temp_source, die_temp_c, status_byte, ch1_flags, ch1_fwd_early, ch1_fwd, ch1_rev_early, ch1_rev,
		ch1_r_solved, ch1_r_upper_bound, ch1_kpa_upper_bound, ch1_status, ch1_kpa, ch2_status, ch2_kpa,
		calibration_sync_version, conversion_version FROM watermark_readings`,
		`[{"deveui":"`+wmTestEUI+`","recorded_at":"2026-10-28T10:00:00.123Z","f_cnt":1,"device_data_id":1,"payload_hex":"`+wmTestFrame+
			`","uplink_key":"`+key+`","frame_status":"accepted","reject_reason":null,"tag":162,"profile":3,"supply_mv":3300,
		"soil_temp_c":24,"soil_temp_source":2,"die_temp_c":0,"status_byte":2,"ch1_flags":0,"ch1_fwd_early":100,"ch1_fwd":100,
		"ch1_rev_early":3995,"ch1_rev":3995,"ch1_r_solved":1176,"ch1_r_upper_bound":null,"ch1_kpa_upper_bound":null,
		"ch1_status":"ok","ch1_kpa":11.3,"ch2_status":"ok","ch2_kpa":11.3,"calibration_sync_version":4,
		"conversion_version":"wm-lsn50-p3-v3"}]`)
	// Every other channel column is what the backfill conversion gives.
	frame, _ := hex.DecodeString(wmTestFrame)
	cal := daRows(t, r.b, "SELECT * FROM watermark_calibrations").List[0]
	for i, prefix := range []string{"ch1_", "ch2_"} {
		values := wmChannel(frame, i, cal)
		for j, column := range wmChannelColumns {
			got := daRows(t, r.b, "SELECT "+prefix+column+" AS v FROM watermark_readings").List[0].Get("v")
			if want := rainArg(got); want != values[j] && !(want == nil && values[j] == nil) {
				t.Fatalf("%s%s = %v, want %v", prefix, column, want, values[j])
			}
		}
	}
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// Without a calibration both channels wait for one; device_data keeps the
// row with null tensions, as the backfill expects.
func TestWatermarkIngestUncalibrated(t *testing.T) {
	r := newWMRig(t)
	r.mustHear(r.body(wmTestFrame, ""))
	r.rows(`SELECT swt_1, swt_2, ext_temperature_c FROM device_data`, `[{"swt_1":null,"swt_2":null,"ext_temperature_c":24}]`)
	r.rows(`SELECT ch1_status, ch2_status, calibration_sync_version, device_data_id FROM watermark_readings`,
		`[{"ch1_status":"calibration_required","ch2_status":"calibration_required","calibration_sync_version":null,"device_data_id":1}]`)
	r.contacts(1)
}

// The insert names exactly the seed's watermark_readings columns, less the
// two the database fills.
func TestWatermarkIngestColumns(t *testing.T) {
	r := newWMRig(t)
	var seed []string
	for _, row := range daRows(t, r.b, "SELECT name FROM pragma_table_info('watermark_readings') ORDER BY name").List {
		if name := row.Get("name").MustString(); name != "id" && name != "created_at" {
			seed = append(seed, name)
		}
	}
	frame, _ := hex.DecodeString(wmTestFrame)
	var got []string
	for _, c := range append([]watermarkColumn{{"deveui", nil}, {"recorded_at", nil}, {"f_cnt", nil}, {"device_data_id", nil},
		{"payload_hex", nil}, {"uplink_key", nil}}, watermarkReadingColumns(frame, [2][]any{make([]any, 8), make([]any, 8)}, nil)...) {
		got = append(got, c.name)
	}
	slices.Sort(got)
	if !slices.Equal(got, seed) {
		t.Fatalf("insert columns\n%v\nseed columns\n%v", got, seed)
	}
}

// parseProfile3 reasons in its order; each rejected frame stores only its raw
// row, and the contact message still goes out.
func TestWatermarkIngestRejected(t *testing.T) {
	valid, _ := hex.DecodeString(wmTestFrame)
	change := func(at int, value byte) string {
		frame := slices.Clone(valid)
		frame[at] = value
		return hex.EncodeToString(frame)
	}
	cases := []struct{ frame, reason string }{
		{"", "length"},
		{wmTestFrame + "00", "length"},
		{"b3" + wmTestFrame[2:52], "length"},
		{change(0, 0xa3), "tag"},
		{hex.EncodeToString(append([]byte{0xa3, 4}, valid[2:]...)), "tag"},
		{change(1, 2), "profile"},
		{change(8, 0x12), "reserved_status_bits"},
		{change(8, 0x13), "reserved_status_bits"},
		{change(8, 0x03), "reserved_source"},
		{change(9, 0x40), "reserved_flag_bits"},
		{change(18, 0x80), "reserved_flag_bits"},
	}
	for _, c := range cases {
		frame, _ := hex.DecodeString(c.frame)
		if got := wmFrameReject(frame); got != c.reason {
			t.Fatalf("%s: %q, want %q", c.frame, got, c.reason)
		}
	}
	if wmFrameReject(valid) != "" || wmStoredFrame(wmTestFrame) == nil || wmStoredFrame(change(8, 3)) != nil {
		t.Fatal("a valid frame was rejected, or a rejected stored frame was kept")
	}
	r := newWMRig(t)
	r.calibrate()
	for _, c := range cases {
		r.mustHear(r.body(c.frame, ""))
	}
	r.rows(wmCounts, `[{"d":0,"w":11,"q":0}]`)
	rows := daRows(t, r.b, `SELECT payload_hex, frame_status, reject_reason, f_cnt, device_data_id, tag, ch1_status,
		calibration_sync_version, conversion_version, uplink_key IS NOT NULL AS keyed FROM watermark_readings ORDER BY id`).List
	for i, c := range cases {
		want := `{"payload_hex":"` + c.frame + `","frame_status":"frame_rejected","reject_reason":"` + c.reason + `","f_cnt":` + strconv.Itoa(i+1) +
			`,"device_data_id":null,"tag":null,"ch1_status":null,"calibration_sync_version":null,"conversion_version":"wm-lsn50-p3-v3","keyed":1}`
		daEqual(t, c.reason, jsvalue.Arr(rows[i]), daJSON(t, "["+want+"]"))
	}
	r.contacts(len(cases))
}

// A DevEUI that is not registered, or is unclaimed, stores nothing; a repeated
// uplink after a restart (a new in-memory guard) is a database duplicate. Both
// still send the contact message.
func TestWatermarkIngestSkipped(t *testing.T) {
	r := newWMRig(t)
	first := r.body(wmTestFrame, "")
	r.mustHear(first)
	r.b.dedup = ingest.DedupGuard{}
	r.mustHear(first)
	r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
	daStatements(t, r.b, `UPDATE devices SET deleted_at='2026-10-01'`)
	r.mustHear(r.body(wmTestFrame, ""))
	r.mustHear(strings.Replace(r.body(wmTestFrame, ""), "a840410000000011", "a840410000000012", 1))
	r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
	if len(r.published) != 4 || r.published[3].payload != strings.Replace(r.published[0].payload, wmTestEUI, "A840410000000012", 1) {
		t.Fatalf("contacts %v", r.published)
	}
}

// The in-memory guard drops a repeat before storage and before the contact.
// It is the LSN50 guard: FPort 11 is the only port this handler claims a key
// for, so the LSN50 writers keep theirs for every other port.
func TestWatermarkIngestDedup(t *testing.T) {
	r := newWMRig(t)
	body := r.body(wmTestFrame, "")
	r.mustHear(body)
	r.mustHear(body)
	r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
	r.contacts(1)
	event := must(jsvalue.Parse([]byte(body)))
	if !r.b.dedup.IsDuplicate("lsn50", event, wmTestEUI, time.Date(2026, 10, 28, 10, 6, 0, 0, time.UTC).UnixMilli()) {
		t.Fatal("the FPort 11 uplink was not recorded under the LSN50 guard")
	}
	other := strings.Replace(r.body(wmTestFrame, ""), `"fPort":11`, `"fPort":2`, 1)
	r.mustHear(other)
	if r.b.dedup.IsDuplicate("lsn50", must(jsvalue.Parse([]byte(other))), wmTestEUI, time.Date(2026, 10, 28, 10, 6, 0, 0, time.UTC).UnixMilli()) {
		t.Fatal("the WATERMARK handler claimed the guard key of an FPort 2 uplink")
	}
	r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
	r.contacts(1)
}

// Profiles, ports and gateway configuration.
func TestWatermarkIngestEnvironment(t *testing.T) {
	t.Run("blank LSN50 profile id, profile name fallback", func(t *testing.T) {
		r := newWMRig(t)
		t.Setenv("CHIRPSTACK_PROFILE_LSN50", " ")
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":"`+wmTestEUI+`","deviceProfileId":"","deviceProfileName":"dragino node"}`))
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":"`+wmTestEUI+`","deviceProfileName":"lsn50v2"}`))
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":"`+wmTestEUI+`","deviceProfileId":"test-lsn50-profile","deviceProfileName":"Sensor"}`))
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":"`+wmTestEUI+`","deviceProfileId":"","deviceProfileName":"Sensor"}`))
		r.rows(wmCounts, `[{"d":2,"w":2,"q":0}]`)
		r.contacts(2)
	})
	t.Run("other ports and missing identity", func(t *testing.T) {
		r := newWMRig(t)
		r.mustHear(strings.Replace(r.body(wmTestFrame, ""), `"fPort":11`, `"fPort":2`, 1))
		r.mustHear(r.body(wmTestFrame, `,"fPort":"11.0"`))
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":" ","deviceProfileId":"test-lsn50-profile"}`))
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":null`))
		r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
		r.contacts(1)
	})
	t.Run("gateway EUI not canonical", func(t *testing.T) {
		r := newWMRig(t)
		for _, gateway := range []string{"", "0016C001F100001", "0016C001F1000011X", "UNKNOWN"} {
			t.Setenv("DEVICE_EUI", gateway)
			r.mustHear(r.body(wmTestFrame, ""))
		}
		r.rows(wmCounts, `[{"d":4,"w":4,"q":0}]`)
		r.contacts(0)
	})
	t.Run("device EUI not canonical", func(t *testing.T) {
		r := newWMRig(t)
		daStatements(t, r.b, `INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at)
			VALUES ('A84041000000001G','Odd','DRAGINO_LSN50',1,'2026-01-01','2026-01-01')`)
		r.mustHear(r.body(wmTestFrame, `,"deviceInfo":{"devEui":"a84041000000001g","deviceProfileId":"test-lsn50-profile"}`))
		r.rows(wmCounts, `[{"d":1,"w":1,"q":0}]`)
		r.contacts(0)
	})
	t.Run("unlinked or without a cloud client", func(t *testing.T) {
		r := newWMRig(t)
		t.Setenv("DEVICE_MQTT_PASSWORD", " ")
		r.mustHear(r.body(wmTestFrame, ""))
		t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-mqtt-password")
		r.w.publish = nil // and b.cloud is nil
		r.mustHear(r.body(wmTestFrame, ""))
		r.rows(wmCounts, `[{"d":2,"w":2,"q":0}]`)
		r.contacts(0)
	})
	t.Run("uplink time", func(t *testing.T) {
		r := newWMRig(t)
		for _, at := range []string{`null`, `""`, `"2026-10-28 10:00:00"`, `"2026-10-28T10:00:00"`, `"2023-12-31T23:59:59Z"`,
			`"2026-10-28T12:00:00Z"`, `" 2026-10-28T10:00:00Z"`, `"2026-02-30T10:00:00Z"`, `1793181600000`} {
			r.mustHear(r.body(wmTestFrame, `,"time":`+at))
		}
		r.mustHear(r.body(wmTestFrame, `,"time":"2026-10-28T10:00:00+02:00"`))
		// Values from clampRecordedAt and buildContactPayload of de8abaa0 under Node 20.18.3.
		r.rows(`SELECT recorded_at FROM watermark_readings ORDER BY id`, `[{"recorded_at":"2026-10-28T10:05:00.000Z"},
			{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T10:00:00.000Z"},{"recorded_at":"2026-10-28T10:00:00.000Z"},
			{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T10:00:00.000Z"},
			{"recorded_at":"2026-03-02T10:00:00.000Z"},{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T08:00:00.000Z"}]`)
		var stamps []string
		for _, p := range r.published {
			stamps = append(stamps, must(jsvalue.Parse([]byte(p.payload))).Get("timestamp").MustString())
		}
		if !slices.Equal(stamps, []string{"2023-12-31T23:59:59.000Z", "2026-10-28T12:00:00.000Z", "2026-03-02T10:00:00.000Z", "2026-10-28T08:00:00.000Z"}) {
			t.Fatalf("contacts %v", r.published)
		}
	})
	t.Run("frame counter", func(t *testing.T) {
		r := newWMRig(t)
		for _, count := range []string{`null`, `"7"`, `7.5`, `-3`, `true`, `[]`, `{}`, `""`, `4294967296`} {
			r.mustHear(r.body(wmTestFrame, `,"fCnt":`+count))
		}
		r.mustHear(strings.Replace(r.body(wmTestFrame, ""), `"fCnt":`, `"fCntX":`, 1))
		r.rows(`SELECT f_cnt FROM watermark_readings ORDER BY id`, `[{"f_cnt":0},{"f_cnt":7},{"f_cnt":null},{"f_cnt":-3},{"f_cnt":1},
			{"f_cnt":0},{"f_cnt":null},{"f_cnt":0},{"f_cnt":4294967296},{"f_cnt":null}]`)
	})
}

// A failed write still sends the contact message.
func TestWatermarkIngestFailure(t *testing.T) {
	r := newWMRig(t)
	daStatements(t, r.b, `CREATE TRIGGER wm_fail BEFORE INSERT ON watermark_readings BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`)
	if err := r.hear(r.body(wmTestFrame, "")); err == nil || !strings.Contains(err.Error(), "synthetic failure") {
		t.Fatal(err)
	}
	r.rows(wmCounts, `[{"d":0,"w":0,"q":0}]`)
	r.contacts(1)
}

// The scheduler interlock: the scheduler's SWT query does not use a row that
// WATERMARK ingest linked, also for a Chameleon-enabled LSN50 in the zone.
// Without the link the same row would count.
func TestWatermarkIngestSchedulerInterlock(t *testing.T) {
	r := newWMRig(t)
	r.calibrate()
	r.mustHear(r.body(wmTestFrame, ""))
	// A KIWI_SENSOR row passes every other check; the link alone excludes it.
	daStatements(t, r.b, `UPDATE devices SET type_id='KIWI_SENSOR'`)
	since := "2026-10-28T09:05:00.000Z"
	r.rows(`SELECT swt_1 FROM device_data`, `[{"swt_1":11.3}]`)
	rows, err := queryZones(t.Context(), r.b.db, dailySWTQuery("SWT_1"), sqliteNumberLiteral(1.0), since, "9999-12-31T23:59:59.999Z")
	if err != nil || len(rows) != 1 || rows[0].Get("n_points").MustNumber() != 0 {
		t.Fatalf("%v %v", rows, err)
	}
	daStatements(t, r.b, `DELETE FROM watermark_readings`)
	rows, err = queryZones(t.Context(), r.b.db, dailySWTQuery("SWT_1"), sqliteNumberLiteral(1.0), since, "9999-12-31T23:59:59.999Z")
	if err != nil || len(rows) != 1 || rows[0].Get("n_points").MustNumber() != 1 {
		t.Fatalf("control without the link: %v %v", rows, err)
	}
}

// main registers both handlers in the ordered history lane.
func TestStreamCHandlersRegistered(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`b.ingest.Handle("watermark", func(ctx context.Context, u ingest.Uplink) error { return watermark.handle(b, ctx, u) })`,
		`b.ingest.Handle("uc512", func(ctx context.Context, u ingest.Uplink) error { return uc512.handle(b, ctx, u) })`,
	} {
		if !strings.Contains(string(source), want) {
			t.Fatalf("main.go lacks %s", want)
		}
	}
	if regexp.MustCompile(`HandleOnReceipt\("(watermark|uc512)`).Match(source) {
		t.Fatal("a Stream C handler runs outside the ordered lane")
	}
}

// Linked, each stored WATERMARK observation queues one DEVICE_DATA_APPENDED
// event through the device_data trigger; a rejected frame queues none.
func TestWatermarkIngestLinkedOutbox(t *testing.T) {
	r := newWMRig(t)
	r.calibrate()
	daStatements(t, r.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	r.mustHear(r.body(wmTestFrame, ""))
	r.mustHear(r.body("a2030ce40960000003"+wmTestFrame[18:], ""))
	r.rows(`SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM watermark_readings) AS w,
		(SELECT COUNT(*) FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED') AS o`, `[{"d":1,"w":2,"o":1}]`)
}
