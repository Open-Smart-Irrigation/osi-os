package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

// wireStockRoutes injects the stock publisher (stockPolicyPublisher);
// recording backends inject their own. The clock probe is independent of the
// evaluation and editor qualification providers.
type policyPublisher struct {
	now     func() time.Time
	clock   func() jsvalue.Value
	qualify func(jsvalue.Value) jsvalue.Value
	warn    func(error)
}
type projectionKeys struct{ zones, valves, decisions []string }

type projectionSpec struct{ kind, aggregate, op, query string }

var projectionSpecs = []projectionSpec{
	{"POLICY_RUNTIME", "IRRIGATION_POLICY_RUNTIME", "IRRIGATION_POLICY_RUNTIME_CHANGED", "SELECT zone_uuid AS key FROM irrigation_policies WHERE deleted_at IS NULL"},
	{"VALVE_RUNTIME", "IRRIGATION_POLICY_VALVE_RUNTIME", "IRRIGATION_POLICY_VALVE_RUNTIME_CHANGED", "SELECT DISTINCT device_eui AS key FROM valve_schedules WHERE (condition_policy_uuid IS NOT NULL OR effective_from IS NOT NULL) AND deleted_at IS NULL"},
	{"DECISION", "IRRIGATION_POLICY_DECISION", "IRRIGATION_POLICY_DECISION_UPSERTED", "SELECT zone_uuid || '|' || schedule_uuid || '|' || local_date || '|' || local_time AS key FROM irrigation_occurrences WHERE zone_uuid IS NOT NULL AND decision_at IS NOT NULL"},
}

// Caller holds writes.RLock and has already released the valve writers.
// Publication cannot roll back the original mutation. A nil set reconciles
// every current and previously published key, including deleted sources.
func (b *backend) publishPolicyKeys(ctx context.Context, keys *projectionKeys) {
	if b.projections == nil {
		return
	}
	if err := b.projections.publish(ctx, b.db, keys); err != nil && b.projections.warn != nil {
		b.projections.warn(err)
	}
}

