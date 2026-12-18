package main

// The cases of scripts/test-radio-{store,flow}.js and of osi-radio-helper's
// tests that concern capture, with synthetic uplinks into a disposable copy of
// the seed database and a radio.db beside it.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/ingest"
	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const (
	radioTestInstallation = "11111111-1111-4111-8111-111111111111"
	radioTestGateway      = "0016C001F1000001"
	radioTestTester       = "A840410000000001"
	radioTestKiwi         = "A840410000000002"
	radioTestFrame        = "INlJhJz1BdwMCA=="
	radioTestTime         = "2026-09-22T15:36:28.199Z"
)

type radioHarness struct {
	t     *testing.T
	b     *backend
	radio *radioIngest
	path  string // radio.db
}

func newRadioHarness(t *testing.T) *radioHarness {
	t.Helper()
	t.Setenv("OSI_RADIO_CAPTURE_ENABLED", "1")
	t.Setenv("DEVICE_EUI", radioTestGateway)
	farming := copySeed(t, t.TempDir())
	db, err := openDB(farming)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	daStatements(t, b,
		`INSERT INTO installation_identity(singleton_id,installation_uuid,created_at,updated_at)
			VALUES (1,'`+radioTestInstallation+`','2026-01-01','2026-01-01')`,
		`INSERT INTO devices(deveui,name,type_id,created_at,updated_at) VALUES
			('`+radioTestTester+`','Tester','RAK10701_FIELD_TESTER','2026-01-01','2026-01-01'),
			('`+radioTestKiwi+`','Kiwi','KIWI_SENSOR','2026-01-01','2026-01-01')`,
	)
	h := &radioHarness{t: t, b: b, radio: &radioIngest{}, path: filepath.Join(filepath.Dir(farming), "radio.db")}
	t.Cleanup(func() { h.radio.close() })
	return h
}

