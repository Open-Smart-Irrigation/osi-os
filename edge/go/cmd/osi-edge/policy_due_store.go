package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"osi-edge/internal/jsvalue"
)

func policyDueOne(ctx context.Context, tx *farmConn, sql string, args ...any) error {
	r, err := tx.ExecContext(ctx, sql, args...)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("policy occurrence write lost")
	}
	return nil
}

func policyDueAdvance(ctx context.Context, tx *farmConn, now, due time.Time) error {
	rows, err := queryZones(ctx, tx, "SELECT * FROM irrigation_runtime_state WHERE singleton_id=1")
	if err != nil {
		return err
	}
	var row jsvalue.Value
	if len(rows) > 0 {
		row = rows[0]
	}
	later := func(key string, t time.Time) any {
		v := row.Get(key)
		if v.Truthy() {
			prev, _ := policyTime(v)
			if !t.After(prev) {
				return v.MustString()
			}
		}
		if t.IsZero() {
			return nil
		}
		return valveISO(t)
	}
	var tick time.Time
	if due.IsZero() {
		tick = now
	}
	return policyDueOne(ctx, tx, `INSERT INTO irrigation_runtime_state(singleton_id,last_trusted_tick_at,last_decided_due_at,updated_at) VALUES(1,?,?,?)
 ON CONFLICT(singleton_id) DO UPDATE SET last_trusted_tick_at=excluded.last_trusted_tick_at,last_decided_due_at=excluded.last_decided_due_at,updated_at=excluded.updated_at`, later("last_trusted_tick_at", tick), later("last_decided_due_at", due), valveISO(now))
}

// Caller holds writes.RLock. Discovery releases SQLite before any writer wait.

func (b *backend) preparePolicyDue(ctx context.Context, c policyCandidate, now time.Time) (result string, err error) {
	unlock, err := b.valves.lockPolicy(ctx, c.writers)
	if err != nil {
		return "", err
	}
	defer unlock()
	defer jsvalue.CatchConversion(&err)
	now = c.recorder.instant(now)
	if now.Before(c.at) {
		return "deferred", nil
	}
	existing, err := c.occurrence(ctx, b.db)
	if err != nil {
		return "", err
	}
	if existing.Truthy() {
		switch existing.Get("state").MustString() {
		case "ATTEMPTED":
			if c.recorder == nil {
				return "deferred", nil
			}
			err = b.db.withImmediateTx(ctx, func(tx *farmConn) error { var e error; result, e = c.recoverAttempt(ctx, tx, now); return e })
			return result, err
		case "RESERVED":
			if c.recorder == nil {
				// 0.9 resumes the reservation: the per-candidate clock, then
				// the final clock before its send. The stock tick keeps the
				// owner for a later recorder and takes the first sample only.
				policyDueClockSample(b)
				return "deferred", nil
			}
		case "PENDING", "CLAIMED":
		default:
			return "replay", nil
		}
	}
	// prepareCandidate's clockStatus: sampled after the bounds are read and
	// before their check, so a malformed bound refuses without a sample.
	if err = policyClock(ctx, b.db, int64(c.row.Get("zone_id").Num), policyDueCondition(c.row), now, true, func() { policyDueClockSample(b) }); err != nil {
		return "", err
	}
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) (e error) {
		defer jsvalue.CatchConversion(&e)
		result, e = c.decide(ctx, tx, now)
		return e
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", c.schedule, err)
	}
	if result == "reserved" {
		return c.recordAttempt(ctx, b.db, now)
	}
	return result, nil
}

