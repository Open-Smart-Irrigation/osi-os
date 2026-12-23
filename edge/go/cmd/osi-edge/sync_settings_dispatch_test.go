package main

// Item 8e: the eleven settings writers from a stock poll. Synthetic rigs
// only: a disposable database, a loopback ChirpStack device service, a
// loopback stand-in of the local broker and recorded cloud notices. Expected
// frames, downlinks and answers are the de8abaa0 recordings of the 8e oracle
// (out-a1, out-b1); each case names its vector. The device, command IDs and
// issuances are the rig's own.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"

	"osi-edge/internal/jsvalue"
)

type settingsRig struct {
	*boundRig
	radio     *loopbackRadio
	local     net.Conn
	published []string
	// onPublish runs inside the cloud publish, before it is recorded.
	onPublish func(topic string)
}

func newSettingsRig(t *testing.T) *settingsRig {
	t.Helper()
	h := newBoundRig(t)
	r := &settingsRig{boundRig: h, radio: startLoopbackRadio(t)}
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)
	t.Setenv("LSN50_COMMAND_FPORT", "")
	t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	service, conn := sdi12LocalBroker(t)
	t.Cleanup(service.Stop)
	h.b.ingest, r.local = service, conn
	h.b.recordPolicy, h.b.recordValve = nil, nil
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		if r.onPublish != nil {
			r.onPublish(topic)
		}
		r.published = append(r.published, topic+" "+string(payload))
		return nil
	}}
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id<>'9'", "DELETE FROM command_ack_outbox WHERE command_id<>'9'")
	return r
}

// settingsEvent is the issuance of delivery id; settingsKey its effect key.
func settingsEvent(id int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", id) }

func settingsKey(kind string, id int) string {
	event := settingsEvent(id)
	switch kind {
	case stregaPartialKind:
		return "action:" + dispatchDevice + ":partial_opening:" + event
	case stregaFlushingKind:
		return "action:" + dispatchDevice + ":flushing:" + event
	case "SET_STREGA_TIMED_ACTION":
		return "action:" + dispatchDevice + ":timed_action:" + event
	}
	version, _ := new(big.Int).SetString(strings.ReplaceAll(event, "-", ""), 16)
	return "config:" + dispatchDevice + ":" + boundSetting(kind) + ":" + version.String()
}

// settingsItem is a delivery in the oracle's shape; fields is the payload
// after deviceEui.
func settingsItem(id int, kind, fields string) string {
	if fields != "" {
		fields = "," + fields
	}
	return fmt.Sprintf(`{"commandId":%d,"commandType":%q,"eventUuid":%q,"aggregateType":"DEVICE","aggregateKey":%q,"appliedSyncVersion":7,`+
		`"leaseGrantedAt":"2026-01-01T11:59:00.000Z","leaseExpiresAt":"2099-01-01T00:00:00.000Z","leasedToGateway":%q,"effectKey":%q,`+
		`"payload":{"deviceEui":%q%s}}`, id, kind, settingsEvent(id), dispatchDevice, jwrTestGateway, settingsKey(kind, id), dispatchDevice, fields)
}

// deliver runs one stock poll and returns what it published to the cloud.
func (r *settingsRig) deliver(raw string) []string {
	r.t.Helper()
	before := len(r.published)
	poll := r.poll(cycleAnswer(200, "["+raw+"]"))
	if poll.peer.gateway == "" {
		r.t.Fatal("unverified poll")
	}
	if err := r.b.dispatchPolled(r.t.Context(), poll, r.commandClock); err != nil {
		r.t.Fatal(err)
	}
	return slices.Clone(r.published[before:])
}

// downlink reads the next local publish, or reports none within wait.
func (r *settingsRig) downlink(wait time.Duration) (string, string) {
	r.t.Helper()
	if err := r.local.SetReadDeadline(time.Now().Add(wait)); err != nil {
		r.t.Fatal(err)
	}
	packet, err := packets.ReadPacket(r.local)
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "", ""
	}
	publish, ok := packet.(*packets.PublishPacket)
	if err != nil || !ok || publish.Qos != 0 || publish.Retain {
		r.t.Fatalf("local publish %v (%v)", packet, err)
	}
	return publish.TopicName, string(publish.Payload)
}

// deviceFor gives the rig's one device the type a settings kind applies to;
// the vectors were recorded without a type check, which 0.9 does not have.
func (r *settingsRig) deviceFor(kind string) {
	r.t.Helper()
	device := "STREGA_VALVE"
	switch {
	case strings.Contains(kind, "LSN50"):
		device = "DRAGINO_LSN50"
	case strings.Contains(kind, "KIWI"):
		device = "KIWI_SENSOR"
	}
	historyRun(r.t, r.b, "UPDATE devices SET type_id='"+device+"' WHERE deveui='"+dispatchDevice+"'")
}

func (r *settingsRig) stored(id int) string {
	return jwrDB(r.t, r.b, fmt.Sprintf("SELECT payload_json FROM command_ack_outbox WHERE command_id='%d' AND delivered_at IS NULL", id))
}

// noValveWrites: no settings delivery writes an expectation or a
// conditional occurrence; the rig's seeded reservation stays alone.
func (r *settingsRig) noValveWrites() {
	r.t.Helper()
	r.check("SELECT count(*) FROM valve_actuation_expectations WHERE command_id<>'9'", "0")
	r.check("SELECT count(*) FROM irrigation_occurrences", "0")
}

const settingsAckTopic = "devices/" + jwrTestGateway + "/command_ack "

