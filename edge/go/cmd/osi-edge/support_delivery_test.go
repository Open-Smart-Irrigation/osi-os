package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const supportAccepted = `{"result":"accepted"}`

func deliveryFixture(g grantFixture, tr http.RoundTripper) supportDelivery {
	return supportDelivery{transport: tr, now: g.b.supportReads.now, retries: make(map[string]supportRetry)}
}

func supportTick(t *testing.T, g grantFixture, w supportDelivery) {
	t.Helper()
	if err := g.b.runSupportDelivery(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	if jwrDB(t, g.b, `SELECT count(*) FROM sync_outbox WHERE op='WORK_REQUEST_SUBMITTED' AND
(delivered_at IS NOT NULL OR rejected_at IS NOT NULL OR retry_count<>0)`) != "0" {
		t.Fatal("support worker marked generic outbox")
	}
}

func TestSupportDeliveryLifecycle(t *testing.T) {
	g := supportFileFixture(t)
	response := supportPost(t, g, g.admin, supportExtra(`"contact_email":"test@example.invalid"`), 201)
	event := jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE event_uuid=?", "work-request-"+supportTestID)
	calls := 0
	w := deliveryFixture(g, cfTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.String() != "https://server.opensmartirrigation.org/api/v1/support/edge/work-requests" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" || r.Header.Get("X-OSI-Sync-Protocol") != "" {
			t.Fatal("support request")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("no deadline")
		}
		body := rainJSON(cycleBody(t, r))
		if body != rainJSON(jwoTestParse(t, event)) || strings.Contains(body, response.Get("status_secret").MustString()) {
			t.Fatal("trigger payload mismatch")
		}
		return cycleReply(202, supportAccepted), nil
	}))
	supportTick(t, g, w)
	supportTick(t, g, w)
	if calls != 1 || jwrDB(t, g.b, "SELECT local_status||':'||cloud_status FROM improvement_requests") != "SUBMITTED:SUBMITTED" {
		t.Fatal("submission")
	}
	ack := recordSupportStatus(t, g, jsvalue.Str(`{"commandId":"83",`+statusRequest+`,"status":"approved"}`), 1)
	out := queueFixtureAck(t, g, ack.Get("payload"))
	if jwrDB(t, g.b, queuePending, "83") != out || jwrDB(t, g.b, "SELECT payload_json FROM sync_outbox WHERE event_uuid=?", "work-request-"+supportTestID) != event {
		t.Fatal("durable rows")
	}
	row := supportGET(t, g, supportPath, g.admin, 200).List[0]
	jwrWant(t, row, `"SUBMITTED"`, "local_status")
	jwrWant(t, row, `"approved"`, "cloud_status")
}

func TestSupportDeliveryURLs(t *testing.T) {
	g := filedSupport(t)
	w := deliveryFixture(g, cfTransport(cycleUnexpected))
	w.configuredURL = " https://config.invalid/base/// "
	check := func(base string) {
		t.Helper()
		seen := ""
		w.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
			seen = r.URL.String()
			return cycleReply(503, "{}"), nil
		})
		delete(w.retries, supportTestID)
		supportTick(t, g, w)
		if seen != base+"/api/v1/support/edge/work-requests" {
			t.Fatal(seen)
		}
	}
	check("https://config.invalid/base")
	w.syncState = jwoTestParse(t, `{"serverUrl":"https://camel.invalid/"}`)
	check("https://camel.invalid")
	w.syncState.Set(jsvalue.Property("server_url", jsvalue.Str(" https://snake.invalid// ")))
	check("https://snake.invalid")
	g.b.historyExec(t, `UPDATE users SET server_url='https://user'||id||'.invalid///',server_linked_at='2026-02-01'`)
	check("https://user2.invalid")
	g.b.historyExec(t, `UPDATE users SET server_linked_at='2026-03-01' WHERE id=1`)
	check("https://user1.invalid")
}

func TestSupportDeliveryFallback(t *testing.T) {
	g := supportFileFixture(t)
	supportPost(t, g, g.admin, supportExtra(`"contact_email":"test@example.invalid"`), 201)
	digest := jwrDB(t, g.b, "SELECT status_secret_hash FROM improvement_requests")
	g.b.historyExec(t, `UPDATE sync_outbox SET payload_json='{"request_id":"original","gateway_device_eui":"","contact_email":null}' WHERE op='WORK_REQUEST_SUBMITTED'`)
	w := deliveryFixture(g, cfTransport(func(r *http.Request) (*http.Response, error) {
		v := cycleBody(t, r)
		jwrWant(t, v, `"original"`, "request_id")
		jwrWant(t, v, `"0016C001F1000001"`, "gateway_device_eui")
		jwrWant(t, v, `"test@example.invalid"`, "contact_email")
		jwrWant(t, v, `"`+digest+`"`, "status_secret_hash")
		jwrWant(t, v, "undefined", "status_secret")
		return cycleReply(200, `{"status":" Duplicate "}`), nil
	}))
	supportTick(t, g, w)
	if jwrDB(t, g.b, `SELECT cloud_status FROM improvement_requests WHERE local_status='SUBMITTED' AND updated_at='2026-01-02 03:04:05'`) != "DUPLICATE" {
		t.Fatal("duplicate")
	}
}

