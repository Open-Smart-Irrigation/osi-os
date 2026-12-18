package main

// Synthetic vectors of scripts/test-history-source-v2.js and
// test-history-helper.js for legacySensorHistory, and of its longer ranges.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const (
	sensorHistoryA = "A840410000000002"
	sensorHistoryB = "A840410000000003"
	// Every fixed vector asks at this instant unless it names another.
	sensorHistoryNow = "2026-06-10T12:00:00Z"
)

// newSensorHistoryBackend has user 1's UTC zone 1 with two KIWI sensors.
func newSensorHistoryBackend(t *testing.T) *backend {
	t.Helper()
	b := newRainHistoryBackend(t, "0", "UPDATE irrigation_zones SET timezone = 'UTC' WHERE id = 1")
	sensorHistoryDevice(t, b, sensorHistoryA, "KIWI_SENSOR", "1")
	sensorHistoryDevice(t, b, sensorHistoryB, "KIWI_SENSOR", "1")
	return b
}

// zone is a zone id or NULL.
func sensorHistoryDevice(t *testing.T, b *backend, eui, typeID, zone string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
		VALUES('%s','Sensor','%s',1,%s,'2026-01-01','2026-01-01')`, eui, typeID, zone))
}

// value is an SQL literal.
func sensorHistoryRow(t *testing.T, b *backend, eui, recordedAt, column, value string) {
	t.Helper()
	b.historyExec(t, fmt.Sprintf("INSERT INTO device_data(deveui,recorded_at,%s) VALUES('%s','%s',%s)",
		column, eui, recordedAt, value))
}

func sensorHistorySourceKey(card, eui string) string {
	return card + "-src-" + analysisChannelsHash(eui, 12)
}

// latest, mean, coverage and samples are SQL literals.
func sensorHistoryRollup(t *testing.T, b *backend, sourceKey, channel, level, start, end, latest, mean, coverage, samples string) {
	t.Helper()
	card, _, _ := strings.Cut(sourceKey, "-src-")
	if sourceKey == "root-zone" {
		card = "soil"
	}
	b.historyExec(t, fmt.Sprintf(`INSERT INTO history_channel_rollups(zone_id,card_type,logical_source_key,channel_id,
		bucket_level,bucket_start,bucket_end,latest_value,mean_value,coverage_pct,sample_count)
		VALUES(1,'%s','%s','%s','%s','%s','%s',%s,%s,%s,%s)`,
		card, sourceKey, channel, level, start, end, latest, mean, coverage, samples))
}

func sensorHistoryBody(t *testing.T, b *backend, eui, field string, hours float64, now string) (string, error) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, now)
	if err != nil {
		t.Fatal(err)
	}
	start, end, ok := sensorHistoryWindow(hours, at)
	if !ok {
		t.Fatal("invalid window")
	}
	points, err := b.sensorHistory(t.Context(), eui, field, hours, start, end, []any{1.0})
	if err != nil {
		return "", err
	}
	body, err := jsvalue.Stringify(points)
	if err != nil {
		t.Fatal(err)
	}
	return string(body), nil
}

// sensorHistoryWant spells pairs of an instant to the minute and a value.
func sensorHistoryWant(pairs ...string) string {
	var points []string
	for i := 0; i < len(pairs); i += 2 {
		points = append(points, `{"t":"`+pairs[i]+`:00.000Z","value":`+pairs[i+1]+`}`)
	}
	return "[" + strings.Join(points, ",") + "]"
}

func sensorHistoryCheck(t *testing.T, b *backend, eui, field string, hours float64, now string, pairs ...string) {
	t.Helper()
	body, err := sensorHistoryBody(t, b, eui, field, hours, now)
	if want := sensorHistoryWant(pairs...); err != nil || body != want {
		t.Errorf("%s %s %vh: %s, %v\nwant %s", eui, field, hours, body, err, want)
	}
}

// "legacy 24h and 48h boundaries stay source isolated" and "legacy aggregate
// reads only the requested device's rows".
func TestSensorHistoryBoundaries(t *testing.T) {
	b := newSensorHistoryBackend(t)
	sensorHistoryRow(t, b, sensorHistoryA, "2026-10-02T12:00:00Z", "swt_1", "48")
	sensorHistoryRow(t, b, sensorHistoryA, "2026-10-03T12:00:00Z", "swt_1", "24")
	sensorHistoryRow(t, b, sensorHistoryA, "2026-10-03T13:00:00Z", "swt_1", "23")
	sensorHistoryRow(t, b, sensorHistoryB, "2026-10-03T13:00:00Z", "swt_1", "99")
	// A newer equal-time row without the field hides nothing else.
	sensorHistoryRow(t, b, sensorHistoryA, "2026-10-04T10:00:00Z", "swt_2", "5")
	check := func() {
		t.Helper()
		now := "2026-10-04T12:00:00Z"
		sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 24, now, "2026-10-03T12:00", "24", "2026-10-03T13:00", "23")
		sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 48, now,
			"2026-10-02T12:00", "48", "2026-10-03T12:00", "24", "2026-10-03T13:00", "23")
	}
	check()
	// A busy neighbour takes nothing from the requested device's row limit.
	b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 30000)
		INSERT INTO device_data(deveui,recorded_at,swt_1)
		SELECT 'A840410000000003', strftime('%Y-%m-%dT%H:%M:%fZ', '2026-10-02 13:00:00', '+' || (i * 5) || ' seconds'), 70 FROM n`)
	check()

	// A newer missing value hides the older one at the same instant.
	sensorHistoryRow(t, b, sensorHistoryA, "2026-10-03 13:00:00", "swt_1", "NULL")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 24, "2026-10-04T12:00:00Z", "2026-10-03T12:00", "24")
}