func (h *radioHarness) deliver(body string) error {
	h.t.Helper()
	return h.radio.handle(h.b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func (h *radioHarness) mustDeliver(body string) {
	h.t.Helper()
	if err := h.deliver(body); err != nil {
		h.t.Fatal(err)
	}
}

// restart drops the open store, as a process restart does.
func (h *radioHarness) restart() {
	h.t.Helper()
	if err := h.radio.close(); err != nil {
		h.t.Fatal(err)
	}
	h.radio = &radioIngest{}
}

func (h *radioHarness) open() *sql.DB {
	h.t.Helper()
	db, err := sql.Open("sqlite", h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { db.Close() })
	return db
}

func (h *radioHarness) exec(statement string) {
	h.t.Helper()
	db := h.open()
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		h.t.Fatalf("%s: %v", statement, err)
	}
}

func (h *radioHarness) radioRows(query string) []jsvalue.Value {
	h.t.Helper()
	db := h.open()
	defer db.Close()
	rows, err := db.Query(query)
	if err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	values, err := rowsToValues(&farmRows{Rows: rows})
	if err != nil {
		h.t.Fatal(err)
	}
	return values
}

func (h *radioHarness) expect(query, want string) {
	h.t.Helper()
	daEqual(h.t, query, jsvalue.Arr(h.radioRows(query)...), daJSON(h.t, want))
}

func (h *radioHarness) farmExpect(query, want string) {
	h.t.Helper()
	daEqual(h.t, query, daRows(h.t, h.b, query), daJSON(h.t, want))
}

func (h *radioHarness) metadata(eventID string) jsvalue.Value {
	h.t.Helper()
	rows := h.radioRows("SELECT metadata_json FROM radio_uplinks WHERE deduplication_id='" + eventID + "'")
	if len(rows) != 1 {
		h.t.Fatalf("%d rows for %s", len(rows), eventID)
	}
	return rainStoredJSON(rows[0].Get("metadata_json"))
}

// radioBody is one uplink on fPort 1 with the tester frame.
func radioBody(id, eui, receivers string) string {
	return fmt.Sprintf(`{"deduplicationId":%q,"time":%q,"deviceInfo":{"devEui":%q},"fCnt":4,"fPort":1,"data":%q,"rxInfo":[%s]}`,
		id, radioTestTime, eui, radioTestFrame, receivers)
}

func radioReceiver(gateway string, uplinkID int) string {
	return fmt.Sprintf(`{"gatewayId":%q,"uplinkId":%d,"rssi":-93,"snr":7.75}`, gateway, uplinkID)
}

const (
	radioTestCount   = `SELECT COUNT(*) AS n FROM radio_uplinks`
	radioTestUplinks = `SELECT deveui, recorded_at, deduplication_id, dirty_generation FROM radio_uplinks ORDER BY id`
	radioTestDirty   = `SELECT history_key, generation, change_kind, source_row_id, status FROM radio_history_dirty ORDER BY source_row_id`
)

func TestRadioIngestMigrationsMatchShippedChecksums(t *testing.T) {
	// sha256sum of osi-radio-helper/migrations at 86d3e16c.
	want := []string{
		"3e4393b5bbe985e4de65e22fe206a42569e8c34f66a3acb0bb7be4e675a70356",
		"bc7aee8f0ee95b31d68c5292623f1fdf33520c390d906e82840e6401e00cdf88",
	}
	if len(radioCaptureMigrations) != len(want) {
		t.Fatalf("%d migrations", len(radioCaptureMigrations))
	}
	for i, migration := range radioCaptureMigrations {
		digest := sha256.Sum256([]byte(migration.sql))
		if got := hex.EncodeToString(digest[:]); got != want[i] || migration.version != i+1 {
			t.Errorf("%s: version %d, sha256 %s", migration.name, migration.version, got)
		}
	}
}

func TestRadioIngestCaptureFlag(t *testing.T) {
	for _, value := range []string{"", "0", "yes", " 1"} {
		t.Run("off "+value, func(t *testing.T) {
			h := newRadioHarness(t)
			t.Setenv("OSI_RADIO_CAPTURE_ENABLED", value)
			h.mustDeliver(`{`)
			h.mustDeliver(radioBody("off", radioTestKiwi, ""))
			if _, err := os.Stat(h.path); !os.IsNotExist(err) {
				t.Fatalf("radio.db: %v", err)
			}
			h.farmExpect(`SELECT COUNT(*) AS n FROM radio_store_identity`, `[{"n":0}]`)
			if h.radio.state != "" {
				t.Fatalf("state %q", h.radio.state)
			}
		})
	}
	for _, value := range []string{"1", "true", "TRUE"} {
		t.Run("on "+value, func(t *testing.T) {
			h := newRadioHarness(t)
			t.Setenv("OSI_RADIO_CAPTURE_ENABLED", value)
			h.mustDeliver(radioBody("on", radioTestKiwi, ""))
			h.expect(radioTestCount, `[{"n":1}]`)
		})
	}
}

func TestRadioIngestPassiveCaptureAcrossSensors(t *testing.T) {
	h := newRadioHarness(t)
	const effects = `SELECT (SELECT COUNT(*) FROM uplink_effect_receipts) AS receipts, (SELECT COUNT(*) FROM sync_outbox) AS outbox,
		(SELECT COUNT(*) FROM sync_history_dirty_keys) AS dirty, (SELECT COUNT(*) FROM device_data) AS data`
	before := daRows(t, h.b, effects)
	h.mustDeliver(radioBody("tester", strings.ToLower(radioTestTester), radioReceiver("0016c001f1000002", 1)))
	h.mustDeliver(radioBody("kiwi", radioTestKiwi, radioReceiver("0016c001f1000002", 2)))
	h.mustDeliver(radioBody("unregistered", "A840410000000009", ""))

	h.expect(radioTestUplinks, `[
		{"deveui":"A840410000000001","recorded_at":"2026-09-22T15:36:28.199Z","deduplication_id":"tester","dirty_generation":1},
		{"deveui":"A840410000000002","recorded_at":"2026-09-22T15:36:28.199Z","deduplication_id":"kiwi","dirty_generation":1},
		{"deveui":"A840410000000009","recorded_at":"2026-09-22T15:36:28.199Z","deduplication_id":"unregistered","dirty_generation":1}]`)
	h.expect(radioTestDirty, `[
		{"history_key":"RADIO_UPLINK|0016C001F1000001|1","generation":1,"change_kind":"correction","source_row_id":1,"status":"pending"},
		{"history_key":"RADIO_UPLINK|0016C001F1000001|2","generation":1,"change_kind":"correction","source_row_id":2,"status":"pending"},
		{"history_key":"RADIO_UPLINK|0016C001F1000001|3","generation":1,"change_kind":"correction","source_row_id":3,"status":"pending"}]`)
	h.expect(`SELECT installation_uuid, COUNT(*) AS n FROM radio_uplinks`, `[{"installation_uuid":"`+radioTestInstallation+`","n":3}]`)
	h.expect(`SELECT version, name FROM radio_store_schema_ledger ORDER BY version`,
		`[{"version":1,"name":"0001__radio_store.sql"},{"version":2,"name":"0002__radio_store_ledger.sql"}]`)
	h.farmExpect(`SELECT installation_uuid, state FROM radio_store_identity`,
		`[{"installation_uuid":"`+radioTestInstallation+`","state":"ACTIVE"}]`)
	bound := h.radioRows(`SELECT radio_store_uuid AS id FROM radio_store_identity`)
	daEqual(t, "marker", daRows(t, h.b, `SELECT radio_store_uuid AS id FROM radio_store_identity`), daJSON(t, rainJSON(jsvalue.Arr(bound...))))
	// Capture changes radio.db and its marker only.
	daEqual(t, "farming effects", daRows(t, h.b, effects), daJSON(t, rainJSON(before)))
	if h.radio.state != "active" || h.radio.reason != "" {
		t.Fatalf("state %q %q", h.radio.state, h.radio.reason)
	}
}

// The stored document must be the flows' bytes: the merge compares receivers
// as text, and either backend may read the other's row.
func TestRadioIngestMetadataMatchesFlows(t *testing.T) {
	h := newRadioHarness(t)
	daStatements(t, h.b,
		`INSERT INTO gateway_locations(gateway_device_eui,latitude,longitude,source,status,last_good_fix_at,sync_version,updated_at) VALUES
			('0016C001F1000002',46.5,6.5,'gpsd','fix','2026-09-22T15:35:28.199Z',3,'2026-09-22T15:35:28.199Z'),
			('0016C001F1000003',46.5,6.5,'static','fix','2026-01-01T00:00:00Z',0,'2026-02-01T00:00:00Z'),
			('0016C001F1000004',46.5,6.5,'gpsd','fix','2026-09-22T15:31:28.198Z',0,'2026-09-22T15:31:28.198Z'),
			('0016C001F1000005',46.5,6.5,'gpsd','fix','2026-09-22T15:36:29Z',0,'2026-09-22T15:36:29Z'),
			('0016C001F1000006',NULL,NULL,'gpsd','no_fix',NULL,0,'2026-09-22T15:36:00Z')`)
	revision := func(id, latitude, effective, supersedes string) {
		daStatements(t, h.b, `INSERT INTO device_installation_location_revisions(revision_uuid,device_eui,installation_uuid,revision_no,
			latitude,longitude,accuracy_m,antenna_height_agl_m,coordinate_source,effective_from,recorded_at,supersedes_revision_uuid,created_at)
			VALUES ('`+id+`','`+radioTestTester+`','`+radioTestInstallation+`',(SELECT COUNT(*)+1 FROM device_installation_location_revisions),
			`+latitude+`,6.25,2,4,'manual','`+effective+`','2026-02-01T00:00:00Z',`+supersedes+`,'2026-02-01T00:00:00Z')`)
	}
	revision("rev-a", "46.1", "2026-02-01T00:00:00.000Z", "NULL")
	revision("rev-b", "46.2", "2026-02-01T00:00:00.000Z", "'rev-a'")
	revision("rev-future", "46.3", "2026-12-01T00:00:00.000Z", "NULL")

	var receivers []string
	for _, gateway := range []string{"7", "6", "5", "4", "3", "2"} {
		receivers = append(receivers, `{"gatewayId":"0016c001f100000`+gateway+`","uplinkId":1`+gateway+
			`,"rssi":-93,"snr":7.75,"channel":2,"crcStatus":"CRC_OK"}`)
	}
	before := time.UnixMilli(time.Now().UnixMilli())
	h.mustDeliver(`{"deduplicationId":"golden","time":"` + radioTestTime + `","deviceInfo":{"devEui":"a840410000000001"},
		"fCnt":4,"adr":true,"fPort":1,"data":"` + radioTestFrame + `",
		"txInfo":{"frequency":868100000,"modulation":{"lora":{"bandwidth":125000,"spreadingFactor":12,"codeRate":"CR_4_5"}}},
		"rxInfo":[` + strings.Join(receivers, ",") + `]}`)

	stored := h.radioRows(`SELECT metadata_json FROM radio_uplinks`)[0].Get("metadata_json").MustString()
	ingested := h.metadata("golden").Get("ingested_at").MustString()
	at, ok := jsdate.Parse(ingested, time.UTC)
	if !ok || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("ingested_at %q", ingested)
	}
	receiver := func(n, position string) string {
		return `{"gateway_id":"0016C001F100000` + n + `","uplink_id_num":1` + n +
			`,"rssi_dbm":-93,"snr_db":7.75,"channel":2,"crc_status":"CRC_OK","position":` + position + `}`
	}
	position := func(fix, source, version string) string {
		return `{"latitude":46.5,"longitude":6.5,"altitude_m":null,"accuracy_m":null,"hdop":null,"satellites":null,"fix_time":"` + fix +
			`","source":"` + source + `","sync_version":` + version + `}`
	}
	want := `{"version":1,"ingested_at":"` + ingested + `","timestamp_source":"network","deduplication_uncertain":false,` +
		`"radio":{"frequency_hz":868100000,"spreading_factor":12,"bandwidth_hz":125000,"coding_rate":"CR_4_5","f_cnt":4,"adr":true,"f_port":1},` +
		`"reported_position":{"latitude":46.4999993,"longitude":6.4999982,"altitude_m":500,"accuracy_m":1.1,"hdop":1.2,"satellites":8,` +
		`"fix_time":"` + radioTestTime + `","source":"field_tester","sync_version":null},"receivers":[` +
		strings.Join([]string{
			receiver("2", position("2026-09-22T15:35:28.199Z", "gpsd", "3")),
			receiver("3", position("2026-01-01T00:00:00.000Z", "static", "0")),
			receiver("4", "null"), receiver("5", "null"), receiver("6", "null"), receiver("7", "null"),
		}, ",") +
		`],"device_location":{"revision_uuid":"rev-b","latitude":46.2,"longitude":6.25,"altitude_m":null,"accuracy_m":2,` +
		`"antenna_height_agl_m":4,"effective_from":"2026-02-01T00:00:00.000Z","coordinate_source":"manual",` +
		`"installation_uuid":"` + radioTestInstallation + `","sync_version":1}}`
	if stored != want {
		t.Fatalf("metadata\n got: %s\nwant: %s", stored, want)
	}
}

