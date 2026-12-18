package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const wmCalValues = `{"pullup_1_ohm":"40000","pulldown_1_ohm":40000,"series_fwd_1_ohm":0,"series_rev_1_ohm":0,"pullup_2_ohm":40000,"pulldown_2_ohm":40000,"series_fwd_2_ohm":0,"series_rev_2_ohm":0,"measured_at":"2026-05-01T02:00:00+02:00","method":"a840410000000002"}`

func wmMessage(id int, kind string, base int) string {
	op, prefix, values := "set", "watermark_calibration", wmCalValues
	switch kind {
	case wmDelete:
		op, values = "delete", "{}"
	case wmChameleon:
		prefix, values = "chameleon_config", `{"chameleon_enabled":"1"}`
	case wmDepths:
		prefix, values = "device_soil_depths", `{"soil_moisture_probe_depths_configured":true,"soil_moisture_probe_depths_json":{" A ":10,"b":0,"c":null}}`
	}
	return dispatchMsg(id, kind, fmt.Sprintf(`"gateway_device_eui":%q,"device_eui":%q,"actor_user_uuid":%q,"operation":%q,"base_sync_version":%d,"effect_key":"%s:%s:%s:%s:%d","values":%s`, jwrTestGateway, membershipSensor, grantAdmin, op, base, prefix, op, jwrTestGateway, membershipSensor, base, values))
}

// Fixed outputs from 86d3e16c osi-watermark-binding/canonicalization.js,
// computed independently of Go with normalized synthetic JS literals.
func TestSyncWatermarkVectors(t *testing.T) {
	extra, err := jsvalue.Parse([]byte(`{"z":[true,1e-7,null,{"🌱":-0,"\ue000":2}],"device_eui":"a840410000000002","updated_at":"2026-05-01T02:00:00+02:00"}`))
	if err != nil || wmHash(wmCanonical(extra, "")) != "31eb6ecfe4be898d650aedf8d49e83f69cf8b0aaad40bfd77bc1a436f2da935a" {
		t.Fatalf("canonical vector: %s %v", wmCanonical(extra, ""), err)
	}
	for _, v := range []struct {
		kind            string
		base            int
		binding, intent string
	}{
		{"SET_WATERMARK_CALIBRATION", 0, "439b0f2f6162ad31ee57f68a9ff6e29662aeaa6b1c7d3914c22c3fa356f2ecaf", "4c6ada48b609456b50bc1a8b3721ace2e133902cac79bd7fdb58e2137c0f9634"},
		{"DELETE_WATERMARK_CALIBRATION", 1, "d8284d79f1be424563716a2fae1dbaf6a715d31412fc94c1e0c4b801c636e8fa", "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"},
		{"SET_CHAMELEON_CONFIG", 1, "4c966c2c6b90ea8a5de798331426c20782cc26a4944078c2b080a8e43d3a575b", "44babece93bf62f2a6a6847dd0ff9aa8581966e4290a2a3af77cb7543a76f82b"},
		{"UPSERT_DEVICE_SOIL_DEPTHS", 1, "a9b484c8e76939d47b10cbbc20d476aa56ed4fdf1c6ff438897daea26fe382c1", "0efbad20eb3f75d070788888051efb92d2428480b9d70f76f95aed4914b162a9"},
	} {
		h := membershipRig(t, false)
		if v.kind == wmDelete {
			h.dispatch(wmMessage(1, wmSet, 0))
		}
		h.dispatch(wmMessage(2, v.kind, v.base))
		h.ackField(2, "result", "APPLIED")
		h.ackField(2, "appliedSyncVersion", fmt.Sprint(v.base+1))
		h.check("SELECT binding_hash||':'||intent_hash FROM applied_commands WHERE command_id='2'", v.binding+":"+v.intent)
		if v.kind == wmDepths {
			h.check("SELECT soil_moisture_probe_depths_json FROM devices WHERE deveui='"+membershipSensor+"'", `{"a":10}`)
		}
		if v.kind == wmDelete {
			h.check("SELECT count(*) FROM watermark_calibrations WHERE deleted_at IS NOT NULL AND sync_version=2", "1")
		}
	}
}

