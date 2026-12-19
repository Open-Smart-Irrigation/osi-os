package main

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/jsvalue"
)

// Expected values come from the flow nodes at de8abaa0 (Auth + Parse,
// Authorize + Fanout, Format and Build LSN50 mode downlink); the frames were
// computed by hand from the node's byte layout.

const (
	sensorLSN50   = "A840410000000011"
	sensorKiwi    = "A840410000000012"
	sensorClover  = "A840410000000013"
	sensorForeign = "A840410000000014"
	sensorDeleted = "A840410000000016"
	sensorApp     = "synthetic-sensors-app"
)

// sensorNewRig is an unlinked gateway with an owner, a neighbour and a
// viewer, one zone of the owner's, and the owner's LSN50, Kiwi and Clover,
// the neighbour's LSN50 in the owner's zone and a deleted LSN50. The local
// broker is a loopback stand-in.
func sensorNewRig(t *testing.T) (*sdi12Rig, net.Conn) {
	t.Helper()
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)
	t.Setenv("LSN50_COMMAND_FPORT", "")
	r := &sdi12Rig{t: t, path: copySeed(t, t.TempDir())}
	r.restart()
	t.Cleanup(func() { r.b.db.Close() })
	r.exec(`INSERT INTO users(id,username,password_hash,created_at,role,user_uuid) VALUES
		(1,'owner','synthetic-unused','2026-01-01','admin','u-owner'),
		(2,'neighbour','synthetic-unused','2026-01-01','admin','u-neighbour'),
		(3,'viewer','synthetic-unused','2026-01-01','viewer','u-viewer')`)
	r.exec(`INSERT INTO irrigation_zones(id,user_id,name,zone_uuid,gateway_device_eui,timezone,sync_version,updated_at)
		VALUES (1,1,'Zone','z-owner','0016C001F1000001','UTC',1,'2026-01-01')`)
	r.exec(`INSERT INTO user_zone_assignments(assignment_uuid,user_uuid,zone_uuid,created_at) VALUES ('a-viewer','u-viewer','z-owner','2026-01-01')`)
	r.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at,deleted_at) VALUES
		(?,'LSN50','DRAGINO_LSN50',1,1,'2026-01-01','2026-01-01',NULL),
		(?,'Kiwi','KIWI_SENSOR',1,1,'2026-01-01','2026-01-01',NULL),
		(?,'Clover','TEKTELIC_CLOVER',1,1,'2026-01-01','2026-01-01',NULL),
		(?,'Neighbour','DRAGINO_LSN50',2,1,'2026-01-01','2026-01-01',NULL),
		(?,'Deleted','DRAGINO_LSN50',1,1,'2026-01-01','2026-01-01','2026-02-01')`,
		sensorLSN50, sensorKiwi, sensorClover, sensorForeign, sensorDeleted)
	service, conn := sdi12LocalBroker(t)
	r.b.ingest = service
	return r, conn
}

// sensorEffects is every row a sensor route may change.
func (r *sdi12Rig) sensorEffects() string {
	r.t.Helper()
	return r.text(`SELECT group_concat(deveui||'|'||COALESCE(device_mode,'-')||'|'||updated_at||'|'||COALESCE(sync_version,'-'),';') FROM devices`) +
		"\noutbox " + r.text("SELECT COUNT(*) FROM sync_outbox")
}

func sensorExpectDownlink(t *testing.T, conn net.Conn, eui string, fPort, data string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	packet, err := packets.ReadPacket(conn)
	publish, ok := packet.(*packets.PublishPacket)
	topic := "application/" + sensorApp + "/device/" + eui + "/command/down"
	want := `{"devEui":"` + eui + `","confirmed":false,"fPort":` + fPort + `,"data":"` + data + `"}`
	if err != nil || !ok || publish.TopicName != topic || string(publish.Payload) != want || publish.Qos != 0 || publish.Retain || publish.Dup {
		t.Fatalf("downlink %v (%v), want QoS 0 non-retained %s %s", packet, err, topic, want)
	}
}

func sensorPath(eui, suffix string) string { return "/api/devices/" + eui + suffix }

// Legacy mode: each route's accepted request, answer and downlink, and its
// refusals with neither a row change nor a downlink.
func TestSensorDownlinkRoutes(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	r, conn := sensorNewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	pending := `{"status":"PENDING","confirmation":"downlink_queued",`
	for _, tc := range []struct {
		name, method, path, body, response string
		eui, fPort, data                   string
	}{
		{"mode", "PUT", sensorPath(sensorLSN50, "/lsn50/mode"), `{"mode":" mod3 "}`,
			`{"status":"PENDING","confirmation":"waiting_for_next_uplink","mode":"MOD3","mode_code":3,"payload_hex":"0A03","f_port":2}`, sensorLSN50, "2", "CgM="},
		// String([' mod9 ']) is ' mod9 '; a lower-case path EUI is upper-cased.
		{"mode array", "PUT", sensorPath(strings.ToLower(sensorLSN50), "/lsn50/mode"), `{"mode":[" mod9 "]}`,
			`{"status":"PENDING","confirmation":"waiting_for_next_uplink","mode":"MOD9","mode_code":9,"payload_hex":"0A09","f_port":2}`, sensorLSN50, "2", "Cgk="},
		{"interval", "PUT", sensorPath(sensorLSN50, "/lsn50/interval"), `{"minutes":"60"}`,
			pending + `"minutes":60,"seconds":3600,"payload_hex":"01000E10","f_port":2}`, sensorLSN50, "2", "AQAOEA=="},
		{"interval max", "PUT", sensorPath(sensorLSN50, "/lsn50/interval"), `{"minutes":279620}`,
			pending + `"minutes":279620,"seconds":16777200,"payload_hex":"01FFFFF0","f_port":2}`, sensorLSN50, "2", "Af//8A=="},
		{"interrupt", "PUT", sensorPath(sensorLSN50, "/lsn50/interrupt-mode"), `{"mode":3}`,
			pending + `"interrupt_mode":3,"payload_hex":"06000003","f_port":2}`, sensorLSN50, "2", "BgAAAw=="},
		// Number(null) is 0, a valid interrupt mode.
		{"interrupt null", "PUT", sensorPath(sensorLSN50, "/lsn50/interrupt-mode"), `{"mode":null}`,
			pending + `"interrupt_mode":0,"payload_hex":"06000000","f_port":2}`, sensorLSN50, "2", "BgAAAA=="},
		{"warmup", "PUT", sensorPath(sensorLSN50, "/lsn50/5v-warmup"), `{"milliseconds":65535}`,
			pending + `"milliseconds":65535,"payload_hex":"07FFFF","f_port":2}`, sensorLSN50, "2", "B///"},
		{"warmup zero", "PUT", sensorPath(sensorLSN50, "/lsn50/5v-warmup"), `{"milliseconds":"-0"}`,
			pending + `"milliseconds":0,"payload_hex":"070000","f_port":2}`, sensorLSN50, "2", "BwAA"},
		{"kiwi interval", "PUT", sensorPath(sensorKiwi, "/kiwi/interval"), `{"minutes":1440}`,
			pending + `"minutes":1440,"seconds":86400,"payload_hex":"A000015180","f_port":100}`, sensorKiwi, "100", "oAABUYA="},
		{"clover interval", "PUT", sensorPath(sensorClover, "/kiwi/interval"), `{"minutes":[15]}`,
			pending + `"minutes":15,"seconds":900,"payload_hex":"A000000384","f_port":100}`, sensorClover, "100", "oAAAA4Q="},
		{"kiwi enable", "POST", sensorPath(sensorKiwi, "/kiwi/temperature-humidity/enable"), `{"minutes":"0x3C"}`,
			pending + `"minutes":60,"seconds":3600,"payload_hex":"A000000E10A20001A30001","f_port":100}`, sensorKiwi, "100", "oAAADhCiAAGjAAE="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.expectCall(tc.method, tc.path, owner, tc.body, 202, tc.response)
			sensorExpectDownlink(t, conn, tc.eui, tc.fPort, tc.data)
			sdi12ExpectQuiet(t, conn)
		})
	}
	r.expect("SELECT group_concat(deveui||'='||COALESCE(device_mode,'-'),',') FROM devices",
		sensorLSN50+"=9,"+sensorKiwi+"=1,"+sensorClover+"=1,"+sensorForeign+"=1,"+sensorDeleted+"=1") // the column default is 1

	unauthorized := `{"error":"Unauthorized","message":"Unauthorized"}`
	for _, tc := range []struct {
		name, method, path, bearer, body string
		status                           int
		response                         string
	}{
		{"no bearer", "PUT", sensorPath(sensorLSN50, "/lsn50/mode"), "", `{"mode":"MOD2"}`, 401, unauthorized},
		{"bad token", "PUT", sensorPath(sensorLSN50, "/lsn50/interval"), "Bearer x.y", `{"minutes":5}`, 401, `{"error":"Unauthorized","message":"Invalid token"}`},
		{"kiwi no bearer", "POST", sensorPath(sensorKiwi, "/kiwi/temperature-humidity/enable"), "", `{"minutes":5}`, 401, unauthorized},
		{"other owner", "PUT", sensorPath(sensorForeign, "/lsn50/mode"), owner, `{"mode":"MOD2"}`, 404, `{"message":"LSN50 device not found"}`},
		{"deleted", "PUT", sensorPath(sensorDeleted, "/lsn50/interrupt-mode"), owner, `{"mode":1}`, 404, `{"message":"LSN50 device not found"}`},
		{"unknown kiwi", "PUT", sensorPath("A8404100000000FF", "/kiwi/interval"), owner, `{"minutes":5}`, 404, `{"message":"Kiwi device not found"}`},
		{"mode invalid", "PUT", sensorPath(sensorLSN50, "/lsn50/mode"), owner, `{"mode":"MOD0"}`, 400, `{"message":"Mode must be one of MOD1..MOD9"}`},
		{"interval invalid", "PUT", sensorPath(sensorLSN50, "/lsn50/interval"), owner, `{"minutes":279621}`, 400, `{"message":"Minutes must be a whole number between 1 and 279620"}`},
		{"interrupt invalid", "PUT", sensorPath(sensorLSN50, "/lsn50/interrupt-mode"), owner, `{"mode":4}`, 400, `{"message":"Interrupt mode must be between 0 and 3"}`},
		{"interrupt missing", "PUT", sensorPath(sensorLSN50, "/lsn50/interrupt-mode"), owner, `{}`, 400, `{"message":"Interrupt mode must be between 0 and 3"}`},
		{"warmup invalid", "PUT", sensorPath(sensorLSN50, "/lsn50/5v-warmup"), owner, `{"milliseconds":1.5}`, 400, `{"message":"Warm-up milliseconds must be between 0 and 65535"}`},
		{"kiwi invalid", "PUT", sensorPath(sensorKiwi, "/kiwi/interval"), owner, `{"minutes":1441}`, 400, `{"message":"Minutes must be a whole number between 1 and 1440"}`},
		{"enable invalid", "POST", sensorPath(sensorKiwi, "/kiwi/temperature-humidity/enable"), owner, ``, 400, `{"message":"Minutes must be a whole number between 1 and 1440"}`},
		{"mode on kiwi", "PUT", sensorPath(sensorKiwi, "/lsn50/mode"), owner, `{"mode":"MOD2"}`, 409, `{"message":"Device is not a Dragino LSN50"}`},
		{"warmup on clover", "PUT", sensorPath(sensorClover, "/lsn50/5v-warmup"), owner, `{"milliseconds":5}`, 409, `{"message":"Device is not a Dragino LSN50"}`},
		{"kiwi on lsn50", "PUT", sensorPath(sensorLSN50, "/kiwi/interval"), owner, `{"minutes":5}`, 409, `{"message":"Device is not a Tektelic Kiwi"}`},
		// Number() of an object whose toString is not callable throws; the
		// TypeError reaches device-api-catch.
		{"coercion", "PUT", sensorPath(sensorLSN50, "/lsn50/interval"), owner, `{"minutes":{"toString":0}}`, 500,
			`{"error":"device-api failed","message":"TypeError: ` + jsvalue.PrimitiveConversionError + `"}`},
		{"mode coercion", "PUT", sensorPath(sensorLSN50, "/lsn50/mode"), owner, `{"mode":{"toString":0}}`, 500,
			`{"error":"device-api failed","message":"TypeError: ` + jsvalue.PrimitiveConversionError + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := r.sensorEffects()
			r.expectCall(tc.method, tc.path, tc.bearer, tc.body, tc.status, tc.response)
			if after := r.sensorEffects(); after != before {
				t.Errorf("refusal changed rows:\n%s\n%s", before, after)
			}
			sdi12ExpectQuiet(t, conn)
		})
	}
}

