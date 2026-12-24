package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const cyclePath = "/api/v1/sync/edge/events"
const cycleOne = `{"results":[{"eventUuid":"a","status":"APPLIED"}]}`
const cycleInsert = `INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at) VALUES `

type cycleRig struct {
	grantFixture
	t   *testing.T
	now time.Time
}

func newCycleRig(t *testing.T) *cycleRig {
	t.Helper()
	cfEnv(t)
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	g := newGrantFixture(t, "zone")
	historyRun(t, g.b,
		`UPDATE users SET server_url='https://cloud.invalid/',server_sync_token='synthetic-stored-token',server_linked_at='2025-01-01' WHERE id=1`,
		`INSERT INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'`+grantAdmin+`','`+jwrTestGateway+`','a','a')`,
		`INSERT INTO sync_link_state(peer_node,linked,server_url,cloud_user_id,gateway_device_eui,installation_uuid,updated_at)
 VALUES('cloud',1,'https://cloud.invalid','42','`+jwrTestGateway+`','`+grantAdmin+`','a')`)
	return &cycleRig{g, t, time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)}
}

func (h *cycleRig) seed(ids string) {
	h.t.Helper()
	for _, id := range strings.Fields(ids) {
		h.b.historyExec(h.t, cycleInsert+fmt.Sprintf(`('%s','DEVICE','key','UPSERT','{"ok":true}',2,'2026-01-01')`, id))
	}
}

func (h *cycleRig) run(tr http.RoundTripper) outboxResult {
	h.t.Helper()
	r, err := h.b.runOutboxCycle(h.t.Context(), tr, func() time.Time { return h.now }, jsvalue.Value{}, false)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *cycleRig) state() jsvalue.Value { return h.request(h.t, "GET", diagState, h.admin, "", 200) }
func (h *cycleRig) check(sql, want string) {
	h.t.Helper()
	if got := jwrDB(h.t, h.b, sql); got != want {
		h.t.Fatalf("%s = %q, want %q", sql, got, want)
	}
}

func cycleReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func cycleAnswer(code int, body string) cfTransport {
	return func(*http.Request) (*http.Response, error) { return cycleReply(code, body), nil }
}

func cycleUnexpected(*http.Request) (*http.Response, error) { panic("unexpected outbox request") }
func cycleBody(t *testing.T, r *http.Request) jsvalue.Value {
	t.Helper()
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsvalue.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSyncOutboxCycleLocalWrites(t *testing.T) {
	h := newCycleRig(t)
	id := h.create(t)
	h.request(t, "PUT", "/api/irrigation-zones/1/config", h.collab, `{"cropType":"apple"}`, 200)
	h.revoke(t, id)
	h.request(t, "POST", aaUsers, h.admin, aaCreate, 201)
	before := h.state().Get("pendingOutboxCount").MustNumber()
	if before < 4 {
		t.Fatal("missing local events", before)
	}
	r := h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != cfServer+cyclePath || req.Header.Get("X-OSI-Sync-Protocol") != "2" || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Authorization") != "Bearer "+cfToken {
			t.Fatal("request envelope")
		}
		if _, ok := req.Context().Deadline(); !ok {
			t.Fatal("missing timeout")
		}
		body := cycleBody(t, req)
		jwrWant(t, body, `"`+jwrTestGateway+`"`, "sourceNode")
		jwrWant(t, body, `"`+jwrTestGateway+`"`, "gatewayDeviceEui")
		events := body.Get("events").List
		if len(events) != int(before) || strings.Contains(jwrJSON(t, body), cfToken) {
			t.Fatal("event batch")
		}
		var results []string
		types := map[string]bool{}
		for _, event := range events {
			types[event.Get("aggregateType").MustString()] = true
			results = append(results, fmt.Sprintf(`{"eventUuid":%q,"status":"APPLIED"}`, event.Get("eventUuid").MustString()))
		}
		if !types["USER"] || !types["USER_ZONE_ASSIGNMENT"] {
			t.Fatal(types)
		}
		return cycleReply(200, `{"results":[`+strings.Join(results, ",")+`]}`), nil
	}))
	jwrWant(t, r.patch, fmt.Sprint(before), "lastOutboxBatchCount")
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
	h.run(cfTransport(cycleUnexpected))
	h.check("SELECT updated_at||peer_capabilities_json FROM sync_link_state WHERE peer_node='cloud'", "2026-01-02T12:00:00.000Z[]")
}

