package main

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// F128: every answer of the zone create and delete routes reaches
// sync-outbox-flush-link-out-zone, which wakes Coalesce Outbox Flush (200 ms
// debounce, 750 ms minimum gap, one pending flush shared with the outbox
// follow-ups). Go sends the same wake through followUpWait. The tests below
// never call tick: the flush they observe is the one the route started.

type flushRecorder struct {
	mu  sync.Mutex
	ops []string
}

func (f *flushRecorder) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ops)
}

func zoneFlushRig(t *testing.T) (*cycleRig, *flushRecorder) {
	t.Helper()
	f := &flushRecorder{}
	h := jobRig(t, cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != cyclePath {
			t.Errorf("unexpected cloud request %s", r.URL.Path)
			return cycleReply(500, `{}`), nil
		}
		var results []string
		f.mu.Lock()
		for _, event := range cycleBody(t, r).Get("events").List {
			f.ops = append(f.ops, event.Get("op").MustString())
			results = append(results, `{"eventUuid":"`+event.Get("eventUuid").MustString()+`","status":"APPLIED"}`)
		}
		f.mu.Unlock()
		return cycleReply(200, `{"results":[`+strings.Join(results, ",")+`]}`), nil
	}))
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	return h, f
}

// waitForOp waits until a flush has sent op and marked every such row
// delivered.
func waitForOp(t *testing.T, h *cycleRig, f *flushRecorder, op string) {
	t.Helper()
	waitFor(t, "an outbox flush carrying "+op, func() bool {
		return slices.Contains(f.seen(), op) &&
			jwrDB(t, h.b, "SELECT COUNT(*) FROM sync_outbox WHERE op=? AND delivered_at IS NULL", op) == "0"
	})
}

func TestZoneCreateFlushesOutbox(t *testing.T) {
	for _, scoped := range []string{"1", ""} {
		t.Run("scoped="+scoped, func(t *testing.T) {
			h, f := zoneFlushRig(t)
			t.Setenv("OSI_SCOPED_ACCESS", scoped)
			h.b.cloudJobs.timers = t.Context()
			h.request(t, "POST", "/api/irrigation-zones", h.admin, `{"name":"East"}`, 201)
			waitForOp(t, h, f, "ZONE_UPSERTED")
		})
	}
}

func TestZoneDeleteFlushesOutbox(t *testing.T) {
	h, f := zoneFlushRig(t)
	h.b.cloudJobs.timers = t.Context()
	h.request(t, "DELETE", "/api/irrigation-zones/1", h.admin, "", 200)
	waitForOp(t, h, f, "ZONE_DELETED")
	// A refused delete is an answer of the router too: it wakes the flush,
	// which finds nothing to send.
	h.request(t, "DELETE", "/api/irrigation-zones/1", h.admin, "", 404)
}

// Without running timers (a disposable backend, the harness before
// runActive) the routes start no flush; the next timer tick sends the rows.
func TestZoneRoutesWithoutTimersStartNoFlush(t *testing.T) {
	h, f := zoneFlushRig(t)
	h.request(t, "POST", "/api/irrigation-zones", h.admin, `{"name":"East"}`, 201)
	h.request(t, "DELETE", "/api/irrigation-zones/1", h.admin, "", 200)
	time.Sleep(followMinGap + followDebounce + 250*time.Millisecond)
	if ops := f.seen(); len(ops) != 0 {
		t.Fatalf("flush without timers: %v", ops)
	}
	h.check("SELECT COUNT(DISTINCT op) FROM sync_outbox WHERE op IN ('ZONE_UPSERTED','ZONE_DELETED') AND delivered_at IS NULL", "2")
	h.check("SELECT COUNT(*) FROM sync_outbox WHERE delivered_at IS NOT NULL", "0")
}
