package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

const (
	sdi12TestEUI       = "A840410000000001"
	sdi12TestProfileID = "test-sdi12-profile"
	// Eight depths, TriSCAN at channels 1 and 5: eight moisture values and
	// then two salinity values.
	sdi12TestMoisture = "+0.732840+28.27938+37.45271+41.05683+0.969157+46.21098+38.87460+44.38053"
	sdi12TestRaw      = sdi12TestMoisture + "+1615.877+4237.622"
	sdi12TestTensio   = `{"version":1,"kind":"tensiomark","source_unit":"pF","field_order":"temperature_pf","qualification":"bench_observed","sensors":[` +
		`{"address":"1","channel":1,"identity":"111TENSIOMARK_2Vh_10A00001","depth_cm":null,"calibration_range":"unverified"},` +
		`{"address":"4","channel":2,"identity":"411TENSIOMARK_2Vh_10A00002","depth_cm":null,"calibration_range":"unverified"}]}`
)

type sdi12Rig struct {
	t    *testing.T
	path string
	b    *backend
	s    *sdi12Ingest
	now  time.Time
}

func sdi12TestLayout() string {
	var sensors []string
	for i, depth := range []int{10, 20, 30, 40, 50, 60, 80, 100} {
		kind := "ENVIROSCAN"
		if i == 0 || i == 4 {
			kind = "TRISCAN"
		}
		n := strconv.Itoa(i + 1)
		sensors = append(sensors, `{"channel":`+n+`,"response_position":`+n+`,"depth_cm":`+strconv.Itoa(depth)+`,"type":"`+kind+`"}`)
	}
	return `{"version":1,"address":"0","sensors":[` + strings.Join(sensors, ",") + `]}`
}

// sdi12NewRig registers one Sentek probe on a disposable copy of the seed.
func sdi12NewRig(t *testing.T) *sdi12Rig {
	t.Helper()
	t.Setenv("CHIRPSTACK_PROFILE_SDI12", sdi12TestProfileID)
	r := &sdi12Rig{t: t, path: copySeed(t, t.TempDir()), now: time.Date(2026, 10, 28, 10, 5, 0, 0, time.UTC)}
	r.restart()
	t.Cleanup(func() { r.b.db.Close() })
	r.exec(`INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (1,'owner','synthetic-unused','2026-01-01','u-owner')`)
	r.exec(`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at,sdi12_probe_profile,sdi12_probe_status,sdi12_channel_layout_json)
		VALUES (?,'Probe','DRAGINO_SDI12',1,'2026-01-01','2026-01-01','SENTEK_ENVIROSCAN','manual',?)`, sdi12TestEUI, sdi12TestLayout())
	return r
}