func (c policyCandidate) decide(ctx context.Context, tx *farmConn, now time.Time) (string, error) {
	o, err := c.occurrence(ctx, tx)
	if err != nil {
		return "", err
	}
	state := o.Get("state").MustString()
	if o.Truthy() {
		if state == "ATTEMPTED" || state == "RESERVED" && c.recorder == nil {
			return "deferred", nil
		}
		if !policyUnfinished(state) {
			return "replay", nil
		}
	}
	r := c.row
	id := r.Get("policy_uuid").MustString()
	rows, err := queryZones(ctx, tx, policyDueCurrent, id, c.schedule)
	if err != nil {
		return "", err
	}
	var current jsvalue.Value
	check := r
	if len(rows) > 0 {
		current = rows[0]
		check = current
	}
	cond := policyDueCondition(check)
	if err = policyClock(ctx, tx, int64(check.Get("zone_id").Num), cond, now, true); err != nil {
		return "", err
	}
	stamp := valveISO(now)
	pv, sv := r.Get("policy_version"), r.Get("sync_version")
	eui := valveWriterKey(r.Get("device_eui").MustString())
	if !o.Truthy() {
		err = policyDueOne(ctx, tx, `INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,device_eui,due_at,policy_revision,schedule_revision,policy_sync_version,schedule_sync_version,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.schedule, c.date, c.clock, id, r.Get("zone_uuid").MustString(), eui, valveISO(c.at), pv.Num, sv.Num, pv.Num, sv.Num, stamp, stamp)
		if err != nil {
			return "", err
		}
		state = "PENDING"
	}
	p := jsvalue.Property
	evidence := jsvalue.Obj(p("due_at", jsvalue.Str(valveISO(c.at))), p("timezone", check.Get("policy_timezone")), p("policy_uuid", jsvalue.Str(id)), p("schedule_uuid", jsvalue.Str(c.schedule)), p("policy_sync_version", pv), p("schedule_sync_version", sv), p("requested_duration_minutes", check.Get("duration_minutes")), p("selected_at", jsvalue.Str(stamp)))
	reason := ""
	decision := "SKIPPED"
	switch {
	case !current.Truthy() || current.Get("policy_enabled").Num != 1 || current.Get("policy_deleted").Truthy() ||
		current.Get("enabled").Num != 1 || current.Get("deleted_at").Truthy() || current.Get("kind").MustString() != "WEEKLY" ||
		current.Get("type_id").MustString() != "STREGA_VALVE" || current.Get("zone_uuid").MustString() != r.Get("zone_uuid").MustString() || current.Get("timezone").MustString() != current.Get("policy_timezone").MustString() || valveWriterKey(current.Get("device_eui").MustString()) != eui:
		reason = "scope_lost"
	case current.Get("policy_version").Num != pv.Num || current.Get("sync_version").Num != sv.Num || o.Truthy() && (!valveEffectValuesEqual(o.Get("policy_sync_version"), pv) || !valveEffectValuesEqual(o.Get("schedule_sync_version"), sv)):
		reason = "revision_conflict"
	}
	if state == "RESERVED" {
		if reason != "" {
			return "", errors.New(reason)
		}
		return c.resumeReservation(ctx, tx, now, o, cond, eui)
	}
	if reason != "" {
		for _, pair := range [][2]string{{"current_policy_sync_version", "policy_version"}, {"current_schedule_sync_version", "sync_version"}, {"current_zone_uuid", "zone_uuid"}, {"current_device_eui", "device_eui"}} {
			evidence.Set(p(pair[0], zoneFallback(current.Get(pair[1]), jsvalue.Nil())))
		}
	} else {
		// A matching CLAIMED row is a replay under store.claimOccurrenceTx.
		if state == "CLAIMED" {
			return "replay", nil
		}
		if err = policyDueOne(ctx, tx, "UPDATE irrigation_occurrences SET state='CLAIMED',claimed_at=?,updated_at=?"+policySlotWhere+" AND state='PENDING'", stamp, stamp, c.schedule, c.date, c.clock); err != nil {
			return "", err
		}
		evidence.Set(p("condition", cond))
		for _, k := range []string{"qualification", "observation", "evaluation", "readiness"} {
			evidence.Set(p(k, jsvalue.Nil()))
		}
		evidence.Set(p("source_policy", jsvalue.Str(id)))
		evidence.Set(p("qualification_context", jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("identity", jsvalue.Nil()))))
		decision, reason, err = c.stockDecision(ctx, tx, now, current, cond, eui, &evidence)
		if err != nil {
			return "", err
		}
	}
	if decision == "IRRIGATE" {
		return "reserved", nil
	}
	if !evidence.Get("reason").Truthy() {
		evidence.Set(p("reason", jsvalue.Str(reason)))
	}
	err = policyDueOne(ctx, tx, `UPDATE irrigation_occurrences SET state='SKIPPED',decision=?,decision_reason=?,decision_evidence_json=?,decision_at=?,updated_at=?`+policySlotWhere+" AND state IN ('PENDING','CLAIMED')", decision, reason, valveJSON(evidence), stamp, stamp, c.schedule, c.date, c.clock)
	if err != nil {
		return "", err
	}
	return "skipped", policyDueAdvance(ctx, tx, now, c.at)
}

func (c policyCandidate) stockDecision(ctx context.Context, tx *farmConn, now time.Time, current, condition jsvalue.Value, eui string, evidence *jsvalue.Value) (string, string, error) {
	if now.Sub(c.at) > 10*time.Minute {
		return "SKIPPED", "missed_start", nil
	}
	p := jsvalue.Property
	if reason, err := c.dueGate(ctx, tx, condition, eui, evidence); err != nil || reason != "" {
		return "SKIPPED", reason, err
	}
	obs, eval, err := policyDueEvaluate(ctx, tx, current, condition, c.at)
	if err != nil {
		return "", "", err
	}
	evidence.Set(p("observation", obs))
	evidence.Set(p("evaluation", eval))
	switch eval.Get("status").MustString() {
	case "MET":
		if c.recorder != nil {
			q := policyQualificationResult(c.recorder.qualify, jsvalue.Obj(p("device_eui", jsvalue.Str(eui)), p("policy", current), p("schedule", current), p("due_at", jsvalue.Str(valveISO(c.at))), p("evaluation", eval)))
			evidence.Set(p("qualification", q))
			if !q.Get("qualified").Bool {
				return "SKIPPED", q.Get("reason").MustString(), nil
			}
			return c.reserveQualified(ctx, tx, now, current, eui, q, evidence)
		}
		stock := stockPolicyQualification()
		evidence.Set(p("qualification", stock))
		return "SKIPPED", stock.Get("reason").MustString(), nil
	case "NOT_MET":
		switch eval.Get("reason").MustString() {
		case "maintain_recovery_hold", "maintain_rain_suppression":
			return "NOT_MET", "dendro_hold", nil
		}
		return "NOT_MET", "condition_not_met", nil
	}
	for _, s := range obs.Get("sources").List {
		switch s.Get("reason").MustString() {
		case "device_not_found", "device_not_assigned_to_zone", "channel_not_allowed", "channel_not_commissioned", "sensor_not_enabled":
			return "UNKNOWN", "scope_lost", nil
		}
	}
	return "UNKNOWN", "sensor_unavailable", nil
}

func (c policyCandidate) dueGate(ctx context.Context, tx *farmConn, condition jsvalue.Value, eui string, evidence *jsvalue.Value) (string, error) {
	valve, err := editorValve(ctx, tx, eui)
	if err != nil {
		return "", err
	}
	p := jsvalue.Property
	ready := valve.Get("readiness")
	evidence.Set(p("readiness", ready))
	if !ready.Get("ready").Bool {
		return "plan_update_pending", nil
	}
	settings, err := planSettings(ctx, tx, eui)
	if err != nil {
		return "", err
	}
	status := jsvalue.Upper(settings.Get("scheduler_status").MustString())
	if status == "SKIP_TODAY" && settings.Get("skip_today_date").MustString() == c.date {
		return "skip_today", nil
	}
	if status == "DEACTIVATED" {
		return "scheduler_paused", nil
	}
	if jsvalue.Upper(condition.Get("kind").MustString()) == "VWC" && !policyVWCGate(ctx, tx) {
		return "vwc_condition_disabled", nil
	}
	if incident := valve.Get("control").Get("incident"); incident.Truthy() && incident.Get("state").MustString() != "RECONCILED" {
		return "unexpected_watering", nil
	}
	return "", nil
}
