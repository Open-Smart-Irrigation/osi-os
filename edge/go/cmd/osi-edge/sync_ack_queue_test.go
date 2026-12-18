package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

func queueFixtureAck(t *testing.T, g grantFixture, v jsvalue.Value) string {
	t.Helper()
	var output []string
	a := ackQueueAdapter{now: g.b.supportReads.now, record: func(payload string) {
		if !g.b.writes.TryLock() {
			t.Fatal("recorded before unlock")
		}
		g.b.writes.Unlock()
		output = append(output, payload)
	}}
	if err := g.b.queueRecordedAck(t.Context(), v, a); err != nil {
		t.Fatal(err)
	}
	if len(output) != 1 {
		t.Fatal("expected one recorded response")
	}
	return output[0]
}

func refuseFixtureAck(t *testing.T, g grantFixture, raw string, protected bool) {
	t.Helper()
	before := historyPreferenceChangeCount(t, g.b)
	err := g.b.queueRecordedAck(t.Context(), jsvalue.Str(raw), ackQueueAdapter{now: g.b.supportReads.now, record: func(string) { t.Fatal("unexpected emission") }})
	if err == nil || protected && !errors.Is(err, errAckProtected) || historyPreferenceChangeCount(t, g.b) != before {
		t.Fatalf("refusal: %v", err)
	}
}

const queuePending = `SELECT payload_json FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL`

func TestSyncAckQueueSupport(t *testing.T) {
	g := filedSupport(t)
	cmd := jsvalue.Str(`{"commandId":"81",` + statusRequest + `,"status":"approved","appliedSyncVersion":3}`)
	first := recordSupportStatus(t, g, cmd, 1).Get("payload")
	detail := jwrDB(t, g.b, "SELECT result_detail FROM applied_commands WHERE command_id='81'")
	out := queueFixtureAck(t, g, first)
	if out != detail || out != jwrDB(t, g.b, queuePending, "81") || strings.Contains(out, "commandType") {
		t.Fatal("short detail changed", out)
	}
	jwrWant(t, supportGET(t, g, supportPath, g.admin, 200).List[0], `"approved"`, "cloud_status")
	if jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'") != "1" {
		t.Fatal("resubmission")
	}
}

func TestSyncAckQueueRejection(t *testing.T) {
	g := supportFixture(t)
	v := recordSupportStatus(t, g, jsvalue.Str(`{"commandId":42,"requestId":"absent","status":"ok"}`), 1).Get("payload")
	if jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("early marker")
	}
	out := queueFixtureAck(t, g, jsvalue.Str(rainJSON(v)))
	if out != jwrDB(t, g.b, `SELECT result_detail FROM applied_commands WHERE command_id='42' AND result='REJECTED_PERMANENT' AND device_eui='UNKNOWN'`) || out != jwrDB(t, g.b, queuePending, "42") {
		t.Fatal(out)
	}
	jwrWant(t, jwoTestParse(t, out), `"request_not_found"`, "reason")
}

func TestSyncAckQueueNormalize(t *testing.T) {
	g := supportFixture(t)
	out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":" 12 ","commandType":" unclaim_device ","eventUuid":false,"aggregateType":"DEVICE","aggregateKey":0,"status":" success ","timestamp":"then","appliedAt":"ignored","appliedSyncVersion":"4","requested_sync_version":"8","duplicate":"TrUe","error":"detail","reason":"ignored","effect_key":" eff ","devEui":" abc ","valveCleanup":{"ok":true}}`))
	if out != `{"commandId":12,"eventUuid":false,"aggregateType":"DEVICE","aggregateKey":0,"commandType":"UNCLAIM_DEVICE","status":"ACKED","result":"APPLIED","appliedAt":"then","requestedSyncVersion":8,"appliedSyncVersion":4,"duplicate":true,"reason":"detail","detail":"detail","valveCleanup":{"ok":true}}` {
		t.Fatal(out)
	}
	if out != jwrDB(t, g.b, `SELECT result_detail FROM applied_commands WHERE command_id='12' AND device_eui='ABC' AND originator='edge' AND effect_key='eff' AND applied_at='then'`) || out != jwrDB(t, g.b, "SELECT payload_json FROM command_ack_outbox WHERE created_at=?", supportAt) {
		t.Fatal("persistence")
	}
}

