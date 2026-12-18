package main

// Synthetic uplinks into a disposable copy of the seed database.

import (
	"context"
	"strings"
	"testing"

	"osi-edge/internal/ingest"
)

const (
	fieldTestCounts = `SELECT (SELECT COUNT(*) FROM field_tester_uplinks) AS u, (SELECT COUNT(*) FROM field_tester_rxinfo) AS r`
	fieldTestRx     = `SELECT deduplication_id, gateway_id, uplink_id_num, ns_time, rssi_dbm, snr_db, channel, crc_status, context_b64
		FROM field_tester_rxinfo ORDER BY id`
	fieldTestGPS = `SELECT latitude, longitude, altitude_m, hdop, sats, accuracy_m, decode_ok, decode_error
		FROM field_tester_uplinks ORDER BY id`
)

func fieldTestBackend(t *testing.T) *backend {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &backend{db: db}
}

func fieldTestDeliver(t *testing.T, b *backend, body string) error {
	t.Helper()
	return (&fieldTestIngest{}).handle(b, context.Background(), ingest.Uplink{Payload: []byte(body)})
}

func fieldTestExpect(t *testing.T, b *backend, query, want string) {
	t.Helper()
	daEqual(t, query, daRows(t, b, query), daJSON(t, want))
}

// fieldTestBody is a minimal storable uplink; extra adds members.
func fieldTestBody(id, extra string) string {
	body := `{"deduplicationId":"` + id + `","time":"2026-09-22T15:36:28.199Z","data":"INlJhJz1BdwMCA==","deviceInfo":{"devEui":"a840410000000001"}`
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

func TestFieldTestIngestStoresUplinkAndReceivers(t *testing.T) {
	b := fieldTestBackend(t)
	err := fieldTestDeliver(t, b, `{"deduplicationId":"ft-1","time":"2026-09-22T15:36:28.199Z",
		"deviceInfo":{"devEui":"a840410000000001","tenantId":"ten","applicationId":"app","applicationName":"Field",
			"deviceProfileId":"prof","deviceProfileName":"Tester","deviceName":"Walker"},
		"devAddr":"01abcdef","adr":true,"dr":5,"fCnt":4,"fPort":1,"data":"INlJhJz1BdwMCA==",
		"txInfo":{"regionConfigId":"eu868","frequency":868100000,"modulation":{"lora":{"bandwidth":125000,"spreadingFactor":12,"codeRate":"CR_4_5"}}},
		"rxInfo":[{"gatewayId":"0016c001f1000002","uplinkId":11,"nsTime":"2026-09-22T15:36:28.300Z","rssi":-93,"snr":7.75,"channel":2,"crcStatus":"CRC_OK","context":"AAAA"},
			null,{"rssi":-1},
			{"gatewayId":"0016c001f1000003","uplinkId":"12","rssi":"-90"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	fieldTestExpect(t, b, `SELECT deduplication_id, ts, tenant_id, application_id, application_name, device_profile_id, device_profile_name,
		device_name, dev_eui, dev_addr, adr, dr, f_cnt, f_port, confirmed, region, frequency_hz, bandwidth_hz, spreading_factor, code_rate,
		payload_b64, payload_hex FROM field_tester_uplinks`,
		`[{"deduplication_id":"ft-1","ts":"2026-09-22T15:36:28.199Z","tenant_id":"ten","application_id":"app","application_name":"Field",
		"device_profile_id":"prof","device_profile_name":"Tester","device_name":"Walker","dev_eui":"a840410000000001","dev_addr":"01abcdef",
		"adr":1,"dr":5,"f_cnt":4,"f_port":1,"confirmed":0,"region":"eu868","frequency_hz":868100000,"bandwidth_hz":125000,
		"spreading_factor":12,"code_rate":"CR_4_5","payload_b64":"INlJhJz1BdwMCA==","payload_hex":"20d949849cf505dc0c08"}]`)
	fieldTestExpect(t, b, fieldTestGPS, `[{"latitude":46.4999993,"longitude":6.4999982,"altitude_m":500,"hdop":1.2,"sats":8,
		"accuracy_m":1.1,"decode_ok":1,"decode_error":null}]`)
	fieldTestExpect(t, b, fieldTestRx, `[
		{"deduplication_id":"ft-1","gateway_id":"0016c001f1000002","uplink_id_num":11,"ns_time":"2026-09-22T15:36:28.300Z","rssi_dbm":-93,
			"snr_db":7.75,"channel":2,"crc_status":"CRC_OK","context_b64":"AAAA"},
		{"deduplication_id":"ft-1","gateway_id":"0016c001f1000003","uplink_id_num":null,"ns_time":null,"rssi_dbm":null,
			"snr_db":null,"channel":null,"crc_status":null,"context_b64":null}]`)
}

// The flows filter on the required columns only, never on the device, and
// apply no GPS quality gate.
func TestFieldTestIngestDecodeAcrossSensors(t *testing.T) {
	none := `"latitude":null,"longitude":null,"altitude_m":null,"hdop":null,"sats":null,"accuracy_m":null`
	for _, c := range []struct{ name, port, data, want string }{
		{"another port", "2", "INlJhJz1BdwMCA==", `[{` + none + `,"decode_ok":null,"decode_error":null}]`},
		{"no port", "null", "INlJhJz1BdwMCA==", `[{` + none + `,"decode_ok":null,"decode_error":null}]`},
		{"short payload", "1", "AQID", `[{` + none + `,"decode_ok":0,"decode_error":"Payload too short (3 bytes)"}]`},
		{"undecodable text", "1", "!!!!", `[{` + none + `,"decode_ok":0,"decode_error":"Payload too short (0 bytes)"}]`},
		{"all zero frame", "1", "AAAAAAAAAAAAAA==", `[{"latitude":0.0000053,"longitude":0.0000107,"altitude_m":-1000,"hdop":0,"sats":0,
			"accuracy_m":0.5,"decode_ok":1,"decode_error":null}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := fieldTestBackend(t)
			body := `{"deduplicationId":"ft","time":"2026-09-22T15:36:28Z","fPort":` + c.port + `,"data":"` + c.data +
				`","deviceInfo":{"devEui":"A840410000000002","deviceProfileName":"KIWI"}}`
			if err := fieldTestDeliver(t, b, body); err != nil {
				t.Fatal(err)
			}
			fieldTestExpect(t, b, fieldTestGPS, c.want)
		})
	}
}

