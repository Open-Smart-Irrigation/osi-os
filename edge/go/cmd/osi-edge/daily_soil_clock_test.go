package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"osi-edge/internal/jsvalue"
)

// #890: the daily soil decision when the gateway clock is behind its evidence
// or is corrected between the query and the decision. The cases are those of
// scripts/test-daily-soil-clock.js at 1f57b58c: the shipped query and decision
// on the seed database, the real marker check over synthetic boot files, and a
// fake wall clock and uptime. No command leaves: the actuator application is
// not set, which fails the dispatch after the event and the stamp.

const (
	soilNow       = "2026-07-01T06:00:00.000Z"
	soilMidnight  = "2026-07-01T23:59:58.000Z"
	soilDay       = 24 * time.Hour
	soilProbe     = "A840410000000002"
	soilChameleon = "A840410000000003"
)

// soilTestClock moves wall time and uptime apart. during runs once, right
// after the uptime at the query was read.
type soilTestClock struct {
	wall   time.Time
	up     time.Duration
	during func(*soilTestClock)
}

func (c *soilTestClock) Now() time.Time { return c.wall }
func (c *soilTestClock) Mono() time.Duration {
	up := c.up
	if during := c.during; during != nil {
		c.during = nil
		during(c)
	}
	return up
}
func (c *soilTestClock) Sleep(context.Context, time.Duration) {}

type soilReading struct {
	offset time.Duration
	kpa    float64
}

type soilCase struct {
	now      string // soilNow by default
	readings []soilReading
	trigger  any // time.Duration from now, a stored text, or nil
	trust    string
	flag     bool
	metric   string
	noValve  bool
	arrange  func(t *testing.T, b *backend, now time.Time)
	during   func(*soilTestClock)
}

type soilResult struct {
	action, reason, valve, aggregate string
	minutes                          int
	payload                          jsvalue.Value
	before, after                    string
	logs                             string
	outbox                           string
}

var soilDry = []soilReading{{-10 * time.Minute, 50}}

// soilTrust writes the boot files of one trust state.
var soilTrust = map[string]func(r *clockRig){
	"trusted":                         func(r *clockRig) { r.trusted() },
	"no marker":                       func(*clockRig) {},
	"marker of another boot":          func(r *clockRig) { r.trusted(); r.write(r.paths.boot, "boot-b\n") },
	"clock stepped since the marker":  func(r *clockRig) { r.jumped() },
	"clock set back since the marker": func(r *clockRig) { r.backward() },
	"malformed marker":                func(r *clockRig) { r.write(r.paths.marker, "{bad") },
}

var soilUntrusted = []string{"no marker", "marker of another boot", "clock stepped since the marker",
	"clock set back since the marker", "malformed marker"}

