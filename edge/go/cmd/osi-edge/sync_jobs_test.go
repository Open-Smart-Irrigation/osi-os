package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// The eight cloud timers keep the inject nodes' first run and repeat; the ACK
// flush has no start-up run (once: false).
func TestCloudTimerCadence(t *testing.T) {
	want := map[string][2]time.Duration{
		"cloud-heartbeat":       {5 * time.Second, 60 * time.Second},
		"sync-bootstrap":        {8 * time.Second, 21600 * time.Second},
		"sync-outbox-flush":     {15 * time.Second, 30 * time.Second},
		"sync-pending-commands": {20 * time.Second, 30 * time.Second},
		"sync-history-batch":    {25 * time.Second, 30 * time.Second},
		"command-ack-flush":     {0, 30 * time.Second},
		"sync-history-manifest": {35 * time.Second, 300 * time.Second},
		"sync-token-refresh":    {60 * time.Second, 3600 * time.Second},
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "harness", "timers.json"))
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := jsvalue.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(cloudTimers) != len(want) {
		t.Fatal("cloudTimers", cloudTimers)
	}
	for _, name := range cloudTimers {
		timer, w := timers[name], want[name]
		if timer == nil || timer.boot != w[0] || timer.period != w[1] || timer.next != nil || !timer.ownLocks {
			t.Fatalf("%s: %+v", name, timer)
		}
		// The harness maps each name to its inject and states the repeat.
		entry := mapped.Get(name)
		if entry.Kind != jsvalue.Object || entry.Get("cadence").MustString() != strconv.Itoa(int(w[1]/time.Second))+" s" {
			t.Fatalf("%s: timers.json %s", name, jwrJSON(t, entry))
		}
	}
	for name, timer := range timers {
		// The support worker, weather provider tick and dendrometer daily run
		// also take the read lock around their database steps, not their requests.
		if timer.ownLocks && !strings.Contains(strings.Join(cloudTimers, " "), name) && name != "support-delivery-tick" && name != "weather-provider-tick" && name != dendroDailyCron {
			t.Errorf("%s takes its own locks but is not a cloud timer", name)
		}
	}
}

// A backend without the production adapter (every disposable backend, and
// the harness timer route before runActive) runs none of them.
func TestCloudTimersIdleWithoutAdapter(t *testing.T) {
	b := &backend{}
	for _, name := range cloudTimers {
		if err := b.tick(t.Context(), name); err != nil {
			t.Fatal(name, err)
		}
	}
}

// jobRig is a linked gateway (newCycleRig) with the cloud timers over a
// scripted transport.
func jobRig(t *testing.T, tr http.RoundTripper) *cycleRig {
	t.Helper()
	h := newCycleRig(t)
	h.b.cloudJobs = &cloudJobs{transport: tr, clock: func() time.Time { return h.now }}
	return h
}

func (h *cycleRig) tick(name string) error {
	h.t.Helper()
	return h.b.tick(h.t.Context(), name)
}

// Regression: tick used to hold the write gate's read lock around the job,
// and the job takes it again after its network call. A writer that queued
// in between blocked the second RLock for good.
func TestCloudTimerNoNestedReadLock(t *testing.T) {
	var h *cycleRig
	writer := make(chan struct{})
	h = jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		go func() {
			h.b.writes.Lock()
			h.b.writes.Unlock()
			close(writer)
		}()
		select {
		case <-writer: // no read lock is held across the request
		case <-time.After(5 * time.Second):
			t.Error("a writer could not run during the cloud request")
		}
		return cycleReply(200, `{"results":[{"eventUuid":"a","status":"APPLIED"}]}`), nil
	}))
	h.seed("a")
	done := make(chan error, 1)
	go func() { done <- h.b.tick(t.Context(), "sync-outbox-flush") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the outbox tick deadlocked on the write gate")
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
}

// A timer still running skips its next firing; another sync job meanwhile
// finds the shared delivery lease taken and sends nothing.
func TestCloudTimerOverlap(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != cyclePath {
			return cycleReply(200, `[]`), nil
		}
		if requests.Add(1) == 1 {
			close(entered)
			<-release
		}
		return cycleReply(200, cycleOne), nil
	}))
	h.seed("a")
	done := make(chan error, 1)
	go func() { done <- h.b.tick(t.Context(), "sync-outbox-flush") }()
	<-entered
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	// Only outbox requests count: the poll has its own lane
	// (TestSyncOutboxContention shows it completing during a flush).
	if err := h.tick("sync-pending-commands"); err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatal("outbox requests during the running flush", n)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
}

// Cancellation (service stop) ends the request; nothing is marked, and the
// next run delivers.
func TestCloudTimerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var cancelled atomic.Bool
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if !cancelled.Load() {
			cancelled.Store(true)
			cancel()
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return cycleReply(200, cycleOne), nil
	}))
	h.seed("a")
	_ = h.b.tick(ctx, "sync-outbox-flush") // the cancelled run may report its context error
	if !cancelled.Load() {
		t.Fatal("the flush did not send")
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NULL", "1")
	h.now = h.now.Add(3 * time.Minute) // past the shared lease
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
}

