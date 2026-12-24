package main

import (
	"net/http"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

const peerContextJSON = `{"server_url":"https://cloud.invalid","cloud_user_id":"42","gateway_device_eui":"` + jwrTestGateway + `","installation_uuid":"` + grantAdmin + `"}`
const peerCaps = "SELECT coalesce(peer_capabilities_json,'NULL') FROM sync_link_state WHERE peer_node='cloud'"
const peerNulls = "SELECT (peer_capabilities_json IS NULL)+(peer_capabilities_context_json IS NULL)+(peer_capabilities_request_id IS NULL) FROM sync_link_state WHERE peer_node='cloud'"
const peerSupported = `["conditional_irrigation_v1"]`

// support stores an accepted answer for the current link context.
func (h *cycleRig) support(caps string) {
	h.t.Helper()
	h.b.historyExec(h.t, "UPDATE sync_link_state SET peer_capabilities_json='"+caps+"',peer_capabilities_request_id='prior',peer_capabilities_context_json='"+peerContextJSON+"'")
}

func (h *cycleRig) requestID() string {
	h.t.Helper()
	return jwrDB(h.t, h.b, "SELECT coalesce(peer_capabilities_request_id,'') FROM sync_link_state WHERE peer_node='cloud'")
}

// peerSend runs one flush (of a new event) or one bootstrap and returns the
// path it used.
func (h *cycleRig) peerSend(bootstrap bool, code int, capabilities string, during string) (path string, result outboxResult) {
	h.t.Helper()
	tr := cfTransport(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		if during != "" {
			h.b.historyExec(h.t, during)
		}
		if bootstrap {
			return cycleReply(code, `{"success":true`+capabilities+`}`), nil
		}
		return cycleReply(code, `{"results":[{"eventUuid":"a","status":"RETRYABLE_ERROR"}]`+capabilities+`}`), nil
	})
	if bootstrap {
		result = h.bootstrap(tr)
		return path, result
	}
	h.b.historyExec(h.t, "DELETE FROM sync_outbox")
	h.seed("a")
	result = h.run(tr)
	return path, result
}

func eachPeerRoute(t *testing.T, fn func(t *testing.T, h *cycleRig, bootstrap bool, plain string)) {
	t.Run("outbox", func(t *testing.T) { fn(t, refreshRig(t), false, cyclePath) })
	t.Run("bootstrap", func(t *testing.T) { fn(t, refreshRig(t), true, bootstrapPath) })
}

// beginPeerRequest: an empty flush captures the context and a new request ID
// without sending, and keeps support only for the same context.
func TestPeerRequestBeginEmptyOutbox(t *testing.T) {
	h := newCycleRig(t)
	tick := func() string {
		h.run(cfTransport(cycleUnexpected))
		h.check("SELECT peer_capabilities_context_json FROM sync_link_state", peerContextJSON)
		h.check("SELECT updated_at FROM sync_link_state", "2026-01-02T12:00:00.000Z")
		return h.requestID()
	}
	first := tick()
	h.check(peerCaps, "NULL")
	if second := tick(); first == "" || second == first {
		t.Fatal("no new request ID", first, second)
	}
	h.support(`["x","conditional_irrigation_v1"]`)
	if tick() == "prior" {
		t.Fatal("request ID kept")
	}
	h.check(peerCaps, `["x","conditional_irrigation_v1"]`)
	for _, change := range []string{
		"peer_capabilities_context_json=replace(peer_capabilities_context_json,'\"42\"','\"43\"')",
		"peer_capabilities_context_json='not json'", "peer_capabilities_context_json=NULL", "peer_capabilities_json='{}'",
	} {
		h.support(peerSupported)
		h.b.historyExec(t, "UPDATE sync_link_state SET "+change)
		tick()
		h.check(peerCaps, "NULL")
	}

	// Nothing is captured before a tick that 0.9 ends earlier.
	h.support(peerSupported)
	if _, err := h.b.runOutboxCycle(t.Context(), cfTransport(cycleUnexpected), func() time.Time { return h.now }, jsvalue.Value{}, true); err != nil {
		t.Fatal(err)
	}
	h.b.historyExec(t, "UPDATE sync_link_state SET linked=0")
	h.run(cfTransport(cycleUnexpected))
	if id := h.requestID(); id != "prior" {
		t.Fatal("captured on a paused or unlinked gateway", id)
	}
}

// acceptPeerCapabilities: each answer replaces the stored list, and an answer
// without a list is an explicit "unsupported". The next request follows it.
func TestPeerRequestAccept(t *testing.T) {
	eachPeerRoute(t, func(t *testing.T, h *cycleRig, bootstrap bool, plain string) {
		guarded := false
		for _, c := range []struct {
			answer, stored string
			supported      bool
		}{
			{`,"supportedSyncCapabilities":["z","conditional_irrigation_v1","z"]`, `["conditional_irrigation_v1","z"]`, true},
			{`,"supported_sync_capabilities":["z"]`, `["z"]`, false},
			{`,"capabilities":["conditional_irrigation_v1"]`, peerSupported, true},
			{``, `[]`, false},
			{`,"supported_sync_capabilities":["conditional_irrigation_v1"]`, peerSupported, true},
			{`,"supportedSyncCapabilities":"conditional_irrigation_v1","capabilities":["conditional_irrigation_v1"]`, `[]`, false},
			{`,"supportedSyncCapabilities":null,"capabilities":["conditional_irrigation_v1"]`, peerSupported, true},
			{`,"supportedSyncCapabilities":[],"capabilities":["conditional_irrigation_v1"]`, `[]`, false},
		} {
			want := plain
			if guarded {
				want += forceConditional
			}
			path, result := h.peerSend(bootstrap, 200, c.answer, "")
			if path != want {
				t.Fatalf("%s: sent to %q, want %q", c.answer, path, want)
			}
			if result.patch.Get("lastError").Get("statusCode").Num == 409 {
				t.Fatal("current answer refused", c.answer)
			}
			h.check(peerCaps, c.stored)
			h.check("SELECT peer_capabilities_context_json FROM sync_link_state", peerContextJSON)
			if h.requestID() == "" {
				t.Fatal("request ID cleared")
			}
			guarded = c.supported
		}
	})
}

