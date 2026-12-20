package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

const pauseCommandType = "PAUSE_IRRIGATION_POLICY"

const retryCommandType = "RETRY_IRRIGATION_VALVE"

const upsertCommandType = "UPSERT_IRRIGATION_POLICY"

type policyCommand struct {
	fields                      jsvalue.Value
	kind, device                string
	zone, expected, ack         jsvalue.Value
	actor, gateway, boundEffect string
	at                          time.Time
}

// Only the normalized envelope supplies the actor and applied version.
// The expected policy version is a separate, nullable concurrency check.
func mapPolicyCommand(kind string, cmd jsvalue.Value, a scheduleCommandAdapter) (policyCommand, string, error) {
	var c policyCommand
	env := cmd.Get("_pendingCommandEnvelope")
	id, raw := env.Get("commandId"), env.Get("payload")
	gateway, ok := normalizeValveDispatchEUI(a.gateway)
	if (kind != pauseCommandType && kind != retryCommandType && kind != upsertCommandType) || !ok || a.now == nil || a.record == nil || !deliveryInteger(id) || id.Num == 0 || raw.Kind != jsvalue.Object ||
		env.Get("commandType").Kind != jsvalue.String || env.Get("commandType").MustString() != kind ||
		cmd.Get("commandType").Kind != jsvalue.String || cmd.Get("commandType").MustString() != kind {
		return c, "", errors.New("expected admitted policy command")
	}
	c.kind, c.gateway, c.at = kind, gateway, a.now()
	p, str := jsvalue.Property, jsvalue.Str
	c.ack = jsvalue.Obj(p("commandId", id), p("commandType", str(kind)), p("eventUuid", env.Get("eventUuid")),
		p("aggregateType", env.Get("aggregateType")), p("aggregateKey", env.Get("aggregateKey")))
	c.actor = jsvalue.Lower(dispatchText(commandFirst(env.Get("actorUserUuid"), env.Get("actor_user_uuid"))))
	if !dispatchUUID(c.actor) {
		return c, "no trusted actor identity", nil
	}
	if upperTrim(dispatchText(commandFirst(raw.Get("gateway_device_eui"), raw.Get("gatewayDeviceEui")))) != gateway {
		return c, "gateway does not match this gateway", nil
	}
	c.zone = raw.Get("zone_uuid")
	if c.zone.Kind == jsvalue.Undefined {
		c.zone = raw.Get("zoneUuid")
	}
	if !c.zone.Truthy() {
		return c, "no zone scope", nil
	}
	version := env.Get("appliedSyncVersion")
	if nullish(version).Kind == jsvalue.Null {
		version = env.Get("applied_sync_version")
	}
	if nullish(version).Kind == jsvalue.Null && kind == retryCommandType {
		version = jsvalue.Nil()
	} else {
		version = jsvalue.Num(version.MustNumber())
		if !deliveryInteger(version) || (kind != retryCommandType && version.Num == 0) {
			return c, "no trusted applied sync version", nil
		}
	}
	c.boundEffect = c.policyEffect(raw, env)
	device := str(gateway)
	if kind == retryCommandType {
		// The cloud request allowlist excludes generation. Only persisted settings choose the plan.
		v := raw.Get("device_eui")
		if v.Kind == jsvalue.Undefined {
			v = raw.Get("deviceEui")
		}
		device = commandFirst(v, device)
		c.device = upperTrim(dispatchText(v))
	} else if kind == upsertCommandType {
		// Never merge nested HTTP policy fields or mutable actor/version metadata.
		c.fields = jsvalue.Obj(p("zone_uuid", c.zone))
		for _, key := range []string{"policy_uuid", "expected_policy_version", "condition", "timezone", "enabled",
			"observation_window_minutes", "min_interval_minutes", "max_daily_minutes", "delivery_settings", "schedules", "schedule_edits"} {
			if value := raw.Get(key); value.Kind != jsvalue.Undefined {
				c.fields.Set(p(key, value))
			}
		}
	} else {
		c.expected = raw.Get("expected_policy_version")
	}
	if nullish(env.Get("aggregateKey")).Kind == jsvalue.Null {
		c.ack.Set(p("aggregateKey", c.zone))
	}
	c.ack.Set(p("deviceEui", device))
	c.ack.Set(p("effectKey", commandFirst(env.Get("effectKey"), raw.Get("effect_key"), raw.Get("effectKey"))))
	c.ack.Set(p("appliedSyncVersion", version))
	c.ack.Set(p("requestedSyncVersion", version))
	return c, "", nil
}

