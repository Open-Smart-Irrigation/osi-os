package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const boundVersion = "228367255721259569362527132733829253547"
const boundOtherEvent = "abcdef02-2345-6789-abcd-0123456789ab"

var boundInput = `{"createdAt":"2026-01-01T11:59:00.000Z","aggregateType":"DEVICE","aggregateKey":"new",` + ownerPollRaw[1:]

type boundRig struct {
	*cycleRig
	pollItem boundPoll
}

func newBoundRig(t *testing.T) *boundRig {
	t.Helper()
	o := newOwnerProbe(t, boundInput)
	o.h.b.historyExec(t, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	return &boundRig{o.h, boundPoll{o.peer, true, jwoTestParse(t, boundInput)}}
}
func (h *boundRig) run() (jsvalue.Value, error) {
	return h.b.answerBoundDelivery(h.t.Context(), h.pollItem, h.now)
}
func (h *boundRig) stop(reason string) {
	h.t.Helper()
	before := transportSnapshot(h.t, h.b, true)
	n := jwrDB(h.t, h.b, "SELECT total_changes()")
	ack, err := h.run()
	if err == nil || !strings.Contains(err.Error(), reason) || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(h.t, h.b, true)) {
		h.t.Fatalf("want stop %s, got %v %s", reason, err, rainJSON(ack))
	}
	h.check("SELECT total_changes()", n)
}
func (h *boundRig) answer(result string) jsvalue.Value {
	h.t.Helper()
	ack, err := h.run()
	if err != nil || !stationString(ack.Get("result"), result) {
		h.t.Fatalf("want %s, got %s %v", result, rainJSON(ack), err)
	}
	correlated := []string{"commandId", "eventUuid", "aggregateType", "aggregateKey", "commandType", "effectKey"}
	if ack.Get("duplicate").Bool {
		// A ledger replay (replayAck) carries the poll's commandId,
		// commandType and effectKey; the other correlation fields come only
		// from the stored owner facts.
		var detail string
		if err := h.b.db.QueryRow(`SELECT result_detail FROM applied_commands WHERE command_id='9' OR json_quote(effect_key)=?
 ORDER BY command_id<>'9',applied_at,command_id LIMIT 1`, rainJSON(h.pollItem.raw.Get("effectKey"))).Scan(&detail); err != nil {
			h.t.Fatal(err)
		}
		stored := jwoTestParse(h.t, detail)
		for _, key := range correlated[1:4] {
			if got, want := ack.Get(key), stored.Get(key); got.Kind != want.Kind || got.Kind != jsvalue.Undefined && rainJSON(got) != rainJSON(want) {
				h.t.Fatalf("replay invented %s: %s", key, rainJSON(ack))
			}
		}
		correlated = []string{"commandId", "commandType", "effectKey"}
	}
	for _, key := range correlated {
		if rainJSON(ack.Get(key)) != rainJSON(h.pollItem.raw.Get(key)) {
			h.t.Fatalf("wrong %s: %s", key, rainJSON(ack))
		}
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1")
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", rainJSON(ack))
	h.check("SELECT count(*) FROM command_ack_outbox WHERE payload_json IN ('history','other')", "2")
	return ack
}
func (h *boundRig) row(id, kind, key, result, extra string) {
	h.t.Helper()
	body := fmt.Sprintf(`{"commandId":%s,"result":%q%s}`, id, result, extra)
	_, err := h.b.db.Exec(`INSERT OR REPLACE INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail) VALUES(?,?,?,?,?,?,?)`, id, dispatchDevice, kind, key, dispatchDate, result, body)
	if err != nil {
		h.t.Fatal(err)
	}
}
func (h *boundRig) manual(id, result, extra string) {
	h.row(id, "VALVE_COMMAND", manualCloudKey, result, extra)
}
func (h *boundRig) change(from, to string) {
	h.t.Helper()
	raw := strings.ReplaceAll(boundInput, from, to)
	if raw == boundInput {
		h.t.Fatal("empty mutation", from)
	}
	h.pollItem.raw = jwoTestParse(h.t, raw)
}
func TestSyncBoundRaw(t *testing.T) {
	h := newBoundRig(t)
	for _, tc := range []struct{ from, to, want string }{
		{`"effectKey":"` + manualCloudKey + `",`, "", "missing outer key"},
		{ownerEvent, strings.ToUpper(ownerEvent), "invalid issuance"},
		{`"eventUuid":"` + ownerEvent, `"eventUuid":"` + boundOtherEvent, "unbound manual"},
		{":cloud:", ":edge:", "unbound manual"},
		{manualCloudKey, "irrigation:scheduler:1:1:2026-01-01T12:00:00.000Z", "unbound manual"},
		{dispatchDevice, strings.ToLower(dispatchDevice), "invalid device"},
		{`"commandId":9`, `"commandId":0`, "invalid command number"},
		{`"commandId":9`, `"commandId":9.1`, "invalid command number"},
		{`"commandId":9`, `"commandId":9007199254740992`, "invalid command number"},
		{`"commandId":9`, `"commandId":9,"command_id":10`, "identity alias"},
		{`"duration_seconds":300`, `"duration_seconds":0`, "guard refused"},
		{`"leasedToGateway":"` + jwrTestGateway + `",`, "", "wrong lease"},
	} {
		h.change(tc.from, tc.to)
		h.stop(tc.want)
	}
	for _, pair := range []string{`"command_id":10`, `"commandType":"CLOSE"`, `"deviceEui":"AA"`, `"devEui":"BB"`, `"effectKey":"other"`, `"event_uuid":"other"`, `"gatewayDeviceEui":"AA"`, `"leasedToGateway":"other"`, `"valve_action":"CLOSE"`} {
		h.change(`"zone_id":1`, `"zone_id":1,`+pair)
		h.stop("alias conflict")
	}
	h.change(ownerEvent, boundOtherEvent)
	h.stop("owner key mismatch")
}
func TestSyncBoundAdmission(t *testing.T) {
	h := newBoundRig(t)
	h.pollItem.trusted = false
	h.stop("untrusted poll")
	h.pollItem.trusted = true
	for _, kind := range []string{"UC512_OPEN_FOR_DURATION", wmSet, "UPSERT_JOURNAL_ENTRY", "UPSERT_ZONE", "UNCLAIM_DEVICE", "REBOOT", "not_known"} {
		h.change("VALVE_COMMAND", kind)
		why := "outside ordinary set"
		if kind == "UC512_OPEN_FOR_DURATION" {
			why = "UC512 disabled"
		}
		if kind == "UNCLAIM_DEVICE" {
			why = "station validation required"
		}
		h.stop(why)
		if _, err := h.run(); !errors.Is(err, errNotAdmitted) {
			t.Fatal(kind, err)
		}
	}
}
func TestSyncBoundPeer(t *testing.T) {
	h := newBoundRig(t)
	h.change(jwrTestGateway, "0016C001F1000002")
	h.stop("lease")
	h.pollItem.raw = jwoTestParse(t, boundInput)
	h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json='{}'")
	h.stop("link in progress")
	h.b.historyExec(t, "UPDATE sync_link_state SET link_attempt_json=NULL")
	c := boundDelivery{boundPoll: h.pollItem, now: h.now}
	if err := c.admit(); err != nil {
		t.Fatal(err)
	}
	ownerAccount(t, h.cycleRig, "43", ownerLinked)
	h.stop("poll peer changed")
	before := jwrDB(t, h.b, "SELECT total_changes()")
	err := h.b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
		_, e := c.decide(t.Context(), tx)
		return e
	})
	if !errors.Is(err, boundStop("transaction peer changed")) {
		t.Fatal(err)
	}
	h.check("SELECT total_changes()", before)
}
func TestSyncBoundOwner(t *testing.T) {
	h := newBoundRig(t)
	for _, tc := range []struct{ edit, why string }{
		{"command_type='CLOSE'", "owner type"}, {"device_eui='AA'", "owner device"}, {"effect_key='other'", "owner key"}, {"binding_hash=''", "protected"}, {"intent_hash='hash'", "protected"},
	} {
		for _, result := range []string{"IN_PROGRESS", "UNKNOWN"} {
			h.manual("9", result, "")
			h.b.historyExec(t, "UPDATE applied_commands SET "+tc.edit)
			h.stop(tc.why)
		}
	}
}
func TestSyncBoundFamilies(t *testing.T) {
	h := newBoundRig(t)
	for _, tc := range []struct{ kind, setting string }{
		{"SET_LSN50_MODE", "mode"}, {"SET_LSN50_INTERVAL", "uplink_interval"}, {"SET_LSN50_INTERRUPT_MODE", "interrupt_mode"}, {"SET_LSN50_5V_WARMUP", "5v_warmup"}, {"SET_KIWI_INTERVAL", "uplink_interval"}, {"ENABLE_KIWI_TEMP_HUMIDITY", "temperature_humidity"}, {"SET_STREGA_INTERVAL", "reporting_interval"}, {"SET_STREGA_MODEL", "model"}, {"SET_STREGA_MAGNET_MODE", "magnet_mode"},
	} {
		key := "config:" + dispatchDevice + ":" + tc.setting + ":" + boundVersion
		raw := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(boundInput, `"action":"OPEN_FOR_DURATION",`, ""), "VALVE_COMMAND", tc.kind), manualCloudKey, key)
		for _, bad := range []string{strings.Replace(key, tc.setting, "wrong", 1), key[:len(key)-1] + "8", strings.Replace(key, boundVersion, "0"+boundVersion, 1)} {
			h.pollItem.raw = jwoTestParse(t, strings.ReplaceAll(raw, key, bad))
			h.stop("unbound config")
		}
		h.pollItem.raw = jwoTestParse(t, raw)
		for _, result := range []string{"IN_PROGRESS", "UNKNOWN"} {
			h.row("9", tc.kind, key, result, "")
			h.stop("outside uncertain set")
		}
		h.row("9", tc.kind, key, "FAILED_RETRYABLE", `,"reason":"transport_pending","transportPhase":"UNKNOWN"`)
		h.stop("unsafe retry")
		h.row("9", tc.kind, key, "APPLIED", "")
		h.answer("APPLIED")
		h.b.historyExec(t, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	}
}
func TestSyncBoundValves(t *testing.T) {
	h := newBoundRig(t)
	for _, tc := range []struct{ kind, setting string }{
		{"VALVE_COMMAND", ""}, {"OPEN_FOR_DURATION", ""}, {"CLOSE", ""}, {"CANCEL_VALVE_ACTUATION", ""}, {"SET_STREGA_TIMED_ACTION", "timed_action"}, {"SET_STREGA_PARTIAL_OPENING", "partial_opening"}, {"SET_STREGA_FLUSHING", "flushing"},
	} {
		key := manualCloudKey
		raw := strings.ReplaceAll(boundInput, "VALVE_COMMAND", tc.kind)
		if tc.setting != "" {
			key = "action:" + dispatchDevice + ":" + tc.setting + ":" + ownerEvent
			raw = strings.ReplaceAll(strings.ReplaceAll(raw, manualCloudKey, key), "OPEN_FOR_DURATION", "OPEN")
			for _, bad := range []string{strings.Replace(key, tc.setting, "wrong", 1), strings.Replace(key, ownerEvent, boundOtherEvent, 1)} {
				h.pollItem.raw = jwoTestParse(t, strings.ReplaceAll(raw, key, bad))
				h.stop("unbound action")
			}
		}
		h.pollItem.raw = jwoTestParse(t, raw)
		for _, result := range []string{"IN_PROGRESS", "UNKNOWN"} {
			h.row("9", tc.kind, key, result, "")
			h.answer("FAILED_RETRYABLE")
			h.b.historyExec(t, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
		}
	}
}

func TestSyncBoundResults(t *testing.T) {
	h := newBoundRig(t)
	for _, result := range []string{"APPLIED", "CONFLICT", "EXPIRED", "REJECTED_PERMANENT", "NACKED"} {
		h.manual("9", result, "")
		h.answer(result)
		// A replayed answer has no issuance unless the owner stored one, so
		// it stays a foreign pending answer to a changed owner until the ACK
		// flush delivers it (TestSyncBoundRecoveredDetail).
		h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='9' AND delivered_at IS NULL")
	}
	for _, result := range []string{"", "ACKED", "FAILED", "applied"} {
		h.manual("9", result, "")
		h.stop("result not replayable")
	}
	for _, extra := range []string{"", `,"reason":"other","transportPhase":"UNKNOWN"`, `,"reason":"transport_pending","transportPhase":"ACCEPTED"`} {
		h.manual("9", "FAILED_RETRYABLE", extra)
		h.stop("unsafe retry")
	}
	h.manual("9", "NACKED", "")
	h.b.historyExec(t, "UPDATE applied_commands SET applied_at='2025-12-01T00:00:00Z'")
	h.stop("terminal chronology")
}

// TestSyncBoundReplayProjection pins replayAck (osi-command-ledger/
// index.js:186-199 at de8abaa0) byte for byte on the ordinary bound path:
// a complete exact answer verbatim, anything else the stored facts with the
// poll's numeric commandId in place and the replay fields appended in
// replayAck's order, and nothing the owner did not store.
func TestSyncBoundReplayProjection(t *testing.T) {
	h := newBoundRig(t)
	k, d := manualCloudKey, dispatchDate
	for _, tc := range []struct{ id, detail, want string }{
		// Complete exact: verbatim, stored string commandId and duplicate:false kept.
		{"9", `{"commandId":"9","status":"ACKED","result":"APPLIED","duplicate":false,"note":1}`,
			`{"commandId":"9","status":"ACKED","result":"APPLIED","duplicate":false,"note":1}`},
		// Incomplete exact: string commandId becomes the delivery number in
		// place; falsy commandType and appliedAt are replaced in place. (An
		// empty-string commandType is refused earlier by the alias fence.)
		{"9", `{"commandId":"9","appliedAt":"","result":"APPLIED","commandType":null,"reason":"x"}`,
			`{"commandId":9,"appliedAt":"` + d + `","result":"APPLIED","commandType":"VALVE_COMMAND","reason":"x","effectKey":"` + k + `","status":"ACKED","duplicate":true}`},
		{"9", `{"commandId":9,"status":"ACKED","result":"APPLIED"}`,
			`{"commandId":9,"status":"ACKED","result":"APPLIED","commandType":"VALVE_COMMAND","effectKey":"` + k + `","appliedAt":"` + d + `","duplicate":true}`},
		// Cross ID: even a complete owner answer gets the overlay; stored
		// null correlation stays null and is not invented.
		{"2", `{"commandId":2,"status":"ACKED","result":"APPLIED","duplicate":false,"eventUuid":null}`,
			`{"commandId":9,"status":"ACKED","result":"APPLIED","duplicate":true,"eventUuid":null,"commandType":"VALVE_COMMAND","effectKey":"` + k + `","appliedAt":"` + d + `"}`},
		{"2", `{"commandId":"2","result":"NACKED","reason":"r"}`,
			`{"commandId":9,"result":"NACKED","reason":"r","commandType":"VALVE_COMMAND","effectKey":"` + k + `","appliedAt":"` + d + `","status":"NACKED","duplicate":true}`},
	} {
		historyRun(t, h.b, "DELETE FROM applied_commands", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
		result := jwoTestParse(t, tc.detail).Get("result").MustString()
		if _, err := h.b.db.Exec(`INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail) VALUES(?,?,?,?,?,?,?)`, tc.id, dispatchDevice, "VALVE_COMMAND", k, d, result, tc.detail); err != nil {
			t.Fatal(err)
		}
		ack, err := h.run()
		if err != nil || rainJSON(ack) != tc.want {
			t.Fatalf("%s\ngot  %s %v\nwant %s", tc.detail, rainJSON(ack), err, tc.want)
		}
		h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", tc.want)
		h.check("SELECT count(*) FROM applied_commands", "1")
		h.check("SELECT result_detail FROM applied_commands", tc.detail)
	}
	// 0.9 refuses a delivery ID that is not a positive safe integer
	// (deliveryCommandId, index.js:43-49); the string form is not admitted.
	historyRun(t, h.b, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	saved := h.pollItem.raw
	h.change(`"commandId":9`, `"commandId":"9"`)
	h.stop("invalid command number")
	h.pollItem.raw = saved
}

func TestSyncBoundDetail(t *testing.T) {
	h := newBoundRig(t)
	for _, extra := range []string{`,"eventUuid":"other"`, `,"effectKey":"other"`, `,"deviceEui":"other"`, `,"commandType":"CLOSE"`, `,"command_id":8`} {
		h.manual("9", "APPLIED", extra)
		h.stop("terminal detail conflict")
	}
	for _, body := range []string{`{"commandId":null,"result":"APPLIED"}`, `{"commandId":9,"result":null}`, `{"commandId":8,"result":"APPLIED"}`, `{"result":"APPLIED"}`, `{"commandId":9,"result":"CONFLICT"}`, `{"commandId":9}`, "null", "{"} {
		h.b.historyExec(t, "UPDATE applied_commands SET result_detail='"+body+"'")
		h.stop("terminal detail")
	}
}
func TestSyncBoundPending(t *testing.T) {
	h := newBoundRig(t)
	own := `{"commandId":9,"eventUuid":"` + ownerEvent + `","effectKey":"` + manualCloudKey + `"}`
	for _, body := range []string{strings.Replace(own, ownerEvent, boundOtherEvent, 1), strings.Replace(own, manualCloudKey, "foreign", 1), strings.Replace(own, ":9", ":8", 1), "{"} {
		h.queueAck("9", own, 1)
		h.queueAck("9", body, 2)
		h.stop("pending answer")
		h.manual("9", "APPLIED", "")
		h.stop("pending answer")
		h.b.historyExec(t, "DELETE FROM applied_commands")
		h.now = h.now.Add(time.Hour)
		h.stop("pending answer")
		h.manual("2", "NACKED", "")
		h.stop("pending answer")
		historyRun(t, h.b, "DELETE FROM applied_commands", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
		h.manual("9", "IN_PROGRESS", "")
	}
	h.manual("9", "APPLIED", "")
	h.queueAck("9", jwrDB(t, h.b, "SELECT result_detail FROM applied_commands"), 1)
	h.queueAck("9", own, 1)
	h.answer("APPLIED")
}
func TestSyncBoundEffects(t *testing.T) {
	h := newBoundRig(t)
	h.b.historyExec(t, "DELETE FROM applied_commands")
	h.now = h.now.Add(time.Hour)
	h.manual("2", "APPLIED", `,"command_id":2,"aggregateType":"old","aggregateKey":"old","aggregate_type":"old","aggregate_key":"old"`)
	for _, tc := range []struct{ edit, why string }{
		{"command_type='CLOSE'", "owner type"}, {"device_eui='AA'", "owner device"}, {"intent_hash='x'", "protected"},
		{"result='IN_PROGRESS'", "result not replayable"}, {"result='UNKNOWN'", "result not replayable"},
		{"applied_at='2025-01-01T00:00:00Z'", "terminal chronology"},
		{`result_detail='{"commandId":3,"command_id":2,"result":"APPLIED"}'`, "terminal detail conflict"},
		{`result_detail='{"commandId":3,"result":"APPLIED","eventUuid":"foreign"}'`, "terminal detail conflict"},
		{`result='CONFLICT',result_detail='{"commandId":3,"result":"CONFLICT"}'`, "owners disagree"},
	} {
		h.manual("3", "APPLIED", "")
		h.b.historyExec(t, "UPDATE applied_commands SET "+tc.edit+" WHERE command_id='3'")
		h.stop(tc.why)
	}
	h.manual("3", "APPLIED", `,"reason":"other"`)
	// replayAck(row, 9, false) (osi-command-ledger/index.js:191-199): the
	// first owner's facts, source aliases included, with the replay fields.
	ack := h.answer("APPLIED")
	if want := `{"commandId":9,"result":"APPLIED","command_id":2,"aggregateType":"old","aggregateKey":"old","aggregate_type":"old","aggregate_key":"old","commandType":"VALVE_COMMAND","effectKey":"` + manualCloudKey + `","appliedAt":"` + dispatchDate + `","status":"ACKED","duplicate":true}`; rainJSON(ack) != want {
		t.Fatal(rainJSON(ack))
	}
	h.check("SELECT count(*) FROM applied_commands WHERE command_id='9'", "0")
	// Until the flush delivers it, that issuance-free answer is foreign to a
	// new owner of the same ID.
	h.manual("9", "CONFLICT", "")
	h.stop("foreign pending answer")
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='9' AND delivered_at IS NULL")
	h.answer("CONFLICT")
}
func (h *boundRig) stopReserved() {
	h.t.Helper()
	var messages bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&messages)
	defer log.SetOutput(saved)
	const reason = "valve expectation without ledger owner"
	h.stop(reason)
	if !strings.Contains(messages.String(), "stopped: "+reason) {
		h.t.Fatal("missing local reason", messages.String())
	}
}

func TestSyncBoundExpectationLookup(t *testing.T) {
	h := newBoundRig(t)
	h.b.historyExec(t, "DELETE FROM applied_commands")
	h.b.historyExec(t, "UPDATE valve_actuation_expectations SET command_id='8'")
	h.stop("fresh delivery")
	h.b.historyExec(t, "UPDATE valve_actuation_expectations SET command_id='9', device_eui='A840410000000002'")
	h.stop("fresh delivery")
	h.b.historyExec(t, "UPDATE valve_actuation_expectations SET device_eui=lower('"+dispatchDevice+"'), effect_key=NULL, transport_json=NULL")
	h.stopReserved()

	// A configuration command with the same number and device skips this lookup.
	raw := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(boundInput, `"action":"OPEN_FOR_DURATION",`, ""), "VALVE_COMMAND", "SET_LSN50_MODE"), manualCloudKey, "config:"+dispatchDevice+":mode:"+boundVersion)
	h.pollItem.raw = jwoTestParse(t, raw)
	h.stop("fresh delivery")

	h.pollItem.raw = jwoTestParse(t, boundInput)
	h.now = h.now.Add(time.Hour)
	h.b.historyExec(t, "CREATE TEMP VIEW valve_actuation_expectations AS SELECT 1 AS rowid, '9' AS command_id")
	h.stop("no such column")
}

func TestSyncBoundExpiry(t *testing.T) {
	h := newBoundRig(t)
	h.b.historyExec(t, "DELETE FROM applied_commands")
	h.answer("FAILED_RETRYABLE")
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	h.b.historyExec(t, "DELETE FROM valve_actuation_expectations WHERE expectation_id='reservation'")
	if _, err := h.run(); !errors.Is(err, errBoundMiss) || errors.Is(err, errNotAdmitted) {
		t.Fatal(err)
	}
	h.stop("fresh delivery")
	h.now = h.now.Add(time.Hour)
	h.change(ownerExpiry, "invalid")
	h.answer("REJECTED_PERMANENT")
	h.check("SELECT json_extract(result_detail,'$.reason') FROM applied_commands WHERE command_id='9'", "invalid_expires_at")
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	h.change("VALVE_COMMAND", "CLOSE")
	h.stop("fresh delivery")
	h.pollItem.raw = jwoTestParse(t, boundInput)
	h.answer("EXPIRED")
	h.check("SELECT count(*) FROM applied_commands WHERE result='EXPIRED' AND command_id='9'", "1")
	h.answer("EXPIRED")
}

// A stored answer comes before the expiry: by command ID, then by effect key.
// An expiry that is not text is no exception.
func TestSyncBoundOrder(t *testing.T) {
	for _, expiry := range []string{`"bad"`, `[]`, `{"toString":null}`} {
		h := newBoundRig(t)
		h.change(`"expires_at":"`+ownerExpiry+`"`, `"expires_at":`+expiry)
		h.manual("9", "NACKED", "")
		h.answer("NACKED")
		historyRun(t, h.b, "DELETE FROM applied_commands", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
		h.manual("2", "APPLIED", "")
		if ack := h.answer("APPLIED"); !ack.Get("duplicate").Bool {
			t.Fatal(expiry, rainJSON(ack))
		}
		h.check("SELECT group_concat(command_id) FROM applied_commands", "2")
		// Without one the delivery is refused.
		historyRun(t, h.b, "DELETE FROM applied_commands", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "DELETE FROM valve_actuation_expectations")
		if ack := h.answer("REJECTED_PERMANENT"); !stationString(ack.Get("reason"), "invalid_expires_at") {
			t.Fatal(expiry, rainJSON(ack))
		}
	}
}

func TestSyncBoundUncertain(t *testing.T) {
	h := newBoundRig(t)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	for _, tc := range []struct{ edit, diagnostic string }{
		{"UPDATE valve_actuation_expectations SET observed_open_at='then'", "contradictory or observed"},
		{"UPDATE valve_actuation_expectations SET commanded_duration_seconds=120", "duration missing or rounded"},
		{"UPDATE applied_commands SET applied_at='2026-01-01T12:04:00Z'", "outside delivery window"},
		{"UPDATE applied_commands SET applied_at='2026-01-01T11:58:30Z'", "outside delivery window"},
		{"UPDATE applied_commands SET applied_at='2026-01-01T11:57:00Z'", "reservation chronology"},
		{"UPDATE applied_commands SET applied_at='bad'", "invalid time"},
		{"UPDATE applied_commands SET originator='local'", "actor differ"},
		{"UPDATE valve_actuation_expectations SET zone_id=2", "expectation zone mismatch"},
		{"UPDATE valve_actuation_expectations SET transport_json='{}'", "stored expiry differs"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"explicit_expiry_at":{"toString":null}}'`, "stored expiry differs"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"accepted":1,"phase":"enqueue_rejected"}'`, "acceptance evidence"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"accepted":false,"queue_id":"","phase":"enqueue_rejected"}'`, "acceptance evidence"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"accepted_at":0,"phase":"enqueue_rejected"}'`, "acceptance evidence"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"accepted":true,"phase":"enqueue_rejected"}'`, "acceptance evidence"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"phase":1}'`, "non-string phase"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"phase":"INTENT"}'`, "unresolved transport phase"},
		{`UPDATE valve_actuation_expectations SET transport_json='{"phase":"enqueue_rejected","accepted":false}'`, "pre-acceptance rejections only"},
		{"UPDATE valve_actuation_expectations SET transport_json='{'", "unreadable transport"},
		{"UPDATE valve_actuation_expectations SET transport_json=NULL", "no transport record yet"},
		{"DELETE FROM valve_actuation_expectations", "missing expectation"},
	} {
		historyRun(t, h.b, "DELETE FROM command_ack_outbox", "DELETE FROM applied_commands", "DELETE FROM valve_actuation_expectations")
		seedOwner(t, h.cycleRig)
		historyRun(t, h.b, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", tc.edit)
		h.pollItem.raw = jwoTestParse(t, boundInput)
		if tc.diagnostic == "duration missing or rounded" {
			h.change(":300", ":90")
		}
		before := transportSnapshot(t, h.b, false)
		buf.Reset()
		ack := h.answer("FAILED_RETRYABLE")
		if !strings.Contains(buf.String(), tc.diagnostic) || !stationString(ack.Get("reason"), "transport_pending") || !stationString(ack.Get("transportPhase"), "UNKNOWN") {
			t.Fatal(tc, buf.String(), rainJSON(ack))
		}
		h.check("SELECT result_detail FROM applied_commands WHERE result='FAILED_RETRYABLE' AND last_error='transport_pending'", rainJSON(ack))
		// Recovery answers even with bad chronology. Redelivery now sees a terminal row.
		if tc.diagnostic == "invalid time" && ack.Get("appliedAt").Kind != jsvalue.Null {
			t.Fatal("invalid appliedAt escaped", rainJSON(ack))
		}
		if tc.diagnostic == "reservation chronology" && !stationString(ack.Get("appliedAt"), "2026-01-01T11:57:00Z") {
			t.Fatal("valid reservation timestamp lost")
		}
		if tc.diagnostic == "reservation chronology" || tc.diagnostic == "invalid time" {
			h.stop("terminal chronology")
		} else if got := h.answer("FAILED_RETRYABLE"); rainJSON(got) != rainJSON(ack) {
			t.Fatal("recovery not stable", rainJSON(got))
		}
		if !reflect.DeepEqual(before, transportSnapshot(t, h.b, false)) {
			t.Fatal("changed physical attempt")
		}
	}
	h.manual("9", "IN_PROGRESS", "")
	h.b.historyExec(t, "DROP TABLE valve_actuation_expectations")
	buf.Reset()
	h.answer("FAILED_RETRYABLE")
	if !strings.Contains(buf.String(), "missing expectation table") {
		t.Fatal(buf.String())
	}
}

func TestSyncBoundRollback(t *testing.T) {
	h := newBoundRig(t)
	historyRun(t, h.b, "CREATE TEMP TABLE bound_parent(id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE bound_child(id INTEGER REFERENCES bound_parent(id) DEFERRABLE INITIALLY DEFERRED)")
	for _, tc := range []struct{ trigger, why string }{
		{"BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(IGNORE); END", "queue postcondition"},
		{"BEFORE UPDATE ON applied_commands BEGIN SELECT RAISE(IGNORE); END", "owner write count"},
		{"BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'queue fault'); END", "queue fault"},
		{"AFTER INSERT ON command_ack_outbox BEGIN INSERT INTO bound_child VALUES(1); END", "FOREIGN KEY"},
	} {
		for _, result := range []string{"IN_PROGRESS", "UNKNOWN"} {
			h.manual("9", result, "")
			h.b.historyExec(t, "CREATE TEMP TRIGGER bound_fault "+tc.trigger)
			before := transportSnapshot(t, h.b, true)
			ack, err := h.run()
			if err == nil || !strings.Contains(err.Error(), tc.why) || ack.Kind != jsvalue.Null || !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
				t.Fatal(tc, err, rainJSON(ack))
			}
			h.b.historyExec(t, "DROP TRIGGER bound_fault")
		}
	}
	h.answer("FAILED_RETRYABLE")
}