// "legacySensorHistory returns raw 24h points and aggregated long-range points".
func TestSensorHistoryHelperVectors(t *testing.T) {
	b := newSensorHistoryBackend(t)
	now := "2026-06-02T12:00:00Z"
	b.historyExec(t, `INSERT INTO device_data(deveui,recorded_at,swt_1,flow_liters_today)
		VALUES('A840410000000002','2026-06-02T09:00:00.000Z',42,8.5)`)
	// A pooled card row is not this device's measurement.
	sensorHistoryRollup(t, b, "root-zone", "swt_1", "daily",
		"2026-06-01T00:00:00.000Z", "2026-06-02T00:00:00.000Z", "33", "28", "87.5", "12")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 24, now, "2026-06-02T09:00", "42")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, now, "2026-06-02T00:00", "42")
	// No card charts this field, so it stays raw.
	sensorHistoryCheck(t, b, sensorHistoryA, "flow_liters_today", 720, now, "2026-06-02T09:00", "8.5")
}

// 7, 30 and 90 days and weekly, with the buckets no rollup holds.
func TestSensorHistoryRanges(t *testing.T) {
	b := newSensorHistoryBackend(t)
	for _, row := range [][2]string{
		{"2026-03-20T10:00:00Z", "11"},
		{"2026-05-20T10:00:00Z", "22"}, {"2026-05-20T11:00:00Z", "23"},
		{"2026-06-05T10:10:00Z", "31"}, {"2026-06-05T10:50:00Z", "32"},
		{"2026-06-10T01:05:00Z", "41.23456"},
	} {
		sensorHistoryRow(t, b, sensorHistoryA, row[0], "swt_1", row[1])
	}
	now := sensorHistoryNow
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 168, now,
		"2026-06-05T10:00", "32", "2026-06-10T01:00", "41.23456")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, now,
		"2026-05-20T00:00", "23", "2026-06-05T00:00", "32", "2026-06-10T00:00", "41.23456")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 2160, now,
		"2026-03-20T00:00", "11", "2026-05-20T00:00", "23", "2026-06-05T00:00", "32", "2026-06-10T00:00", "41.23456")
	// Weeks count from the start, and today's live week from local midnight.
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 121*24, now,
		"2026-03-16T12:00", "11", "2026-05-18T12:00", "23", "2026-06-01T12:00", "32", "2026-06-10T00:00", "41.23456")
}

