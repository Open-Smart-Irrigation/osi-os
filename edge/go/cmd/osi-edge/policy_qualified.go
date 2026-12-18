package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// Only the explicitly invoked fixture worker supplies this pair. The editor
// provider alone cannot authorize an occurrence.
type policyDueRecorder struct {
	qualify func(jsvalue.Value) jsvalue.Value
	record  func(commandID string, snapshot jsvalue.Value) (string, error)
	now     func() time.Time
}

func (r *policyDueRecorder) instant(fallback time.Time) time.Time {
	if r != nil && r.now != nil {
		return r.now().UTC().Truncate(time.Millisecond)
	}
	return fallback
}

func (c policyCandidate) nextForValve(ctx context.Context, tx *farmConn, eui string) (time.Time, error) {
	rows, err := queryZones(ctx, tx, "SELECT * FROM valve_schedules WHERE UPPER(device_eui)=? AND kind='WEEKLY' AND enabled=1 AND deleted_at IS NULL", eui)
	var next time.Time
	for _, r := range rows {
		tz := r.Get("timezone").MustString()
		if jstimezone.Canonical(tz) == "" {
			return next, errors.New("invalid schedule timezone")
		}
		effective, _ := policyTime(r.Get("effective_from"))
		policyWeek(r, jstimezone.Location(tz), c.at, c.at.Add(8*24*time.Hour), func(at time.Time) bool {
			if !at.After(c.at) || !at.After(effective) {
				return true
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
			return false
		})
	}
	return next, err
}

func policyMinutes(r, ev jsvalue.Value) (int, int) {
	base := r.Get("duration_minutes")
	if !valveWhole(base, 1, 240) {
		return 0, 0
	}
	cond := ev.Get("condition")
	if jsvalue.Upper(cond.Get("kind").MustString()) != "DENDRO" {
		return int(base.Num), int(base.Num)
	}
	a := ev.Get("observation").Get("analysis")
	action := a.Get("action")
	if sources := ev.Get("evaluation").Get("sources").List; !action.Truthy() && len(sources) > 0 {
		action = sources[0].Get("analysis").Get("action")
	}
	factor := map[string]float64{"decrease_20": .8, "decrease_10": .9, "maintain": 1, "increase_10": 1.1, "increase_20": 1.2, "emergency_irrigate": 1.5}[action.MustString()]
	if factor == 0 {
		return 0, 0
	}
	if cond.Get("response_mode").MustString() == "fixed" {
		return int(base.Num), int(base.Num)
	}
	if cond.Get("response_mode").MustString() != "proportional" || base.Num > 160 {
		return 0, 0
	}
	return max(1, int(math.Round(base.Num*factor))), int(math.Ceil(1.5 * base.Num))
}

func (c policyCandidate) reserveQualified(ctx context.Context, tx *farmConn, now time.Time, r jsvalue.Value, eui string, qualification jsvalue.Value, ev *jsvalue.Value) (string, string, error) {
	p := jsvalue.Property
	identity := qualification.Get("identity").MustString()
	qualificationContext := jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("identity", jsvalue.Str(identity)))
	ev.Set(p("qualification_context", qualificationContext))
	minutes, maximum := policyMinutes(r, *ev)
	if minutes == 0 || minutes > 240 {
		ev.Set(p("reason", jsvalue.Str("invalid_duration")))
		return "UNKNOWN", "sensor_unavailable", nil
	}
	next, err := c.nextForValve(ctx, tx, eui)
	if err != nil {
		return "", "", err
	}
	gap := int(r.Get("min_interval_minutes").Num)
	interval, source := 10, "documented_default"
	settings, _ := valveStoredJSON(r.Get("delivery_settings_json").OrEmpty().MustString())
	if n := settings.Get(eui).Get("delivery_interval_minutes"); valveWhole(n, 1, 60) {
		interval, source = int(n.Num), "policy"
	}
	allowance := 11 + 2*interval
	if maximum > 240 || !valveWhole(r.Get("min_interval_minutes"), 0, 1440) || !valveWhole(qualification.Get("margin_seconds"), 0, 3600) {
		ev.Set(p("reason", jsvalue.Str("invalid_occurrence_bounds")))
		return "SKIPPED", "command_expired", nil
	}
	latest := c.at.Add(time.Duration(allowance) * time.Minute)
	if !next.IsZero() && next.Before(latest.Add(time.Duration(maximum+gap)*time.Minute)) {
		reason := "delivery_allowance"
		if next.Sub(c.at) < time.Duration(maximum+gap)*time.Minute {
			reason = "minimum_gap"
		}
		ev.Set(p("reason", jsvalue.Str(reason)))
		return "SKIPPED", "command_expired", nil
	}
	queueExpiry := latest.Add(-time.Duration(qualification.Get("margin_seconds").Num) * time.Second)
	if !queueExpiry.After(now) {
		return "SKIPPED", "command_expired", nil
	}
	reservationEnd := latest.Add(time.Duration(minutes) * time.Minute)
	loc := jstimezone.Location(r.Get("policy_timezone").MustString())
	localDays := policyBudgetDays(loc, now, reservationEnd)
	reason, err := policyBudget(ctx, tx, eui, loc, localDays, now, gap, minutes, r.Get("max_daily_minutes").Num)
	if err != nil || reason != "" {
		return "SKIPPED", reason, err
	}
	pending, err := planBlockingObservation(ctx, tx, eui)
	if err != nil || pending {
		return "SKIPPED", "recent_irrigation", err
	}
	if err = policyValveGuard(ctx, tx, eui, now, &policyHorizon{qualification, r, now}); err != nil {
		var problem *policyProblem
		if errors.As(err, &problem) && problem.code == "valve_busy" {
			if problem.details.Get("conflict").Get("transport_phase").Truthy() {
				return "SKIPPED", "plan_update_pending", nil
			}
			return "SKIPPED", "valve_busy", nil
		}
		return "", "", err
	}
	ev.Set(p("reason", jsvalue.Str("condition_met")))
	str := func(t time.Time) jsvalue.Value { return jsvalue.Str(valveISO(t)) }
	nowText, dueText := valveISO(now), valveISO(c.at)
	exclusion := reservationEnd.Add(time.Duration(gap) * time.Minute)
	days := historyStrings(localDays)
	nextValue := jsvalue.Nil()
	if !next.IsZero() {
		nextValue = str(next)
	}
	bounds := jsvalue.Obj(p("dueAt", jsvalue.Str(dueText)), p("next_dueAt", nextValue), p("next_due_at", nextValue),
		p("expiryAt", str(queueExpiry)), p("queue_expires_at", str(queueExpiry)), p("latest_physical_start_at", str(latest)),
		p("future_effect_end", str(reservationEnd)), p("delivery_allowance_minutes", jsvalue.Num(float64(allowance))),
		p("max_duration_minutes", jsvalue.Num(float64(maximum))), p("minimum_gap_minutes", jsvalue.Num(float64(gap))),
		p("reservation_start_at", jsvalue.Str(nowText)), p("reservation_end_at", str(reservationEnd)),
		p("local_days", days), p("exclusion_end_at", str(exclusion)))
	ev.Set(p("bounds", bounds))
	ev.Set(p("minimum_gap_minutes", jsvalue.Num(float64(gap))))
	ev.Set(p("exclusion_end_at", str(exclusion)))
	ev.Set(p("accounting", jsvalue.Obj(p("timezone", r.Get("policy_timezone")), p("local_days", days))))
	ev.Set(p("effect_bounds", jsvalue.Obj(p("anchor_at", str(c.at)), p("interval_minutes", jsvalue.Num(float64(interval))), p("interval_source", jsvalue.Str(source)), p("allowance_minutes", jsvalue.Num(float64(allowance))), p("latest_physical_start_at", str(latest)), p("queue_expires_at", str(queueExpiry)), p("future_effect_end", str(reservationEnd)), p("exclusion_end_at", str(exclusion)))))
	key := []any{c.schedule, c.date, c.clock}
	// Persist expiry before claiming the reservation.
	if err := policyDueOne(ctx, tx, `UPDATE irrigation_occurrences SET expires_at=?, updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='CLAIMED'`, append([]any{valveISO(queueExpiry), nowText}, key...)...); err != nil {
		return "", "", err
	}

	commandID := uuid.NewString()
	if err := policyDueOne(ctx, tx, `UPDATE irrigation_occurrences SET state='RESERVED', decision='IRRIGATE',
		decision_reason='condition_met', decision_evidence_json=?, decision_at=?, command_id=?, expires_at=?,
		requested_duration_minutes=?, effective_duration_minutes=?, reservation_start_at=?, reservation_end_at=?,
		reserved_minutes=?, updated_at=?
		WHERE schedule_uuid=? AND local_date=? AND local_time=? AND state='CLAIMED' AND command_id IS NULL`,
		append([]any{valveJSON(*ev), nowText, commandID, valveISO(queueExpiry), minutes, minutes, nowText,
			valveISO(reservationEnd), minutes, nowText}, key...)...); err != nil {
		return "", "", err
	}
	// dispatch.js reserveValveCommandTx expectation row
	expectationID := uuid.NewString()
	transport := jsvalue.Obj(p("explicit_expiry_at", str(queueExpiry)))
	if _, err := tx.ExecContext(ctx, `INSERT INTO valve_actuation_expectations(expectation_id,device_eui,zone_id,command_id,
		effect_key,commanded_at,commanded_duration_seconds,expected_close_at,flow_rate_lpm,flow_rate_source,
		estimated_gross_liters,volume_source,reconciliation_state,cancel_reason,created_at,trigger,transport_json)
		VALUES (?,?,?,?,NULL,?,?,?,NULL,NULL,NULL,'unknown','PENDING_OBSERVATION',NULL,?,'conditional',?)`,
		expectationID, eui, r.Get("zone_id").Num, commandID, nowText, minutes*60,
		valveISO(now.Add(time.Duration(minutes)*time.Minute)), nowText, valveJSON(transport)); err != nil {
		return "", "", err
	}
	// dispatch.js captureEffectSnapshotTx
	frame := []byte{0x41, byte(minutes)}
	snapshot := jsvalue.Obj(p("version", jsvalue.Num(1)), p("fPort", jsvalue.Num(2)),
		p("data", jsvalue.Str(base64.StdEncoding.EncodeToString(frame))),
		p("bytes_hex", jsvalue.Str(jsvalue.Upper(hex.EncodeToString(frame)))),
		p("confirmed", jsvalue.Bool(false)), p("encrypted", jsvalue.Bool(false)),
		p("provenance", jsvalue.Obj(p("source", jsvalue.Str("local_encoder")), p("encoder", jsvalue.Str("strega-v1")))),
		p("encoded_duration_seconds", jsvalue.Num(float64(minutes*60))), p("effect_class", jsvalue.Str("SELF_CLOSING_OPEN")),
		p("snapshot_version", jsvalue.Num(1)), p("anchor_at", jsvalue.Str(dueText)), p("device_eui", jsvalue.Str(eui)),
		p("interval_minutes", jsvalue.Num(float64(interval))), p("interval_source", jsvalue.Str(source)),
		p("allowance_minutes", jsvalue.Num(float64(allowance))), p("latest_physical_start_at", str(latest)),
		p("calculated_queue_expires_at", str(queueExpiry)), p("explicit_expiry_at", str(queueExpiry)),
		p("queue_expires_at", str(queueExpiry)), p("future_effect_end", str(reservationEnd)),
		p("exclusion_end_at", str(exclusion)), p("minimum_gap_minutes", jsvalue.Num(float64(gap))),
		p("qualification", qualification), p("qualification_context", qualificationContext),
		p("reservation_end_at", str(reservationEnd)), p("expires_at", str(queueExpiry)))
	transport.Set(p("effect_snapshot", snapshot))
	if err := policyDueOne(ctx, tx, "UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?",
		valveJSON(transport), expectationID); err != nil {
		return "", "", err
	}
	// Capture the same immutable snapshot on both owners.
	ev.Set(p("effect_snapshot", snapshot))
	if err := policyDueOne(ctx, tx, `UPDATE irrigation_occurrences SET decision_evidence_json=?, updated_at=?
		WHERE command_id=? AND state='RESERVED'`, valveJSON(*ev), nowText, commandID); err != nil {
		return "", "", err
	}
	return "IRRIGATE", "condition_met", nil
}