// restart drops all process memory: dedup guard and reassembly buffers.
func (r *sdi12Rig) restart() {
	r.t.Helper()
	if r.b != nil {
		r.b.db.Close()
	}
	db, err := openDB(r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.b = &backend{db: db, testHooks: true} // testHooks: the clock is trusted
	r.s = &sdi12Ingest{
		now:       func() time.Time { return r.now },
		freeBytes: func(string) (int64, error) { return 1 << 40, nil },
	}
}

func (r *sdi12Rig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.b.db.ExecContext(r.t.Context(), query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
}

func (r *sdi12Rig) text(query string, args ...any) string {
	r.t.Helper()
	var out sql.NullString
	if err := r.b.db.QueryRowContext(r.t.Context(), query, args...).Scan(&out); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return out.String
}

func (r *sdi12Rig) expect(query, want string) {
	r.t.Helper()
	if got := r.text(query); got != want {
		r.t.Errorf("%s = %q, want %q", query, got, want)
	}
}

func (r *sdi12Rig) counts(rows, archive, quarantine int) {
	r.t.Helper()
	r.expect("SELECT COUNT(*) FROM device_data", strconv.Itoa(rows))
	r.expect("SELECT COUNT(*) FROM sdi12_transmissions", strconv.Itoa(archive))
	r.expect("SELECT COUNT(*) FROM ingest_quarantine", strconv.Itoa(quarantine))
}

func sdi12TestEnvelope(fcnt, port int, object map[string]any, data []byte) map[string]any {
	return map[string]any{
		"deviceInfo":      map[string]any{"devEui": sdi12TestEUI, "deviceProfileId": sdi12TestProfileID},
		"fPort":           port,
		"fCnt":            fcnt,
		"deduplicationId": "d-" + strconv.Itoa(fcnt),
		"time":            "2026-10-28T10:00:00.123456Z",
		"object":          object,
		"data":            base64.StdEncoding.EncodeToString(data),
	}
}

func sdi12TestFrame(fcnt int, ascii string) map[string]any {
	return sdi12TestEnvelope(fcnt, 2, map[string]any{"BatV": 3.408, "EXTI_Trigger": "FALSE", "Payver": 1,
		"Node_type": "SDI12", "data_sum": ascii}, append([]byte{0x0d, 0x50, 1}, ascii...))
}

func sdi12TestPart(fcnt, count, index int, ascii string) map[string]any {
	return sdi12TestEnvelope(fcnt, 2, map[string]any{"BatV": 3.408, "EXTI_Trigger": "FALSE", "Payver": 2,
		"Node_type": "SDI12", "data_sum": ascii, "SegCount": count, "SegIndex": index},
		append([]byte{0x0d, 0x50, 2, byte(count<<4 | index&0x0f)}, ascii...))
}

// sdi12TestWrapped is a Tensiomark frame with one wrapper per command.
func sdi12TestWrapped(fcnt int, parts ...string) map[string]any {
	data := []byte{0x0e, 0x16, 1}
	for i, part := range parts {
		data = append(append(data, byte(0xf1+i), byte(len(part))), part...)
	}
	return sdi12TestEnvelope(fcnt, 2, map[string]any{"BatV": 3.606, "Payver": 1, "data_sum": strings.Join(parts, "")}, data)
}

func (r *sdi12Rig) send(envelope map[string]any) error {
	r.t.Helper()
	payload, err := json.Marshal(envelope)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.s.handle(r.b, r.t.Context(), ingest.Uplink{Topic: "application/a/device/x/event/up", Payload: payload, Received: r.now})
}

func (r *sdi12Rig) mustSend(envelopes ...map[string]any) {
	r.t.Helper()
	for _, envelope := range envelopes {
		if err := r.send(envelope); err != nil {
			r.t.Fatal(err)
		}
	}
}

func TestSDI12IngestProfileRouting(t *testing.T) {
	info := func(e map[string]any) map[string]any { return e["deviceInfo"].(map[string]any) }
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		rows   int
	}{
		{"matching profile", func(map[string]any) {}, 1},
		{"other profile", func(e map[string]any) { info(e)["deviceProfileId"] = "other" }, 0},
		{"profile name only", func(e map[string]any) {
			delete(info(e), "deviceProfileId")
			info(e)["deviceProfileName"] = "DRAGINO_SDI12"
		}, 0},
		{"no device info", func(e map[string]any) { delete(e, "deviceInfo") }, 0},
		{"status port", func(e map[string]any) { e["fPort"] = 5 }, 0},
		{"datalog port", func(e map[string]any) { e["fPort"] = 3 }, 0},
		{"unsupported port marker", func(e map[string]any) { e["object"].(map[string]any)["unsupported_fport"] = 2 }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sdi12NewRig(t)
			envelope := sdi12TestFrame(1, sdi12TestRaw)
			tc.change(envelope)
			r.mustSend(envelope)
			r.counts(tc.rows, tc.rows, 0)
		})
	}
}

