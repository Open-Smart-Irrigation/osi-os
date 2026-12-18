package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"osi-edge/internal/jsvalue"
)

const linkInput = `{"serverUrl":"https://Cloud.invalid:443/path/?omit=1#fragment","action":"login","username":"sample","password":"fixture"}`
const linkAccepted = `{"username":"verified","sync_token":"fixture-new","offline_verifier":"fixture-check","offline_verifier_version":2,"sync_token_expires_at":2000000000000,"mqtt_password":"fixture-broker","mqtt_broker_url":"wss://Broker.invalid:443/mqtt","user_id":73,"claimed":["one"],"skippedDevices":["two"]}`
const linkOK = `{"success":true,"serverUsername":"verified","claimedDevices":["one"],"skippedDevices":["two"]}`
const linkCloud = " FROM sync_link_state WHERE peer_node='cloud'"

func linkFixture(t *testing.T) (*cycleRig, *unlinkRecorder) {
	t.Helper()
	h, f := unlinkFixture(t)
	h.b.accountChanges.link = &accountLinkIO{transport: cycleAnswer(200, linkAccepted), preflight: func() error { return f.step("probe") }}
	return h, f
}

func (h *cycleRig) postAccount(body string, status int) jsvalue.Value {
	h.t.Helper()
	return h.request(h.t, "POST", accountLinkPath, h.admin, body, status)
}

func TestAccountLinkRouteGuard(t *testing.T) {
	h, f := linkFixture(t)
	h.b.accountChanges.link.transport = cfTransport(cycleUnexpected)
	h.request(t, "POST", accountLinkPath, "", linkInput, 401)
	jwrWant(t, h.request(t, "POST", accountLinkPath, h.collab, linkInput, 403), `{"message":"Forbidden"}`)
	h.postAccount("{}", 400)
	h.postAccount(strings.Replace(linkInput, "login", "register", 1), 400)
	for _, s := range []string{"broken", "ftp://cloud.invalid", "http://cloud.invalid", "https://localhost", "https://127.0.0.1", "https://10.1.2.3", "https://[::1]"} {
		h.postAccount(strings.Replace(linkInput, "https://Cloud.invalid:443", s, 1), 400)
	}
	t.Setenv("DEVICE_EUI_CONFIDENCE", "provisional")
	h.postAccount(linkInput, 503)
	t.Setenv("DEVICE_EUI", "")
	h.postAccount(linkInput, 503)
	if len(f.calls) != 0 {
		t.Fatal("preflight before validation")
	}
}

func TestAccountLinkRouteInstall(t *testing.T) {
	h, f := linkFixture(t)
	historyRun(t, h.b, "DELETE FROM sync_link_state WHERE peer_node='cloud'", "DELETE FROM installation_identity", "UPDATE irrigation_zones SET gateway_device_eui=NULL", "INSERT INTO irrigation_events(id,user_id,irrigation_zone_id,action) VALUES(7,1,1,'test')")
	h.b.accountChanges.link.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing link request deadline")
		}
		if r.Method != "POST" || r.URL.String() != "https://cloud.invalid/path/auth/local-sync" || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Fatal("wrong request")
		}
		v := cycleBody(t, r)
		if v.Get("localUserUuid").MustString() != grantAdmin || v.Get("gatewayDeviceEui").MustString() != jwrTestGateway || len(v.Get("syncCapabilities").List) != 12 || v.Get("deviceEuis").Kind != jsvalue.Array {
			t.Fatal("bad identity")
		}
		jwrWant(t, v, `"farmer"`, "localUsernameSnapshot")
		h.check("SELECT installation_uuid FROM installation_identity WHERE recovery_state='ACTIVE'", v.Get("installationUuid").MustString())
		h.check("SELECT json_extract(link_attempt_json,'$.route')"+linkCloud, "legacy")
		jwrWant(t, h.state(), "true", "gatewayIdentity", "restartPending")
		jwrWant(t, h.unlink(h.admin, 409), `"link_in_progress"`, "reason")
		return cycleReply(200, linkAccepted), nil
	})
	jwrWant(t, h.postAccount(linkInput, 200), linkOK)
	h.check("SELECT count(*) FROM users WHERE id=1 AND password_hash='synthetic-unused' AND auth_mode='server' AND server_sync_token='fixture-new' AND server_password_hash IS NULL AND server_offline_verifier='fixture-check' AND server_offline_verifier_version=2 AND last_auth_sync_status='up_to_date' AND last_auth_sync_error IS NULL", "1")
	h.check("SELECT server_sync_token FROM users WHERE id=2", "synthetic")
	h.check("SELECT count(*)"+linkCloud+" AND linked=1 AND link_attempt_json IS NULL AND peer_capabilities_json IS NULL AND cloud_user_id='73' AND installation_uuid=(SELECT installation_uuid FROM installation_identity)", "1")
	h.check("SELECT event_uuid FROM irrigation_events WHERE id=7", "irrig-"+jwrTestGateway+"-000000000000007")
	if f.config.host.String != "broker.invalid" || f.config.broker.String != "wss://Broker.invalid:443/mqtt" {
		t.Fatal("wrong broker host or URL")
	}
	if f.journal != nil || f.name != "account_link-6f7031.json" || f.config.gateway.String != jwrTestGateway || f.config.password.String != "fixture-broker" {
		t.Fatal("config")
	}
	jwrWant(t, f.request, "10", "delaySeconds")
	status := h.request(t, "GET", diagLink, h.admin, "", 200)
	jwrWant(t, status, `"verified"`, "serverUsername")
	jwrWant(t, status, "true", "linked")
	jwrWant(t, h.state(), "true", "gatewayIdentity", "restartPending")
}