func soilDecide(t *testing.T, tc soilCase) (out soilResult) {
	t.Helper()
	if tc.now == "" {
		tc.now = soilNow
	}
	if tc.metric == "" {
		tc.metric = "SWT_1"
	}
	now := dailyInstant(tc.now)
	t.Setenv("CHIRPSTACK_APP_ACTUATORS", "")
	b := newHistoryWorkspacesBackend(t, "0", respawnZone, respawnPair, respawnDaily,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,chameleon_enabled,created_at,updated_at) VALUES
			('`+soilChameleon+`','Chameleon','DRAGINO_LSN50',1,1,1,'2026-01-01','2026-01-01')`,
		`INSERT OR REPLACE INTO sync_link_state(peer_node,linked,gateway_device_eui,updated_at) VALUES('cloud',1,'`+jwrTestGateway+`','2026-01-01T00:00:00.000Z')`)
	dailyExec(t, b, "UPDATE irrigation_schedules SET trigger_metric=?", tc.metric)
	if tc.noValve {
		dailyExec(t, b, "DELETE FROM devices WHERE type_id='STREGA_VALVE'")
	}
	switch trigger := tc.trigger.(type) {
	case time.Duration:
		dailyExec(t, b, "UPDATE irrigation_schedules SET last_triggered_at=?", valveISO(now.Add(trigger)))
	case string:
		dailyExec(t, b, "UPDATE irrigation_schedules SET last_triggered_at=?", trigger)
	}
	for _, reading := range tc.readings {
		dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?)", soilProbe, valveISO(now.Add(reading.offset)), reading.kpa)
	}
	if tc.arrange != nil {
		tc.arrange(t, b, now)
	}
	zones, err := queryZones(t.Context(), b.db, dailyZonesQuery)
	if err != nil || len(zones) != 1 {
		t.Fatalf("zones: %d %v", len(zones), err)
	}
	const schedule = "SELECT COALESCE(last_triggered_at,'none')||' '||updated_at FROM irrigation_schedules"
	out.before = jwrDB(t, b, schedule)
	b.calendarClock = &soilTestClock{wall: now, up: 10 * time.Minute, during: tc.during}
	rig := newClockRig(t)
	if tc.trust != "" {
		soilTrust[tc.trust](rig)
	}
	logs := captureDailyLogs(t)
	err = b.evaluateDailyZone(dailyMessage(t.Context(), tc.flag), zones[0])
	out.logs = logs.String()
	if primary, fallback := rig.files(); primary+fallback != "" {
		t.Errorf("the check wrote a rejection record: %s%s", primary, fallback)
	}
	if n := jwrDB(t, b, "SELECT count(*) FROM irrigation_events"); n != "1" {
		t.Fatalf("%s events (%v), logs %s", n, err, out.logs)
	}
	var payload string
	if scanErr := b.db.QueryRowContext(t.Context(), `SELECT action,reason,duration_minutes,COALESCE(valve_deveui,''),
		COALESCE(CAST(aggregate_kpa AS TEXT),'none'),payload_json FROM irrigation_events`).
		Scan(&out.action, &out.reason, &out.minutes, &out.valve, &out.aggregate, &payload); scanErr != nil {
		t.Fatal(scanErr)
	}
	out.payload = parseJSON(t, payload)
	out.after = jwrDB(t, b, schedule)
	out.outbox = jwrDB(t, b, "SELECT COALESCE(group_concat(payload_json),'') FROM sync_outbox WHERE op='IRRIGATION_EVENT_APPENDED'")
	if out.action == "IRRIGATE" != (err != nil && strings.Contains(err.Error(), "CHIRPSTACK_APP_ACTUATORS")) {
		t.Errorf("%s with dispatch result %v", out.action, err)
	}
	return out
}

func (out soilResult) waters(t *testing.T, what string) {
	t.Helper()
	if out.action != "IRRIGATE" || out.minutes != 20 || out.after == out.before {
		t.Errorf("%s: %s %s, schedule %s, want a watering", what, out.action, out.reason, out.after)
	}
}

func (out soilResult) skips(t *testing.T, what, reason string) {
	t.Helper()
	if out.action != "SKIP" || out.reason != reason || out.payload.Get("reason").OrEmpty().MustString() != reason || out.after != out.before {
		t.Errorf("%s: %s %s, schedule %s -> %s, want SKIP %s", what, out.action, out.reason, out.before, out.after, reason)
	}
}

// refused is a skip for the clock: the event reaches the cloud, so the
// evidence is in the one local log line and not in the payload.
func (out soilResult) refused(t *testing.T, what, reason string) {
	t.Helper()
	out.skips(t, what, reason)
	if n := strings.Count(out.logs, reason+": zone 1 not watered, "); n != 1 {
		t.Errorf("%s: %d warnings, want 1: %s", what, n, out.logs)
	}
	var keys []string
	for _, field := range out.payload.Fields {
		keys = append(keys, string(utf16.Decode(field.Key)))
	}
	want := []string{"zone_id", "action", "reason", "trigger_metric", "threshold_kpa", "n_points", "valve_deveui", "window", "timestamp"}
	if !slices.Equal(keys, want) || out.aggregate != "none" || out.minutes != 20 {
		t.Errorf("%s: payload %s, aggregate %s, %d min", what, valveJSON(out.payload), out.aggregate, out.minutes)
	}
	if !strings.Contains(out.outbox, reason) {
		t.Errorf("%s: the SKIP row was not queued for the cloud: %s", what, out.outbox)
	}
	for _, evidence := range []string{"queried_at", "clock_reason", "clock_untrusted", "future_", "last_triggered_at"} {
		if strings.Contains(out.outbox, evidence) {
			t.Errorf("%s: %s reached the outbox: %s", what, evidence, out.outbox)
		}
	}
}

func TestDailySoilClockWindow(t *testing.T) {
	out := soilDecide(t, soilCase{readings: soilDry})
	out.waters(t, "ordinary dry readings")
	if strings.Contains(out.logs, "clock") || strings.Contains(out.logs, "ignored") {
		t.Errorf("ordinary evidence logged %s", out.logs)
	}
	// The hour before the query to 5 s after it, both included.
	for _, offset := range []time.Duration{-time.Hour, 0, time.Millisecond, 5 * time.Second} {
		soilDecide(t, soilCase{readings: []soilReading{{offset, 50}}}).waters(t, offset.String())
	}
	soilDecide(t, soilCase{readings: []soilReading{{-time.Hour - time.Millisecond, 50}}}).skips(t, "too old", "no_data_last_hour")
	soilDecide(t, soilCase{readings: []soilReading{{5001 * time.Millisecond, 50}}}).refused(t, "5001 ms ahead", "clock_behind_soil_data")
	soilDecide(t, soilCase{}).skips(t, "no readings", "no_data_last_hour")
	soilDecide(t, soilCase{readings: []soilReading{{-time.Minute, 20}}}).skips(t, "wet", "below_threshold")
}

func TestDailySoilClockFutureReadings(t *testing.T) {
	for _, trust := range soilUntrusted {
		for i, readings := range [][]soilReading{{{soilDay, 50}}, {{soilDay, 50}, soilDry[0]}, {{soilDay, 5}, soilDry[0]}} {
			what := fmt.Sprint(trust, " ", i)
			out := soilDecide(t, soilCase{trust: trust, readings: readings})
			out.refused(t, what, "clock_behind_soil_data")
			for _, evidence := range []string{`"future_points":1`, `"future_max_recorded_at":"2026-07-02T06:00:00.000Z"`, `"clock_reason":"clock_untrusted_`} {
				if !strings.Contains(out.logs, evidence) {
					t.Errorf("%s: the log lacks %s: %s", what, evidence, out.logs)
				}
			}
		}
	}
	// A confirmed clock leaves them out before averaging, with one warning.
	dry := soilDecide(t, soilCase{trust: "trusted", readings: []soilReading{{soilDay, 5}, {5001 * time.Millisecond, 5}, {-10 * time.Minute, 50}, {-20 * time.Minute, 40}}})
	dry.waters(t, "trusted")
	if dry.payload.Get("mean_kpa_last_hour").MustNumber() != 45 || dry.payload.Get("n_points_last_hour").MustNumber() != 2 ||
		dry.payload.Get("window").Get("max_recorded_at").MustString() != "2026-07-01T05:50:00.000Z" ||
		strings.Count(dry.logs, "ignored 2 future soil reading") != 1 {
		t.Errorf("trusted: %s, logs %s", valveJSON(dry.payload), dry.logs)
	}
	soilDecide(t, soilCase{trust: "trusted", readings: []soilReading{{soilDay, 90}, {-10 * time.Minute, 20}}}).skips(t, "trusted, wet", "below_threshold")
	soilDecide(t, soilCase{trust: "trusted", readings: []soilReading{{soilDay, 50}}}).skips(t, "trusted, only future", "no_data_last_hour")
	soilDecide(t, soilCase{noValve: true, readings: []soilReading{{soilDay, 50}}}).refused(t, "no valve", "clock_behind_soil_data")
}

