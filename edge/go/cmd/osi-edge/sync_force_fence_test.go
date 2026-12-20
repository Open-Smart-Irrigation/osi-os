package main

// A committed account change during a manual sync (Neon B2) and between a
// FORCE_EDGE_SYNC answer and its run. The commit hook bumps the account
// generation and the sync_state epoch (account_production.go); a relink to
// the same peer changes nothing else, so only those two can fence the run.
// Synthetic only: the in-process cloud of newForceJobs.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// forceWrites is every row the manual sync writes: the token a refresh
// rotates, the outbox marks, the bootstrap cursor, the queued flag command
// and the stored sync_state.
const forceWrites = `SELECT json_array((SELECT server_sync_token FROM users WHERE id=1),
 (SELECT count(*) FROM sync_outbox WHERE delivered_at IS NOT NULL OR retry_count>0),
 (SELECT count(*) FROM sync_cursor), (SELECT sync_version FROM devices WHERE deveui='A840410000000001'))`

func relinkSamePeer(h *forceJobs) {
	h.b.fences.accountCommitted()
	h.b.cloudJobs.accountCommitted()
}

func TestSyncForceRouteAccountFence(t *testing.T) {
	stages := map[string]string{"refresh": forceRefreshPath, "bootstrap": bootstrapPath, "outbox": cyclePath, "poll": forcePollPath}
	for _, link := range []string{"linked", "legacy"} {
		for _, stage := range []string{"none", "refresh", "bootstrap", "outbox", "poll"} {
			t.Run(link+"/"+stage, func(t *testing.T) {
				h := newForceJobs(t)
				if link == "legacy" {
					// No current link row: checkPeer has no captured peer to compare.
					historyRun(t, h.b, "DELETE FROM sync_link_state WHERE peer_node='cloud'")
				}
				h.seed("a")
				h.serveForce(`{"commands":[` + flagItem + `]}`)
				before := jwrDB(t, h.b, forceWrites)
				state := h.b.cloudJobs.prior()
				at := ""
				h.onForce = func(r *http.Request) {
					if at == "" && r.URL.RequestURI() == stages[stage] {
						at = jwrDB(t, h.b, forceWrites)
						relinkSamePeer(h)
					}
				}
				w := historyPreferenceRequest(h.b, "POST", forcePath, h.admin, "", "")
				after := jwrDB(t, h.b, forceWrites)
				t.Logf("%s: %d %s", stage, w.Code, w.Body.String())
				if stage == "none" {
					// Positive control: the run writes.
					// Without a link row there is no verified peer to dispatch to.
					dispatched := map[string]string{"linked": ",12]", "legacy": ",9]"}[link]
					if after == before || !strings.HasPrefix(after, `["rotated",1,1`) || !strings.HasSuffix(after, dispatched) {
						t.Fatal("no write without an account change:", before, after)
					}
					return
				}
				if at == "" {
					t.Fatal("the run never reached", stage)
				}
				if after != at {
					t.Fatalf("written after the account change at %s: %s -> %s", stage, at, after)
				}
				was, _ := jsvalue.Stringify(state)
				now, _ := jsvalue.Stringify(h.b.cloudJobs.prior())
				if string(was) != string(now) {
					t.Fatal("sync_state written across the account change")
				}
			})
		}
	}
}

// A relink between the FORCE_EDGE_SYNC answer and the start of its run.
// The run's first clock read (runForce) commits it: the answer is already
// stored (it would be refused otherwise), and the run belongs to the
// account that polled, so it sends nothing and logs a stale refusal.
func TestSyncPendingForceAccountGap(t *testing.T) {
	h := newForceJobs(t)
	now := h.b.accountChanges.now
	relinked := false
	h.b.accountChanges.now = func() time.Time {
		if !relinked {
			relinked = true
			relinkSamePeer(h)
		}
		return now()
	}
	h.serve("[" + forceItem("95", "1") + "]")
	h.pollTick()
	h.b.forceSync.internal.Wait()
	if !relinked {
		t.Fatal("the run never started")
	}
	h.check(pendingAck("95"), forceAck("95", "APPLIED", "ACKED", "", ""))
	if got := h.requests(); len(got) != 0 {
		t.Fatal("ran across the account change:", got)
	}
	if !strings.Contains(h.logs.String(), "internal force sync: 409 Peer capture context is stale") {
		t.Fatal(h.logs.String())
	}
}