func TestSDI12IngestStandardFrame(t *testing.T) {
	r := sdi12NewRig(t)
	r.mustSend(sdi12TestFrame(1, sdi12TestRaw))
	r.counts(1, 1, 0)
	r.expect("SELECT recorded_at FROM device_data", "2026-10-28T10:00:00.123Z")
	r.expect("SELECT CAST(bat_v AS TEXT) FROM device_data", "3.408")
	r.expect("SELECT CAST(vwc_2 AS TEXT) FROM device_data", "28.28")
	r.expect("SELECT CAST(soil_vic_1 AS TEXT) FROM device_data", "1615.88")
	r.expect("SELECT CAST(soil_vic_5 AS TEXT) FROM device_data", "4237.62")
	r.expect("SELECT CAST(vwc_1 > 20 AND vwc_1 < 30 AS TEXT) FROM device_data", "1")
	r.expect("SELECT raw_ascii FROM sdi12_transmissions", sdi12TestRaw)
	r.expect("SELECT recorded_at FROM sdi12_transmissions", "2026-10-28T10:00:00.123456Z")
	r.expect("SELECT CAST(payload_version AS TEXT) FROM sdi12_transmissions", "1")
	r.expect("SELECT json_extract(context_json,'$.normalization') FROM sdi12_transmissions", "sentek_mixed_v1")
	r.expect("SELECT json_extract(context_json,'$.profileFamily') FROM sdi12_transmissions", "sentek_v1")
	r.expect("SELECT CAST(a.uplink_key = d.uplink_key AS TEXT) FROM sdi12_transmissions a, device_data d", "1")
}

func TestSDI12IngestSegments(t *testing.T) {
	head, tail := sdi12TestRaw[:40], sdi12TestRaw[40:]
	t.Run("out of order", func(t *testing.T) {
		r := sdi12NewRig(t)
		last := sdi12TestPart(2, 2, 1, tail)
		last["time"] = "2026-10-28T10:00:02.000Z"
		r.mustSend(last)
		r.counts(0, 0, 0)
		r.mustSend(sdi12TestPart(1, 2, 0, head))
		r.counts(1, 1, 0)
		r.expect("SELECT raw_ascii FROM sdi12_transmissions", sdi12TestRaw)
		r.expect("SELECT recorded_at FROM device_data", "2026-10-28T10:00:02.000Z")
		r.expect("SELECT CAST(json_array_length(frames_json) AS TEXT) FROM sdi12_transmissions", "2")
		r.expect("SELECT CAST(json_extract(frames_json,'$[0].event.fCnt') AS TEXT) FROM sdi12_transmissions", "1")
	})
	t.Run("repeated segment", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.mustSend(sdi12TestPart(1, 2, 0, head))
		r.b.dedup = ingest.DedupGuard{} // reach the reassembly check behind F83
		r.mustSend(sdi12TestPart(1, 2, 0, head), sdi12TestPart(2, 2, 1, tail))
		r.counts(1, 1, 0)
	})
	t.Run("new sequence over a partial one", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.mustSend(sdi12TestPart(1, 2, 0, head), sdi12TestPart(2, 2, 0, head))
		r.counts(0, 0, 1)
		r.expect("SELECT channel FROM ingest_quarantine", "sdi12_segments_incomplete")
		r.expect("SELECT raw_value FROM ingest_quarantine", "2:[0]")
		r.mustSend(sdi12TestPart(3, 2, 1, tail))
		r.counts(1, 1, 1)
	})
	t.Run("window expiry", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.mustSend(sdi12TestPart(1, 2, 0, head))
		r.now = r.now.Add(11 * time.Minute)
		r.mustSend(sdi12TestPart(2, 2, 1, tail))
		r.counts(0, 0, 1)
		r.expect("SELECT raw_value FROM ingest_quarantine", "2:[0]")
	})
	t.Run("single frame drops a partial sequence", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.mustSend(sdi12TestPart(1, 2, 0, head), sdi12TestPart(2, 1, 0, sdi12TestRaw), sdi12TestPart(3, 2, 1, tail))
		r.counts(1, 1, 0)
	})
	t.Run("impossible segment numbers", func(t *testing.T) {
		r := sdi12NewRig(t)
		if err := r.send(sdi12TestPart(1, 16, 0, head)); err == nil {
			t.Error("count 16 was accepted")
		}
		if err := r.send(sdi12TestPart(2, 2, -1, head)); err == nil {
			t.Error("index -1 was accepted")
		}
		r.counts(0, 0, 0)
	})
}

