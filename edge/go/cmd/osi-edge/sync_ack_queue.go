package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Explicit disposable handoff at command-ack-queue-rest. There is no
// trusted runtime here, even if the payload claims a protected context.
type ackQueueAdapter struct {
	now    func() time.Time
	record func(string)
	// fence, when set, runs in the queue transaction after the peer check;
	// an error rolls the answer back and nothing is recorded.
	fence func(context.Context, *farmConn) error
	// owner, when set, is the delivery's effect key and canonical device,
	// stored on a new terminal ledger row in place of the ACK's own (G4 in
	// edge/contracts/dispatch-inventory.json). The queued payload is unchanged.
	owner *queueOwner
	// held reports that the caller already holds b.writes for reading.
	held bool
}

type queueOwner struct{ effect, device string }

var errAckProtected = errors.New("protected_command_conflict")

func ackProtectedType(kind string) bool {
	switch kind {
	case wmSet, wmDelete, wmDepths, wmChameleon:
		return true
	}
	return false
}

func classifyQueueResult(incoming, detail string) string {
	switch incoming {
	case "SUCCESS", "APPLIED", "ACKED":
		return "APPLIED"
	case "EXPIRED", "REJECTED_PERMANENT", "NACKED":
		return incoming
	case "FAILED":
		lower := jsvalue.Lower(detail)
		for _, part := range []string{"invalid", "unsupported", "missing valve deveui", "missing sensor deveui"} {
			if strings.Contains(lower, part) {
				return "REJECTED_PERMANENT"
			}
		}
	}
	return "FAILED_RETRYABLE"
}

type queueDecision struct {
	stored, kind, result, at, effect, device string
	id, initial                              jsvalue.Value
}

func normalizeQueueAck(raw jsvalue.Value, now func() time.Time) (q queueDecision, err error) {
	defer jsvalue.CatchConversion(&err)
	if raw.Kind == jsvalue.String {
		raw, err = jsvalue.Parse([]byte(raw.MustString()))
		if err != nil {
			return q, err
		}
	}
	if raw.Kind != jsvalue.Object {
		return q, errors.New("malformed_command")
	}
	get, p, str := raw.Get, jsvalue.Property, jsvalue.Str
	q.stored = dispatchText(get("commandId"))
	if q.stored == "" {
		return q, errors.New("invalid_command_id")
	}
	q.id = str(q.stored)
	if n, e := strconv.ParseUint(q.stored, 10, 53); e == nil && n > 0 {
		q.id = jsvalue.Num(float64(n))
	}
	q.kind = upperTrim(get("commandType").OrEmpty().MustString())
	if ackProtectedType(q.kind) {
		return q, errAckProtected
	}
	nullable := func(key string) jsvalue.Value {
		v := get(key)
		if v.Kind == jsvalue.Undefined {
			return jsvalue.Nil()
		}
		return v
	}
	detail := ""
	if v := nullable("error"); v.Kind != jsvalue.Null {
		detail = v.MustString()
	}
	q.result = classifyQueueResult(upperTrim(commandFirst(get("result"), get("status")).OrEmpty().MustString()), detail)
	if at := commandFirst(get("timestamp"), get("appliedAt")); at.Truthy() {
		q.at = at.MustString()
	} else {
		q.at = jsdate.ISOString(now())
	}
	applied := nullable("appliedSyncVersion")
	if applied.Kind != jsvalue.Null {
		applied = jsvalue.Num(applied.MustNumber())
		if !deliveryInteger(applied) {
			applied = jsvalue.Nil()
		}
	}
	requested := nullable("requestedSyncVersion")
	if requested.Kind == jsvalue.Null {
		requested = get("requested_sync_version")
	}
	requested = jsvalue.Num(requested.MustNumber())
	if !deliveryInteger(requested) {
		requested = applied
	}
	duplicate := jsvalue.Lower(get("duplicate").OrEmpty().MustString()) == "true"
	reason := commandFirst(str(detail), get("reason"))
	q.initial = jsvalue.Obj(p("commandId", q.id), p("eventUuid", nullable("eventUuid")), p("aggregateType", nullable("aggregateType")),
		p("aggregateKey", nullable("aggregateKey")), p("commandType", commandFirst(str(q.kind))), p("status", str(ledgerReplayStatus(q.result))),
		p("result", str(q.result)), p("appliedAt", str(q.at)), p("requestedSyncVersion", requested), p("appliedSyncVersion", applied),
		p("duplicate", jsvalue.Bool(duplicate)), p("reason", reason), p("detail", reason))
	if v := get("valveCleanup"); v.Kind == jsvalue.Object || v.Kind == jsvalue.Array {
		q.initial.Set(p("valveCleanup", v))
	}
	if q.result != "FAILED_RETRYABLE" {
		q.effect = dispatchText(commandFirst(get("effectKey"), get("effect_key")))
		q.device = upperTrim(commandFirst(get("deviceEui"), get("devEui")).OrEmpty().MustString())
		if q.device == "" {
			q.device = "UNKNOWN"
		}
	}
	return q, nil
}