// A retained rollup answers its bucket in place of the raw rows, at its own
// start; raw rows fill the buckets between.
func TestSensorHistoryRetainedRollups(t *testing.T) {
	b := newSensorHistoryBackend(t)
	for _, row := range [][2]string{
		{"2026-05-20T10:00:00Z", "22"}, {"2026-06-01T10:00:00Z", "27"}, {"2026-06-05T10:00:00Z", "32"},
		{"2026-06-10T01:05:00Z", "41"},
	} {
		sensorHistoryRow(t, b, sensorHistoryA, row[0], "swt_1", row[1])
	}
	const own = "soil-src-b159117a9c08" // SHA-256 prefix of sensorHistoryA
	day := func(key, channel, level, start, latest, mean, coverage, samples string) {
		t.Helper()
		sensorHistoryRollup(t, b, key, channel, level, start, "2026-07-01T00:00:00.000Z", latest, mean, coverage, samples)
	}
	day(own, "swt_1", "daily", "2026-05-20T00:00:00.000Z", "99", "1", "50", "3")
	day(own, "swt_1", "daily", "2026-05-25T00:00:00.000Z", "NULL", "6", "50", "3")
	// The better covered row of the same day wins.
	day(own, "swt_1", "daily", "2026-05-25T06:00:00.000Z", "NULL", "7", "80", "3")
	// A rollup without samples still holds its bucket.
	day(own, "swt_1", "daily", "2026-06-05T00:00:00.000Z", "NULL", "NULL", "NULL", "0")
	// Another device, the pooled card, another level and another channel.
	day(sensorHistorySourceKey("soil", sensorHistoryB), "swt_1", "daily", "2026-05-21T00:00:00.000Z", "88", "88", "90", "3")
	day("root-zone", "swt_1", "daily", "2026-05-22T00:00:00.000Z", "77", "77", "90", "3")
	day(own, "swt_1", "hourly", "2026-05-23T00:00:00.000Z", "66", "66", "90", "3")
	day(own, "swt_2", "daily", "2026-05-24T00:00:00.000Z", "55", "55", "90", "3")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, sensorHistoryNow,
		"2026-05-20T00:00", "99", "2026-05-25T06:00", "7", "2026-06-01T00:00", "27", "2026-06-10T00:00", "41")
}

// The aliases read their canonical channel, raw and bucketed; SWT3 does not fall back.
func TestSensorHistoryAliases(t *testing.T) {
	b := newSensorHistoryBackend(t)
	for _, row := range [][4]string{
		{"2026-06-08T10:00:00Z", "NULL", "15", "NULL"}, {"2026-06-10T10:00:00Z", "16", "99", "3"},
	} {
		b.historyExec(t, fmt.Sprintf(`INSERT INTO device_data(deveui,recorded_at,swt_1,swt_wm1,swt_2,swt_wm2,swt_3)
			VALUES('%s','%s',%s,%s,%s,%s,%s)`, sensorHistoryA, row[0], row[1], row[2], row[1], row[2], row[3]))
	}
	for _, field := range []string{"swt_1", "swt_wm1", "swt_2", "swt_wm2"} {
		sensorHistoryCheck(t, b, sensorHistoryA, field, 24, sensorHistoryNow, "2026-06-10T10:00", "16")
		sensorHistoryCheck(t, b, sensorHistoryA, field, 168, sensorHistoryNow,
			"2026-06-08T10:00", "15", "2026-06-10T10:00", "16")
	}
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_3", 168, sensorHistoryNow, "2026-06-10T10:00", "3")
}

