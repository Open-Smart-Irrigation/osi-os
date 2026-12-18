package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"regexp"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

var missingExpectationTable = regexp.MustCompile(`(?i)no such table:\s*valve_actuation_expectations\b`)

// The writer deduplicates by command and device, but recovery only has the
// command ID. A rejection is conclusive only if every attempt proves it
// failed before acceptance. Keep the newest phase if all attempts were rejected.
func pendingTransportPhase(ctx context.Context, tx *farmConn, stored string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rowid,transport_json FROM valve_actuation_expectations
 WHERE command_id=? ORDER BY rowid DESC`, stored)
	if err != nil {
		if missingExpectationTable.MatchString(err.Error()) {
			return "UNKNOWN", nil
		}
		return "", err
	}
	defer rows.Close()
	var latest string
	allRejected := true
	for rows.Next() {
		var rowID int64
		var raw sql.NullString
		if err := rows.Scan(&rowID, &raw); err != nil {
			return "", err
		}
		if !raw.Valid {
			log.Printf("no valve transport record yet command=%s rowid=%d", stored, rowID)
			allRejected = false
			continue
		}
		transport, parseErr := jsvalue.Parse([]byte(raw.String))
		phase, phaseErr := transport.Get("phase").OrEmpty().CoerceString()
		if parseErr != nil || transport.Kind == jsvalue.Null || phaseErr != nil {
			log.Printf("unreadable valve transport record command=%s rowid=%d", stored, rowID)
			allRejected = false
			continue
		}
		accepted := transport.Get("accepted")
		marked := accepted.Kind == jsvalue.Boolean && accepted.Bool ||
			nullish(transport.Get("queue_id")).Kind != jsvalue.Null ||
			nullish(transport.Get("accepted_at")).Kind != jsvalue.Null
		rejection := ""
		if !marked {
			switch upperTrim(phase) {
			case "ENQUEUE_REJECTED":
				rejection = "enqueue_rejected"
			case "ENQUEUE_FAILED_BEFORE_ACCEPTANCE":
				rejection = "enqueue_failed_before_acceptance"
			}
		}
		if rejection == "" {
			allRejected = false
			continue
		}
		if latest == "" {
			latest = rejection
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if latest == "" || !allRejected {
		return "UNKNOWN", nil
	}
	return latest, nil
}

// Call only for an ordinary exact-ID errReplayInProgress in this transaction.
// A production caller must first establish the valve transport owner and type.
// Missing or ambiguous expectations give an uncertain ACK. A hold stops processing. The caller may expose an ACK only after commit.
func recoverPendingTransportTx(ctx context.Context, tx *farmConn, id jsvalue.Value, now time.Time) (ack jsvalue.Value, err error) {
	ack = jsvalue.Nil()
	defer jsvalue.CatchConversion(&err)
	if !deliveryInteger(id) || id.Num == 0 {
		return ack, errors.New("invalid delivery")
	}
	stored := id.MustString()
	var kind, at, result string
	var effect sql.NullString
	var protected int
	err = tx.QueryRowContext(ctx, `SELECT command_type,effect_key,applied_at,result,
 binding_hash IS NOT NULL OR intent_hash IS NOT NULL FROM applied_commands WHERE command_id=?`, stored).Scan(&kind, &effect, &at, &result, &protected)
	if errors.Is(err, sql.ErrNoRows) {
		return ack, errReplayInProgress
	}
	if err != nil {
		return ack, err
	}
	if protected != 0 || ackProtectedType(upperTrim(kind)) {
		return ack, errAckProtected
	}
	if result != "IN_PROGRESS" {
		return ack, errReplayInProgress
	}
	phase, err := pendingTransportPhase(ctx, tx, stored)
	if err != nil {
		return ack, err
	}
	result = "FAILED_RETRYABLE"
	if phase == "enqueue_rejected" || phase == "enqueue_failed_before_acceptance" {
		result = "REJECTED_PERMANENT"
	}
	stamp := jsdate.ISOString(now)
	if at == "" {
		at = stamp
	}
	p, str := jsvalue.Property, jsvalue.Str
	out := jsvalue.Obj(
		p("commandId", id), p("eventUuid", jsvalue.Nil()), p("aggregateType", jsvalue.Nil()), p("aggregateKey", jsvalue.Nil()),
		p("commandType", str(kind)), p("effectKey", nullableText(effect)), p("status", str(ledgerReplayStatus(result))),
		p("result", str(result)), p("appliedAt", str(at)), p("appliedSyncVersion", jsvalue.Nil()), p("duplicate", jsvalue.Bool(false)),
		p("reason", str("transport_pending")), p("detail", str("STREGA transport owner is unresolved")), p("transportPhase", str(phase)))
	update, err := tx.ExecContext(ctx, `UPDATE applied_commands SET result=?,result_detail=?,last_error='transport_pending' WHERE command_id=?`, result, rainJSON(out), stored)
	if err != nil {
		return ack, err
	}
	n, err := update.RowsAffected()
	if err != nil {
		return ack, err
	}
	if n != 1 {
		return ack, errReplayInProgress
	}
	d := localDelivery{id: int64(id.Num), stamp: stamp}
	if err = d.queue(ctx, tx, out); err != nil {
		return ack, err
	}
	return out, nil
}