// The ledger validates the payload key first, even when the ACK metadata
// uses an outer key. Only a fully bound policy effect can match another delivery.
func (c policyCommand) policyEffect(raw, env jsvalue.Value) string {
	key := dispatchText(commandFirst(raw.Get("effect_key"), raw.Get("effectKey"), env.Get("effectKey")))
	parts := strings.Split(key, ":")
	if len(parts) != 6 || parts[0] != "irrigation_policy" || parts[1] != jsvalue.Lower(c.kind) || parts[3] != c.gateway {
		return ""
	}
	actor, zone, request := jsvalue.Lower(parts[2]), jsvalue.Lower(parts[4]), jsvalue.Lower(parts[5])
	if !dispatchUUID(actor) || actor != c.actor || !dispatchUUID(zone) || !membershipZoneUUID.MatchString(request) {
		return ""
	}
	if zone != jsvalue.Lower(dispatchText(c.zone)) || request != jsvalue.Lower(dispatchText(commandFirst(raw.Get("request_id"), raw.Get("requestId")))) {
		return ""
	}
	return key
}

func (d localDelivery) priorPolicyEffect(ctx context.Context, tx *farmConn, kind, key string) (jsvalue.Value, error) {
	var id, result, at string
	var detail sql.NullString
	var protected int
	err := tx.QueryRowContext(ctx, `SELECT command_id,result,applied_at,result_detail,binding_hash IS NOT NULL OR intent_hash IS NOT NULL
 FROM applied_commands WHERE effect_key=? AND command_type=? ORDER BY applied_at,command_id LIMIT 1`, key, kind).Scan(&id, &result, &at, &detail, &protected)
	if errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Value{}, nil
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if protected != 0 {
		return jsvalue.Value{}, errAckProtected
	}
	if result == "IN_PROGRESS" {
		return jsvalue.Value{}, errScheduleOwner
	}
	ack, _, err := d.replayAck(id, kind, result, at, detail, sql.NullString{String: key, Valid: true})
	return ack, err
}

// A retry needs just the requested writer. Resolve the zone and check access
// inside the ledger transaction, after acquiring that writer and checking replay.
func (c policyCommand) retry(ctx context.Context, b *backend, a scheduleCommandAdapter) (jsvalue.Value, error) {
	if !valveDispatchEUI.MatchString(c.device) {
		return jsvalue.Value{}, scheduleRefusal(422, "invalid_device_eui", "device_eui must be 16 hexadecimal characters")
	}
	held := map[string]struct{}{c.device: {}}
	if a.afterDiscovery != nil {
		a.afterDiscovery()
	}
	var access policyAccess
	var frames []planPush
	var prepared jsvalue.Value
	mutated := false
	ack, err := b.lifecycleAckTx(ctx, held, c.ack, c.at, c.boundEffect, "APPLIED", "", func(tx *farmConn) error {
		id, uuid, err := policyZone(ctx, tx, c.zone)
		if err != nil {
			return err
		}
		access = policyAccess{id: id, uuid: uuid, scoped: true, actor: zoneActor{uuid: storedOf(c.actor)}}
		if err = access.authorize(ctx, tx, true); err != nil {
			return err
		}
		if err = membershipLinkFence(ctx, tx); err != nil {
			return err
		}
		prepared, frames, err = retryPolicyTx(ctx, tx, access, c.device, c.at)
		mutated = err == nil
		return err
	})
	if err == nil && mutated {
		// The durable revision survives a failed post-commit send. A replay
		// has no mutation and sends nothing.
		post := context.WithoutCancel(ctx)
		b.writes.RLock()
		b.postCommitRetry(post, c.device, frames, prepared.Get("revision"), c.at)
		b.notifyPolicy(post, access, []string{c.device})
		b.writes.RUnlock()
	}
	return ack, err
}

func (c policyCommand) pause(ctx context.Context, b *backend, a scheduleCommandAdapter) (jsvalue.Value, error) {
	id, uuid, err := policyZone(ctx, b.db, c.zone)
	if err != nil {
		return jsvalue.Value{}, err
	}
	access := policyAccess{id: id, uuid: uuid, scoped: true, actor: zoneActor{uuid: storedOf(c.actor)}}
	held, err := policyWriters(ctx, b.db, id)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if a.afterDiscovery != nil {
		a.afterDiscovery()
	}
	var active []jsvalue.Value
	mutated := false
	ack, err := b.lifecycleAckTx(ctx, held, c.ack, c.at, c.boundEffect, "APPLIED", "", func(tx *farmConn) error {
		if err := membershipLinkFence(ctx, tx); err != nil {
			return err
		}
		if err := access.authorize(ctx, tx, true); err != nil {
			return err
		}
		// Include legacy writers before disabling the legacy schedules.
		fresh, err := policyWriters(ctx, tx, id)
		if err != nil {
			return err
		}
		if !maps.Equal(held, fresh) {
			return scheduleRefusal(409, "membership_drift", "affected valve membership changed; retry the pause")
		}
		_, active, err = pausePolicyTx(ctx, tx, access, c.expected, c.at)
		mutated = err == nil
		return err
	})
	if err != nil || !mutated {
		return ack, err
	}
	// A replay only refreshes the durable ACK. No real cancellation or flush.
	post := context.WithoutCancel(ctx)
	var euis []string
	b.writes.RLock()
	defer b.writes.RUnlock()
	for _, row := range active {
		eui := row.Get("device_eui").MustString()
		b.postCommitPause(post, policyIntent{zoneUUID: uuid.jsString(), valveEUIs: []string{eui}, expectationID: row.Get("expectation_id").MustString(), reason: "conditional_policy_paused", wholeQueue: true}, c.at)
		euis = append(euis, eui)
	}
	b.notifyPolicy(post, access, euis)
	return ack, nil
}