func TestSyncOutboxCycleMixed(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a b c d")
	r := h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		e := cycleBody(t, req).Get("events").List
		jwrWant(t, e[0], `{"eventUuid":"a","aggregateType":"DEVICE","aggregateKey":"key","op":"UPSERT","syncVersion":2,"occurredAt":"2026-01-01","payload":{"ok":true,"sdi12_channel_layout_json":null}}`)
		return cycleReply(200, `{"results":[{"eventUuid":"a","status":"APPLIED"},{"event_uuid":"b","status":"DUPLICATE"},{"eventUuid":"c","status":"REJECTED","reason":"unknown","rejectionCode":"unknown_op","rejectionClass":"PERMANENT"},{"eventUuid":"d","status":"RETRYABLE_ERROR"}]}`), nil
	}))
	jwrWant(t, r.patch, "3", "lastOutboxBatchCount")
	jwrWant(t, r.patch, "1", "lastOutboxRetryableCount")
	jwrWant(t, r.patch, "1", "lastOutboxRejectedCount")
	jwrWant(t, r.patch, `"2026-01-02T12:00:00.000Z"`, "lastOutboxDeliverySuccessAt")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NOT NULL", "2")
	h.check("SELECT rejection_code||'/'||rejection_class FROM sync_outbox WHERE event_uuid='c'", "unknown_op/PERMANENT")
	h.check("SELECT retry_count FROM sync_outbox WHERE event_uuid='d'", "1")
	s := h.state()
	jwrWant(t, s, "1", "pendingOutboxCount")
	jwrWant(t, s, "1", "rejectedOutboxCount")
	jwrWant(t, s, `"unknown"`, "lastRejection", "reason")
	h.now = h.now.Add(59 * time.Second)
	h.run(cfTransport(cycleUnexpected))
	h.now = h.now.Add(time.Second)
	h.run(cycleAnswer(200, `{"eventResults":[{"eventUuid":"d","status":"DUPLICATE"}]}`))
	h.run(cfTransport(cycleUnexpected))
	jwrWant(t, h.state(), "0", "pendingOutboxCount")
}

func TestSyncOutboxCycleLimit(t *testing.T) {
	h := newCycleRig(t)
	h.b.historyExec(t, `WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at)
 SELECT printf('x%d',i),'DEVICE','key','A','{}',CASE WHEN i=100 THEN '01' ELSE '02' END FROM n`)
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 100 {
			t.Fatal(len(events))
		}
		for i, e := range events {
			jwrWant(t, e, fmt.Sprintf(`"x%d"`, (i+100)%101), "eventUuid")
		}
		return cycleReply(200, `{}`), nil
	}))
	h.check("SELECT event_uuid FROM sync_outbox WHERE retry_count=0", "x99")
	h.b.historyExec(t, `UPDATE sync_outbox SET retry_count=10,last_retryable_failure_at='2026-01-02T11:00:01.000Z'`)
	h.run(cfTransport(cycleUnexpected))
	h.now = h.now.Add(time.Second)
	jwrWant(t, h.run(cycleAnswer(200, "{}")).patch, "100", "lastOutboxRetryableCount")
}

func TestSyncOutboxCycleMalformed(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a")
	for i, body := range []string{"not json", `{}`, `{"results":[]}`, `{"results":[{"eventUuid":"a","status":"REJECTED"}]}`, `{"results":[{"eventUuid":"a","status":"APPLIED"},{"eventUuid":"a","status":"APPLIED"}]}`} {
		r := h.run(cycleAnswer(200, body))
		jwrWant(t, r.patch, "1", "lastOutboxProtocolErrorCount")
		jwrWant(t, r.patch, "1", "lastOutboxRetryableCount")
		if r.patch.Get("lastOutboxDeliverySuccessAt").Truthy() {
			t.Fatal("false success")
		}
		h.check("SELECT retry_count FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL", fmt.Sprint(i+1))
		h.now = h.now.Add(time.Hour)
	}
	h.b.historyExec(t, `UPDATE sync_outbox SET payload_json='[]'`)
	if _, err := h.b.runOutboxCycle(t.Context(), cfTransport(cycleUnexpected), func() time.Time { return h.now }, jsvalue.Value{}, false); err == nil {
		t.Fatal("accepted array payload")
	}
	h.b.historyExec(t, `UPDATE sync_outbox SET payload_json='{}'`)
	jwrWant(t, h.run(cycleAnswer(200, cycleOne)).patch, "1", "lastOutboxBatchCount")
}

