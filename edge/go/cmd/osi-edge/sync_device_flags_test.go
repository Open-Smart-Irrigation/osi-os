package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const flagRow = `SELECT json_array(dendro_enabled,temp_enabled,rain_gauge_enabled,flow_meter_enabled,is_reference_tree,sync_version) FROM devices WHERE deveui='A840410000000001'`
const flagItem = `{"command_id":84,"command_type":" upsert_device_flags ","eventUuid":"event","aggregateType":"DEVICE","aggregateKey":"sensor","appliedSyncVersion":12,"payload":{"deviceEui":" a840410000000001 ","commandType":"other","appliedSyncVersion":99,"dendroEnabled":true,"tempEnabled":true,"rainGaugeEnabled":true,"flowMeterEnabled":true,"isReferenceTree":true}}`

func flagsFixture(t *testing.T) *cycleRig {
	t.Helper()
	h := refreshRig(t)
	h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
	historyRun(t, h.b, `INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,gateway_device_eui,sync_version,created_at,updated_at)
VALUES('A840410000000001','sensor','DRAGINO_LSN50',2,1,'old',9,'a','a'),('A840410000000002','other','DRAGINO_LSN50',1,1,'old',9,'a','a')`,
		"DELETE FROM sync_outbox")
	return h
}

func flagsPoll(t *testing.T, h *cycleRig, raw string) jsvalue.Value {
	t.Helper()
	r := h.poll(cycleAnswer(200, "["+raw+"]"))
	if len(r.normal) != 1 || len(r.workStatus) != 0 {
		t.Fatal("poll split")
	}
	return r.normal[0]
}

func flagsApply(t *testing.T, h *cycleRig, v jsvalue.Value) jsvalue.Value {
	t.Helper()
	var messages []jsvalue.Value
	a := deviceFlagsAdapter{gateway: "0016c001f1000001", now: h.commandClock, record: func(m jsvalue.Value) {
		if !h.b.writes.TryLock() {
			t.Fatal("writer held during recording")
		}
		h.b.writes.Unlock()
		messages = append(messages, m)
	}}
	if err := h.b.applyDeviceFlags(t.Context(), v, a); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatal("schedule ACK count", len(messages))
	}
	for _, table := range []string{"applied_commands", "sync_inbox", "command_ack_outbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
	return messages[0]
}

func TestSyncDeviceFlagsPoll(t *testing.T) {
	h := flagsFixture(t)
	v := flagsPoll(t, h, flagItem)
	h.check(flagRow, "[0,0,0,0,0,9]")
	ack := flagsApply(t, h, v)
	jwrWant(t, ack, `"devices/0016c001f1000001/command_ack"`, "topic")
	jwrWant(t, ack, "1", "qos")
	if ack.Get("payload").Kind != jsvalue.String || ack.Get("payload").MustString() != `{"commandId":84,"eventUuid":"event","aggregateType":"DEVICE","aggregateKey":"sensor","result":"SUCCESS","state":"APPLIED","commandType":"UPSERT_DEVICE_FLAGS","appliedSyncVersion":12,"error":null}` {
		t.Fatal(rainJSON(ack))
	}
	h.check(flagRow, "[1,1,1,1,1,12]")
	h.check(`SELECT count(*) FROM devices WHERE name='sensor' AND user_id=2 AND irrigation_zone_id=1 AND created_at='a' AND updated_at='2026-01-02T12:00:00.000Z' AND gateway_device_eui='0016C001F1000001'`, "1")
	h.check(`SELECT count(*) FROM devices WHERE name='other' AND user_id=1 AND sync_version=9 AND updated_at='a' AND gateway_device_eui='old' AND dendro_enabled=0`, "1")
}

