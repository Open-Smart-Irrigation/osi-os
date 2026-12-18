package main

import (
	"context"
	"errors"
	"osi-edge/internal/jsvalue"
	"time"
)

// Only these explicit fixture outcomes establish non-acceptance.
var errPolicyPreflight = errors.New("recording failed before acceptance")
var errPolicyRejected = errors.New("recording rejected")

type policyAttempt struct {
	id, command string
	transport   jsvalue.Value
}

func readPolicyAttempt(ctx context.Context, db scheduleQueryer, o jsvalue.Value) (a policyAttempt, err error) {
	if !o.Get("command_id").Truthy() {
		return a, nil
	}
	a.command = o.Get("command_id").MustString()
	rows, err := queryZones(ctx, db, "SELECT expectation_id,transport_json FROM valve_actuation_expectations WHERE command_id=? AND UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC LIMIT 1", a.command, o.Get("device_eui").MustString())
	if err != nil || len(rows) == 0 {
		return a, err
	}
	a.id = rows[0].Get("expectation_id").MustString()
	a.transport, err = valveStoredJSON(rows[0].Get("transport_json").OrEmpty().MustString())
	return a, err
}
func (a *policyAttempt) phase(ctx context.Context, tx *farmConn, phase string, at string, now time.Time) error {
	a.transport.Set(jsvalue.Property("phase", jsvalue.Str(phase)))
	a.transport.Set(jsvalue.Property(at, jsvalue.Str(valveISO(now))))
	return policyDueOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=? AND command_id=?", valveJSON(a.transport), a.id, a.command)
}
func (a policyAttempt) sent(ctx context.Context, tx *farmConn, now time.Time) error {
	sent, ok := policyTime(a.transport.Get("accepted_at"))
	if !ok {
		sent = now
	}
	return policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='SENT',queue_id=?,sent_at=?,updated_at=? WHERE command_id=? AND state='ATTEMPTED'", a.transport.Get("queue_id").MustString(), valveISO(sent), valveISO(now), a.command)
}

// An attempted owner has crossed the irreversible boundary. Even without a
// receipt it can only reconcile, never invoke the recorder again.
func (c policyCandidate) recoverAttempt(ctx context.Context, tx *farmConn, now time.Time) (string, error) {
	o, err := c.occurrence(ctx, tx)
	if err != nil || o.Get("state").MustString() != "ATTEMPTED" {
		return "replay", err
	}
	a, err := readPolicyAttempt(ctx, tx, o)
	if err != nil {
		return "", err
	}
	switch a.transport.Get("phase").MustString() {
	case "INTENT", "ATTEMPTED":
		if err = a.phase(ctx, tx, "UNKNOWN", "recovered_at", now); err != nil {
			return "", err
		}
		return "recovered_unknown", policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='UNKNOWN',updated_at=? WHERE command_id=? AND state='ATTEMPTED'", valveISO(now), a.command)
	case "ACCEPTED":
		if a.transport.Get("queue_id").Truthy() {
			return "recovered", a.sent(ctx, tx, now)
		}
		return "recovered", nil
	}
	return "replay", nil
}

func (a policyAttempt) expire(ctx context.Context, tx *farmConn, now time.Time) error {
	return policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='EXPIRED',decision_reason='command_expired',updated_at=? WHERE command_id=? AND state='RESERVED'", valveISO(now), a.command)
}
func (c policyCandidate) resumeReservation(ctx context.Context, tx *farmConn, now time.Time, o, cond jsvalue.Value, eui string) (string, error) {
	a, err := readPolicyAttempt(ctx, tx, o)
	if err != nil {
		return "", err
	}
	if !a.transport.Get("effect_snapshot").Truthy() {
		return "dispatch_unknown", nil
	}
	if a.transport.Get("phase").Truthy() {
		return "dispatch_unknown", nil
	}
	ev := jsvalue.Obj()
	gate, err := c.dueGate(ctx, tx, cond, eui, &ev)
	if err != nil || gate == "" {
		return "reserved", err
	}
	if err = a.expire(ctx, tx, now); err != nil {
		return "", err
	}
	if err = a.phase(ctx, tx, "enqueue_failed_before_acceptance", "cancelled_before_send_at", now); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, "UPDATE valve_actuation_expectations SET reconciliation_state='CANCELLED',cancel_reason=? WHERE expectation_id=? AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')", gate, a.id)
	return "skipped", err
}