func TestRadioIngestTesterPosition(t *testing.T) {
	for _, c := range []struct {
		name, eui, port, data, setup string
		decoded                      bool
	}{
		{name: "typed tester", eui: radioTestTester, port: "1", data: radioTestFrame, decoded: true},
		{name: "other device type", eui: radioTestKiwi, port: "1", data: radioTestFrame},
		{name: "unregistered", eui: "A840410000000009", port: "1", data: radioTestFrame},
		{name: "deleted tester", eui: radioTestTester, port: "1", data: radioTestFrame,
			setup: `UPDATE devices SET deleted_at='2026-09-01' WHERE deveui='` + radioTestTester + `'`},
		{name: "other port", eui: radioTestTester, port: "2", data: radioTestFrame},
		{name: "short frame", eui: radioTestTester, port: "1", data: "AQID"},
		{name: "no fix", eui: radioTestTester, port: "1", data: "AAAAAAAAAAAAAA=="},
		{name: "four satellites", eui: radioTestTester, port: "1", data: "INlJhJz1BdwMBA=="},
		{name: "HDOP above 2", eui: radioTestTester, port: "1", data: "INlJhJz1BdwVCA=="},
		{name: "HDOP 2 and five satellites", eui: radioTestTester, port: "1", data: "INlJhJz1BdwUBQ==", decoded: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newRadioHarness(t)
			if c.setup != "" {
				daStatements(t, h.b, c.setup)
			}
			h.mustDeliver(`{"deduplicationId":"p","time":"` + radioTestTime + `","deviceInfo":{"devEui":"` + c.eui + `"},"fPort":` +
				c.port + `,"data":"` + c.data + `","rxInfo":[` + radioReceiver("0016c001f1000002", 1) + `]}`)
			metadata := h.metadata("p")
			if got := metadata.Get("reported_position").Truthy(); got != c.decoded {
				t.Fatalf("decoded %v", got)
			}
			// Receivers are kept whatever the position.
			if n := len(metadata.Get("receivers").List); n != 1 {
				t.Fatalf("%d receivers", n)
			}
		})
	}
}

