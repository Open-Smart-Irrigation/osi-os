package main

import (
	"context"
	"regexp"
	"time"

	"osi-edge/internal/jsvalue"
)

// The decimal suffix belongs to the key. It can exceed the safe integer range.
var configEffectPattern = regexp.MustCompile(`^config:([0-9A-F]{16}):[a-z0-9_.-]+:(0|[1-9][0-9]*)$`)

func configEffectKey(env, recognized jsvalue.Value) string {
	payload := env.Get("payload")
	if recognized.Kind != jsvalue.Boolean || !recognized.Bool || payload.Kind != jsvalue.Object {
		return ""
	}
	get := payload.Get
	key := dispatchText(commandFirst(get("effect_key"), get("effectKey"), env.Get("effectKey")))
	match := configEffectPattern.FindStringSubmatch(key)
	if match == nil {
		return ""
	}
	device := upperTrim(commandFirst(get("device_eui"), get("deviceEui"), get("devEui")).OrEmpty().MustString())
	if device != match[1] {
		return ""
	}
	return key
}

// Ordinary deliveries only, after an exact miss in the same transaction.
// Protected configuration, Journal and zone commands require separate validation.
func replayConfigEffectTx(ctx context.Context, tx *farmConn, env, recognized jsvalue.Value, now time.Time) (ack jsvalue.Value, err error) {
	ack = jsvalue.Nil()
	defer jsvalue.CatchConversion(&err)
	kind := upperTrim(env.Get("commandType").MustString())
	return replayTypedEffectTx(ctx, tx, env, kind, configEffectKey(env, recognized), now)
}
