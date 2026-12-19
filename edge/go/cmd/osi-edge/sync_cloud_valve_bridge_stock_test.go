package main

// Item 5 bridge parity pins against de8abaa0 (osi-valve-control
// live-transport.js liveCloudCommand, cloud-commands.js, cancel.js and
// osi-command-ledger/index.js). Every poll is a verified stock poll on a
// disposable database; the ChirpStack device service is the loopback fake
// (startStockRadio) or absent. Nothing reaches a real radio, broker or host.

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stockPollAfter polls, applies the statements between the verified poll and
// its dispatch, then dispatches as stockPoll does.
func stockPollAfter(h *cycleRig, raw string, between ...string) ([]string, error) {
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
	historyRun(h.t, h.b, between...)
	err := h.b.dispatchPolled(h.t.Context(), poll, h.commandClock)
	return published, err
}

func bridgeRaw(id, kind, result, problem, reason string) string {
	return stockAckTopic + `{"commandId":` + id + `,"eventUuid":"e` + id + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"` + kind + `","result":"` + result + `","error":` + problem + `,"reason":` + reason + `}`
}

func bridgeRetryable(id, kind, reason string) string {
	return `{"commandId":` + id + `,"eventUuid":"e` + id + `","aggregateType":null,"aggregateKey":null,"commandType":"` + kind + `","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":"` + reason + `","detail":"` + reason + `"}`
}

var flushIDPattern = regexp.MustCompile(`"flush_id":"[0-9a-f-]{36}"`)

// A transport failure answers FAILED with transportFailure's error, and the
// raw answer carries its detail object as reason (cloud-commands.js:233-234,
// push.js:1446-1450, live-transport.js:598-611,656). Queue REST Command ACK
// keeps the error text as reason (osi-command-ledger/index.js:944,996-997)
// and stores no ledger row for a retryable answer, so the same delivery
// applies again.
func TestSyncPendingStockBridgeTransportDetail(t *testing.T) {
	h := membershipRig(t, false)
	radio := startStockRadio(t)
	radio.refuse(status.Error(codes.Unavailable, "synthetic outage"), nil)
	item := `{"commandId":301,"commandType":"RESEND_VALVE_PLAN","eventUuid":"e301","payload":{"device_eui":"A840410000000001"}}`
	published := stockPoll(h, item)
	stockCalls(t, radio, []string{"get " + membershipValve, "flush " + membershipValve})
	durable := bridgeRetryable("301", "RESEND_VALVE_PLAN", "transport_uncertain")
	reason := `{"ok":false,"phase":"UNKNOWN","flush_id":"F","error":{"step":"flushDeviceQueue","code":14,"grpcStatus":"UNAVAILABLE","details":"synthetic outage","raw":{"code":14,"details":"synthetic outage","metadata":{"content-type":["application/grpc"]}}},"invalidated_queue_ids":[],"replayed":false}`
	if len(published) != 2 || flushIDPattern.ReplaceAllString(published[0], `"flush_id":"F"`) != bridgeRaw("301", "RESEND_VALVE_PLAN", "FAILED", `"transport_uncertain"`, reason) ||
		published[1] != stockAckTopic+durable {
		t.Fatal(published)
	}
	h.check(pendingAck("301"), durable)
	h.check("SELECT count(*) FROM applied_commands", "0")
	radio.refuse(nil, nil)
	published = stockPoll(h, item)
	stockCalls(t, radio, []string{"get " + membershipValve, "flush " + membershipValve})
	if len(published) != 2 || published[0] != bridgeRaw("301", "RESEND_VALVE_PLAN", "SUCCESS", "null", "null") {
		t.Fatal(published)
	}
	h.check("SELECT result FROM applied_commands WHERE command_id='301'", "APPLIED")
}

// With no ChirpStack client the bridge passes a stand-in whose every call
// rejects with chirpstack_transport_unavailable (live-transport.js:626-640).
// An ordinary cancel lets that flush failure propagate (cancel.js:330-345,
// 518-532), so the answer is FAILED with the message (:646-647) and nothing
// is marked. A cancel involving conditional irrigation flushes through the
// dispatch core, whose failure answers transport_uncertain with
// outcome=uncertain (cancel.js:310-317,539-560; cloud-commands.js:368-373).
func TestSyncPendingStockBridgeCancelUnavailable(t *testing.T) {
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const occurrence = `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,device_eui,due_at,command_id,state) VALUES('s','2026-01-02','06:00','p','A840410000000001','2026-01-02T06:00:00.000Z','open-1','SENT')`
	item := `{"commandId":310,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001"}}`
	for _, tc := range []struct {
		rows                    []string
		problem, reason, stored string
	}{
		{nil, "chirpstack_transport_unavailable", "null", "{}"},
		{[]string{stockOpenAccepted, occurrence}, "transport_uncertain", `"outcome=uncertain"`, `{"phase":"ACCEPTED","queue_id":"00000000-0000-4000-8000-000000000099"}`},
	} {
		h := membershipRig(t, false)
		t.Setenv("CHIRPSTACK_API_URL", "")
		t.Setenv("CHIRPSTACK_API_KEY", "")
		historyRun(t, h.b, append([]string{strings.Replace(editPending, ",11,", ",1,", 1)}, tc.rows...)...)
		published := stockPoll(h, item)
		raw := stockAckTopic + `{"commandId":310,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"CANCEL_VALVE_ACTUATION","result":"FAILED","error":"` + tc.problem + `","reason":` + tc.reason + `}`
		durable := strings.ReplaceAll(bridgeRetryable("310", "CANCEL_VALVE_ACTUATION", tc.problem), `"eventUuid":"e310"`, `"eventUuid":"`+event+`"`)
		if len(published) != 2 || published[0] != raw || published[1] != stockAckTopic+durable {
			t.Fatal(published)
		}
		h.check("SELECT reconciliation_state||' '||IFNULL(cancel_reason,'-')||' '||transport_json FROM valve_actuation_expectations", "PENDING_OBSERVATION - "+tc.stored)
		h.check("SELECT count(*) FROM applied_commands", "0")
	}
}

