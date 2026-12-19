package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// No credential or capability nonce survives the handoff. A refresh can
// rotate the bearer without transferring ownership to a different account.
type dispatchPeer struct {
	server, installation, gateway, user, uuid, linkedAt string
	id                                                  int64
}

func dispatchPeerOf(t refreshTarget) dispatchPeer {
	return dispatchPeer{t.peer.server, t.peer.installation, t.peer.gateway, t.peer.user, t.uuid, t.linkedAt, t.id}
}

type localDelivery struct {
	wm                                *watermarkCommand
	revision                          *networkRevisionKind
	membership                        *membershipDelivery
	zone                              *zoneDelivery
	id                                int64
	kind, gateway, stamp, effect, key string
	base                              int64
	payload, resource                 jsvalue.Value
	valid                             bool
}

var dispatchHex = regexp.MustCompile("^[a-f0-9]{32}$")

func dispatchUUID(s string) bool {
	return dispatchHex.MatchString(s) || membershipZoneUUID.MatchString(s)
}
func dispatchText(v jsvalue.Value) string {
	if v.Kind == jsvalue.Undefined || v.Kind == jsvalue.Null {
		return ""
	}
	return jsvalue.Trim(v.MustString())
}
func deliveryInteger(v jsvalue.Value) bool {
	return v.Kind == jsvalue.Number && v.Num >= 0 && v.Num <= 9007199254740991 && math.Trunc(v.Num) == v.Num
}

// The allowlist precedes even the delivery-ID lookup. A command outside
// this offline subset cannot borrow a stored ACK from a supported family.
func parseLocalDelivery(env jsvalue.Value, gateway, stamp string) (localDelivery, bool) {
	id, kind := env.Get("commandId"), env.Get("commandType")
	if !deliveryInteger(id) || id.Num == 0 || kind.Kind != jsvalue.String {
		return localDelivery{}, false
	}
	c := localDelivery{id: int64(id.Num), kind: kind.MustString(), gateway: gateway, stamp: stamp, payload: env.Get("payload")}
	p := c.payload
	prefix, field := "", "assignment_uuid"
	switch c.kind {
	case wmSet, wmDelete, wmDepths, wmChameleon:
		if c.kind == wmDepths && p.Get("soilMoistureProbeDepthsJson").Kind != jsvalue.Undefined && p.Get("base_sync_version").Kind == jsvalue.Undefined && !p.Get("effect_key").Truthy() && !env.Get("effectKey").Truthy() {
			return c, false
		}
		c.wm = &watermarkCommand{env: env}
		return c, true
	case "UPSERT_DEVICE_INSTALLATION_LOCATION", "UPSERT_DEVICE_RADIO_CONFIGURATION":
		c.revision = &networkLocationRevision
		if c.kind == "UPSERT_DEVICE_RADIO_CONFIGURATION" {
			c.revision = &networkRadioRevision
		}
		c.valid = p.Kind == jsvalue.Object
		if key := p.Get("effect_key"); key.Truthy() {
			c.effect = key.MustString()
		}
		return c, true
	case "ASSIGN_DEVICE_TO_ZONE", "REMOVE_DEVICE_FROM_ZONE", "REPLACE_WEATHER_STATION_ZONES":
		c.membership = &membershipDelivery{env: env}
		c.valid = c.bindMembership()
		return c, true
	case "UPSERT_ZONE", "DELETE_ZONE", "UPSERT_ZONE_LOCATION", "UPSERT_ZONE_CONFIG":
		c.zone = &zoneDelivery{env: env}
		c.valid = c.bindZone()
		return c, true
	case "UPSERT_ZONE_NAME", "UPSERT_DEVICE_NAME":
		c.valid = true
		return c, true
	case "UPSERT_SCOPED_USER":
		prefix, field, c.resource = "scoped_user", "user_uuid", p.Get("user")
	case "RESET_SCOPED_USER_PASSWORD":
		prefix, field, c.resource = "scoped_user_password", "user_uuid", p
	case "UPSERT_USER_ZONE_ASSIGNMENT":
		prefix, c.resource = "scoped_zone_assignment", p.Get("zone_assignment")
	case "DELETE_USER_ZONE_ASSIGNMENT":
		prefix, c.resource = "scoped_zone_assignment", p
	case "UPSERT_USER_PLOT_ASSIGNMENT":
		prefix, c.resource = "scoped_plot_assignment", p.Get("plot_assignment")
	case "DELETE_USER_PLOT_ASSIGNMENT":
		prefix, c.resource = "scoped_plot_assignment", p
	default:
		return c, false
	}
	c.key = jsvalue.Lower(dispatchText(c.resource.Get(field)))
	base := c.resource.Get("base_sync_version")
	if !dispatchUUID(c.key) || !deliveryInteger(base) {
		return c, true
	}
	c.base = int64(base.Num)
	expected := fmt.Sprintf("%s:%s:%d", prefix, c.key, c.base)
	if dispatchText(commandFirst(p.Get("effect_key"), p.Get("effectKey"), env.Get("effectKey"))) != expected {
		return c, true
	}
	c.effect = expected
	c.valid = dispatchUUID(jsvalue.Lower(p.Get("command_id").OrEmpty().MustString())) && p.Get("command_type").Kind == jsvalue.String && p.Get("command_type").MustString() == c.kind
	return c, true
}

