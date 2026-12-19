package main

import (
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const forceRefreshPath = "/auth/refresh-sync"
const forcePollPath = "/api/v1/sync/gateways/" + jwrTestGateway + "/pending-commands?limit=50"
const forceConditional = "/conditional-irrigation-v1"
const forceRotation = `{"token":"rotated","syncTokenExpiresAt":5678}`
const forceCapabilities = `{"supportedSyncCapabilities":["z","conditional_irrigation_v1","z"]}`
const forceStored = "SELECT server_sync_token FROM users WHERE id=1"

type forceRig struct {
	*cycleRig
	commands []jsvalue.Value
	paths    []string
}

func newForceRig(t *testing.T) *forceRig {
	t.Helper()
	base, _ := unlinkFixture(t)
	h := &forceRig{cycleRig: base}
	historyRun(t, h.b, "UPDATE sync_link_state SET link_attempt_json=NULL WHERE peer_node='cloud'", "DELETE FROM sync_outbox")
	h.b.forceSync = &forceAdapter{transport: cfTransport(cycleUnexpected), record: func(cmd jsvalue.Value) { h.commands = append(h.commands, cmd) }}
	return h
}

func (h *forceRig) runForce(token string, status int, respondTo cfTransport) jsvalue.Value {
	h.t.Helper()
	h.paths = nil
	h.b.forceSync.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		h.paths = append(h.paths, r.URL.RequestURI())
		if r.URL.Host != "cloud.invalid" || r.URL.Scheme != "https" {
			h.t.Fatal("unexpected endpoint")
		}
		if _, ok := r.Context().Deadline(); !ok {
			h.t.Fatal("missing deadline")
		}
		if r.URL.RequestURI() == forcePollPath {
			if r.Method != "GET" || r.Body != nil {
				h.t.Fatal("poll shape")
			}
		} else if r.Method != "POST" {
			h.t.Fatal(r.Method)
		}
		if (r.Header.Get("X-OSI-Sync-Protocol") == "2") != (r.Method == "GET" || strings.HasPrefix(r.URL.Path, cyclePath)) {
			h.t.Fatal("protocol")
		}
		return respondTo(r)
	})
	return h.request(h.t, "POST", forcePath, token, "", status)
}

func (h *forceRig) expect(paths ...string) {
	h.t.Helper()
	if strings.Join(h.paths, ",") != strings.Join(paths, ",") {
		h.t.Fatal(h.paths)
	}
}

func forceOK(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case forceRefreshPath:
		return cycleReply(200, forceRotation), nil
	case bootstrapPath:
		return cycleReply(200, bootstrapOK), nil
	case cyclePath:
		return cycleReply(200, cycleOne), nil
	}
	if r.URL.RequestURI() == forcePollPath {
		return cycleReply(200, "[]"), nil
	}
	return cycleUnexpected(r)
}