func TestSyncOutboxCycleGates(t *testing.T) {
	h := newCycleRig(t)
	tr := cfTransport(cycleUnexpected)
	h.run(tr)
	h.seed("a")
	h.run(nil)
	if _, err := h.b.runOutboxCycle(t.Context(), tr, func() time.Time { return h.now }, jsvalue.Value{}, true); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"DEVICE_EUI", "DEVICE_EUI_CONFIDENCE", "DEVICE_MQTT_PASSWORD"} {
		old := os.Getenv(key)
		t.Setenv(key, "")
		h.run(tr)
		t.Setenv(key, old)
	}
	t.Setenv("DEVICE_EUI_CONFIDENCE", " provisional ")
	h.run(tr)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "persisted")
	marker := imagePath(statsRestartPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	h.run(tr)
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	for _, sql := range []string{
		"UPDATE sync_link_state SET linked=0",
		"UPDATE sync_link_state SET linked=1,gateway_device_eui='0016C0FFFE000001'",
		"UPDATE sync_link_state SET gateway_device_eui='" + jwrTestGateway + "',server_url='https://different.invalid'",
		"UPDATE users SET server_url=NULL",
	} {
		h.b.historyExec(t, sql)
		h.run(tr)
	}
	historyRun(t, h.b, "UPDATE users SET server_url='http://cloud.invalid' WHERE id=1", "UPDATE sync_link_state SET server_url='http://cloud.invalid'")
	jwrWant(t, h.run(tr).patch, "0", "lastError", "statusCode")
	h.check("SELECT retry_count FROM sync_outbox WHERE delivered_at IS NULL", "0")
	historyRun(t, h.b, "UPDATE users SET server_url='https://cloud.invalid',server_sync_token=NULL WHERE id=1", "UPDATE sync_link_state SET server_url='https://cloud.invalid'")
	t.Setenv("SYNC_TOKEN", "synthetic-fallback")
	r := h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer synthetic-fallback" {
			t.Fatal("fallback")
		}
		return cycleReply(200, cycleOne), nil
	}))
	jwrWant(t, r.patch, "1", "lastOutboxBatchCount")
}

func TestSyncOutboxCycleLease(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a")
	first := h.run(cfTransport(func(*http.Request) (*http.Response, error) {
		h.seed("b")
		h.run(cfTransport(cycleUnexpected))
		h.now = h.now.Add(119 * time.Second)
		h.run(cfTransport(cycleUnexpected))
		return cycleReply(200, cycleOne), nil
	}))
	if !first.followUp {
		t.Fatal("missing coalesced follow-up")
	}
	h.check("SELECT event_uuid FROM sync_outbox WHERE delivered_at IS NULL", "b")
	old := h.run(cfTransport(func(*http.Request) (*http.Response, error) {
		h.now = h.now.Add(120 * time.Second)
		newResult := h.run(cycleAnswer(200, `{"results":[{"eventUuid":"b","status":"APPLIED"}]}`))
		if newResult.followUp {
			t.Fatal("duplicate follow-up")
		}
		jwrWant(t, newResult.patch, "1", "lastOutboxBatchCount")
		return cycleReply(200, `{}`), nil
	}))
	jwrWant(t, old.patch, "409", "lastError", "statusCode")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NOT NULL AND retry_count=0", "2")
}

func TestSyncOutboxCyclePeerChange(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a")
	for _, sql := range []string{
		"UPDATE sync_link_state SET cloud_user_id='43'",
		"UPDATE sync_link_state SET peer_capabilities_request_id='new'",
		"UPDATE users SET server_sync_token='synthetic-changed' WHERE id=1",
		"UPDATE sync_link_state SET linked=0",
	} {
		r := h.run(cfTransport(func(*http.Request) (*http.Response, error) {
			h.b.historyExec(t, sql)
			return cycleReply(200, cycleOne), nil
		}))
		jwrWant(t, r.patch, "409", "lastError", "statusCode")
		h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL AND retry_count=0 AND rejected_at IS NULL", "1")
	}
}

func TestSyncOutboxCycleConditional(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a")
	h.b.historyExec(t, cycleInsert+`('b','IRRIGATION_POLICY_CONFIG','k','UPDATE','{}',1,'02'),
 ('c','VALVE_SCHEDULE','k','UPDATE','{"effective_from":"today"}',1,'03'),
 ('d','OTHER','k','IRRIGATION_POLICY_PAUSED','{}',1,'04')`)
	h.b.historyExec(t, `UPDATE sync_link_state SET peer_capabilities_json='["conditional_irrigation_v1"]',peer_capabilities_request_id='old',peer_capabilities_context_json='{}'`)
	r := h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != cyclePath || len(cycleBody(t, req).Get("events").List) != 1 {
			t.Fatal("conditional event sent to legacy peer")
		}
		return cycleReply(200, `{"supportedSyncCapabilities":["conditional_irrigation_v1"],"results":[{"eventUuid":"a","status":"APPLIED"}]}`), nil
	}))
	jwrWant(t, r.patch, "1", "lastOutboxBatchCount")
	conditional := cfTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != cyclePath+"/conditional-irrigation-v1" || len(cycleBody(t, req).Get("events").List) != 3 {
			t.Fatal("conditional route")
		}
		return cycleReply(503, ""), nil
	})
	jwrWant(t, h.run(conditional).patch, "503", "lastError", "statusCode")
	h.check(peerNulls, "3")
	h.run(cfTransport(cycleUnexpected))
	h.b.historyExec(t, `UPDATE sync_link_state SET peer_capabilities_request_id='next',peer_capabilities_json='["conditional_irrigation_v1"]',
 peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid)`)
	jwrWant(t, h.run(conditional).patch, "503", "lastError", "statusCode")
	h.check(peerNulls, "3")
}