func TestSyncAckQueueClassify(t *testing.T) {
	g := supportFixture(t)
	for _, item := range []struct{ id, fields, result, status string }{
		{"1", `"result":"FAILED","error":"Unsupported data"`, "REJECTED_PERMANENT", "NACKED"},
		{"2", `"result":"FAILED","error":"temporary"`, "FAILED_RETRYABLE", "FAILED_RETRYABLE"},
		{"3", `"status":"EXPIRED"`, "EXPIRED", "NACKED"},
		{"4", `"status":"CONFLICT"`, "FAILED_RETRYABLE", "FAILED_RETRYABLE"},
		{"5", `"result":"NACKED"`, "NACKED", "NACKED"},
		{"6", `"result":"ACKED"`, "APPLIED", "ACKED"},
		{"7", `"result":"UNKNOWN"`, "FAILED_RETRYABLE", "FAILED_RETRYABLE"},
	} {
		out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":`+item.id+`,"appliedSyncVersion":-1,"requestedSyncVersion":1.5,`+item.fields+`}`))
		v := jwoTestParse(t, out)
		jwrWant(t, v, `"`+item.result+`"`, "result")
		jwrWant(t, v, `"`+item.status+`"`, "status")
		jwrWant(t, v, "null", "appliedSyncVersion")
		jwrWant(t, v, "null", "requestedSyncVersion")
		if out != jwrDB(t, g.b, queuePending, item.id) {
			t.Fatal("pending mismatch")
		}
	}
	if jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "4" {
		t.Fatal("terminal markers")
	}
}

func TestSyncAckQueueLocal(t *testing.T) {
	g := supportFixture(t)
	for _, id := range []string{"local", "0", "-1", "1.0", "9007199254740992"} {
		out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"`+id+`","result":"APPLIED"}`))
		jwrWant(t, jwoTestParse(t, out), `"`+id+`"`, "commandId")
		if out != queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"`+id+`","result":"EXPIRED"}`)) {
			t.Fatal("local replay")
		}
	}
	queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"retry","result":"FAILED_RETRYABLE"}`))
	if jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "5" || jwrDB(t, g.b, "SELECT count(*) FROM command_ack_outbox") != "0" {
		t.Fatal("local ACK")
	}
	out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"9007199254740991","result":"ACKED"}`))
	if out != jwrDB(t, g.b, queuePending, "9007199254740991") {
		t.Fatal("safe boundary")
	}
}

func TestSyncAckQueueReplay(t *testing.T) {
	g := supportFixture(t)
	out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"007","result":"APPLIED","reason":"`+strings.Repeat("x", 400)+`","appliedSyncVersion":"9","requestedSyncVersion":"bad"}`))
	jwrWant(t, jwoTestParse(t, out), "9", "requestedSyncVersion")
	if out != jwrDB(t, g.b, queuePending, "007") || len(out) < 400 {
		t.Fatal("initial text key or truncation")
	}
	replay := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":"007","result":"NACKED","reason":"conflict"}`))
	if replay != out || replay != jwrDB(t, g.b, queuePending, "7") || jwrDB(t, g.b, "SELECT count(*) FROM command_ack_outbox") != "2" || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "1" {
		t.Fatal("numeric replay key", replay)
	}
}

func TestSyncAckQueueLegacy(t *testing.T) {
	g := supportFixture(t)
	g.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail) VALUES('5','ABC','OLD','eff','then','APPLIED','broken')`)
	out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":5,"result":"NACKED"}`))
	if out != `{"storedResultDetail":"broken","commandId":5,"commandType":"OLD","effectKey":"eff","appliedAt":"then","status":"ACKED","result":"APPLIED","duplicate":true}` || out != jwrDB(t, g.b, queuePending, "5") {
		t.Fatal(out)
	}
}