func TestSyncForceRouteGuard(t *testing.T) {
	h := newForceRig(t)
	f := h.b.forceSync
	h.b.forceSync = nil
	if w := historyPreferenceRequest(h.b, "POST", forcePath, h.admin, "", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	h.b.forceSync = f
	jwrWant(t, h.runForce("", 401, cycleUnexpected), `{"message":"Unauthorized"}`)
	h.runForce("Bearer malformed", 401, cycleUnexpected)
	jwrWant(t, h.runForce(h.collab, 403, cycleUnexpected), `{"message":"Forbidden"}`)
	h.b.historyExec(t, "UPDATE users SET auth_mode='local' WHERE id=1")
	jwrWant(t, h.runForce(h.admin, 400, cycleUnexpected), `{"error":"No linked OSI Server account found for manual sync"}`)
	h.b.historyExec(t, "UPDATE users SET auth_mode='server',server_sync_token=NULL WHERE id=1")
	jwrWant(t, h.runForce(h.admin, 400, cycleUnexpected), `{"error":"Missing OSI Server sync configuration"}`)
	h.b.accountChanges.io.(*unlinkRecorder).queued = true
	h.runForce(h.admin, 503, cycleUnexpected)
	h.check("SELECT peer_capabilities_request_id FROM sync_link_state WHERE peer_node='cloud'", "n")
	// Legacy: Auth Error Response's one message for every bearer refusal.
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	jwrWant(t, h.runForce("", 401, cycleUnexpected), `{"message":"Authentication request failed"}`)
	jwrWant(t, h.runForce("Bearer malformed", 401, cycleUnexpected), `{"message":"Authentication request failed"}`)
}

func TestSyncForceRouteCaller(t *testing.T) {
	h := newForceRig(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	historyRun(t, h.b, "UPDATE users SET server_sync_token='caller',server_sync_token_expires_at=9999999999999 WHERE id=2", "UPDATE users SET server_linked_at='z' WHERE id=1")
	got := h.runForce(h.collab, 200, func(r *http.Request) (*http.Response, error) {
		want := "Bearer rotated"
		switch r.URL.Path {
		case forceRefreshPath:
			want = "Bearer caller"
			jwrWant(t, cycleBody(t, r), "{}")
		case bootstrapPath:
			body := cycleBody(t, r)
			if body.Get("zoneAgronomy").Kind != jsvalue.Undefined || body.Get("irrigationPolicies").Kind != jsvalue.Undefined {
				t.Fatal("unexpected payload")
			}
			jwrWant(t, body, `"`+grantAdmin+`"`, "gatewayIdentity", "installationUuid")
			h.check("SELECT server_sync_token FROM users WHERE id=2", "caller")
		default:
			want = "Bearer final"
		}
		if r.Header.Get("Authorization") != want {
			t.Fatal("wrong account or rotation")
		}
		if r.URL.Path == bootstrapPath {
			return cycleReply(201, `{"token":"final","syncTokenExpiresAt":9876,"applied":3,"skipped":1}`), nil
		}
		return forceOK(r)
	})
	h.expect(forceRefreshPath, bootstrapPath, forcePollPath)
	h.check(forceStored, "synthetic")
	h.check("SELECT server_sync_token||':'||server_sync_token_expires_at FROM users WHERE id=2", "final:9876")
	h.check("SELECT last_full_backfill_at FROM sync_cursor WHERE peer_node='cloud'", strings.Trim(bootstrapAt, `"`))
	jwrWant(t, got, "3", "bootstrap", "applied")
	jwrWant(t, got, "1", "bootstrap", "skipped")
	jwrWant(t, got, "5678", "refresh", "syncTokenExpiresAt")
	jwrWant(t, got, "null", "lastError")
	jwrWant(t, got, bootstrapAt, "forcedAt")
}

func TestSyncForceRoutePeer(t *testing.T) {
	h := newForceRig(t)
	h.b.historyExec(t, cycleInsert+`('a','IRRIGATION_POLICY','p','IRRIGATION_POLICY_UPSERTED','{}',1,'a')`)
	for i := 0; i < 2; i++ {
		got := h.runForce(h.admin, 200, func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.Path, bootstrapPath) {
				v := cycleBody(t, r)
				if (v.Get("irrigationPolicies").Kind == jsvalue.Array) != (i == 1) {
					t.Fatal("capability gate")
				}
				return cycleReply(200, forceCapabilities), nil
			}
			if r.URL.Path == cyclePath+forceConditional {
				return cycleReply(200, cycleOne), nil
			}
			return forceOK(r)
		})
		h.check("SELECT peer_capabilities_json FROM sync_link_state WHERE peer_node='cloud'", `["conditional_irrigation_v1","z"]`)
		if i == 0 {
			h.expect(forceRefreshPath, bootstrapPath, forcePollPath)
			jwrWant(t, got, "1", "outbox", "pendingAfter")
		} else {
			h.expect(forceRefreshPath, bootstrapPath+forceConditional, cyclePath+forceConditional, forcePollPath)
			jwrWant(t, got, "1", "outbox", "applied")
		}
	}
}

