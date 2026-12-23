package main

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

// Explicit handoff of one already normalized poll item. The recorder is
// downstream of the commit. Managed clears remain queued in SQLite.
type scheduleCommandAdapter struct {
	gateway        string
	now            func() time.Time
	record         func(jsvalue.Value)
	afterDiscovery func() // disposable fixtures can move a valve before writer acquisition
}

type scheduleCommand struct {
	input, ack      jsvalue.Value
	gateway, target string
	at              time.Time
}

var errScheduleOwner = errors.New("schedule command ID has an unresolved owner")

func mapScheduleCommand(cmd jsvalue.Value, a scheduleCommandAdapter) (scheduleCommand, error) {
	var c scheduleCommand
	env := cmd.Get("_pendingCommandEnvelope")
	id, kind, raw := env.Get("commandId"), env.Get("commandType"), env.Get("payload")
	gateway, ok := normalizeValveDispatchEUI(a.gateway)
	if !ok || a.now == nil || a.record == nil || !deliveryInteger(id) || id.Num == 0 || raw.Kind != jsvalue.Object ||
		kind.Kind != jsvalue.String || cmd.Get("commandType").Kind != jsvalue.String || kind.MustString() != cmd.Get("commandType").MustString() ||
		(kind.MustString() != "UPDATE_SCHEDULE" && kind.MustString() != "UPSERT_SCHEDULE") {
		return c, errors.New("expected admitted schedule command")
	}
	field, version, err := lifecycleFields(raw, cmd, env)
	if err != nil {
		return c, err
	}
	p, str := jsvalue.Property, jsvalue.Str
	metric, mode := field("triggerMetric", "trigger_metric"), field("responseMode", "response_mode")
	if nullish(metric).Kind == jsvalue.Null {
		metric = str("SWT_WM1")
	}
	if nullish(mode).Kind == jsvalue.Null {
		mode = str("proportional")
	}
	patch := jsvalue.Obj(p("trigger_metric", metric), p("response_mode", mode),
		p("threshold_kpa", field("thresholdKpa", "threshold_kpa")), p("duration_minutes", field("durationMinutes", "duration_minutes")),
		p("enabled", field("enabled", "")))
	zone, zoneID := field("zoneUuid", "zone_uuid"), field("zoneId", "zone_id")
	// Deliberate difference from 0.9, which lets zoneId win: the cloud's
	// numeric ID can name another local zone, so a UUID decides alone.
	if dispatchText(zone) != "" {
		zoneID = jsvalue.Value{}
	}
	c.input = jsvalue.Obj(p("zoneId", zoneID), p("zoneUuid", zone), p("syncVersion", version), p("patch", patch))
	c.gateway = gateway
	c.target = upperTrim(zoneFallback(field("gatewayDeviceEui", "gateway_device_eui"), str(gateway)).MustString())
	c.at = a.now()
	outer := func(key string, fallback jsvalue.Value) jsvalue.Value {
		if v := env.Get(key); nullish(v).Kind != jsvalue.Null {
			return v
		}
		return commandFirst(cmd.Get(key), fallback)
	}
	c.ack = jsvalue.Obj(p("commandId", id), p("commandType", kind), p("deviceEui", str(gateway)),
		p("eventUuid", outer("eventUuid", jsvalue.Nil())), p("aggregateType", outer("aggregateType", jsvalue.Nil())),
		p("aggregateKey", outer("aggregateKey", zone)), p("effectKey", commandFirst(env.Get("effectKey"), raw.Get("effect_key"), raw.Get("effectKey"))),
		p("requestedSyncVersion", version), p("appliedSyncVersion", version))
	return c, nil
}