func (b *backend) applyPauseCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter) error {
	return b.applyPolicyCommand(ctx, cmd, a, pauseCommandType)
}

func (b *backend) applyRetryCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter) error {
	return b.applyPolicyCommand(ctx, cmd, a, retryCommandType)
}

func (b *backend) applyPolicyCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter, kind string) (err error) {
	defer jsvalue.CatchConversion(&err)
	c, reason, err := mapPolicyCommand(kind, cmd, a)
	if err != nil {
		return err
	}
	var ack jsvalue.Value
	result := "REJECTED_PERMANENT"
	if reason == "" {
		for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
			switch kind {
			case upsertCommandType:
				ack, err = c.upsert(ctx, b, a)
			case retryCommandType:
				ack, err = c.retry(ctx, b, a)
			default:
				ack, err = c.pause(ctx, b, a)
			}
			var drift *membershipDrift
			if errors.As(err, &drift) {
				continue
			}
			var refusal *scheduleError
			if !errors.As(err, &refusal) || refusal.code != "membership_drift" {
				break
			}
		}
		if errors.Is(err, errAckProtected) || errors.Is(err, errScheduleOwner) || errors.Is(err, errCommandPeerChanged) {
			return err
		}
		if err != nil {
			result, reason = "FAILED_RETRYABLE", "conditional_policy_command_failed"
			var refusal *scheduleError
			var problem *policyProblem
			if errors.As(err, &problem) {
				refusal = problem.scheduleError
			} else {
				errors.As(err, &refusal)
			}
			if refusal != nil {
				if refusal.status >= 400 && refusal.status < 500 && refusal.code != "membership_drift" {
					result = "REJECTED_PERMANENT"
				}
				// persistAck passes error.message as the ACK error, and the
				// ledger projects that text as reason and detail
				// (osi-command-ledger queueCommandAckInTransaction). An enabled
				// conditional schedule without a qualification provider is
				// refused this way, FAILED_RETRYABLE.
				if refusal.message != "" {
					reason = refusal.message
				}
			}
		}
	}
	if reason != "" {
		ack, err = b.lifecycleAckTx(ctx, nil, c.ack, c.at, c.boundEffect, result, reason, nil)
		if err != nil {
			return err
		}
	}
	p := jsvalue.Property
	a.record(jsvalue.Obj(p("topic", jsvalue.Str("devices/"+c.gateway+"/command_ack")), p("payload", ack), p("qos", jsvalue.Num(1))))
	return nil
}

func (b *backend) applyUpsertCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter) error {
	return b.applyPolicyCommand(ctx, cmd, a, upsertCommandType)
}

func (c policyCommand) upsert(ctx context.Context, b *backend, a scheduleCommandAdapter) (jsvalue.Value, error) {
	id, uuid, err := policyZone(ctx, b.db, c.zone)
	if err != nil {
		return jsvalue.Value{}, err
	}
	list := c.fields.Get("schedule_edits")
	if list.Kind == jsvalue.Undefined {
		list = c.fields.Get("schedules")
	}
	access := policyAccess{id: id, uuid: uuid, scoped: true, actor: zoneActor{uuid: storedOf(c.actor)}}
	e := policyEdit{access: access, fields: c.fields, edits: list.List, now: c.at, clears: map[string][]planPush{}}
	held, err := e.keys(ctx, b.db)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if a.afterDiscovery != nil {
		a.afterDiscovery()
	}
	ack, err := b.lifecycleAckTx(ctx, held, c.ack, c.at, c.boundEffect, "APPLIED", "", func(tx *farmConn) error {
		if err := access.authorize(ctx, tx, true); err != nil {
			return err
		}
		if err := validateEditList(list); err != nil {
			return err
		}
		if len(held) == 0 {
			return scheduleRefusal(422, "no_targets", "at least one valve target is required")
		}
		// Both clock checks use the ledger connection. save rechecks the link,
		// permissions and writer set before persisting the edit.
		if _, _, _, err := e.inputs(ctx, tx, false); err != nil {
			return err
		}
		return e.save(ctx, b, tx, held)
	})
	// Replay skips the mutation. A failed ACK can leave an in-memory result
	// even though SQLite rolled back every change.
	if err == nil && e.result.Kind == jsvalue.Object {
		post := context.WithoutCancel(ctx)
		b.writes.RLock()
		keys := b.postCommitEdit(post, &e)
		b.notifyPolicy(post, access, keys)
		b.writes.RUnlock()
	}
	return ack, err
}
