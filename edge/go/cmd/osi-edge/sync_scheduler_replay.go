package main

import (
	"context"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Only the zone is compared with the payload. The schedule ID stays text.
var schedulerEffectPattern = regexp.MustCompile(`^irrigation:scheduler:(0|[1-9][0-9]*):(?:0|[1-9][0-9]*):([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z)$`)

func schedulerEffectKey(env, recognized jsvalue.Value) string {
	payload := env.Get("payload")
	if recognized.Kind != jsvalue.Boolean || !recognized.Bool || payload.Kind != jsvalue.Object {
		return ""
	}
	get := payload.Get
	key := dispatchText(commandFirst(get("effect_key"), get("effectKey"), env.Get("effectKey")))
	match := schedulerEffectPattern.FindStringSubmatch(key)
	if match == nil {
		return ""
	}
	zone := get("zone_id")
	if zone.Kind == jsvalue.Null || zone.Kind == jsvalue.Undefined {
		zone = get("zoneId")
	}
	id := jsvalue.Num(zone.MustNumber())
	if !deliveryInteger(id) || id.MustString() != match[1] {
		return ""
	}
	instant, ok := jsdate.Parse(match[2], time.UTC)
	if !ok || jsdate.ISOString(instant) != match[2] {
		return ""
	}
	return key
}

// Ordinary commands only, after an exact ID miss in this transaction.
// Protected, Journal and zone commands need their own validation first.
func replaySchedulerEffectTx(ctx context.Context, tx *farmConn, env, recognized jsvalue.Value, now time.Time) (ack jsvalue.Value, err error) {
	ack = jsvalue.Nil()
	defer jsvalue.CatchConversion(&err)
	kind := upperTrim(env.Get("commandType").MustString())
	return replayTypedEffectTx(ctx, tx, env, kind, schedulerEffectKey(env, recognized), now)
}