// Each range picks its bucket size, and every bucket is its start and latest value.
func TestSensorHistoryWindows(t *testing.T) {
	b := newSensorHistoryBackend(t)
	for _, row := range [][2]string{
		{"2026-06-08T13:05:00Z", "1.00049"}, {"2026-06-09T02:05:00Z", "2"},
		{"2026-06-09T02:35:00Z", "3"}, {"2026-06-09T05:05:00Z", "4.0006"},
	} {
		sensorHistoryRow(t, b, sensorHistoryA, row[0], "ambient_temperature", row[1])
	}
	quarters := []string{"2026-06-08T13:00", "1", "2026-06-09T02:00", "2", "2026-06-09T02:30", "3", "2026-06-09T05:00", "4.001"}
	hours := []string{"2026-06-08T13:00", "1", "2026-06-09T02:00", "3", "2026-06-09T05:00", "4.001"}
	days := []string{"2026-06-08T00:00", "1", "2026-06-09T00:00", "4.001"}
	for _, test := range []struct {
		hours float64
		want  []string
	}{
		{24, nil}, {48, quarters}, {49, hours}, {192, hours}, {193, days}, {2880, days},
		{2881, []string{"2026-06-02T11:00", "4.001"}},
	} {
		sensorHistoryCheck(t, b, sensorHistoryA, "ambient_temperature", test.hours, sensorHistoryNow, test.want...)
	}
	// The end is excluded and the start included.
	sensorHistoryCheck(t, b, sensorHistoryA, "ambient_temperature", 48, "2026-06-09T05:05:00Z",
		"2026-06-08T13:05", "1", "2026-06-09T02:05", "2", "2026-06-09T02:35", "3")
	sensorHistoryCheck(t, b, sensorHistoryA, "ambient_temperature", 48, "2026-06-10T13:05:00Z",
		"2026-06-08T13:05", "1", "2026-06-09T02:05", "2", "2026-06-09T02:35", "3", "2026-06-09T05:05", "4.001")
}

// Daily buckets run from local midnight to local midnight across a clock change.
func TestSensorHistoryDST(t *testing.T) {
	b := newSensorHistoryBackend(t)
	b.historyExec(t, "UPDATE irrigation_zones SET timezone = 'Europe/Zurich' WHERE id = 1")
	for _, row := range [][2]string{
		{"2026-03-28T22:30:00Z", "1"}, {"2026-03-28T23:30:00Z", "2"},
		{"2026-03-29T21:30:00Z", "3"}, {"2026-03-29T22:30:00Z", "4"},
		{"2026-04-09T22:30:00Z", "5"},
	} {
		sensorHistoryRow(t, b, sensorHistoryA, row[0], "swt_1", row[1])
	}
	now := "2026-04-10T12:00:00Z"
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, now,
		"2026-03-27T23:00", "1", "2026-03-28T23:00", "3", "2026-03-29T22:00", "4", "2026-04-09T22:00", "5")
	sensorHistoryRollup(t, b, sensorHistorySourceKey("soil", sensorHistoryA), "swt_1", "daily",
		"2026-03-28T23:00:00.000Z", "2026-03-29T22:00:00.000Z", "30", "30", "90", "2")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, now,
		"2026-03-27T23:00", "1", "2026-03-28T23:00", "30", "2026-03-29T22:00", "4", "2026-04-09T22:00", "5")

	// Zurich's 25-hour day ends at 23:00 UTC. Both readings before that
	// boundary belong to the same daily bucket.
	for _, row := range [][2]string{
		{"2026-10-24T22:15:00Z", "6"}, {"2026-10-25T22:45:00Z", "7"},
		{"2026-10-25T23:00:00Z", "8"},
	} {
		sensorHistoryRow(t, b, sensorHistoryA, row[0], "swt_1", row[1])
	}
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, "2026-11-01T12:00:00Z",
		"2026-10-24T22:00", "7", "2026-10-25T23:00", "8")
}

