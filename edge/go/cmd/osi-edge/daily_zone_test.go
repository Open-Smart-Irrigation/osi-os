package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"osi-edge/internal/jsvalue"
)

// F-TZ-1: the instants are those of scripts/lib/tz1-t4-rows.js and
// scripts/test-tz1-s1-changeover.js at e1274a8c.

func dailyInstant(s string) time.Time {
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return at
}

// dailyFarm is a farm database with the saved zone and the stored row; "" is
// absent.
func dailyFarm(t *testing.T, saved, row string) *backend {
	t.Helper()
	db, err := openDB(copySeed(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	b := &backend{db: db}
	dailyExec(t, b, "DELETE FROM app_settings WHERE key IN ('gateway_timezone','daily_irrigation_tick')")
	if saved != "" {
		dailyExec(t, b, "INSERT INTO app_settings(key,value) VALUES ('gateway_timezone',?)", saved)
	}
	if row != "" {
		dailyExec(t, b, "INSERT INTO app_settings(key,value) VALUES ('daily_irrigation_tick',?)", row)
	}
	return b
}

func dailyExec(t *testing.T, b *backend, query string, args ...any) {
	t.Helper()
	if _, err := b.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func dailyStoredRow(t *testing.T, b *backend) string {
	t.Helper()
	var row string
	if err := b.db.QueryRowContext(t.Context(), "SELECT COALESCE((SELECT value FROM app_settings WHERE key='daily_irrigation_tick'),'')").Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

type dailyRun struct {
	at   string
	flag bool
}

// dailyLoop runs the shared calendar loop with c's 06:00 task on virtual
// time. to advances the wall clock and returns every delivery so far.
func dailyLoop(t *testing.T, c *dailyZone, start string) (to func(string) []dailyRun) {
	t.Helper()
	clock := newVirtualLoopClock(nil)
	clock.step(time.Duration(dailyInstant(start).UnixNano()))
	var runs []dailyRun
	stop := startCalendarLoopDelivering(context.Background(), clock, dailyScheduleLocation(), c.crons(),
		func(name string) {
			if name == dailyCronName {
				c.fire()
			}
		},
		func(name string) {
			if name == dailyCronName {
				runs = append(runs, dailyRun{clock.Now().UTC().Format(time.RFC3339), c.flagged()})
			}
		})
	t.Cleanup(stop)
	return func(until string) []dailyRun {
		clock.advanceTo(clock.Mono() + dailyInstant(until).Sub(clock.Now()))
		return slices.Clone(runs)
	}
}

func dailyArm(t *testing.T, b *backend, base string) *dailyZone {
	t.Helper()
	c := newDailyZone()
	if !b.armDailyCheck(t.Context(), c, dailyInstant(base), func() bool { t.Fatal("unexpected read retry"); return false }) {
		t.Fatal("not armed")
	}
	return c
}

func TestDailyGatewayZoneChangeover(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, tc := range []struct{ name, old, zone, a, b, n string }{
		{"utc-zurich", "", "Europe/Zurich", "2026-07-01T06:00:00Z", "2026-07-02T04:00:00Z", "2026-07-03T04:00:00Z"},
		{"zurich-kampala", "Europe/Zurich", "Africa/Kampala", "2026-07-01T04:00:00Z", "2026-07-02T03:00:00Z", "2026-07-03T03:00:00Z"},
		{"kampala-cet-winter", "Africa/Kampala", "CET", "2026-12-01T03:00:00Z", "2026-12-01T05:00:00Z", "2026-12-02T05:00:00Z"},
		{"bangkok-kolkata", "Asia/Bangkok", "Asia/Kolkata", "2026-06-30T23:00:00Z", "2026-07-01T00:30:00Z", "2026-07-02T00:30:00Z"},
		{"kampala-kiritimati", "Africa/Kampala", "Pacific/Kiritimati", "2026-07-01T03:00:00Z", "2026-07-01T16:00:00Z", "2026-07-02T16:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := ""
			if tc.old != "" {
				row = `{"v":1,"zone":"` + tc.old + `","firstAt":null}`
			}
			b := dailyFarm(t, tc.zone, row)
			start := dailyInstant(tc.a).Add(-time.Hour).Format(time.RFC3339)
			c := dailyArm(t, b, start)
			to := dailyLoop(t, c, start)
			got := to(dailyInstant(tc.n).Add(5 * time.Second).Format(time.RFC3339))
			want := []dailyRun{{tc.a, false}, {tc.b, true}, {tc.n, false}}
			if !slices.Equal(got, want) {
				t.Fatalf("runs = %v, want %v", got, want)
			}
			if len(c.changed) != 1 {
				t.Fatal("the change-over did not ask for the row write")
			}
			b.writeDailyTick(t.Context(), c)
			stored := `{"v":1,"zone":"` + tc.zone + `","firstAt":"` + valveISO(dailyInstant(tc.b)) + `"}`
			if row := dailyStoredRow(t, b); row != stored {
				t.Fatalf("row = %s, want %s", row, stored)
			}
		})
	}
}

func TestDailyGatewayNoZoneUsesProcessZone(t *testing.T) {
	withProcessZone(t, dailyNamedLocation("Europe/Zurich"))
	b := dailyFarm(t, "", "")
	c := dailyArm(t, b, "2026-10-23T00:00:00Z")
	got := dailyLoop(t, c, "2026-10-23T00:00:00Z")("2026-10-26T12:00:00Z")
	want := []dailyRun{{"2026-10-23T04:00:00Z", false}, {"2026-10-24T04:00:00Z", false},
		{"2026-10-25T05:00:00Z", false}, {"2026-10-26T05:00:00Z", false}}
	if !slices.Equal(got, want) {
		t.Fatalf("runs = %v, want %v", got, want)
	}
	b.writeDailyTick(t.Context(), c)
	if row := dailyStoredRow(t, b); row != "" {
		t.Fatalf("row = %s, want none", row)
	}
}

func TestDailyGatewayPollKeepsZoneAndRetriesRow(t *testing.T) {
	withProcessZone(t, time.UTC)
	b := dailyFarm(t, "", "")
	c := dailyArm(t, b, "2026-07-01T05:00:00Z")
	to := dailyLoop(t, c, "2026-07-01T05:00:00Z")
	to("2026-07-01T12:00:00Z")
	dailyExec(t, b, "INSERT INTO app_settings(key,value) VALUES ('gateway_timezone','Europe/Zurich')")
	b.pollDailyCheck(t.Context(), c)
	// A rejected zone keeps the one read last.
	dailyExec(t, b, "UPDATE app_settings SET value='Not/AZone' WHERE key='gateway_timezone'")
	b.pollDailyCheck(t.Context(), c)
	// The edit, saved after the first check, waits for one more in the old zone.
	got := to("2026-07-03T04:00:05Z")
	want := []dailyRun{{"2026-07-01T06:00:00Z", false}, {"2026-07-02T06:00:00Z", false}, {"2026-07-03T04:00:00Z", true}}
	if !slices.Equal(got, want) {
		t.Fatalf("runs = %v, want %v", got, want)
	}
	dailyExec(t, b, "ALTER TABLE app_settings RENAME TO app_settings_away")
	b.writeDailyTick(t.Context(), c)
	dailyExec(t, b, "ALTER TABLE app_settings_away RENAME TO app_settings")
	if row := dailyStoredRow(t, b); row != "" {
		t.Fatalf("row = %s after a failed write", row)
	}
	b.pollDailyCheck(t.Context(), c)
	stored := `{"v":1,"zone":"Europe/Zurich","firstAt":"2026-07-03T04:00:00.000Z"}`
	if row := dailyStoredRow(t, b); row != stored {
		t.Fatalf("row = %s, want %s", row, stored)
	}
}

func TestDailyGatewayRestartKeepsStoredZone(t *testing.T) {
	withProcessZone(t, time.UTC)
	b := dailyFarm(t, "Asia/Kolkata", `{"v":1,"zone":"Asia/Kolkata","firstAt":"2026-07-01T00:30:00.000Z"}`)
	c := dailyArm(t, b, "2026-07-01T00:00:00Z")
	got := dailyLoop(t, c, "2026-07-01T00:00:00Z")("2026-07-02T00:30:05Z")
	want := []dailyRun{{"2026-07-01T00:30:00Z", true}, {"2026-07-02T00:30:00Z", false}}
	if !slices.Equal(got, want) {
		t.Fatalf("runs = %v, want %v", got, want)
	}
}

func TestDailyGatewayLateStartup(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, tc := range []struct {
		name, firstAt, base, start, next string
		late, flag                       bool
	}{
		{"missed-first-check", "2026-07-01T00:30:00.000Z", "2026-07-01T00:29:50Z", "2026-07-01T00:30:20Z", "2026-07-02T00:30:00Z", true, true},
		{"missed-later-check", "2026-06-30T00:30:00.000Z", "2026-07-01T00:29:50Z", "2026-07-01T00:30:20Z", "2026-07-02T00:30:00Z", true, false},
		{"exactly-0600", "2026-07-01T00:30:00.000Z", "2026-07-01T00:29:50Z", "2026-07-01T00:30:00Z", "2026-07-02T00:30:00Z", true, true},
		{"in-time", "2026-07-01T00:30:00.000Z", "2026-07-01T00:29:50Z", "2026-07-01T00:29:59Z", "2026-07-01T00:30:00Z", false, false},
		{"began-after", "2026-07-01T00:30:00.000Z", "2026-07-01T00:30:01Z", "2026-07-01T00:30:20Z", "2026-07-02T00:30:00Z", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := dailyFarm(t, "Asia/Kolkata", `{"v":1,"zone":"Asia/Kolkata","firstAt":"`+tc.firstAt+`"}`)
			c := dailyArm(t, b, tc.base)
			next := c.next(dailyInstant(tc.start))
			outcome := c.finishArm(next)
			late := outcome == dailyArmLate
			flag := late && c.flagged()
			if !next.Equal(dailyInstant(tc.next)) || late != tc.late || flag != tc.flag {
				t.Fatalf("finishArm = %s outcome=%d flag=%t", next.UTC().Format(time.RFC3339), outcome, flag)
			}
		})
	}
}

// #890: the clock is corrected after the start has found the missed 06:00 and
// before the late run is sent. finishArm accepts the correction immediately,
// drops the late run, and passes its place as the first check in a new zone on.
func TestDailyGatewayLateRunDroppedByCorrection(t *testing.T) {
	withProcessZone(t, time.UTC)
	b := dailyFarm(t, "Asia/Kolkata", `{"v":1,"zone":"Asia/Kolkata","firstAt":"2026-07-01T00:30:00.000Z"}`)
	clock := newVirtualLoopClock(nil)
	clock.step(time.Duration(dailyInstant("2026-07-01T00:29:50Z").UnixNano()))
	c := newDailyZone()
	c.clock, c.since = clock, readClockPair(clock)
	if !b.armDailyCheck(t.Context(), c, clock.Now(), func() bool { return false }) {
		t.Fatal("not armed")
	}
	clock.mono += 30 * time.Second
	initial := c.next(clock.Now())
	if c.late.IsZero() {
		t.Fatal("the slow start did not miss its check")
	}
	clock.step(time.Duration(dailyInstant("2026-07-01T04:00:00Z").UnixNano()))
	if outcome := c.finishArm(initial); outcome != dailyArmReplaced {
		t.Fatalf("finishArm outcome = %d, want dailyArmReplaced", outcome)
	}
	next := c.next(clock.Now())
	if want := dailyInstant("2026-07-02T00:30:00Z"); !next.Equal(want) || !c.firstAt.Equal(want) || !c.first || !c.pending {
		t.Fatalf("next %s, firstAt %s, first=%t pending=%t", next, c.firstAt, c.first, c.pending)
	}
	if outcome := c.finishArm(next); outcome != dailyArmDone {
		t.Fatalf("finishArm after re-arm = %d, want dailyArmDone", outcome)
	}
}

func TestDailyGatewayUnreadableRowRetries(t *testing.T) {
	withProcessZone(t, time.UTC)
	const row = `{"v":1,"zone":"Europe/Zurich","firstAt":null}`
	for _, tc := range []struct {
		name            string
		readableAfter   int // waits; 0 never
		waits           int
		zone, nextCheck string
	}{
		{"never", 0, 12, "", "2026-07-01T06:00:00Z"},
		{"within-60s", 4, 4, "Europe/Zurich", "2026-07-01T04:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := dailyFarm(t, "Europe/Zurich", row)
			dailyExec(t, b, "ALTER TABLE app_settings RENAME TO app_settings_away")
			c, waits := newDailyZone(), 0
			if !b.armDailyCheck(t.Context(), c, dailyInstant("2026-07-01T00:00:00Z"), func() bool {
				waits++
				if waits == tc.readableAfter {
					dailyExec(t, b, "ALTER TABLE app_settings_away RENAME TO app_settings")
				}
				return true
			}) {
				t.Fatal("not armed")
			}
			next := c.next(dailyInstant("2026-07-01T00:01:00Z"))
			if waits != tc.waits || c.zone != tc.zone || !next.Equal(dailyInstant(tc.nextCheck)) {
				t.Fatalf("waits=%d zone=%q next=%s", waits, c.zone, next.UTC().Format(time.RFC3339))
			}
		})
	}
	t.Run("shutdown", func(t *testing.T) {
		b := dailyFarm(t, "", "")
		dailyExec(t, b, "DROP TABLE app_settings")
		if b.armDailyCheck(t.Context(), newDailyZone(), time.Now(), func() bool { return false }) {
			t.Fatal("armed after shutdown")
		}
	})
}

func TestDailyGatewayTwelveHourRule(t *testing.T) {
	withProcessZone(t, time.UTC)
	const skip, date = "zone_change_recent_watering", "clock_jump_backward_suppressed"
	now := dailyInstant("2026-07-01T04:00:00Z")
	later := dailyInstant("2026-07-01T16:00:00Z")
	p := jsvalue.Property
	for _, metric := range []string{"SWT_1", "DENDRO"} {
		reading := jsvalue.Obj(p("mean_kpa", jsvalue.Num(50)), p("n_points", jsvalue.Num(1)),
			p("irrigation_action", jsvalue.Str("maintain")), p("computed_at", jsvalue.Str(valveISO(now))),
			p("analytics_computed_at", jsvalue.Str(valveISO(now))))
		decide := func(last jsvalue.Value, at time.Time, zoneChange bool) dailyDecision {
			zone := jsvalue.Obj(p("zone_id", jsvalue.Num(2)), p("trigger_metric", jsvalue.Str(metric)),
				p("threshold_kpa", jsvalue.Num(30)), p("duration_minutes", jsvalue.Num(20)),
				p("valve_deveui", jsvalue.Str("A840410000000001")), p("last_triggered_at", last))
			return decideDailyZone(zone, reading, metric, at, zoneChange)
		}
		text := func(at time.Time) jsvalue.Value { return jsvalue.Str(valveISO(at)) }
		for _, age := range []time.Duration{0, 12*time.Hour - time.Millisecond} {
			d := decide(text(now.Add(-age)), now, true)
			if d.action != "SKIP" || d.reason != skip || d.payload.Get("reason").MustString() != skip ||
				d.payload.Get("last_triggered_at").MustString() != valveISO(now.Add(-age)) {
				t.Errorf("%s age %v: %s %s %s", metric, age, d.action, d.reason, valveJSON(d.payload))
			}
			if hours := d.payload.Get("hours_since_last_triggered").Num; age > 0 && hours != 11.9 {
				t.Errorf("%s hours = %g", metric, hours)
			}
		}
		for _, last := range []jsvalue.Value{text(now.Add(-12 * time.Hour)), text(now.Add(-48 * time.Hour)),
			text(now.Add(time.Millisecond)), text(now.Add(48 * time.Hour)), jsvalue.Str("not-a-date"), jsvalue.Str(""), jsvalue.Nil()} {
			if d := decide(last, now, true); d.action != "IRRIGATE" {
				t.Errorf("%s last %s: %s %s", metric, valveJSON(last), d.action, d.reason)
			}
		}
		// Same UTC date, 13 h old: the date rule skips, the 12-hour rule waters.
		if d := decide(text(later.Add(-13*time.Hour)), later, false); d.reason != date {
			t.Errorf("%s unflagged same date: %s", metric, d.reason)
		}
		if d := decide(text(later.Add(-13*time.Hour)), later, true); d.action != "IRRIGATE" {
			t.Errorf("%s flagged same date: %s", metric, d.reason)
		}
		// Other UTC date, 5 h old: unflagged waters.
		if d := decide(text(now.Add(-5*time.Hour)), now, false); d.action != "IRRIGATE" {
			t.Errorf("%s unflagged other date: %s", metric, d.reason)
		}
	}
}

// The flag reaches the event the registered tick writes.
func TestDailyGatewayTickCarriesFlag(t *testing.T) {
	b := dailyFarm(t, "", "")
	for _, query := range []string{
		`INSERT INTO users(id,username,password_hash,user_uuid,created_at,role) VALUES(901,'tz-user','h','tz-actor','2026-01-01','researcher')`,
		`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(902,'Zone',901,'tz-zone','0016C001F1000001')`,
		`INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
			VALUES(902,'SWT_1',30,20,1,'fixed',1,'2026-01-01T00:00:00.000Z')`,
		`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
			('A840410000000001','Valve','STREGA_VALVE',901,902,'2026-01-01','2026-01-01'),
			('A840410000000002','Probe','KIWI_SENSOR',901,902,'2026-01-01','2026-01-01')`,
	} {
		dailyExec(t, b, query)
	}
	for _, tc := range []struct {
		flag   bool
		reason string
	}{{true, "zone_change_recent_watering"}, {false, "clock_jump_backward_suppressed"}} {
		now := valveISO(time.Now())
		dailyExec(t, b, "UPDATE irrigation_schedules SET last_triggered_at=? WHERE irrigation_zone_id=902", now)
		dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A840410000000002',?,50)", now)
		if err := b.tick(dailyMessage(t.Context(), tc.flag), dailyCronName); err != nil {
			t.Fatal(err)
		}
		var reason string
		if err := b.db.QueryRowContext(t.Context(), "SELECT reason FROM irrigation_events WHERE irrigation_zone_id=902 ORDER BY id DESC LIMIT 1").Scan(&reason); err != nil {
			t.Fatal(err)
		}
		if reason != tc.reason {
			t.Errorf("flag %t: reason %s, want %s", tc.flag, reason, tc.reason)
		}
	}
}