func TestSyncBoundLookup(t *testing.T) {
	h := newBoundRig(t)
	for _, table := range []string{
		"valve_actuation_expectations", "command_ack_outbox", "applied_commands",
	} {
		h.b.historyExec(t, "CREATE TEMP VIEW "+table+" AS SELECT 1 AS rowid, 1 AS command_id, NULL AS delivered_at")
		h.stop("no such column")
		h.b.historyExec(t, "DROP VIEW temp."+table)
	}
}
func TestSyncBoundConcurrent(t *testing.T) {
	h := newBoundRig(t)
	before := transportSnapshot(t, h.b, false)
	type answer struct {
		ack jsvalue.Value
		err error
	}
	results := make(chan answer, 2)
	start := make(chan struct{})
	ctx := t.Context()
	for range 2 {
		go func() {
			<-start
			ack, err := h.b.answerBoundDelivery(ctx, h.pollItem, h.now)
			results <- answer{ack, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || !stationString(a.ack.Get("result"), "FAILED_RETRYABLE") || rainJSON(a.ack) != rainJSON(b.ack) {
		t.Fatal(a.err, b.err, rainJSON(a.ack), rainJSON(b.ack))
	}
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "1")
	h.check("SELECT result_detail FROM applied_commands", rainJSON(a.ack))
	if !reflect.DeepEqual(before, transportSnapshot(t, h.b, false)) {
		t.Fatal("changed attempt or unrelated row")
	}
	h.change(ownerEvent, boundOtherEvent)
	h.stop("owner key mismatch")
}

func TestSyncBoundDisconnected(t *testing.T) {
	h := newBoundRig(t)
	before := transportSnapshot(t, h.b, true)
	h.b.db.recordSyncStartupHealth(t.Context(), "fixture", "wal")
	h.state()
	poll := h.poll(cycleAnswer(200, "["+boundInput+"]"))
	if len(poll.normal) != 1 {
		t.Fatal("missing ordinary fixture")
	}
	if err := h.b.dispatchCommands(t.Context(), poll, h.commandClock); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
		t.Fatal("implicit startup, HTTP or poll caller")
	}
	f := newForceRig(t)
	f.runForce(f.admin, 200, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return cycleReply(200, `{"commands":[`+boundInput+`]}`), nil
		}
		return forceOK(r)
	})
	if len(f.commands) != 1 {
		t.Fatal("force poll missing")
	}
	f.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9'", "0")
	f.check("SELECT count(*) FROM applied_commands WHERE command_id='9'", "0")
}