func TestSDI12IngestDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name, stamp string
		restart     bool
	}{
		{"same process", "2026-10-28T10:00:00Z", false},
		{"after restart", "2026-10-28T10:00:00Z", true},
		{"clamped time after restart", "1999-01-01T00:00:00Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sdi12NewRig(t)
			envelope := sdi12TestFrame(1, sdi12TestRaw)
			envelope["time"] = tc.stamp
			r.mustSend(envelope)
			if tc.restart {
				r.restart()
			}
			r.now = r.now.Add(time.Minute)
			r.mustSend(envelope)
			r.counts(1, 1, 0)
		})
	}
}

func TestSDI12IngestRecordedAt(t *testing.T) {
	const now = "2026-10-28T10:05:00.000Z"
	for _, tc := range []struct{ name, stamp, want string }{
		{"zoneless is UTC", "2026-10-28 09:00:00", "2026-10-28T09:00:00.000Z"},
		{"before the floor", "2023-12-31T23:59:59Z", now},
		{"over an hour ahead", "2026-10-28T11:05:01Z", now},
		{"missing", "", now},
		{"unreadable", "soon", now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sdi12NewRig(t)
			envelope := sdi12TestFrame(1, sdi12TestRaw)
			envelope["time"] = tc.stamp
			r.mustSend(envelope)
			r.expect("SELECT recorded_at FROM device_data", tc.want)
		})
	}
}

func TestSDI12IngestValidity(t *testing.T) {
	p := jsvalue.Property
	for _, tc := range []struct {
		name, profile, raw, layout string
		count                      int
		channels, unknown          []string
		noResponse                 bool
	}{
		{name: "NULL response", profile: "IMKO_PICO64", raw: "NULL", noResponse: true},
		{name: "empty response", profile: "IMKO_PICO64", raw: " ", noResponse: true},
		{name: "unconfigured", raw: "+1.0", unknown: []string{"sdi12_unconfigured"}},
		{name: "tensiomark without layout", profile: "TENSIOMARK", raw: "+1.0+2.0", unknown: []string{"sdi12_tensiomark_unqualified"}},
		{name: "unparseable", profile: "IMKO_PICO64", raw: "0+1.0", unknown: []string{"unparseable_sdi12"}},
		{name: "profile count", profile: "IMKO_PICO64", raw: "+1.0", unknown: []string{"sdi12_value_count"}},
		{name: "learned count", profile: "GENERIC_VWC", raw: "+1+2+3", count: 2, unknown: []string{"sdi12_value_count"}},
		{name: "learned channels", profile: "DELTAT_PR2_4", raw: "+1+2", count: 2, channels: []string{"vwc_1", "vwc_2"}},
		{name: "out of range", profile: "IMKO_PICO64", raw: "+101.0+20.0", channels: []string{"soil_temp_1"}, unknown: []string{"vwc_1:out_of_range"}},
		{name: "six values", profile: "HYDRASCOUT", raw: "+1+2+3+4+5+6",
			channels: []string{"vwc_1", "soil_temp_1", "soil_ec_1", "vwc_2", "soil_temp_2", "soil_ec_2"}},
		{name: "invalid layout", profile: "SENTEK_ENVIROSCAN", raw: "+1", layout: `{}`, unknown: []string{"sdi12_layout_invalid"}},
		{name: "salinity group missing", profile: "SENTEK_ENVIROSCAN", raw: sdi12TestMoisture, layout: sdi12TestLayout(),
			unknown: []string{"sdi12_vic_framing_unverified"}},
		{name: "salinity group short", profile: "SENTEK_ENVIROSCAN", raw: sdi12TestMoisture + "+1", layout: sdi12TestLayout(),
			unknown: []string{"sdi12_vic_value_count"}},
		{name: "one bad value rejects the group", profile: "SENTEK_ENVIROSCAN", raw: sdi12TestMoisture + "-1+2", layout: sdi12TestLayout(),
			unknown: []string{"sdi12_vic_soil_vic_1:out_of_range"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := []jsvalue.Field{p("sdi12_probe_profile", jsvalue.Nil()), p("sdi12_channel_layout_json", jsvalue.Nil())}
			if tc.profile != "" {
				fields[0] = p("sdi12_probe_profile", jsvalue.Str(tc.profile))
			}
			if tc.layout != "" {
				fields[1] = p("sdi12_channel_layout_json", jsvalue.Str(tc.layout))
			}
			if tc.count != 0 {
				fields = append(fields, p("sdi12_value_count", jsvalue.Num(float64(tc.count))))
			}
			reading := sdi12Normalize(jsvalue.Obj(p("data_sum", jsvalue.Str(tc.raw))), jsvalue.Obj(fields...), jsvalue.Nil())
			var channels, unknown []string
			for _, channel := range reading.channels {
				channels = append(channels, channel.name)
			}
			for _, entry := range reading.unknown {
				unknown = append(unknown, entry.name)
			}
			if !slices.Equal(channels, tc.channels) || !slices.Equal(unknown, tc.unknown) || reading.noResponse != tc.noResponse {
				t.Errorf("channels %v unknown %v noResponse %v", channels, unknown, reading.noResponse)
			}
		})
	}
}

