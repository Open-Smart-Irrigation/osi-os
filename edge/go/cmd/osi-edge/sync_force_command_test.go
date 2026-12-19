package main

// FORCE_EDGE_SYNC from a stock poll (cs-reg-cloud-fn :54-66 at de8abaa0)
// and the manual route's queued commands through the item 5 dispatcher.
// Synthetic only: a disposable database, recorded notices and in-process
// transports for a cloud that does not exist.

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// forceItem is a cloud FORCE_EDGE_SYNC for local user 1 (the rig's linked
// row), in the cloud's camel-case shape.
func forceItem(id, user string) string {
	return `{"commandId":` + id + `,"commandType":"FORCE_EDGE_SYNC","eventUuid":"fs` + id + `","aggregateType":"GATEWAY","payload":{"cloudUserId":` + user + `}}`
}

type forceJobs struct {
	*dispatchJobs
	fmu     sync.Mutex
	forced  []string
	served  string
	onForce func(r *http.Request)
	logs    *lockedLog
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// newForceJobs is the stock dispatch rig with the account adapter and a
// manual sync whose cloud answers the refresh, bootstrap, outbox and the
// force poll (served).
func newForceJobs(t *testing.T) *forceJobs {
	t.Helper()
	d := newDispatchJobs(t)
	historyRun(t, d.b, "UPDATE users SET server_url='https://cloud.invalid',server_sync_token='synthetic' WHERE id=1",
		"UPDATE sync_link_state SET link_attempt_json=NULL WHERE peer_node='cloud'")
	f := &unlinkRecorder{config: accountMQTT{host: sql.NullString{String: "cloud.invalid", Valid: true}, password: sql.NullString{String: "synthetic", Valid: true}}}
	d.b.accountChanges = &accountChanges{io: f, now: func() time.Time { return d.now }, operationID: func() string { return "op1" }}
	h := &forceJobs{dispatchJobs: d, served: "[]", logs: &lockedLog{}}
	d.b.forceSync = &forceAdapter{life: t.Context(), transport: cfTransport(func(r *http.Request) (*http.Response, error) {
		h.fmu.Lock()
		h.forced = append(h.forced, r.Method+" "+r.URL.RequestURI())
		body, hook := h.served, h.onForce
		h.fmu.Unlock()
		if hook != nil {
			hook(r)
		}
		if r.URL.Host != "cloud.invalid" || r.URL.Scheme != "https" {
			t.Error("unexpected endpoint")
			return cycleUnexpected(r)
		}
		if r.URL.RequestURI() == forcePollPath {
			return cycleReply(200, body), nil
		}
		return forceOK(r)
	})}
	saved := log.Writer()
	log.SetOutput(h.logs)
	t.Cleanup(func() { log.SetOutput(saved) })
	return h
}

func (h *forceJobs) serveForce(body string) {
	h.fmu.Lock()
	h.served = body
	h.fmu.Unlock()
}

// requests waits for the internal runs, then returns and clears the
// requests the manual sync made.
func (h *forceJobs) requests() []string {
	h.b.forceSync.internal.Wait()
	h.fmu.Lock()
	defer h.fmu.Unlock()
	out := h.forced
	h.forced = nil
	return out
}

func (h *forceJobs) runs() int {
	n := 0
	for _, r := range h.requests() {
		if r == "POST "+forceRefreshPath {
			n++
		}
	}
	return n
}

func forceAck(id, result, status, reason, extra string) string {
	quoted := func(v string) string {
		if v == "" {
			return "null"
		}
		return `"` + v + `"`
	}
	return `{"commandId":` + id + `,"eventUuid":"fs` + id + `","aggregateType":"GATEWAY","aggregateKey":"` + jwrTestGateway + `","commandType":"FORCE_EDGE_SYNC","status":"` + status + `","result":"` + result +
		`","appliedAt":"2026-01-02T12:00:00.000Z","requestedSyncVersion":null,"appliedSyncVersion":null,"duplicate":false,"reason":` + quoted(reason) + `,"detail":` + quoted(reason) + extra + `}`
}

// A FORCE_EDGE_SYNC answers SUCCESS (APPLIED) with its ledger row and
// answer committed before the manual sync sends its first request; the run
// then refreshes, bootstraps, delivers and polls once, in its own
// goroutine. A FORCE_EDGE_SYNC the run's own poll fetches (snake case; the
// camel-case one Run Force Sync drops at :1458) replays the stored answer
// and starts no second run; a redelivery by the timer does the same.
func TestSyncPendingStockForce(t *testing.T) {
	h := newForceJobs(t)
	committed := ""
	h.onForce = func(r *http.Request) {
		if committed == "" {
			committed = jwrDB(t, h.b, "SELECT json_array((SELECT count(*) FROM applied_commands WHERE command_id='95'),(SELECT count(*) FROM command_ack_outbox WHERE command_id='95'))")
		}
	}
	h.serveForce(`{"commands":[` + forceItem("95", "1") + `,{"command_id":95,"command_type":"FORCE_EDGE_SYNC","event_uuid":"fs95","payload":{"cloudUserId":1}}]}`)
	h.serve("[" + forceItem("95", "1") + "]")
	h.pollTick()
	got := h.requests()
	want := []string{"POST " + forceRefreshPath, "POST " + bootstrapPath, "GET " + forcePollPath}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatal(got)
	}
	if committed != "[1,1]" {
		t.Fatal("answer not committed before the run:", committed)
	}
	applied := forceAck("95", "APPLIED", "ACKED", "", "")
	h.check(pendingAck("95"), applied)
	h.check("SELECT count(*) FROM applied_commands WHERE command_id='95'", "1")
	notices := h.notices()
	if len(notices) != 2 || notices[0] != notices[1] || notices[0] != "devices/"+jwrTestGateway+"/command_ack "+applied {
		t.Fatal(notices)
	}

	h.serve("[" + forceItem("95", "1") + "]")
	h.pollTick()
	if n := h.runs(); n != 0 {
		t.Fatal("redelivery ran", n)
	}
	if n := h.notices(); len(n) != 3 || n[2] != notices[0] {
		t.Fatal(n)
	}
}