func (c scheduleCommand) discover(ctx context.Context, b *backend) (map[string]struct{}, error) {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// Missing zones still need a ledger lookup before zone_not_found.
	id, uuid, err := legacyScheduleZone(ctx, conn, c.input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	keys, err := dailyScheduleWriterSet(ctx, conn, id, uuid, sql.NullString{}, nil)
	if errors.Is(err, errDailyPolicyWriterSet) {
		return keys, nil
	}
	return keys, err
}

// A failed mutation must roll back before its failure can be acknowledged.
// Every attempt, including an ACK-only transaction, first checks the ledger.
func (c scheduleCommand) transaction(ctx context.Context, b *backend, held map[string]struct{}, failure error) (jsvalue.Value, error) {
	outcome, reason := "APPLIED", ""
	var mutate func(*farmConn) error
	if failure == nil {
		mutate = func(tx *farmConn) error {
			if c.target != c.gateway {
				return scheduleRefusal(409, "gateway_mismatch", "command gateway does not match this gateway")
			}
			_, err := applyLegacyScheduleTx(ctx, tx, c.input, c.at, held)
			return err
		}
	} else {
		outcome, reason = "FAILED_RETRYABLE", lifecycleRetryReason(failure)
		var refusal *scheduleError
		if errors.As(failure, &refusal) && refusal.status >= 400 && refusal.status < 500 && refusal.code != "membership_drift" {
			outcome, reason = "REJECTED_PERMANENT", refusal.code
		}
	}
	return b.lifecycleAckTx(ctx, held, c.ack, c.at, "", outcome, reason, mutate)
}

// lifecycleRetryReason is the reason and detail of a FAILED_RETRYABLE
// lifecycle ACK: the error's message, as routes.js answers it. 0.9 sends a
// driver or SQL message too; that text can name tables, columns and stored
// values, so any error this code did not word itself stays
// lifecycle_retryable. That redaction is a deliberate difference from f7466016.
func lifecycleRetryReason(failure error) string {
	var drift *membershipDrift
	var refusal *scheduleError
	switch {
	case errors.As(failure, &drift):
		return "affected valve membership changed; retry lifecycle operation"
	case errors.As(failure, &refusal):
		return refusal.message
	case errors.Is(failure, errPlanIncidentMalformed):
		return errPlanIncidentMalformed.Error()
	case errors.Is(failure, errPlanControlMalformed):
		return errPlanControlMalformed.Error()
	}
	return "lifecycle_retryable"
}

// Run the mutation only for a new owner. A nil mutation persists a refusal
// after the original transaction rolled back. Both paths honor prior IDs.
func (b *backend) lifecycleAckTx(ctx context.Context, held map[string]struct{}, raw jsvalue.Value, at time.Time, policyEffect, outcome, reason string, mutate func(*farmConn) error) (jsvalue.Value, error) {
	return b.guardedLifecycleAckTx(ctx, held, &raw, at, policyEffect, outcome, reason, nil, mutate)
}

// A device identity guard must precede even replay. The mutation may add
// commit-time cleanup facts to the ACK before normalization and persistence.
func (b *backend) guardedLifecycleAckTx(ctx context.Context, held map[string]struct{}, raw *jsvalue.Value, at time.Time, policyEffect, outcome, reason string, guard, mutate func(*farmConn) error) (jsvalue.Value, error) {
	ack, release, err := b.holdLifecycleAckTx(ctx, held, raw, at, policyEffect, outcome, reason, guard, mutate)
	release()
	return ack, err
}

// holdLifecycleAckTx is guardedLifecycleAckTx that keeps the write gate and
// the valve writers after a commit, for work that must follow it under the
// same writers (UNCLAIM_DEVICE). The caller calls release when that work is
// done; a second call does nothing. When err is set, release has already run.
func (b *backend) holdLifecycleAckTx(ctx context.Context, held map[string]struct{}, raw *jsvalue.Value, at time.Time, policyEffect, outcome, reason string, guard, mutate func(*farmConn) error) (ack jsvalue.Value, release func(), err error) {
	unlock := func() {}
	b.writes.RLock()
	release = sync.OnceFunc(func() {
		unlock()
		b.writes.RUnlock()
	})
	kept := false
	defer func() {
		if !kept {
			release()
		}
	}()
	if len(held) > 0 {
		if unlock, err = b.valves.lockPolicy(ctx, held); err != nil {
			unlock = func() {}
			return ack, release, err
		}
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		if guard != nil {
			if err := guard(tx); err != nil {
				return err
			}
		}
		id := raw.Get("commandId")
		delivery := localDelivery{id: int64(id.Num), stamp: valveISO(at)}
		prior, result, err := (queueDecision{id: id, stored: id.MustString()}).prior(ctx, tx)
		if err != nil {
			return err
		}
		if result == "IN_PROGRESS" {
			return errScheduleOwner
		}
		if prior.Kind != jsvalue.Object && policyEffect != "" {
			prior, err = delivery.priorPolicyEffect(ctx, tx, raw.Get("commandType").MustString(), policyEffect)
			if err != nil {
				return err
			}
		}
		if prior.Kind == jsvalue.Object {
			ack = prior
			return delivery.queue(ctx, tx, ack)
		}
		if mutate != nil {
			if err := mutate(tx); err != nil {
				return err
			}
		}

		raw.Set(jsvalue.Property("result", jsvalue.Str(outcome)))
		raw.Set(jsvalue.Property("error", jsvalue.Str(reason)))
		q, err := normalizeQueueAck(*raw, func() time.Time { return at })
		if err != nil {
			return err
		}
		ack = q.initial
		if q.result != "FAILED_RETRYABLE" {
			if err = q.insertTerminal(ctx, tx, rainJSON(ack)); err != nil {
				return err
			}
		}
		return delivery.queue(ctx, tx, ack)
	})
	kept = err == nil
	return ack, release, err
}

