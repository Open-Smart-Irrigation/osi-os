package main

import (
	"context"
	"math"
	"regexp"
	"strings"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

// Both writers count changes only after a successful commit. Leave computed_at
// and the outbox alone when every measured column is unchanged.
func weatherUpsert(table, keys, columns string, versioned bool) string {
	var updates, changes []string
	for _, col := range strings.Split(columns, ",") {
		updates = append(updates, col+"=excluded."+col)
		changes = append(changes, table+"."+col+" IS NOT excluded."+col)
	}
	fields := keys + "," + columns + ",computed_at"
	values := strings.Repeat("?,", strings.Count(fields, ",")) + "?"
	updates = append(updates, "computed_at=excluded.computed_at")
	if versioned {
		fields += ",sync_version"
		values += ",1"
		updates = append(updates, "sync_version=zone_daily_agronomy.sync_version+1")
	}
	return "INSERT INTO " + table + " (" + fields + ") VALUES (" + values + ") ON CONFLICT(" + keys + ") DO UPDATE SET " + strings.Join(updates, ",") + " WHERE " + strings.Join(changes, " OR ") + " RETURNING 1"
}

var stationUpsert = weatherUpsert("weather_station_hours", "deveui,hour_start",
	"air_temperature_c,air_temperature_min_c,air_temperature_max_c,relative_humidity_pct,wind_speed_mps,pressure_hpa,light_lux,global_radiation_wm2,rain_mm,sample_count", false)

type stationSummary struct {
	Devices   int    `json:"devices"`
	Hours     int    `json:"hours"`
	Written   int    `json:"written"`
	Unchanged int    `json:"unchanged"`
	Failed    int    `json:"failed"`
	Skipped   string `json:"skipped,omitempty"`
}

type weatherProblems map[string]string

var problemTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?Z?`)
var problemDigits = regexp.MustCompile(`\d+`)

func problemMask(s string) string {
	return problemDigits.ReplaceAllString(problemTime.ReplaceAllString(s, "<time>"), "#")
}
func (p weatherProblems) warn(key, message string, say func(string)) {
	if old, ok := p[key]; !ok || problemMask(old) != problemMask(message) {
		say(message)
	}
	p[key] = message
}
func (p weatherProblems) clear(key, message string, say func(string)) {
	if _, ok := p[key]; ok {
		delete(p, key)
		if message != "" {
			say(message)
		}
	}
}

func writerBehind(newest jsvalue.Value, now time.Time) string {
	if newest.Truthy() {
		stamp := newest.MustString()
		if ms, ok := weatherParse(stamp); ok && ms-float64(now.UnixMilli()) > 24*weatherHourMS {
			return "clock behind the store: newest hour " + stamp + " is more than 24 h after " + jsdate.ISOString(now)
		}
	}
	return ""
}

type stationSeries struct {
	count          int
	sum, low, high float64
}

func (s *stationSeries) add(v jsvalue.Value) {
	if v.Kind != jsvalue.Number || math.IsNaN(v.Num) || math.IsInf(v.Num, 0) {
		return
	}
	if s.count == 0 || v.Num < s.low {
		s.low = v.Num
	}
	if s.count == 0 || v.Num > s.high {
		s.high = v.Num
	}
	s.count++
	s.sum += v.Num
}
func (s stationSeries) mean() float64          { return s.sum / float64(s.count) }
func stationRound(n float64, decimals int) any { return storedOfJS(zoneEnvNum(n, decimals)).arg() }

type stationHour struct {
	temp, rh, wind, pressure, lux, rain stationSeries
	count                               int
}

func (h *stationHour) add(r jsvalue.Value) {
	h.count++
	h.temp.add(r.Get("ambient_temperature"))
	h.rh.add(r.Get("relative_humidity"))
	h.wind.add(r.Get("wind_speed_mps"))
	h.pressure.add(r.Get("barometric_pressure_hpa"))
	h.lux.add(r.Get("light_lux"))
	h.rain.add(r.Get("rain_mm_delta"))
}
func (h *stationHour) args(eui, hour, now string) []any {
	var low, high, rain any
	if h.temp.count != 0 {
		low, high = stationRound(h.temp.low, 2), stationRound(h.temp.high, 2)
	}
	if h.rain.count != 0 {
		rain = stationRound(h.rain.sum, 3)
	}
	// crop-kc.json uses 120 lux per W/m². Convert before rounding lux.
	return []any{eui, hour, stationRound(h.temp.mean(), 2), low, high, stationRound(h.rh.mean(), 1),
		stationRound(h.wind.mean(), 2), stationRound(h.pressure.mean(), 1), stationRound(h.lux.mean(), 0),
		stationRound(h.lux.mean()/120, 2), rain, h.count, now}
}

// Reopen older hours only from the first sampled gap in the preceding week.
func (b *backend) stationStart(ctx context.Context, eui string, end time.Time) (string, error) {
	recent, old := end.Add(-48*time.Hour), end.Add(-168*time.Hour)
	start := jsdate.ISOString(recent)
	sampled, err := queryValues(ctx, b.db, "SELECT recorded_at FROM device_data WHERE deveui=? AND recorded_at>=? AND recorded_at<?", eui, jsdate.ISOString(old), start)
	if err != nil || len(sampled) == 0 {
		return start, err
	}
	stored, err := queryValues(ctx, b.db, "SELECT hour_start FROM weather_station_hours WHERE deveui=? AND hour_start>=? AND hour_start<?", eui, weatherHourStartString(jsdate.ISOString(old)), weatherHourStartString(start))
	if err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, r := range stored {
		have[r.Get("hour_start").MustString()] = true
	}
	first := ""
	for _, r := range sampled {
		h := weatherHourStart(r.Get("recorded_at"))
		if h != "" && !have[h] && (first == "" || h < first) {
			first = h
		}
	}
	if first != "" {
		ms, _ := weatherParse(first)
		start = jsdate.ISOString(time.UnixMilli(int64(ms)))
	}
	return start, nil
}

func (b *backend) stationWrite(ctx context.Context, eui string, now time.Time) (int, int, error) {
	end := now.Truncate(time.Hour)
	start, err := b.stationStart(ctx, eui, end)
	if err != nil {
		return 0, 0, err
	}
	rows, err := queryValues(ctx, b.db, `SELECT recorded_at,ambient_temperature,relative_humidity,wind_speed_mps,barometric_pressure_hpa,light_lux,rain_mm_delta
 FROM device_data WHERE deveui=? AND recorded_at>=? AND recorded_at<? ORDER BY recorded_at`, eui, start, jsdate.ISOString(end))
	if err != nil {
		return 0, 0, err
	}
	hours := map[string]*stationHour{}
	var order []string
	for _, row := range rows {
		key := weatherHourStart(row.Get("recorded_at"))
		if key == "" {
			continue
		}
		if hours[key] == nil {
			hours[key] = &stationHour{}
			order = append(order, key)
		}
		hours[key].add(row)
	}
	written := 0
	err = b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		for _, key := range order {
			changed, err := queryValues(ctx, tx, stationUpsert, hours[key].args(eui, key, jsdate.ISOString(now))...)
			if err != nil {
				return err
			}
			written += len(changed)
		}
		return nil
	})
	return len(order), written, err
}

func (b *backend) stationHours(ctx context.Context, now time.Time, say func(string)) (s stationSummary, err error) {
	if b.weatherState.stationProblems == nil {
		b.weatherState.stationProblems = weatherProblems{}
	}
	p := b.weatherState.stationProblems
	problem := "clock before 2024-01-01: " + jsdate.ISOString(now)
	if jsdate.ISOString(now) >= "2024-01-01" {
		rows, e := queryValues(ctx, b.db, "SELECT MAX(hour_start) AS newest FROM weather_station_hours")
		if e != nil {
			return s, e
		}
		problem = writerBehind(rows[0].Get("newest"), now)
	}
	if problem != "" {
		p.warn("clock", problem, say)
		s.Skipped = "clock_behind_store"
		return s, nil
	}
	p.clear("clock", "clock: recovered", say)
	devices, err := queryValues(ctx, b.db, `SELECT DISTINCT d.deveui FROM devices d JOIN weather_station_zones w ON w.deveui=d.deveui
 WHERE d.type_id='SENSECAP_S2120' AND d.deleted_at IS NULL ORDER BY d.deveui`)
	if err != nil {
		return s, err
	}
	for _, d := range devices {
		if ctx.Err() != nil {
			return s, ctx.Err()
		}
		eui := d.Get("deveui").MustString()
		s.Devices++
		hours, written, e := b.stationWrite(ctx, eui, now)
		if e != nil {
			if ctx.Err() != nil {
				return s, ctx.Err()
			}
			s.Failed++
			p.warn(eui, eui+": "+zoneDBMessage(e), say)
			continue
		}
		s.Hours += hours
		s.Written += written
		s.Unchanged += hours - written
		p.clear(eui, eui+": recovered", say)
	}
	return s, nil
}
