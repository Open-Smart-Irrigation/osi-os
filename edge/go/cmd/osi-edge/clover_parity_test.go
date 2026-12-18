package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"testing"
	"unicode/utf16"

	"osi-edge/internal/history"
	"osi-edge/internal/ingest"
	"osi-edge/internal/jsvalue"
)

// The Tektelic codec's example frame: 1390 kHz (GWC 0.3), 860 mV, ambient.
const cloverParityFrame = "0104056e0202035c09650d570b6700ad0b68a5"

func cloverParityData(t *testing.T, frame string) string {
	t.Helper()
	raw, err := hex.DecodeString(frame)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func cloverParityUplink(deviceInfo, id, data string) ingest.Uplink {
	return ingest.Uplink{Payload: []byte(fmt.Sprintf(`{"deduplicationId":%q,"deviceInfo":{"devEui":"a840410000000001",%s},
		"time":"2025-01-02T03:04:05Z","fPort":10,"data":%q,
		"object":{"ambient_temperature":17.3,"input5_frequency":6500,"input6_frequency":800}}`, id, deviceInfo, data))}
}

// Actual ingest into the schema-86 seed, which already carries upstream 0085
// and 0086, then the stored row through the history payload projection.
func TestCloverParityIngestToHistory(t *testing.T) {
	t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", "")
	db, err := openTestFarmDB(nodeTextDriver, copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// The seed must already hold both migrations, applied from exactly these
	// fixture texts; nothing is re-applied.
	for version, name := range map[int]string{85: "0085__clover_soil_observations.sql", 86: "0086__dendrometer_projection_evidence.sql"} {
		raw, err := os.ReadFile("testdata/clover/" + name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		var gotName, checksum, status string
		if err := db.QueryRow("SELECT name, checksum, status FROM schema_migrations WHERE version = ?", version).Scan(&gotName, &checksum, &status); err != nil {
			t.Fatalf("seed ledger row %d: %v", version, err)
		}
		if gotName != name || checksum != hex.EncodeToString(sum[:]) || status != "applied" {
			t.Fatalf("seed ledger row %d = %s %s %s, want %s %x applied", version, gotName, checksum, status, name, sum)
		}
	}
	statements := []string{"PRAGMA foreign_keys = ON"}
	statements = append(statements, `INSERT INTO devices (deveui, name, type_id, created_at, updated_at)
		VALUES ('A840410000000001', 'Synthetic Clover', 'TEKTELIC_CLOVER', '2025-01-01', '2025-01-01')`)
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}

	uplink := cloverParityUplink(`"deviceProfileName":"OSI CLOVER Sensor"`, "seed", cloverParityData(t, cloverParityFrame))
	// A second backend has no memory cache, so SQLite must drop the replay.
	for _, b := range []*backend{{db: db}, {db: db}} {
		if err := (&kiwiIngest{}).handle(b, t.Context(), uplink); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := queryValues(context.Background(), db, "SELECT * FROM device_data")
	if err != nil || len(rows) != 1 {
		t.Fatalf("device_data rows = %d, err = %v", len(rows), err)
	}
	row := rows[0]
	for _, column := range []string{"swt_1", "swt_2", "swt_3", "swt_wm1", "swt_wm2", "clover_gwc_category"} {
		if got := row.Get(column); got.Kind != jsvalue.Null {
			t.Errorf("%s = %s, want null", column, got.MustString())
		}
	}
	// V8 and Go may differ in the last bit of the logarithm.
	if got := row.Get("soil_temp_1"); math.Abs(got.Num-(236.36-32.46*math.Log(860))) > 1e-12 {
		t.Errorf("soil_temp_1 = %v", got.Num)
	}
	if row.Get("ambient_temperature").Num != 17.3 || row.Get("recorded_at").MustString() != "2025-01-02T03:04:05.000Z" ||
		row.Get("uplink_key").Kind != jsvalue.String {
		t.Errorf("stored ambient, time or key differs: %#v", row)
	}

	payload := history.DeviceDataPayload(row)
	if payload.Get("uplink_key").Kind != jsvalue.Undefined || payload.Get("clover_gwc_category").Kind != jsvalue.Undefined ||
		payload.Get("clover_gwc_mass_ratio").Num != 0.3 || payload.Get("soil_temp_1").Num != row.Get("soil_temp_1").Num {
		t.Errorf("history payload = %#v", payload)
	}
	var prior []jsvalue.Field
	for _, field := range row.Fields {
		switch string(utf16.Decode(field.Key)) {
		case "uplink_key", "clover_gwc_mass_ratio", "clover_gwc_category":
		default:
			prior = append(prior, field)
		}
	}
	key, err := history.HistoryKey("device_data", "0016C001F1000001", row)
	if err != nil {
		t.Fatal(err)
	}
	want, err := history.HashHistoryRow("device_data", key, jsvalue.Obj(prior...))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := history.HashHistoryRow("device_data", key, payload); err != nil || got != want {
		t.Errorf("v1 hash = %s, %v; want %s", got, err, want)
	}
}

func TestCloverParityRoutingAndRegistration(t *testing.T) {
	t.Setenv("CHIRPSTACK_PROFILE_KIWI", "configured-kiwi")
	t.Setenv("CHIRPSTACK_PROFILE_CLOVER", "configured-clover")
	t.Setenv("CHIRPSTACK_APP_FIELD_TESTER", "field-test")
	b := testKiwiBackend(t)
	if _, err := b.db.Exec("INSERT INTO devices (deveui) VALUES ('A840410000000001')"); err != nil {
		t.Fatal(err)
	}
	const clover, kiwi = "TEKTELIC_CLOVER", "KIWI_SENSOR"
	data := cloverParityData(t, cloverParityFrame)
	for i, step := range []struct {
		deviceInfo, registered string
		deleted                bool
		swt, soil              bool
	}{
		{`"deviceProfileId":"configured-clover"`, clover, false, false, true},
		{`"deviceProfileId":"46bdcc01-86db-41bd-bbf8-78cc439edae5"`, clover, false, false, true},
		{`"deviceProfileName":"Cloud Clover"`, clover, false, false, true},
		{`"deviceProfileId":"configured-clover","deviceProfileName":"KIWI"`, clover, false, false, false},
		{`"deviceProfileId":"configured-kiwi","deviceProfileName":"CLOVER"`, kiwi, false, false, false},
		{`"deviceProfileId":"configured-kiwi"`, clover, false, false, false},
		{`"deviceProfileId":"configured-clover"`, kiwi, false, false, false},
		{`"deviceProfileId":"configured-kiwi"`, kiwi, false, true, false},
		{`"deviceProfileId":"ae4194a5-56f8-4ca0-a129-8ad958505e1e"`, clover, true, true, false},
		{`"deviceProfileId":"configured-clover"`, clover, true, false, false},
	} {
		var deletedAt any
		if step.deleted {
			deletedAt = "2025-01-01"
		}
		if _, err := b.db.Exec("UPDATE devices SET type_id = ?, deleted_at = ? WHERE deveui = 'A840410000000001'", step.registered, deletedAt); err != nil {
			t.Fatal(err)
		}
		if err := (&kiwiIngest{}).handle(b, t.Context(), cloverParityUplink(step.deviceInfo, fmt.Sprint("route-", i), data)); err != nil {
			t.Fatal(err)
		}
		var count int
		var swt, legacy, soil, ambient bool
		if err := b.db.QueryRow(`SELECT (SELECT count(*) FROM device_data),
			swt_1 IS NOT NULL AND swt_2 IS NOT NULL, swt_wm1 IS NOT NULL OR swt_wm2 IS NOT NULL,
			soil_temp_1 IS NOT NULL AND clover_gwc_mass_ratio IS NOT NULL, ambient_temperature = 17.3
			FROM device_data ORDER BY id DESC LIMIT 1`).Scan(&count, &swt, &legacy, &soil, &ambient); err != nil {
			t.Fatal(err)
		}
		if count != i+1 || swt != step.swt || legacy != step.swt || soil != step.soil || !ambient {
			t.Errorf("step %d: rows %d, swt %v/%v, soil %v, ambient %v", i, count, swt, legacy, soil, ambient)
		}
	}
	tester := `"deviceProfileId":"configured-clover","applicationId":"FIELD-TEST"`
	if err := (&kiwiIngest{}).handle(b, t.Context(), cloverParityUplink(tester, "tester", data)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := b.db.QueryRow("SELECT count(*) FROM device_data").Scan(&count); err != nil || count != 10 {
		t.Errorf("after field tester: %d rows, err %v", count, err)
	}
}

func TestCloverParityRawFrames(t *testing.T) {
	celsius := func(millivolts float64) any { return 236.36 - float64(32.46*math.Log(millivolts)) }
	for _, c := range []struct {
		frame string
		want  cloverSoil
	}{
		{"0104057a02020001", cloverSoil{celsius(1), nil, "Dry"}},
		{"0104052a0202ffff", cloverSoil{celsius(65535), nil, "Wet"}},
		{"01040577020205b1", cloverSoil{celsius(1457), 0.1, nil}},
		{"010405780202035c", cloverSoil{celsius(860), nil, "Dry"}},
		{"0104053e", cloverSoil{nil, 1.2, nil}},
		{"0104053d", cloverSoil{nil, nil, "Wet"}},
		{"010405290202035c", cloverSoil{celsius(860), nil, nil}},
		{"0104057b", cloverSoil{}},
		{"0104057702020000", cloverSoil{nil, 0.1, nil}},
		{"0a7101040202030401040552", cloverSoil{nil, 0.8, nil}},
		{"01", cloverSoil{}},
		{"0104055201", cloverSoil{}},
		{"010405", cloverSoil{}},
		{"010405520b67ff", cloverSoil{}},
		{"010405527f7f", cloverSoil{}},
		{"0104055201040562", cloverSoil{}},
		{"020202bc02020160", cloverSoil{}},
	} {
		event := jsvalue.Obj(jsvalue.Property("fPort", jsvalue.Num(10)),
			jsvalue.Property("data", jsvalue.Str(cloverParityData(t, c.frame))))
		if got := readCloverSoil(event); got != c.want {
			t.Errorf("%s: got %v, want %v", c.frame, got, c.want)
		}
	}
	valid := cloverParityData(t, "01040577") // "AQQFdw=="
	for _, c := range []struct {
		port, data jsvalue.Value
	}{
		{jsvalue.Num(3), jsvalue.Str(valid)},
		{jsvalue.Str("10"), jsvalue.Str(valid)},
		{jsvalue.Num(10), jsvalue.Str(valid + " ")},
		{jsvalue.Num(10), jsvalue.Str(valid + "\n")},
		{jsvalue.Num(10), jsvalue.Str("AQQFdw")},
		{jsvalue.Num(10), jsvalue.Str("AQQFdx==")},
		{jsvalue.Num(10), jsvalue.Nil()},
	} {
		event := jsvalue.Obj(jsvalue.Property("fPort", c.port), jsvalue.Property("data", c.data))
		if got := readCloverSoil(event); got != (cloverSoil{}) {
			t.Errorf("port %v data %v: got %v, want no soil", c.port, c.data, got)
		}
	}
}