// A card's source is bucketed; every other device and field lists its uplinks.
func TestSensorHistorySources(t *testing.T) {
	const eui = "A840410000000004"
	for _, test := range []struct {
		name, typeID, zone, setup, field string
		bucketed                         bool
	}{
		{"kiwi soil", "KIWI_SENSOR", "1", "", "swt_1", true},
		{"clover air", "TEKTELIC_CLOVER", "1", "", "ambient_temperature", true},
		{"station wind", "SENSECAP_S2120", "1", "", "barometric_pressure_hpa", true},
		{"direction has no card", "SENSECAP_S2120", "1", "", "wind_direction_deg", false},
		{"battery has no card", "KIWI_SENSOR", "1", "", "bat_v", false},
		{"interval rain", "AQUASCOPE_LORAIN", "1", "", "rain_tips_delta", false},
		{"interval flow", "DRAGINO_LSN50", "1", "flow_meter_enabled=1", "flow_liters_delta", false},
		{"lsn50 soil", "DRAGINO_LSN50", "1", "", "swt_1", true},
		{"lsn50 soil with temperature", "DRAGINO_LSN50", "1", "temp_enabled=1", "swt_1", false},
		{"lsn50 air", "DRAGINO_LSN50", "1", "temp_enabled=1", "ext_temperature_c", true},
		{"watermark soil", "DRAGINO_LSN50", "1", "temp_enabled=1,watermark", "swt_1", true},
		{"watermark temperature", "DRAGINO_LSN50", "1", "temp_enabled=1,watermark", "ext_temperature_c", false},
		{"lsn50 swt3", "DRAGINO_LSN50", "1", "", "swt_3", false},
		{"chameleon swt3", "DRAGINO_LSN50", "1", "chameleon_enabled=1", "swt_3", true},
		{"dendrometer", "DRAGINO_LSN50", "1", "dendro_enabled=1", "dendro_position_mm", true},
		{"no dendrometer", "DRAGINO_LSN50", "1", "", "dendro_position_mm", false},
		{"unassigned", "KIWI_SENSOR", "NULL", "", "swt_1", false},
		{"deleted device", "KIWI_SENSOR", "1", "deleted_at='2026-06-01'", "swt_1", false},
		{"deleted zone", "KIWI_SENSOR", "1", "zone", "swt_1", false},
		{"zone without uuid", "KIWI_SENSOR", "1", "uuid", "swt_1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newSensorHistoryBackend(t)
			sensorHistoryDevice(t, b, eui, test.typeID, test.zone)
			for _, setup := range strings.Split(test.setup, ",") {
				switch setup {
				case "":
				case "watermark":
					b.historyExec(t, `INSERT INTO watermark_readings(deveui,recorded_at,payload_hex,frame_status,conversion_version)
						VALUES('A840410000000004','2026-06-02T00:00:00Z','00','accepted','fixture')`)
				case "zone":
					b.historyExec(t, "UPDATE irrigation_zones SET deleted_at = '2026-06-01' WHERE id = 1")
				case "uuid":
					b.historyExec(t, "UPDATE irrigation_zones SET zone_uuid = '' WHERE id = 1")
				default:
					b.historyExec(t, "UPDATE devices SET "+setup+" WHERE deveui = '"+eui+"'")
				}
			}
			sensorHistoryRow(t, b, eui, "2026-06-09T10:00:00Z", test.field, "1")
			sensorHistoryRow(t, b, eui, "2026-06-09T11:00:00Z", test.field, "2")
			if test.bucketed {
				sensorHistoryCheck(t, b, eui, test.field, 720, sensorHistoryNow, "2026-06-09T00:00", "2")
			} else {
				sensorHistoryCheck(t, b, eui, test.field, 720, sensorHistoryNow,
					"2026-06-09T10:00", "1", "2026-06-09T11:00", "2")
			}
		})
	}
}

// Another account's device has no card for the caller and no raw rows either.
func TestSensorHistoryOwner(t *testing.T) {
	b := newSensorHistoryBackend(t)
	b.historyExec(t, "UPDATE devices SET user_id = 2 WHERE deveui = '"+sensorHistoryA+"'")
	sensorHistoryRow(t, b, sensorHistoryA, "2026-06-09T10:00:00Z", "swt_1", "1")
	sensorHistoryCheck(t, b, sensorHistoryA, "swt_1", 720, sensorHistoryNow)
}

