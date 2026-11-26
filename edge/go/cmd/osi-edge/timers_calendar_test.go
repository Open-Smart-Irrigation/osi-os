package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"osi-edge/internal/jsdate"
)

// fakeCalendarClock is one controlled clock with a monotonic part and a wall
// offset, as in the Node side of the differential (node-main.js): AfterFunc
// counts monotonic time, Now reads monotonic time plus the wall offset, and a
// clock step changes only the offset.
type fakeCalendarClock struct {
	mono, off time.Duration
	seq       int
	pending   []*fakeCalendarTimer
}

type fakeCalendarTimer struct {
	at time.Duration
	id int
	f  func()
}

func (c *fakeCalendarClock) Now() time.Time {
	return time.Unix(0, 0).UTC().Add(c.mono + c.off)
}

func (c *fakeCalendarClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.seq++
	t := &fakeCalendarTimer{at: c.mono + max(d, 0), id: c.seq, f: f}
	c.pending = append(c.pending, t)
	return func() bool {
		i := slices.Index(c.pending, t)
		if i < 0 {
			return false
		}
		c.pending = slices.Delete(c.pending, i, i+1)
		return true
	}
}

func (c *fakeCalendarClock) advanceTo(target time.Duration) {
	for {
		sort.SliceStable(c.pending, func(i, j int) bool {
			a, b := c.pending[i], c.pending[j]
			return a.at < b.at || a.at == b.at && a.id < b.id
		})
		if len(c.pending) == 0 || c.pending[0].at > target {
			c.mono = target
			return
		}
		t := c.pending[0]
		c.pending = c.pending[1:]
		c.mono = t.at
		t.f()
	}
}

type cronHistory struct {
	Name   string   `json:"name"`
	Events [][3]any `json:"events"`
	Runs   [][3]any `json:"runs"`
}

type cronRun struct {
	job        string
	mono, wall int64 // milliseconds
}

func (r cronRun) String() string {
	return fmt.Sprintf("%s@%.3fs/%s", r.job, float64(r.mono)/1000, time.UnixMilli(r.wall).UTC().Format("2006-01-02T15:04:05.000"))
}

// Node-RED job names (node-main.js) of the Go calendar timer names.
var cronJobOfTimer = map[string]string{
	"daily-schedule-0600":        "scheduler",
	"dendro-daily-inject":        "dendro",
	"outbox-retention-tick":      "outbox-retention",
	"gateway-health-rollup-tick": "gateway-health-rollup",
	"history-rollups-schedule":   "history-rollups",
}

const cronSimulatedSpan = 6 * 24 * time.Hour

// simulateCalendar replays one clock history through startCalendarSchedule.
// Every occurrence takes tick of monotonic time before its done callback
// runs, so a clock step can land inside a running occurrence.
func simulateCalendar(t *testing.T, events [][3]any, loc *time.Location, tick time.Duration) []cronRun {
	t.Helper()
	clock := &fakeCalendarClock{}
	var runs []cronRun
	fire := func(name string, done func()) {
		job, ok := cronJobOfTimer[name]
		if !ok {
			job = name
		}
		runs = append(runs, cronRun{job, clock.mono.Milliseconds(), clock.Now().UnixMilli()})
		if tick > 0 {
			clock.AfterFunc(tick, done)
		} else {
			done()
		}
	}
	// node-main.js sorts the events by uptime (Array.prototype.sort is stable).
	events = slices.Clone(events)
	sort.SliceStable(events, func(i, j int) bool { return cronMillis(t, events[i][1]) < cronMillis(t, events[j][1]) })
	var stop func()
	for _, e := range events {
		up := cronMillis(t, e[1])
		value := cronMillis(t, e[2])
		clock.advanceTo(time.Duration(up) * time.Millisecond)
		switch e[0] {
		case "boot":
			// A fresh process: nothing of the earlier scheduler survives.
			if stop != nil {
				stop()
			}
			clock.pending = nil
			clock.off = time.Duration(value)*time.Millisecond - clock.mono
			stop = startCalendarSchedule(clock, loc, fire)
		case "step":
			clock.off = time.Duration(value)*time.Millisecond - clock.mono
		default:
			t.Fatalf("unknown event %v", e)
		}
	}
	clock.advanceTo(cronSimulatedSpan)
	if stop != nil {
		stop()
	}
	return runs
}