// Dispatch is explicit. Each delivery is an independent transaction, so
// a failed write can be polled again without reapplying earlier commands.
func (b *backend) dispatchCommands(ctx context.Context, poll commandPollResult, clock func() time.Time) error {
	for _, item := range poll.normal {
		if err := b.dispatchLocal(ctx, poll.peer, item.Get("_pendingCommandEnvelope"), jsdate.ISOString(clock())); err != nil {
			return err
		}
	}
	return nil
}

func (b *backend) dispatchLocal(ctx context.Context, peer dispatchPeer, env jsvalue.Value, stamp string) (err error) {
	defer jsvalue.CatchConversion(&err)
	c, ok := parseLocalDelivery(env, peer.gateway, stamp)
	if !ok || peer.gateway == "" {
		return nil
	}
	var held map[string]struct{}
	for attempt := 0; attempt < 4; attempt++ {
		err = b.dispatchWithWriters(ctx, peer, c, held)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			break
		}
		held = drift.required
	}
	// The lifecycle adapter records failures only after rolling back the
	// mutation. Re-enter the peer and delivery checks before writing that ACK.
	if err != nil && c.primaryMembership() && c.valid && ctx.Err() == nil {
		c.membership.failure = err
		return b.dispatchWithWriters(ctx, peer, c, nil)
	}
	return err
}