func TestSyncWatermarkRoundtrip(t *testing.T) {
	h := membershipRig(t, false)
	msg := wmMessage(1, wmSet, 0)
	h.dispatch(msg)
	h.ackField(1, "status", "ACKED")
	jwrWant(t, h.state(), "1", "lastPendingCommandCount")
	h.check("SELECT op FROM sync_outbox", "WATERMARK_CALIBRATION_UPSERTED")
	first := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox")
	h.flushAcks(cfTransport(func(req *http.Request) (*http.Response, error) {
		jwrWant(t, cycleBody(t, req), "["+first+"]", "acks")
		return cycleReply(200, `{"results":[{"commandId":1,"status":"ACKED"}]}`), nil
	}))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE delivered_at IS NOT NULL", "1")
	h.dispatch(msg)
	h.check("SELECT payload_json FROM command_ack_outbox WHERE delivered_at IS NULL", first)
	h.dispatch(wmMessage(2, wmSet, 0))
	h.ackField(2, "duplicate", "1")
	h.ackField(2, "commandId", "2")
	h.check("SELECT count(*) FROM applied_commands WHERE originator='edge' AND resource_type='WATERMARK_CALIBRATION' AND base_sync_version=0", "2")
	h.check("SELECT sync_version FROM watermark_calibrations", "1")
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 {
			t.Fatal("expected one calibration event")
		}
		jwrWant(t, events[0], "40000", "payload", "pullup_1_ohm")
		return cycleReply(200, fmt.Sprintf(`{"results":[{"eventUuid":%q,"status":"APPLIED"}]}`, events[0].Get("eventUuid").MustString())), nil
	}))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncWatermarkReplayFence(t *testing.T) {
	h := membershipRig(t, false)
	msg := wmMessage(1, wmChameleon, 1)
	h.dispatch(msg)
	h.ackField(1, "duplicate", "0")
	saved := jwrDB(t, h.b, "SELECT id||payload_json FROM command_ack_outbox")
	off := func(s string) string {
		return strings.Replace(s, `"chameleon_enabled":"1"`, `"chameleon_enabled":false`, 1)
	}
	h.dispatch(off(msg), strings.Replace(msg, grantAdmin, grantUser, 1), wmMessage(1, wmDepths, 1), dispatchName(1, false, grantAdmin, "Other"))
	h.check("SELECT id||payload_json FROM command_ack_outbox", saved)
	h.check("SELECT chameleon_enabled||':'||sync_version FROM devices WHERE deveui='"+membershipSensor+"'", "1:2")
	h.dispatch(off(wmMessage(2, wmChameleon, 1)))
	h.ackField(2, "reason", "binding_conflict")
	h.check("SELECT count(*) FROM applied_commands WHERE binding_hash IS NULL AND intent_hash IS NULL", "1")
	h.b.historyExec(t, "UPDATE applied_commands SET resource_id='other' WHERE command_id='1'")
	h.dispatch(msg)
	h.check("SELECT id||payload_json FROM command_ack_outbox WHERE command_id='1'", saved)
	h.check("SELECT count(*) FROM sync_outbox", "1")
}

func TestSyncWatermarkAuthorization(t *testing.T) {
	h := membershipRig(t, false)
	other := func(id, base int) string {
		return strings.Replace(wmMessage(id, wmChameleon, base), grantAdmin, grantUser, 1)
	}
	h.dispatch(other(1, 1), dispatchAssignment(2, "zone", false), other(3, 1))
	h.ackField(1, "reason", "forbidden")
	h.ackField(3, "result", "APPLIED")
	h.dispatch(dispatchAssignment(4, "zone", true), other(5, 2))
	h.ackField(5, "reason", "forbidden")
	h.check("SELECT count(*) FROM applied_commands WHERE command_id IN ('2','4') AND binding_hash IS NULL AND intent_hash IS NULL", "2")
	h.check("SELECT count(*) FROM applied_commands WHERE command_id IN ('1','3','5') AND length(binding_hash)=64 AND length(intent_hash)=64", "3")
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.dispatch(other(6, 2), wmMessage(7, wmChameleon, 2))
	h.ackField(6, "reason", "forbidden")
	h.ackField(7, "result", "APPLIED")
}