func TestSyncOutboxCycleFailures(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a b")
	r := h.run(cfTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic transport detail") }))
	jwrWant(t, r.patch, `"Outbox delivery failed"`, "lastError", "message")
	jwrWant(t, r.patch, "0", "lastError", "statusCode")
	jwrWant(t, h.run(cycleAnswer(401, "{}")).patch, "401", "lastError", "statusCode")
	h.check("SELECT count(*) FROM sync_outbox WHERE retry_count=0 AND delivered_at IS NULL", "2")
	h.b.historyExec(t, `CREATE TRIGGER fail_cycle_mark BEFORE UPDATE OF rejected_at ON sync_outbox BEGIN SELECT RAISE(ABORT,'mark refused'); END`)
	tr := cycleAnswer(200, `{"results":[{"eventUuid":"a","status":"APPLIED"},{"eventUuid":"b","status":"REJECTED","rejectionCode":"invalid_payload","rejectionClass":"PERMANENT"}]}`)
	failed, err := h.b.runOutboxCycle(t.Context(), tr, func() time.Time { return h.now }, jsvalue.Value{}, false)
	if err == nil || !strings.Contains(err.Error(), "mark refused") {
		t.Fatal("missing mark failure", err)
	}
	jwrWant(t, failed.patch, `"outbox"`, "lastError", "source")
	h.check("SELECT event_uuid FROM sync_outbox WHERE delivered_at IS NOT NULL", "a")
	jwrWant(t, h.state(), "1", "pendingOutboxCount")
	h.b.historyExec(t, "DROP TRIGGER fail_cycle_mark")
	h.now = h.now.Add(time.Minute)
	replay := h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		events := cycleBody(t, req).Get("events").List
		if len(events) != 1 || events[0].Get("eventUuid").MustString() != "b" {
			t.Fatal("replayed a marked row")
		}
		return cycleReply(200, `{"results":[{"eventUuid":"b","status":"DUPLICATE"}]}`), nil
	}))
	jwrWant(t, replay.patch, "1", "lastOutboxBatchCount")
	h.check("SELECT delivered_at FROM sync_outbox WHERE event_uuid='a'", "2026-01-02T12:00:00.000Z")
	h.run(cfTransport(cycleUnexpected))
}

func TestSyncOutboxCycleWireNormalization(t *testing.T) {
	h := newCycleRig(t)
	h.b.historyExec(t, cycleInsert+`('s','VALVE_SCHEDULE','key','DELETE','{"deleted_at":"2025-12-31 01:02:03.4"}',1,'01'),
 ('a','VALVE_ACTUATION','key','UPDATE','{"cancel_reason":"`+strings.Repeat("x", 300)+`"}',2,'02')`)
	h.run(cfTransport(func(req *http.Request) (*http.Response, error) {
		e := cycleBody(t, req).Get("events").List
		jwrWant(t, e[0], `"2025-12-31T01:02:03.400Z"`, "payload", "deleted_at")
		text := e[1].Get("payload").Get("cancel_reason")
		if len(text.Text) != 255 || !strings.HasSuffix(text.MustString(), "…[truncated]") {
			t.Fatal("truncation")
		}
		return cycleReply(500, ""), nil
	}))
	h.check("SELECT length(json_extract(payload_json,'$.cancel_reason')) FROM sync_outbox WHERE event_uuid='a'", "300")
}

func TestSyncOutboxCycleConcurrent(t *testing.T) {
	h := newCycleRig(t)
	h.seed("a")
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	ctx := t.Context()
	go func() {
		r, err := h.b.runOutboxCycle(ctx, cfTransport(func(*http.Request) (*http.Response, error) {
			close(entered)
			<-release
			return cycleReply(200, cycleOne), nil
		}), func() time.Time { return h.now }, jsvalue.Value{}, false)
		if err == nil && !r.followUp {
			err = errors.New("overlap was not recorded")
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatal("no request", err)
	case <-entered:
	}
	// The dispatcher must not hold the farm gate or the write lock here.
	unlocked := h.b.writes.TryLock()
	if unlocked {
		h.b.writes.Unlock()
	}
	r, err := h.b.runOutboxCycle(ctx, cfTransport(cycleUnexpected), func() time.Time { return h.now }, jsvalue.Value{}, false)
	close(release)
	firstErr := <-done
	if err != nil || firstErr != nil || !unlocked || r.patch.Kind != jsvalue.Undefined {
		t.Fatal("concurrent dispatch", err, firstErr, unlocked)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NOT NULL", "1")
}
