package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"osi-edge/internal/jsvalue"
)

// Validate and normalize before either replay lookup. A failed preflight
// cannot replace a terminal result, even when its numeric ID is reused.
func (c *localDelivery) dispatchWatermark(ctx context.Context, tx *farmConn) (bool, error) {
	if reason := c.wmIdentity(); reason != "" {
		return c.wmReject(ctx, tx, reason)
	}
	reason, err := c.wmNormalize(ctx, tx)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return c.wmReject(ctx, tx, reason)
	}
	if !c.wmBind() {
		return c.wmReject(ctx, tx, "binding_conflict")
	}
	w := c.wm
	const lookup = `SELECT command_id,result,result_detail,applied_at,effect_key,
 COALESCE(command_type=? AND binding_hash=? AND intent_hash=? AND resource_type=? AND resource_id=?
 AND gateway_device_eui=? AND actor_user_uuid=? AND base_sync_version=? AND operation=?,0) AS matches_binding
 FROM applied_commands WHERE `
	var id, result, at string
	var detail, effect sql.NullString
	var match bool
	read := func(where string, args ...any) error {
		bind := []any{c.kind, w.bindingHash, w.intentHash, w.resource, w.device, c.gateway, w.actor, c.base, w.op}
		return tx.QueryRowContext(ctx, lookup+where, append(bind, args...)...).Scan(&id, &result, &detail, &at, &effect, &match)
	}
	err = read("command_id=?", fmt.Sprint(c.id))
	if err == nil {
		if !match || result == "IN_PROGRESS" {
			return false, nil
		}
		ack, _, e := c.replayAck(id, c.kind, result, at, detail, effect)
		if e != nil {
			return false, e
		}
		return true, c.queue(ctx, tx, ack)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	// A prior refusal did not consume this base. Among applied effects the
	// first matching binding wins, even if other candidates are present.
	err = read("effect_key=? AND command_type=? AND result='APPLIED' ORDER BY matches_binding DESC, applied_at,command_id LIMIT 1", c.effect, c.kind)
	if err == nil {
		if !match {
			return c.wmReject(ctx, tx, "binding_conflict")
		}
		ack, _, e := c.replayAck(id, c.kind, result, at, detail, effect)
		if e != nil {
			return false, e
		}
		return c.wmRecord(ctx, tx, ack)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	reason, err = c.wmApply(ctx, tx)
	if err != nil {
		return false, err
	}
	return c.wmRecord(ctx, tx, c.wmAck(reason, true))
}

func (c localDelivery) wmAck(reason string, bound bool) jsvalue.Value {
	status, result := "ACKED", "APPLIED"
	version, why := jsvalue.Num(float64(c.base+1)), jsvalue.Nil()
	if reason != "" {
		version, why = jsvalue.Nil(), jsvalue.Str(reason)
		status, result = "NACKED", "REJECTED_PERMANENT"
		switch reason {
		case "binding_mismatch", "binding_conflict", "stale_sync_version", "deployment_in_progress":
			status, result = "CONFLICT", "CONFLICT"
		}
	}
	a := jsvalue.Obj(jsvalue.Property("commandId", jsvalue.Num(float64(c.id))))
	if bound {
		for _, k := range []string{"eventUuid", "aggregateType", "aggregateKey"} {
			a.Set(jsvalue.Property(k, jsvalue.Nil()))
		}
	}
	a.Set(jsvalue.Property("commandType", jsvalue.Str(c.kind)))
	a.Set(jsvalue.Property("status", jsvalue.Str(status)))
	a.Set(jsvalue.Property("result", jsvalue.Str(result)))
	if bound {
		a.Set(jsvalue.Property("appliedAt", jsvalue.Str(c.stamp)))
		a.Set(jsvalue.Property("requestedSyncVersion", version))
	} else {
		a.Set(jsvalue.Property("reason", why))
		a.Set(jsvalue.Property("detail", why))
	}
	a.Set(jsvalue.Property("appliedSyncVersion", version))
	a.Set(jsvalue.Property("duplicate", jsvalue.Bool(false)))
	if bound {
		a.Set(jsvalue.Property("reason", why))
		a.Set(jsvalue.Property("detail", why))
	}
	return a
}

func (c localDelivery) wmReject(ctx context.Context, tx *farmConn, reason string) (bool, error) {
	p := c.payload
	device := upperTrim(dispatchText(commandFirst(p.Get("device_eui"), p.Get("deviceEui"))))
	if device == "" {
		device = "UNKNOWN"
	}
	effect := dispatchText(commandFirst(c.wm.env.Get("effectKey"), p.Get("effect_key"), p.Get("effectKey")))
	a := c.wmAck(reason, false)
	r, err := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator)
 VALUES(?,NULLIF(?,''),?,?,?,?,?,'edge') ON CONFLICT(command_id) DO NOTHING`, fmt.Sprint(c.id), effect, device, c.kind, a.Get("result").MustString(), c.stamp, rainJSON(a))
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, c.queue(ctx, tx, a)
}

func (c localDelivery) wmRecord(ctx context.Context, tx *farmConn, a jsvalue.Value) (bool, error) {
	w := c.wm
	_, err := tx.ExecContext(ctx, `INSERT INTO applied_commands(command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,
 binding_hash,intent_hash,resource_type,resource_id,gateway_device_eui,actor_user_uuid,base_sync_version,operation)
 VALUES(?,?,?,?,?,?,?,'edge',?,?,?,?,?,?,?,?)`, fmt.Sprint(c.id), c.effect, w.device, c.kind, a.Get("result").MustString(), c.stamp, rainJSON(a),
		w.bindingHash, w.intentHash, w.resource, w.device, c.gateway, w.actor, c.base, w.op)
	if err != nil {
		return false, err
	}
	return true, c.queue(ctx, tx, a)
}
