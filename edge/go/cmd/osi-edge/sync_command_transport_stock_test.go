package main

// Item 5 stock proofs: each command arrives in a verified stock poll and
// runs without recorders against the synthetic ChirpStack device service on
// loopback (startStockRadio). Nothing here reaches a real radio, broker,
// device or host service.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const stockAckTopic = "devices/" + jwrTestGateway + "/command_ack "

// stockClearList is a conditional or lifecycle clear on the synthetic
// device service: the queue read and flush when the clear may flush, then
// the seven 0xFF slots on fPorts 14..20.
func stockClearList(flush bool) []string {
	var calls []string
	if flush {
		calls = append(calls, "get "+membershipValve, "flush "+membershipValve)
	}
	for port := 14; port <= 20; port++ {
		calls = append(calls, fmt.Sprintf("enqueue %d %s", port, strings.Repeat("ff", 24)))
	}
	return calls
}

// stockRemovalList is the removal of a programmed GEN1 valve (#877): the
// scheduler deactivate (fPort 21, ASCII '2') first, then the weekday clears.
func stockRemovalList(flush bool) []string {
	calls := stockClearList(flush)
	at := 0
	if flush {
		at = 2
	}
	return slices.Insert(calls, at, "enqueue 21 32")
}

func stockCalls(t *testing.T, radio *stockRadio, want []string) {
	t.Helper()
	if calls := radio.take(); !slices.Equal(calls, want) {
		t.Fatalf("device service calls %q, want %q", calls, want)
	}
}

// The durable answer is published once, after the transport.
func stockDurableOnly(t *testing.T, h *cycleRig, published []string, id string) {
	t.Helper()
	if len(published) != 1 || published[0] != stockAckTopic+jwrDB(t, h.b, pendingAck(id)) {
		t.Fatal(published)
	}
}

const stockReadiness = "SELECT json_extract(conditional_control_json,'$.mode')||' '||json_extract(conditional_control_json,'$.readiness.state')||' '||json_extract(conditional_control_json,'$.readiness.reason') FROM valve_settings WHERE device_eui='" + membershipValve + "'"

// RETRY_IRRIGATION_VALVE runs completeRetryValveTransport after its commit
// (routes.js:1085-1124): the conditional clear flushes and sends.
func TestSyncPendingStockRetryTransport(t *testing.T) {
	f := newRetryFixture(t)
	radio := startStockRadio(t)
	published := stockPoll(f.cycleRig, retryItem(95))
	stockClearCalls(t, radio)
	f.check("SELECT json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='95'", "APPLIED")
	f.check(stockReadiness, "CONDITIONAL PENDING awaiting_clear_ack")
	stockDurableOnly(t, f.cycleRig, published, "95")
}

// PAUSE_IRRIGATION_POLICY runs completePauseTransport: the accepted
// conditional open is taken out with the whole queue and handed off.
func TestSyncPendingStockPauseTransport(t *testing.T) {
	h := newPauseFixture(t)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), stockOpenAccepted)
	radio := startStockRadio(t)
	published := stockPoll(h.cycleRig, pausePollItem)
	stockCalls(t, radio, []string{"get " + membershipValve, "flush " + membershipValve})
	h.check("SELECT json_extract(payload_json,'$.result') FROM command_ack_outbox WHERE delivered_at IS NULL AND command_id='87'", "APPLIED")
	h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "PENDING_OBSERVATION")
	stockDurableOnly(t, h.cycleRig, published, "87")
}

// UNCLAIM_DEVICE cancels the valve's actuations, then sends the lifecycle
// clear through push.js sendPreparedLifecycleClear. With an accepted open
// the cancel flushes and hands off, and the clear does not flush again.
func TestSyncPendingStockUnclaimTransport(t *testing.T) {
	for _, tc := range []struct {
		open        bool
		calls       []string
		reason, exp string
	}{
		{false, stockRemovalList(true), "valve_cleanup_clearing_scheduled", "none"},
		{true, append([]string{"get " + membershipValve, "flush " + membershipValve}, stockRemovalList(false)...),
			"valve_cleanup_clearing_scheduled: clear_waits_for: SKIPPED_ACTIVE_OWNER; queued_open_may_have_been_sent", "PENDING_OBSERVATION"},
	} {
		h := newUnclaimRig(t, true)
		if tc.open {
			historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1), stockOpenAccepted)
		}
		radio := startStockRadio(t)
		published := stockPoll(h.cycleRig, unclaimItem(91, unclaimValve))
		stockCalls(t, radio, tc.calls)
		h.check("SELECT result||' '||json_extract(result_detail,'$.reason')||' '||json_extract(result_detail,'$.valveCleanup.clearing_downlinks_sent')||' '||json_extract(result_detail,'$.valveCleanup.whole_queue_flushed') FROM applied_commands WHERE command_id='91'",
			"APPLIED "+tc.reason+" 8 1")
		h.check(pendingAck("91"), jwrDB(t, h.b, "SELECT result_detail FROM applied_commands WHERE command_id='91'"))
		h.check("SELECT IFNULL(group_concat(reconciliation_state),'none') FROM valve_actuation_expectations", tc.exp)
		h.check(stockReadiness, "LIFECYCLE_CLEAR PENDING awaiting_clear_ack")
		stockDurableOnly(t, h.cycleRig, published, "91")
	}
}

