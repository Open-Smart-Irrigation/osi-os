package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// Capture the request context without changing sync_link_state. The offline
// cycle uses the stored capability nonce and its own lease generation.
type outboxPeer struct {
	server, token, user, gateway, installation, nonce, capabilities, captured string
}

func readOutboxPeer(ctx context.Context, db farmReadQueries) (outboxPeer, error) {
	var p outboxPeer
	gateway := diagnosticEUI(os.Getenv("DEVICE_EUI"))
	confidence := jsvalue.Lower(jsvalue.Trim(os.Getenv("DEVICE_EUI_CONFIDENCE")))
	if gateway.Kind != jsvalue.String || confidence == "" || confidence == "provisional" || diagnosticRestartPending() || jsvalue.Trim(os.Getenv("DEVICE_MQTT_PASSWORD")) == "" {
		return p, nil
	}
	var target, token string
	err := db.QueryRowContext(ctx, `SELECT u.server_url,coalesce(u.server_sync_token,''),s.server_url,s.cloud_user_id,s.gateway_device_eui,s.installation_uuid,
 coalesce(s.peer_capabilities_request_id,''),coalesce(s.peer_capabilities_json,''),coalesce(s.peer_capabilities_context_json,'')
 FROM users u JOIN sync_link_state s ON s.peer_node='cloud' AND s.linked=1
 JOIN installation_identity i ON i.singleton_id=1 AND i.recovery_state='ACTIVE' AND i.installation_uuid=s.installation_uuid
 AND upper(i.current_gateway_device_eui)=upper(s.gateway_device_eui)
 WHERE u.server_url IS NOT NULL AND u.server_url<>'' AND s.server_url IS NOT NULL AND s.cloud_user_id IS NOT NULL
 ORDER BY u.server_linked_at DESC,u.id DESC LIMIT 1`).Scan(&target, &token, &p.server, &p.user, &p.gateway, &p.installation, &p.nonce, &p.capabilities, &p.captured)
	if errors.Is(err, sql.ErrNoRows) {
		return outboxPeer{}, nil
	}
	if err != nil {
		return outboxPeer{}, err
	}
	p.gateway = jsvalue.Upper(p.gateway)
	clean := func(s string) string { return strings.TrimSuffix(jsvalue.Trim(s), "/") }
	if clean(target) == "" || clean(target) != clean(p.server) || p.gateway != gateway.MustString() || jsvalue.Trim(p.user) == "" {
		return outboxPeer{}, nil
	}
	p.token = jsvalue.Trim(cmp.Or(token, os.Getenv("CLOUD_SYNC_TOKEN"), os.Getenv("SYNC_TOKEN")))
	return p, nil
}

func outboxConditional(v jsvalue.Value) bool {
	for _, item := range v.List {
		if item.Kind == jsvalue.String && item.MustString() == "conditional_irrigation_v1" {
			return true
		}
	}
	return false
}

func (p outboxPeer) supportsConditional() bool {
	if jsvalue.Trim(p.nonce) == "" {
		return false
	}
	c, err := jsvalue.Parse([]byte(p.captured))
	if err != nil || c.Kind != jsvalue.Object {
		return false
	}
	field := func(snake, camel string) string {
		v := c.Get(snake)
		if v.Kind == jsvalue.Undefined {
			v = c.Get(camel)
		}
		if v.Kind != jsvalue.String && v.Kind != jsvalue.Number {
			return ""
		}
		return v.MustString()
	}
	if field("server_url", "serverUrl") != p.server || field("cloud_user_id", "cloudUserId") != p.user || jsvalue.Upper(field("gateway_device_eui", "gatewayDeviceEui")) != p.gateway || field("installation_uuid", "installationUuid") != p.installation {
		return false
	}
	caps, err := jsvalue.Parse([]byte(p.capabilities))
	return err == nil && outboxConditional(caps)
}

const outboxEligible = `SELECT event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at
 FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL
 AND (last_retryable_failure_at IS NULL OR ?-unixepoch(last_retryable_failure_at)>=min(30*(1<<min(retry_count,7)),3600))`
