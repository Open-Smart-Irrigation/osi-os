package main

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

type policySlot struct {
	id      string
	due     time.Time
	minutes int
}

func policyDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Validate the weekly template independently of activation. Padding catches
// spacing across week boundaries even when a DST gap skips a start.
func (s *policyScheduleSet) feasibility(policy jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	iso := func(t time.Time) jsvalue.Value { return jsvalue.Str(valveISO(t)) }
	from, end := now.Add(-8*24*time.Hour), now.Add(408*24*time.Hour)
	bounds := jsvalue.Obj(p("reference_at", iso(now)), p("from", iso(from)), p("to", iso(end)), p("horizon_days", jsvalue.Num(400)), p("padding_days", jsvalue.Num(8)))
	tz := policy.Get("timezone")
	loc := jstimezone.Location(tz.MustString())
	settings := policy.Get("delivery_settings")
	gap, budget := int(policy.Get("min_interval_minutes").Num), int(policy.Get("max_daily_minutes").Num)
	condition := policy.Get("condition")
	scale := condition.Get("kind").MustString() == "DENDRO" && condition.Get("response_mode").MustString() == "proportional"
	var reasons, resolved []jsvalue.Value
	var affected []string
	seen := map[string]bool{}
	add := func(code string, ids []string, extra ...jsvalue.Field) {
		unique := slices.Clone(ids)
		slices.Sort(unique)
		key := code + "|" + strings.Join(slices.Compact(unique), ",")
		if seen[key] {
			return
		}
		seen[key] = true
		for _, id := range ids {
			if !slices.Contains(affected, id) {
				affected = append(affected, id)
			}
		}
		reason := jsvalue.Obj(p("code", jsvalue.Str(code)), p("schedule_ids", historyStrings(ids)))
		for _, f := range extra {
			reason.Set(f)
		}
		reasons = append(reasons, reason)
	}
	type dayUse struct {
		minutes int
		ids     []string
	}
	type weekly struct{ ids, times []string }
	weeks := map[string]*[7]weekly{}
	slots := map[string][]policySlot{}
	for _, r := range s.active {
		id, eui := r.Get("schedule_uuid").MustString(), jsvalue.Upper(r.Get("device_eui").MustString())
		ids := []string{id}
		hm := r.Get("start_time").MustString()
		if _, e := time.Parse("15:04", hm); e != nil || len(hm) != 5 {
			add("invalid_start_time", ids)
			continue
		}
		if !valveWhole(r.Get("duration_minutes"), 1, 240) {
			add("invalid_duration", ids)
			continue
		}
		if !valveEffectValuesEqual(r.Get("timezone"), tz) {
			add("timezone_mismatch", ids)
			continue
		}
		if !valveWhole(r.Get("weekdays_mask"), 1, 127) {
			add("invalid_weekdays", ids)
			continue
		}
		minutes := int(r.Get("duration_minutes").Num)
		if scale {
			minutes = (3*minutes + 1) / 2
		}
		if minutes > 240 {
			add("maximum_duration", ids)
		}
		if weeks[eui] == nil {
			weeks[eui] = new([7]weekly)
		}
		for day := 0; day < 7; day++ {
			if int(r.Get("weekdays_mask").Num)&(1<<day) == 0 {
				continue
			}
			entry := &weeks[eui][day]
			entry.ids = append(entry.ids, id)
			entry.times = append(entry.times, hm)
		}
		policyWeek(r, loc, from, end, func(at time.Time) bool { slots[eui] = append(slots[eui], policySlot{id, at, minutes}); return true })
	}
	delivery := jsvalue.Obj()
	for _, eui := range s.targets {
		if weeks[eui] == nil {
			continue
		}
		delivery.Set(p(eui, settings.Get(eui)))
		allowance := 11 + 2*int(settings.Get(eui).Get("delivery_interval_minutes").Num)
		for _, day := range weeks[eui] {
			if len(day.ids) > 4 {
				add("starts_per_day", day.ids)
			}
			starts := map[string]string{}
			for i, hm := range day.times {
				if prior := starts[hm]; prior != "" {
					add("duplicate_schedule", []string{prior, day.ids[i]})
				}
				starts[hm] = day.ids[i]
			}
		}
		list := slots[eui]
		slices.SortFunc(list, func(a, b policySlot) int {
			if c := a.due.Compare(b.due); c != 0 {
				return c
			}
			return cmp.Compare(a.id, b.id)
		})
		uses := map[string]*dayUse{}
		var dates []string
		for i, slot := range list {
			due := slot.due
			ids := []string{slot.id}
			next := jsvalue.Nil()
			latest := due.Add(time.Duration(allowance) * time.Minute)
			duration := min(slot.minutes, 240)
			if i+1 < len(list) {
				n := list[i+1]
				next = iso(n.due)
				ids = append(ids, n.id)
				delta := n.due.Sub(due)
				if delta < time.Duration(slot.minutes+gap)*time.Minute {
					add("minimum_gap", ids)
				}
				if delta < time.Duration(slot.minutes+gap+allowance)*time.Minute {
					add("delivery_allowance", ids, p("allowance_minutes", jsvalue.Num(float64(allowance))))
				}
				if delta <= 0 {
					invalid := []string{"next_due_not_after_due"}
					if slot.minutes > 240 {
						invalid = append(invalid, "invalid_max_duration")
					}
					add("invalid_occurrence_bounds", ids, p("reasons", historyStrings(invalid)))
					continue
				}
				if limit := n.due.Add(-time.Duration(duration+gap) * time.Minute); limit.Before(latest) {
					latest = limit
				}
			}
			finish := latest.Add(time.Duration(duration) * time.Minute)
			var days []string
			if finish.After(due) {
				last := policyDay(finish.Add(-time.Millisecond), loc)
				for day := policyDay(due, loc); !day.After(last); day = day.AddDate(0, 0, 1) {
					date := day.Format("2006-01-02")
					days = append(days, date)
					if uses[date] == nil {
						dates = append(dates, date)
						uses[date] = new(dayUse)
					}
					use := uses[date]
					use.minutes += slot.minutes
					if !slices.Contains(use.ids, slot.id) {
						use.ids = append(use.ids, slot.id)
					}
				}
			}
			if len(reasons) > 0 {
				continue
			}
			expiry := iso(latest)
			start := iso(due)
			stop := iso(finish)
			resolved = append(resolved, jsvalue.Obj(p("dueAt", start), p("next_dueAt", next), p("next_due_at", next), p("expiryAt", expiry), p("queue_expires_at", expiry), p("latest_physical_start_at", expiry), p("future_effect_end", stop), p("delivery_allowance_minutes", jsvalue.Num(float64(allowance))), p("max_duration_minutes", jsvalue.Num(float64(duration))), p("minimum_gap_minutes", jsvalue.Num(float64(gap))), p("reservation_start_at", start), p("reservation_end_at", stop), p("local_days", historyStrings(days)), p("schedule_uuid", jsvalue.Str(slot.id)), p("device_eui", jsvalue.Str(eui))))
		}
		for _, date := range dates {
			u := uses[date]
			if u.minutes > budget {
				add("daily_budget", u.ids, p("budget_minutes", jsvalue.Num(float64(budget))), p("local_date", jsvalue.Str(date)))
			}
		}
	}
	if len(reasons) > 0 {
		return jsvalue.Value{}, policyRefusal(422, "schedule_infeasible", "schedule_infeasible", jsvalue.Obj(p("affected_schedule_ids", historyStrings(affected)), p("reasons", jsvalue.Arr(reasons...)), p("validation_bounds", bounds)), affected...)
	}
	return jsvalue.Obj(p("schedules", jsvalue.Arr(s.active...)), p("timezone", tz), p("delivery_settings", delivery), p("resolved_bounds", jsvalue.Arr(resolved...)), p("validation_bounds", bounds)), nil
}
