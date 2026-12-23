package main

import (
	"context"
	"fmt"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jstimezone"
	"osi-edge/internal/jsvalue"
)

type dailyNull struct {
	ZoneID   int64  `json:"zoneId"`
	Date     string `json:"date"`
	Reason   string `json:"reason"`
	Present  int    `json:"present"`
	Expected int    `json:"expected"`
}
type dailySummary struct {
	Zones      int         `json:"zones"`
	Days       int         `json:"days"`
	Written    int         `json:"written"`
	Unchanged  int         `json:"unchanged"`
	Retracted  int         `json:"retracted"`
	Nulls      []dailyNull `json:"nulls"`
	LatestNull int         `json:"latestNull"`
	TZFallback []int64     `json:"tzFallback"`
	Error      string      `json:"error,omitempty"`
	Skipped    string      `json:"skipped,omitempty"`
}

type dailyValue struct {
	date                 string
	mm                   *float64
	source, tier, reason string
	station, key         any
	present, expected    int
}

func writerHour(t time.Time) string { return weatherHourFromMS(float64(t.UnixMilli())) }

// Date arithmetic uses UTC calendar labels. Enumerate actual UTC hours
// separately so DST folds, gaps and fractional offsets follow Intl.
type dailyWindows map[time.Time][]time.Time

func (w dailyWindows) hours(day time.Time, loc *time.Location) []time.Time {
	if starts, ok := w[day]; ok {
		return starts
	}
	var starts []time.Time
	for h := -24; h < 48; h++ {
		at := day.Add(time.Duration(h) * time.Hour)
		local := at.In(loc)
		if local.Year() == day.Year() && local.YearDay() == day.YearDay() {
			starts = append(starts, at)
		}
	}
	w[day] = starts
	return starts
}

type dailyHours struct {
	provider weatherHours
	stations map[string]weatherHours
}

func (b *backend) dailyHoursFor(ctx context.Context, entry *weatherLocation, stations []string, now time.Time) (dailyHours, error) {
	data := dailyHours{provider: weatherHours{}, stations: map[string]weatherHours{}}
	start, end := writerHour(now.Add(-94*24*time.Hour)), writerHour(now)
	if entry.key != "" {
		rows, err := queryValues(ctx, b.db, "SELECT hour_start,et0_mm,station_id FROM weather_provider_hours WHERE location_key=? AND hour_start>=? AND hour_start<?", entry.key, start, end)
		if err != nil {
			return data, err
		}
		for _, r := range rows {
			data.provider[r.Get("hour_start").MustString()] = r
		}
	}
	for _, eui := range stations {
		rows, err := queryValues(ctx, b.db, "SELECT * FROM weather_station_hours WHERE deveui=? AND hour_start>=? AND hour_start<?", eui, start, end)
		if err != nil {
			return data, err
		}
		byHour := weatherHours{}
		for _, r := range rows {
			byHour[r.Get("hour_start").MustString()] = r
		}
		data.stations[eui] = byHour
	}
	return data, nil
}

func (v *dailyValue) providerSum(rows weatherHours, entry *weatherLocation, starts []time.Time) bool {
	var total float64
	var first storedValue
	var unknown, mixed bool
	v.present = 0
	for _, at := range starts {
		r := rows[writerHour(at)]
		if n := r.Get("et0_mm"); !zoneEnvNullish(n) {
			v.present++
			total += n.MustNumber()
			id := storedOfJS(r.Get("station_id"))
			unknown = unknown || id.arg() == nil
			if v.present == 1 {
				first = id
			} else if !storedStrictEqual(first, id) {
				mixed = true
			}
		}
	}
	if v.present != len(starts) {
		return false
	}
	if entry.provider == "meteoswiss" {
		if unknown {
			v.reason = "unknown_station"
			return false
		}
		if mixed {
			v.reason = "mixed_station"
			return false
		}
		v.station = first.arg()
	}
	total = max(0, zoneEnvRounded(total, 2))
	v.mm, v.key, v.source, v.tier = &total, entry.key, entry.provider+"_hourly_sum", "provider_hourly_sum"
	return true
}

