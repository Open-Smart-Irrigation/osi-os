package main

import (
	"context"
	"math"
	"osi-edge/internal/jsvalue"
	"time"
)

func policyBudgetDays(loc *time.Location, start, end time.Time) []string {
	var days []string
	for day, last := policyDay(start, loc), policyDay(end.Add(-time.Millisecond), loc); !day.After(last); day = day.AddDate(0, 0, 1) {
		days = append(days, day.Format("2006-01-02"))
	}
	return days
}

// Only days touched by the proposed reservation need totals. Charge a
// snapshot's full duration on each possible day, but split observed runs by
// elapsed time at local midnight, including short and long DST days.
type policyUsage map[string]float64

func (u policyUsage) charge(loc *time.Location, start, end time.Time, minutes float64, observed bool) bool {
	if start.IsZero() || end.IsZero() || end.Before(start) || minutes < 0 || math.IsNaN(minutes) {
		return false
	}
	if start.Equal(end) {
		return observed
	}
	for date, total := range u {
		day, _ := time.Parse("2006-01-02", date)
		y, m, d := day.Date()
		lo := time.Date(y, m, d, 0, 0, 0, 0, loc)
		hi := time.Date(y, m, d+1, 0, 0, 0, 0, loc)
		if !end.After(lo) || !start.Before(hi) {
			continue
		}
		n := minutes
		if observed {
			if start.After(lo) {
				lo = start
			}
			if end.Before(hi) {
				hi = end
			}
			n = hi.Sub(lo).Minutes()
		}
		u[date] = math.Round((total+n)*1e6) / 1e6
	}
	return true
}

func (u policyUsage) account(loc *time.Location, o, e jsvalue.Value, now time.Time, gap int) bool {
	state, err := valveStoredJSON(e.Get("transport_json").OrEmpty().MustString())
	if err != nil {
		return false
	}
	report := !o.Truthy() && !e.Get("command_id").Truthy()
	if m := state.Get("physical_run"); report && m.Kind > jsvalue.Null {
		start, end := valveEffectInstant(m.Get("earliest_possible_start_at")), valveEffectInstant(m.Get("latest_possible_end_at"))
		if m.Get("version").Num != 1 || m.Get("source").MustString() != "explicit_report" || start.IsZero() || end.IsZero() || now.Before(end.Add(time.Duration(gap)*time.Minute)) {
			return false
		}
		for date := range u {
			if start.In(loc).Format("2006-01-02") <= date && end.Add(-time.Millisecond).In(loc).Format("2006-01-02") >= date {
				return false
			}
		}
		return true
	}
	if s := state.Get("effect_snapshot"); s.Truthy() {
		class := s.Get("effect_class").MustString()
		if !validReleasableValveEffect(s, class) || s.Get("device_eui").MustString() != valveWriterKey(e.Get("device_eui").MustString()) {
			return report
		}
		if class == "SELF_CLOSING_OPEN" {
			end := valveEffectInstant(s.Get("future_effect_end"))
			if o.Truthy() && (!end.Equal(valveEffectInstant(o.Get("reservation_end_at"))) || !valveEffectInstant(s.Get("queue_expires_at")).Equal(valveEffectInstant(o.Get("expires_at")))) {
				return false
			}
			return u.charge(loc, valveEffectInstant(s.Get("anchor_at")), end, s.Get("encoded_duration_seconds").Num/60, false)
		}
	}
	a, b := e.Get("observed_open_at"), e.Get("observed_close_at")
	if a.Kind > jsvalue.Null || b.Kind > jsvalue.Null {
		return u.charge(loc, valveEffectInstant(a), valveEffectInstant(b), 0, true) || report
	}
	if !o.Truthy() {
		return report
	}
	return u.charge(loc, valveEffectInstant(o.Get("reservation_start_at")), valveEffectInstant(o.Get("reservation_end_at")), o.Get("reserved_minutes").MustNumber(), false)
}

func policyBudget(ctx context.Context, tx *farmConn, eui string, loc *time.Location, days []string, now time.Time, gap, minutes int, limit float64) (string, error) {
	usage := policyUsage{}
	for _, d := range days {
		usage[d] = 0
	}
	owners, err := queryZones(ctx, tx, "SELECT * FROM irrigation_occurrences WHERE UPPER(device_eui)=? AND command_id IS NOT NULL", eui)
	if err != nil {
		return "", err
	}
	rows, err := queryZones(ctx, tx, "SELECT * FROM valve_actuation_expectations WHERE UPPER(device_eui)=? ORDER BY rowid", eui)
	if err != nil {
		return "", err
	}
	latest := map[string]jsvalue.Value{}
	for _, r := range rows {
		latest[r.Get("command_id").MustString()] = r
	}
	seen := map[string]bool{}
	for _, o := range owners {
		id := o.Get("command_id").MustString()
		if seen[id] {
			continue
		}
		seen[id] = true
		switch o.Get("state").MustString() {
		case "PENDING", "CLAIMED", "SKIPPED", "EXPIRED":
			continue
		}
		if !usage.account(loc, o, latest[id], now, gap) {
			return "recent_irrigation", nil
		}
	}
	for _, r := range rows {
		if id := r.Get("command_id"); id.Truthy() {
			if seen[id.MustString()] {
				continue
			}
			seen[id.MustString()] = true
		}
		if !usage.account(loc, jsvalue.Nil(), r, now, gap) {
			return "recent_irrigation", nil
		}
	}
	for _, total := range usage {
		if total+float64(minutes) > limit {
			return "daily_limit", nil
		}
	}
	return "", nil
}

// No horizon release for stock callers. The recorded worker must have a
// current qualification matching the one captured before the original claim.
type policyHorizon struct {
	qualification, row jsvalue.Value
	now                time.Time
}

func policyStillQualified(s, q jsvalue.Value) bool {
	old := s.Get("qualification")
	return old.Get("qualified").Bool && q.Get("qualified").Bool && q.Get("identity").MustString() == old.Get("identity").MustString() && q.Get("margin_seconds").Num <= old.Get("margin_seconds").Num
}
func (h *policyHorizon) holds(s, state jsvalue.Value, valve valveDevice, open, close time.Time, hasOpen, hasClose bool) bool {
	if h == nil {
		return valveEffectHolds(s, state, valve, open, close, hasOpen, hasClose)
	}
	valve.state.String = h.row.Get("current_state").MustString()
	valve.updated.String = h.row.Get("device_updated_at").MustString()
	if !valveEffectHolds(s, state, valve, open, close, hasOpen, hasClose) {
		return false
	}
	end := valveEffectInstant(s.Get("exclusion_end_at"))
	if end.IsZero() || !validReleasableValveEffect(s, s.Get("effect_class").MustString()) || !policyStillQualified(s, h.qualification) || jsvalue.Upper(valve.state.String) == "OPEN" || hasOpen && (open.IsZero() || close.IsZero() || close.Before(open)) {
		return true
	}
	for _, t := range []time.Time{end, open, close, valveInstant(valve.updated.String), valveEffectInstant(state.Get("attempted_at")), valveEffectInstant(state.Get("intent_at"))} {
		if t.After(h.now) {
			return true
		}
	}
	return false
}