// LSN50 and Kiwi (lsn50:80001-80011, kiwi:80012-80015, port-lsn50,
// port-kiwi): one local downlink when the frame builds, one answer through
// the ACK queue, and a terminal ledger row that keeps the delivery's effect
// key and canonical device (G4) while the wire stays 0.9's. A redelivery is
// answered from that row and sends nothing.
func TestSyncSettingsSensors(t *testing.T) {
	r := newSettingsRig(t)
	for i, tc := range []struct {
		vector, kind, fields, port, data, result string
		mode                                     string
	}{
		{"lsn50:80001", "SET_LSN50_MODE", `"mode":"MOD3"`, "2", "CgM=", "APPLIED", "3"},
		{"lsn50:80002", "SET_LSN50_MODE", `"modeCode":5`, "2", "CgU=", "APPLIED", "5"},
		{"lsn50:80003", "SET_LSN50_MODE", `"mode":"MOD12"`, "", "", "REJECTED_PERMANENT", "1"},
		{"lsn50:80004", "SET_LSN50_MODE", `"mode":"MOD3","payloadHex":"FFFF","fPort":2`, "2", "CgM=", "APPLIED", "3"},
		{"lsn50:80005", "SET_LSN50_INTERVAL", `"intervalMinutes":20`, "2", "AQAEsA==", "APPLIED", ""},
		{"lsn50:80006", "SET_LSN50_INTERVAL", `"intervalMinutes":0`, "", "", "REJECTED_PERMANENT", ""},
		{"lsn50:80007", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"payloadHex":"00"`, "2", "AQAEsA==", "APPLIED", ""},
		{"lsn50:80008", "SET_LSN50_INTERRUPT_MODE", `"interruptMode":2`, "2", "BgAAAg==", "APPLIED", ""},
		{"lsn50:80009", "SET_LSN50_INTERRUPT_MODE", `"interruptMode":7`, "", "", "REJECTED_PERMANENT", ""},
		{"lsn50:80010", "SET_LSN50_5V_WARMUP", `"milliseconds":500`, "2", "BwH0", "APPLIED", ""},
		{"lsn50:80011", "SET_LSN50_5V_WARMUP", `"milliseconds":70000`, "", "", "REJECTED_PERMANENT", ""},
		{"kiwi:80012", "SET_KIWI_INTERVAL", `"intervalMinutes":15`, "100", "oAAAA4Q=", "APPLIED", ""},
		{"kiwi:80013", "SET_KIWI_INTERVAL", `"intervalMinutes":2000`, "", "", "REJECTED_PERMANENT", ""},
		{"kiwi:80014", "ENABLE_KIWI_TEMP_HUMIDITY", `"intervalMinutes":10`, "100", "oAAAAliiAAGjAAE=", "APPLIED", ""},
		{"kiwi:80015", "ENABLE_KIWI_TEMP_HUMIDITY", `"intervalMinutes":0`, "", "", "REJECTED_PERMANENT", ""},
		// Sensor ports are any JS number, as 0.9 publishes them.
		{"port-lsn50:80078", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":"22"`, "22", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80081", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":"abc"`, "2", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80082", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":true`, "1", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80083", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":-1`, "-1", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80084", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":2.5`, "2.5", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80085", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":256`, "256", "AQAEsA==", "APPLIED", ""},
		{"port-lsn50:80088", "SET_LSN50_INTERVAL", `"intervalMinutes":20,"fPort":"0x1"`, "1", "AQAEsA==", "APPLIED", ""},
		{"port-kiwi:80096", "SET_KIWI_INTERVAL", `"intervalMinutes":15,"fPort":"abc"`, "100", "oAAAA4Q=", "APPLIED", ""},
		{"port-kiwi:80097", "SET_KIWI_INTERVAL", `"intervalMinutes":15,"fPort":0`, "100", "oAAAA4Q=", "APPLIED", ""},
		{"port-kiwi:80099", "SET_KIWI_INTERVAL", `"intervalMinutes":15,"fPort":2.5`, "2.5", "oAAAA4Q=", "APPLIED", ""},
	} {
		id := 300 + i
		r.deviceFor(tc.kind)
		historyRun(t, r.b, "UPDATE devices SET device_mode=1 WHERE deveui='"+dispatchDevice+"'")
		raw := settingsItem(id, tc.kind, tc.fields)
		got := r.deliver(raw)
		topic, payload := r.downlink(300 * time.Millisecond)
		if tc.data == "" {
			if topic != "" {
				t.Fatalf("%s: downlink %s %s", tc.vector, topic, payload)
			}
		} else if want := `{"devEui":"` + dispatchDevice + `","confirmed":false,"fPort":` + tc.port + `,"data":"` + tc.data + `"}`; topic != "application/"+sensorApp+"/device/"+dispatchDevice+"/command/down" || payload != want {
			t.Fatalf("%s: downlink %s %s, want %s", tc.vector, topic, payload, want)
		}
		ack := r.stored(id)
		if len(got) != 1 || got[0] != settingsAckTopic+ack || !strings.Contains(ack, `"result":"`+tc.result+`"`) {
			t.Fatalf("%s: published %v, stored %s", tc.vector, got, ack)
		}
		r.check("SELECT group_concat(key) FROM json_each(("+fmt.Sprintf("SELECT payload_json FROM command_ack_outbox WHERE command_id='%d'", id)+"))", ackKeys)
		r.check(fmt.Sprintf("SELECT device_eui||' '||effect_key||' '||result||' '||(result_detail=%s) FROM applied_commands WHERE command_id='%d'", sqlQuote(ack), id),
			dispatchDevice+" "+settingsKey(tc.kind, id)+" "+tc.result+" 1")
		if tc.mode != "" {
			r.check("SELECT device_mode FROM devices WHERE deveui='"+dispatchDevice+"'", tc.mode)
		}
		// The redelivery is answered from the ledger and sends nothing.
		if again := r.deliver(raw); len(again) != 1 || again[0] != got[0] {
			t.Fatalf("%s: redelivery %v", tc.vector, again)
		}
		if topic, _ := r.downlink(100 * time.Millisecond); topic != "" {
			t.Fatalf("%s: redelivery sent a downlink", tc.vector)
		}
		r.noValveWrites()
	}
	if r.radio.sent() != 0 {
		t.Fatal("a sensor setting reached the radio")
	}
}

func sqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Without a sensors application (no-sensors path:90001-90003) the node's
// FAILED answer is retryable: no downlink and no ledger row. While that
// keyless answer waits for the ACK flush, a redelivery stops (G5). Once it
// is delivered, the redelivery is a fresh miss and applies.
func TestSyncSettingsSensorRetryable(t *testing.T) {
	r := newSettingsRig(t)
	t.Setenv("CHIRPSTACK_APP_SENSORS", "")
	r.deviceFor("SET_LSN50_MODE")
	raw := settingsItem(320, "SET_LSN50_MODE", `"mode":"MOD3"`)
	got := r.deliver(raw)
	if len(got) != 1 || !strings.Contains(got[0], `"result":"FAILED_RETRYABLE"`) || !strings.Contains(got[0], `"reason":"Missing ChirpStack`) {
		t.Fatal(got)
	}
	r.check("SELECT count(*) FROM applied_commands WHERE command_id='320'", "0")
	if topic, _ := r.downlink(200 * time.Millisecond); topic != "" {
		t.Fatal("downlink without a sensors application")
	}
	t.Setenv("CHIRPSTACK_APP_SENSORS", sensorApp)
	if again := r.deliver(raw); len(again) != 0 {
		t.Fatal("redelivery passed an undelivered retryable answer", again)
	}
	if topic, _ := r.downlink(200 * time.Millisecond); topic != "" {
		t.Fatal("redelivery sent past an undelivered retryable answer")
	}
	historyRun(t, r.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='320'")
	if again := r.deliver(raw); len(again) != 1 || !strings.Contains(again[0], `"result":"APPLIED"`) {
		t.Fatal(again)
	}
	if topic, _ := r.downlink(time.Second); topic == "" {
		t.Fatal("no downlink once the answer was delivered")
	}
	r.check("SELECT device_eui||' '||effect_key FROM applied_commands WHERE command_id='320'", dispatchDevice+" "+settingsKey("SET_LSN50_MODE", 320))
}

// STREGA settings (strega:80016-80031, port-magnet-off:80058-80059,
// port-interval): an accepted frame gives the ACK, the CLOSED status and the
// same ACK again, one outbox row, one actuator_log row and the opaque owner
// at ACCEPTED. INTERVAL and MAGNET store the delivery's key and device (G4);
// PARTIAL and FLUSHING store the key their answer carries. An encoder
// refusal is answered once and sends nothing.
func TestSyncSettingsStrega(t *testing.T) {
	r := newSettingsRig(t)
	for i, tc := range []struct {
		vector, kind, fields string
		port                 byte
		hex, result, action  string
	}{
		{"strega:80016", stregaIntervalKind, `"closedIntervalMinutes":30,"openIntervalMinutes":5,"tamperDisabled":false`, 11, "001e0005", "APPLIED", "SET_INTERVAL"},
		{"strega:80017", stregaIntervalKind, `"closedIntervalMinutes":30,"tamperDisabled":"true"`, 11, "011e0002", "APPLIED", "SET_INTERVAL"},
		{"strega:80018", stregaIntervalKind, `"closedIntervalMinutes":0`, 0, "", "REJECTED_PERMANENT", ""},
		{"strega:80019", stregaIntervalKind, `"closedIntervalMinutes":30,"openIntervalMinutes":300`, 0, "", "REJECTED_PERMANENT", ""},
		{"strega:80020", stregaIntervalKind, `"closedIntervalMinutes":30,"payloadHex":"31"`, 11, "001e0002", "APPLIED", "SET_INTERVAL"},
		{"strega:80021", stregaMagnetKind, `"enabled":true`, 22, "31", "APPLIED", "SET_MAGNET_MODE"},
		{"strega:80022", stregaMagnetKind, `"enabled":false`, 22, "30", "APPLIED", "SET_MAGNET_MODE"},
		{"strega:80023", stregaMagnetKind, `"enabled":"true","payloadHex":"30"`, 22, "31", "APPLIED", "SET_MAGNET_MODE"},
		{"strega:80024", stregaPartialKind, `"action":"OPEN","percentage":40`, 27, "3128", "APPLIED", "SET_PARTIAL_OPENING 40%"},
		{"strega:80025", stregaPartialKind, `"action":"CLOSE","percentage":60`, 27, "303c", "APPLIED", "SET_PARTIAL_OPENING 60%"},
		{"strega:80026", stregaPartialKind, `"action":"OPEN","percentage":0`, 0, "", "REJECTED_PERMANENT", ""},
		{"strega:80027", stregaPartialKind, `"action":"OPEN","percentage":40,"fPort":2`, 27, "3128", "APPLIED", "SET_PARTIAL_OPENING 40%"},
		{"strega:80028", stregaFlushingKind, `"returnPosition":"CLOSE","percentage":30`, 28, "301e", "APPLIED", "SET_FLUSHING 30% -> CLOSE"},
		{"strega:80029", stregaFlushingKind, `"returnPosition":"OPEN","percentage":70`, 28, "3146", "APPLIED", "SET_FLUSHING 70% -> OPEN"},
		{"strega:80030", stregaFlushingKind, `"returnPosition":"SIDEWAYS","percentage":30`, 0, "", "REJECTED_PERMANENT", ""},
		{"strega:80031", stregaFlushingKind, `"returnPosition":"CLOSE","percentage":30,"fPort":1`, 28, "301e", "APPLIED", "SET_FLUSHING 30% -> CLOSE"},
		{"port-magnet-off:80058", stregaMagnetKind, `"enabled":false,"fPort":2`, 0, "", "REJECTED_PERMANENT", ""},
		{"port-magnet-off:80059", stregaMagnetKind, `"enabled":false,"fPort":0`, 22, "30", "APPLIED", "SET_MAGNET_MODE"},
		{"port-interval:80060", stregaIntervalKind, `"closedIntervalMinutes":30,"fPort":"22"`, 0, "", "REJECTED_PERMANENT", ""},
		{"port-interval:80063", stregaIntervalKind, `"closedIntervalMinutes":30,"fPort":"abc"`, 11, "001e0002", "APPLIED", "SET_INTERVAL"},
		// 0.9 sent these three on the port given (edge/DELTAS.md, port lock).
		{"port-interval:80064", stregaIntervalKind, `"closedIntervalMinutes":30,"fPort":true`, 0, "", "REJECTED_PERMANENT", ""},
		{"port-interval:80070", stregaIntervalKind, `"closedIntervalMinutes":30,"fPort":"0x1"`, 0, "", "REJECTED_PERMANENT", ""},
		{"port-interval:80072", stregaIntervalKind, `"closedIntervalMinutes":30,"fPort":2`, 0, "", "REJECTED_PERMANENT", ""},
	} {
		id := 400 + i
		sent, logged := r.radio.sent(), jwrDB(t, r.b, "SELECT count(*) FROM actuator_log")
		raw := settingsItem(id, tc.kind, tc.fields)
		got := r.deliver(raw)
		ack := r.stored(id)
		if !strings.Contains(ack, `"result":"`+tc.result+`"`) {
			t.Fatalf("%s: stored %s", tc.vector, ack)
		}
		key := settingsKey(tc.kind, id)
		r.check(fmt.Sprintf("SELECT device_eui||' '||effect_key||' '||result||' '||(result_detail=%s) FROM applied_commands WHERE command_id='%d'", sqlQuote(ack), id),
			dispatchDevice+" "+key+" "+tc.result+" 1")
		r.check(fmt.Sprintf("SELECT count(*) FROM command_ack_outbox WHERE command_id='%d'", id), "1")
		if tc.hex == "" {
			if len(got) != 1 || got[0] != settingsAckTopic+ack || r.radio.sent() != sent {
				t.Fatalf("%s: refusal published %v", tc.vector, got)
			}
			r.check("SELECT count(*) FROM actuator_log", logged)
			continue
		}
		frame := fmt.Sprintf("%02x%s", tc.port, tc.hex)
		if r.radio.sent() != sent+1 || fmt.Sprintf("%x", r.radio.frames[sent]) != frame {
			t.Fatalf("%s: frames %x", tc.vector, r.radio.frames[sent:])
		}
		status := "devices/" + jwrTestGateway + "/status "
		if len(got) != 3 || got[0] != settingsAckTopic+ack || got[2] != got[0] || !strings.HasPrefix(got[1], status+`{"deviceEui":"`+dispatchDevice+`","gatewayDeviceEui":"`+jwrTestGateway+`","state":"CLOSED","timestamp":"`) {
			t.Fatalf("%s: published %v", tc.vector, got)
		}
		r.check("SELECT action||' '||reason FROM actuator_log ORDER BY rowid DESC LIMIT 1", tc.action+" osi_server_command")
		r.check(fmt.Sprintf(`SELECT json_extract(o.value,'$.phase')||' '||json_extract(o.value,'$.fPort') FROM valve_settings, json_each(json_extract(conditional_control_json,'$.opaque')) o
 WHERE device_eui='%s' AND json_extract(o.value,'$.owner_id')='%d'`, dispatchDevice, id), fmt.Sprintf("ACCEPTED %d", tc.port))
		// The redelivery is answered from the ledger alone.
		if again := r.deliver(raw); len(again) != 1 || again[0] != got[0] || r.radio.sent() != sent+1 {
			t.Fatalf("%s: redelivery %v", tc.vector, again)
		}
		r.check(fmt.Sprintf("SELECT count(*)-%s FROM actuator_log", logged), "1")
		r.noValveWrites()
	}
}

// Without an actuators application (no-actuators path:90004-90007) every
// STREGA setting is answered FAILED_RETRYABLE before any write.
func TestSyncSettingsStregaNoActuators(t *testing.T) {
	r := newSettingsRig(t)
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
	for i, kind := range []string{stregaIntervalKind, stregaMagnetKind, stregaPartialKind, stregaFlushingKind} {
		fields := map[string]string{stregaIntervalKind: `"closedIntervalMinutes":30`, stregaMagnetKind: `"enabled":true`,
			stregaPartialKind: `"action":"OPEN","percentage":40`, stregaFlushingKind: `"returnPosition":"CLOSE","percentage":30`}[kind]
		got := r.deliver(settingsItem(430+i, kind, fields))
		if len(got) != 1 || !strings.Contains(got[0], `"result":"FAILED_RETRYABLE"`) || !strings.Contains(got[0], `"reason":"Missing CHIRPSTACK_APP_ACTUATORS; refusing STREGA downlink"`) {
			t.Fatal(kind, got)
		}
	}
	r.check("SELECT count(*) FROM applied_commands WHERE command_id<>'9'", "0")
	r.check("SELECT count(*) FROM valve_settings", "0")
	if r.radio.sent() != 0 {
		t.Fatal("sent without an actuators application")
	}
}

// The port lock (edge/DELTAS.md): an interval setting goes to FPort 11 and a
// magnet setting to 22. On any other port 0.9 sent the frame, and some of
// those open the valve or change its clock, plan or scheduler. The refusal is
// permanent and leaves only its answer and ledger row: no owner, log, status
// or radio call, even with no actuators application.
func TestSyncSettingsActuatingRefused(t *testing.T) {
	r := newSettingsRig(t)
	id := 450
	refused := func(kind, fields, port string) {
		t.Helper()
		id++
		raw := settingsItem(id, kind, fields+`,"fPort":`+port)
		got := r.deliver(raw)
		ack := r.stored(id)
		if len(got) != 1 || got[0] != settingsAckTopic+ack {
			t.Fatal(kind, port, got)
		}
		answer, err := jsvalue.Parse([]byte(ack))
		if err != nil || answer.Get("result").MustString() != "REJECTED_PERMANENT" || answer.Get("reason").MustString() != "port_not_allowed" {
			t.Fatal(kind, port, ack, err)
		}
		r.check(fmt.Sprintf("SELECT device_eui||' '||effect_key||' '||result FROM applied_commands WHERE command_id='%d'", id),
			dispatchDevice+" "+settingsKey(kind, id)+" REJECTED_PERMANENT")
		// The redelivery is answered from the ledger.
		if again := r.deliver(raw); len(again) != 1 || again[0] != got[0] {
			t.Fatal(kind, port, again)
		}
	}
	const interval = `"closedIntervalMinutes":10,"openIntervalMinutes":2`
	ports := []string{`1`, `2`, `3`, `12`, `14`, `21`, `25`, `27`, `28`, `true`, `"1"`, `" 1 "`, `"0x1"`, `"27"`, `"28"`, `-1`, `2.5`, `256`}
	for _, port := range append(ports, `22`, `"22"`) {
		refused(stregaIntervalKind, interval, port)
	}
	for _, port := range append(ports, `11`, `"11"`) {
		refused(stregaMagnetKind, `"enabled":true`, port)
		refused(stregaMagnetKind, `"enabled":false`, port)
	}
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
	refused(stregaMagnetKind, `"enabled":true`, `1`)
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "synthetic-actuators")
	r.check("SELECT count(*) FROM valve_settings", "0")
	r.check("SELECT count(*) FROM actuator_log", "0")
	if r.radio.sent() != 0 {
		t.Fatalf("a settings frame on a refused port reached the radio: %x", r.radio.frames)
	}
	r.noValveWrites()
	for i, tc := range []struct{ kind, fields, frame string }{
		{stregaIntervalKind, interval + `,"fPort":11`, "0b000a0002"},
		{stregaMagnetKind, `"enabled":true,"fPort":22`, "1631"},
		{stregaMagnetKind, `"enabled":false,"fPort":"22"`, "1630"},
	} {
		id++
		if got := r.deliver(settingsItem(id, tc.kind, tc.fields)); len(got) != 3 || r.radio.sent() != i+1 || fmt.Sprintf("%x", r.radio.frames[i]) != tc.frame {
			t.Fatalf("%s %s: published %v, frames %x", tc.kind, tc.fields, got, r.radio.frames)
		}
	}
}

// O6 and N1: the helper's own port check (port-interval:80065-80067) runs
// after the owner claim, so the owner keeps the JS port and phase
// enqueue_failed_before_acceptance and nothing is sent. The port lock refuses
// such a cloud command earlier, so the check is called directly here. A cloud
// delivery that finds that owner answers the generic transport refusal
// (owner-enqueue_failed_before_acceptance:80121) with no ledger row or send,
// and while the answer waits for the flush a redelivery stops (G5).
func TestSyncSettingsPortRange(t *testing.T) {
	r := newSettingsRig(t)
	for i, port := range []float64{-1, 2.5, 256} {
		id := 600 + i
		phase, queue, replayed, err := r.b.sendStregaSetting(t.Context(), dispatchDevice, strconv.Itoa(id), port, []byte{0, 30, 0, 2}, nil)
		if err == nil || err.Error() != "fPort must be an integer between 1 and 255" || phase != "enqueue_failed_before_acceptance" || queue != "" || replayed {
			t.Fatal(port, phase, queue, replayed, err)
		}
		r.check(fmt.Sprintf(`SELECT json_extract(o.value,'$.phase')||' '||json_extract(o.value,'$.failure_code')||' '||json_extract(o.value,'$.fPort') FROM valve_settings, json_each(json_extract(conditional_control_json,'$.opaque')) o
 WHERE json_extract(o.value,'$.owner_id')='%d'`, id), "enqueue_failed_before_acceptance enqueue_failed_before_acceptance "+strconv.FormatFloat(port, 'f', -1, 64))
		raw := settingsItem(id, stregaIntervalKind, `"closedIntervalMinutes":30`)
		for range 2 {
			got := r.deliver(raw)
			if len(got) != 1 || !strings.Contains(got[0], `"result":"FAILED_RETRYABLE"`) || !strings.Contains(got[0], `"reason":"STREGA transport did not accept the command"`) {
				t.Fatal(port, got)
			}
			r.check(fmt.Sprintf("SELECT count(*) FROM applied_commands WHERE command_id='%d'", id), "0")
			if again := r.deliver(raw); len(again) != 0 {
				t.Fatal("redelivery passed an undelivered retryable answer", again)
			}
			historyRun(t, r.b, fmt.Sprintf("UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='%d'", id))
		}
	}
	if r.radio.sent() != 0 {
		t.Fatal("a refused port reached the radio")
	}
	r.check("SELECT count(*) FROM actuator_log", "0")
}

// N1: a delivery whose opaque owner already has a phase sends nothing. An
// ACCEPTED owner is answered APPLIED once, with no log, status or second
// ACK; every other phase is the generic refusal (owner-*:80111-80122). A
// delivery that lost its ledger row after acceptance is the same replay:
// the frame and the log are not repeated.
func TestSyncSettingsOwnerReplay(t *testing.T) {
	r := newSettingsRig(t)
	for i, phase := range []string{"ACCEPTED", "ATTEMPTED", "INTENT", "UNKNOWN", "enqueue_rejected", "enqueue_failed_before_acceptance"} {
		for j, kind := range []string{stregaIntervalKind, stregaMagnetKind} {
			id := 500 + 2*i + j
			queue := "null"
			if phase == "ACCEPTED" {
				queue = fmt.Sprintf(`"f6b3a4a0-0000-4000-8000-%012d"`, id)
			}
			historyRun(t, r.b, "DELETE FROM valve_settings", fmt.Sprintf(`INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES('%s','{"opaque":[{"owner_id":"%d","queue_id":%s,"device_eui":"%s","fPort":11,"phase":"%s"}]}')`,
				dispatchDevice, id, queue, dispatchDevice, phase))
			fields := map[string]string{stregaIntervalKind: `"closedIntervalMinutes":30`, stregaMagnetKind: `"enabled":true`}[kind]
			got := r.deliver(settingsItem(id, kind, fields))
			want, ledger := `"result":"FAILED_RETRYABLE"`, "0"
			if phase == "ACCEPTED" {
				want, ledger = `"result":"APPLIED"`, "1"
			}
			if len(got) != 1 || !strings.Contains(got[0], want) {
				t.Fatal(phase, kind, got)
			}
			r.check(fmt.Sprintf("SELECT count(*) FROM applied_commands WHERE command_id='%d'", id), ledger)
		}
	}
	if r.radio.sent() != 0 {
		t.Fatal("an owned delivery was sent")
	}
	r.check("SELECT count(*) FROM actuator_log", "0")

	historyRun(t, r.b, "DELETE FROM valve_settings")
	raw := settingsItem(530, stregaIntervalKind, `"closedIntervalMinutes":30`)
	if got := r.deliver(raw); len(got) != 3 || r.radio.sent() != 1 {
		t.Fatal(got)
	}
	historyRun(t, r.b, "DELETE FROM applied_commands WHERE command_id='530'", "DELETE FROM command_ack_outbox WHERE command_id='530'")
	if got := r.deliver(raw); len(got) != 1 || !strings.Contains(got[0], `"result":"APPLIED"`) || r.radio.sent() != 1 {
		t.Fatal("lost ledger row", got)
	}
	r.check("SELECT count(*) FROM actuator_log", "1")
	r.check("SELECT device_eui||' '||effect_key FROM applied_commands WHERE command_id='530'", dispatchDevice+" "+settingsKey(stregaIntervalKind, 530))
}

// D6: the write gate and the valve's writer stay held from the claim
// through the log, the status and both answers.
func TestSyncSettingsHeldThroughAnswers(t *testing.T) {
	r := newSettingsRig(t)
	var checked []string
	r.onPublish = func(topic string) {
		ctx, cancel := context.WithTimeout(r.t.Context(), 50*time.Millisecond)
		defer cancel()
		unlock, err := r.b.valves.lock(ctx, dispatchDevice, "")
		if err == nil {
			unlock()
		}
		free := r.b.writes.TryLock()
		if free {
			r.b.writes.Unlock()
		}
		checked = append(checked, fmt.Sprintf("%s %v %v", topic[strings.LastIndexByte(topic, '/')+1:], err != nil, free))
	}
	if got := r.deliver(settingsItem(540, stregaFlushingKind, `"returnPosition":"CLOSE","percentage":30`)); len(got) != 3 {
		t.Fatal(got)
	}
	if want := []string{"command_ack true false", "status true false", "command_ack true false"}; !slices.Equal(checked, want) {
		t.Fatal(checked)
	}
}

// SET_STREGA_MODEL (model:80032-80034, redeliver): the devices row and one
// answer over MQTT only, on the raw DEVICE_EUI topic; nothing is stored, so
// a redelivery applies again. Other settings answer on the upper-cased
// gateway topic (lower-eui path:90001-90009).
func TestSyncSettingsModel(t *testing.T) {
	r := newSettingsRig(t)
	for i, tc := range []struct{ fields, model, result, problem string }{
		{`"stregaModel":"STANDARD"`, "STANDARD", "SUCCESS", "null"},
		{`"model":"motorized"`, "MOTORIZED", "SUCCESS", "null"},
		{`"stregaModel":"GEN2"`, "MOTORIZED", "FAILED", `"Invalid STREGA model"`},
	} {
		id := 560 + i
		raw := settingsItem(id, stregaModelKind, tc.fields)
		want := settingsAckTopic + fmt.Sprintf(`{"commandId":%d,"eventUuid":%q,"aggregateType":"DEVICE","aggregateKey":%q,"result":%q,"state":"APPLIED","commandType":"SET_STREGA_MODEL","appliedSyncVersion":7,"error":%s}`,
			id, settingsEvent(id), dispatchDevice, tc.result, tc.problem)
		for range 2 {
			if got := r.deliver(raw); len(got) != 1 || got[0] != want {
				t.Fatal(got, want)
			}
			r.check("SELECT strega_model FROM devices WHERE deveui='"+dispatchDevice+"'", tc.model)
			historyRun(t, r.b, "UPDATE devices SET strega_model='MOTORIZED' WHERE deveui='"+dispatchDevice+"'")
		}
		r.check(fmt.Sprintf("SELECT count(*) FROM applied_commands WHERE command_id='%d'", id), "0")
		r.check(fmt.Sprintf("SELECT count(*) FROM command_ack_outbox WHERE command_id='%d'", id), "0")
	}
	t.Setenv("DEVICE_EUI", strings.ToLower(jwrTestGateway))
	if got := r.deliver(settingsItem(570, stregaModelKind, `"stregaModel":"STANDARD"`)); len(got) != 1 || !strings.HasPrefix(got[0], "devices/"+strings.ToLower(jwrTestGateway)+"/command_ack ") {
		t.Fatal(got)
	}
	r.deviceFor("SET_KIWI_INTERVAL")
	if got := r.deliver(settingsItem(571, "SET_KIWI_INTERVAL", `"intervalMinutes":15`)); len(got) != 1 || !strings.HasPrefix(got[0], settingsAckTopic) || !strings.Contains(got[0], `"result":"APPLIED"`) {
		t.Fatal(got)
	}
	if r.radio.sent() != 0 {
		t.Fatal("model reached the radio")
	}
	r.noValveWrites()
}

// The eleven settings kinds all reach a writer and none is deferred.
func TestSyncSettingsKinds(t *testing.T) {
	var kinds []string
	for _, kind := range []string{"SET_LSN50_MODE", "SET_LSN50_INTERVAL", "SET_LSN50_INTERRUPT_MODE", "SET_LSN50_5V_WARMUP", "SET_KIWI_INTERVAL",
		"ENABLE_KIWI_TEMP_HUMIDITY", stregaIntervalKind, stregaMagnetKind, stregaPartialKind, stregaFlushingKind, stregaModelKind,
		"SET_STREGA_TIMED_ACTION", "VALVE_COMMAND", "SET_FAN", "REBOOT", "UC512_OPEN_FOR_DURATION"} {
		if settingsCommand(kind) {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) != 11 || slices.Contains(kinds, "SET_STREGA_TIMED_ACTION") {
		t.Fatal(kinds)
	}
}

// R1: both timed callers of dispatchValve send only a SELF_CLOSING_OPEN on
// port 2 whose encoded seconds equal the authorized amount: the local route
// amount×unit, a cloud delivery ceil(s/60)×60. Anything else, a wrong port
// included, is command_mutated before any write or radio call.
func TestValveTimedOpenMutated(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options valveDispatchOptions
		minutes int
		mutated bool
	}{
		{"local seconds", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x21, 45}, seconds: 45}}, 1, false},
		{"local minutes", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 5}, seconds: 300}}, 5, false},
		{"local hours", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x81, 2}, seconds: 7200}}, 120, false},
		{"local duration", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 5}, seconds: 299}}, 5, true},
		{"local port", valveDispatchOptions{timed: &stregaTimedOpen{port: 1, frame: []byte{0x41, 5}, seconds: 300}}, 5, true},
		{"local port 3", valveDispatchOptions{timed: &stregaTimedOpen{port: 3, frame: []byte{0x41, 5}, seconds: 300}}, 5, true},
		{"local may end open", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x40, 5}, seconds: 300}}, 5, true},
		{"local zero", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 0}, seconds: 0}}, 0, true},
		{"local long frame", valveDispatchOptions{timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 5, 0}, seconds: 300}}, 5, true},
		{"local close", valveDispatchOptions{timed: &stregaTimedOpen{port: 1, frame: []byte{0x30}, seconds: 0}}, 0, true},
		{"cloud", valveDispatchOptions{cloud: &cloudValveClaim{seconds: 300}}, 5, false},
		{"cloud rounded", valveDispatchOptions{cloud: &cloudValveClaim{seconds: 60}}, 1, false},
		{"cloud duration", valveDispatchOptions{cloud: &cloudValveClaim{seconds: 300}}, 6, true},
		{"cloud zero", valveDispatchOptions{cloud: &cloudValveClaim{seconds: 0}}, 0, true},
		{"cloud wrapped", valveDispatchOptions{cloud: &cloudValveClaim{seconds: 256 * 60}}, 256, true},
		{"ordinary", valveDispatchOptions{}, 5, false},
	} {
		if got := tc.options.timedOpenMutated(tc.minutes); got != tc.mutated {
			t.Errorf("%s: mutated %v", tc.name, got)
		}
	}
}

