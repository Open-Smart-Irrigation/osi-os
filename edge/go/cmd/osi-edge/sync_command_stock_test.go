package main

// Item 5: production dispatch from a stock verified poll, with no
// recorders. Every rig is synthetic: a disposable database, recorded MQTT
// notices and, for the fan, a synthetic sysfs.

import (
	"strings"
	"testing"
)

// stockPoll answers through the production dispatcher and returns the
// published notices.
func stockPoll(h *cycleRig, raw string) []string {
	h.t.Helper()
	h.t.Setenv("DEVICE_MQTT_PASSWORD", "fixture-broker")
	h.b.recordPolicy, h.b.recordValve = nil, nil
	var published []string
	h.b.cloudJobs = &cloudJobs{clock: h.commandClock, publish: func(topic string, payload []byte) error {
		published = append(published, topic+" "+string(payload))
		return nil
	}}
	poll := h.poll(cycleAnswer(200, "["+raw+"]"))
	if poll.peer.gateway == "" {
		h.t.Fatal("unverified poll")
	}
	if err := h.b.dispatchPolled(h.t.Context(), poll, h.commandClock); err != nil {
		h.t.Fatal(err)
	}
	return published
}

const ackKeys = "commandId,eventUuid,aggregateType,aggregateKey,commandType,status,result,appliedAt,requestedSyncVersion,appliedSyncVersion,duplicate,reason,detail"

func pendingAck(id string) string {
	return "SELECT payload_json FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='" + id + "'"
}

// The 503 qualification refusal: Route Command output 1 to the conditional
// adapter, whose FAILED answer classifyAckResult maps to FAILED_RETRYABLE
// (index.js:892-895,946) with the error text as reason and detail
// (:944,995-997). aggregateKey falls back to the request's zone_uuid
// (routes.js:1024). Non-terminal, so no ledger row.
func TestSyncPendingStockQualification(t *testing.T) {
	h := newUpsertFixture(t)
	raw := upsertItem(89, editCreate)
	published := stockPoll(h.cycleRig, raw)
	refused := `{"commandId":89,"eventUuid":null,"aggregateType":null,"aggregateKey":"` + jwrZoneA + `","commandType":"UPSERT_IRRIGATION_POLICY","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":91,"appliedSyncVersion":91,"duplicate":false,"reason":"conditional activation is not qualified","detail":"conditional activation is not qualified"}`
	h.check(pendingAck("89"), refused)
	h.check("SELECT group_concat(key) FROM json_each(("+pendingAck("89")+"))", ackKeys)
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.unchanged()
	if len(published) != 1 || published[0] != "devices/"+jwrTestGateway+"/command_ack "+refused {
		t.Fatal(published)
	}
	// Qualified, the same delivery commits; the valve transport stays
	// pending without a sender, as 0.9's catch leaves it.
	h.b.policyQualification = editQualified
	published = stockPoll(h.cycleRig, raw)
	h.check("SELECT result FROM applied_commands WHERE command_id='89'", "APPLIED")
	h.check("SELECT json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='89'", "APPLIED")
	h.check("SELECT enabled FROM irrigation_policies WHERE effective_from='2026-01-02T12:00:00.000Z'", "1")
	if len(published) != 1 || !strings.Contains(published[0], `"result":"APPLIED"`) {
		t.Fatal(published)
	}
}

// Pause commits and answers the same bytes as the adapter-level test.
func TestSyncPendingStockPause(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, `UPDATE irrigation_policies SET sync_version=6`,
		`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,fport,payload_hex) VALUES('pending-edit','A840410000000001','WEEKDAY_PLAN',22,'00')`,
		`UPDATE sync_link_state SET peer_capabilities_request_id='test',peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`,
		"DELETE FROM sync_outbox")
	published := stockPoll(h.cycleRig, pausePollItem)
	want := `{"commandId":87,"eventUuid":"evt","aggregateType":"IRRIGATION_POLICY","aggregateKey":"` + jwrZoneA + `","commandType":"PAUSE_IRRIGATION_POLICY","status":"ACKED","result":"APPLIED","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":12,"appliedSyncVersion":12,"duplicate":false,"reason":null,"detail":null}`
	h.check(pendingAck("87"), want)
	h.check("SELECT sync_version FROM irrigation_policies WHERE enabled=0", "7")
	h.check("SELECT state FROM valve_schedule_pushes", "QUEUED")
	if len(published) != 1 || published[0] != "devices/"+jwrTestGateway+"/command_ack "+want {
		t.Fatal(published)
	}
}