// A peer change while the request is in flight (here a token rotation)
// suppresses the result; the next run under the new peer delivers.
func TestCloudTimerPeerChange(t *testing.T) {
	var h *cycleRig
	var tokens []string
	h = jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		tokens = append(tokens, r.Header.Get("Authorization"))
		if len(tokens) == 1 {
			h.b.historyExec(t, "UPDATE users SET server_sync_token='synthetic-rotated' WHERE id=1")
		}
		return cycleReply(200, cycleOne), nil
	}))
	h.seed("a")
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NULL", "1")
	h.now = h.now.Add(3 * time.Minute)
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
	if len(tokens) != 2 || tokens[1] != "Bearer synthetic-rotated" {
		t.Fatal("tokens", tokens)
	}
}

// A failed delivery leaves the row pending and records the error in
// sync_state; the next run delivers and clears it.
func TestCloudTimerRetry(t *testing.T) {
	var calls atomic.Int32
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return cycleReply(503, `{"message":"busy"}`), nil
		}
		return cycleReply(200, cycleOne), nil
	}))
	h.seed("a")
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NULL", "1")
	if h.b.cloudJobs.prior().Get("lastError").Kind != jsvalue.Object {
		t.Fatal("the failure is not in sync_state", jwrJSON(t, h.b.cloudJobs.prior()))
	}
	h.now = h.now.Add(3 * time.Minute)
	if err := h.tick("sync-outbox-flush"); err != nil {
		t.Fatal(err)
	}
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NOT NULL", "1")
}

// sync_state is Object.assign({}, current, patch); a worker's prior is a copy.
func TestCloudSyncStateMerge(t *testing.T) {
	j := &cloudJobs{}
	p := jsvalue.Property
	j.merge(jsvalue.Obj(p("a", jsvalue.Num(1)), p("b", jsvalue.Str("x"))))
	j.merge(jsvalue.Value{})
	j.merge(jsvalue.Obj(p("b", jsvalue.Nil()), p("c", jsvalue.Bool(true))))
	prior := j.prior()
	prior.Set(p("a", jsvalue.Num(9)))
	jwrWant(t, j.prior(), `{"a":1,"b":null,"c":true}`)
}

// Every cloud MQTT dial, reconnects included, needs the current link.
func TestCloudDialGate(t *testing.T) {
	h := newCycleRig(t)
	ctx := t.Context()
	open := func() error { return nil }
	if err := h.b.cloudDialGate(ctx, open)(); err != nil {
		t.Fatal("linked", err)
	}
	refused := errors.New("process fence")
	if err := h.b.cloudDialGate(ctx, func() error { return refused })(); !errors.Is(err, refused) {
		t.Fatal("the process fence comes first", err)
	}
	h.b.accountChanges = &accountChanges{}
	h.b.accountChanges.active.Store(true)
	if !errors.Is(h.b.cloudDialGate(ctx, open)(), errGatewayUnlinked) {
		t.Fatal("an account change in progress")
	}
	h.b.accountChanges.active.Store(false)
	t.Setenv("DEVICE_EUI_CONFIDENCE", "provisional")
	if err := h.b.cloudDialGate(ctx, open)(); err != nil {
		t.Fatal("provisional confidence must not block MQTT", err)
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", " ")
	cold := h.b.cloudDialGate(ctx, open)
	if !errors.Is(cold(), errGatewayUnlinked) {
		t.Fatal("no MQTT password")
	}
	t.Setenv("DEVICE_MQTT_PASSWORD", "synthetic-mqtt-password")
	if !errors.Is(cold(), errGatewayUnlinked) {
		t.Fatal("started unlinked")
	}
	dial := h.b.cloudDialGate(ctx, open)
	for _, sql := range []string{
		"UPDATE installation_identity SET recovery_state='BLOCKED', recovery_operation_uuid='synthetic'",
		"DELETE FROM sync_link_state",
		"UPDATE users SET server_url=NULL,server_sync_token=NULL,server_linked_at=NULL",
	} {
		h.b.historyExec(t, sql)
		if err := dial(); err != nil || !h.b.cloudLinked() {
			t.Fatal(sql, err)
		}
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", t.TempDir())
	for _, path := range []string{accountJournalPath, "/var/run/osi-node-red-restart-requests/account_link-x.json", "/var/run/osi-node-red-restart-requests/account_unlink-x.json", statsRestartPath} {
		file := imagePath(path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(dial(), errGatewayUnlinked) || h.b.cloudLinked() {
			t.Fatal(path)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := dial(); err != nil {
			t.Fatal(path, err)
		}
	}
}
