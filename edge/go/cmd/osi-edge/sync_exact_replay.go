package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var errReplayInProgress = errors.New("command requires transport recovery")

// replayExactDeliveryTx handles ordinary terminal IDs before expiry or effect
// lookup. Only (null, nil) is a miss. Hold protected and unresolved deliveries.
// Route protected first deliveries to their dedicated handlers before this check.
// The caller may expose the returned ACK only after committing this transaction.
func replayExactDeliveryTx(ctx context.Context, tx *farmConn, env jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	id := env.Get("commandId")
	if !deliveryInteger(id) || id.Num == 0 {
		return jsvalue.Nil(), errors.New("invalid delivery")
	}
	kind := env.Get("commandType")
	if kind.Kind != jsvalue.String {
		return jsvalue.Nil(), errors.New("invalid command type")
	}
	normalized := upperTrim(kind.MustString())
	if normalized == "" {
		return jsvalue.Nil(), errors.New("invalid command type")
	}
	if ackProtectedType(normalized) {
		return jsvalue.Nil(), errAckProtected
	}
	q := queueDecision{id: id, stored: id.MustString()}
	ack, result, err := q.prior(ctx, tx)
	if err != nil {
		return jsvalue.Nil(), err
	}
	if result == "IN_PROGRESS" {
		return jsvalue.Nil(), errReplayInProgress
	}
	if ack.Kind == jsvalue.Undefined {
		return jsvalue.Nil(), nil
	}
	delivery := localDelivery{id: int64(id.Num), stamp: jsdate.ISOString(now)}
	if err := delivery.queue(ctx, tx, ack); err != nil {
		return jsvalue.Nil(), err
	}
	return ack, nil
}
