package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"osi-edge/internal/jsvalue"
)

// Explicit disposable adapter. The poll splitters leave leasedToGateway on
// the flattened command. Only the nested envelope can authorize this path.
type stationCommandAdapter struct {
	scheduleCommandAdapter
	recordClear func(jsvalue.Value)
}

type stationCommand struct {
	stationUnclaim
	env      jsvalue.Value
	id, hash string
}

func stationEUI(v jsvalue.Value) string {
	if v.Kind == jsvalue.String {
		if eui, ok := normalizeValveDispatchEUI(v.MustString()); ok {
			return eui
		}
	}
	return ""
}

func stationString(v jsvalue.Value, want string) bool {
	return v.Kind == jsvalue.String && v.MustString() == want
}

// lifecycle.js s2120Sorted builds a sorted object before JSON.stringify,
// which still enumerates integer-index keys first. Preserve raw string values.
func stationSorted(v jsvalue.Value) jsvalue.Value {
	switch v.Kind {
	case jsvalue.Object:
		fields := make([]jsvalue.Field, 0, len(v.Fields))
		for _, f := range v.Fields {
			if slices.Equal(f.Key, jsvalue.Str("__proto__").Text) {
				continue
			}
			f.Value = stationSorted(f.Value)
			fields = append(fields, f)
		}
		slices.SortFunc(fields, func(a, b jsvalue.Field) int { return slices.Compare(a.Key, b.Key) })
		return jsvalue.Obj(fields...)
	case jsvalue.Array:
		list := make([]jsvalue.Value, len(v.List))
		for i, item := range v.List {
			list[i] = stationSorted(item)
		}
		return jsvalue.Arr(list...)
	}
	return nullish(v)
}

func stationBindingHash(env jsvalue.Value, gateway string) string {
	bound := jsvalue.Obj(jsvalue.Property("runtimeGatewayDeviceEui", jsvalue.Str(gateway)))
	for _, key := range []string{"commandId", "eventUuid", "commandType", "aggregateType", "aggregateKey", "appliedSyncVersion", "effectKey", "leasedToGateway", "payload"} {
		bound.Set(jsvalue.Property(key, env.Get(key)))
	}
	return historyDigest(rainJSON(stationSorted(bound)))
}

func (c stationCommand) legacyVersion() (float64, string) {
	raw := c.env.Get("payload")
	if raw.Kind != jsvalue.Object {
		return 0, "malformed_command"
	}
	v := raw.Get("syncVersion")
	if !deliveryInteger(v) || v.Num == 0 {
		return 0, "invalid_version"
	}
	kind, event, outer := raw.Get("commandType"), c.env.Get("eventUuid"), c.env.Get("appliedSyncVersion")
	count := 3
	if kind.Kind != jsvalue.Undefined {
		if !stationString(kind, unclaimCommandType) {
			return 0, "malformed_command"
		}
		count++
	}
	if len(raw.Fields) != count || stationEUI(raw.Get("deviceEui")) != c.eui || stationEUI(raw.Get("gatewayDeviceEui")) != c.gateway ||
		!stationString(c.env.Get("aggregateType"), "DEVICE") || stationEUI(c.env.Get("aggregateKey")) != c.eui ||
		event.Kind != jsvalue.String || !membershipZoneUUID.MatchString(event.MustString()) ||
		nullish(c.env.Get("effectKey")).Kind != jsvalue.Null || outer.Kind != jsvalue.Number || outer.Num != v.Num {
		return 0, "malformed_command"
	}
	return v.Num, ""
}

func (b *backend) applyStationCommand(ctx context.Context, cmd jsvalue.Value, a stationCommandAdapter) (err error) {
	defer jsvalue.CatchConversion(&err)
	env := cmd.Get("_pendingCommandEnvelope")
	id := env.Get("commandId")
	gateway, ok := normalizeValveDispatchEUI(a.gateway)
	if a.now == nil || a.record == nil || a.recordClear == nil || !stationString(env.Get("commandType"), unclaimCommandType) {
		return errors.New("expected disposable station unclaim")
	}
	if !deliveryInteger(id) || id.Num == 0 {
		return errors.New("invalid_command_id")
	}
	if !ok || stationEUI(env.Get("leasedToGateway")) != gateway {
		return errors.New("lease_gateway_unavailable_or_mismatch")
	}
	c := stationCommand{env: env, id: id.MustString()}
	c.gateway = gateway
	// Snapshot the expected owner once, including across writer rediscovery.
	err = c.identifyStation(ctx, b, env)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("unidentifiable_device")
	}
	if err != nil {
		return err
	}
	c.now = a.now()
	c.hash = stationBindingHash(env, gateway)
	for attempt := 0; attempt < valvePolicyAttempts; attempt++ {
		conn, err := b.db.Conn(ctx)
		if err != nil {
			return err
		}
		_, err = discoverMembership(ctx, conn, zoneMembership{eui: c.eui}, nil)
		conn.Close()
		var drift *membershipDrift
		var held map[string]struct{}
		if errors.As(err, &drift) {
			held = drift.required
		} else if err != nil {
			return err
		}
		if a.afterDiscovery != nil {
			a.afterDiscovery()
		}
		body, err := c.attempt(ctx, b, held, a.recordClear)
		if errors.As(err, &drift) {
			continue
		}
		if err != nil {
			return err
		}
		p, str := jsvalue.Property, jsvalue.Str
		a.record(jsvalue.Obj(p("topic", str("devices/"+gateway+"/command_ack")), p("payload", str(body)), p("qos", jsvalue.Num(1))))
		return nil
	}
	return errors.New("membership_drift")
}