// invalidatePeerRequest: only a 404 or 503 of the conditional route clears.
func TestPeerRequestInvalidate(t *testing.T) {
	eachPeerRoute(t, func(t *testing.T, h *cycleRig, bootstrap bool, plain string) {
		for _, c := range []struct {
			code   int
			stored string
			nulls  string
		}{
			{404, peerSupported, "3"}, {503, peerSupported, "3"},
			{500, peerSupported, "0"}, {429, peerSupported, "0"}, {401, peerSupported, "0"},
			{404, `["z"]`, "0"}, {503, `["z"]`, "0"},
		} {
			h.support(c.stored)
			path, result := h.peerSend(bootstrap, c.code, "", "")
			if (path == plain+forceConditional) != (c.stored == peerSupported) {
				t.Fatal("route", path)
			}
			if got := result.patch.Get("lastError").Get("statusCode").Num; got != float64(c.code) {
				t.Fatal("status", got, c.code)
			}
			h.check(peerNulls, c.nulls)
			if c.nulls == "0" {
				h.check(peerCaps, c.stored)
				continue
			}
			// The next request asks on the ordinary route and can regain support.
			if path, _ = h.peerSend(bootstrap, 200, `,"supportedSyncCapabilities":["conditional_irrigation_v1"]`, ""); path != plain {
				t.Fatal("route after invalidation", path)
			}
			h.check(peerCaps, peerSupported)
		}
	})
}

// A newer request ID or another link context makes the answer stale: it marks
// nothing, and neither its capabilities nor its refusal reach the columns.
func TestPeerRequestStale(t *testing.T) {
	const newer = "UPDATE sync_link_state SET peer_capabilities_request_id='newer'"
	const context = "UPDATE sync_link_state SET peer_capabilities_context_json=replace(peer_capabilities_context_json,'\"42\"','\"43\"')"
	const link = "UPDATE sync_link_state SET cloud_user_id='43'"
	eachPeerRoute(t, func(t *testing.T, h *cycleRig, bootstrap bool, plain string) {
		for _, change := range []string{newer, context, link} {
			h.support(peerSupported)
			_, result := h.peerSend(bootstrap, 200, `,"supportedSyncCapabilities":["z"],"token":"obsolete"`, change)
			jwrWant(t, result.patch, "409", "lastError", "statusCode")
			h.check(peerCaps, peerSupported)
			h.check("SELECT count(*) FROM sync_outbox WHERE retry_count<>0 OR delivered_at IS NOT NULL", "0")
			h.check("SELECT count(*) FROM sync_cursor WHERE peer_node='cloud'", "0")
			h.check("SELECT count(*) FROM users WHERE server_sync_token='obsolete'", "0")
			h.b.historyExec(t, "UPDATE sync_link_state SET cloud_user_id='42'")
		}
		for _, change := range []string{newer, link} {
			h.support(peerSupported)
			h.peerSend(bootstrap, 503, "", change)
			h.check(peerNulls, "0")
			h.check(peerCaps, peerSupported)
			h.b.historyExec(t, "UPDATE sync_link_state SET cloud_user_id='42'")
		}
		// The request ID and the context decide alone: a sync token that was
		// refreshed during the request does not keep refused support.
		h.support(peerSupported)
		h.peerSend(bootstrap, 503, "", "UPDATE users SET server_sync_token='refreshed' WHERE id=1")
		h.check(peerNulls, "3")
		// The refusal of an older request is still reported as a refusal.
		h.support(peerSupported)
		_, result := h.peerSend(bootstrap, 503, "", newer)
		jwrWant(t, result.patch, "503", "lastError", "statusCode")
		if h.requestID() != "newer" {
			t.Fatal("older refusal cleared a newer request")
		}
	})
}

// A restarted process has only the database. The route of its first flush or
// bootstrap and the local policy guard follow the answer stored before.
func TestPeerRequestRestart(t *testing.T) {
	eachPeerRoute(t, func(t *testing.T, h *cycleRig, bootstrap bool, plain string) {
		policy := []jsvalue.Value{jsvalue.Obj(jsvalue.Property("condition_policy_uuid", jsvalue.Str("p")))}
		for _, c := range []struct {
			answer, path string
			allowed      bool
		}{
			{`,"supportedSyncCapabilities":["conditional_irrigation_v1"]`, plain + forceConditional, true},
			{`,"supportedSyncCapabilities":["z"]`, plain, false},
		} {
			h.peerSend(false, 200, c.answer, "")
			h.b = &backend{db: h.b.db}
			err := h.b.db.withImmediateTx(t.Context(), func(tx *farmConn) error { return editPeerGate(t.Context(), tx, policy) })
			if (err == nil) != c.allowed {
				t.Fatal("local policy guard after restart", c.answer, err)
			}
			if path, _ := h.peerSend(bootstrap, 500, "", ""); path != c.path {
				t.Fatalf("route after restart %q, want %q", path, c.path)
			}
		}
	})
}