func TestAccountLinkRouteLegacy(t *testing.T) {
	h, _ := linkFixture(t)
	t.Setenv("OSI_SCOPED_ACCESS", "0")
	h.b.accountChanges.link.allowPrivate = true
	h.b.historyExec(t, `UPDATE installation_identity SET current_gateway_device_eui='A840410000000001',previous_gateway_device_euis_json='["a840410000000001","bad"]'`)
	h.b.accountChanges.link.transport = cycleAnswer(200, strings.Replace(linkAccepted, "2000000000000", "0", 1))
	h.postAccount(linkInput, 502)
	h.check("SELECT previous_gateway_device_euis_json FROM installation_identity", `["A840410000000001"]`)
	h.b.accountChanges.link.transport = cycleAnswer(200, linkAccepted)
	h.request(t, "POST", accountLinkPath, h.collab, strings.Replace(linkInput, "https://Cloud.invalid:443", "http://localhost:8080", 1), 200)
	h.check("SELECT server_url FROM users WHERE id=2", "http://localhost:8080/path")
}

func TestAccountLinkRouteGuarded(t *testing.T) {
	h, _ := linkFixture(t)
	historyRun(t, h.b, membershipSWTPolicy, "UPDATE irrigation_policies SET enabled=0")
	a := h.b.accountChanges.link
	jwrWant(t, h.postAccount(linkInput, 502), `"installation_identity_missing"`, "reason")
	withID := strings.Replace(linkAccepted, "{", `{"installationUuid":"`+grantAdmin+`",`, 1)
	a.transport = cycleAnswer(200, withID)
	jwrWant(t, h.postAccount(linkInput, 503), `"conditional_capability_missing"`, "reason")
	a.transport = cfTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/path/auth/local-sync/conditional-irrigation-v1" {
			t.Fatal(r.URL.Path)
		}
		h.check("SELECT json_extract(link_attempt_json,'$.policy_snapshot.live_policy_count')"+linkCloud, "1")
		return cycleReply(200, strings.Replace(withID, "{", `{"supportedSyncCapabilities":["z","conditional_irrigation_v1","z"],`, 1)), nil
	})
	h.postAccount(linkInput, 200)
	h.check("SELECT peer_capabilities_json"+linkCloud, `["conditional_irrigation_v1","z"]`)
	h.check("SELECT count(*)"+linkCloud+" AND json_extract(peer_capabilities_context_json,'$.cloud_user_id')='73' AND length(peer_capabilities_request_id)=36 AND link_attempt_json IS NULL", "1")
}

func TestAccountLinkRouteRemote(t *testing.T) {
	h, f := linkFixture(t)
	a := h.b.accountChanges.link
	for _, pair := range [][2]int{{409, 409}, {404, 400}, {503, 502}} {
		a.transport = cycleAnswer(pair[0], `{"detail":"refused","code":"test"}`)
		jwrWant(t, h.postAccount(linkInput, pair[1]), `{"message":"refused","code":"test"}`)
	}
	a.transport = cfTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("fixture") })
	h.postAccount(linkInput, 502)
	for _, body := range []string{"bad", `{}`, strings.Replace(linkAccepted, "wss:", "ws:", 1), strings.Replace(linkAccepted, "{", `{"installation_uuid":"different",`, 1)} {
		a.transport = cycleAnswer(200, body)
		h.postAccount(linkInput, 502)
	}
	if f.journal != nil || f.queued || h.b.accountChanges.active.Load() {
		t.Fatal("failed attempt escaped")
	}
	h.check("SELECT count(*)"+linkCloud+" AND link_attempt_json IS NULL AND cloud_user_id='42'", "1")
}