func TestRadioIngestReplayAndReceiverMerge(t *testing.T) {
	h := newRadioHarness(t)
	a, b := radioReceiver("000000000000000a", 1), radioReceiver("000000000000000b", 2)
	receivers := func() string {
		var out []string
		for _, receiver := range h.metadata("m").Get("receivers").List {
			out = append(out, receiver.Get("gateway_id").MustString()+"/"+receiver.Get("uplink_id_num").MustString())
		}
		return strings.Join(out, " ")
	}
	state := func(generation int, status, want string) {
		t.Helper()
		h.expect(`SELECT dirty_generation AS g FROM radio_uplinks`, fmt.Sprintf(`[{"g":%d}]`, generation))
		h.expect(`SELECT generation AS g, status FROM radio_history_dirty`, fmt.Sprintf(`[{"g":%d,"status":%q}]`, generation, status))
		if got := receivers(); got != want {
			t.Fatalf("receivers %q, want %q", got, want)
		}
	}

	h.mustDeliver(radioBody("m", radioTestKiwi, b+","+b))
	state(1, "pending", "000000000000000B/2")
	h.exec(`UPDATE radio_history_dirty SET status='transferred'`)
	h.mustDeliver(radioBody("m", radioTestKiwi, b))
	state(1, "transferred", "000000000000000B/2")
	// A second gateway, and the first one heard again after a restart.
	h.restart()
	h.mustDeliver(radioBody("m", radioTestKiwi, a+","+b))
	state(2, "pending", "000000000000000A/1 000000000000000B/2")
	h.mustDeliver(radioBody("m", radioTestKiwi, a))
	state(2, "pending", "000000000000000A/1 000000000000000B/2")
	h.mustDeliver(radioBody("m", radioTestKiwi, radioReceiver("000000000000000a", 7)))
	state(3, "pending", "000000000000000A/1 000000000000000A/7 000000000000000B/2")

	for _, c := range []struct{ name, body, want string }{
		{"another reading", radioBody("m", radioTestKiwi, strings.Replace(a, "-93", "-94", 1)+","+radioReceiver("000000000000000c", 3)),
			"conflicting receiver metadata"},
		{"two readings in one message", radioBody("m", radioTestKiwi, a+","+strings.Replace(a, "-93", "-94", 1)),
			"conflicting receiver metadata"},
		{"another device", radioBody("m", radioTestTester, a), "conflicts with device or timestamp"},
		{"another time", strings.Replace(radioBody("m", radioTestKiwi, a), "15:36:28", "15:36:29", 1),
			"conflicts with device or timestamp"},
	} {
		if err := h.deliver(c.body); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.name, err)
		}
		if h.radio.state != "paused" {
			t.Fatalf("%s: state %q", c.name, h.radio.state)
		}
		state(3, "pending", "000000000000000A/1 000000000000000A/7 000000000000000B/2")
	}
	h.expect(radioTestCount, `[{"n":1}]`)
}