func TestSyncAckQueueReplace(t *testing.T) {
	g := supportFixture(t)
	g.b.historyExec(t, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at,delivered_at,retry_count) VALUES('9','history','a','b',2),('9','old','b',NULL,1),('9','old2','c',NULL,3)`)
	out := queueFixtureAck(t, g, jsvalue.Str(`{"commandId":9,"result":"RETRYABLE_ERROR"}`))
	if jwrDB(t, g.b, "SELECT count(*) FROM command_ack_outbox") != "2" || jwrDB(t, g.b, "SELECT payload_json FROM command_ack_outbox WHERE delivered_at='b' AND retry_count=2") != "history" || out != jwrDB(t, g.b, queuePending+" AND retry_count=0", "9") || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("pending replacement")
	}
}

func TestSyncAckQueueProtected(t *testing.T) {
	g := supportFixture(t)
	g.b.historyExec(t, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('7','keep','then')`)
	for _, kind := range []string{" set_watermark_calibration ", wmDelete, wmDepths, wmChameleon} {
		for _, result := range []string{"APPLIED", "FAILED_RETRYABLE"} {
			refuseFixtureAck(t, g, `{"commandId":7,"commandType":"`+kind+`","result":"`+result+`","protected_context":{"gateway_device_eui":"0016C001F1000001"}}`, true)
		}
	}
	g.b.historyExec(t, `INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result) VALUES('7','ABC','OLD','then','APPLIED'),('007','ABC','OLD','then','APPLIED')`)
	for _, set := range []string{`command_type='set_chameleon_config'`, `command_type='OLD',binding_hash=''`, `binding_hash=NULL,intent_hash='x'`} {
		g.b.historyExec(t, "UPDATE applied_commands SET "+set+" WHERE command_id='7'")
		for _, result := range []string{"APPLIED", "FAILED_RETRYABLE"} {
			refuseFixtureAck(t, g, `{"commandId":7,"result":"`+result+`"}`, true)
		}
		refuseFixtureAck(t, g, `{"commandId":"007","result":"ACKED"}`, true)
	}
	if jwrDB(t, g.b, queuePending, "7") != "keep" {
		t.Fatal("protected ACK replaced")
	}
}

func TestSyncAckQueueRollback(t *testing.T) {
	g := filedSupport(t)
	g.b.historyExec(t, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('6','old','then')`)
	g.b.historyExec(t, `CREATE TEMP TRIGGER block_ack BEFORE INSERT ON command_ack_outbox BEGIN SELECT RAISE(ABORT,'blocked'); END`)
	raw := `{"commandId":6,"result":"APPLIED"}`
	err := g.b.queueRecordedAck(t.Context(), jsvalue.Str(raw), ackQueueAdapter{now: g.b.supportReads.now, record: func(string) { t.Fatal("rolled back emission") }})
	if err == nil || !strings.Contains(err.Error(), "blocked") || jwrDB(t, g.b, queuePending, "6") != "old" || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("rollback", err)
	}
	g.b.historyExec(t, "DROP TRIGGER block_ack")
	if out := queueFixtureAck(t, g, jsvalue.Str(raw)); out != jwrDB(t, g.b, queuePending, "6") {
		t.Fatal("retry")
	}
}

func TestSyncAckQueueInvalid(t *testing.T) {
	g := supportFixture(t)
	for _, raw := range []string{`{`, `[]`, `null`, `{}`, `{"commandId":null}`, `{"commandId":" "}`, `{"command_id":1}`} {
		refuseFixtureAck(t, g, raw, false)
	}
	raw := jsvalue.Str(`{"commandId":1,"result":"APPLIED"}`)
	for _, a := range []ackQueueAdapter{{now: func() time.Time { return time.Time{} }}, {record: func(string) { t.Fatal("missing clock") }}} {
		if g.b.queueRecordedAck(t.Context(), raw, a) == nil {
			t.Fatal("missing dependency")
		}
	}
	if jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("invalid marker")
	}
}

func TestSyncAckQueueHandoffFailure(t *testing.T) {
	g := filedSupport(t)
	noID := recordSupportStatus(t, g, jsvalue.Str(`{"status":"seen",`+statusRequest+`}`), 1)
	refuseFixtureAck(t, g, rainJSON(noID.Get("payload")), false)
	g.b.historyExec(t, `CREATE TEMP TRIGGER refuse_status_marker BEFORE INSERT ON applied_commands BEGIN SELECT RAISE(ABORT,'marker unavailable'); END`)
	failed := recordSupportStatus(t, g, jsvalue.Str(`{"commandId":73,"status":"review",`+statusRequest+`}`), 2)
	out := queueFixtureAck(t, g, failed.Get("payload"))
	jwrWant(t, jwoTestParse(t, out), `"FAILED_RETRYABLE"`, "result")
	if out != jwrDB(t, g.b, queuePending, "73") || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" || jwrDB(t, g.b, "SELECT cloud_status FROM improvement_requests") != "review" {
		t.Fatal("retryable handoff")
	}
}