func (data dailyHours) resolve(day, now time.Time, entry *weatherLocation, stations []string, altitude jsvalue.Value, starts, prior []time.Time) dailyValue {
	v := dailyValue{date: day.Format(time.DateOnly), expected: len(starts)}
	if entry == nil {
		v.reason = "no_location"
		return v
	}
	sun := daySun(entry, day)
	var full, temp stationDay
	// Stations arrive in EUI order. Keep the first on an equal rank.
	for i, eui := range stations {
		d := stationInputs(eui, data.stations[eui], starts, sun)
		if i == 0 || d.complete && !full.complete || d.complete == full.complete && d.full > full.full {
			full = d
		}
		if i == 0 || d.tempComplete && !temp.tempComplete || d.tempComplete == temp.tempComplete && d.temps > temp.temps {
			temp = d
		}
	}
	if full.complete {
		mm, ok := full.fao56(data.stations[full.eui], prior, starts, daySun(entry, day.AddDate(0, 0, -1)), sun, altitude)
		if ok {
			v.mm, v.station, v.source, v.tier, v.present = &mm, full.eui, "fao56_hourly", "station_fao56", full.full
			return v
		}
	}
	if entry.key != "" && v.providerSum(data.provider, entry, starts) {
		return v
	}
	if temp.tempComplete && temp.high >= temp.low {
		mm := temp.hargreaves(sun)
		v.mm, v.station, v.source, v.tier, v.present, v.reason = &mm, temp.eui, "hargreaves_station", "hargreaves_station", temp.temps, ""
		return v
	}
	if v.reason != "" {
		return v
	}
	anyHours := full.present > 0 || v.present > 0
	if len(stations) > 0 {
		v.present = temp.temps
	}
	switch {
	case len(starts) > 0 && now.Before(starts[len(starts)-1].Add(4*time.Hour)):
		v.reason = "pending"
	case anyHours:
		v.reason = "partial_day"
	default:
		v.reason = "no_source"
	}
	return v
}

var dailyUpsert = weatherUpsert("zone_daily_agronomy", "zone_id,date",
	"et0_mm,et0_source,et0_tier,et0_station_id,location_key,hours_present,expected_hours,null_reason,kc,kc_source,crop_type,phenological_stage,stage_started_on,kc_stage_day,stage_overrun,etc_mm", true)

const dailyRetract = `UPDATE zone_daily_agronomy SET et0_mm=NULL,et0_source=NULL,et0_tier=NULL,et0_station_id=NULL,location_key=NULL,
 hours_present=NULL,expected_hours=NULL,kc=NULL,kc_source=NULL,kc_stage_day=NULL,stage_overrun=NULL,crop_type=NULL,phenological_stage=NULL,
 stage_started_on=NULL,etc_mm=NULL,null_reason='retracted',computed_at=?,sync_version=sync_version+1
 WHERE zone_id=? AND date>=? AND null_reason IS NOT 'retracted' RETURNING date`

