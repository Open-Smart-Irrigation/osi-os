package main

import (
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const statusRequest = `"request_id":"` + supportTestID + `"`
const statusFirst = `{"commandId":"a",` + statusRequest + `,"status":"approved"}`
const statusTime = "2026-01-03T03:04:05.123Z"

func filedSupport(t *testing.T) grantFixture {
	t.Helper()
	g := supportFileFixture(t)
	supportPost(t, g, g.admin, supportForm, 201)
	return g
}

func recordSupportStatus(t *testing.T, g grantFixture, cmd jsvalue.Value, day int) jsvalue.Value {
	t.Helper()
	var messages []jsvalue.Value
	a := supportStatusAdapter{gateway: " abc ", now: func() time.Time { return g.b.supportReads.now().AddDate(0, 0, day) }, record: func(v jsvalue.Value) { messages = append(messages, v) }}
	if err := g.b.applySupportStatus(t.Context(), cmd, a); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || jwrDB(t, g.b, "SELECT count(*) FROM command_ack_outbox") != "0" {
		t.Fatal("expected one recorded ACK only")
	}
	return messages[0]
}

func TestSupportStatusPoll(t *testing.T) {
	g := filedSupport(t)
	before := jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'")
	h := refreshRig(t)
	h.refresh(cycleAnswer(200, refreshOK), jsvalue.Value{})
	r := h.poll(cycleAnswer(200, `[{"command_id":" 007 ","command_type":"work_request_status","eventUuid":"ev","effect_key":"eff","appliedSyncVersion":0,"payload":{"requestId":" `+supportTestID+` ","status":" approved ","humanMessage":" hello\r\nthere ","reason":" fine ","releasedVersion":" v2 ","updatedAt":" at "}}]`))
	if len(r.normal) != 0 || len(r.workStatus) != 1 {
		t.Fatal("status handoff")
	}
	ack := recordSupportStatus(t, g, r.workStatus[0], 1)
	jwrWant(t, ack, `{"topic":"devices/ABC/command_ack","payload":{"commandId":"007","eventUuid":"ev","aggregateType":"WORK_REQUEST","aggregateKey":"`+supportTestID+`","result":"APPLIED","status":"APPLIED","reason":"work_request_status_applied","commandType":"WORK_REQUEST_STATUS","appliedSyncVersion":0,"gatewayDeviceEui":"ABC","effectKey":"eff","timestamp":"`+statusTime+`"},"qos":1}`)
	row := supportGET(t, g, supportPath, g.admin, 200).List[0]
	for key, want := range map[string]string{"local_status": `"QUEUED"`, "cloud_status": `"approved"`, "cloud_reason": `"fine"`, "cloud_human_message": `"hello\nthere"`, "released_version": `"v2"`, "last_status_at": `"at"`, "updated_at": `"` + statusTime + `"`, "submitted_at": `"` + supportAt + `"`} {
		jwrWant(t, row, want, key)
	}
	if jwrDB(t, g.b, "SELECT sync_version FROM improvement_requests") != "1" || jwrDB(t, g.b, "SELECT count(*) FROM sync_outbox WHERE aggregate_type='WORK_REQUEST'") != "1" || jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED'") != before {
		t.Fatal("submission changed")
	}
	detail := jwrDB(t, g.b, `SELECT result_detail FROM applied_commands WHERE command_id='007' AND device_eui='ABC' AND command_type='WORK_REQUEST_STATUS' AND effect_key='eff' AND applied_at=? AND result='APPLIED' AND originator='edge'`, statusTime)
	if detail != `{"commandId":7,"status":"ACKED","result":"APPLIED","appliedAt":"`+statusTime+`","appliedSyncVersion":0,"duplicate":false,"reason":"work_request_status_applied","detail":"work_request_status_applied"}` {
		t.Fatal(detail)
	}
}

func TestSupportStatusReplay(t *testing.T) {
	g := filedSupport(t)
	first := recordSupportStatus(t, g, jsvalue.Str(statusFirst), 1)
	before := historyPreferenceChangeCount(t, g.b)
	conflict := `{"command_id":" a ",` + statusRequest + `,"status":"rejected"}`
	again := recordSupportStatus(t, g, jwoTestParse(t, conflict), 2)
	jwrWant(t, again, jwrJSON(t, first))
	if historyPreferenceChangeCount(t, g.b) != before || jwrDB(t, g.b, "SELECT cloud_status FROM improvement_requests") != "approved" {
		t.Fatal("replay changed state")
	}
	other := recordSupportStatus(t, g, jwoTestParse(t, strings.Replace(conflict, " a ", " b ", 1)), 2)
	jwrWant(t, other, `"APPLIED"`, "payload", "result")
	if jwrDB(t, g.b, "SELECT cloud_status FROM improvement_requests") != "rejected" || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "2" {
		t.Fatal("new ID")
	}
}

func TestSupportStatusBounds(t *testing.T) {
	g := filedSupport(t)
	text := strings.Repeat("😀", 501)
	cmd := jwoTestParse(t, `{"commandId":"x",`+statusRequest+`,"updated_at":"  ","updatedAt":"ignored","aggregateType":"custom","aggregateKey":"k","effect_key":"key"}`)
	for _, key := range []string{"status", "reason", "human_message", "released_version"} {
		cmd.Set(jsvalue.Property(key, jsvalue.Str(" "+text+" ")))
	}
	ack := recordSupportStatus(t, g, cmd, 1)
	jwrWant(t, ack, `"custom"`, "payload", "aggregateType")
	jwrWant(t, ack, `"k"`, "payload", "aggregateKey")
	jwrWant(t, ack, `"key"`, "payload", "effectKey")
	if jwrDB(t, g.b, `SELECT json_array(length(cloud_status),length(cloud_reason),length(cloud_human_message),length(released_version),last_status_at) FROM improvement_requests`) != `[32,120,500,40,"`+statusTime+`"]` {
		t.Fatal("UTF-16 bounds or date fallback")
	}
}