func nodeCronRuns(t *testing.T, h cronHistory, keep func(string) bool) []cronRun {
	t.Helper()
	var out []cronRun
	for _, r := range h.Runs {
		job, _ := r[0].(string)
		if keep(job) {
			out = append(out, cronRun{job, cronMillis(t, r[1]), cronMillis(t, r[2])})
		}
	}
	return out
}

// cronMillis reads an integer millisecond count from the Node-side JSON.
func cronMillis(t *testing.T, v any) int64 {
	t.Helper()
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("not a number: %v", v)
	}
	ms, err := n.Int64()
	if err != nil {
		t.Fatalf("not an integer millisecond count: %v", v)
	}
	return ms
}

func loadCronHistories(t *testing.T, file string) (string, []cronHistory) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		TZ        string        `json:"tz"`
		Histories []cronHistory `json:"histories"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		t.Fatal(err)
	}
	return data.TZ, data.Histories
}

func cronHistoryFiles(t *testing.T) []string {
	t.Helper()
	// OSI_CRON_DIFF_DIR points at the full Node-side run (all generator
	// histories); the committed testdata holds the named histories and the
	// first 12 of each generator set.
	dir := os.Getenv("OSI_CRON_DIFF_DIR")
	if dir == "" {
		dir = filepath.Join("testdata", "cron-shared-timer")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no cron histories in %s: %v", dir, err)
	}
	return files
}

func compareCronRuns(t *testing.T, zone, name string, got, want []cronRun) bool {
	t.Helper()
	if slices.Equal(got, want) {
		return true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s / %s:\n  Node-RED:", zone, name)
	for _, r := range want {
		b.WriteString(" " + r.String())
	}
	b.WriteString("\n  Go:      ")
	for _, r := range got {
		b.WriteString(" " + r.String())
	}
	t.Error(b.String())
	return false
}

func withProcessZone(t *testing.T, loc *time.Location) {
	t.Helper()
	before := jsdate.ConfiguredProcessZone()
	jsdate.SetProcessZone(loc)
	t.Cleanup(func() { jsdate.SetProcessZone(before) })
}

// Node-RED main runs its five crontab injects on one shared cronosjs timer:
// a wake dispatches every overdue task, and dendro's task, created 30 s after
// the flows start, dispatches the overdue ones when it starts. The 06:00
// daily schedule is the one of the five that Go ports; it must fire at the
// same monotonic and wall instants as on Node-RED, also when an occurrence
// is still running when the clock steps.
func TestDailyScheduleMatchesNodeRedSharedCronTimer(t *testing.T) {
	for _, file := range cronHistoryFiles(t) {
		zone, histories := loadCronHistories(t, file)
		loc := dailyNamedLocation(zone)
		withProcessZone(t, loc)
		bad := 0
		for _, h := range histories {
			want := nodeCronRuns(t, h, func(job string) bool { return job == "scheduler" })
			got := simulateCalendar(t, h.Events, loc, 2*time.Minute)
			got = slices.DeleteFunc(got, func(r cronRun) bool { return r.job != "scheduler" })
			if !compareCronRuns(t, zone, h.Name, got, want) {
				bad++
			}
		}
		t.Logf("%s: %d histories, %d differ", zone, len(histories), bad)
	}
}

// All five crontab tasks, the four Go keeps only as wake sources included,
// run in the same order at the same instants as on Node-RED: every batch
// wake, every start pass and dendro's once-run.
func TestNodeRedCronWakeSourcesMatchSharedCronTimer(t *testing.T) {
	for _, file := range cronHistoryFiles(t) {
		zone, histories := loadCronHistories(t, file)
		loc := dailyNamedLocation(zone)
		withProcessZone(t, loc)
		bad := 0
		for _, h := range histories {
			want := nodeCronRuns(t, h, func(string) bool { return true })
			got := simulateCalendar(t, h.Events, loc, 0)
			if !compareCronRuns(t, zone, h.Name, got, want) {
				bad++
			}
		}
		t.Logf("%s: %d histories, %d differ", zone, len(histories), bad)
	}
}

// The 06:00 cron Go runs is the timer it registers, not a wake source.
func TestNodeRedCronsPortOnlyTheDailySchedule(t *testing.T) {
	var ported []string
	for _, cron := range nodeRedCrons {
		if timer, ok := timers[cron.name]; ok {
			if timer.next == nil {
				t.Errorf("%s is registered without a calendar", cron.name)
			}
			ported = append(ported, cron.name)
		}
	}
	if !slices.Equal(ported, []string{"daily-schedule-0600"}) {
		t.Fatalf("ported crons = %v", ported)
	}
	for name, timer := range timers {
		if timer.next != nil && !slices.ContainsFunc(nodeRedCrons, func(c nodeRedCron) bool { return c.name == name }) {
			t.Errorf("calendar timer %s is not a Node-RED crontab inject", name)
		}
	}
}

// cronosDailyNext against CronosExpression.nextDate of the real cronosjs
// 1.7.1 (the spike's runs/cron-shared-timer/node/next-vectors.js): every
// 10 minutes for two days around each DST transition of 2026, and around
// each transition and cron time to the second. OSI_CRON_NEXT_DIR points at
// other vector sets (the year sweep). A POSIX rule in /etc/TZ must give the
// same dates as the named zone Node-RED's ICU maps it to (F-TZ-1).
func TestCronosDailyNextMatchesCronosjs(t *testing.T) {
	dir := os.Getenv("OSI_CRON_NEXT_DIR")
	if dir == "" {
		dir = filepath.Join("testdata", "cron-next")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) == 0 {
		t.Fatalf("no vectors in %s", dir)
	}
	posix := map[string]string{
		"Europe/Brussels":     "CET-1CEST,M3.5.0,M10.5.0/3",
		"America/Los_Angeles": "PST8PDT,M3.2.0,M11.1.0",
	}
	exprs := []struct{ hour, minute int }{{6, 0}, {8, 0}, {2, 0}, {2, 10}}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			TZ          string     `json:"tz"`
			Expressions []string   `json:"expressions"`
			Rows        [][]*int64 `json:"rows"`
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		zones := []string{data.TZ}
		if rule, ok := posix[data.TZ]; ok {
			zones = append(zones, rule)
		}
		for _, zone := range zones {
			loc := dailyNamedLocation(zone)
			bad := 0
			for _, row := range data.Rows {
				after := time.UnixMilli(*row[0]).UTC()
				for i, e := range exprs {
					got := cronosDailyNext(after, loc, e.hour, e.minute)
					if e.hour == 6 {
						if daily := nextDailyScheduleIn(after, loc); !daily.Equal(got) {
							t.Errorf("%s after %s: nextDailyScheduleIn %s, cronosDailyNext %s", zone, after.Format(time.RFC3339Nano), daily, got)
						}
					}
					want := time.UnixMilli(*row[i+1]).UTC()
					if !got.Equal(want) {
						if bad < 10 {
							t.Errorf("%s %q after %s: got %s, cronosjs %s", zone, data.Expressions[i], after.Format(time.RFC3339Nano), got.UTC().Format(time.RFC3339), want.Format(time.RFC3339))
						}
						bad++
					}
				}
			}
			t.Logf("%s (%s): %d instants x %d expressions, %d differ", zone, filepath.Base(file), len(data.Rows), len(exprs), bad)
		}
	}
}

// The production wiring: startTimers runs the shared scheduler on the system
// clock, a ported cron's occurrence runs its registered tick, a wake source
// runs nothing, and stop waits for a running tick.
func TestCalendarTimersRunRegisteredTickOnSystemClock(t *testing.T) {
	const name = "test-calendar-system-clock"
	target := time.Now().Add(50 * time.Millisecond)
	ran := make(chan struct{}, 4)
	release := make(chan struct{})
	var finished atomic.Bool
	registerCalendarTimer(name, func(now time.Time) time.Time {
		if now.Before(target) {
			return target
		}
		return now.Add(time.Hour)
	}, func(_ *backend, _ context.Context) error {
		ran <- struct{}{}
		<-release
		finished.Store(true)
		return nil
	})
	saved := nodeRedCrons
	nodeRedCrons = []nodeRedCron{{name: name}, {name: "test-wake-source", hour: 2}}
	t.Cleanup(func() {
		nodeRedCrons = saved
		delete(timers, name)
	})
	stop := (&backend{}).startTimers(context.Background())
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		stop()
		t.Fatal("calendar tick did not run on the system clock")
	}
	if time.Now().Before(target) {
		t.Fatal("calendar tick ran before its occurrence")
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while the tick was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	if !finished.Load() {
		t.Fatal("stop returned before the tick finished")
	}
	select {
	case <-ran:
		t.Fatal("calendar tick ran twice for one occurrence")
	default:
	}
}