func TestDailySoilClockLastWatering(t *testing.T) {
	// Just before UTC midnight, so the same-day rule does not decide.
	for _, trust := range []string{"trusted", "no marker"} {
		soilDecide(t, soilCase{now: soilMidnight, trust: trust, trigger: 5 * time.Second, readings: soilDry}).waters(t, "5000 ms, "+trust)
	}
	soilDecide(t, soilCase{now: soilMidnight, trigger: 5001 * time.Millisecond, readings: soilDry}).refused(t, "5001 ms", "clock_behind_last_watering")
	ignored := soilDecide(t, soilCase{now: soilMidnight, trust: "trusted", trigger: 5001 * time.Millisecond, readings: soilDry})
	ignored.waters(t, "5001 ms, trusted")
	if strings.Count(ignored.logs, "ignored a future last watering") != 1 {
		t.Errorf("trusted: %s", ignored.logs)
	}
	for _, flag := range []bool{false, true} {
		for _, trust := range soilUntrusted {
			out := soilDecide(t, soilCase{trust: trust, trigger: 30 * soilDay, flag: flag, readings: soilDry})
			out.refused(t, trust, "clock_behind_last_watering")
			if !strings.Contains(out.logs, `"last_triggered_at":"2026-07-31T06:00:00.000Z"`) {
				t.Errorf("%s: %s", trust, out.logs)
			}
		}
		soilDecide(t, soilCase{trust: "trusted", trigger: 30 * soilDay, flag: flag, readings: soilDry}).waters(t, "far future, trusted")
	}
	soilDecide(t, soilCase{trigger: 30 * soilDay, readings: []soilReading{{-time.Minute, 20}}}).refused(t, "wet", "clock_behind_last_watering")
}

