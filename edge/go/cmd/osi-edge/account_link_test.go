package main

import (
	"encoding/json"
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

func TestAccountLinkBrokerURLPolicy(t *testing.T) {
	replyWithBroker := func(t *testing.T, broker string) string {
		t.Helper()
		quoted, err := json.Marshal(broker)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Replace(linkAccepted, `"wss://Broker.invalid:443/mqtt"`, string(quoted), 1)
	}

	accepted := []struct {
		name   string
		broker string
		stored string
	}{
		{"wss", "wss://broker.invalid/mqtt", "wss://broker.invalid/mqtt"},
		{"mqtts", "mqtts://broker.invalid:8883", "mqtts://broker.invalid:8883"},
		{"uppercase_wss", "WSS://broker.invalid/mqtt", "WSS://broker.invalid/mqtt"},
		{"uppercase_mqtts", "MQTTS://broker.invalid:8883", "MQTTS://broker.invalid:8883"},
		{"surrounding_whitespace_trimmed", "  wss://broker.invalid/mqtt  ", "wss://broker.invalid/mqtt"},
		{"ws_ipv4_loopback", "ws://127.0.0.1:8081/mqtt", "ws://127.0.0.1:8081/mqtt"},
		{"mqtt_ipv4_loopback_range", "mqtt://127.8.8.8:1883", "mqtt://127.8.8.8:1883"},
		{"mqtt_ipv6_loopback", "mqtt://[::1]:1883", "mqtt://[::1]:1883"},
		{"mqtt_localhost_upper", "mqtt://LOCALHOST:1883", "mqtt://LOCALHOST:1883"},
		{"mixed_case_ws_loopback", "Ws://127.0.0.1:8081/mqtt", "Ws://127.0.0.1:8081/mqtt"},
	}
	for _, tc := range accepted {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			h, f := linkFixture(t)
			h.b.accountChanges.link.transport = cycleAnswer(200, replyWithBroker(t, tc.broker))
			jwrWant(t, h.postAccount(linkInput, 200), linkOK)
			if f.config.broker.String != tc.stored {
				t.Fatalf("stored broker %q, want %q", f.config.broker.String, tc.stored)
			}
		})
	}

	refused := []struct {
		name    string
		broker  string
		reason  string
		message string
	}{
		{"ws_foreign", "ws://broker.invalid:8081/mqtt", "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"mqtt_foreign", "mqtt://broker.invalid:1883", "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"uppercase_mqtt_foreign", "MQTT://broker.invalid:1883", "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"tcp_foreign", "TCP://broker.invalid:1883", "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"ws_userinfo_foreign", "ws://gwuser:s3cret@broker.invalid/mqtt", "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"ws_backslash_loopback_spoof", `ws://other.example.test\@127.0.0.1/`, "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"mqtt_backslash_loopback_spoof", `mqtt://other.example.test\@127.0.0.1:1883/`, "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"mqtt_backslash_double_loopback", `mqtt://127.0.0.1\@127.0.0.1:1883/`, "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"ws_backslash_in_path", `ws://127.0.0.1:8081/mqtt\sub`, "cloud_endpoint_scheme", "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback"},
		{"interior_tab", "wss://broker.invalid\t/mqtt", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"interior_c0_control", "wss://broker.invalid/\x01mqtt", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"interior_del_control", "mqtt://127.0.0.1:1883\x7f", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"wss_userinfo_password", "wss://gwuser:s3cret@broker.invalid/mqtt", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"mqtts_userinfo_password", "mqtts://gwuser:s3cret@broker.invalid:8883", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"wss_userinfo_user_only", "wss://gwuser@broker.invalid/mqtt", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
		{"ws_loopback_userinfo", "ws://gwuser:s3cret@127.0.0.1:8081/mqtt", "invalid_mqtt_broker_url", "Server authentication returned an invalid MQTT broker URL"},
	}
	for _, tc := range refused {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			h, f := linkFixture(t)
			h.b.accountChanges.link.transport = cycleAnswer(200, replyWithBroker(t, tc.broker))
			reply := h.postAccount(linkInput, 502)
			jwrWant(t, reply, `"`+tc.reason+`"`, "reason")
			jwrWant(t, reply, `"`+tc.message+`"`, "message")
			if f.config.broker.Valid || f.queued || f.journal != nil {
				t.Fatalf("refused broker %q mutated persisted config/restart state", tc.broker)
			}
			h.check("SELECT cloud_user_id"+linkCloud, "42")
		})
	}
	for _, tc := range []struct {
		name   string
		broker string
	}{
		{"wss_backslash_authority", `wss://other.example.test\@broker.invalid/mqtt`},
		{"missing_host_backslash", `ws:///a\b`},
	} {
		t.Run("refuse_malformed/"+tc.name, func(t *testing.T) {
			h, f := linkFixture(t)
			h.b.accountChanges.link.transport = cycleAnswer(200, replyWithBroker(t, tc.broker))
			reply := h.postAccount(linkInput, 502)
			jwrWant(t, reply, `"Server authentication returned an invalid MQTT broker URL"`, "message")
			if f.config.broker.Valid || f.queued || f.journal != nil {
				t.Fatalf("refused broker %q mutated persisted config/restart state", tc.broker)
			}
			h.check("SELECT cloud_user_id"+linkCloud, "42")
		})
	}
}