func (b *backend) applyScheduleCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter) (err error) {
	defer jsvalue.CatchConversion(&err)
	c, err := mapScheduleCommand(cmd, a)
	if err != nil {
		return err
	}
	var ack jsvalue.Value
	var held map[string]struct{}
	for attempt := 0; attempt < 3; attempt++ {
		held, err = c.discover(ctx, b)
		if err != nil {
			break
		}
		if a.afterDiscovery != nil {
			a.afterDiscovery()
		}
		ack, err = c.transaction(ctx, b, held, nil)
		var refusal *scheduleError
		if !errors.As(err, &refusal) || refusal.code != "membership_drift" {
			break
		}
	}
	if errors.Is(err, errAckProtected) || errors.Is(err, errScheduleOwner) || errors.Is(err, errCommandPeerChanged) {
		return err
	}
	if err != nil {
		var refusal *scheduleError
		if !errors.As(err, &refusal) || refusal.code == "membership_drift" || refusal.status >= 500 {
			held = nil
		}
		ack, err = c.transaction(ctx, b, held, err)
		if err != nil {
			return err
		}
	}
	p := jsvalue.Property
	a.record(jsvalue.Obj(p("topic", jsvalue.Str("devices/"+c.gateway+"/command_ack")), p("payload", ack), p("qos", jsvalue.Num(1))))
	return nil
}

func lifecycleFields(raw, cmd, env jsvalue.Value) (func(string, string) jsvalue.Value, jsvalue.Value, error) {
	// Preserve explicit nulls. Payload aliases precede even the canonical
	// spelling on the flattened item, which may carry an outer version.
	field := func(primary, alternate string) jsvalue.Value {
		for _, src := range []jsvalue.Value{raw, cmd, env} {
			if v := src.Get(primary); v.Kind != jsvalue.Undefined {
				return v
			}
			if alternate != "" {
				if v := src.Get(alternate); v.Kind != jsvalue.Undefined {
					return v
				}
			}
		}
		return jsvalue.Value{}
	}
	version := nullish(field("appliedSyncVersion", "applied_sync_version"))
	if version.Kind == jsvalue.Null {
		version = nullish(field("syncVersion", "sync_version"))
	}
	if version.Kind != jsvalue.Null {
		version = jsvalue.Num(version.MustNumber())
		if !deliveryInteger(version) {
			return nil, version, errors.New("invalid schedule command version")
		}
	}
	return field, version, nil
}
