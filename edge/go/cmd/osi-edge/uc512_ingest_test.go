package main

// UC512 uplink storage on synthetic uplinks and a disposable copy of the seed
// database. Every EUI and value is synthetic.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

const uc512TestEUI = "A840410000000021"

type uc512Rig struct {
	*s2120Harness
	u   *uc512Ingest
	seq int
}

func newUC512Rig(t *testing.T) *uc512Rig {
	t.Helper()
	t.Setenv("CHIRPSTACK_PROFILE_UC512", "test-uc512-profile")
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &uc512Rig{s2120Harness: &s2120Harness{t: t, b: &backend{db: db, testHooks: true}},
		u: &uc512Ingest{now: func() time.Time { return time.Date(2026, 10, 28, 10, 5, 0, 0, time.UTC) }}}
	daStatements(t, r.b,
		`INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES (1,'owner','synthetic-unused','2026-01-01','u-owner')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at)
			VALUES ('`+uc512TestEUI+`','UC512 controller','MILESIGHT_UC512',1,'2026-01-01','2026-01-01')`)
	return r
}

// body is one uplink with the decoded object; extra adds or replaces members.
func (r *uc512Rig) body(object, extra string) string {
	r.seq++
	return `{"deduplicationId":"uc512-` + strconv.Itoa(r.seq) + `","time":"2026-10-28T10:00:00.5Z","fCnt":` + strconv.Itoa(r.seq) +
		`,"fPort":85,"data":"AQ==","deviceInfo":{"devEui":" ` + strings.ToLower(uc512TestEUI) +
		`","deviceProfileId":"test-uc512-profile","deviceProfileName":"Milesight UC512"},"object":` + object + extra + `}`
}