func (c stationCommand) attempt(ctx context.Context, b *backend, held map[string]struct{}, clear func(jsvalue.Value)) (string, error) {
	b.writes.RLock()
	defer b.writes.RUnlock()
	unlock, err := b.valves.lockPolicy(ctx, held)
	if err != nil {
		return "", err
	}
	defer unlock()
	var body string
	var decision stationDecision
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (err error) {
		defer jsvalue.CatchConversion(&err)
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		check, err := c.linkTx(ctx, tx)
		if err != nil {
			return err
		}
		if check.hold != "" {
			return errors.New(check.hold)
		}
		body, err = c.priorTx(ctx, tx)
		if err != nil {
			return err
		}
		if body == "" {
			var invalid string
			c.target, invalid = c.legacyVersion()
			decision, err = c.decideTx(ctx, tx, held, invalid)
			if err != nil {
				return err
			}
			if decision.hold != "" {
				return errors.New(decision.hold)
			}
			body = c.ackBody(decision)
			if err = c.storeTx(ctx, tx, body, decision.result); err != nil {
				return err
			}
		}
		return c.queueTx(ctx, tx, body)
	})
	if err != nil {
		return "", err
	}
	for _, plan := range decision.mutation.Get("clears").List {
		clear(plan)
	}
	return body, nil
}

// The gate and the applier each take a fresh snapshot. A station named by
// either identity owns the command, even when the other identity disagrees.
func (u *stationUnclaim) identifyStation(ctx context.Context, b *backend, env jsvalue.Value) error {
	key, payload := stationEUI(env.Get("aggregateKey")), stationEUI(env.Get("payload").Get("deviceEui"))
	if key == "" && payload == "" {
		return sql.ErrNoRows
	}
	return b.db.QueryRowContext(ctx, `SELECT upper(deveui),user_id FROM devices WHERE deleted_at IS NULL
 AND upper(type_id)=? AND upper(deveui) IN (?,?) AND deveui<>'' ORDER BY upper(deveui)=? DESC LIMIT 1`, membershipWeatherStation, key, payload, payload).Scan(&u.eui, &u.expectedOwner)
}

// Explicit disposable equivalent of s2120-unclaim-gate. Only an already
// normalized poll item has a trusted outer lease. Never fall through to
// generic replay after handing a message to the station owner.
func (b *backend) gateStationCommand(ctx context.Context, input jsvalue.Value, record func(station bool, command jsvalue.Value)) (err error) {
	if record == nil {
		return errors.New("missing station gate recorder")
	}
	defer jsvalue.CatchConversion(&err)
	cmd := input
	if input.Kind == jsvalue.String {
		parsed, parseErr := jsvalue.Parse([]byte(input.MustString()))
		if parseErr != nil {
			record(false, input)
			return nil
		}
		cmd = parsed
	}
	env := cmd.Get("_pendingCommandEnvelope")
	if upperTrim(env.Get("commandType").OrEmpty().MustString()) != unclaimCommandType {
		record(false, input)
		return nil
	}
	var identity stationUnclaim
	err = identity.identifyStation(ctx, b, env)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// As in the flow, parsing a string for classification leaves its wire
	// representation intact. Both poll splitters supply objects.
	if input.Kind == jsvalue.Object {
		env = editCopy(env)
		env.Set(jsvalue.Property("leasedToGateway", nullish(cmd.Get("leasedToGateway"))))
		input = editCopy(cmd)
		input.Set(jsvalue.Property("_pendingCommandEnvelope", env))
	}
	record(err == nil, input)
	return nil
}