func TestAccountLinkRouteInvalidation(t *testing.T) {
	h, _ := linkFixture(t)
	historyRun(t, h.b, membershipSWTPolicy, `UPDATE sync_link_state SET peer_capabilities_context_json=json_object('server_url',server_url,'cloud_user_id',cloud_user_id,'gateway_device_eui',gateway_device_eui,'installation_uuid',installation_uuid) WHERE peer_node='cloud'`)
	body := strings.Replace(linkInput, "/path/", "/", 1)
	h.b.accountChanges.link.transport = cycleAnswer(409, "{}")
	h.postAccount(body, 409)
	h.check("SELECT peer_capabilities_request_id"+linkCloud, "n")
	h.b.accountChanges.link.transport = cycleAnswer(503, "{}")
	h.postAccount(body, 502)
	h.check("SELECT count(*)"+linkCloud+" AND peer_capabilities_request_id IS NULL AND peer_capabilities_json IS NULL AND peer_capabilities_context_json IS NULL", "1")
}

func TestAccountLinkRouteStale(t *testing.T) {
	for _, mutation := range []string{`UPDATE sync_link_state SET link_attempt_json='{"nonce":"new"}' WHERE peer_node='cloud'`, "UPDATE sync_link_state SET cloud_user_id='99' WHERE peer_node='cloud'", "UPDATE installation_identity SET current_gateway_device_eui='A840410000000001'"} {
		h, f := linkFixture(t)
		h.b.accountChanges.link.transport = cfTransport(func(*http.Request) (*http.Response, error) {
			h.b.historyExec(t, mutation)
			return cycleReply(200, linkAccepted), nil
		})
		h.postAccount(linkInput, 409)
		if strings.Contains(mutation, "nonce") {
			h.check("SELECT link_attempt_json"+linkCloud, `{"nonce":"new"}`)
		}
		h.check("SELECT server_sync_token FROM users WHERE id=1", "synthetic")
		if f.queued || f.journal != nil {
			t.Fatal("stale response applied")
		}
	}
}

func TestAccountLinkRouteRollback(t *testing.T) {
	h, f := linkFixture(t)
	before := f.config
	h.b.historyExec(t, `CREATE TRIGGER link_drift AFTER UPDATE OF server_username ON users BEGIN UPDATE sync_link_state SET cloud_user_id='99' WHERE peer_node='cloud'; END`)
	jwrWant(t, h.postAccount(linkInput, 409), `"stale_peer_context"`, "reason")
	h.b.historyExec(t, "DROP TRIGGER link_drift")
	f.fail = "mismatch"
	jwrWant(t, h.postAccount(linkInput, 500), "false", "applied")
	h.check("SELECT cloud_user_id"+linkCloud, "42")
	h.check("SELECT server_sync_token FROM users WHERE id=1", "synthetic")
	if f.config != before || f.journal != nil || f.queued {
		t.Fatal("compensation failed")
	}
}

func TestAccountLinkRouteRecovery(t *testing.T) {
	for _, failure := range []string{"stamp", "sync", "publish", "remove"} {
		h, f := linkFixture(t)
		f.fail = failure
		jwrWant(t, h.postAccount(linkInput, 503), "true", "applied")
		h.b.accountChanges.link.transport = cfTransport(cycleUnexpected)
		jwrWant(t, h.postAccount(linkInput, 200), "true", "restartRecovered")
		if !f.queued || f.journal != nil {
			t.Fatal(failure)
		}
		jwrWant(t, h.postAccount(linkInput, 503), `"account_restart_queued"`, "reason")
	}
}

func TestAccountLinkRouteReceipt(t *testing.T) {
	h, f := linkFixture(t)
	f.fail = "publish"
	h.postAccount(linkInput, 503)
	h.b.accountChanges.link.transport = cfTransport(cycleUnexpected)
	h.b.historyExec(t, "UPDATE users SET server_sync_token='other' WHERE id=1")
	h.postAccount(linkInput, 500)
	if f.journal == nil || f.queued {
		t.Fatal("discarded mismatched receipt")
	}
	h.b.historyExec(t, "UPDATE users SET server_sync_token='fixture-new' WHERE id=1")
	jwrWant(t, h.unlink(h.admin, 503), `"account_restart_queued"`, "reason")
}

func TestAccountLinkRoutePreflight(t *testing.T) {
	h, f := linkFixture(t)
	h.b.accountChanges.link.transport = cfTransport(cycleUnexpected)
	f.fail = "probe"
	h.postAccount(linkInput, 500)
	h.b.accountChanges.link.transport = cfTransport(func(*http.Request) (*http.Response, error) {
		f.queued = true
		return cycleReply(200, linkAccepted), nil
	})
	jwrWant(t, h.postAccount(linkInput, 503), `"identity_restart_pending"`, "reason")
	h.check("SELECT cloud_user_id"+linkCloud, "42")
}