// Point 5: a watering on the same UTC day holds, before or after the corrected
// clock, whether or not that clock is confirmed.
func TestDailySoilClockNeverWatersTwiceOnAUTCDay(t *testing.T) {
	const held = "clock_jump_backward_suppressed"
	for _, trust := range []string{"trusted", "no marker"} {
		for _, trigger := range []time.Duration{-5 * time.Minute, 0, 5 * time.Second, 5001 * time.Millisecond, 15 * time.Second, 17 * time.Hour} {
			out := soilDecide(t, soilCase{trust: trust, trigger: trigger, readings: soilDry})
			out.skips(t, fmt.Sprint(trust, " ", trigger), held)
			if strings.Contains(out.logs, "ignored") {
				t.Errorf("%s %s: %s", trust, trigger, out.logs)
			}
		}
		soilDecide(t, soilCase{trust: trust, trigger: -11 * time.Hour, flag: true, readings: soilDry}).skips(t, "12-hour rule", "zone_change_recent_watering")
		for _, trigger := range []any{-soilDay, "not-a-date", nil} {
			soilDecide(t, soilCase{trust: trust, trigger: trigger, readings: soilDry}).waters(t, fmt.Sprint(trust, " ", trigger))
		}
	}
	soilDecide(t, soilCase{trust: "trusted", trigger: 15 * time.Second, readings: []soilReading{{soilDay, 50}, soilDry[0]}}).skips(t, "beside a future reading", held)
	// The first check after a zone change has its own rule for past times.
	soilDecide(t, soilCase{trust: "trusted", trigger: 5001 * time.Millisecond, flag: true, readings: soilDry}).waters(t, "flagged, trusted")
	soilDecide(t, soilCase{trigger: 5001 * time.Millisecond, flag: true, readings: soilDry}).refused(t, "flagged", "clock_behind_last_watering")
}

