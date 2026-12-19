package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"osi-edge/internal/jsvalue"
)

type boundOwner struct {
	id, kind, device, result, at string
	key, detail, actor           sql.NullString
	protected                    bool
}

const boundColumns = "SELECT command_id, command_type, device_eui, result, applied_at, effect_key, result_detail, originator, binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE "

func (o *boundOwner) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&o.id, &o.kind, &o.device, &o.result, &o.at, &o.key, &o.detail, &o.actor, &o.protected)
}

func (c boundDelivery) checkOwner(o boundOwner) error {
	switch {
	case o.protected:
		return boundStop("protected owner")
	case o.kind != c.kind:
		return boundStop("owner type mismatch")
	case o.device != c.device:
		return boundStop("owner device mismatch")
	case o.key.String != c.key:
		return boundStop("owner key mismatch")
	}
	return nil
}

// Defer only the byte-identical terminal exception until the exact owner
// and its stored detail have both been validated.
func (c boundDelivery) pending(ctx context.Context, tx *farmConn) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT payload_json FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL", c.id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var exception string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return "", err
		}
		v, e := jsvalue.Parse([]byte(body))
		if e != nil || v.Kind != jsvalue.Object {
			return "", boundStop("invalid pending answer")
		}
		if v.Get("commandId").Kind != jsvalue.Undefined && stationString(v.Get("eventUuid"), c.event) && stationString(v.Get("effectKey"), c.key) && c.aliases(v) {
			continue
		}
		if exception != "" && exception != body {
			return "", boundStop("multiple foreign answers")
		}
		exception = body
	}
	return exception, rows.Err()
}