func (b *backend) queueRecordedAck(ctx context.Context, raw jsvalue.Value, a ackQueueAdapter) error {
	if a.record == nil || a.now == nil {
		return errors.New("missing ACK queue adapter")
	}
	q, err := normalizeQueueAck(raw, a.now)
	if err != nil {
		return err
	}
	if a.owner != nil && q.result != "FAILED_RETRYABLE" {
		q.effect, q.device = a.owner.effect, a.owner.device
	}
	serialized, err := b.persistQueueDecision(ctx, q, a)
	if err == nil {
		a.record(serialized)
	}
	return err
}

// An untrusted writer cannot replay or replace a protected command.
func (q queueDecision) prior(ctx context.Context, tx *farmConn) (jsvalue.Value, string, error) {
	var detail, kind, effect, at, result sql.NullString
	var protected int
	e := tx.QueryRowContext(ctx, `SELECT result_detail,command_type,effect_key,applied_at,result,
binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE command_id=?`, q.stored).Scan(&detail, &kind, &effect, &at, &result, &protected)
	if errors.Is(e, sql.ErrNoRows) {
		return jsvalue.Value{}, "", nil
	}
	if e != nil {
		return jsvalue.Value{}, "", e
	}
	if protected != 0 || ackProtectedType(jsvalue.Upper(kind.String)) {
		return jsvalue.Value{}, "", errAckProtected
	}

	return ledgerReplayPayload(q.id, detail, kind, effect, at, result), result.String, nil
}

func (q queueDecision) insertTerminal(ctx context.Context, tx *farmConn, serialized string) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator)
VALUES(?,?,?,COALESCE(NULLIF(?,''),'UNKNOWN'),?,?,?,'edge') ON CONFLICT(command_id) DO NOTHING`, q.stored, rainTextArg(q.effect), q.device, q.kind, q.result, q.at, serialized)

	return e
}

func (b *backend) persistQueueDecision(ctx context.Context, q queueDecision, a ackQueueAdapter) (serialized string, err error) {
	now, fence := a.now, a.fence
	if !a.held {
		b.writes.RLock()
		defer b.writes.RUnlock()
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if e := checkCommandPeer(ctx, tx); e != nil {
			return e
		}
		if fence != nil {
			if e := fence(ctx, tx); e != nil {
				return e
			}
		}
		prior, _, e := q.prior(ctx, tx)
		if e != nil {
			return e
		}
		key := q.stored
		serialized = rainJSON(q.initial)
		if q.result != "FAILED_RETRYABLE" {
			if prior.Kind == jsvalue.Object {
				serialized = rainJSON(prior)
				// persistReplayAck uses String(deliveryId), unlike a first write.
				key = q.id.MustString()
				// A padded alias must not replace another protected ID's pending ACK.
				if key != q.stored {
					var targetType string
					var protected int
					e = tx.QueryRowContext(ctx, "SELECT command_type,binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE command_id=?", key).Scan(&targetType, &protected)
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
					if protected != 0 || ackProtectedType(jsvalue.Upper(targetType)) {
						return errAckProtected
					}
				}
			} else {
				e = q.insertTerminal(ctx, tx, serialized)
				if e != nil {
					return e
				}
			}
		}
		if q.id.Kind != jsvalue.Number {
			return nil
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL", key); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES(?,?,?)", key, serialized, jsdate.ISOString(now()))
		return e
	})
	return serialized, err
}