// R1 through dispatchValve: a mutated timed or cloud open returns
// command_mutated with no expectation, ledger row, log, owner or radio
// call. The matching local timed open on the same rig is sent; the accepted
// cloud open is TestSyncPendingDispatchCloudTimedRounded.
func TestValveTimedOpenMutatedDispatch(t *testing.T) {
	r := newSettingsRig(t)
	snapshot := func() string {
		return jwrDB(t, r.b, `SELECT (SELECT count(*) FROM valve_actuation_expectations)||' '||(SELECT count(*) FROM applied_commands)||' '||
 (SELECT count(*) FROM actuator_log)||' '||(SELECT count(*) FROM valve_settings)||' '||(SELECT count(*) FROM irrigation_occurrences)`)
	}
	before := snapshot()
	for i, options := range []valveDispatchOptions{
		{timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 5}, seconds: 299}},
		{timed: &stregaTimedOpen{port: 1, frame: []byte{0x41, 5}, seconds: 300}},
		{timed: &stregaTimedOpen{port: 2, frame: []byte{0x40, 5}, seconds: 300}},
		{cloud: &cloudValveClaim{kind: "VALVE_COMMAND", seconds: 300}},
	} {
		minutes := 5
		if options.cloud != nil {
			minutes = 6
		}
		phase, queueID, err := r.b.dispatchValve(t.Context(), valveDevice{eui: dispatchDevice}, fmt.Sprintf("r1-%d", i), valveOpen, minutes, options)
		if phase != "command_mutated" || queueID != "" || !errors.Is(err, errValveCommandMutated) {
			t.Fatal(i, phase, queueID, err)
		}
	}
	if r.radio.sent() != 0 || snapshot() != before {
		t.Fatal("a mutated open wrote or sent", snapshot(), before)
	}
	flow := &valveFlow{source: sql.NullString{String: "none", Valid: true}}
	phase, _, err := r.b.dispatchValve(t.Context(), valveDevice{eui: dispatchDevice}, "r1-control", valveOpen, 5,
		valveDispatchOptions{flow: flow, timed: &stregaTimedOpen{port: 2, frame: []byte{0x41, 5}, seconds: 300}})
	if phase != "ACCEPTED" || err != nil || r.radio.sent() != 1 || !slices.Equal(r.radio.frames[0], []byte{2, 0x41, 5}) {
		t.Fatal("matching timed open", phase, err, r.radio.frames)
	}
	r.check("SELECT commanded_duration_seconds FROM valve_actuation_expectations WHERE command_id='r1-control'", "300")
}