func TestSyncForceRouteInvalidation(t *testing.T) {
	h := newForceRig(t)
	for _, endpoint := range []string{bootstrapPath, cyclePath} {
		h.runForce(h.admin, 200, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == bootstrapPath {
				return cycleReply(200, forceCapabilities), nil
			}
			return forceOK(r)
		})
		h.seed("a")
		got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == endpoint+forceConditional {
				return cycleReply(503, "{}"), nil
			}
			if r.URL.Path == bootstrapPath+forceConditional {
				return cycleReply(200, forceCapabilities), nil
			}
			return forceOK(r)
		})
		jwrWant(t, got, "503", "lastError", "statusCode")
		if endpoint == bootstrapPath {
			h.expect(forceRefreshPath, bootstrapPath+forceConditional)
		} else {
			h.expect(forceRefreshPath, bootstrapPath+forceConditional, cyclePath+forceConditional, forcePollPath)
		}
		h.check("SELECT count(*) FROM sync_link_state WHERE peer_node='cloud' AND linked=1 AND peer_capabilities_json IS NULL AND peer_capabilities_request_id IS NULL AND peer_capabilities_context_json IS NULL", "1")
		h.b.historyExec(t, "DELETE FROM sync_outbox")
	}
}

func TestSyncForceRouteStale(t *testing.T) {
	for _, mutation := range []string{
		"UPDATE sync_link_state SET peer_capabilities_request_id='newer'",
		"UPDATE sync_link_state SET cloud_user_id='77'",
		"UPDATE installation_identity SET current_gateway_device_eui='A840410000000011'",
		"UPDATE users SET auth_mode='local' WHERE id=1",
	} {
		h := newForceRig(t)
		h.seed("a")
		got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == bootstrapPath {
				h.b.historyExec(t, mutation)
				return cycleReply(200, forceCapabilities), nil
			}
			return forceOK(r)
		})
		h.expect(forceRefreshPath, bootstrapPath)
		jwrWant(t, got, "409", "lastError", "statusCode")
		jwrWant(t, got, "false", "pendingCommands", "attempted")
		jwrWant(t, got, "1", "outbox", "selected")
		h.check(forceStored, "synthetic")
		h.check("SELECT count(*) FROM sync_cursor WHERE last_full_backfill_at IS NOT NULL", "0")
	}
}

func TestSyncForceRouteMigration(t *testing.T) {
	h := newForceRig(t)
	h.b.historyExec(t, "UPDATE irrigation_zones SET gateway_device_eui='A840410000000011' WHERE id=1")
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == bootstrapPath {
			return cycleReply(500, "{}"), nil
		}
		return forceOK(r)
	})
	h.expect(forceRefreshPath, bootstrapPath)
	h.check(migrationZoneRead, jwrTestGateway)
	h.check(forceStored, "synthetic")
	jwrWant(t, got, "true", "gatewayIdentity", "migrationPendingBootstrap")
	jwrWant(t, h.b.forceSync.state, "true", "gatewayMigrationPaused")
	h.b.historyExec(t, "DELETE FROM sync_outbox")
	got = h.runForce(h.admin, 200, forceOK)
	h.expect(forceRefreshPath, bootstrapPath, forcePollPath)
	jwrWant(t, h.b.forceSync.state, "false", "gatewayMigrationPaused")
	jwrWant(t, h.b.forceSync.state, `"bootstrapped"`, "gatewayMigrationLastResult", "status")
	jwrWant(t, h.b.forceSync.state, `["A840410000000011"]`, "gatewayMigrationLastResult", "from")
	jwrWant(t, got, "true", "bootstrap", "succeeded")
	h.check(forceStored, "rotated")
}