func TestSyncWatermarkValidation(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(wmMessage(1, wmDelete, 0), wmMessage(2, wmDepths, 0),
		strings.Replace(wmMessage(3, wmSet, 0), "40000", "1", 1),
		strings.Replace(wmMessage(4, wmChameleon, 1), `"values":`, `"normalized_intent":{},"values":`, 1),
		strings.Replace(wmMessage(5, wmSet, 0), jwrTestGateway, membershipSensor, 1),
		strings.Replace(wmMessage(6, wmDepths, 1), "10,", "1001,", 1),
		strings.Replace(wmMessage(7, wmSet, 0), dispatchTrace, "bad", 1),
		strings.ReplaceAll(wmMessage(8, wmChameleon, 1), membershipSensor, membershipStation))
	for i, reason := range []string{"calibration_not_found", "stale_sync_version", "invalid_calibration", "binding_conflict", "binding_mismatch", "invalid_values", "malformed_command", "unsupported_device_type"} {
		h.ackField(i+1, "reason", reason)
	}
	h.check("SELECT count(*) FROM sync_outbox", "0")
	h.check("SELECT count(*) FROM watermark_calibrations", "0")
}

func TestSyncWatermarkIsolation(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(`{"commandId":1,"commandType":"UPSERT_DEVICE_SOIL_DEPTHS","payload":{"gatewayDeviceEui":"0016C001F1000001","deviceEui":"A840410000000002","soilMoistureProbeDepthsJson":{},"soilMoistureProbeDepthsConfigured":true,"syncVersion":2}}`, dispatchMsg(2, "OPEN_FOR_DURATION", `"unknown":true`), dispatchMsg(3, "UPSERT_JOURNAL_ENTRY", `"unknown":true`))
	for _, table := range []string{"applied_commands", "command_ack_outbox", "sync_outbox", "sync_inbox"} {
		h.check("SELECT count(*) FROM "+table, "0")
	}
}

const wmFrame = "a2030ce40960000002" + "00006400640f9b0f9b" + "00006400640f9b0f9b"

func wmWaiting(t *testing.T, h *cycleRig, n int) {
	t.Helper()
	historyRun(t, h.b,
		`INSERT INTO device_data(id,deveui,recorded_at,swt_2) VALUES(17,'`+membershipSensor+`','2026-01-01',42)`,
		fmt.Sprintf(`WITH RECURSIVE readings(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM readings WHERE i<%d)
 INSERT INTO watermark_readings(id,deveui,recorded_at,device_data_id,payload_hex,frame_status,ch1_status,ch2_status,conversion_version)
 SELECT i,'%s','2026-01-01',CASE WHEN i=1 THEN 17 END,'%s','accepted','calibration_required','calibration_required','old' FROM readings`, n, membershipSensor, wmFrame),
		"DELETE FROM sync_outbox")
}

func TestSyncWatermarkBackfill(t *testing.T) {
	h := membershipRig(t, false)
	wmWaiting(t, h, 502)
	historyRun(t, h.b, "UPDATE watermark_readings SET payload_hex='00' WHERE id=2", "UPDATE watermark_readings SET ch2_status='open' WHERE id=501")
	h.dispatch(wmMessage(1, wmSet, 0))
	h.ackField(1, "status", "ACKED")
	h.check("SELECT count(*) FROM watermark_readings WHERE ch1_status='ok' AND ch1_r_solved=1001 AND ch1_kpa=10.4 AND conversion_version='wm-lsn50-p3-v3' AND calibration_sync_version=1", "501")
	h.check("SELECT ch2_status FROM watermark_readings WHERE id=501", "open")
	h.check("SELECT ch1_status FROM watermark_readings WHERE id=2", "calibration_required")
	h.check("SELECT count(*) FROM device_data WHERE id=17 AND swt_1=10.4 AND swt_2=42", "1")
	h.check("SELECT count(*) FROM sync_outbox", "1")
	h.dispatch(strings.Replace(wmMessage(2, wmSet, 1), `,"method":"a840410000000002"`, "", 1))
	h.check("SELECT method FROM watermark_calibrations", "a840410000000002")
	h.check("SELECT count(*) FROM watermark_readings WHERE calibration_sync_version=2", "0")
}