func TestSyncBoundActor(t *testing.T) {
	h := newBoundRig(t)
	first := h.answer("FAILED_RETRYABLE")
	h.manual("9", "IN_PROGRESS", "")
	h.b.historyExec(t, "UPDATE applied_commands SET originator='local-only'")
	if second := h.answer("FAILED_RETRYABLE"); rainJSON(first) != rainJSON(second) {
		t.Fatal("actor changed answer")
	}
}

func TestSyncBoundChronology(t *testing.T) {
	h := newBoundRig(t)
	ownerAccount(t, h.cycleRig, "42", "2026-01-01T12:01:00Z")
	h.pollItem.peer = h.poll(cycleAnswer(200, "["+boundInput+"]")).peer
	h.answer("FAILED_RETRYABLE")
	h.stop("terminal chronology")
}

func TestSyncBoundDiagnosticFault(t *testing.T) {
	h := newBoundRig(t)
	before := transportSnapshot(t, h.b, true)
	h.b.historyExec(t, `CREATE TEMP VIEW valve_actuation_expectations AS
 SELECT device_eui,effect_key,zone_id,created_at,commanded_at,commanded_duration_seconds,
 observed_open_at,observed_close_at,cancel_reason,reconciliation_state,transport_json,command_id FROM main.valve_actuation_expectations
 UNION ALL SELECT '','','', '', '',0,NULL,NULL,NULL,'',abs(-9223372036854775808),'9'`)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	ack, err := h.run()
	if err == nil || !strings.Contains(err.Error(), "integer overflow") || ack.Kind != jsvalue.Null || !strings.Contains(buf.String(), "missing or non-string phase") {
		t.Fatal(err, buf.String())
	}
	h.b.historyExec(t, "DROP VIEW temp.valve_actuation_expectations")
	if !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) {
		t.Fatal("partial read committed")
	}
}

