package main

import (
	"database/sql"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode"

	"osi-edge/internal/jsvalue"
)

type accountLinkReceipt struct {
	peer             accountPeer
	token, requested string
	reply            jsvalue.Value
}
type accountLinkResponse struct {
	accountLinkReceipt
	username, verifier string
	version, expiry    float64
	conditional        bool
	caps               jsvalue.Value
	config             accountMQTT
}

func linkRefusal(w http.ResponseWriter, status int, text, reason string) {
	respond(w, status, jsvalue.Property("message", jsvalue.Str(text)), jsvalue.Property("reason", jsvalue.Str(reason)))
}

func isBrokerURLScheme(s string) bool {
	if len(s) == 0 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func (x *accountLinkAttempt) response(w http.ResponseWriter, status int, data jsvalue.Value) *accountLinkResponse {
	first := func(keys ...string) jsvalue.Value {
		for _, key := range keys {
			if v := data.Get(key); v.Truthy() {
				return v
			}
		}
		return jsvalue.Str("")
	}
	text := func(keys ...string) string { return jsvalue.Trim(first(keys...).MustString()) }
	array := func(keys ...string) jsvalue.Value {
		for _, key := range keys {
			if v := data.Get(key); v.Kind == jsvalue.Array {
				return v
			}
		}
		return jsvalue.Arr()
	}
	p := jsvalue.Property
	if status < 200 || status >= 300 {
		code := 502
		if status == 409 {
			code = 409
		} else if status >= 400 && status < 500 {
			code = 400
		}
		msg := text("message", "detail", "error")
		if msg == "" {
			msg = "Server authentication failed"
			if code == 409 {
				msg = "Server rejected the gateway link request"
			}
		}
		respond(w, code, p("message", jsvalue.Str(msg)), p("code", storedOf(text("code")).orNull()))
		return nil
	}
	id := jsvalue.Lower(text("installationUuid", "installation_uuid"))
	if id == "" && x.guarded {
		linkRefusal(w, 502, "Guarded server authentication returned no installation identity", "installation_identity_missing")
		return nil
	}
	if id != "" && id != x.target.installation {
		linkRefusal(w, 502, "Server authentication returned an installation identity mismatch", "installation_identity_mismatch")
		return nil
	}
	r := &accountLinkResponse{}
	r.username = text("username")
	r.token = text("token", "syncToken", "sync_token")
	r.verifier = text("offlineVerifier", "offline_verifier")
	r.version = first("offlineVerifierVersion", "offline_verifier_version").MustNumber()
	r.expiry = first("syncTokenExpiresAt", "sync_token_expires_at").MustNumber()
	if r.expiry == 0 || math.IsNaN(r.expiry) {
		r.expiry = refreshClaimMillis(r.token, "exp")
	}
	password, broker := text("mqttPassword", "mqtt_password"), text("mqttBrokerUrl", "mqtt_broker_url")
	cloud := first("userId", "user_id").MustNumber()
	var missing []string
	require := func(ok bool, key string) {
		if !ok {
			missing = append(missing, key)
		}
	}
	require(r.username != "", "username")
	require(r.token != "", "sync token")
	require(r.verifier != "", "offline verifier")
	require(r.version >= 1 && !math.IsInf(r.version, 0), "offline verifier version")
	require(r.expiry > 0 && !math.IsInf(r.expiry, 0), "sync token expiry")
	require(password != "", "MQTT password")
	require(broker != "", "MQTT broker URL")
	require(cloud > 0 && !math.IsInf(cloud, 0), "cloud user id")
	if len(missing) > 0 {
		message(w, 502, "Server authentication response is incomplete: missing "+strings.Join(missing, ", "))
		return nil
	}
	if strings.IndexFunc(broker, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		linkRefusal(w, 502, "Server authentication returned an invalid MQTT broker URL", "invalid_mqtt_broker_url")
		return nil
	}
	if strings.Contains(broker, "\\") {
		if scheme, rest, ok := strings.Cut(jsvalue.Lower(broker), "://"); ok && isBrokerURLScheme(scheme) && scheme != "wss" && scheme != "mqtts" && rest != "" && rest[0] != '/' && rest[0] != '?' && rest[0] != '#' {
			linkRefusal(w, 502, "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback", "cloud_endpoint_scheme")
			return nil
		}
	}
	u, err := url.Parse(broker)
	if err != nil || u.Hostname() == "" || u.Scheme == "" {
		message(w, 502, "Server authentication returned an invalid MQTT broker URL")
		return nil
	}
	if u.Scheme != "mqtts" && u.Scheme != "wss" && !((u.Scheme == "mqtt" || u.Scheme == "ws") && zoneEnvCloudEndpoint(&url.URL{Scheme: "http", Host: u.Host})) {
		linkRefusal(w, 502, "The MQTT broker address returned by the cloud must use wss:// or mqtts:// outside loopback", "cloud_endpoint_scheme")
		return nil
	}
	if u.User != nil {
		linkRefusal(w, 502, "Server authentication returned an invalid MQTT broker URL", "invalid_mqtt_broker_url")
		return nil
	}
	if cloud > 9007199254740991 || math.Trunc(cloud) != cloud {
		linkRefusal(w, 409, "Account-link response identity is incomplete", "stale_peer_context")
		return nil
	}
	r.peer = x.target
	r.peer.user = jsvalue.Num(cloud).MustString()
	r.requested = x.body.Get("username").MustString()
	r.reply = jsvalue.Obj(p("success", jsvalue.Bool(true)), p("serverUsername", jsvalue.Str(r.username)), p("claimedDevices", array("claimed", "claimedDevices")), p("skippedDevices", array("skipped", "skippedDevices")))
	option := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	host := u.Host
	if u.Scheme == "wss" || u.Scheme == "ws" {
		host = jsvalue.Lower(host)
		if u.Port() == "443" && u.Scheme == "wss" || u.Port() == "80" && u.Scheme == "ws" {
			host = strings.TrimSuffix(host, ":"+u.Port())
		}
	}
	r.config = accountMQTT{option(host), option(password), option(broker), option(x.target.gateway)}
	var caps []string
	for _, v := range array("supportedSyncCapabilities", "supported_sync_capabilities", "capabilities").List {
		caps = append(caps, v.MustString())
	}
	sort.Strings(caps)
	r.caps = jsvalue.Arr()
	for i, c := range caps {
		if i > 0 && caps[i-1] == c {
			continue
		}
		if c == "conditional_irrigation_v1" {
			r.conditional = true
		}
		r.caps.List = append(r.caps.List, jsvalue.Str(c))
	}
	return r
}