// Recheck the durable owner after qualification, then commit the attempt
// before calling the synthetic recorder. No SQLite transaction spans it.
func (c policyCandidate) recordAttempt(ctx context.Context, db *farmDB, writerNow time.Time) (string, error) {
	now := c.recorder.instant(writerNow)
	if now.Before(c.at) {
		return "deferred", nil
	}
	o, err := c.occurrence(ctx, db)
	if err != nil {
		return "", err
	}
	a, err := readPolicyAttempt(ctx, db, o)
	if err != nil {
		return "", err
	}
	s := a.transport.Get("effect_snapshot")
	eui := valveWriterKey(o.Get("device_eui").MustString())
	if s.Get("effect_class").MustString() != "SELF_CLOSING_OPEN" || !validReleasableValveEffect(s, "SELF_CLOSING_OPEN") || s.Get("device_eui").MustString() != eui || !valveEffectValuesEqual(o.Get("expires_at"), s.Get("queue_expires_at")) || !valveEffectValuesEqual(o.Get("reservation_end_at"), s.Get("future_effect_end")) {
		return "", errors.New("invalid reserved policy effect")
	}
	p := jsvalue.Property
	q := policyQualificationResult(c.recorder.qualify, jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("qualification_context", s.Get("qualification_context"))))
	expired := !now.Before(valveEffectInstant(s.Get("queue_expires_at")))
	if !expired && !policyStillQualified(s, q) {
		return "deferred", nil
	}
	err = db.withImmediateTx(ctx, func(tx *farmConn) error {
		current, err := c.occurrence(ctx, tx)
		if err != nil {
			return err
		}
		fresh, err := readPolicyAttempt(ctx, tx, current)
		if err != nil {
			return err
		}
		if current.Get("state").MustString() != "RESERVED" || fresh.id != a.id || fresh.command != a.command || fresh.transport.Get("phase").Truthy() || valveJSON(fresh.transport) != valveJSON(a.transport) {
			return errors.New("policy owner changed")
		}
		if expired {
			if err = a.expire(ctx, tx, now); err != nil {
				return err
			}
			return policyDueAdvance(ctx, tx, now, c.at)
		}
		if err = a.phase(ctx, tx, "INTENT", "intent_at", now); err != nil {
			return err
		}
		if err = policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='ATTEMPTED',attempted_at=?,updated_at=? WHERE command_id=? AND state='RESERVED' AND attempted_at IS NULL", valveISO(now), valveISO(now), a.command); err != nil {
			return err
		}
		a.transport.Set(p("enqueue_timeout_ms", jsvalue.Num(valveRPCDeadlineMS())))
		return a.phase(ctx, tx, "ATTEMPTED", "attempted_at", now)
	})
	if err != nil || expired {
		return "skipped", err
	}
	copySnapshot, _ := jsvalue.Parse([]byte(valveJSON(s)))
	id, recordErr := c.recorder.record(a.command, copySnapshot)
	accepted := recordErr == nil && jsvalue.Trim(id) != ""
	phase, field, result := "UNKNOWN", "unknown_at", "dispatch_unknown"
	if accepted {
		phase, field, result = "ACCEPTED", "accepted_at", "dispatched"
		a.transport.Set(p("queue_id", jsvalue.Str(id)))
	} else if errors.Is(recordErr, errPolicyRejected) || errors.Is(recordErr, errPolicyPreflight) {
		phase, field = "enqueue_rejected", "failed_at"
		if errors.Is(recordErr, errPolicyPreflight) {
			phase = "enqueue_failed_before_acceptance"
		}
		a.transport.Set(p("failure_code", jsvalue.Str(phase)))
	} else {
		a.transport.Set(p("error", jsvalue.Str("enqueue_unknown")))
	}
	// Retain a receipt across a failure marking SENT. The next pass can
	// finish the occurrence from ACCEPTED without a second recording.
	if err = db.withImmediateTx(ctx, func(tx *farmConn) error { return a.phase(ctx, tx, phase, field, now) }); err != nil {
		return "", err
	}
	return result, db.withImmediateTx(ctx, func(tx *farmConn) error {
		if field == "failed_at" {
			if err := policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='EXPIRED',decision_reason='command_expired',updated_at=? WHERE command_id=? AND state='ATTEMPTED' AND queue_id IS NULL AND sent_at IS NULL", valveISO(now), a.command); err != nil {
				return err
			}
		}
		if accepted {
			if err := a.sent(ctx, tx, now); err != nil {
				return err
			}
		}
		return policyDueAdvance(ctx, tx, now, c.at)
	})
}