func TestSupportDeliveryWindow(t *testing.T) {
	g := supportFileFixture(t)
	id := func(i int) string { return fmt.Sprintf("13572468-1357-4357-8357-%012d", i) }
	for i := 21; i >= 1; i-- {
		g.b.supportReads.requestID = func() string { return id(i) }
		supportPost(t, g, g.admin, supportExtra(`"consent_diagnostics":false`), 201)
	}
	g.b.historyExec(t, "UPDATE improvement_requests SET created_at=request_uuid")
	var seen []string
	w := deliveryFixture(g, cfTransport(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, cycleBody(t, r).Get("request_id").MustString())
		return cycleReply(503, "{}"), nil
	}))
	for i := 1; i <= 14; i++ {
		w.retries[id(i)] = supportRetry{1, w.now()}
	}
	supportTick(t, g, w)
	if strings.Join(seen, ",") != strings.Join([]string{id(15), id(16), id(17), id(18), id(19)}, ",") {
		t.Fatal(seen)
	}
	seen = nil
	supportTick(t, g, w)
	if len(seen) != 1 || seen[0] != id(20) {
		t.Fatal("oldest twenty", seen)
	}
}

func TestSupportDeliveryBackoff(t *testing.T) {
	g := filedSupport(t)
	now := g.b.supportReads.now()
	calls := 0
	w := deliveryFixture(g, cfTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("offline") }))
	w.now = func() time.Time { return now }
	supportTick(t, g, w)
	for i, minutes := range []int{10, 20, 40, 60, 60} {
		now = now.Add(time.Duration(minutes)*time.Minute - time.Millisecond)
		supportTick(t, g, w)
		if calls != i+1 {
			t.Fatal("early retry", calls)
		}
		now = now.Add(time.Millisecond)
		supportTick(t, g, w)
		if calls != i+2 || w.retries[supportTestID].count != calls {
			t.Fatal("deadline", calls)
		}
	}
	now = now.Add(time.Hour)
	w.transport = cycleAnswer(200, supportAccepted)
	supportTick(t, g, w)
	if len(w.retries) != 0 {
		t.Fatal("retry not cleared")
	}
}

func TestSupportDeliveryMissing(t *testing.T) {
	g := filedSupport(t)
	g.b.historyExec(t, "UPDATE sync_outbox SET event_uuid='other' WHERE op='WORK_REQUEST_SUBMITTED'")
	w := deliveryFixture(g, cfTransport(cycleUnexpected))
	now := w.now()
	w.now = func() time.Time { return now }
	for i := 1; i <= 4; i++ {
		supportTick(t, g, w)
		if w.retries[supportTestID].count != i || jwrDB(t, g.b, "SELECT local_status FROM improvement_requests") != "QUEUED" {
			t.Fatal(i)
		}
		now = now.Add(time.Hour)
	}
	supportTick(t, g, w)
	if len(w.retries) != 0 || jwrDB(t, g.b, "SELECT cloud_reason FROM improvement_requests WHERE local_status='REJECTED' AND cloud_status='REJECTED'") != "missing_outbox_payload" {
		t.Fatal("fifth miss")
	}
}

func TestSupportDeliveryMalformed(t *testing.T) {
	g := filedSupport(t)
	w := deliveryFixture(g, cfTransport(cycleUnexpected))
	for _, raw := range []string{`{"bad":`, `{"status_secret":"synthetic"}`} {
		g.b.historyExec(t, "UPDATE improvement_requests SET local_status='QUEUED'")
		if _, err := g.b.db.Exec("UPDATE sync_outbox SET payload_json=? WHERE op='WORK_REQUEST_SUBMITTED'", raw); err != nil {
			t.Fatal(err)
		}
		supportTick(t, g, w)
		if len(w.retries) != 0 || jwrDB(t, g.b, "SELECT cloud_reason FROM improvement_requests WHERE local_status='REJECTED'") != "invalid_local_payload" {
			t.Fatal("invalid payload")
		}
	}
}

