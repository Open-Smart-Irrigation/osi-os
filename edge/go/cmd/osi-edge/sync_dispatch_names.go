package main

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var renameUTC = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`)

func (c localDelivery) rename(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	p := c.payload
	target, requested, version := jsvalue.Nil(), jsvalue.Nil(), jsvalue.Nil()
	terminal := func(reason string) (jsvalue.Value, error) {
		status, result, why := "ACKED", "APPLIED", jsvalue.Nil()
		if reason != "" {
			status, result, why = "NACKED", "REJECTED_PERMANENT", jsvalue.Str(reason)
		}
		return jsvalue.Obj(jsvalue.Property("commandId", jsvalue.Num(float64(c.id))), jsvalue.Property("commandType", jsvalue.Str(c.kind)), jsvalue.Property("effectKey", jsvalue.Nil()),
			jsvalue.Property("gatewayDeviceEui", jsvalue.Str(c.gateway)), jsvalue.Property("status", jsvalue.Str(status)), jsvalue.Property("result", jsvalue.Str(result)), jsvalue.Property("reason", why),
			jsvalue.Property("duplicate", jsvalue.Bool(false)), jsvalue.Property("appliedSyncVersion", version), jsvalue.Property("appliedAt", jsvalue.Str(c.stamp)),
			jsvalue.Property("target", target), jsvalue.Property("requestedAt", requested)), nil
	}
	actor := jsvalue.Lower(dispatchText(p.Get("actor_user_uuid")))
	gateway := upperTrim(dispatchText(p.Get("gateway_device_eui")))
	at := dispatchText(p.Get("requested_at"))
	_, validDate := jsdate.Parse(at, time.UTC)
	nameValue := p.Get("values").Get("name")
	if p.Get("command_type").OrEmpty().MustString() != c.kind || !membershipZoneUUID.MatchString(jsvalue.Lower(dispatchText(p.Get("command_id")))) ||
		!(membershipZoneUUID.MatchString(actor) || dispatchHex.MatchString(p.Get("actor_user_uuid").OrEmpty().MustString())) ||
		!hex16.MatchString(gateway) || !renameUTC.MatchString(at) || !validDate || nameValue.Kind != jsvalue.String {
		return terminal("malformed_command")
	}
	name, bad := normalizeEntityName(nameValue)
	if bad != nil {
		return terminal(bad.code)
	}
	device := c.kind == "UPSERT_DEVICE_NAME"
	table, column, key := "irrigation_zones", "zone_uuid", jsvalue.Lower(dispatchText(p.Get("zone_uuid")))
	if device {
		table, column, key = "devices", "deveui", upperTrim(dispatchText(p.Get("device_eui")))
		if !hex16.MatchString(key) {
			return terminal("malformed_command")
		}
	} else if !dispatchUUID(key) {
		return terminal("malformed_command")
	}
	if gateway != c.gateway {
		return terminal("gateway_mismatch")
	}
	target, requested = jsvalue.Str(key), jsvalue.Str(at)
	var owner sql.NullInt64
	var bound, old sql.NullString
	var current int64
	err := tx.QueryRowContext(ctx, "SELECT user_id,gateway_device_eui,name,COALESCE(sync_version,0) FROM "+table+" WHERE "+column+"=? AND deleted_at IS NULL", key).Scan(&owner, &bound, &old, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return terminal("not_found")
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if eui := upperTrim(bound.String); eui != "" && eui != gateway {
		return terminal("gateway_mismatch")
	}
	var actorID int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE user_uuid=? AND COALESCE(disabled_at,'')=''", actor).Scan(&actorID)
	if errors.Is(err, sql.ErrNoRows) {
		return terminal("actor_missing_or_disabled")
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if scopedAccess() {
		var user scopeUser
		var problem *scopeProblem
		if device {
			user, problem = assertFreshDeviceAccess(ctx, tx, storedOf(actor), key)
		} else {
			user, problem = assertFreshZoneAccess(ctx, tx, storedOf(actor), storedOf(key))
		}
		if problem != nil && problem.status >= 500 {
			return jsvalue.Value{}, errors.New("rename scope lookup failed")
		}
		if problem != nil || !scopeCanMutate(user.role) {
			return terminal("forbidden")
		}
	} else if !owner.Valid || owner.Int64 != actorID {
		return terminal("forbidden")
	}
	var later int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM applied_commands WHERE command_type=? AND result='APPLIED'
 AND json_extract(result_detail,'$.target')=? AND json_extract(result_detail,'$.requestedAt')>?)`, c.kind, key, at).Scan(&later)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if later != 0 {
		return terminal("superseded")
	}
	if old.String != name {
		_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET name=?,updated_at=?,sync_version=COALESCE(sync_version,0)+1 WHERE "+column+"=?", name, c.stamp, key)
		if err != nil {
			return jsvalue.Value{}, err
		}
		current++
	}
	version = jsvalue.Num(float64(current))
	return terminal("")
}