func TestDailySoilClockCorrectedDuringTheQuery(t *testing.T) {
	step := func(wall, up time.Duration) func(*soilTestClock) {
		return func(c *soilTestClock) { c.wall, c.up = c.wall.Add(wall), c.up+up }
	}
	// Time that passes for both clocks is not a correction. The watering stamp
	// and event timestamp carry the post-query decision time, not the query time.
	base := dailyInstant(soilNow)
	for _, d := range []time.Duration{time.Millisecond, 5001 * time.Millisecond, 10 * time.Minute} {
		out := soilDecide(t, soilCase{readings: []soilReading{{-time.Hour, 50}}, during: step(d, d)})
		out.waters(t, "slow query "+d.String())
		wantStamp := valveISO(base.Add(d))
		if out.after != wantStamp+" "+wantStamp || out.payload.Get("timestamp").MustString() != wantStamp {
			t.Errorf("slow query %s: schedule=%q payload.timestamp=%q, want %q", d, out.after, out.payload.Get("timestamp").MustString(), wantStamp)
		}
	}
	for _, d := range []time.Duration{5 * time.Second, -5 * time.Second} {
		out := soilDecide(t, soilCase{readings: soilDry, during: step(d+100*time.Millisecond, 100*time.Millisecond)})
		out.waters(t, d.String())
		wantStamp := valveISO(base.Add(d + 100*time.Millisecond))
		if out.after != wantStamp+" "+wantStamp || out.payload.Get("timestamp").MustString() != wantStamp {
			t.Errorf("within tolerance %s: schedule=%q payload.timestamp=%q, want %q", d, out.after, out.payload.Get("timestamp").MustString(), wantStamp)
		}
	}
	// A small setback within tolerance across UTC midnight must use the
	// post-query decision date so it cannot authorize a second watering on the
	// same UTC date.
	setback := soilDecide(t, soilCase{
		now:      "2026-07-02T00:00:01.000Z",
		trigger:  "2026-07-01T00:00:01.000Z",
		readings: soilDry,
		during:   step(-2900*time.Millisecond, 100*time.Millisecond), // -3 s drift -> 2026-07-01T23:59:58.100Z
	})
	setback.skips(t, "setback across UTC midnight within tolerance", "clock_jump_backward_suppressed")
	if got := setback.payload.Get("timestamp").MustString(); got != "2026-07-01T23:59:58.100Z" {
		t.Errorf("setback timestamp = %q, want 2026-07-01T23:59:58.100Z", got)
	}
	// Conversely, a steady slow query crossing UTC midnight sees the new UTC
	// date at decision time and stamps that post-query instant.
	crossing := soilDecide(t, soilCase{
		now:      "2026-07-01T23:59:50.000Z",
		trigger:  "2026-07-01T06:00:00.000Z",
		readings: soilDry,
		during:   step(20*time.Second, 20*time.Second), // steady -> 2026-07-02T00:00:10.000Z
	})
	crossing.waters(t, "steady slow query crossing UTC midnight")
	const wantCross = "2026-07-02T00:00:10.000Z"
	if crossing.after != wantCross+" "+wantCross || crossing.payload.Get("timestamp").MustString() != wantCross {
		t.Errorf("midnight crossing: schedule=%q payload.timestamp=%q, want %q", crossing.after, crossing.payload.Get("timestamp").MustString(), wantCross)
	}
	for _, trust := range []string{"trusted", "no marker"} {
		for _, d := range []time.Duration{5001 * time.Millisecond, -5001 * time.Millisecond, soilDay, -soilDay} {
			soilDecide(t, soilCase{trust: trust, readings: soilDry, during: step(d+100*time.Millisecond, 100*time.Millisecond)}).
				refused(t, trust+" "+d.String(), "clock_corrected_during_check")
		}
	}
	soilDecide(t, soilCase{during: step(soilDay, 0)}).refused(t, "no readings", "clock_corrected_during_check")
}

// The window bounds recorded_at as text, so the times themselves are checked.
func TestDailySoilClockUnusableReadingTimes(t *testing.T) {
	for _, at := range []string{"2026-07-01T05:50", "2026-07-01T05:50:00", "2026-07-01T05:50:00.000+00:00", "2026-07-01T05:50:00.000+02:00", "2026-07-01T05:xx:00.000Z"} {
		out := soilDecide(t, soilCase{arrange: func(t *testing.T, b *backend, _ time.Time) {
			dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,50)", soilProbe, at)
		}})
		out.refused(t, at, "soil_data_time_invalid")
	}
}

