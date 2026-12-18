package main

import (
	"context"
	"errors"
	"fmt"

	"osi-edge/internal/jsvalue"
)

// Only these business refusals become terminal receipts. A failed SQLite
// statement must roll back the assignment set and remain eligible for retry.
type weatherMembershipRefusal string

func (e weatherMembershipRefusal) Error() string { return string(e) }

func (c *localDelivery) bindWeatherMembership() bool {
	p := c.payload
	if zoneShape(p, "payload", "command_id command_type effect_key device_eui gateway_device_eui base_sync_version target_sync_version weather_station_zones", "") != "" {
		return false
	}
	c.key = upperTrim(dispatchText(p.Get("device_eui")))
	base, target := p.Get("base_sync_version"), p.Get("target_sync_version")
	if !membershipZoneUUID.MatchString(jsvalue.Lower(p.Get("command_id").MustString())) ||
		p.Get("command_type").Kind != jsvalue.String || p.Get("command_type").MustString() != c.kind ||
		!hex16.MatchString(c.key) || upperTrim(dispatchText(p.Get("gateway_device_eui"))) != c.gateway ||
		!deliveryInteger(base) || !deliveryInteger(target) || target.Num != base.Num+1 {
		return false
	}
	c.base = int64(base.Num)
	c.effect = fmt.Sprintf("weather_station_zones:%s:%d", c.key, c.base)
	if p.Get("effect_key").Kind != jsvalue.String || p.Get("effect_key").MustString() != c.effect {
		return false
	}
	desired := p.Get("weather_station_zones")
	if zoneShape(desired, "weather_station_zones", "contract_version device_eui gateway_device_eui zone_uuids sync_version last_applied_at", "") != "" ||
		desired.Get("contract_version").Num != 1 || upperTrim(dispatchText(desired.Get("device_eui"))) != c.key ||
		upperTrim(dispatchText(desired.Get("gateway_device_eui"))) != c.gateway ||
		desired.Get("sync_version").Num != target.Num || desired.Get("last_applied_at").Kind != jsvalue.Null {
		return false
	}
	zones := desired.Get("zone_uuids")
	if zones.Kind != jsvalue.Array {
		return false
	}
	prior := ""
	for _, v := range zones.List {
		id := zoneID(v)
		if !membershipZoneUUID.MatchString(id) || id <= prior {
			return false
		}
		c.membership.zones = append(c.membership.zones, id)
		prior = id
	}
	return true
}

func (c localDelivery) applyWeatherMembership(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	version, err := replaceWeatherZones(ctx, tx, c.key, c.gateway, c.membership.zones, &c)
	status, result, reason := "ACKED", "APPLIED", ""
	if err != nil {
		var refusal weatherMembershipRefusal
		if !errors.As(err, &refusal) {
			return jsvalue.Value{}, err
		}
		reason = refusal.Error()
		status, result = "NACKED", "REJECTED_PERMANENT"
		if reason == "Assignment version changed" {
			status, result = "CONFLICT", "CONFLICT"
		}
		err = tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT sync_version FROM weather_station_zone_state WHERE deveui=?),0)", c.key).Scan(&version)
		if err != nil {
			return jsvalue.Value{}, err
		}
	}
	p, s := jsvalue.Property, jsvalue.Str
	ack := jsvalue.Obj(p("commandId", jsvalue.Num(float64(c.id))), p("commandType", s(c.kind)), p("effectKey", s(c.effect)),
		p("status", s(status)), p("result", s(result)), p("appliedSyncVersion", jsvalue.Num(version)), p("duplicate", jsvalue.Bool(false)),
		p("gatewayDeviceEui", s(c.gateway)), p("resourceUuid", s(c.key)), p("payloadHash", s(zoneDigest(zoneIntent(c.payload)))), p("appliedAt", s(c.stamp)))
	if reason != "" {
		ack.Set(p("reason", s(reason)))
	}
	return ack, nil
}