func TestSyncWatermarkRollback(t *testing.T) {
	for _, target := range []string{"INSERT ON sync_outbox", "INSERT ON applied_commands", "INSERT ON command_ack_outbox", "UPDATE ON watermark_readings"} {
		h := membershipRig(t, false)
		wmWaiting(t, h, 1)
		h.b.historyExec(t, "CREATE TRIGGER wm_fail BEFORE "+target+" BEGIN SELECT RAISE(ABORT,'fixture'); END")
		msg := wmMessage(1, wmSet, 0)
		poll := h.poll(cycleAnswer(200, "["+msg+"]"))
		if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil {
			t.Fatalf("expected rollback for %s", target)
		}
		for _, table := range []string{"watermark_calibrations", "command_ack_outbox", "applied_commands", "sync_outbox"} {
			h.check("SELECT count(*) FROM "+table, "0")
		}
		h.check("SELECT count(*) FROM device_data WHERE id=17 AND swt_1 IS NULL", "1")
		h.check("SELECT ch1_status FROM watermark_readings", "calibration_required")
		h.b.historyExec(t, "DROP TRIGGER wm_fail")
		h.dispatch(msg)
		h.ackField(1, "result", "APPLIED")
	}
}

func TestSyncWatermarkLaterBatchFailure(t *testing.T) {
	h := membershipRig(t, false)
	wmWaiting(t, h, 502)
	h.b.historyExec(t, "CREATE TRIGGER wm_fail BEFORE UPDATE ON watermark_readings WHEN OLD.id=502 BEGIN SELECT RAISE(ABORT,'fixture'); END")
	msg := wmMessage(1, wmSet, 0)
	poll := h.poll(cycleAnswer(200, "["+msg+"]"))
	if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err == nil || !strings.Contains(err.Error(), "backfill incomplete") {
		t.Fatalf("expected later failure, got %v", err)
	}
	h.ackField(1, "result", "APPLIED")
	h.check("SELECT count(*) FROM watermark_readings WHERE ch1_status='calibration_required'", "2")
	h.check("SELECT count(*) FROM applied_commands", "1")
	h.dispatch(msg)
	h.check("SELECT sync_version FROM watermark_calibrations", "1")
}

func TestSyncWatermarkConversion(t *testing.T) {
	cal, err := jsvalue.Parse([]byte(wmCalValues))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		flags    byte
		fwd, rev int
		status   string
	}{
		{1, 100, 3995, "invalid_sample"}, {0, 4087, 100, "open"}, {0, 1, 4094, "short"}, {0, 50, 4045, "saturated"},
		{4, 100, 3995, "unsettled"}, {0, 0, 4095, "short_suspected"}, {0, 0, 3900, "wet_offset_clipped"}, {0, 3000, 1095, "outside_200ss_range"},
	} {
		frame := make([]byte, 27)
		frame[4], frame[5], frame[8] = 9, 96, 2
		frame[9] = test.flags
		frame[12], frame[13] = byte(test.fwd>>8), byte(test.fwd)
		frame[16], frame[17] = byte(test.rev>>8), byte(test.rev)
		got := wmChannel(frame, 0, cal)
		if got[6] != test.status {
			t.Fatalf("%v gave %v", test, got)
		}
		if test.status == "wet_offset_clipped" && (got[7] == nil || got[7] != got[5]) {
			t.Fatal("missing clipped estimate")
		}
	}
}

func TestSyncWatermarkRecalibration(t *testing.T) {
	h := membershipRig(t, false)
	h.dispatch(wmMessage(1, wmSet, 0))
	h.ackField(1, "appliedSyncVersion", "1")
	wmWaiting(t, h, 502)
	h.dispatch(wmMessage(2, wmSet, 1))
	h.ackField(2, "appliedSyncVersion", "2")
	h.check("SELECT count(*) FROM watermark_readings WHERE calibration_sync_version=2 AND ch1_status='ok' AND ch2_status='ok'", "502")
}