// Both modes: the lookup filters by the token's user even when the scoped
// guard admits the caller, so the owner of the zone cannot set another
// owner's sensor, and a viewer is refused before any lookup in scoped mode.
func TestSensorDownlinkScope(t *testing.T) {
	for _, mode := range []string{"0", "1"} {
		t.Run("scoped="+mode, func(t *testing.T) {
			t.Setenv("OSI_SCOPED_ACCESS", mode)
			r, conn := sensorNewRig(t)
			owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
			neighbour := sdi12ProfileTestBearer(t, 2, "neighbour", 0)
			viewer := sdi12ProfileTestBearer(t, 3, "viewer", 0)
			body := `{"mode":"MOD2"}`
			lsn := sensorPath(sensorLSN50, "/lsn50/mode")
			foreign := sensorPath(sensorForeign, "/lsn50/mode")
			notFound := `{"message":"LSN50 device not found"}`
			guardNotFound, viewerWant, viewerStatus, neighbourStatus, neighbourWant := notFound, notFound, 404, 202, ""
			if mode == "1" {
				guardNotFound, viewerWant, viewerStatus = `{"message":"Device not found"}`, `{"message":"Forbidden"}`, 403
				neighbourStatus, neighbourWant = 404, guardNotFound
			}
			for _, tc := range []struct {
				name, bearer, path string
				status             int
				response           string
			}{
				{"owner on foreign", owner, foreign, 404, notFound},
				{"neighbour on owner's", neighbour, lsn, 404, guardNotFound},
				{"viewer", viewer, lsn, viewerStatus, viewerWant},
			} {
				before := r.sensorEffects()
				r.expectCall("PUT", tc.path, tc.bearer, body, tc.status, tc.response)
				if after := r.sensorEffects(); after != before {
					t.Errorf("%s changed rows:\n%s\n%s", tc.name, before, after)
				}
				sdi12ExpectQuiet(t, conn)
			}
			// Legacy mode lets the neighbour set the own sensor in the owner's
			// zone; scoped mode refuses it at the guard.
			r.expectCall("PUT", foreign, neighbour, body, neighbourStatus, neighbourWant)
			if neighbourStatus == 202 {
				sensorExpectDownlink(t, conn, sensorForeign, "2", "CgI=")
			}
			sdi12ExpectQuiet(t, conn)
			r.expectCall("PUT", lsn, owner, body, 202, "")
			sensorExpectDownlink(t, conn, sensorLSN50, "2", "CgI=")
			r.expect("SELECT device_mode FROM devices WHERE deveui='"+sensorLSN50+"'", "2")
		})
	}
}