// The Valve Cloud Command Bridge (live-transport.js liveCloudCommand): each
// applier answers ackMsg on MQTT, then the durable answer through Queue REST
// Command ACK. A redelivery replays the stored answer by its exact ID.
func TestSyncPendingStockValveBridge(t *testing.T) {
	h := membershipRig(t, false)
	radio := startStockRadio(t)
	const schedule = "11111111-2222-4333-8444-555555555555"
	upsert := `{"commandId":202,"commandType":"UPSERT_VALVE_SCHEDULE","eventUuid":"e202","payload":{"device_eui":"A840410000000001","schedule_uuid":"` + schedule + `","kind":"WEEKLY","weekdays_mask":1,"start_time":"06:00","duration_minutes":20}}`
	settings := "SELECT json_object('gen',strega_generation,'status',scheduler_status,'skip',skip_today_date) FROM valve_settings WHERE device_eui='" + membershipValve + "'"
	flushed := []string{"get " + membershipValve, "flush " + membershipValve}
	for _, tc := range []struct {
		item, id, kind, result, problem string
		calls                           []string
		ledger, check, want             string
	}{
		{`{"commandId":201,"commandType":"RESEND_VALVE_PLAN","eventUuid":"e201","payload":{"device_eui":"A840410000000001"}}`,
			"201", "RESEND_VALVE_PLAN", "SUCCESS", "", flushed, "201:APPLIED",
			"SELECT group_concat(purpose||':'||state) FROM valve_schedule_pushes", "SCHEDULER_STATUS:QUEUED"},
		{upsert, "202", "UPSERT_VALVE_SCHEDULE", "SUCCESS", "", flushed, "201:APPLIED 202:APPLIED",
			"SELECT group_concat(schedule_uuid||':'||IFNULL(deleted_at,'live')) FROM valve_schedules", schedule + ":live"},
		{`{"commandId":203,"commandType":"UPSERT_VALVE_SCHEDULE","eventUuid":"e203","payload":{"device_eui":"A840410000000004","schedule_uuid":"` + schedule + `","kind":"WEEKLY","weekdays_mask":1,"start_time":"06:00","duration_minutes":20}}`,
			"203", "UPSERT_VALVE_SCHEDULE", "", "", nil, "201:APPLIED 202:APPLIED 203:REJECTED_PERMANENT",
			"SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='203'", "REJECTED_PERMANENT device_not_found"},
		{`{"commandId":204,"commandType":"SET_VALVE_SCHEDULER_STATUS","eventUuid":"e204","payload":{"device_eui":"A840410000000001","status":"SKIP_TODAY"}}`,
			"204", "SET_VALVE_SCHEDULER_STATUS", "SUCCESS", "", flushed, "201:APPLIED 202:APPLIED 203:REJECTED_PERMANENT 204:APPLIED",
			settings, `{"gen":"GEN1","status":"SKIP_TODAY","skip":"2026-01-02"}`},
		{`{"commandId":205,"commandType":"UPSERT_VALVE_SETTINGS","eventUuid":"e205","payload":{"device_eui":"A840410000000001","strega_generation":"GEN2"}}`,
			"205", "UPSERT_VALVE_SETTINGS", "SUCCESS", "", flushed, "201:APPLIED 202:APPLIED 203:REJECTED_PERMANENT 204:APPLIED 205:APPLIED",
			settings, `{"gen":"GEN2","status":"SKIP_TODAY","skip":"2026-01-02"}`},
		{`{"commandId":206,"commandType":"UPSERT_VALVE_SETTINGS","eventUuid":"e206","payload":{"device_eui":"A840410000000001","scheduler_status":"ACTIVE"}}`,
			"206", "UPSERT_VALVE_SETTINGS", "FAILED", "scheduler_status_not_supported", nil, "201:APPLIED 202:APPLIED 203:REJECTED_PERMANENT 204:APPLIED 205:APPLIED",
			settings, `{"gen":"GEN2","status":"SKIP_TODAY","skip":"2026-01-02"}`},
		{`{"commandId":207,"commandType":"DELETE_VALVE_SCHEDULE","eventUuid":"e207","payload":{"device_eui":"A840410000000001","schedule_uuid":"` + schedule + `"}}`,
			"207", "DELETE_VALVE_SCHEDULE", "SUCCESS", "", flushed, "201:APPLIED 202:APPLIED 203:REJECTED_PERMANENT 204:APPLIED 205:APPLIED 207:APPLIED",
			"SELECT count(*) FROM valve_schedules WHERE deleted_at IS NULL", "0"},
	} {
		published := stockPoll(h, tc.item)
		stockCalls(t, radio, tc.calls)
		h.check("SELECT group_concat(command_id||':'||result,' ') FROM applied_commands", tc.ledger)
		h.check(tc.check, tc.want)
		problem := "null"
		if tc.problem != "" {
			problem = `"` + tc.problem + `"`
		}
		raw := `{"commandId":` + tc.id + `,"eventUuid":"e` + tc.id + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"` + tc.kind + `","result":"` + tc.result + `","error":` + problem + `,"reason":null}`
		durable := jwrDB(t, h.b, "SELECT payload_json FROM command_ack_outbox WHERE command_id='"+tc.id+"' ORDER BY rowid DESC LIMIT 1")
		if tc.result == "" {
			// A device that is not a valve is refused before the bridge
			// (edge/DELTAS.md): only the durable answer.
			if len(published) != 1 || published[0] != stockAckTopic+durable {
				t.Fatal(tc.id, published)
			}
			continue
		}
		if len(published) != 2 || published[0] != stockAckTopic+raw || published[1] != stockAckTopic+durable {
			t.Fatal(tc.id, published)
		}
		if tc.id == "202" {
			// The same delivery again: the stored answer, no second effect.
			published = stockPoll(h, upsert)
			stockCalls(t, radio, nil)
			h.check("SELECT count(*) FROM valve_schedules", "1")
			if len(published) != 1 || published[0] != stockAckTopic+durable {
				t.Fatal(published)
			}
		}
	}
}

// A cloud cancel the bound terminal has no owner for is a fresh miss, so the
// bridge cancels through the local cancel route's selection. Its redelivery
// replays the stored answer by its exact ID.
func TestSyncPendingStockValveCancel(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1))
	radio := startStockRadio(t)
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	item := `{"commandId":210,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001","expectation_id":"pending"}}`
	published := stockPoll(h, item)
	stockCalls(t, radio, []string{"get " + membershipValve})
	h.check("SELECT reconciliation_state||':'||cancel_reason FROM valve_actuation_expectations", "CANCELLED:operator_cancel")
	durable := jwrDB(t, h.b, pendingAck("210"))
	h.check("SELECT result||' '||result_detail FROM applied_commands WHERE command_id='210'", "APPLIED "+durable)
	raw := `{"commandId":210,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"CANCEL_VALVE_ACTUATION","result":"SUCCESS","error":null,"reason":null}`
	if len(published) != 2 || published[0] != stockAckTopic+raw || published[1] != stockAckTopic+durable {
		t.Fatal(published)
	}
	published = stockPoll(h, item)
	stockCalls(t, radio, nil)
	h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "CANCELLED")
	if len(published) != 1 || published[0] != stockAckTopic+durable {
		t.Fatal(published)
	}
}