func TestSyncForceRouteEvents(t *testing.T) {
	h := newForceRig(t)
	h.seed("a b c d")
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == cyclePath {
			if len(cycleBody(t, r).Get("events").List) != 4 {
				t.Fatal("batch size")
			}
			return cycleReply(200, `{"eventResults":[{"event_uuid":"a","result":"applied"},{"eventUuid":"b","status":"DUPLICATE"},{"eventUuid":"c","status":"RETRYABLE_ERROR"},{"eventUuid":"d","status":"REJECTED","rejectionCode":"ownership_precondition_missing","rejectionClass":"REPAIRABLE"}]}`), nil
		}
		return forceOK(r)
	})
	h.expect(forceRefreshPath, bootstrapPath, cyclePath, forcePollPath)
	for key, want := range map[string]string{"selected": "4", "applied": "1", "duplicate": "1", "retryable": "1", "rejected": "1", "protocolErrors": "0", "pendingAfter": "1", "deliveredCount": "2", "skipped": "3", "appliedLegacy": "1", "succeeded": "true"} {
		jwrWant(t, got, want, "outbox", key)
	}
	jwrWant(t, got, "1", "outbox", "rejectedByCode", "ownership_precondition_missing")
	h.check("SELECT count(*) FROM sync_outbox WHERE delivered_at IS NOT NULL", "2")
	h.check("SELECT rejection_class FROM sync_outbox WHERE event_uuid='d'", "REPAIRABLE")
	h.check("SELECT retry_count FROM sync_outbox WHERE event_uuid='c'", "1")
	h.runForce(h.admin, 200, forceOK)
	h.expect(forceRefreshPath, bootstrapPath, forcePollPath)
}

func TestSyncForceRouteProtocol(t *testing.T) {
	h := newForceRig(t)
	h.seed("a b")
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == cyclePath {
			return cycleReply(200, `{"results":[{"eventUuid":"a","status":"APPLIED"},{"eventUuid":"a","status":"APPLIED"},{"eventUuid":"extra"},null]}`), nil
		}
		return forceOK(r)
	})
	jwrWant(t, got, "4", "outbox", "protocolErrors")
	jwrWant(t, got, "2", "outbox", "retryable")
	h.check("SELECT count(*) FROM sync_outbox WHERE retry_count=1 AND delivered_at IS NULL", "2")
}

func TestSyncForceRouteCommands(t *testing.T) {
	h := newForceRig(t)
	got := h.runForce(h.admin, 200, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return cycleReply(200, `{"commands":[{"commandId":5,"commandType":"work_request_status","payload":{"commandType":"bad","commandId":2}},{"commandType":" force_edge_sync "},{"command_id":7,"command_type":"other","actor_user_uuid":"actor","payload":{"effect_key":"key"}}]}`), nil
		}
		return forceOK(r)
	})
	jwrWant(t, got, "3", "pendingCommands", "fetchedCount")
	jwrWant(t, got, "2", "pendingCommands", "queuedCount")
	jwrWant(t, got, `"QUEUED_LOCAL_APPLY"`, "pendingCommands", "applyPhase")
	if len(h.commands) != 2 {
		t.Fatal("recording count")
	}
	jwrWant(t, h.commands[0], `"WORK_REQUEST_STATUS"`, "command_type")
	jwrWant(t, h.commands[0], "5", "commandId")
	jwrWant(t, h.commands[0], "2", "_pendingCommandEnvelope", "payload", "commandId")
	jwrWant(t, h.commands[1], "7", "command_id")
	jwrWant(t, h.commands[1], `"actor"`, "_pendingCommandEnvelope", "actorUserUuid")
	jwrWant(t, h.commands[1], `"key"`, "effectKey")
	h.check("SELECT count(*) FROM applied_commands", "0")
	h.check("SELECT count(*) FROM command_ack_outbox", "0")
}