// A failed mode update still sends the downlink and answers device-api-catch;
// no sensors application refuses before any lookup; a stopped local client
// sends nothing and keeps nothing; a linked gateway gets no outbox row for
// device_mode.
func TestSensorDownlinkFaults(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	r, conn := sensorNewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	mode := sensorPath(sensorLSN50, "/lsn50/mode")

	r.exec(`CREATE TRIGGER sensor_fault BEFORE UPDATE OF device_mode ON devices BEGIN SELECT RAISE(ABORT, 'synthetic fault'); END`)
	r.expectCall("PUT", mode, owner, `{"mode":"MOD4"}`, 500,
		`{"error":"device-api failed","message":"Error: SQLITE_CONSTRAINT: synthetic fault"}`)
	sensorExpectDownlink(t, conn, sensorLSN50, "2", "CgQ=")
	sdi12ExpectQuiet(t, conn)
	r.expect("SELECT device_mode FROM devices WHERE deveui='"+sensorLSN50+"'", "1") // the column default
	r.exec(`DROP TRIGGER sensor_fault`)

	r.exec(`INSERT INTO sync_link_state(peer_node, linked, gateway_device_eui, updated_at) VALUES ('cloud', 1, '0016C001F1000001', '2026-01-01')
		ON CONFLICT(peer_node) DO UPDATE SET linked=1`)
	before := r.text("SELECT COUNT(*) FROM sync_outbox")
	r.expectCall("PUT", mode, owner, `{"mode":"MOD5"}`, 202, "")
	sensorExpectDownlink(t, conn, sensorLSN50, "2", "CgU=")
	r.expect("SELECT COUNT(*) FROM sync_outbox", before)
	r.expect("SELECT device_mode FROM devices WHERE deveui='"+sensorLSN50+"'", "5")

	t.Setenv("CHIRPSTACK_APP_SENSORS", " ")
	effects := r.sensorEffects()
	r.expectCall("PUT", sensorPath(sensorKiwi, "/kiwi/interval"), owner, `{"minutes":5}`, 503,
		`{"message":"Missing ChirpStack sensors application configuration"}`)
	r.expectCall("PUT", mode, owner, `{"mode":"MOD6"}`, 503, "")
	if r.sensorEffects() != effects {
		t.Error("the 503 refusal changed rows")
	}
	sdi12ExpectQuiet(t, conn)
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)

	r.b.ingest.Stop()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if packet, err := packets.ReadPacket(conn); err == nil {
		if _, ok := packet.(*packets.DisconnectPacket); !ok {
			t.Fatalf("stop sent %v, want DISCONNECT", packet)
		}
	} else if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	r.expectCall("PUT", mode, owner, `{"mode":"MOD7"}`, 202, "")
	r.expect("SELECT device_mode FROM devices WHERE deveui='"+sensorLSN50+"'", "7")
	if err := conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if packet, err := packets.ReadPacket(conn); !errors.Is(err, io.EOF) && !(errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("a stopped client sent %v (%v)", packet, err)
	}
}