const outboxLegacyOnly = ` AND NOT (
 upper(op) LIKE 'IRRIGATION_POLICY_%' OR upper(aggregate_type) LIKE 'IRRIGATION_POLICY_%'
 OR (upper(aggregate_type)='VALVE_SCHEDULE' AND json_valid(payload_json)=1 AND (
 json_extract(payload_json,'$.condition_policy_uuid') IS NOT NULL OR json_extract(payload_json,'$.conditionPolicyUuid') IS NOT NULL
 OR json_extract(payload_json,'$.effective_from') IS NOT NULL OR json_extract(payload_json,'$.effectiveFrom') IS NOT NULL)))`

var outboxSQLiteStamp = regexp.MustCompile(`^(\d{4}-\d\d-\d\d) (\d\d:\d\d:\d\d)(?:\.(\d+))?$`)
var outboxBareStamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d*)?$`)

// Normalize only the transmitted copy, using JS UTF-16 lengths.
func normalizeOutboxEvent(kind string, v jsvalue.Value) {
	switch jsvalue.Upper(jsvalue.Trim(kind)) {
	case "VALVE_SCHEDULE":
		stamp := v.Get("deleted_at")
		if stamp.Kind == jsvalue.Undefined {
			return
		}
		raw := jsvalue.Trim(stamp.OrEmpty().MustString())
		if m := outboxSQLiteStamp.FindStringSubmatch(raw); m != nil {
			raw = m[1] + "T" + m[2] + "." + (m[3] + "000")[:3] + "Z"
		} else if outboxBareStamp.MatchString(raw) {
			raw = strings.TrimSuffix(raw, ".") + "Z"
		}
		v.Set(jsvalue.Property("deleted_at", storedOf(raw).orNull()))
	case "VALVE_ACTUATION":
		for _, key := range []string{"cancel_reason", "command_result_detail"} {
			field := v.Get(key)
			if field.Kind == jsvalue.String && len(field.Text) > 255 {
				suffix := jsvalue.Str("…[truncated]")
				field.Text = append(field.Text[:255-len(suffix.Text)], suffix.Text...)
				v.Set(jsvalue.Property(key, field))
			}
		}
	}
}

func buildOutboxBatch(ctx context.Context, db farmReadQueries, peer outboxPeer, conditional bool, at time.Time) (body []byte, ids jsvalue.Value, err error) {
	defer jsvalue.CatchConversion(&err)
	query := outboxEligible
	if !conditional {
		query += outboxLegacyOnly
	}
	rows, err := queryZones(ctx, db, query+" ORDER BY occurred_at ASC,rowid ASC LIMIT 100", at.Unix())
	if err != nil || len(rows) == 0 {
		return nil, ids, err
	}
	ids = jsvalue.Arr()
	events := jsvalue.Arr()
	for _, row := range rows {
		payload, err := jsvalue.Parse([]byte(row.Get("payload_json").MustString()))
		if err != nil || payload.Kind != jsvalue.Object {
			return nil, ids, errors.New("invalid outbox payload")
		}
		normalizeOutboxEvent(row.Get("aggregate_type").MustString(), payload)
		id := row.Get("event_uuid")
		ids.List = append(ids.List, id)
		events.List = append(events.List, jsvalue.Obj(
			jsvalue.Property("eventUuid", id), jsvalue.Property("aggregateType", row.Get("aggregate_type")),
			jsvalue.Property("aggregateKey", row.Get("aggregate_key")), jsvalue.Property("op", row.Get("op")),
			jsvalue.Property("syncVersion", row.Get("sync_version")), jsvalue.Property("occurredAt", row.Get("occurred_at")),
			jsvalue.Property("payload", payload)))
	}
	body, err = jsvalue.Stringify(jsvalue.Obj(jsvalue.Property("sourceNode", jsvalue.Str(peer.gateway)), jsvalue.Property("gatewayDeviceEui", jsvalue.Str(peer.gateway)), jsvalue.Property("events", events)))
	return body, ids, err
}