func (c boundDelivery) decide(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	none := jsvalue.Nil()
	if err := checkCommandPeer(ctx, tx); err != nil {
		return none, err
	}
	current, err := readRefreshTarget(ctx, tx)
	if err != nil {
		return none, err
	}
	if dispatchPeerOf(current) != c.peer {
		return none, boundStop("transaction peer changed")
	}
	if err := membershipLinkFence(ctx, tx); err != nil {
		var refusal *scheduleError
		if errors.As(err, &refusal) && refusal.code == "link_in_progress" {
			return none, boundStop("link in progress")
		}
		return none, err
	}
	if !stationString(c.raw.Get("leasedToGateway"), c.peer.gateway) {
		return none, boundStop("wrong lease")
	}
	exception, err := c.pending(ctx, tx)
	if err != nil {
		return none, err
	}
	var o boundOwner
	err = o.scan(tx.QueryRowContext(ctx, boundColumns+"command_id=?", c.id))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return none, err
	}
	// Neither unresolved state qualifies for the stored terminal ACK exception.
	recoverable := o.result == "IN_PROGRESS" || o.result == "UNKNOWN"
	if exception != "" && (err != nil || recoverable || exception != o.detail.String) {
		return none, boundStop("foreign pending answer")
	}
	if err == nil {
		if err := c.checkOwner(o); err != nil {
			return none, err
		}
		if recoverable {
			return c.uncertain(ctx, tx, o)
		}
		ack, e := c.terminal(o, false)
		if e != nil {
			return none, e
		}
		return c.queue(ctx, tx, ack)
	}
	expiry, err := valveCommandExpiry(c.raw, c.kind, valveISO(c.now), time.UTC)
	if err != nil {
		return none, err
	}
	ack, err := c.effects(ctx, tx)
	if err != nil {
		return none, err
	}
	if ack.Kind == jsvalue.Object {
		return c.queue(ctx, tx, ack)
	}
	// An unscoped valve can reach the transport without a ledger marker.
	// A reservation rules out a fresh miss or plain expiry, even without a key.
	if c.valve {
		var reserved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM valve_actuation_expectations WHERE command_id=? AND device_eui=? COLLATE NOCASE)`, c.id, c.device).Scan(&reserved); err != nil {
			return none, err
		}
		if reserved {
			return none, boundStop("valve expectation without ledger owner")
		}
	}
	if !expiry.Get("terminal").Bool {
		return none, errBoundMiss
	}
	if !stationString(expiry.Get("result"), "EXPIRED") {
		return none, boundStop("expiry not proven")
	}
	env := editCopy(c.raw)
	env.Set(jsvalue.Property("commandId", c.number()))
	env.Set(jsvalue.Property("effectKey", jsvalue.Str(c.key)))
	return persistPreDispatchTerminalAck(ctx, tx, env, c.kind, c.peer.gateway, c.now, expiry)
}

func (c boundDelivery) number() jsvalue.Value {
	return commandFirst(c.raw.Get("commandId"), c.raw.Get("command_id"))
}
func (c boundDelivery) queue(ctx context.Context, tx *farmConn, ack jsvalue.Value) (jsvalue.Value, error) {
	d := localDelivery{id: int64(c.number().Num), stamp: valveISO(c.now)}
	if err := d.queue(ctx, tx, ack); err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}

func (c boundDelivery) chronology(at string) bool {
	linked, e := time.Parse(time.RFC3339Nano, c.peer.linkedAt)
	applied, f := time.Parse(time.RFC3339Nano, at)
	return e == nil && f == nil && !linked.After(applied)
}

func (c boundDelivery) correlate(ack jsvalue.Value) jsvalue.Value {
	p, s := jsvalue.Property, jsvalue.Str
	ack.Set(p("commandId", c.number()))
	ack.Set(p("eventUuid", s(c.event)))
	ack.Set(p("commandType", s(c.kind)))
	ack.Set(p("effectKey", s(c.key)))
	for _, name := range []string{"aggregateType", "aggregateKey"} {
		ack.Set(p(name, nullish(c.raw.Get(name))))
	}
	return ack
}

func (c boundDelivery) terminal(o boundOwner, cross bool) (jsvalue.Value, error) {
	none := jsvalue.Nil()
	if !c.chronology(o.at) {
		return none, boundStop("terminal chronology")
	}
	ack, err := jsvalue.Parse([]byte(o.detail.String))
	if err != nil || ack.Kind != jsvalue.Object {
		return none, boundStop("invalid terminal detail")
	}
	switch o.result {
	case "APPLIED", "CONFLICT", "EXPIRED", "REJECTED_PERMANENT", "NACKED":
	case "FAILED_RETRYABLE":
		if !c.valve || !stationString(ack.Get("reason"), "transport_pending") || !stationString(ack.Get("transportPhase"), "UNKNOWN") {
			return none, boundStop("unsafe retry")
		}
	default:
		return none, boundStop("result not replayable")
	}
	source := c
	source.id = o.id
	// Only stored correlation may be null. The owner has already matched.
	// Leave commandId and result untouched so missing values still fail.
	for _, group := range []struct {
		value string
		names []string
	}{
		{c.event, []string{"eventUuid", "event_uuid"}},
		{c.key, []string{"effectKey", "effect_key"}},
		{c.kind, []string{"commandType", "command_type"}},
		{c.device, []string{"device", "deviceEui", "device_eui", "devEui", "dev_eui"}},
	} {
		for _, name := range group.names {
			if ack.Get(name).Kind == jsvalue.Null {
				ack.Set(jsvalue.Property(name, jsvalue.Str(group.value)))
			}
		}
	}
	if ack.Get("commandId").Kind == jsvalue.Undefined || !stationString(ack.Get("result"), o.result) || !source.aliases(ack) {
		return none, boundStop("terminal detail conflict")
	}
	// The answer is osi-command-ledger replayAck (index.js:186-199 at
	// de8abaa0), built from the stored facts after every check above. The
	// exact delivery of a complete terminal ACK gets them unchanged. Any
	// other delivery gets the facts with the poll's commandId, commandType,
	// effectKey, appliedAt, replay status, result and duplicate:true, and
	// nothing the ledger row does not hold. A pending verbatim copy stays
	// acceptable to a later delivery: decide() admits an answer byte-equal
	// to the stored detail.
	return ledgerReplayFacts(c.number(), o.detail, sql.NullString{String: o.kind, Valid: true}, o.key,
		sql.NullString{String: o.at, Valid: true}, sql.NullString{String: o.result, Valid: true}, !cross), nil
}

func (c boundDelivery) effects(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	rows, err := tx.QueryContext(ctx, boundColumns+"effect_key=? ORDER BY applied_at,command_id", c.key)
	if err != nil {
		return jsvalue.Nil(), err
	}
	defer rows.Close()
	first := jsvalue.Nil()
	var outcome string
	for rows.Next() {
		var o boundOwner
		if err := o.scan(rows); err != nil {
			return jsvalue.Nil(), err
		}
		if err := c.checkOwner(o); err != nil {
			return jsvalue.Nil(), err
		}
		ack, e := c.terminal(o, true)
		if e != nil {
			return jsvalue.Nil(), e
		}
		if first.Kind == jsvalue.Null {
			first, outcome = ack, o.result
		} else if o.result != outcome {
			return jsvalue.Nil(), boundStop("effect owners disagree")
		}
	}
	return first, rows.Err()
}

func (c boundDelivery) uncertain(ctx context.Context, tx *farmConn, o boundOwner) (jsvalue.Value, error) {
	none := jsvalue.Nil()
	if !c.valve {
		return none, boundStop("outside uncertain set")
	}
	if !stationString(c.raw.Get("actorUserUuid"), o.actor.String) {
		log.Printf("ordinary command=%s local and cloud actor differ", c.id)
	}
	if err := c.diagnose(ctx, tx, o); err != nil {
		return none, err
	}
	result, phase, detail := "FAILED_RETRYABLE", "UNKNOWN", "STREGA transport owner is unresolved"
	if o.result == "IN_PROGRESS" { // 0.9 replayDelivery recovers IN_PROGRESS only (index.js:328)
		proven, err := c.provenRejection(ctx, tx, o)
		if err != nil {
			return none, err
		}
		if proven != "" {
			result, phase, detail = "REJECTED_PERMANENT", proven, "STREGA enqueue failed before acceptance"
		}
	}
	p, s := jsvalue.Property, jsvalue.Str
	applied := none
	if _, err := time.Parse(time.RFC3339Nano, o.at); err == nil {
		applied = s(o.at)
	}
	ack := c.correlate(jsvalue.Obj(p("status", s(ledgerReplayStatus(result))), p("result", s(result)), p("appliedAt", applied), p("appliedSyncVersion", none), p("duplicate", jsvalue.Bool(false)), p("reason", s("transport_pending")), p("detail", s(detail)), p("transportPhase", s(phase))))
	r, err := tx.ExecContext(ctx, `UPDATE applied_commands SET result=?,result_detail=?,last_error='transport_pending'
 WHERE command_id=? AND result=? AND command_type=? AND device_eui=? AND effect_key=? AND binding_hash IS NULL AND intent_hash IS NULL`, result, rainJSON(ack), c.id, o.result, c.kind, c.device, c.key)
	if err != nil {
		return none, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return none, err
	}
	if n != 1 {
		return none, boundStop("owner write count")
	}
	return c.queue(ctx, tx, ack)
}