func TestSDI12IngestLayout(t *testing.T) {
	sensor := func(channel, position, depth int) string {
		return `{"channel":` + strconv.Itoa(channel) + `,"response_position":` + strconv.Itoa(position) +
			`,"depth_cm":` + strconv.Itoa(depth) + `,"type":"ENVIROSCAN"}`
	}
	layout := func(address string, sensors ...string) string {
		return `{"version":1,"address":"` + address + `","sensors":[` + strings.Join(sensors, ",") + `]}`
	}
	for _, tc := range []struct{ name, input, want string }{
		{"valid", sdi12TestLayout(), ""},
		{"not JSON", "{", "invalid_json"},
		{"not an object", "[]", "object_required"},
		{"extra field", `{"version":1,"address":"0","sensors":[],"x":1}`, "unexpected_layout_fields"},
		{"version", `{"version":2,"address":"0","sensors":[]}`, "unsupported_version"},
		{"address", layout("00", sensor(1, 1, 10)), "invalid_address"},
		{"no sensors", layout("0"), "sensor_count"},
		{"channel reused", layout("0", sensor(1, 1, 10), sensor(1, 2, 20)), "invalid_channel"},
		{"position reused", layout("0", sensor(1, 1, 10), sensor(2, 1, 20)), "invalid_response_position"},
		{"depth reused", layout("0", sensor(1, 1, 10), sensor(2, 2, 10)), "invalid_depth"},
		{"position gap", layout("0", sensor(1, 1, 10), sensor(2, 3, 20)), "non_contiguous_response_positions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := sdi12SentekLayout(jsvalue.Str(tc.input)); got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSDI12IngestDeadLetters(t *testing.T) {
	t.Run("wrong value count keeps the battery row", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.mustSend(sdi12TestFrame(1, "+1.0+2.0"))
		r.counts(1, 1, 1)
		r.expect("SELECT channel FROM ingest_quarantine", "sdi12_vic_value_count")
		if r.text("SELECT CAST(vwc_1 AS TEXT) FROM device_data") != "" {
			t.Error("a partial reading was written")
		}
	})
	t.Run("unsupported payload once across restarts", func(t *testing.T) {
		r := sdi12NewRig(t)
		envelope := sdi12TestEnvelope(1, 2, map[string]any{"unsupported_payload": "payver 9"}, []byte{0, 0, 9})
		r.mustSend(envelope)
		r.restart()
		r.mustSend(envelope)
		r.counts(0, 0, 1)
		r.expect("SELECT channel||'='||raw_value FROM ingest_quarantine", "sdi12_unsupported_payload=payver 9")
	})
	t.Run("unregistered device writes no reading", func(t *testing.T) {
		r := sdi12NewRig(t)
		envelope := sdi12TestFrame(1, sdi12TestRaw)
		envelope["deviceInfo"].(map[string]any)["devEui"] = "A840410000000002"
		if err := r.send(envelope); err == nil {
			t.Error("the foreign key failure was swallowed")
		}
		r.expect("SELECT COUNT(*) FROM device_data", "0")
	})
}

func TestSDI12IngestArchive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*testing.T, *sdi12Rig)
		archive int
	}{
		{"untrusted clock", func(t *testing.T, r *sdi12Rig) {
			t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
			r.b.testHooks = false
		}, 0},
		{"low disk", func(_ *testing.T, r *sdi12Rig) {
			r.s.freeBytes = func(string) (int64, error) { return 1<<30 - 1, nil }
		}, 0},
		{"failing disk probe", func(_ *testing.T, r *sdi12Rig) {
			r.s.freeBytes = func(string) (int64, error) { return 0, sql.ErrConnDone }
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sdi12NewRig(t)
			tc.arrange(t, r)
			r.mustSend(sdi12TestFrame(1, sdi12TestRaw))
			r.counts(1, tc.archive, 0)
		})
	}
	t.Run("archive failure keeps the reading", func(t *testing.T) {
		r := sdi12NewRig(t)
		r.exec("DROP TABLE sdi12_transmissions")
		r.mustSend(sdi12TestFrame(1, sdi12TestRaw))
		r.expect("SELECT COUNT(*) FROM device_data", "1")
	})
}