func (b *backend) dispatchWithWriters(ctx context.Context, peer dispatchPeer, c localDelivery, held map[string]struct{}) error {
	// Match local membership writes: acquire the backend gate before valve writers.
	b.writes.RLock()
	defer b.writes.RUnlock()
	if len(held) > 0 {
		unlock, err := b.valves.lockPolicy(ctx, held)
		if err != nil {
			return err
		}
		defer unlock()
	}
	d := &b.outboxDelivery
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.commandPeer != (dispatchPeer{}) && d.commandPeer != peer {
		return nil
	}
	var queued, invalidate bool
	err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		// A dispatched command also needs the poll's account generation;
		// a change stops the poll (no-op outside a dispatched command).
		if e := checkCommandPeer(ctx, tx); e != nil {
			return e
		}
		current, e := readRefreshTarget(ctx, tx)
		if e != nil || dispatchPeerOf(current) != peer {
			return e
		}
		if c.wm != nil {
			queued, e = c.dispatchWatermark(ctx, tx)
			return e
		}
		replay, found, e := c.replay(ctx, tx)
		if e != nil {
			return e
		}
		if found {
			if replay.Kind != jsvalue.Object {
				return nil
			}
			queued = true
			return c.queue(ctx, tx, replay)
		}
		if !c.valid {
			return nil
		}
		var ack jsvalue.Value
		origin := "cloud"
		if c.revision != nil {
			ack, e = c.applyRevision(ctx, tx)
			invalidate = e == nil && ack.Get("result").MustString() == "APPLIED"
		} else if c.membership != nil {
			if c.primaryMembership() {
				origin = "edge"
				ack, e = c.applyPrimaryMembership(ctx, tx, held)
				if e == nil && ack.Get("result").MustString() == "FAILED_RETRYABLE" {
					queued = true
					return c.queue(ctx, tx, ack)
				}
			} else {
				ack, e = c.applyWeatherMembership(ctx, tx)
			}
			invalidate = e == nil && ack.Get("result").MustString() == "APPLIED"
		} else if c.zone != nil {
			ack, e = c.applyZone(ctx, tx, held)
			if e != nil {
				return e
			}
			if c.zone.legacy {
				origin = "edge"
				if ack.Get("result").MustString() != "APPLIED" {
					queued = true
					return c.queue(ctx, tx, ack)
				}
			}
			invalidate = ack.Get("result").MustString() == "APPLIED"
		} else if c.effect == "" {
			ack, e = c.rename(ctx, tx)
		} else {
			ack, e = c.applyScoped(ctx, tx)
			invalidate = e == nil && ack.Get("result").MustString() == "APPLIED"
		}
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,device_eui,command_type,effect_key,applied_at,result,result_detail,originator)
 VALUES(?,?,?,NULLIF(?,''),?,?,?,?)`, fmt.Sprint(c.id), c.ledgerEUI(), c.kind, c.effect, c.stamp, ack.Get("result").MustString(), rainJSON(ack), origin)
		if e != nil {
			return e
		}
		queued = true
		return c.queue(ctx, tx, ack)
	})
	if err == nil && queued {
		d.commandPeer = peer
		if c.wm != nil && c.wm.more {
			return c.finishWatermark(ctx, b, peer)
		}
		if invalidate {
			b.scopes.Clear()
		}
	}
	return err
}

func (c localDelivery) queue(ctx context.Context, tx *farmConn, ack jsvalue.Value) error {
	id := fmt.Sprint(c.id)
	if _, err := tx.ExecContext(ctx, "DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL", id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES(?,?,?)", id, rainJSON(ack), c.stamp)
	return err
}

func (c localDelivery) replay(ctx context.Context, tx *farmConn) (jsvalue.Value, bool, error) {
	const query = `SELECT command_id,command_type,device_eui,result,result_detail,applied_at,effect_key,binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE `
	var id, kind, gateway, result string
	var detail, effect sql.NullString
	var at string
	var protected int
	read := func(where string, args ...any) error {
		return tx.QueryRowContext(ctx, query+where, args...).Scan(&id, &kind, &gateway, &result, &detail, &at, &effect, &protected)
	}
	err := read("command_id=?", fmt.Sprint(c.id))
	if errors.Is(err, sql.ErrNoRows) && c.effect != "" && c.membership == nil && c.revision == nil {
		switch {
		case c.zone == nil:
			err = read("effect_key=? AND command_type=? ORDER BY applied_at,command_id LIMIT 1", c.effect, c.kind)
		case c.zone.terra:
			if c.valid && c.effect == fmt.Sprintf("terra-selection:%s:%d:%d", c.key, c.base, c.zone.target) {
				err = read("effect_key=? AND command_type=? AND result='APPLIED' ORDER BY applied_at,command_id LIMIT 1", c.effect, c.kind)
			}
		case c.valid && upperTrim(dispatchText(c.resource.Get("gateway_device_eui"))) == c.gateway:
			err = read(`effect_key=? AND command_type=? AND device_eui=? AND
 CASE WHEN json_valid(result_detail) THEN json_extract(result_detail,'$.payloadHash') END=?
 ORDER BY applied_at,command_id LIMIT 1`, c.effect, c.kind, c.gateway, c.zone.hash)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, false, nil
	}
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	// A protected row requires the separate exact-base validator. Neither
	// its provenance nor a different command family is replayable here.
	if protected != 0 || kind != c.kind || gateway != c.ledgerEUI() || result == "IN_PROGRESS" {
		return jsvalue.Value{}, true, nil
	}
	return c.replayAck(id, kind, result, at, detail, effect)
}
func (c localDelivery) replayAck(id, kind, result, at string, detail, effect sql.NullString) (jsvalue.Value, bool, error) {
	ack, e := jsvalue.Parse([]byte(detail.String))
	if e != nil || ack.Kind != jsvalue.Object {
		if e != nil {
			ack = jsvalue.Str(detail.String)
		}
		if detail.String != "" {
			ack = jsvalue.Obj(jsvalue.Property("storedResultDetail", ack))
		} else {
			ack = jsvalue.Obj()
		}
	}
	complete := true
	for _, key := range []string{"commandId", "status", "result", "duplicate"} {
		if ack.Get(key).Kind == jsvalue.Undefined {
			complete = false
		}
	}
	if id != fmt.Sprint(c.id) || !complete {
		if !ack.Get("commandType").Truthy() {
			ack.Set(jsvalue.Property("commandType", jsvalue.Str(kind)))
		}
		if v := ack.Get("effectKey"); v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined {
			ack.Set(jsvalue.Property("effectKey", nullableText(effect)))
		}
		if !ack.Get("appliedAt").Truthy() {
			ack.Set(jsvalue.Property("appliedAt", jsvalue.Str(at)))
		}
		ack.Set(jsvalue.Property("result", jsvalue.Str(result)))
		status := "NACKED"
		switch result {
		case "APPLIED":
			status = "ACKED"
		case "CONFLICT", "FAILED_RETRYABLE", "UNKNOWN":
			status = result
		}
		ack.Set(jsvalue.Property("commandId", jsvalue.Num(float64(c.id))))
		ack.Set(jsvalue.Property("status", jsvalue.Str(status)))
		ack.Set(jsvalue.Property("duplicate", jsvalue.Bool(true)))
	}
	return ack, true, nil
}
