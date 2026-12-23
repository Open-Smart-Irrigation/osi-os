package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

const unclaimCommandType = "UNCLAIM_DEVICE"

var errUnclaimStation = errors.New("weather station requires separate unclaim handling")

type unclaimCommand struct {
	input, ack   jsvalue.Value
	gateway, eui string
	identities   [3]string
	at           time.Time
}

func mapUnclaimCommand(cmd jsvalue.Value, a scheduleCommandAdapter) (unclaimCommand, error) {
	var c unclaimCommand
	env := cmd.Get("_pendingCommandEnvelope")
	raw, id := env.Get("payload"), env.Get("commandId")
	gateway, ok := normalizeValveDispatchEUI(a.gateway)
	if !ok || a.now == nil || a.record == nil || raw.Kind != jsvalue.Object || !deliveryInteger(id) || id.Num == 0 ||
		env.Get("commandType").Kind != jsvalue.String || env.Get("commandType").MustString() != unclaimCommandType ||
		cmd.Get("commandType").Kind != jsvalue.String || cmd.Get("commandType").MustString() != unclaimCommandType {
		return c, errors.New("expected admitted device unclaim")
	}
	field, version, err := lifecycleFields(raw, cmd, env)
	if err != nil {
		return c, err
	}
	p, str := jsvalue.Property, jsvalue.Str
	device := commandFirst(field("deviceEui", "device_eui"), field("devEui", "dev_eui"))
	target := commandFirst(field("gatewayDeviceEui", "gateway_device_eui"), str(gateway))
	c.gateway, c.eui, c.at = gateway, upperTrim(dispatchText(device)), a.now()
	c.identities = [3]string{upperTrim(dispatchText(env.Get("aggregateKey"))), upperTrim(dispatchText(raw.Get("deviceEui"))), c.eui}
	c.input = jsvalue.Obj(p("deviceEui", device), p("gatewayDeviceEui", target), p("syncVersion", version))
	outer := func(key string, fallback jsvalue.Value) jsvalue.Value {
		if v := env.Get(key); nullish(v).Kind != jsvalue.Null {
			return v
		}
		return commandFirst(cmd.Get(key), fallback)
	}
	c.ack = jsvalue.Obj(p("commandId", id), p("commandType", str(unclaimCommandType)), p("deviceEui", commandFirst(device, str(gateway))),
		p("eventUuid", outer("eventUuid", jsvalue.Nil())), p("aggregateType", outer("aggregateType", jsvalue.Nil())),
		p("aggregateKey", outer("aggregateKey", commandFirst(device, field("zoneUuid", "zone_uuid")))),
		p("effectKey", commandFirst(env.Get("effectKey"), raw.Get("effect_key"), raw.Get("effectKey"))),
		p("requestedSyncVersion", version), p("appliedSyncVersion", version))
	return c, nil
}