func TestFieldTestIngestFiltering(t *testing.T) {
	full := fieldTestBody("ft", "")
	for _, c := range []struct {
		name, body string
		stored     string
	}{
		{"no event id", strings.Replace(full, `"deduplicationId":"ft",`, ``, 1), "0"},
		{"empty event id", strings.Replace(full, `"ft"`, `""`, 1), "0"},
		{"no time", strings.Replace(full, `"time":"2026-09-22T15:36:28.199Z",`, ``, 1), "0"},
		{"no device", strings.Replace(full, `"devEui":"a840410000000001"`, ``, 1), "0"},
		{"no payload", strings.Replace(full, `"data":"INlJhJz1BdwMCA==",`, ``, 1), "0"},
		{"empty payload", strings.Replace(full, `INlJhJz1BdwMCA==`, ``, 1), "0"},
		{"payload not text", strings.Replace(full, `"INlJhJz1BdwMCA=="`, `7`, 1), "0"},
		{"not an object", `[1]`, "0"},
		{"null", `null`, "0"},
		{"alternate id key", strings.Replace(full, `"deduplicationId"`, `"deduplication_id"`, 1), "1"},
		{"top-level device", strings.Replace(full, `"deviceInfo":{"devEui":"a840410000000001"}`, `"devEui":"a840410000000001"`, 1), "1"},
		{"encoded as a string", `"` + strings.ReplaceAll(full, `"`, `\"`) + `"`, "1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := fieldTestBackend(t)
			if err := fieldTestDeliver(t, b, c.body); err != nil {
				t.Fatal(err)
			}
			fieldTestExpect(t, b, fieldTestCounts, `[{"u":`+c.stored+`,"r":0}]`)
		})
	}
	t.Run("invalid JSON", func(t *testing.T) {
		b := fieldTestBackend(t)
		if err := fieldTestDeliver(t, b, `{`); err == nil {
			t.Fatal("no error")
		}
		fieldTestExpect(t, b, fieldTestCounts, `[{"u":0,"r":0}]`)
	})
}

func TestFieldTestIngestReplayAndLateReceivers(t *testing.T) {
	b := fieldTestBackend(t)
	first := `"fCnt":1,"rxInfo":[{"gatewayId":"g1","uplinkId":1},{"gatewayId":"g2"}]`
	late := `"fCnt":9,"rxInfo":[{"gatewayId":"g1","uplinkId":1},{"gatewayId":"g3","uplinkId":3}]`
	for _, extra := range []string{first, first, late} {
		if err := fieldTestDeliver(t, b, fieldTestBody("ft-replay", extra)); err != nil {
			t.Fatal(err)
		}
	}
	// The first uplink row stands. A receiver without an uplink id is not
	// covered by the unique index (NULL), so a replay repeats it.
	fieldTestExpect(t, b, `SELECT f_cnt FROM field_tester_uplinks`, `[{"f_cnt":1}]`)
	fieldTestExpect(t, b, `SELECT gateway_id AS g, COUNT(*) AS n FROM field_tester_rxinfo GROUP BY gateway_id ORDER BY gateway_id`,
		`[{"g":"g1","n":1},{"g":"g2","n":2},{"g":"g3","n":1}]`)
}

func TestFieldTestIngestRollsBack(t *testing.T) {
	b := fieldTestBackend(t)
	daStatements(t, b, `CREATE TRIGGER fieldtest_fault BEFORE INSERT ON field_tester_rxinfo WHEN NEW.gateway_id='g2'
		BEGIN SELECT RAISE(ABORT,'synthetic fault'); END`)
	body := fieldTestBody("ft-fault", `"rxInfo":[{"gatewayId":"g1","uplinkId":1},{"gatewayId":"g2","uplinkId":2}]`)
	if err := fieldTestDeliver(t, b, body); err == nil || !strings.Contains(err.Error(), "synthetic fault") {
		t.Fatalf("error %v", err)
	}
	fieldTestExpect(t, b, fieldTestCounts, `[{"u":0,"r":0}]`)
	daStatements(t, b, `DROP TRIGGER fieldtest_fault`)
	if err := fieldTestDeliver(t, b, body); err != nil {
		t.Fatal(err)
	}
	fieldTestExpect(t, b, fieldTestCounts, `[{"u":1,"r":2}]`)
}