// SET_FAN acts and answers (command-routing.js:245-258). Without fan
// hardware the ACK carries the helper's own text; with a synthetic sysfs
// the speed is written and the answer is APPLIED. Output 3 publishes the
// raw answer, then the durable one; only the durable one is stored.
func TestSyncPendingStockFan(t *testing.T) {
	d := newDispatchJobs(t)
	published := stockPoll(d.cycleRig, `{"commandId":68,"commandType":"SET_FAN","eventUuid":"e8","payload":{"speed":10.4}}`)
	h := d.cycleRig
	h.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason')||' '||json_extract(payload_json,'$.detail') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='68'",
		"FAILED_RETRYABLE fan hardware not found fan hardware not found")
	h.check("SELECT count(*) FROM applied_commands", "0")
	topic := "devices/" + jwrTestGateway + "/command_ack "
	if len(published) != 2 || published[0] != topic+`{"commandId":68,"eventUuid":"e8","result":"FAILED","commandType":"SET_FAN","appliedSyncVersion":null,"error":"fan hardware not found"}` ||
		published[1] != topic+jwrDB(t, d.b, pendingAck("68")) {
		t.Fatal(published)
	}
	rig := newFanRig(t)
	d.b.fan.sysfs, d.b.fan.write = rig.b.fan.sysfs, rig.b.fan.write
	published = stockPoll(d.cycleRig, `{"commandId":69,"commandType":"SET_FAN","eventUuid":"e9","payload":{"speed":10.4}}`)
	rig.wrote(fanPolicyManual, fanEnable, fanPWM+"10")
	h.check("SELECT result FROM applied_commands WHERE command_id='69'", "APPLIED")
	h.check("SELECT json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='69'", "APPLIED")
	if len(published) != 2 || published[0] != topic+`{"commandId":69,"eventUuid":"e9","result":"SUCCESS","commandType":"SET_FAN","appliedSyncVersion":null,"error":null}` ||
		published[1] != topic+jwrDB(t, d.b, pendingAck("69")) {
		t.Fatal(published)
	}
	// Speed 0 hands the fan back to the kernel.
	stockPoll(d.cycleRig, `{"commandId":70,"commandType":"SET_FAN","eventUuid":"e10","payload":{}}`)
	h.check("SELECT result FROM applied_commands WHERE command_id='70'", "APPLIED")
	rig.kernelControls("after SET_FAN 0")
}

// An ordinary valve unclaim commits. Without a ChirpStack client the
// lifecycle adapter's stand-in transport answers ensure() false: no
// actuation to cancel, and the clear attempts nothing; its rows stay
// unattempted for the valve tick (#877: routes.js unavailableTransport,
// push.js sendPreparedLifecycleClearLocked).
func TestSyncPendingStockUnclaim(t *testing.T) {
	h := newUnclaimRig(t, true)
	published := stockPoll(h.cycleRig, unclaimItem(91, unclaimValve))
	reason := "valve_cleanup_clearing_scheduled: clear_send_pending: transport_unavailable"
	h.check("SELECT result||' '||json_extract(result_detail,'$.reason')||' '||json_extract(result_detail,'$.valveCleanup.final')||' '||json_extract(result_detail,'$.valveCleanup.clearing_downlinks_sent')||' '||json_extract(result_detail,'$.valveCleanup.in_flight_cancel') FROM applied_commands WHERE command_id='91'", "APPLIED "+reason+" 1 0 none_active")
	h.check(pendingAck("91"), jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id='91'"))
	h.check("SELECT user_id IS NULL FROM devices WHERE deveui='"+membershipValve+"'", "1")
	h.check("SELECT count(*)>0 AND sum(state='QUEUED' AND json_extract(transport_json,'$.phase') IS NULL)=count(*) FROM valve_schedule_pushes", "1")
	h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
	if len(published) != 1 || !strings.Contains(published[0], reason) {
		t.Fatal(published)
	}
}

// A disposable station unclaim passes the station gate with the lease
// promoted from the stock poll, commits and answers the bound bytes.
func TestSyncPendingStockStation(t *testing.T) {
	h := stationPolicyRig(t)
	published := stockPoll(h.cycleRig, stationItem)
	h.check(pendingAck("94"), stationApplied)
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='94'", stationApplied)
	h.check(stationLinks, "0")
	h.check("SELECT count(*) FROM valve_schedule_pushes WHERE state<>'QUEUED'", "0")
	if len(published) != 1 || published[0] != "devices/"+jwrTestGateway+"/command_ack "+stationApplied {
		t.Fatal(published)
	}
}