func (v dailyValue) params(zone, stored jsvalue.Value, now string) []any {
	var source, tier, reason, kcSource, crop, stage, started, stageDay, overrun, etc any
	var kc jsvalue.Value
	if v.mm != nil {
		source, tier = v.source, v.tier
	} else {
		reason = v.reason
	}
	// An existing crop snapshot survives later edits and missing weather.
	if n := stored.Get("kc"); !zoneEnvNullish(n) {
		kc = n
		field := func(k string) any { return storedOfJS(stored.Get(k)).arg() }
		kcSource, crop, stage = field("kc_source"), field("crop_type"), field("phenological_stage")
		started, stageDay, overrun = field("stage_started_on"), field("kc_stage_day"), field("stage_overrun")
	} else if v.mm != nil {
		start := zoneEnvTrim(zone.Get("stage_started_on"))
		r := zoneEnvResolveKc(zone.Get("crop_type"), zone.Get("phenological_stage"), start, v.date)
		kc, kcSource, crop = jsvalue.Num(r.kc), r.source, storedOfJS(zoneEnvTrim(zone.Get("crop_type"))).arg()
		stage, started, stageDay = storedOfJS(r.stage).arg(), storedOfJS(start).arg(), storedOfJS(r.stageDay).arg()
		if !zoneEnvNullish(r.stageOverrun) {
			overrun = 0
			if r.stageOverrun.Bool {
				overrun = 1
			}
		}
	}
	if v.mm != nil && !zoneEnvNullish(kc) {
		etc = zoneEnvRounded(*v.mm*kc.MustNumber(), 2)
	}
	return []any{zone.Get("id").Num, v.date, weatherNullable(v.mm), source, tier, v.station, v.key, v.present, v.expected, reason, storedOfJS(kc).arg(), kcSource, crop, stage, started, stageDay, overrun, etc, now}
}

func (b *backend) dailyCommit(ctx context.Context, zone jsvalue.Value, today, stamp string, values []dailyValue) (written, retracted int, err error) {
	id := zone.Get("id").Num
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		removed, e := queryValues(ctx, tx, dailyRetract, stamp, id, today)
		if e != nil {
			return e
		}
		retracted = len(removed)
		rows, e := queryValues(ctx, tx, "SELECT * FROM zone_daily_agronomy WHERE zone_id=? AND date>=? AND date<?", id, values[0].date, today)
		if e != nil {
			return e
		}
		stored := map[string]jsvalue.Value{}
		for _, r := range rows {
			stored[r.Get("date").MustString()] = r
		}
		for _, v := range values {
			changed, e := queryValues(ctx, tx, dailyUpsert, v.params(zone, stored[v.date], stamp)...)
			if e != nil {
				return e
			}
			written += len(changed)
		}
		return nil
	})
	return
}

