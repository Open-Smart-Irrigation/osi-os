package main

import (
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

func policyTime(v jsvalue.Value) (time.Time, bool) {
	if v.Kind != jsvalue.String {
		return time.Time{}, false
	}
	s := jsvalue.Trim(v.MustString())
	if !policyInstant(s) {
		return time.Time{}, false
	}
	if policySQLiteTime.MatchString(s) {
		t, err := time.Parse("2006-01-02 15:04:05", s[:10]+" "+s[11:19])
		return t, err == nil
	}
	return jsdate.Parse(s, time.UTC)
}

func policyNextCheck(policy jsvalue.Value, schedules []jsvalue.Value, now time.Time) jsvalue.Value {
	name := policy.Get("timezone").MustString()
	if !policy.Get("enabled").Bool || jstimezone.Canonical(name) == "" {
		return jsvalue.Nil()
	}
	loc := jstimezone.Location(name)
	now = now.Truncate(time.Millisecond)
	var best time.Time
scheduleLoop:
	for _, s := range schedules {
		if s.Get("kind").MustString() != "WEEKLY" || s.Get("enabled").MustNumber() != 1 || s.Get("deleted_at").Kind != jsvalue.Null ||
			!valveEffectValuesEqual(s.Get("condition_policy_uuid"), policy.Get("policy_uuid")) {
			continue
		}
		var effective time.Time
		for _, row := range []jsvalue.Value{policy, s} {
			v := row.Get("effective_from")
			if v.Kind == jsvalue.Null || v.Kind == jsvalue.Undefined || v.Kind == jsvalue.String && !v.Truthy() {
				continue
			}
			t, ok := policyTime(v)
			if !ok {
				continue scheduleLoop
			}
			if t.After(effective) {
				effective = t
			}
		}
		from := now
		if effective.After(from) {
			from = effective
		}
		end := from.Add(400 * 24 * time.Hour)
		policyWeek(s, loc, from, end, func(due time.Time) bool {
			if !due.After(effective) {
				return true
			}
			if best.IsZero() || due.Before(best) {
				best = due
			}
			return false
		})
	}
	if best.IsZero() {
		return jsvalue.Nil()
	}
	return jsvalue.Str(valveISO(best))
}

func policyWeek(s jsvalue.Value, loc *time.Location, from, end time.Time, visit func(time.Time) bool) {
	hm := s.Get("start_time").MustString()
	clock, err := time.Parse("15:04", hm)
	if len(hm) != 5 || err != nil {
		return
	}
	y, m, d := from.In(loc).Date()
	day := time.Date(y, m, d, clock.Hour(), clock.Minute(), 0, 0, time.UTC)
	y, m, d = end.In(loc).Date()
	last := time.Date(y, m, d, clock.Hour(), clock.Minute(), 0, 0, time.UTC)
	mask := int(s.Get("weekdays_mask").MustNumber())
	for ; !day.After(last); day = day.AddDate(0, 0, 1) {
		if mask&(1<<day.Weekday()) == 0 {
			continue
		}
		// LocalWall chooses the first fold. Reject gap normalization by
		// round-tripping the local fields, unlike the legacy daily scheduler.
		due := jsdate.LocalWall(day, loc)
		if due.In(loc).Format("2006-01-02 15:04:05") != day.Format("2006-01-02 15:04:05") || due.Before(from) || due.After(end) {
			continue
		}
		if !visit(due) {
			return
		}
	}
}
