package main

import (
	"context"
	"database/sql"
	"errors"

	"osi-edge/internal/jsvalue"
)

// A delivery ID requeues the saved ACK. A different delivery with the same
// effect still has to pass fresh authorization and compare revision content.
func (c localDelivery) saveRevision(ctx context.Context, tx *farmConn) (jsvalue.Value, bool, error) {
	refuse := func(reason string) (jsvalue.Value, bool, error) {
		return jsvalue.Value{}, false, revisionRefusal(reason)
	}
	p := c.payload
	rev, install, base := p.Get("revision_uuid"), p.Get("installation_uuid"), p.Get("base_revision_uuid")
	if p.Get("command_type").Kind != jsvalue.String || p.Get("command_type").MustString() != c.kind ||
		!networkWriteUUID.MatchString(p.Get("command_id").MustString()) || !networkWriteUUID.MatchString(rev.MustString()) || !networkWriteUUID.MatchString(install.MustString()) {
		return refuse("invalid revision command identity")
	}
	device, actor := p.Get("device_eui").MustString(), p.Get("actor_user_uuid").MustString()
	if !hex16.MatchString(device) || !(networkWriteUUID.MatchString(actor) || networkWriteHexUUID.MatchString(actor)) {
		return refuse("invalid device or actor identity")
	}
	prior := "initial"
	if base.Kind != jsvalue.Null {
		prior = base.MustString()
		if !networkWriteUUID.MatchString(prior) {
			return refuse("base_revision_uuid must be present")
		}
	}
	prefix := "device_installation_location"
	if c.revision == &networkRadioRevision {
		prefix = "device_radio_configuration"
	}
	if p.Get("effect_key").Kind != jsvalue.String || c.effect != prefix+":"+rev.MustString()+":"+prior {
		return refuse("revision effect binding mismatch")
	}
	if p.Get("values").Kind != jsvalue.Object {
		return refuse("revision values required")
	}

	var disabled storedValue
	err := tx.QueryRowContext(ctx, "SELECT disabled_at FROM users WHERE user_uuid=?", actor).Scan(&disabled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && disabled.truthy()) {
		return refuse("actor account disabled or missing")
	}
	if err != nil {
		return jsvalue.Value{}, false, err
	}
	access := networkWriteAccess{actor: storedOf(actor), installation: storedOf(install.MustString()), gateway: storedOf(c.gateway)}
	if scopedAccess() {
		user, problem := assertFreshDeviceAccess(ctx, tx, access.actor, device)
		if problem != nil {
			if problem.status == 403 || problem.status == 404 {
				return refuse(problem.message)
			}
			return jsvalue.Value{}, false, errors.New(problem.message)
		}
		if !scopeCanMutate(user.role) {
			return refuse("actor cannot change installation")
		}
	}
	// Project just the command fields. The HTTP writer also accepts camelCase
	// aliases, which must not override an explicit null base here.
	input := jsvalue.Obj(jsvalue.Property("revision_uuid", rev), jsvalue.Property("base_revision_uuid", base), jsvalue.Property("values", p.Get("values")))
	return networkWriteRevision(ctx, tx, *c.revision, device, access, input)
}

func (c localDelivery) applyRevision(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	revision, duplicate, err := c.saveRevision(ctx, tx)
	status, result := "ACKED", "APPLIED"
	reason, version := jsvalue.Nil(), jsvalue.Nil()
	if err != nil {
		var refusal revisionRefusal
		if !errors.As(err, &refusal) {
			return jsvalue.Value{}, err
		}
		reason = jsvalue.Str(refusal.Error())
		switch refusal {
		case "stale base revision", "revision UUID payload mismatch", "base revision does not exist":
			status, result = "CONFLICT", "CONFLICT"
		default:
			status, result = "NACKED", "REJECTED_PERMANENT"
		}
	} else {
		version = revision.Get("revisionNo")
	}
	p, s := jsvalue.Property, jsvalue.Str
	return jsvalue.Obj(p("commandId", jsvalue.Num(float64(c.id))), p("commandType", s(c.kind)),
		p("effectKey", commandFirst(c.payload.Get("effect_key"))), p("gatewayDeviceEui", s(c.gateway)),
		p("status", s(status)), p("result", s(result)), p("reason", reason), p("duplicate", jsvalue.Bool(duplicate)),
		p("appliedSyncVersion", version), p("appliedAt", s(c.stamp))), nil
}