// SET_SDI12_IDENTIFY (command-routing.js:139-150): Build UPDATE SQL answers
// on MQTT only, and output 7 starts the Identify trigger on its own, so the
// answer does not depend on the trigger's verdict. No ledger row, no queued
// answer, except for the refusal of a device of another type.
func TestSyncPendingStockSdi12Identify(t *testing.T) {
	d := newDispatchJobs(t)
	historyRun(t, d.b, `INSERT INTO devices(deveui,name,type_id,user_id,chirpstack_app_id,created_at,updated_at) VALUES('A840410000000009','Probe','DRAGINO_SDI12',1,'synthetic-sensors','a','a')`)
	for _, tc := range []struct{ id, device, result, problem string }{
		{"220", "a840410000000009", "SUCCESS", "null"},
		{"221", "not-an-eui", "FAILED", `"Invalid SDI-12 Identify device identity"`},
		// Not an SDI-12 device (edge/DELTAS.md).
		{"222", "A840410000000001", "", ""},
	} {
		published := stockPoll(d.cycleRig, `{"commandId":`+tc.id+`,"commandType":"SET_SDI12_IDENTIFY","eventUuid":"e`+tc.id+`","payload":{"deviceEui":"`+tc.device+`"}}`)
		want := stockAckTopic + `{"commandId":` + tc.id + `,"eventUuid":"e` + tc.id + `","aggregateType":null,"aggregateKey":null,"result":"` + tc.result + `","state":"APPLIED","commandType":"SET_SDI12_IDENTIFY","appliedSyncVersion":null,"error":` + tc.problem + `}`
		stored := "0"
		if tc.result == "" {
			want, stored = stockAckTopic+jwrDB(t, d.b, pendingAck(tc.id)), "1"
			d.check("SELECT json_extract(payload_json,'$.result')||' '||json_extract(payload_json,'$.reason') FROM command_ack_outbox", "REJECTED_PERMANENT device_not_found")
		}
		if len(published) != 1 || published[0] != want {
			t.Fatal(tc.id, published)
		}
		// Only the SDI-12 device starts discovery.
		d.check("SELECT group_concat(deveui||':'||stage) FROM sdi12_identify_attempts", "A840410000000009:discovering")
		d.check("SELECT sdi12_probe_status FROM devices WHERE deveui='A840410000000009'", "pending_identify")
		d.check("SELECT count(*) FROM command_ack_outbox", stored)
		d.check("SELECT count(*) FROM applied_commands", stored)
	}
}