func TestSupportDeliveryRetry(t *testing.T) {
	g := filedSupport(t)
	for _, c := range []struct {
		code int
		body string
	}{
		{429, `{"result":"invalid"}`}, {400, `{"result":"rate_limited"}`}, {422, `{"result":"quarantined","retryable":true}`},
		{500, "{}"}, {503, "{}"}, {401, "{}"}, {403, "{}"}, {404, "{}"}, {301, "{}"}, {399, "{}"},
	} {
		w := deliveryFixture(g, cycleAnswer(c.code, c.body))
		supportTick(t, g, w)
		if w.retries[supportTestID].count != 1 || jwrDB(t, g.b, "SELECT local_status FROM improvement_requests") != "QUEUED" {
			t.Fatal(c)
		}
	}
}

func TestSupportDeliveryReject(t *testing.T) {
	g := filedSupport(t)
	for _, c := range []struct {
		code                int
		body, reason, human string
	}{
		{500, `{"result":" INVALID ","human_message":" bad\r\ninput "}`, "invalid", "bad\ninput"},
		{422, `{"result":"quarantined","reason":" policy ","humanMessage":"wait"}`, "policy", "wait"},
		{400, `{"retryable":"true","error":"bad"}`, "http_400", "bad"},
		{201, `{"result":"accepted","detail":"later"}`, "http_201", "later"},
		{200, "bad JSON", "http_200", ""},
	} {
		g.b.historyExec(t, "UPDATE improvement_requests SET local_status='QUEUED'")
		w := deliveryFixture(g, cycleAnswer(c.code, c.body))
		supportTick(t, g, w)
		if len(w.retries) != 0 || jwrDB(t, g.b, `SELECT cloud_reason||':'||coalesce(cloud_human_message,'') FROM improvement_requests WHERE local_status='REJECTED' AND cloud_status='REJECTED'`) != c.reason+":"+c.human {
			t.Fatal(c)
		}
	}
	long := strings.Repeat("😀", 501)
	g.b.historyExec(t, "UPDATE improvement_requests SET local_status='QUEUED'")
	supportTick(t, g, deliveryFixture(g, cycleAnswer(422, `{"result":"invalid","reason":"`+long+`","human_message":"`+long+`"}`)))
	row := supportGET(t, g, supportPath, g.admin, 200).List[0]
	if len(row.Get("cloud_reason").Text) != 240 || len(row.Get("cloud_human_message").Text) != 1000 {
		t.Fatal("rejection limits")
	}
}

func TestSupportDeliveryRace(t *testing.T) {
	g := filedSupport(t)
	w := deliveryFixture(g, cfTransport(func(*http.Request) (*http.Response, error) {
		if !g.b.writes.TryLock() {
			t.Fatal("writer locked during HTTP")
		}
		g.b.writes.Unlock()
		recordSupportStatus(t, g, jsvalue.Str(statusFirst), 1)
		return cycleReply(200, supportAccepted), nil
	}))
	w.retries[supportTestID] = supportRetry{1, w.now().Add(-time.Hour)}
	supportTick(t, g, w)
	if len(w.retries) != 0 || jwrDB(t, g.b, `SELECT local_status||':'||cloud_status FROM improvement_requests WHERE updated_at=?`, statusTime) != "QUEUED:approved" {
		t.Fatal("advanced status overwritten")
	}
}

func TestSupportDeliveryDatabase(t *testing.T) {
	g := filedSupport(t)
	g.b.historyExec(t, `CREATE TEMP TRIGGER fail_delivery BEFORE UPDATE ON improvement_requests BEGIN SELECT RAISE(ABORT,'failed'); END`)
	w := deliveryFixture(g, cycleAnswer(202, supportAccepted))
	supportTick(t, g, w)
	if w.retries[supportTestID].count != 1 || jwrDB(t, g.b, "SELECT local_status FROM improvement_requests") != "QUEUED" {
		t.Fatal("database failure")
	}
}

func TestSupportDeliveryOptIn(t *testing.T) {
	g := filedSupport(t)
	before := historyPreferenceChangeCount(t, g.b)
	for i := 0; i < 3; i++ {
		w := deliveryFixture(g, cfTransport(cycleUnexpected))
		switch i {
		case 0:
			w.now = nil
		case 1:
			w.transport = nil
		case 2:
			w.retries = nil
		}
		if g.b.runSupportDelivery(t.Context(), w) == nil {
			t.Fatal("incomplete adapter")
		}
	}
	if historyPreferenceChangeCount(t, g.b) != before {
		t.Fatal("unconfigured mutation")
	}
}
