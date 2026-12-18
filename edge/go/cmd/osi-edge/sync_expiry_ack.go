package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// persistPreDispatchTerminalAck requires a validated delivery and a terminal
// valveCommandExpiry decision after ID and effect misses in this same transaction.
// ON CONFLICT alone would still let queue replace another owner's pending ACK.
func persistPreDispatchTerminalAck(ctx context.Context, tx *farmConn, env jsvalue.Value, kind, gateway string, now time.Time, decision jsvalue.Value) (ack jsvalue.Value, err error) {
	defer func() {
		if err != nil {
			ack = jsvalue.Nil()
		}
	}()
	defer jsvalue.CatchConversion(&err)
	id := env.Get("commandId")
	payload := env.Get("payload")
	if payload.Kind != jsvalue.Object {
		payload = jsvalue.Obj()
	}
	get := payload.Get
	effect := dispatchText(commandFirst(get("effect_key"), get("effectKey"), env.Get("effectKey")))
	device := upperTrim(commandFirst(get("device_eui"), get("deviceEui"), get("devEui")).OrEmpty().MustString())
	if device == "" {
		device = upperTrim(gateway)
	}
	if device == "" {
		device = "UNKNOWN"
	}
	delivery := localDelivery{id: int64(id.Num), stamp: jsdate.ISOString(now)}
	result, reason := decision.Get("result").MustString(), decision.Get("reason")
	p, str := jsvalue.Property, jsvalue.Str
	ack = jsvalue.Obj(
		p("commandId", id), p("eventUuid", nullish(env.Get("eventUuid"))),
		p("aggregateType", nullish(env.Get("aggregateType"))), p("aggregateKey", nullish(env.Get("aggregateKey"))),
		p("commandType", str(kind)), p("effectKey", storedOf(effect).orNull()),
		p("status", str(ledgerReplayStatus(result))), p("result", str(result)),
		p("appliedAt", str(delivery.stamp)), p("appliedSyncVersion", jsvalue.Nil()),
		p("duplicate", jsvalue.Bool(false)), p("reason", reason), p("detail", reason))
	inserted, err := tx.ExecContext(ctx, `INSERT INTO applied_commands
 (command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,expires_at)
 VALUES(?,?,?,?,?,?,?,'edge',?) ON CONFLICT(command_id) DO NOTHING`,
		fmt.Sprint(delivery.id), rainTextArg(effect), device, kind, result, delivery.stamp, rainJSON(ack), rainTextArg(dispatchText(decision.Get("expiresAt"))))
	if err != nil {
		return jsvalue.Nil(), err
	}
	n, err := inserted.RowsAffected()
	if err != nil {
		return jsvalue.Nil(), err
	}
	if n != 1 {
		return jsvalue.Nil(), errors.New("expected command ID miss")
	}
	if err = delivery.queue(ctx, tx, ack); err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}