func TestRadioIngestReceiverLimit(t *testing.T) {
	list := func(from, to int) string {
		var out []string
		for i := from; i < to; i++ {
			out = append(out, radioReceiver(fmt.Sprintf("%016x", i), 1))
		}
		return strings.Join(out, ",")
	}
	h := newRadioHarness(t)
	if err := h.deliver(radioBody("wide", radioTestKiwi, list(0, 65))); err == nil || !strings.Contains(err.Error(), "fan-out exceeds 64") {
		t.Fatalf("error %v", err)
	}
	h.mustDeliver(radioBody("full", radioTestKiwi, list(0, 64)))
	if err := h.deliver(radioBody("full", radioTestKiwi, list(64, 65))); err == nil ||
		!strings.Contains(err.Error(), "merged radio metadata exceeds limit") {
		t.Fatalf("error %v", err)
	}
	h.expect(`SELECT deduplication_id, dirty_generation FROM radio_uplinks`, `[{"deduplication_id":"full","dirty_generation":1}]`)
	if n := len(h.metadata("full").Get("receivers").List); n != 64 {
		t.Fatalf("%d receivers", n)
	}
}

func TestRadioIngestEventIdentity(t *testing.T) {
	frame := `{"time":"` + radioTestTime + `","devAddr":"01ABCDEF","fCnt":7,"fPort":2,"deviceInfo":{"devEui":"a840410000000002"}}`
	t.Run("frame key", func(t *testing.T) {
		h := newRadioHarness(t)
		h.mustDeliver(frame)
		h.mustDeliver(frame)
		// sha256 of ["radio:A840410000000002",["frame","01ABCDEF",7,2,"2026-09-22T15:36:28.199Z"]].
		const key = "9ccbe384a928f01f462ad56fa0b27315f575f15197bfb03d531d1254c1a1c357"
		h.expect(`SELECT deduplication_id FROM radio_uplinks`, `[{"deduplication_id":"`+key+`"}]`)
		if h.metadata(key).Get("deduplication_uncertain").Truthy() {
			t.Fatal("uncertain")
		}
	})
	t.Run("no identity", func(t *testing.T) {
		h := newRadioHarness(t)
		body := strings.Replace(frame, `"fCnt":7,`, ``, 1)
		h.mustDeliver(body)
		h.mustDeliver(body)
		rows := h.radioRows(`SELECT deduplication_id AS id FROM radio_uplinks`)
		uuid4 := regexp.MustCompile(`^[0-9a-f-]{36}$`)
		if len(rows) != 2 || !uuid4.MatchString(rows[0].Get("id").MustString()) ||
			rows[0].Get("id").MustString() == rows[1].Get("id").MustString() {
			t.Fatalf("rows %s", rainJSON(jsvalue.Arr(rows...)))
		}
		if !h.metadata(rows[0].Get("id").MustString()).Get("deduplication_uncertain").Truthy() {
			t.Fatal("certain")
		}
	})
	t.Run("no network time", func(t *testing.T) {
		h := newRadioHarness(t)
		h.mustDeliver(`{"deduplicationId":" spaced ","deviceInfo":{"devEui":"a840410000000002"}}`)
		metadata := h.metadata("spaced")
		if got := metadata.Get("timestamp_source").MustString(); got != "ingest" {
			t.Fatalf("timestamp_source %q", got)
		}
		h.expect(`SELECT recorded_at FROM radio_uplinks`, `[{"recorded_at":"`+metadata.Get("ingested_at").MustString()+`"}]`)
	})
}