func TestSyncDeviceFlagsOutbox(t *testing.T) {
	h := flagsFixture(t)
	flagsApply(t, h, flagsPoll(t, h, flagItem))
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	stored := jwrDB(t, h.b, `SELECT payload_json FROM sync_outbox WHERE aggregate_type='DEVICE' AND aggregate_key='A840410000000001'
AND op='DEVICE_FLAGS_UPDATED' AND sync_version=12 AND gateway_device_eui='0016C001F1000001' AND delivered_at IS NULL`)
	data, ids, err := buildOutboxBatch(t.Context(), h.b.db, outboxPeer{gateway: jwrTestGateway}, false, h.now)
	if err != nil || len(ids.List) != 1 {
		t.Fatal("batch", err)
	}
	event := jwoTestParse(t, string(data)).Get("events").List[0]
	jwrWant(t, event, `"DEVICE_FLAGS_UPDATED"`, "op")
	jwrWant(t, event, "12", "syncVersion")
	jwrWant(t, event, rainJSON(jwoTestParse(t, stored)), "payload")
	for _, key := range []string{"dendro_enabled", "temp_enabled", "rain_gauge_enabled", "flow_meter_enabled", "is_reference_tree"} {
		jwrWant(t, event, "1", "payload", key)
	}
	jwrWant(t, event, `"A840410000000001"`, "payload", "device_eui")
	jwrWant(t, event, `"0016C001F1000001"`, "payload", "gateway_device_eui")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL", "1")
}

func TestSyncDeviceFlagsAliases(t *testing.T) {
	h := flagsFixture(t)
	for _, alias := range []string{"deviceEui", "device_eui", "devEui"} {
		h.b.historyExec(t, "UPDATE devices SET sync_version=9 WHERE name='sensor'")
		cmd := strings.Replace(flagItem, "deviceEui", alias, 1)
		flagsApply(t, h, flagsPoll(t, h, cmd))
		h.check(flagRow, "[1,1,1,1,1,12]")
	}
	v := flagsPoll(t, h, `{"commandId":1,"commandType":"UPSERT_DEVICE_FLAGS","payload":{"deviceEui":"","device_eui":" a840410000000001 ","devEui":"A840410000000002","syncVersion":4}}`)
	flagsApply(t, h, v)
	h.check(flagRow, "[0,0,0,0,0,4]")
	h.check("SELECT updated_at FROM devices WHERE name='other'", "a")
}

func TestSyncDeviceFlagsTruth(t *testing.T) {
	h := flagsFixture(t)
	flagsApply(t, h, flagsPoll(t, h, `{"commandId":1,"commandType":"UPSERT_DEVICE_FLAGS","payload":{"deviceEui":"A840410000000001","dendroEnabled":"false","tempEnabled":[],"rainGaugeEnabled":{},"flowMeterEnabled":-1,"isReferenceTree":"0"}}`))
	h.check(flagRow, "[1,1,1,1,1,1]")
	flagsApply(t, h, flagsPoll(t, h, `{"commandId":2,"commandType":"UPSERT_DEVICE_FLAGS","payload":{"deviceEui":"A840410000000001","dendroEnabled":false,"tempEnabled":null,"rainGaugeEnabled":"","flowMeterEnabled":0}}`))
	h.check(flagRow, "[0,0,0,0,0,1]")
}

func TestSyncDeviceFlagsVersions(t *testing.T) {
	h := flagsFixture(t)
	for _, c := range []struct{ applied, sync, stored, ack string }{
		{"null", "0", "1", "null"}, {"0", "3", "3", "3"}, {`"0"`, "3", "0", "null"}, {`"bad"`, "3", "1", "null"}, {`"Infinity"`, "3", "1", "null"}, {"-4", "3", "-4", "-4"}, {"2.5", "3", "2.5", "2.5"},
	} {
		v := flagsPoll(t, h, `{"commandId":1,"commandType":"UPSERT_DEVICE_FLAGS","appliedSyncVersion":`+c.applied+`,"payload":{"deviceEui":"A840410000000001","syncVersion":`+c.sync+`}}`)
		ack := flagsApply(t, h, v)
		h.check("SELECT sync_version FROM devices WHERE name='sensor'", c.stored)
		jwrWant(t, jwoTestParse(t, ack.Get("payload").MustString()), c.ack, "appliedSyncVersion")
	}
}