// Without a positive cloudUserId the command answers FAILED (retryable, no
// ledger row) and runs nothing; a redelivery answers again. A cloudUserId
// that is not a local users.id answers SUCCESS and the run finds no linked
// account (0.9 defect, kept): no request, logged.
func TestSyncPendingForceUser(t *testing.T) {
	h := newForceJobs(t)
	for range 2 {
		h.serve("[" + forceItem("96", "0") + "]")
		h.pollTick()
		h.check(pendingAck("96"), forceAck("96", "FAILED_RETRYABLE", "FAILED_RETRYABLE", "Missing cloud user id for FORCE_EDGE_SYNC", ""))
		h.check("SELECT count(*) FROM applied_commands", "0")
		if got := h.requests(); len(got) != 0 {
			t.Fatal(got)
		}
		historyRun(t, h.b, "DELETE FROM command_ack_outbox")
	}
	h.serve("[" + forceItem("97", "42") + "]")
	h.pollTick()
	h.check(pendingAck("97"), forceAck("97", "APPLIED", "ACKED", "", ""))
	if got := h.requests(); len(got) != 0 {
		t.Fatal(got)
	}
	if !strings.Contains(h.logs.String(), "internal force sync: 400 No linked OSI Server account found for manual sync") {
		t.Fatal(h.logs.String())
	}
}

// A manual sync in progress (forceSync.mu) or another outbox delivery (the
// lease) skips the internal run with a log line; the answer stands.
func TestSyncPendingForceBusy(t *testing.T) {
	h := newForceJobs(t)
	h.b.forceSync.mu.Lock()
	h.serve("[" + forceItem("98", "1") + "]")
	h.pollTick()
	h.b.forceSync.internal.Wait()
	h.b.forceSync.mu.Unlock()
	h.check(pendingAck("98"), forceAck("98", "APPLIED", "ACKED", "", ""))
	if got := h.requests(); len(got) != 0 {
		t.Fatal(got)
	}
	if !strings.Contains(h.logs.String(), "internal force sync skipped: sync already in progress") {
		t.Fatal(h.logs.String())
	}
	gen := h.b.outboxDelivery.claim(h.now, false)
	if gen == 0 {
		t.Fatal("lease")
	}
	h.serve("[" + forceItem("99", "1") + "]")
	h.pollTick()
	h.b.forceSync.internal.Wait()
	h.b.outboxDelivery.release(gen, nil)
	h.check(pendingAck("99"), forceAck("99", "APPLIED", "ACKED", "", ""))
	if got := h.requests(); len(got) != 0 {
		t.Fatal(got)
	}
	if !strings.Contains(h.logs.String(), "internal force sync: 409 Sync already in progress") {
		t.Fatal(h.logs.String())
	}
}