func TestSyncBoundPendingPriority(t *testing.T) {
	h := newBoundRig(t)
	h.manual("9", "IN_PROGRESS", "")
	h.queueAck("9", jwrDB(t, h.b, "SELECT result_detail FROM applied_commands"), 1)
	h.stop("foreign pending answer")
	h.queueAck("9", `{"commandId":9,"result":"NACKED"}`, 1)
	h.stop("multiple foreign answers")
	h.b.historyExec(t, "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	h.manual("9", "NACKED", `,"eventUuid":"foreign"`)
	h.queueAck("9", jwrDB(t, h.b, "SELECT result_detail FROM applied_commands"), 1)
	h.stop("terminal detail conflict")
}

func TestSyncBoundRecoveryContext(t *testing.T) {
	h := newBoundRig(t)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	h.change(`"zone_id":1,`, "")
	h.answer("FAILED_RETRYABLE")
	if !strings.Contains(buf.String(), "delivery zone absent") {
		t.Fatal(buf.String())
	}
	h.manual("9", "IN_PROGRESS", "")
	h.pollItem.raw = jwoTestParse(t, boundInput)
	h.b.historyExec(t, "UPDATE devices SET gateway_device_eui=NULL WHERE deveui='"+dispatchDevice+"'")
	buf.Reset()
	h.answer("FAILED_RETRYABLE")
	if !strings.Contains(buf.String(), "valve no longer linked") {
		t.Fatal(buf.String())
	}
}

func TestSyncBoundKeyAlone(t *testing.T) {
	h := newBoundRig(t)
	h.b.historyExec(t, "DELETE FROM applied_commands")
	h.manual("2", "IN_PROGRESS", "")
	h.now = h.now.Add(time.Hour)
	h.stop("result not replayable")
	h.manual("2", "APPLIED", `,"commandType":"VALVE_COMMAND","effectKey":"`+manualCloudKey+`"`)
	h.b.historyExec(t, "UPDATE applied_commands SET effect_key='unrelated'")
	h.answer("FAILED_RETRYABLE")
	historyRun(t, h.b, "DELETE FROM applied_commands WHERE command_id='9'", "DELETE FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL")
	h.b.historyExec(t, "DELETE FROM valve_actuation_expectations WHERE expectation_id='reservation'")
	h.answer("EXPIRED")
}

func TestSyncBoundConcurrentRefusal(t *testing.T) {
	h := newBoundRig(t)
	h.queueAck("9", `{"commandId":9,"eventUuid":"foreign"}`, 1)
	before := transportSnapshot(t, h.b, true)
	changes := historyPreferenceChangeCount(t, h.b)
	ready := make(chan struct{})
	errs := make(chan error, 2)
	ctx := t.Context()
	for range 2 {
		go func() {
			<-ready
			ack, err := h.b.answerBoundDelivery(ctx, h.pollItem, h.now)
			if ack.Kind != jsvalue.Null {
				err = errors.New("exposed candidate")
			}
			errs <- err
		}()
	}
	close(ready)
	for range 2 {
		if err := <-errs; !errors.Is(err, boundStop("foreign pending answer")) {
			t.Error(err)
		}
	}
	if !reflect.DeepEqual(before, transportSnapshot(t, h.b, true)) || changes != historyPreferenceChangeCount(t, h.b) {
		t.Fatal("mutated on refusal")
	}
}

// Recovery shape from osi-command-ledger/index.js:245-260, including the
// null correlation fields also emitted by the offline recovery helper.
func TestSyncBoundRecoveredDetail(t *testing.T) {
	h := newBoundRig(t)
	const detail = `{"commandId":9,"eventUuid":null,"aggregateType":null,"aggregateKey":null,"commandType":"VALVE_COMMAND","effectKey":"` + manualCloudKey + `","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"` + dispatchDate + `","appliedSyncVersion":null,"duplicate":false,"reason":"transport_pending","detail":"STREGA transport owner is unresolved","transportPhase":"UNKNOWN"}`
	h.b.historyExec(t, "UPDATE applied_commands SET result='FAILED_RETRYABLE',result_detail='"+detail+"' WHERE command_id='9'")
	h.queueAck("9", detail, 1)
	// A complete stored answer is replayed exactly, nulls included, as
	// replayAck does for the exact delivery (index.js:186-190).
	ack, err := h.run()
	if err != nil || rainJSON(ack) != detail {
		t.Fatal(rainJSON(ack), err)
	}
	h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", detail)
	h.check("SELECT result_detail FROM applied_commands WHERE command_id='9'", detail)
	h.manual("9", "APPLIED", `,"commandType":null,"effectKey":null,"deviceEui":null,"event_uuid":null,"effect_key":null,"command_type":null,"device_eui":null`)
	// The queued stored answer carries no issuance, so once the owner's
	// detail changes it is a foreign pending answer: the delivery stops
	// until the ACK flush has delivered it.
	h.stop("foreign pending answer")
	historyRun(t, h.b, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='9' AND delivered_at IS NULL")
	// Incomplete facts: replayAck fills only commandType, effectKey and
	// appliedAt from the row and leaves the other stored nulls as they are.
	ack = h.answer("APPLIED")
	if want := `{"commandId":9,"result":"APPLIED","commandType":"VALVE_COMMAND","effectKey":"` + manualCloudKey + `","deviceEui":null,"event_uuid":null,"effect_key":null,"command_type":null,"device_eui":null,"appliedAt":"` + dispatchDate + `","status":"ACKED","duplicate":true}`; rainJSON(ack) != want {
		t.Fatal(rainJSON(ack))
	}
	h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='2026-01-01T12:01:00.000Z' WHERE command_id='9' AND delivered_at IS NULL")
	h.manual("9", "APPLIED", `,"eventUuid":null,"event_uuid":"foreign"`)
	h.stop("terminal detail conflict")
}

func TestSyncBoundExpiryPrecision(t *testing.T) {
	h := newBoundRig(t)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	for _, tc := range []struct {
		expiry   string
		mismatch bool
	}{
		{"2026-01-01T12:04:00.000987654Z", false},
		{"2026-01-01T12:04:00.001000000Z", true},
	} {
		h.change(ownerExpiry, tc.expiry)
		h.manual("9", "IN_PROGRESS", "")
		buf.Reset()
		h.answer("FAILED_RETRYABLE")
		if strings.Contains(buf.String(), "stored expiry differs") != tc.mismatch || !strings.Contains(buf.String(), "non-string phase") {
			t.Fatal(tc, buf.String())
		}
	}
	// The payload's expiry is compared, not the delivery's rounded one.
	for _, tc := range []struct {
		field    string
		mismatch bool
	}{{`"expiresAt":"`, false}, {`"expires_at":"`, true}} {
		h.change(tc.field+ownerExpiry, tc.field+"2026-01-01T12:04:00.001Z")
		h.manual("9", "IN_PROGRESS", "")
		buf.Reset()
		h.answer("FAILED_RETRYABLE")
		if strings.Contains(buf.String(), "stored expiry differs") != tc.mismatch {
			t.Fatal(tc, buf.String())
		}
	}
}

// dispatch.js:1310-1313 writes a string ID. live-transport.js:330-341
// settles that marker before the separate FAILED acknowledgement is queued.
const boundUnknownDetail = `{"commandId":"9","commandType":"OPEN_FOR_DURATION","status":"UNKNOWN","result":"UNKNOWN","duplicate":false,"reason":"transport_pending","transportPhase":"UNKNOWN","error":"timeout"}`

func newBoundUnknown(t *testing.T) *boundRig {
	t.Helper()
	h := newBoundRig(t)
	h.change("VALVE_COMMAND", "OPEN_FOR_DURATION")
	h.b.historyExec(t, `UPDATE applied_commands SET command_type='OPEN_FOR_DURATION',result='UNKNOWN',result_detail='`+boundUnknownDetail+`',last_error='timeout' WHERE command_id='9'`)
	h.b.historyExec(t, `UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,'$.phase','UNKNOWN','$.error','timeout') WHERE expectation_id='reservation'`)
	return h
}

func TestSyncBoundUnknown(t *testing.T) {
	for _, pending := range []bool{false, true} {
		h := newBoundUnknown(t)
		if pending {
			h.queueAck("9", `{"commandId":9,"eventUuid":"`+ownerEvent+`","effectKey":"`+manualCloudKey+`","result":"FAILED_RETRYABLE"}`, 1)
		}
		before := transportSnapshot(t, h.b, false)
		ack := h.answer("FAILED_RETRYABLE")
		if !stationString(ack.Get("reason"), "transport_pending") || !stationString(ack.Get("transportPhase"), "UNKNOWN") || !stationString(ack.Get("appliedAt"), dispatchDate) {
			t.Fatal(rainJSON(ack))
		}
		h.check(`SELECT result_detail FROM applied_commands WHERE command_id='9' AND result='FAILED_RETRYABLE' AND last_error='transport_pending'
 AND applied_at='`+dispatchDate+`' AND command_type='OPEN_FOR_DURATION' AND device_eui='`+dispatchDevice+`' AND effect_key='`+manualCloudKey+`' AND originator='`+grantAdmin+`'`, rainJSON(ack))
		if got := h.answer("FAILED_RETRYABLE"); rainJSON(got) != rainJSON(ack) || !reflect.DeepEqual(before, transportSnapshot(t, h.b, false)) {
			t.Fatal("redelivery changed answer or physical attempt", rainJSON(got))
		}
	}
}

func TestSyncBoundUnknownPending(t *testing.T) {
	// The normalized failure ACK (osi-command-ledger/index.js:924-938)
	// has no effectKey. Even identical UNKNOWN detail is not a terminal ACK.
	for _, body := range []string{
		`{"commandId":9,"eventUuid":"` + ownerEvent + `","aggregateType":"DEVICE","aggregateKey":"new","commandType":"OPEN_FOR_DURATION","status":"FAILED_RETRYABLE","result":"FAILED_RETRYABLE","appliedAt":"` + dispatchDate + `","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":"timeout","detail":"timeout"}`,
		boundUnknownDetail,
	} {
		h := newBoundUnknown(t)
		h.queueAck("9", body, 1)
		h.stop("foreign pending answer")
		h.b.historyExec(t, "UPDATE command_ack_outbox SET delivered_at='"+dispatchDate+"' WHERE command_id='9' AND delivered_at IS NULL")
		ack := h.answer("FAILED_RETRYABLE")
		if !stationString(ack.Get("reason"), "transport_pending") || !stationString(ack.Get("transportPhase"), "UNKNOWN") {
			t.Fatal(rainJSON(ack))
		}
		h.check("SELECT payload_json FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NOT NULL AND payload_json!='history'", body)
	}
}

func TestSyncBoundUnknownStaleResult(t *testing.T) {
	h := newBoundUnknown(t)
	c := boundDelivery{boundPoll: h.pollItem, now: h.now}
	if err := c.admit(); err != nil {
		t.Fatal(err)
	}
	// Simulate a stale read inside the fixture. Both states are recoverable,
	// but the UPDATE must match exactly the state we read.
	err := h.b.db.withImmediateTx(t.Context(), func(tx *farmConn) error {
		var o boundOwner
		if err := o.scan(tx.QueryRowContext(t.Context(), boundColumns+"command_id=?", c.id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(t.Context(), "UPDATE applied_commands SET result='IN_PROGRESS' WHERE command_id='9'"); err != nil {
			return err
		}
		ack, err := c.uncertain(t.Context(), tx, o)
		if ack.Kind != jsvalue.Null {
			return errors.New("stale recovery returned an answer")
		}
		return err
	})
	if !errors.Is(err, boundStop("owner write count")) {
		t.Fatal("stale recovery", err)
	}
	h.check("SELECT result FROM applied_commands WHERE command_id='9'", "UNKNOWN")
	h.check("SELECT count(*) FROM command_ack_outbox WHERE command_id='9' AND delivered_at IS NULL", "0")
}