func TestSyncDeviceFlagsReplay(t *testing.T) {
	h := flagsFixture(t)
	v := flagsPoll(t, h, flagItem)
	first := flagsApply(t, h, v)
	h.now = h.now.Add(time.Minute)
	jwrWant(t, flagsApply(t, h, v), rainJSON(first))
	h.check("SELECT updated_at FROM devices WHERE name='sensor'", "2026-01-02T12:01:00.000Z")
	h.check("SELECT count(*) FROM sync_outbox", "1")
	v.Set(jsvalue.Property("tempEnabled", jsvalue.Bool(false)))
	flagsApply(t, h, v)
	h.check(flagRow, "[1,0,1,1,1,12]")
	h.check("SELECT count(*) FROM sync_outbox", "2")
}

func TestSyncDeviceFlagsUnlinked(t *testing.T) {
	h := flagsFixture(t)
	v := flagsPoll(t, h, flagItem)
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0 WHERE peer_node='cloud'")
	flagsApply(t, h, v)
	h.check(flagRow, "[1,1,1,1,1,12]")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

// 0.9 updates a soft-deleted row and answers SUCCESS, also when no row
// matches. Go refuses both and writes nothing (edge/DELTAS.md).
func TestSyncDeviceFlagsUnknownDevice(t *testing.T) {
	h := flagsFixture(t)
	h.b.historyExec(t, "UPDATE devices SET deleted_at='past',sync_version=88 WHERE name='sensor'")
	a := deviceFlagsAdapter{now: h.commandClock, record: func(jsvalue.Value) { t.Fatal("answered as applied") }}
	for _, raw := range []string{flagItem, `{"commandId":0,"commandType":"UPSERT_DEVICE_FLAGS","payload":{"deviceEui":"x' OR 1=1 --"}}`} {
		v := flagsPoll(t, h, raw)
		before := historyPreferenceChangeCount(t, h.b)
		if err := h.b.applyDeviceFlags(t.Context(), v, a); !errors.Is(err, errCommandDeviceUnknown) {
			t.Fatal(err)
		}
		if historyPreferenceChangeCount(t, h.b) != before {
			t.Fatal("refused flags wrote a row")
		}
	}
	h.check(flagRow, "[0,0,0,0,0,88]")
	h.check("SELECT deleted_at FROM devices WHERE name='sensor'", "past")
}

func TestSyncDeviceFlagsRollback(t *testing.T) {
	h := flagsFixture(t)
	v := flagsPoll(t, h, flagItem)
	h.b.historyExec(t, `CREATE TEMP TRIGGER stop_flags BEFORE INSERT ON sync_outbox WHEN NEW.op='DEVICE_FLAGS_UPDATED' BEGIN SELECT RAISE(ABORT,'flags refused'); END`)
	a := deviceFlagsAdapter{now: h.commandClock, record: func(jsvalue.Value) { t.Fatal("emitted on failure") }}
	if err := h.b.applyDeviceFlags(t.Context(), v, a); err == nil || !strings.Contains(err.Error(), "flags refused") {
		t.Fatal(err)
	}
	h.check(flagRow, "[0,0,0,0,0,9]")
	h.check("SELECT updated_at FROM devices WHERE name='sensor'", "a")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}

func TestSyncDeviceFlagsOptIn(t *testing.T) {
	h := flagsFixture(t)
	v := flagsPoll(t, h, flagItem)
	wrong := flagsPoll(t, h, `{"commandId":84,"commandType":"OTHER","payload":{"commandType":"UPSERT_DEVICE_FLAGS"}}`)
	record := func(jsvalue.Value) { t.Fatal("unexpected emission") }
	for _, a := range []deviceFlagsAdapter{{now: h.commandClock}, {record: record}} {
		if h.b.applyDeviceFlags(t.Context(), v, a) == nil {
			t.Fatal("missing dependency")
		}
	}
	a := deviceFlagsAdapter{now: h.commandClock, record: record}
	if h.b.applyDeviceFlags(t.Context(), wrong, a) == nil {
		t.Fatal("wrong command")
	}
	wrong.Set(jsvalue.Property("commandType", jsvalue.Str(deviceFlagsKind)))
	if h.b.applyDeviceFlags(t.Context(), wrong, a) == nil {
		t.Fatal("wrong envelope")
	}
	h.check(flagRow, "[0,0,0,0,0,9]")
	h.check("SELECT count(*) FROM sync_outbox", "0")
}