func TestRadioIngestRollback(t *testing.T) {
	h := newRadioHarness(t)
	a, b := radioReceiver("000000000000000a", 1), radioReceiver("000000000000000b", 2)
	h.mustDeliver(radioBody("first", radioTestKiwi, a))
	h.exec(`CREATE TRIGGER fault_insert BEFORE INSERT ON radio_history_dirty BEGIN SELECT RAISE(ABORT,'synthetic fault'); END`)

	// The new row and the merge each roll back with their dirty mark.
	for _, body := range []string{radioBody("second", radioTestKiwi, a), radioBody("first", radioTestKiwi, b)} {
		if err := h.deliver(body); err == nil || !strings.Contains(err.Error(), "synthetic fault") {
			t.Fatalf("error %v", err)
		}
		h.expect(radioTestCount, `[{"n":1}]`)
		h.expect(`SELECT dirty_generation AS g FROM radio_uplinks`, `[{"g":1}]`)
		if n := len(h.metadata("first").Get("receivers").List); n != 1 {
			t.Fatalf("%d receivers", n)
		}
	}
	h.exec(`DROP TRIGGER fault_insert`)
	h.mustDeliver(radioBody("second", radioTestKiwi, a))
	h.mustDeliver(radioBody("first", radioTestKiwi, b))
	h.expect(`SELECT deduplication_id, dirty_generation AS g FROM radio_uplinks ORDER BY id`,
		`[{"deduplication_id":"first","g":2},{"deduplication_id":"second","g":1}]`)
}