// settingsFields are valid payload fields for each settings kind.
var settingsFields = map[string]string{
	"SET_LSN50_MODE": `"mode":"MOD3"`, "SET_LSN50_INTERVAL": `"intervalMinutes":20`, "SET_LSN50_INTERRUPT_MODE": `"interruptMode":2`,
	"SET_LSN50_5V_WARMUP": `"milliseconds":500`, "SET_KIWI_INTERVAL": `"intervalMinutes":15`, "ENABLE_KIWI_TEMP_HUMIDITY": `"intervalMinutes":10`,
	stregaIntervalKind: `"closedIntervalMinutes":30`, stregaMagnetKind: `"enabled":true`, stregaPartialKind: `"action":"OPEN","percentage":40`,
	stregaFlushingKind: `"returnPosition":"CLOSE","percentage":30`, stregaModelKind: `"stregaModel":"STANDARD"`,
}

// Cross-ID (effect-replay:80109, effect-replay-b:70001-70041): a second
// command id carrying the first one's issuance and effect key. For the ten
// ledgered kinds the first id's stored answer settles it: one answer with
// duplicate true and no second downlink, frame, log or status. 0.9 does
// this for PARTIAL and FLUSHING and sends the other eight again, because it
// stores no key for them (G4). MODEL stores nothing, so the second id
// applies again, as in 0.9.
func TestSyncSettingsCrossID(t *testing.T) {
	r := newSettingsRig(t)
	for i, kind := range settingsKinds {
		first, second := 600+2*i, 601+2*i
		r.deviceFor(kind)
		raw := settingsItem(first, kind, settingsFields[kind])
		if got := r.deliver(raw); len(got) == 0 {
			t.Fatal(kind, "first id unanswered")
		}
		r.downlink(300 * time.Millisecond)
		sent, logged := r.radio.sent(), jwrDB(t, r.b, "SELECT count(*) FROM actuator_log")
		historyRun(t, r.b, "UPDATE devices SET strega_model='MOTORIZED' WHERE deveui='"+dispatchDevice+"'")
		again := strings.Replace(raw, fmt.Sprintf(`"commandId":%d,`, first), fmt.Sprintf(`"commandId":%d,`, second), 1)
		got := r.deliver(again)
		if len(got) != 1 || !strings.Contains(got[0], fmt.Sprintf(`"commandId":%d,`, second)) {
			t.Fatal(kind, got)
		}
		topic, _ := r.downlink(300 * time.Millisecond)
		if kind == stregaModelKind {
			if strings.Contains(got[0], `"duplicate"`) || !strings.Contains(got[0], `"result":"SUCCESS"`) {
				t.Fatal(kind, got)
			}
			r.check("SELECT strega_model FROM devices WHERE deveui='"+dispatchDevice+"'", "STANDARD")
			continue
		}
		if !strings.Contains(got[0], `"duplicate":true`) || !strings.Contains(got[0], `"result":"APPLIED"`) {
			t.Fatal(kind, got)
		}
		if topic != "" || r.radio.sent() != sent {
			t.Fatal(kind, "second id sent", topic, r.radio.sent()-sent)
		}
		r.check("SELECT count(*) FROM actuator_log", logged)
	}
	r.noValveWrites()
}