// The manual route answers first; its queued commands then go to the
// dispatcher, in cloud order. A work_request_status the force poll fetched
// is refused as an unregistered type (Reject Indefinite Open), not applied.
func TestSyncForceRouteDispatch(t *testing.T) {
	h := newForceJobs(t)
	h.serveForce(`{"commands":[{"commandId":5,"commandType":"work_request_status","payload":{"commandType":"bad","commandId":2}},` + flagItem + `]}`)
	got := h.request(t, "POST", forcePath, h.admin, "", 200)
	jwrWant(t, got, "2", "pendingCommands", "queuedCount")
	h.check(flagRow, "[1,1,1,1,1,12]")
	h.check("SELECT group_concat(command_id||':'||json_extract(payload_json,'$.result'),' ') FROM (SELECT * FROM command_ack_outbox ORDER BY id)", "5:REJECTED_PERMANENT")
	h.check("SELECT json_extract(payload_json,'$.reason') FROM command_ack_outbox WHERE command_id='5'", "unknown_command_type")
	n := h.notices()
	if len(n) != 2 || !strings.Contains(n[0], `"commandId":5,`) || !strings.Contains(n[1], `"commandId":84,`) {
		t.Fatal(n)
	}
}

// The queued commands need the caller still to be the verified peer with
// no account change since the run began; otherwise they stay pending in
// the cloud and nothing is answered.
func TestSyncForceRouteDispatchStale(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(h *forceJobs)
	}{
		{"account", func(h *forceJobs) { h.b.fences.accountCommitted() }},
		{"server", func(h *forceJobs) {
			historyRun(h.t, h.b, "UPDATE users SET server_url='https://other.invalid' WHERE id=1")
		}},
		{"epoch", func(h *forceJobs) { h.b.cloudJobs.accountCommitted() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newForceJobs(t)
			h.serveForce(`{"commands":[` + flagItem + `]}`)
			r := httptest.NewRequest("POST", forcePath, nil)
			r.Header.Set("Authorization", h.admin)
			w := &flushHook{ResponseRecorder: httptest.NewRecorder(), flushed: func() { tc.change(h) }}
			h.b.ServeHTTP(w, r)
			if w.Code != 200 || w.calls != 1 {
				t.Fatal(w.Code, w.calls)
			}
			h.untouched(tc.name)
			if !strings.Contains(h.logs.String(), "manual sync: account changed, 1 queued command(s) left pending") {
				t.Fatal(h.logs.String())
			}
		})
	}
}

// A client that disconnects cancels its run (known difference: 0.9
// finishes it). Nothing is dispatched, the lease and the run lock are
// free again, and the next request runs.
func TestSyncForceRouteCancel(t *testing.T) {
	h := newForceJobs(t)
	h.serveForce(`{"commands":[` + flagItem + `]}`)
	ctx, cancel := context.WithCancel(t.Context())
	h.onForce = func(r *http.Request) {
		if r.URL.Path == bootstrapPath {
			cancel()
		}
	}
	r := httptest.NewRequest("POST", forcePath, nil).WithContext(ctx)
	r.Header.Set("Authorization", h.admin)
	w := httptest.NewRecorder()
	h.b.ServeHTTP(w, r)
	if w.Code != 500 || w.Body.String() != `{"error":"Outbox lookup failed"}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if got := h.requests(); strings.Join(got, ",") != "POST "+forceRefreshPath+",POST "+bootstrapPath {
		t.Fatal(got)
	}
	h.untouched("cancelled")
	h.onForce = nil
	h.request(t, "POST", forcePath, h.admin, "", 200)
	h.check(flagRow, "[1,1,1,1,1,12]")
}

// flushHook runs flushed when the handler flushes its answer: after the
// response, before the queued commands are dispatched.
type flushHook struct {
	*httptest.ResponseRecorder
	flushed func()
	calls   int
}

func (w *flushHook) Flush() {
	w.calls++
	w.ResponseRecorder.Flush()
	w.flushed()
}