func TestDailySoilClockExcludedSourcesAreNoEvidence(t *testing.T) {
	chameleon := func(column string, link bool, kpa float64, watermark bool) func(*testing.T, *backend, time.Time) {
		return func(t *testing.T, b *backend, now time.Time) {
			at := valveISO(now.Add(soilDay))
			dailyExec(t, b, "INSERT INTO device_data(id,deveui,recorded_at,swt_1) VALUES(7001,?,?,?)", soilChameleon, at, kpa)
			dailyExec(t, b, `INSERT INTO chameleon_readings(id,deveui,recorded_at,i2c_missing,timeout,data_invalid,ch1_open) VALUES(7002,?,?,0,0,0,0)`, soilChameleon, at)
			if column != "" {
				dailyExec(t, b, "UPDATE chameleon_readings SET "+column+"=1 WHERE id=7002")
			}
			if link {
				dailyExec(t, b, "INSERT INTO chameleon_reading_links(chameleon_reading_id,device_data_id) VALUES(7002,7001)")
			}
			if watermark {
				dailyExec(t, b, `INSERT INTO watermark_readings(deveui,recorded_at,device_data_id,payload_hex,frame_status,conversion_version)
					VALUES(?,?,7001,'00','accepted','test')`, soilChameleon, at)
			}
		}
	}
	probe := func(kpa any) func(*testing.T, *backend, time.Time) {
		return func(t *testing.T, b *backend, now time.Time) {
			dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?)", soilProbe, valveISO(now.Add(soilDay)), kpa)
		}
	}
	for name, arrange := range map[string]func(*testing.T, *backend, time.Time){
		"i2c": chameleon("i2c_missing", true, 50, false), "timeout": chameleon("timeout", true, 50, false),
		"invalid": chameleon("data_invalid", true, 50, false), "open": chameleon("ch1_open", true, 50, false),
		"unlinked": chameleon("", false, 50, false), "out of range": chameleon("", true, 301, false),
		"watermark": chameleon("", true, 50, true), "null": probe(nil), "negative": probe(-1),
	} {
		soilDecide(t, soilCase{readings: soilDry, arrange: arrange}).waters(t, name)
	}
	soilDecide(t, soilCase{readings: soilDry, arrange: chameleon("", true, 50, false)}).refused(t, "control", "clock_behind_soil_data")

	// The bound follows the selected channel.
	other := func(t *testing.T, b *backend, now time.Time) {
		dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_2) VALUES(?,?,60)", soilProbe, valveISO(now.Add(soilDay)))
	}
	soilDecide(t, soilCase{metric: "SWT_1", readings: soilDry, arrange: other}).waters(t, "SWT_1")
	soilDecide(t, soilCase{metric: "SWT_2", readings: soilDry, arrange: other}).refused(t, "SWT_2", "clock_behind_soil_data")
	soilDecide(t, soilCase{metric: "SWT_AVG", readings: soilDry, arrange: other}).refused(t, "SWT_AVG", "clock_behind_soil_data")
}

// DENDRO gets the timer correction only.
func TestDailySoilClockLeavesDendroAlone(t *testing.T) {
	recommend := func(t *testing.T, b *backend, now time.Time) {
		dailyExec(t, b, "INSERT INTO zone_daily_recommendations(zone_id,date,irrigation_action,computed_at) VALUES(1,'2026-07-01','maintain',?)", valveISO(now))
		dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,50)", soilProbe, valveISO(now.Add(soilDay)))
	}
	for _, tc := range []soilCase{{}, {trigger: 30 * soilDay}, {during: func(c *soilTestClock) { c.wall = c.wall.Add(time.Minute) }}} {
		tc.metric, tc.arrange = "DENDRO", recommend
		if out := soilDecide(t, tc); out.reason != "scheduler_dendro" {
			t.Errorf("%s %s, want scheduler_dendro", out.action, out.reason)
		}
	}
	soilDecide(t, soilCase{metric: "DENDRO", arrange: recommend, trigger: 5001 * time.Millisecond}).skips(t, "same day", "clock_jump_backward_suppressed")
}