func TestSupportStatusReject(t *testing.T) {
	g := filedSupport(t)
	recordSupportStatus(t, g, jsvalue.Str(statusFirst), 1)
	before := historyPreferenceChangeCount(t, g.b)
	for raw, reason := range map[string]string{
		`{"commandId":"a","status":"ok"}`:                        "missing_request_id_or_status",
		`{"commandId":"a",` + statusRequest + `,"status":" \t"}`: "missing_request_id_or_status",
		`{"commandId":"no","requestId":"absent","status":"ok"}`:  "request_not_found"} {
		ack := recordSupportStatus(t, g, jsvalue.Str(raw), 2)
		jwrWant(t, ack, `"REJECTED_PERMANENT"`, "payload", "result")
		jwrWant(t, ack, `"`+reason+`"`, "payload", "reason")
	}
	if historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("rejection wrote state")
	}
}

func TestSupportStatusNoID(t *testing.T) {
	g := filedSupport(t)
	for _, status := range []string{"one", "two"} {
		ack := recordSupportStatus(t, g, jsvalue.Str(`{`+statusRequest+`,"status":"`+status+`","reason":"\r ","updated_at":" time "}`), 1)
		jwrWant(t, ack, "null", "payload", "commandId")
		jwrWant(t, ack, `"APPLIED"`, "payload", "status")
		if jwrDB(t, g.b, `SELECT cloud_status FROM improvement_requests WHERE cloud_reason IS NULL AND released_version IS NULL AND cloud_human_message IS NULL AND last_status_at='time'`) != status || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
			t.Fatal("no-ID update")
		}
	}
}

func TestSupportStatusIDs(t *testing.T) {
	g := filedSupport(t)
	for raw, want := range map[string]string{"0": `"0"`, `"9007199254740991"`: "9007199254740991", `"9007199254740992"`: `"9007199254740992"`, `"cmd"`: `"cmd"`} {
		ack := recordSupportStatus(t, g, jsvalue.Str(`{"commandId":`+raw+`,`+statusRequest+`,"status":"ok"}`), 1)
		id := ack.Get("payload").Get("commandId").MustString()
		detail := jwoTestParse(t, jwrDB(t, g.b, "SELECT result_detail FROM applied_commands WHERE command_id=?", id))
		jwrWant(t, detail, want, "commandId")
		jwrWant(t, detail, "null", "appliedSyncVersion")
	}
}

func TestSupportStatusPartial(t *testing.T) {
	g := filedSupport(t)
	g.b.historyExec(t, `CREATE TEMP TRIGGER fail_marker BEFORE INSERT ON applied_commands BEGIN SELECT RAISE(ABORT,'marker refused'); END`)
	ack := recordSupportStatus(t, g, jsvalue.Str(statusFirst), 1)
	jwrWant(t, ack, `"FAILED_RETRYABLE"`, "payload", "result")
	if !strings.Contains(ack.Get("payload").Get("reason").MustString(), "marker refused") || jwrDB(t, g.b, "SELECT updated_at FROM improvement_requests WHERE cloud_status='approved'") != statusTime || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("independent commits")
	}
	g.b.historyExec(t, "DROP TRIGGER fail_marker")
	retry := recordSupportStatus(t, g, jsvalue.Str(statusFirst), 2)
	jwrWant(t, retry, `"APPLIED"`, "payload", "result")
	if jwrDB(t, g.b, "SELECT applied_at FROM applied_commands WHERE command_id='a' AND applied_at=(SELECT updated_at FROM improvement_requests)") != "2026-01-04T03:04:05.123Z" {
		t.Fatal("retry timestamp")
	}
}

func TestSupportStatusFailure(t *testing.T) {
	g := filedSupport(t)
	g.b.historyExec(t, `CREATE TEMP TRIGGER fail_status BEFORE UPDATE ON improvement_requests BEGIN SELECT RAISE(ABORT,'status refused'); END`)
	ack := recordSupportStatus(t, g, jsvalue.Str(statusFirst), 1)
	jwrWant(t, ack, `"FAILED_RETRYABLE"`, "payload", "status")
	if !strings.Contains(ack.Get("payload").Get("reason").MustString(), "status refused") || jwrDB(t, g.b, "SELECT count(*) FROM improvement_requests WHERE cloud_status IS NULL") != "1" || jwrDB(t, g.b, "SELECT count(*) FROM applied_commands") != "0" {
		t.Fatal("failed update")
	}
}

func TestSupportStatusOptIn(t *testing.T) {
	g := filedSupport(t)
	before := historyPreferenceChangeCount(t, g.b)
	for _, a := range []supportStatusAdapter{{now: g.b.supportReads.now}, {record: func(jsvalue.Value) { t.Fatal("no clock") }}} {
		if g.b.applySupportStatus(t.Context(), jsvalue.Str(statusFirst), a) == nil {
			t.Fatal("missing dependency")
		}
	}
	if historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("unconfigured write")
	}
}
