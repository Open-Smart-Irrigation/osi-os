package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

// Stock evaluation is explicit and recorder-only. It never inherits the editor's
// synthetic qualification or the eventtrace worker's transport.
type policyDueSummary struct {
	trusted                                                               bool
	reason                                                                string
	processed, decided, skipped, deferred, dispatched, unknown, recovered int
	failures                                                              []error
}
type policyDueKey struct{ schedule, date, clock string }
type policyCandidate struct {
	policyDueKey
	at       time.Time
	row      jsvalue.Value
	writers  map[string]struct{}
	recorder *policyDueRecorder
}

const policyDueJoin = `SELECT vs.*,p.policy_uuid,p.zone_uuid,p.timezone AS policy_timezone,
p.delivery_settings_json,p.min_interval_minutes,p.max_daily_minutes,d.current_state,d.updated_at AS device_updated_at,
p.condition_json,p.observation_window_minutes,p.effective_from AS policy_effective,
p.sync_version AS policy_version,iz.id AS zone_id,
 p.enabled AS policy_enabled,p.deleted_at AS policy_deleted,d.type_id
FROM irrigation_policies p JOIN irrigation_zones iz ON iz.zone_uuid=p.zone_uuid AND iz.deleted_at IS NULL
JOIN valve_schedules vs ON vs.condition_policy_uuid=p.policy_uuid
JOIN devices d ON UPPER(d.deveui)=UPPER(vs.device_eui) AND d.irrigation_zone_id=iz.id AND d.deleted_at IS NULL
`
const policyDueActive = policyDueJoin + `WHERE p.enabled=1 AND p.deleted_at IS NULL AND vs.kind='WEEKLY' AND vs.enabled=1 AND vs.deleted_at IS NULL AND d.type_id='STREGA_VALVE' `
const policyDueCurrent = policyDueJoin + " WHERE p.policy_uuid=? AND vs.schedule_uuid=?"
const policySlotWhere = " WHERE schedule_uuid=? AND local_date=? AND local_time=?"

func (k policyDueKey) occurrence(ctx context.Context, q scheduleQueryer) (jsvalue.Value, error) {
	rows, err := queryZones(ctx, q, "SELECT * FROM irrigation_occurrences"+policySlotWhere, k.schedule, k.date, k.clock)
	if err != nil || len(rows) == 0 {
		return jsvalue.Nil(), err
	}
	return rows[0], nil
}

func policyUnfinished(state string) bool {
	return state == "PENDING" || state == "CLAIMED" || state == "RESERVED" || state == "ATTEMPTED"
}

func policyDueCondition(row jsvalue.Value) jsvalue.Value {
	c, _ := jsvalue.Parse([]byte(row.Get("condition_json").MustString()))
	return c
}

func discoverPolicyDue(ctx context.Context, db *farmDB, now, lastTick, lastDue time.Time) ([]policyCandidate, error) {
	rows, err := queryZones(ctx, db, policyDueActive+" ORDER BY vs.device_eui,vs.schedule_uuid")
	if err != nil {
		return nil, err
	}
	lower := now.Add(-24 * time.Hour)
	if !lastTick.After(now) && lastTick.Add(-10*time.Minute).After(lower) {
		lower = lastTick.Add(-10 * time.Minute)
	}
	groups := map[string]map[string]struct{}{}
	slots := map[policyDueKey]policyCandidate{}

	for _, r := range rows {
		id := r.Get("schedule_uuid").MustString()
		if !hex16.MatchString(valveWriterKey(r.Get("device_eui").MustString())) {
			return nil, errors.New("invalid device EUI")
		}
		if !policyDueCondition(r).Truthy() {
			continue
		}
		policy := r.Get("policy_uuid").MustString()
		if groups[policy] == nil {
			groups[policy] = map[string]struct{}{}
		}
		groups[policy][valveWriterKey(r.Get("device_eui").MustString())] = struct{}{}
		tz := zoneFallback(r.Get("timezone"), r.Get("policy_timezone")).MustString()
		if jstimezone.Canonical(tz) == "" {
			return nil, errors.New("invalid policy schedule timezone")
		}
		loc := jstimezone.Location(tz)
		effective, ok := policyTime(r.Get("effective_from"))
		if !ok && r.Get("effective_from").Truthy() {
			continue
		}
		activation, _ := policyTime(r.Get("policy_effective"))
		policyWeek(r, loc, lower.Add(-time.Millisecond), now, func(at time.Time) bool {
			if at.After(effective) && at.After(activation) {
				k := policyDueKey{id, at.In(loc).Format("2006-01-02"), r.Get("start_time").MustString()}
				slots[k] = policyCandidate{k, at, r, groups[policy], nil}
			}
			return true
		})
	}
	for k, c := range slots {
		if c.at.Before(lastDue) {
			existing, err := k.occurrence(ctx, db)
			if err != nil {
				return nil, err
			}
			if existing.Truthy() && !policyUnfinished(existing.Get("state").MustString()) {
				delete(slots, k)
			}
		}
	}
	// Durable owners outlive the calendar window and even their source schedule.
	pending, err := queryZones(ctx, db, `SELECT * FROM irrigation_occurrences WHERE state IN ('PENDING','CLAIMED','RESERVED','ATTEMPTED')`)
	if err != nil {
		return nil, err
	}
	for _, o := range pending {
		at, ok := policyTime(o.Get("due_at"))
		if !ok || at.After(now) {
			continue
		}
		k := policyDueKey{o.Get("schedule_uuid").MustString(), o.Get("local_date").MustString(), o.Get("local_time").MustString()}
		if _, ok := slots[k]; ok {
			continue
		}
		eui := valveWriterKey(o.Get("device_eui").MustString())
		if !hex16.MatchString(eui) {
			return nil, errors.New("invalid owner device EUI")
		}
		current, err := queryZones(ctx, db, policyDueCurrent, o.Get("policy_uuid").MustString(), k.schedule)
		if err != nil {
			return nil, err
		}
		var r jsvalue.Value
		if len(current) > 0 {
			r = current[0]
		}
		if r.Get("policy_uuid").MustString() != o.Get("policy_uuid").MustString() || valveWriterKey(r.Get("device_eui").MustString()) != eui {
			ev, _ := jsvalue.Parse([]byte(o.Get("decision_evidence_json").MustString()))
			p := jsvalue.Property
			r = jsvalue.Obj(p("policy_uuid", o.Get("policy_uuid")), p("device_eui", o.Get("device_eui")), p("policy_timezone", zoneFallback(ev.Get("timezone"), jsvalue.Str("UTC"))), p("condition_json", jsvalue.Str(valveJSON(zoneFallback(ev.Get("condition"), jsvalue.Nil())))), p("duration_minutes", zoneFallback(ev.Get("requested_duration_minutes"), jsvalue.Num(1))))
		}
		if o.Get("zone_uuid").Truthy() {
			r.Set(jsvalue.Property("zone_uuid", o.Get("zone_uuid")))
		}
		for _, pair := range [][2]string{{"policy", "policy_version"}, {"schedule", "sync_version"}} {
			v := o.Get(pair[0] + "_sync_version")
			if v.Kind == jsvalue.Null {
				v = o.Get(pair[0] + "_revision")
			}
			r.Set(jsvalue.Property(pair[1], jsvalue.Num(v.MustNumber())))
		}
		slots[k] = policyCandidate{k, at, r, map[string]struct{}{eui: {}}, nil}
	}
	var out []policyCandidate
	for _, c := range slots {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b policyCandidate) int {
		if n := a.at.Compare(b.at); n != 0 {
			return n
		}
		return strings.Compare(a.schedule, b.schedule)
	})
	return out, nil
}