func TestSyncForceRouteFailures(t *testing.T) {
	h := newForceRig(t)
	h.seed("a")
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == forceRefreshPath {
			return cycleReply(401, `{"message":"private fixture"}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected rotation")
		}
		if r.URL.Path == bootstrapPath {
			return cycleReply(502, "{}"), nil
		}
		if r.Method == "GET" {
			return cycleReply(200, "{}"), nil
		}
		return forceOK(r)
	})
	h.expect(forceRefreshPath, bootstrapPath, cyclePath, forcePollPath)
	jwrWant(t, got, `"pending-commands"`, "lastError", "source")
	jwrWant(t, got, "401", "refresh", "statusCode")
	jwrWant(t, got, "502", "bootstrap", "statusCode")
	jwrWant(t, got, "1", "outbox", "deliveredCount")
	if strings.Contains(jwrJSON(t, got), "private fixture") {
		t.Fatal("leaked peer error")
	}
}

func TestSyncForceRouteAtomic(t *testing.T) {
	h := newForceRig(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER fail_rotation BEFORE UPDATE OF server_sync_token ON users BEGIN SELECT RAISE(ABORT,'rotation'); END`)
	got := h.runForce(h.admin, 207, forceOK)
	h.expect(forceRefreshPath, bootstrapPath)
	jwrWant(t, got, "false", "bootstrap", "succeeded")
	h.check(forceStored, "synthetic")
	h.check("SELECT count(*) FROM sync_cursor WHERE last_full_backfill_at IS NOT NULL", "0")
}

func TestSyncForceRouteLease(t *testing.T) {
	h := newForceRig(t)
	d := &h.b.outboxDelivery
	gen := d.claim(h.now, false)
	h.runForce(h.admin, 409, cycleUnexpected)
	d.release(gen, nil)
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			h.b.historyExec(t, "UPDATE sync_link_state SET peer_capabilities_request_id='replaced'")
			return cycleReply(200, `[{"commandType":"OTHER"}]`), nil
		}
		return forceOK(r)
	})
	jwrWant(t, got, "409", "lastError", "statusCode")
	if len(h.commands) != 0 {
		t.Fatal("stale command recorded")
	}
	h.runForce(h.admin, 200, forceOK)
}

func TestSyncForceRouteDestination(t *testing.T) {
	h := newForceRig(t)
	for _, tc := range [][2]string{
		{`{"toString":null}`, `"` + jwrTestGateway + `"`},
		{`"  "`, "null"},
		{`" a840410000000011 "`, `"A840410000000011"`},
	} {
		h.runForce(h.admin, 200, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == bootstrapPath {
				return cycleReply(200, `{"gatewayMigration":{"migrated":true,"currentGatewayDeviceEui":`+tc[0]+`}}`), nil
			}
			return forceOK(r)
		})
		jwrWant(t, h.b.forceSync.state, tc[1], "gatewayMigrationLastTo")
		jwrWant(t, h.b.forceSync.state, tc[1], "gatewayMigrationLastResult", "to")
	}
	h.b.historyExec(t, `UPDATE sync_link_state SET peer_capabilities_context_json='{"server_url":{"toString":null}}' WHERE peer_node='cloud'`)
	jwrWant(t, h.runForce(h.admin, 500, cycleUnexpected), `{"error":"Invalid sync data"}`)
}

func TestSyncForceRouteCaptureConflict(t *testing.T) {
	h := newForceRig(t)
	h.b.historyExec(t, `CREATE TEMP TRIGGER change_force_account AFTER UPDATE ON installation_identity BEGIN UPDATE users SET server_sync_token='changed' WHERE id=1; END`)
	jwrWant(t, h.runForce(h.admin, 409, cycleUnexpected), `{"error":"Peer capture context is stale"}`)
	h.expect()
	h.check(forceStored, "changed")
	h.check("SELECT peer_capabilities_request_id FROM sync_link_state WHERE peer_node='cloud'", "n")
}

func TestSyncForceRouteEventConflict(t *testing.T) {
	h := newForceRig(t)
	h.seed("a")
	got := h.runForce(h.admin, 207, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == cyclePath {
			h.b.historyExec(t, "UPDATE sync_link_state SET peer_capabilities_request_id='newer' WHERE peer_node='cloud'")
		}
		return forceOK(r)
	})
	h.expect(forceRefreshPath, bootstrapPath, cyclePath)
	jwrWant(t, got, "409", "lastError", "statusCode")
	jwrWant(t, got, `"outbox"`, "lastError", "source")
	jwrWant(t, got, `"Outbox response context is stale"`, "outbox", "error")
	jwrWant(t, got, "false", "pendingCommands", "attempted")
	jwrWant(t, got, "1", "outbox", "pendingAfter")
	h.check("SELECT count(*) FROM sync_outbox WHERE event_uuid='a' AND delivered_at IS NULL AND rejected_at IS NULL AND retry_count=0", "1")
	h.check("SELECT peer_capabilities_request_id FROM sync_link_state WHERE peer_node='cloud'", "newer")
}