// An ordinary cloud cancel whose queue flush fails throws out of
// removeTargetDownlink (cancel.js:338-345,531); the bridge answers FAILED
// with the thrown message (live-transport.js:646-647), which toGrpcError
// builds from the status details alone (osi-chirpstack-helper/index.js:98).
// Queue REST Command ACK keeps that text as reason and makes it terminal only
// when it says "invalid" (osi-command-ledger/index.js:892-908): an
// INVALID_ARGUMENT whose details do not is retried, as any other code is.
// The expectation is untouched in every case.
func TestSyncPendingStockBridgeCancelFlushFailure(t *testing.T) {
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for i, tc := range []struct {
		err           error
		text, durable string
		row           string
	}{
		{status.Error(codes.Unavailable, "synthetic outage"), "synthetic outage", "FAILED_RETRYABLE", "none"},
		{status.Error(codes.InvalidArgument, "synthetic refusal"), "synthetic refusal", "FAILED_RETRYABLE", "none"},
		{status.Error(codes.InvalidArgument, "invalid dev_eui"), "invalid dev_eui", "REJECTED_PERMANENT", "CANCEL_VALVE_ACTUATION:REJECTED_PERMANENT:null"},
	} {
		id := strconv.Itoa(330 + i)
		item := `{"commandId":` + id + `,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001"}}`
		h := membershipRig(t, false)
		radio := startStockRadio(t)
		radio.mu.Lock()
		radio.read, radio.flush = status.Error(codes.Unavailable, "synthetic read outage"), tc.err
		radio.mu.Unlock()
		historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1))
		published := stockPoll(h, item)
		stockCalls(t, radio, []string{"get " + membershipValve, "flush " + membershipValve})
		raw := stockAckTopic + `{"commandId":` + id + `,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"appliedSyncVersion":null,"commandType":"CANCEL_VALVE_ACTUATION","result":"FAILED","error":"` + tc.text + `","reason":null}`
		ackStatus := map[string]string{"FAILED_RETRYABLE": "FAILED_RETRYABLE", "REJECTED_PERMANENT": "NACKED"}[tc.durable]
		durable := `{"commandId":` + id + `,"eventUuid":"` + event + `","aggregateType":null,"aggregateKey":null,"commandType":"CANCEL_VALVE_ACTUATION","status":"` + ackStatus + `","result":"` + tc.durable + `","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":"` + tc.text + `","detail":"` + tc.text + `"}`
		if len(published) != 2 || published[0] != raw || published[1] != stockAckTopic+durable {
			t.Fatal(published)
		}
		h.check("SELECT reconciliation_state||' '||IFNULL(cancel_reason,'-') FROM valve_actuation_expectations", "PENDING_OBSERVATION -")
		h.check("SELECT IFNULL(group_concat(command_type||':'||result||':'||IFNULL(effect_key,'null')),'none') FROM applied_commands", tc.row)
		h.check(pendingAck(id), durable)
	}
}