func (b *backend) runPolicyDue(ctx context.Context, now time.Time) (policyDueSummary, error) {
	return b.runRecordedPolicyDue(ctx, now, nil)
}

func (b *backend) runRecordedPolicyDue(ctx context.Context, now time.Time, rec *policyDueRecorder) (summary policyDueSummary, err error) {
	defer jsvalue.CatchConversion(&err)
	// The stock tick runs without a recorder: no qualification provider and
	// no radio, so a MET result is SKIPPED qualification_unavailable before
	// any reservation. A recorder stays a test fence that needs both hooks.
	if rec != nil && (b.recordValve == nil || rec.record == nil || rec.qualify == nil) {
		return summary, errors.New("policy evaluation requires a recorder")
	}
	b.writes.RLock()
	defer b.writes.RUnlock()
	return b.policyDueHeld(ctx, now, rec)
}

// policyDueHeld is runDue and the projection reconciliation under a read
// lock of the write gate the caller holds: the conditional-due-tick timer's.
func (b *backend) policyDueHeld(ctx context.Context, now time.Time, rec *policyDueRecorder) (summary policyDueSummary, err error) {
	defer jsvalue.CatchConversion(&err)
	now = now.UTC().Truncate(time.Millisecond)
	summary, err = b.evaluatePolicyDue(ctx, now, rec)
	if err == nil {
		b.publishPolicyKeys(ctx, nil)
	}
	return summary, err
}
func (b *backend) evaluatePolicyDue(ctx context.Context, now time.Time, rec *policyDueRecorder) (summary policyDueSummary, err error) {
	rows, err := queryZones(ctx, b.db, "SELECT * FROM irrigation_runtime_state WHERE singleton_id=1")
	if err != nil {
		return summary, err
	}
	// runDue's initial clockStatus: openClockStatus takes the
	// runtimeClockStatus diagnostic before its lower-bound check.
	policyDueClockSample(b)
	var tick, last time.Time
	if len(rows) > 0 {
		tick, _ = policyTime(rows[0].Get("last_trusted_tick_at"))
		v := rows[0].Get("last_decided_due_at")
		var ok bool
		last, ok = policyTime(v)
		if v.Truthy() && (!ok || last.After(now)) {
			summary.reason = "clock_untrusted_lower_bound"
			return summary, nil
		}
	}
	summary.trusted = true
	summary.reason = "trusted"
	candidates, err := discoverPolicyDue(ctx, b.db, now, tick, last)
	if err != nil {
		return summary, err
	}
	summary.processed = len(candidates)
	for _, c := range candidates {
		c.recorder = rec
		result, e := b.preparePolicyDue(ctx, c, now)
		if e != nil {
			summary.failures = append(summary.failures, e)
			continue
		}
		switch result {
		case "dispatched":
			summary.decided++
			summary.dispatched++
		case "dispatch_unknown":
			summary.decided++
			summary.unknown++
		case "recovered", "recovered_unknown":
			summary.decided++
			summary.recovered++
			if result == "recovered_unknown" {
				summary.unknown++
			}
		case "skipped":
			summary.decided++
			summary.skipped++
		case "deferred":
			summary.deferred++
		}
	}
	if len(summary.failures) == 0 && summary.deferred == 0 {
		err = b.db.withImmediateTx(ctx, func(tx *farmConn) error { return policyDueAdvance(ctx, tx, now, time.Time{}) })
	}
	return summary, err
}