// Only permitted device_data fields are read, whatever the range.
func TestSensorHistoryFields(t *testing.T) {
	b := newSensorHistoryBackend(t)
	for _, field := range sensorHistoryFields {
		for _, hours := range []float64{24, 48, 168, 720, 2160, 2904} {
			if _, err := sensorHistoryBody(t, b, sensorHistoryA, field, hours, sensorHistoryNow); err != nil {
				t.Errorf("%s %vh: %v", field, hours, err)
			}
		}
	}
	for _, field := range []string{"temperature", "humidity", "vwc", "vwc_11", "et0_mm", "global_radiation_wm2",
		"deveui", "id", "recorded_at", "SWT_1", "swt_1 ", "swt_1,swt_2", "dd.swt_1"} {
		for _, hours := range []float64{24, 720} {
			if _, err := sensorHistoryBody(t, b, sensorHistoryA, field, hours, sensorHistoryNow); !errors.Is(err, errSensorHistoryField) {
				t.Errorf("%q %vh: %v", field, hours, err)
			}
		}
	}
}

// Recovery and today's rows share the 30000 row limit; so does the 15 minute read.
func TestSensorHistoryLimit(t *testing.T) {
	b := newSensorHistoryBackend(t)
	b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 29998)
		INSERT INTO device_data(deveui,recorded_at,swt_1)
		SELECT 'A840410000000002', strftime('%Y-%m-%dT%H:%M:%fZ', '2026-06-09 00:00:00', '+' || i || ' seconds'), 1 FROM n`)
	read := func(hours float64) error {
		t.Helper()
		_, err := sensorHistoryBody(t, b, sensorHistoryA, "swt_1", hours, sensorHistoryNow)
		return err
	}
	sensorHistoryRow(t, b, sensorHistoryA, "2026-06-10T01:00:00Z", "swt_1", "2")
	for _, hours := range []float64{48, 720} {
		if err := read(hours); err != nil {
			t.Fatalf("30000 rows %vh: %v", hours, err)
		}
	}
	sensorHistoryRow(t, b, sensorHistoryA, "2026-06-10T02:00:00Z", "swt_1", "3")
	for _, hours := range []float64{48, 720} {
		if err := read(hours); !errors.Is(err, errSensorHistoryLimit) {
			t.Fatalf("30001 rows %vh: %v", hours, err)
		}
	}
	// Recovery that spends the whole limit leaves none for today, even empty.
	b.historyExec(t, "DELETE FROM device_data WHERE recorded_at >= '2026-06-10'")
	sensorHistoryRow(t, b, sensorHistoryA, "2026-06-08T01:00:00Z", "swt_1", "4")
	if err := read(720); !errors.Is(err, errSensorHistoryLimit) {
		t.Fatalf("spent limit: %v", err)
	}
}

// The route serves a long range without writing, and refuses past the limit.
func TestSensorHistoryRoute(t *testing.T) {
	for _, scoped := range []string{"0", "1"} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			b := newRainHistoryBackend(t, scoped)
			sensorHistoryDevice(t, b, sensorHistoryA, "KIWI_SENSOR", "1")
			at := time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339Nano)
			sensorHistoryRow(t, b, sensorHistoryA, at, "swt_1", "12.5")
			b.historyExec(t, "PRAGMA query_only = ON")
			changes := func() (total int) {
				t.Helper()
				if err := b.db.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&total); err != nil {
					t.Fatal(err)
				}
				return total
			}
			before := changes()
			farmer := rainHistoryToken(t, 1, "farmer", time.Now())
			for _, hours := range []string{"168", "720", "2160", "8760"} {
				got := rainIntervalValues(t, b, rainIntervalPath(sensorHistoryA, "?field=swt_1&hours="+hours), farmer)
				if !slices.Equal(got, []float64{12.5}) {
					t.Errorf("%sh: %v", hours, got)
				}
			}
			if after := changes(); after != before {
				t.Fatalf("total_changes %d->%d", before, after)
			}

			b.historyExec(t, "PRAGMA query_only = OFF")
			b.historyExec(t, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 30000)
				INSERT INTO device_data(deveui,recorded_at,swt_1)
				SELECT 'A840410000000002', strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 hour'), 1 FROM n`)
			w := historyRequest(b, "GET", rainIntervalPath(sensorHistoryA, "?field=swt_1&hours=720"), farmer)
			historyCheck(t, w, 413, `{"message":"History raw row limit exceeded; select a shorter interval or fewer sources"}`)
		})
	}
}