// The text is taken from the innermost status, so a wrapped refusal does not
// carry grpc-go's "code = InvalidArgument" into the answer; other errors keep
// their own text.
func TestChirpstackFailureText(t *testing.T) {
	inner := status.Error(codes.InvalidArgument, "synthetic refusal")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{inner, "synthetic refusal"},
		{fmt.Errorf("cancel valve: %w", inner), "synthetic refusal"},
		{fmt.Errorf("outer: %w", fmt.Errorf("middle: %w", status.Error(codes.Unavailable, "synthetic outage"))), "synthetic outage"},
		{status.Error(codes.Unavailable, ""), "rpc error: code = Unavailable desc = "},
		{errors.New("plain failure"), "plain failure"},
	} {
		if got := chirpstackFailureText(tc.err); got != tc.want {
			t.Fatalf("%v: %q", tc.err, got)
		}
	}
	if st, _ := status.FromError(fmt.Errorf("cancel valve: %w", inner)); st.Code() != codes.InvalidArgument || st.Message() == "synthetic refusal" {
		t.Fatal("status.FromError on a wrapped error is expected to keep the code and the whole text:", st)
	}
}

// The appliers' own refusals answer FAILED with the code and no reason, and
// have no effect. Schedule validation is plan.js validateScheduleInput
// (plan.js:289-316, cloud-commands.js:69-70), the settings checks are
// cloud-commands.js:297-318, the status check :247-250. Queue REST Command
// ACK makes a FAILED whose error contains "invalid" REJECTED_PERMANENT, a
// terminal answer with a ledger row that a redelivery replays; any other
// FAILED stays FAILED_RETRYABLE without one (index.js:892-908,945-947). An
// upsert carrying deleted_at skips validation and deletes idempotently
// (cloud-commands.js:69,88-89).
func TestSyncPendingStockBridgeValidation(t *testing.T) {
	h := membershipRig(t, false)
	radio := startStockRadio(t)
	const sched = `"device_eui":"A840410000000001","schedule_uuid":"11111111-2222-4333-8444-555555555555"`
	for i, tc := range []struct{ kind, payload, code string }{
		{"UPSERT_VALVE_SCHEDULE", `"device_eui":"A840410000000001"`, "device_eui and schedule_uuid are required"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"DAILY"`, "invalid_kind"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"WEEKLY","label":5,"weekdays_mask":0`, "invalid_label"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"WEEKLY","weekdays_mask":0,"start_time":"06:00","duration_minutes":20`, "invalid_weekdays"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"WEEKLY","weekdays_mask":1,"start_time":600,"duration_minutes":20`, "invalid_start_time"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"WEEKLY","weekdays_mask":1,"start_time":"6:00","duration_minutes":20`, "invalid_start_time"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"weekly","weekdays_mask":1,"start_time":"06:00","duration_minutes":1440`, "invalid_duration"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"ONCE","fire_at":"tomorrow","duration_minutes":20`, "invalid_fire_at"},
		{"UPSERT_VALVE_SCHEDULE", sched + `,"kind":"ONCE","fire_at":"2026-01-03T06:00:00Z","duration_minutes":256`, "invalid_duration"},
		{"DELETE_VALVE_SCHEDULE", `"device_eui":"A840410000000001"`, "device_eui and schedule_uuid are required"},
		{"DELETE_VALVE_SCHEDULE", sched, "not_found"},
		{"SET_VALVE_SCHEDULER_STATUS", `"device_eui":"A840410000000001","status":"PAUSED"`, "invalid_status"},
		{"UPSERT_VALVE_SETTINGS", `"device_eui":"A840410000000001","strega_generation":"GEN3"`, "invalid_generation"},
		{"UPSERT_VALVE_SETTINGS", `"device_eui":"A840410000000001","flow_rate_lpm":0`, "invalid_flow_rate"},
		{"UPSERT_VALVE_SETTINGS", `"device_eui":"A840410000000001","default_open_minutes":256`, "invalid_default_open_minutes"},
		{"RESEND_VALVE_PLAN", `"device_eui":"A840410000000099"`, "not_found"},
	} {
		id := strconv.Itoa(400 + i)
		item := `{"commandId":` + id + `,"commandType":"` + tc.kind + `","eventUuid":"e` + id + `","payload":{` + tc.payload + `}}`
		published := stockPoll(h, item)
		durable := bridgeRetryable(id, tc.kind, tc.code)
		permanent := strings.Contains(tc.code, "invalid")
		if permanent {
			durable = strings.Replace(durable, `"status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE"`, `"status":"NACKED","result":"REJECTED_PERMANENT"`, 1)
		}
		if len(published) != 2 || published[0] != bridgeRaw(id, tc.kind, "FAILED", `"`+tc.code+`"`, "null") ||
			published[1] != stockAckTopic+durable {
			t.Fatal(tc.code, published)
		}
		stored := "0"
		if permanent {
			stored = "1"
			// The terminal answer replays; nothing is applied again.
			if again := stockPoll(h, item); len(again) != 1 || again[0] != stockAckTopic+durable {
				t.Fatal(tc.code, again)
			}
		}
		h.check("SELECT count(*) FROM applied_commands WHERE command_id='"+id+"' AND result='REJECTED_PERMANENT'", stored)
	}
	stockCalls(t, radio, nil)
	h.check("SELECT count(*) FROM applied_commands WHERE result<>'REJECTED_PERMANENT'", "0")
	h.check("SELECT count(*) FROM valve_schedules", "0")
	h.check("SELECT count(*) FROM valve_schedule_pushes", "0")
	published := stockPoll(h, `{"commandId":420,"commandType":"UPSERT_VALVE_SCHEDULE","eventUuid":"e420","payload":{`+sched+`,"kind":"DAILY","deleted_at":"2026-01-02T00:00:00Z"}}`)
	if len(published) != 2 || published[0] != bridgeRaw("420", "UPSERT_VALVE_SCHEDULE", "SUCCESS", "null", "null") {
		t.Fatal(published)
	}
	stockCalls(t, radio, nil)
	h.check("SELECT result FROM applied_commands WHERE command_id='420'", "APPLIED")
}

// Replay and owner fences. Deduplicate Pending Command replays every
// unprotected ID with a ledger row, whatever its type (index.js:704-718).
// Go keeps the strict fence instead: a cancel replays only a stored cancel
// answer, and a cancel under another command's ID gets no answer (ruled
// difference). A protected row conflicts and answers nothing (:709-717). A
// change of peer between the verified poll and the dispatch stops the
// delivery unanswered. None of these repeats an effect; a genuine cancel's
// redelivery replays its own stored answer.
func TestSyncPendingStockBridgeReplayFences(t *testing.T) {
	h := membershipRig(t, false)
	historyRun(t, h.b, strings.Replace(editPending, ",11,", ",1,", 1))
	radio := startStockRadio(t)
	const event = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	upsert := `{"commandId":202,"commandType":"UPSERT_VALVE_SCHEDULE","eventUuid":"e202","payload":{"device_eui":"A840410000000001","schedule_uuid":"11111111-2222-4333-8444-555555555555","kind":"WEEKLY","weekdays_mask":1,"start_time":"06:00","duration_minutes":20}}`
	cancel := func(id string) string {
		return `{"commandId":` + id + `,"commandType":"CANCEL_VALVE_ACTUATION","eventUuid":"` + event + `","effectKey":"irrigation:manual:A840410000000001:cloud:` + event + `","leasedToGateway":"` + jwrTestGateway + `","payload":{"device_eui":"A840410000000001","expectation_id":"pending"}}`
	}
	stockPoll(h, upsert)
	radio.take()
	stored := jwrDB(t, h.b, pendingAck("202"))
	effects := "SELECT (SELECT count(*) FROM valve_schedules)||' '||(SELECT count(*) FROM valve_schedule_pushes)||' '||(SELECT group_concat(reconciliation_state) FROM valve_actuation_expectations)||' '||(SELECT count(*) FROM command_ack_outbox)"
	before := jwrDB(t, h.b, effects)

	// A cancel delivered under the upsert's ID gets no answer and cancels
	// nothing; the upsert's stored answer is not replayed for it.
	published := stockPoll(h, cancel("202"))
	stockCalls(t, radio, nil)
	if len(published) != 0 {
		t.Fatal(published)
	}
	h.check(effects, before)
	h.check(pendingAck("202"), stored)

	// Protected rows answer nothing, for a bridge kind and for a cancel.
	historyRun(t, h.b, `INSERT INTO applied_commands(command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,binding_hash)
 VALUES('230',NULL,'A840410000000001','SET_WATERMARK_CALIBRATION','APPLIED','2026-01-02T11:00:00.000Z','{}','edge','synthetic-binding')`,
		`INSERT INTO applied_commands(command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,binding_hash)
 VALUES('231',NULL,'A840410000000001','SET_WATERMARK_CALIBRATION','APPLIED','2026-01-02T11:00:00.000Z','{}','edge','synthetic-binding')`)
	for _, item := range []string{strings.Replace(upsert, `"commandId":202`, `"commandId":230`, 1), cancel("231")} {
		if published := stockPoll(h, item); len(published) != 0 {
			t.Fatal(published)
		}
	}
	stockCalls(t, radio, nil)
	h.check(effects, before)

	// The peer changes between the verified poll and the dispatch: no answer,
	// no effect, for a replay, a fresh bridge kind and a fresh cancel.
	relink := "UPDATE sync_link_state SET gateway_device_eui='0016C001F1000002' WHERE peer_node='cloud'"
	restore := "UPDATE sync_link_state SET gateway_device_eui='" + jwrTestGateway + "' WHERE peer_node='cloud'"
	for _, item := range []string{upsert, cancel("240"), strings.Replace(upsert, `"commandId":202`, `"commandId":241`, 1)} {
		published, _ := stockPollAfter(h, item, relink)
		if len(published) != 0 {
			t.Fatal(published)
		}
		historyRun(t, h.b, restore)
	}
	stockCalls(t, radio, nil)
	h.check(effects, before)
	h.check("SELECT group_concat(command_id) FROM applied_commands WHERE command_id NOT IN ('230','231')", "202")

	// A genuine cancel applies once; its redelivery replays its own stored
	// answer, with no second queue read and no second effect.
	first := stockPoll(h, cancel("250"))
	stockCalls(t, radio, []string{"get " + membershipValve})
	h.check("SELECT reconciliation_state FROM valve_actuation_expectations", "CANCELLED")
	durable := jwrDB(t, h.b, pendingAck("250"))
	h.check("SELECT command_type||' '||result||' '||IFNULL(effect_key,'null') FROM applied_commands WHERE command_id='250'", "CANCEL_VALVE_ACTUATION APPLIED null")
	if len(first) != 2 || first[1] != stockAckTopic+durable {
		t.Fatal(first)
	}
	again := stockPoll(h, cancel("250"))
	stockCalls(t, radio, nil)
	if len(again) != 1 || again[0] != stockAckTopic+durable {
		t.Fatal(again)
	}
	h.check("SELECT reconciliation_state||' '||(SELECT count(*) FROM applied_commands WHERE command_id='250') FROM valve_actuation_expectations", "CANCELLED 1")
}