func TestRadioIngestFailsClosed(t *testing.T) {
	marker := func(installation, state string) string {
		return `INSERT INTO radio_store_identity(singleton_id,radio_store_uuid,installation_uuid,state,created_at,updated_at)
			VALUES (1,'synthetic-store','` + installation + `','` + state + `','2026-01-01','2026-01-01')`
	}
	file := func(suffix string) func(*radioHarness) {
		return func(h *radioHarness) { writeFixture(h.t, h.path+suffix, nil) }
	}
	statement := func(statement string) func(*radioHarness) {
		return func(h *radioHarness) { daStatements(h.t, h.b, statement) }
	}
	plain := radioBody("x", radioTestKiwi, "")
	for _, c := range []struct {
		name    string
		prepare func(*radioHarness)
		body    string
		want    string
		keeps   bool // radio.db existed before
	}{
		{name: "no identity", prepare: statement(`DELETE FROM installation_identity`), want: "installation recovery prevents"},
		{name: "blocked", prepare: statement(`UPDATE installation_identity SET recovery_state='BLOCKED', recovery_operation_uuid='op'`),
			want: "installation recovery prevents"},
		{name: "no gateway", prepare: func(h *radioHarness) { h.t.Setenv("DEVICE_EUI", "") }, want: "gateway EUI required"},
		{name: "orphaned sidecar", prepare: file("-wal"), want: "orphaned radio sidecars"},
		{name: "unmarked file", prepare: file(""), want: "identity marker missing", keeps: true},
		{name: "marker without file", prepare: statement(marker(radioTestInstallation, "ACTIVE")), want: "radio store file missing"},
		{name: "interrupted creation", prepare: statement(marker(radioTestInstallation, "CREATING")), want: "radio store recovery required"},
		{name: "foreign marker", prepare: statement(marker("22222222-2222-4222-8222-222222222222", "ACTIVE")),
			want: "radio store recovery required"},
		{name: "null receiver", body: radioBody("x", radioTestKiwi, "null"), want: "invalid receiver entry"},
		{name: "receiver without gateway", body: radioBody("x", radioTestKiwi, `{"rssi":-1}`), want: "receiver gateway_id required"},
		{name: "text signal", body: radioBody("x", radioTestKiwi, `{"gatewayId":"000000000000000a","rssi":"-1"}`),
			want: "invalid numeric metadata"},
		{name: "negative counter", body: strings.Replace(plain, `"fCnt":4`, `"fCnt":-1`, 1), want: "invalid numeric metadata"},
		{name: "bad device", body: radioBody("x", "nope", ""), want: "DevEUI"},
		{name: "bad time", body: strings.Replace(plain, radioTestTime, "soon", 1), want: "ISO timestamp"},
		{name: "numeric event id", body: strings.Replace(plain, `"x"`, `7`, 1), want: "invalid deduplication id"},
		{name: "long event id", body: radioBody(strings.Repeat("x", 257), radioTestKiwi, ""), want: "invalid deduplication id"},
		{name: "not an object", body: `[1]`, want: "invalid uplink envelope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newRadioHarness(t)
			if c.prepare != nil {
				c.prepare(h)
			}
			body := c.body
			if body == "" {
				body = plain
			}
			if err := h.deliver(body); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if h.radio.state != "paused" || !strings.Contains(h.radio.reason, c.want) {
				t.Fatalf("state %q %q", h.radio.state, h.radio.reason)
			}
			info, err := os.Stat(h.path)
			if c.keeps {
				if err != nil || info.Size() != 0 {
					t.Fatalf("existing file changed: %v", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("radio.db: %v", err)
			}
		})
	}
}

func TestRadioIngestRefusesChangedStore(t *testing.T) {
	for _, c := range []struct{ name, statement, want string }{
		{"checksum", `UPDATE radio_store_schema_ledger SET checksum='tampered' WHERE version=1`, "checksum mismatch"},
		{"newer ledger", `INSERT INTO radio_store_schema_ledger VALUES (3,'0003__later.sql','x','2026-01-01')`, "newer than runtime"},
		{"gapped ledger", `DELETE FROM radio_store_schema_ledger WHERE version=1`, "noncontiguous"},
		{"empty ledger", `DELETE FROM radio_store_schema_ledger`, "ledger missing"},
		{"foreign file", `UPDATE radio_store_identity SET radio_store_uuid='other'`, "identity mismatch"},
		{"deleted file", "", "radio store file missing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newRadioHarness(t)
			h.mustDeliver(radioBody("kept", radioTestKiwi, ""))
			h.restart()
			if c.statement != "" {
				h.exec(c.statement)
			} else if err := os.Remove(h.path); err != nil {
				t.Fatal(err)
			}
			if err := h.deliver(radioBody("refused", radioTestKiwi, "")); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if c.statement != "" {
				h.expect(radioTestCount, `[{"n":1}]`)
			} else if _, err := os.Stat(h.path); !os.IsNotExist(err) {
				t.Fatalf("radio.db recreated: %v", err)
			}
		})
	}
}

func TestRadioIngestStorageBudget(t *testing.T) {
	for _, c := range []struct {
		name  string
		limit func(*radioIngest)
	}{
		{"budget", func(r *radioIngest) { r.budgetBytes = 1 }},
		{"free space floor", func(r *radioIngest) { r.freeFloorBytes = 1 << 62 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newRadioHarness(t)
			c.limit(h.radio)
			if err := h.deliver(radioBody("over", radioTestKiwi, "")); err == nil || !strings.Contains(err.Error(), "storage budget") {
				t.Fatalf("error %v", err)
			}
			h.expect(radioTestCount, `[{"n":0}]`)
			h.restart()
			h.mustDeliver(radioBody("over", radioTestKiwi, ""))
			h.expect(radioTestCount, `[{"n":1}]`)
		})
	}
}