func localDayLabel(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func (b *backend) dailyZone(ctx context.Context, zone jsvalue.Value, stations []string, oldest jsvalue.Value, now time.Time, deployment string, s *dailySummary, say func(string)) error {
	id := int64(zone.Get("id").Num)
	entry := weatherZoneLocation(zone, deployment)
	tz := writerTimezone(zone)
	fallback := jstimezone.Canonical(tz) == ""
	if fallback {
		tz = "UTC"
		s.TZFallback = append(s.TZFallback, id)
	}
	loc := jstimezone.Location(tz)
	today := localDayLabel(now, loc)
	recent := today.AddDate(0, 0, -7)
	floor := recent
	var hours dailyHours
	if entry != nil {
		if oldest.Truthy() {
			ms, ok := weatherParse(oldest.MustString())
			if !ok {
				return fmt.Errorf("Invalid time value")
			}
			first := localDayLabel(time.UnixMilli(int64(ms)), loc)
			if limit := today.AddDate(0, 0, -92); first.Before(limit) {
				first = limit
			}
			if first.Before(floor) {
				floor = first
			}
		}
		var err error
		hours, err = b.dailyHoursFor(ctx, entry, stations, now)
		if err != nil {
			return err
		}
	}
	existing, err := queryValues(ctx, b.db, "SELECT date FROM zone_daily_agronomy WHERE zone_id=? AND date>=? AND date<? AND et0_mm IS NOT NULL", id, floor.Format(time.DateOnly), recent.Format(time.DateOnly))
	if err != nil {
		return err
	}
	complete := map[string]bool{}
	for _, r := range existing {
		complete[r.Get("date").MustString()] = true
	}
	windows := dailyWindows{}
	var values []dailyValue
	for day := floor; day.Before(today); day = day.AddDate(0, 0, 1) {
		if complete[day.Format(time.DateOnly)] {
			continue
		}
		values = append(values, hours.resolve(day, now, entry, stations, zone.Get("altitude_m"), windows.hours(day, loc), windows.hours(day.AddDate(0, 0, -1), loc)))
	}
	written, retracted, err := b.dailyCommit(ctx, zone, today.Format(time.DateOnly), jsdate.ISOString(now), values)
	if err != nil {
		return err
	}
	s.Zones++
	s.Days += len(values)
	s.Written += written
	s.Unchanged += len(values) - written
	s.Retracted += retracted
	for _, v := range values {
		if v.mm == nil {
			s.Nulls = append(s.Nulls, dailyNull{id, v.date, v.reason, v.present, v.expected})
		}
	}
	last := values[len(values)-1]
	reason := "ok"
	if last.mm == nil {
		s.LatestNull++
		reason = last.reason
	}
	if fallback {
		reason += "+tz_fallback"
	}
	key := zone.Get("id").MustString()
	p := b.weatherState.dailyProblems
	if previous, ok := p[key]; previous != reason {
		if reason != "ok" {
			say(fmt.Sprintf("zone %s: %s (%d/%d hours)", key, reason, last.present, last.expected))
		} else if ok {
			say("zone " + key + ": recovered")
		}
		p[key] = reason
	}
	return nil
}

func (b *backend) agronomyDaily(ctx context.Context, now time.Time, deployment string, say func(string)) dailySummary {
	s := dailySummary{Nulls: []dailyNull{}, TZFallback: []int64{}}
	if b.weatherState.dailyProblems == nil {
		b.weatherState.dailyProblems = weatherProblems{}
	}
	p := b.weatherState.dailyProblems
	fail := func(err error) dailySummary {
		if ctx.Err() != nil {
			return s
		}
		s.Error = "agronomy tables missing (deploy the schema migration)"
		if err != nil {
			s.Error = "run failed: " + zoneDBMessage(err)
		}
		p.warn("run", s.Error, say)
		return s
	}
	tables, err := queryValues(ctx, b.db, "SELECT name FROM sqlite_master WHERE type='table' AND name IN ('zone_daily_agronomy','weather_station_hours','weather_provider_hours')")
	if err != nil || len(tables) != 3 {
		return fail(err)
	}
	bounds, err := queryValues(ctx, b.db, `SELECT MIN(o) oldest, MAX(n) newest FROM
 (SELECT MIN(hour_start) o, MAX(hour_start) n FROM weather_provider_hours UNION ALL SELECT MIN(hour_start), MAX(hour_start) FROM weather_station_hours)`)
	if err != nil {
		return fail(err)
	}
	zones, err := queryValues(ctx, b.db, dailyZoneSQL)
	if err != nil {
		return fail(err)
	}
	links, err := queryValues(ctx, b.db, `SELECT w.zone_id,w.deveui FROM weather_station_zones w JOIN devices d ON d.deveui=w.deveui
 WHERE d.type_id='SENSECAP_S2120' AND d.deleted_at IS NULL ORDER BY w.zone_id,w.deveui`)
	if err != nil {
		return fail(err)
	}
	stations := map[float64][]string{}
	for _, r := range links {
		id := r.Get("zone_id").Num
		stations[id] = append(stations[id], r.Get("deveui").MustString())
	}
	p.clear("run", "recovered", say)
	if message := writerBehind(bounds[0].Get("newest"), now); message != "" {
		p.warn("clock", message, say)
		s.Skipped = "clock_behind_store"
		return s
	}
	delete(p, "clock")
	for _, zone := range zones {
		if ctx.Err() != nil {
			break
		}
		id := zone.Get("id")
		if e := b.dailyZone(ctx, zone, stations[id.Num], bounds[0].Get("oldest"), now, deployment, &s, say); e != nil && ctx.Err() == nil {
			key := id.MustString()
			p.warn(key, "zone "+key+" failed: "+zoneDBMessage(e), say)
		}
	}
	return s
}