// LSN50_COMMAND_FPORT is read with Number(): the answer's f_port is the port
// or null, the frame carries the port itself (null for NaN). Kiwi uses 100.
func TestSensorDownlinkPort(t *testing.T) {
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	r, conn := sensorNewRig(t)
	owner := sdi12ProfileTestBearer(t, 1, "owner", 0)
	for _, tc := range []struct{ env, answer, wire string }{
		{"0x10", "16", "16"},
		{" 3 ", "3", "3"},
		{"abc", "null", "null"},
		{"0", "null", "0"},
	} {
		t.Setenv("LSN50_COMMAND_FPORT", tc.env)
		r.expectCall("PUT", sensorPath(sensorLSN50, "/lsn50/interrupt-mode"), owner, `{"mode":1}`, 202,
			`{"status":"PENDING","confirmation":"downlink_queued","interrupt_mode":1,"payload_hex":"06000001","f_port":`+tc.answer+`}`)
		sensorExpectDownlink(t, conn, sensorLSN50, tc.wire, "BgAAAQ==")
		r.expectCall("PUT", sensorPath(sensorKiwi, "/kiwi/interval"), owner, `{"minutes":15}`, 202, "")
		sensorExpectDownlink(t, conn, sensorKiwi, "100", "oAAAA4Q=")
	}
}