// Check the envelope, payload and resolved alias before discovery and again
// under the write lock, including when queuing a refusal or replay.
func (c unclaimCommand) ordinary(ctx context.Context, tx *farmConn) error {
	var station bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices WHERE deleted_at IS NULL AND UPPER(type_id)=? AND UPPER(deveui) IN (?,?,?))`, membershipWeatherStation, c.identities[0], c.identities[1], c.identities[2]).Scan(&station)
	if err != nil {
		return err
	}
	if station {
		return errUnclaimStation
	}
	return nil
}

func (c unclaimCommand) writers(ctx context.Context, b *backend) (map[string]struct{}, error) {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err = c.ordinary(ctx, conn); err != nil {
		return nil, err
	}
	// Discovery returns the full required set on the first missing writer.
	_, err = discoverMembership(ctx, conn, zoneMembership{eui: c.eui}, nil)
	var drift *membershipDrift
	if errors.As(err, &drift) {
		return drift.required, nil
	}
	return nil, err
}

// Capture only facts known at commit. A valve's cancellation outcome and
// any subsequent ACK amendment belong to the post-commit stage.
func (c unclaimCommand) cleanup(mutation jsvalue.Value, refusal string) jsvalue.Value {
	p, str, nilv := jsvalue.Property, jsvalue.Str, jsvalue.Nil()
	outcome, reason := "not_applicable", nilv
	attempted, final := false, true
	count, mayHold := nilv, nilv
	switch {
	case refusal == "device_not_found":
		reason = str("not_found")
	case refusal != "":
		outcome, reason = "not_attempted", str(refusal)
	case jsvalue.Upper(mutation.Get("device").Get("type_id").MustString()) != valveType:
		reason, mayHold = str("not_a_valve"), jsvalue.Bool(false)
	default:
		// #877: a preserved pending removal is still clearing_scheduled,
		// and no cancel follows its commit.
		preserved := mutation.Get("preservedRemoval").Truthy()
		attempted, final = true, mutation.Get("replayed").Truthy() || preserved
		count = zoneFallback(mutation.Get("schedules_cleared"), jsvalue.Num(0))
		outcome = "no_plan_to_clear"
		if preserved {
			outcome, mayHold = "clearing_scheduled", jsvalue.Bool(true)
		}
		for _, clear := range mutation.Get("clears").List {
			if upperTrim(clear.Get("device_eui").MustString()) == c.eui {
				outcome, mayHold = "clearing_scheduled", jsvalue.Bool(true)
				break
			}
		}
	}
	return jsvalue.Obj(p("outcome", str(outcome)), p("reason", reason), p("attempted", jsvalue.Bool(attempted)),
		p("device_eui", storedOf(c.eui).orNull()), p("schedules_cleared", count), p("clearing_downlinks_sent", jsvalue.Num(0)),
		p("in_flight_cancel", nilv), p("in_flight_cancel_error", nilv), p("whole_queue_flushed", nilv), p("may_still_hold_plan", mayHold),
		p("plan_clear_confirmed", jsvalue.Bool(false)), p("final", jsvalue.Bool(final)))
}

// commit keeps the write gate and the valve writers after a successful
// commit; the caller calls release (holdLifecycleAckTx).
func (c unclaimCommand) commit(ctx context.Context, b *backend, held map[string]struct{}, failure error) (ack, mutation jsvalue.Value, release func(), err error) {
	raw := editCopy(c.ack)
	p := jsvalue.Property
	guard := func(tx *farmConn) error { return c.ordinary(ctx, tx) }
	result, reason := "APPLIED", ""
	var mutate func(*farmConn) error
	if failure == nil {
		mutate = func(tx *farmConn) error {
			if upperTrim(c.input.Get("gatewayDeviceEui").MustString()) != c.gateway {
				return scheduleRefusal(409, "gateway_mismatch", "command gateway does not match this gateway")
			}
			change := zoneMembership{eui: c.eui}
			if _, e := discoverMembership(ctx, tx, change, held); e != nil {
				return e
			}
			v, e := applyDeviceUnclaimTx(ctx, tx, c.input, c.at, held)
			if e != nil {
				return e
			}
			cleanup := c.cleanup(v, "")
			raw.Set(p("valveCleanup", cleanup))
			if outcome := cleanup.Get("outcome").MustString(); outcome != "not_applicable" {
				raw.Set(p("reason", jsvalue.Str("valve_cleanup_"+outcome)))
			}
			if !v.Get("replayed").Truthy() && !v.Get("preservedRemoval").Truthy() {
				mutation = v
			}
			return nil
		}
	} else {
		code := "detach_not_applied"
		result, reason = "FAILED_RETRYABLE", "lifecycle_retryable"
		var refusal *scheduleError
		var drift *membershipDrift
		if errors.As(failure, &refusal) && refusal.status >= 400 && refusal.status < 500 && refusal.code != "membership_drift" {
			result, reason, code = "REJECTED_PERMANENT", refusal.code, refusal.code
		} else {
			held = nil
			if errors.As(failure, &drift) {
				reason = "affected valve membership changed; retry lifecycle operation"
			}
		}
		raw.Set(p("valveCleanup", c.cleanup(jsvalue.Value{}, code)))
	}
	ack, release, err = b.holdLifecycleAckTx(ctx, held, &raw, c.at, "", result, reason, guard, mutate)
	return
}

func (b *backend) applyUnclaimCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter, recordMutation func(jsvalue.Value)) (err error) {
	if recordMutation == nil {
		return errors.New("missing unclaim recorder")
	}
	return b.runUnclaimCommand(ctx, cmd, a, func(_ map[string]struct{}, mutation, ack jsvalue.Value, release func()) jsvalue.Value {
		release()
		recordMutation(mutation)
		return ack
	})
}

// runUnclaimCommand commits the unclaim and hands finish the committed
// mutation with the write gate and the valve writers still held, as
// lifecycle.js applyLifecycleMutation keeps them through the in-flight
// cancel and the clears. 0.9's cloud route (routes.js:808-866) differs: it
// takes the writers again for the cancel and sends the clears outside them.
// Go holds them on both paths on purpose, a stronger cloud hold than 0.9's.
// finish calls release when its work is done; here at the latest, or on panic.
func (b *backend) runUnclaimCommand(ctx context.Context, cmd jsvalue.Value, a scheduleCommandAdapter, finish func(held map[string]struct{}, mutation, ack jsvalue.Value, release func()) jsvalue.Value) (err error) {
	defer jsvalue.CatchConversion(&err)
	c, err := mapUnclaimCommand(cmd, a)
	if err != nil {
		return err
	}
	release := func() {}
	defer func() { release() }()
	var ack, mutation jsvalue.Value
	var held map[string]struct{}
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		held, err = c.writers(ctx, b)
		if err != nil {
			break
		}
		if a.afterDiscovery != nil {
			a.afterDiscovery()
		}
		ack, mutation, release, err = c.commit(ctx, b, held, nil)
		var drift *membershipDrift
		if !errors.As(err, &drift) {
			break
		}
	}
	if errors.Is(err, errUnclaimStation) || errors.Is(err, errAckProtected) || errors.Is(err, errScheduleOwner) {
		return err
	}
	if err != nil {
		ack, mutation, release, err = c.commit(ctx, b, held, err)
		if err != nil {
			return err
		}
	}
	if mutation.Kind == jsvalue.Object {
		ack = finish(held, mutation, ack, release)
	}
	release()
	p := jsvalue.Property
	a.record(jsvalue.Obj(p("topic", jsvalue.Str("devices/"+c.gateway+"/command_ack")), p("payload", ack), p("qos", jsvalue.Num(1))))
	return nil
}
