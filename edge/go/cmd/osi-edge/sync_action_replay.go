package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// actionEffectKey checks only the physical action family. Recognition comes
// from the admission message, never from the command payload.
func actionEffectKey(env jsvalue.Value, kind string, recognized jsvalue.Value) string {
	payload := env.Get("payload")
	if recognized.Kind != jsvalue.Boolean || !recognized.Bool || payload.Kind != jsvalue.Object {
		return ""
	}
	get := payload.Get
	key := dispatchText(commandFirst(get("effect_key"), get("effectKey"), env.Get("effectKey")))
	parts := strings.SplitN(key, ":", 4)
	if len(parts) != 4 || parts[0] != "action" || !valveDispatchEUI.MatchString(parts[1]) || !membershipZoneUUID.MatchString(parts[3]) {
		return ""
	}
	var expected string
	switch parts[2] {
	case "timed_action":
		expected = "SET_STREGA_TIMED_ACTION"
	case "partial_opening":
		expected = "SET_STREGA_PARTIAL_OPENING"
	case "flushing":
		expected = "SET_STREGA_FLUSHING"
	default:
		return ""
	}
	device := upperTrim(commandFirst(get("device_eui"), get("deviceEui"), get("devEui")).OrEmpty().MustString())
	if kind != expected || device != parts[1] {
		return ""
	}
	return key
}

// Called after an exact ID miss in the same transaction. A held owner must
// stop processing before the caller persists any candidate expiry.
func replayActionEffectTx(ctx context.Context, tx *farmConn, env, recognized jsvalue.Value, now time.Time) (ack jsvalue.Value, err error) {
	ack = jsvalue.Nil()
	defer jsvalue.CatchConversion(&err)
	kind := upperTrim(env.Get("commandType").MustString())
	key := actionEffectKey(env, kind, recognized)
	return replayTypedEffectTx(ctx, tx, env, kind, key, now)
}

// Only for ordinary typed effects after exact-ID admission and family validation.
// A missing binding is a miss. A protected or unresolved owner stops expiry.
func replayTypedEffectTx(ctx context.Context, tx *farmConn, env jsvalue.Value, kind, key string, now time.Time) (jsvalue.Value, error) {
	if key == "" {
		return jsvalue.Nil(), nil
	}
	var detail, at, result sql.NullString
	var protected int
	err := tx.QueryRowContext(ctx, `SELECT result_detail,applied_at,result,binding_hash IS NOT NULL OR intent_hash IS NOT NULL
 FROM applied_commands WHERE effect_key=? AND command_type=? ORDER BY applied_at,command_id LIMIT 1`, key, kind).Scan(&detail, &at, &result, &protected)
	if errors.Is(err, sql.ErrNoRows) {
		return jsvalue.Nil(), nil
	}
	if err != nil {
		return jsvalue.Nil(), err
	}
	if protected != 0 {
		return jsvalue.Nil(), errAckProtected
	}
	if result.String == "IN_PROGRESS" {
		return jsvalue.Nil(), errReplayInProgress
	}
	id := env.Get("commandId")
	out := ledgerReplayFacts(id, detail, sql.NullString{String: kind, Valid: true}, sql.NullString{String: key, Valid: true}, at, result, false)
	d := localDelivery{id: int64(id.Num), stamp: jsdate.ISOString(now)}
	if err = d.queue(ctx, tx, out); err != nil {
		return jsvalue.Nil(), err
	}
	return out, nil
}