// buildSensorDownlink is the shared node: the cloud command forms item 8e
// sends through it, each failure text and a thrown conversion.
func TestBuildSensorDownlink(t *testing.T) {
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)
	t.Setenv("LSN50_COMMAND_FPORT", "")
	frame := func(eui, port, data string) string {
		return `{"devEui":"` + eui + `","confirmed":false,"fPort":` + port + `,"data":"` + data + `"}`
	}
	for _, tc := range []struct {
		cmd, payload, failure, extra string
	}{
		{`{"commandType":"set_lsn50_mode","deviceEui":" a840410000000011 ","mode":"mod4"}`,
			frame(sensorLSN50, "2", "CgQ="), "", `{"mode":"MOD4","modeCode":4}`},
		{`{"modeCode":"5","devEui":"a840410000000011"}`, frame(sensorLSN50, "2", "CgU="), "", `{"mode":"MOD5","modeCode":5}`},
		{`{"deviceEui":"A840410000000011","modeCode":1.5}`, frame(sensorLSN50, "2", "CgE="), "", `{"mode":"MOD1.5","modeCode":1.5}`},
		{`{"deviceEui":"A840410000000011","mode":"MOD10"}`, "", "Invalid LSN50 mode", ""},
		{`{"deviceEui":"A840410000000011","mode":"MOD1","fPort":"7"}`, frame(sensorLSN50, "7", "CgE="), "", `{"mode":"MOD1","modeCode":1}`},
		{`{"commandType":"SET_LSN50_INTERVAL","deviceEui":"A840410000000011","minutes":"2"}`,
			frame(sensorLSN50, "2", "AQAAeA=="), "", `{"intervalMinutes":2,"intervalSeconds":120}`},
		{`{"commandType":"SET_LSN50_INTERVAL","deviceEui":"A840410000000011","intervalMinutes":2,"intervalSeconds":90.7}`,
			frame(sensorLSN50, "2", "AQAAWg=="), "", `{"intervalMinutes":2,"intervalSeconds":90.7}`},
		{`{"commandType":"SET_LSN50_INTERVAL","deviceEui":"A840410000000011","minutes":1.5}`, "", "Invalid LSN50 interval", ""},
		{`{"commandType":"SET_LSN50_INTERRUPT_MODE","deviceEui":"A840410000000011","mode":2}`,
			frame(sensorLSN50, "2", "BgAAAg=="), "", `{"interruptMode":2}`},
		{`{"commandType":"SET_LSN50_INTERRUPT_MODE","deviceEui":"A840410000000011","interruptMode":4}`, "", "Invalid LSN50 interrupt mode", ""},
		{`{"commandType":"SET_LSN50_5V_WARMUP","deviceEui":"A840410000000011","milliseconds":"256"}`,
			frame(sensorLSN50, "2", "BwEA"), "", `{"milliseconds":256}`},
		{`{"commandType":"SET_LSN50_5V_WARMUP","deviceEui":"A840410000000011","milliseconds":65536}`, "", "Invalid LSN50 5V warm-up milliseconds", ""},
		{`{"commandType":"SET_KIWI_INTERVAL","deviceEui":"A840410000000012","intervalMinutes":15}`,
			frame(sensorKiwi, "100", "oAAAA4Q="), "", `{"intervalMinutes":15,"intervalSeconds":900}`},
		{`{"commandType":"SET_KIWI_INTERVAL","deviceEui":"A840410000000012","intervalMinutes":1441}`, "", "Invalid Kiwi interval", ""},
		{`{"commandType":"ENABLE_KIWI_TEMP_HUMIDITY","deviceEui":"A840410000000012","minutes":60}`,
			frame(sensorKiwi, "100", "oAAADhCiAAGjAAE="), "",
			`{"intervalMinutes":60,"intervalSeconds":3600,"enabledSensors":["ambient_temperature","relative_humidity"]}`},
		{`{"commandType":"ENABLE_KIWI_TEMP_HUMIDITY","deviceEui":"A840410000000012","minutes":0}`, "", "Invalid Kiwi temperature/humidity interval", ""},
		{`{"commandType":"SET_STREGA_MODEL","deviceEui":"A840410000000012"}`, "", "Unsupported sensor command type", ""},
		{`{"mode":"MOD1"}`, "", "Missing sensor devEui", ""},
		{`null`, "", "Missing sensor devEui", ""},
	} {
		cmd, err := jsvalue.Parse([]byte(tc.cmd))
		if err != nil {
			t.Fatal(err)
		}
		got, err := buildSensorDownlink(cmd)
		if err != nil {
			t.Errorf("%s: %v", tc.cmd, err)
			continue
		}
		extra, _ := jsvalue.Stringify(jsvalue.Obj(got.extra...))
		switch {
		case tc.failure != "" && (got.result != "FAILED" || got.reason != tc.failure || got.topic != ""):
			t.Errorf("%s = %+v, want failure %q", tc.cmd, got, tc.failure)
		case tc.failure == "" && (got.result != "SUCCESS" || string(got.payload) != tc.payload || string(extra) != tc.extra ||
			got.topic != "application/"+sensorApp+"/device/"+tc.payload[len(`{"devEui":"`):][:16]+"/command/down"):
			t.Errorf("%s = %s %s %s %s, want %s %s", tc.cmd, got.result, got.topic, got.payload, extra, tc.payload, tc.extra)
		}
	}
	cmd, _ := jsvalue.Parse([]byte(`{"deviceEui":{"toString":0}}`))
	var thrown *jsvalue.JSError
	if _, err := buildSensorDownlink(cmd); !errors.As(err, &thrown) || thrown.Name != "TypeError" {
		t.Errorf("a throwing deviceEui = %v, want a TypeError", err)
	}
	t.Setenv("CHIRPSTACK_APP_SENSORS", "")
	cmd, _ = jsvalue.Parse([]byte(`{"deviceEui":"A840410000000011","mode":"MOD1"}`))
	if got, err := buildSensorDownlink(cmd); err != nil || got.reason != "Missing ChirpStack sensors application configuration" {
		t.Errorf("no sensors application = %+v %v", got, err)
	}
}