func (r *uc512Rig) hear(body string) error {
	return r.u.handle(r.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (r *uc512Rig) mustHear(body string) {
	r.t.Helper()
	if err := r.hear(body); err != nil {
		r.t.Fatal(err)
	}
}

const (
	uc512Data = `SELECT deveui, recorded_at, bat_pct, valve_1_state, valve_2_state, valve_1_pulse, valve_2_pulse, pipe_pressure_kpa,
		typeof(valve_1_state) AS t1, uplink_key IS NOT NULL AS keyed FROM device_data ORDER BY id`
	uc512Quarantine = `SELECT deveui, channel, reason, raw_value FROM ingest_quarantine ORDER BY id`
	uc512Counts     = `SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM ingest_quarantine) AS q`
)

// The stock decoder's keys: six mapped columns, and every other key
// quarantined in for-in order (array indexes first), after the row.
func TestUC512IngestStored(t *testing.T) {
	r := newUC512Rig(t)
	r.mustHear(r.body(`{"battery":87,"valve_1":"open","valve_2":"close","valve_1_pulse":12,"valve_2_pulse":0,"pressure":101.5,
		"gpio_1":"on","2":5,"valve_1_task_status":"success","1":"x","gpio_2":null}`, ""))
	r.rows(uc512Data, `[{"deveui":"`+uc512TestEUI+`","recorded_at":"2026-10-28T10:00:00.500Z","bat_pct":87,"valve_1_state":"open",
		"valve_2_state":"close","valve_1_pulse":12,"valve_2_pulse":0,"pipe_pressure_kpa":101.5,"t1":"text","keyed":1}]`)
	r.rows(uc512Quarantine, `[{"deveui":"`+uc512TestEUI+`","channel":"1","reason":"unknown_channel","raw_value":"x"},
		{"deveui":"`+uc512TestEUI+`","channel":"2","reason":"unknown_channel","raw_value":"5"},
		{"deveui":"`+uc512TestEUI+`","channel":"gpio_1","reason":"unknown_channel","raw_value":"on"},
		{"deveui":"`+uc512TestEUI+`","channel":"valve_1_task_status","reason":"unknown_channel","raw_value":"success"},
		{"deveui":"`+uc512TestEUI+`","channel":"gpio_2","reason":"unknown_channel","raw_value":null}]`)
}

// Values the stock decoder never produces bind as node-sqlite3 5.1.7 binds
// them, as recorded by uc512-store#binding: an array is "[object Object]" in
// its column and its String() in the quarantine.
func TestUC512IngestBinding(t *testing.T) {
	r := newUC512Rig(t)
	r.mustHear(r.body(`{"valve_1":true,"valve_2":{"a":1},"battery":[1,2],"valve_1_pulse":1.5,"valve_2_pulse":2147483648,
		"pressure":null,"x":{"b":2},"y":null,"z":false,"w":[1,[2,3],null],"v":1e21,"u":-0}`, ""))
	r.rows(`SELECT valve_1_state, typeof(valve_1_state) AS t1, valve_2_state, bat_pct, typeof(bat_pct) AS tb, valve_1_pulse,
		valve_2_pulse, typeof(valve_2_pulse) AS t2, pipe_pressure_kpa FROM device_data`,
		`[{"valve_1_state":"1","t1":"text","valve_2_state":"[object Object]","bat_pct":"[object Object]","tb":"text","valve_1_pulse":1.5,
		"valve_2_pulse":2147483648,"t2":"integer","pipe_pressure_kpa":null}]`)
	r.rows(`SELECT channel, raw_value FROM ingest_quarantine ORDER BY id`, `[{"channel":"x","raw_value":"[object Object]"},
		{"channel":"y","raw_value":null},{"channel":"z","raw_value":"false"},{"channel":"w","raw_value":"1,2,3,"},
		{"channel":"v","raw_value":"1e+21"},{"channel":"u","raw_value":"0"}]`)
	for _, c := range []struct {
		value string
		want  any
	}{{"true", int64(1)}, {"false", int64(0)}, {"3", int64(3)}, {"-2147483648", int64(-2147483648)}, {"2147483648", 2147483648.0},
		{"0.5", 0.5}, {"-0", int64(0)}, {`"open"`, "open"}, {`{}`, "[object Object]"}, {`[]`, "[object Object]"}, {"null", nil}} {
		if got := uc512Arg(must(jsvalue.Parse([]byte(c.value)))); got != c.want {
			t.Fatalf("%s: %#v, want %#v", c.value, got, c.want)
		}
	}
}

// Strict profile id match: no name fallback, nothing with a blank id.
func TestUC512IngestProfile(t *testing.T) {
	r := newUC512Rig(t)
	info := func(id string) string {
		return `,"deviceInfo":{"devEui":"` + uc512TestEUI + `","deviceProfileId":` + id + `,"deviceProfileName":"Milesight UC512"}`
	}
	r.mustHear(r.body(`{"battery":1}`, info(`"other-profile"`)))
	r.mustHear(r.body(`{"battery":2}`, info(`null`)))
	r.mustHear(r.body(`{"battery":3}`, info(`" test-uc512-profile "`)))
	t.Setenv("CHIRPSTACK_PROFILE_UC512", " ")
	r.mustHear(r.body(`{"battery":4}`, info(`""`)))
	r.mustHear(r.body(`{"battery":5}`, info(`" "`)))
	t.Setenv("CHIRPSTACK_PROFILE_UC512", "")
	r.mustHear(r.body(`{"battery":6}`, info(`""`)))
	r.mustHear(r.body(`{"battery":7}`, `,"deviceInfo":null`))
	r.rows(`SELECT bat_pct FROM device_data`, `[{"bat_pct":3}]`)
}

// A missing devEui is an error; a repeated uplink is dropped by the guard, and
// after a restart by its stored key, without quarantining again. An unknown
// device fails on the devices foreign key and stores nothing.
func TestUC512IngestSkipped(t *testing.T) {
	r := newUC512Rig(t)
	if err := r.hear(r.body(`{"battery":1,"gpio_1":"on"}`, `,"deviceInfo":{"devEui":" ","deviceProfileId":"test-uc512-profile"}`)); err == nil ||
		err.Error() != "UC512: empty devEui" {
		t.Fatal(err)
	}
	body := r.body(`{"battery":1,"gpio_1":"on"}`, "")
	r.mustHear(body)
	r.mustHear(body)
	r.b.dedup = ingest.DedupGuard{}
	r.mustHear(body)
	r.rows(uc512Counts, `[{"d":1,"q":1}]`)
	err := r.hear(strings.Replace(r.body(`{"battery":2,"gpio_1":"on"}`, ""), "a840410000000021", "a840410000000022", 1))
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatal(err)
	}
	r.rows(uc512Counts, `[{"d":1,"q":1}]`)
}

// An object that is not a plain object: a string, number or null decodes as
// {}, an array as its indexes.
func TestUC512IngestObjectShapes(t *testing.T) {
	r := newUC512Rig(t)
	for _, object := range []string{`"text"`, `5`, `null`, `true`, `[7,"a"]`} {
		r.mustHear(r.body(object, ""))
	}
	r.mustHear(strings.Replace(r.body(`{}`, ""), `"object":{}`, `"objectX":{}`, 1))
	row := `{"bat_pct":null,"valve_1_state":null}`
	r.rows(`SELECT bat_pct, valve_1_state FROM device_data`, `[`+strings.TrimSuffix(strings.Repeat(row+",", 6), ",")+`]`)
	r.rows(uc512Quarantine, `[{"deveui":"`+uc512TestEUI+`","channel":"0","reason":"unknown_channel","raw_value":"7"},
		{"deveui":"`+uc512TestEUI+`","channel":"1","reason":"unknown_channel","raw_value":"a"}]`)
}

// The quarantine keeps its newest 1000 rows.
func TestUC512IngestQuarantineCap(t *testing.T) {
	r := newUC512Rig(t)
	daStatements(t, r.b, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 999)
		INSERT INTO ingest_quarantine(deveui,channel,reason,raw_value) SELECT 'A840410000000099','old','unknown_channel',i FROM n`)
	r.mustHear(r.body(`{"battery":1,"gpio_1":"on","gpio_2":"off"}`, ""))
	r.rows(`SELECT COUNT(*) AS n, MIN(raw_value+0) AS oldest FROM ingest_quarantine WHERE channel='old'`, `[{"n":998,"oldest":2}]`)
	r.rows(`SELECT COUNT(*) AS n FROM ingest_quarantine`, `[{"n":1000}]`)
}

// Uplink time is clampRecordedAt's.
func TestUC512IngestTime(t *testing.T) {
	r := newUC512Rig(t)
	for _, at := range []string{`null`, `""`, `"2026-10-28 09:00:00"`, `"2026-10-28T12:00:00Z"`, `"2023-12-31T23:59:59Z"`} {
		r.mustHear(r.body(`{"battery":1}`, `,"time":`+at))
	}
	r.rows(`SELECT recorded_at FROM device_data ORDER BY id`, `[{"recorded_at":"2026-10-28T10:05:00.000Z"},
		{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T09:00:00.000Z"},
		{"recorded_at":"2026-10-28T10:05:00.000Z"},{"recorded_at":"2026-10-28T10:05:00.000Z"}]`)
}

// Each mapped target is an edge-channels.json key whose edgeField is the
// device_data column of the same name.
func TestUC512ColumnsInManifest(t *testing.T) {
	r := newUC512Rig(t)
	var columns []string
	for _, row := range daRows(t, r.b, "SELECT name FROM pragma_table_info('device_data')").List {
		columns = append(columns, row.Get("name").MustString())
	}
	manifestPath := func(profile string) string {
		return "../../../../conf/full_raspberrypi_bcm27xx_" + profile + "/files/usr/share/node-red/edge-channels.json"
	}
	// bcm2712 has no Node-RED payload on foundation/1.0; bcm2709 always has.
	profiles := []string{"bcm2709"}
	if _, err := os.Stat(manifestPath("bcm2712")); err == nil {
		profiles = append(profiles, "bcm2712")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, profile := range profiles {
		data, err := os.ReadFile(manifestPath(profile))
		if err != nil {
			t.Fatal(err)
		}
		var manifest []struct {
			Key       string  `json:"key"`
			EdgeField *string `json:"edgeField"`
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		for decoded, target := range uc512Columns {
			i := slices.IndexFunc(manifest, func(e struct {
				Key       string  `json:"key"`
				EdgeField *string `json:"edgeField"`
			}) bool {
				return e.Key == target
			})
			if i < 0 || manifest[i].EdgeField == nil || *manifest[i].EdgeField != target || !slices.Contains(columns, target) {
				t.Fatalf("%s: %s -> %s is not a device_data column through the manifest", profile, decoded, target)
			}
		}
	}
	for _, target := range []string{"swt_1", "swt_2", "ext_temperature_c"} {
		if !slices.Contains(columns, target) {
			t.Fatalf("WATERMARK target %s is not a device_data column", target)
		}
	}
}

// Linked, the stored row queues one DEVICE_DATA_APPENDED event through the
// device_data trigger; the quarantine queues nothing.
func TestUC512IngestLinkedOutbox(t *testing.T) {
	r := newUC512Rig(t)
	daStatements(t, r.b, `INSERT INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at)
		VALUES ('cloud',1,'0016C001F1000001','2026-01-01T00:00:00.000Z')`)
	r.mustHear(r.body(`{"battery":87,"valve_1":"open","gpio_1":"off"}`, ""))
	r.rows(`SELECT (SELECT COUNT(*) FROM device_data) AS d, (SELECT COUNT(*) FROM ingest_quarantine) AS q,
		(SELECT COUNT(*) FROM sync_outbox) AS o, (SELECT COUNT(*) FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED') AS a`,
		`[{"d":1,"q":1,"o":1,"a":1}]`)
}