func (pub *policyPublisher) publish(ctx context.Context, db *farmDB, keys *projectionKeys) (err error) {
	defer jsvalue.CatchConversion(&err)
	if pub.now == nil {
		return errors.New("projection time required")
	}
	// Both 0.9 callers read runtimeClockStatus once and hand every key the
	// same status (replication.js readClock).
	p := jsvalue.Property
	clock := jsvalue.Obj(p("trusted", jsvalue.Bool(false)), p("reason", jsvalue.Str("clock_untrusted")))
	if pub.clock != nil {
		v := pub.clock()
		clock = jsvalue.Obj(p("trusted", jsvalue.Bool(v.Get("trusted").Bool)), p("reason", projectionString(v.Get("reason"))))
	}
	for _, spec := range projectionSpecs {
		var list []string
		if keys == nil {
			rows, e := queryZones(ctx, db, spec.query+" UNION SELECT projection_key AS key FROM conditional_irrigation_sync_projections WHERE projection_kind=?", spec.kind)
			if e != nil {
				return e
			}
			for _, r := range rows {
				list = append(list, r.Get("key").MustString())
			}
		} else {
			switch spec.kind {
			case "POLICY_RUNTIME":
				list = keys.zones
			case "VALVE_RUNTIME":
				list = keys.valves
			case "DECISION":
				list = keys.decisions
			}
		}
		seen := map[string]bool{}
		for _, key := range list {
			if keys != nil {
				key = jsvalue.Trim(key)
				if key == "" || seen[key] {
					continue
				}
				seen[key] = true
			}
			if key == "" {
				return errors.New("missing projection key")
			}
			now := pub.now().UTC().Truncate(time.Millisecond)
			if now.IsZero() {
				return errors.New("invalid projection time")
			}
			err = db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
				defer jsvalue.CatchConversion(&e)
				return pub.persist(ctx, tx, spec, key, now, clock)
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func projectionContent(v jsvalue.Value) (string, error) {
	copy := jsvalue.Obj(append([]jsvalue.Field(nil), v.Fields...)...)
	for _, k := range []string{"projection_revision", "as_of", "valid_until"} {
		copy.Set(jsvalue.Property(k, jsvalue.Nil()))
	}
	data, err := jsvalue.Canonical(copy)
	return string(data), err
}

func (pub *policyPublisher) persist(ctx context.Context, tx *farmConn, spec projectionSpec, key string, now time.Time, clock jsvalue.Value) error {
	p := jsvalue.Property
	stamp := jsvalue.Str(valveISO(now))
	var payload jsvalue.Value
	var err error
	switch spec.kind {
	case "POLICY_RUNTIME":
		payload, err = pub.zone(ctx, tx, key, now)
	case "VALVE_RUNTIME":
		payload, err = projectionValve(ctx, tx, key, now)
	case "DECISION":
		payload, err = projectionDecision(ctx, tx, key, now)
	}
	if err != nil {
		return err
	}
	payload.Set(p("contract_version", jsvalue.Num(1)))
	rows, err := queryZones(ctx, tx, "SELECT projection_revision,payload_json FROM conditional_irrigation_sync_projections WHERE projection_kind=? AND projection_key=?", spec.kind, key)
	if err != nil {
		return err
	}
	revision := 1
	var previous jsvalue.Value
	if len(rows) > 0 {
		revision += int(rows[0].Get("projection_revision").Num)
		previous, _ = jsvalue.Parse([]byte(rows[0].Get("payload_json").MustString()))
		if previous.Kind == jsvalue.Object && payload.Get("deleted_at").Truthy() {
			payload = jsvalue.Obj(append([]jsvalue.Field(nil), previous.Fields...)...)
			if !previous.Get("deleted_at").Truthy() {
				payload.Set(p("deleted_at", stamp))
			}
		}
	}
	refresh := false
	if spec.kind != "DECISION" {
		last, ok := policyTime(previous.Get("as_of"))
		refresh = !ok || now.Sub(last) >= 5*time.Minute
		until := jsvalue.Nil()
		if clock.Get("trusted").Bool {
			until = jsvalue.Str(valveISO(now.Add(7 * time.Minute)))
		}
		payload.Set(p("clock", clock))
		payload.Set(p("valid_until", until))
		payload.Set(p("as_of", stamp))
	}
	if previous.Kind == jsvalue.Object && !refresh {
		before, e := projectionContent(previous)
		if e != nil {
			return e
		}
		after, e := projectionContent(payload)
		if e != nil {
			return e
		}
		if before == after {
			return nil
		}
	}
	payload.Set(p("projection_revision", jsvalue.Num(float64(revision))))
	raw, err := jsvalue.Canonical(payload)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	err = policyDueOne(ctx, tx, `INSERT INTO conditional_irrigation_sync_projections(projection_kind,projection_key,projection_revision,payload_hash,payload_json)
 VALUES(?,?,?,?,?) ON CONFLICT(projection_kind,projection_key) DO UPDATE SET projection_revision=excluded.projection_revision,payload_hash=excluded.payload_hash,payload_json=excluded.payload_json`, spec.kind, key, revision, hex.EncodeToString(digest[:]), string(raw))
	if err != nil {
		return err
	}
	gateway, err := projectionGateway(ctx, tx)
	if err != nil || gateway == "" {
		return err
	}
	return policyDueOne(ctx, tx, `INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,sync_version,occurred_at,gateway_device_eui)
 VALUES(?,?,?,?,?,?,?,?)`, strings.ReplaceAll(uuid.NewString(), "-", ""), spec.aggregate, key, spec.op, string(raw), revision, valveISO(now), gateway)
}

// Only the linked peer with matching captured capabilities and current
// installation identity may receive an event. Local snapshots always persist.
func projectionGateway(ctx context.Context, tx *farmConn) (string, error) {
	rows, err := queryZones(ctx, tx, `SELECT s.server_url,s.cloud_user_id,s.gateway_device_eui,s.installation_uuid,s.peer_capabilities_request_id,s.peer_capabilities_json,s.peer_capabilities_context_json,
 i.current_gateway_device_eui AS gateway,i.installation_uuid AS installation FROM sync_link_state s JOIN installation_identity i ON i.singleton_id=1 WHERE s.peer_node='cloud' AND s.linked=1`)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	field := func(k string) string { return rows[0].Get(k).OrEmpty().MustString() }
	peer := outboxPeer{server: field("server_url"), user: field("cloud_user_id"), gateway: jsvalue.Upper(field("gateway_device_eui")), installation: field("installation_uuid"), nonce: field("peer_capabilities_request_id"), captured: field("peer_capabilities_context_json"), capabilities: field("peer_capabilities_json")}
	for _, value := range []string{peer.server, peer.user, peer.gateway, peer.installation} {
		if jsvalue.Trim(value) == "" {
			return "", nil
		}
	}
	if peer.gateway != jsvalue.Upper(field("gateway")) || peer.installation != field("installation") || !peer.supportsConditional() {
		return "", nil
	}
	return peer.gateway, nil
}