func TestSDI12IngestTensiomark(t *testing.T) {
	const first, second = "1+16.11+0.000\r\n", "4+18.25+5.359\r\n"
	configured := func(t *testing.T) *sdi12Rig {
		r := sdi12NewRig(t)
		r.exec("UPDATE devices SET sdi12_probe_profile='TENSIOMARK', sdi12_channel_layout_json=?", sdi12TestTensio)
		return r
	}
	t.Run("layout hash", func(t *testing.T) {
		layout, ok := sdi12TensiomarkLayout(jsvalue.Str(sdi12TestTensio))
		if !ok || layout.hash != "7ffe454085ba7aa8c6c56918f74b8a3904ce685165454c235d922e69ed93c869" {
			t.Errorf("valid %v hash %s", ok, layout.hash)
		}
	})
	t.Run("accepted wrapped response", func(t *testing.T) {
		r := configured(t)
		r.exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
			VALUES ('cloud',1,'0016C001F1000001','2026-01-01')`)
		r.mustSend(sdi12TestWrapped(1, first, second))
		r.counts(1, 1, 0)
		r.expect("SELECT CAST(soil_temp_1 AS TEXT)||' '||CAST(soil_temp_2 AS TEXT) FROM device_data", "16.11 18.25")
		r.expect("SELECT disposition FROM tensiomark_observations", "accepted")
		r.expect("SELECT raw_response FROM tensiomark_observations", first+second)
		r.expect("SELECT json_extract(normalized_json,'$.native_pf.swt_2') FROM tensiomark_observations", "+5.359")
		event, err := jsvalue.Parse([]byte(r.text("SELECT payload_json FROM sync_outbox WHERE aggregate_type='DEVICE_DATA'")))
		if err != nil {
			t.Fatal(err)
		}
		pf := 5.359 // a variable, so the subtraction rounds as it does at run time
		if swt, want := event.Get("swt_2").Num, math.Pow(10, pf-1); swt != want {
			t.Errorf("outbox swt_2 = %v, want %v", swt, want)
		}
	})
	for _, tc := range []struct {
		name, disposition string
		parts             []string
	}{
		{"missing address", "rejected_addresses", []string{first}},
		{"repeated address", "rejected_addresses", []string{first, first}},
		{"broken record", "rejected_framing", []string{first, "4+18.25\r\n"}},
		{"sentinel temperature", "rejected_values", []string{first, "4-99.88+2.000\r\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := configured(t)
			r.mustSend(sdi12TestWrapped(1, tc.parts...))
			r.expect("SELECT disposition FROM tensiomark_observations", tc.disposition)
			r.expect("SELECT CAST(bat_v IS NOT NULL AND swt_1 IS NULL AND soil_temp_1 IS NULL AS TEXT) FROM device_data", "1")
		})
	}
	t.Run("evidence failure leaves no reading", func(t *testing.T) {
		r := configured(t)
		r.exec("DROP TABLE tensiomark_observations")
		if err := r.send(sdi12TestWrapped(1, first, second)); err == nil {
			t.Error("the failure was swallowed")
		}
		r.counts(0, 1, 0)
	})
}

// Item 9: a reading counts against a drained recipe deployment, and an FPort
// 100 reply completes the pending Identify.
func TestSDI12IngestCommissioning(t *testing.T) {
	r := sdi12NewRig(t)
	r.exec(`INSERT INTO sdi12_recipe_deployments(deveui,desired_version,desired_layout_hash,desired_recipe_json,status,queue_drained_at,updated_at)
		VALUES (?,1,?, '{}','queued','2026-10-28T09:00:00.000Z','2026-10-28T09:00:00.000Z')`,
		sdi12TestEUI, strings.Repeat("a", 64))
	r.mustSend(sdi12TestFrame(1, sdi12TestRaw))
	r.counts(1, 1, 0)
	// The desired recipe is not this layout's: one failed observation.
	r.expect("SELECT status||' '||observed_count||' '||failed_observation_count||' '||last_observed_at FROM sdi12_recipe_deployments",
		"queued 0 1 2026-10-28T10:00:00.123Z")
	r.exec("UPDATE devices SET sdi12_probe_profile=NULL, sdi12_channel_layout_json=NULL, sdi12_probe_status='pending_identify'")
	r.exec(`INSERT INTO sdi12_identify_attempts(deveui,stage,requested_at,updated_at)
		VALUES (?,'identifying','2026-10-28T09:00:00.000Z','2026-10-28T09:00:00.000Z')`, sdi12TestEUI)
	const reply = "013SENTEK  XEPI  100"
	r.mustSend(sdi12TestEnvelope(2, 100, map[string]any{"datas_sum": reply}, []byte(reply)))
	r.expect("SELECT sdi12_probe_status||' '||sdi12_probe_profile||' '||sdi12_identity FROM devices", "identified SENTEK_ENVIROSCAN "+reply)
	r.expect("SELECT stage||' '||updated_at FROM sdi12_identify_attempts", "identifying 2026-10-28T10:00:00.123Z")
	r.counts(1, 1, 0)
}

// A linked FPort 100 Identify reply that matches a profile sets the profile
// and bumps sync_version, so the devices trigger writes one
// DEVICE_FLAGS_UPDATED outbox row. An unmatched reply changes only the status
// and identity, which the trigger does not carry: no outbox row.
func TestSDI12IdentifyReplyLinkedOutbox(t *testing.T) {
	r := sdi12NewRig(t)
	r.exec("UPDATE devices SET sdi12_probe_profile=NULL, sdi12_channel_layout_json=NULL, sdi12_probe_status='pending_identify', sync_version=4")
	r.exec(`INSERT INTO sdi12_identify_attempts(deveui,stage,discovered_address,requested_at,updated_at)
		VALUES (?,'identifying','0','2026-10-28T09:00:00.000Z','2026-10-28T09:00:00.000Z')`, sdi12TestEUI)
	r.exec(`INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01')`)
	r.expect("SELECT COUNT(*) FROM sync_outbox", "0")
	const reply = "013SENTEK  XEPI  100"
	r.mustSend(sdi12TestEnvelope(1, 100, map[string]any{"datas_sum": reply}, []byte(reply)))
	r.expect("SELECT sdi12_probe_status||' '||sdi12_probe_profile||' '||sync_version FROM devices", "identified SENTEK_ENVIROSCAN 5")
	r.expect("SELECT COUNT(*) FROM sync_outbox", "1")
	r.expect("SELECT aggregate_type||' '||aggregate_key||' '||op||' '||sync_version||' '||json_extract(payload_json,'$.sdi12_probe_profile')||' '||gateway_device_eui FROM sync_outbox",
		"DEVICE "+sdi12TestEUI+" DEVICE_FLAGS_UPDATED 5 SENTEK_ENVIROSCAN 0016C001F1000001")

	r.exec("DELETE FROM sync_outbox")
	r.exec("UPDATE devices SET sdi12_probe_status='pending_identify'")
	r.expect("SELECT COUNT(*) FROM sync_outbox", "0")
	const other = "013ACME    XEPI  100"
	r.mustSend(sdi12TestEnvelope(2, 100, map[string]any{"datas_sum": other}, []byte(other)))
	r.expect("SELECT sdi12_probe_status||' '||sdi12_identity||' '||sync_version FROM devices", "unmatched "+other+" 5")
	r.expect("SELECT COUNT(*) FROM sync_outbox", "0")
}
