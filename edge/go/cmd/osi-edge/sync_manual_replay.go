package main

import (
	"context"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// Manual keys bind the device. Both origins are part of the key, and the
// ledger query independently matches the normalized command type.
func manualEffectKey(env, recognized jsvalue.Value) string {
	payload := env.Get("payload")
	if recognized.Kind != jsvalue.Boolean || !recognized.Bool || payload.Kind != jsvalue.Object {
		return ""
	}
	get := payload.Get
	key := dispatchText(commandFirst(get("effect_key"), get("effectKey"), env.Get("effectKey")))
	parts := strings.SplitN(key, ":", 5)
	if len(parts) != 5 || parts[0] != "irrigation" || parts[1] != "manual" || !valveDispatchEUI.MatchString(parts[2]) ||
		(parts[3] != "cloud" && parts[3] != "edge") || !membershipZoneUUID.MatchString(parts[4]) {
		return ""
	}
	device := upperTrim(commandFirst(get("device_eui"), get("deviceEui"), get("devEui")).OrEmpty().MustString())
	if device != parts[2] {
		return ""
	}
	return key
}

// This helper accepts any command type. A dispatcher must route Journal types
// elsewhere first and rule out an exact delivery in this transaction.
func replayManualEffectTx(ctx context.Context, tx *farmConn, env, recognized jsvalue.Value, now time.Time) (ack jsvalue.Value, err error) {
	ack = jsvalue.Nil()
	defer jsvalue.CatchConversion(&err)
	kind := upperTrim(env.Get("commandType").MustString())
	return replayTypedEffectTx(ctx, tx, env, kind, manualEffectKey(env, recognized), now)
}
