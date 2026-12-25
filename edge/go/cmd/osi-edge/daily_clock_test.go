package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// #890: the 06:00 check when the gateway clock is corrected. The cases are
// those of scripts/test-tz1-s1-clock.js at 1f57b58c, on the real arm, the real
// calendar loop and a virtual clock whose wall time and uptime move apart:
// set corrects the clock, stall is a process that was held up.

const dailyCorrectedLog = "F-TZ-1: gateway clock corrected by "

// dailyLogs is a log destination that a test reads while others write.
type dailyLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *dailyLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *dailyLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureDailyLogs(t *testing.T) *dailyLogs {
	t.Helper()
	logs, saved := &dailyLogs{}, log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(saved) })
	return logs
}

func dailyEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func waitDailyClockClosed(ch <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func TestDailyClockWaitClosedBounded(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	if !waitDailyClockClosed(closed, 20*time.Second) {
		t.Fatal("closed channel returned false")
	}
	open := make(chan struct{})
	if waitDailyClockClosed(open, 10*time.Millisecond) {
		t.Fatal("open channel returned true")
	}
}

type dailyClockRig struct {
	t      *testing.T
	b      *backend
	c      *dailyZone
	clock  *virtualLoopClock
	logs   *dailyLogs
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	runs    []dailyRun
	sibling int
}

// newDailyClockRig is a farm at wall time start; arm starts its timer. A
// second 06:00 cron stands for the other tasks on the shared timer.
func newDailyClockRig(t *testing.T, saved, row, start string) *dailyClockRig {
	t.Helper()
	r := &dailyClockRig{t: t, b: dailyFarm(t, saved, row), clock: newVirtualLoopClock(nil), logs: captureDailyLogs(t)}
	r.set(start)
	r.b.calendarClock = r.clock
	return r
}

// begin runs the production arm and its loop without waiting for either.
func (r *dailyClockRig) begin() {
	ctx, cancel := context.WithCancel(context.Background())
	r.c, r.cancel, r.done = newDailyZone(), cancel, make(chan struct{})
	c := r.c
	record := func(flag bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.runs = append(r.runs, dailyRun{valveISO(r.clock.Now()), flag})
	}
	start := func(crons []nodeRedCron) func() {
		return startCalendarLoopDelivering(ctx, r.b.calendarClock, dailyScheduleLocation(),
			append(crons, nodeRedCron{name: "test-sibling", hour: 6}),
			func(name string) {
				if name == dailyCronName {
					c.fire()
				}
			},
			func(name string) {
				switch name {
				case dailyCronName:
					record(c.flagged())
				case "test-sibling":
					r.mu.Lock()
					r.sibling++
					r.mu.Unlock()
				}
			})
	}
	go func() {
		defer close(r.done)
		r.b.runDailyCheck(ctx, c, start)
	}()
	r.t.Cleanup(r.stop)
}

func (r *dailyClockRig) stop() {
	r.cancel()
	<-r.done
}

// armed waits until the loop sleeps and the arm has decided on a late run.
func (r *dailyClockRig) armed() {
	r.t.Helper()
	r.clock.waitIdle()
	dailyEventually(r.t, "the armed line", func() bool { return strings.Contains(r.logs.String(), "F-TZ-1: armed") })
}

func (r *dailyClockRig) arm() { r.t.Helper(); r.begin(); r.armed() }

func (r *dailyClockRig) advance(d time.Duration) { r.clock.advanceTo(r.clock.Mono() + d) }
func (r *dailyClockRig) poll()                   { r.advance(time.Minute) }
func (r *dailyClockRig) to(at string)            { r.advance(dailyInstant(at).Sub(r.clock.Now())) }
func (r *dailyClockRig) set(at string) {
	r.clock.step(time.Duration(dailyInstant(at).UnixNano()))
}
func (r *dailyClockRig) step(d time.Duration) {
	r.clock.step(time.Duration(r.clock.Now().Add(d).UnixNano()))
}
func (r *dailyClockRig) stall(d time.Duration) {
	r.clock.mu.Lock()
	defer r.clock.mu.Unlock()
	r.clock.mono += d
}

// hold keeps the farm's one connection, so every settings read hangs.
func (r *dailyClockRig) hold() (release func()) {
	r.t.Helper()
	conn, err := r.b.db.Conn(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { conn.Close() }) }
	r.t.Cleanup(release)
	return release
}

// waiting is how many database calls wait behind the held connection.
func (r *dailyClockRig) waiting() int {
	r.b.db.gate.mu.Lock()
	defer r.b.db.gate.mu.Unlock()
	return r.b.db.gate.waiters.Len() - 1
}

// beginHeld starts the arm and returns once its first settings read hangs.
func (r *dailyClockRig) beginHeld() (release func()) {
	r.t.Helper()
	release = r.hold()
	r.begin()
	dailyEventually(r.t, "a hanging read", func() bool { return r.waiting() == 1 })
	return release
}

func (r *dailyClockRig) wantRuns(what string, want ...dailyRun) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.runs, want) {
		r.t.Errorf("%s: runs = %v, want %v", what, r.runs, want)
	}
}

func (r *dailyClockRig) wantCorrections(want int) {
	r.t.Helper()
	if got := strings.Count(r.logs.String(), dailyCorrectedLog); got != want {
		r.t.Errorf("%d corrections logged, want %d", got, want)
	}
}

func (r *dailyClockRig) wantNext(want string) {
	r.t.Helper()
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	if got := valveISO(r.c.at); got != want {
		r.t.Errorf("next check %s, want %s", got, want)
	}
}

func dailyAt(at string) dailyRun { return dailyRun{at: at} }

const (
	dailyDay1 = "2026-07-01T06:00:00.000Z"
	dailyDay2 = "2026-07-02T06:00:00.000Z"
	dailyDay3 = "2026-07-03T06:00:00.000Z"
)

// Points 1 and 3: an old boot time, corrected a little later.
func TestDailyClockOldBootTimeCorrected(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, start := range []string{"1970-01-01T00:00:00Z", "2026-06-10T05:55:00Z"} {
		for _, minutes := range []int{1, 10} {
			for _, tc := range []struct{ corrected, next string }{
				{"05:30", dailyDay1}, {"06:00", dailyDay2}, {"09:30", dailyDay2},
			} {
				t.Run(fmt.Sprintf("%s/%dmin/%s", start[:10], minutes, tc.corrected), func(t *testing.T) {
					r := newDailyClockRig(t, "", "", start)
					r.arm()
					r.advance(time.Duration(minutes)*time.Minute - 30*time.Second)
					var want []dailyRun // the old time can pass its own 06:00
					if start[0] == '2' && minutes == 10 {
						want = append(want, dailyAt("2026-06-10T06:00:00.000Z"))
					}
					r.set("2026-07-01T" + tc.corrected + ":00Z")
					r.poll()
					r.wantRuns("the correction runs nothing", want...)
					r.wantCorrections(1)
					r.wantNext(tc.next)
					r.to("2026-07-03T06:00:05Z")
					for _, day := range []string{dailyDay1, dailyDay2, dailyDay3} {
						if day >= tc.next {
							want = append(want, dailyAt(day))
						}
					}
					r.stop()
					r.wantRuns("the next days", want...)
					r.wantCorrections(1)
				})
			}
		}
	}
}

// Point 3: 5000 ms is tolerated, measured from the arm and not from the last
// poll.
func TestDailyClockToleranceIsFiveSeconds(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, sign := range []time.Duration{1, -1} {
		t.Run(fmt.Sprint(int(sign)), func(t *testing.T) {
			r := newDailyClockRig(t, "", "", "2026-07-01T01:00:00Z")
			r.arm()
			r.step(sign * 5 * time.Second)
			r.poll()
			r.poll()
			r.wantCorrections(0)
			r.step(sign * time.Millisecond)
			r.poll()
			r.wantCorrections(1)
			r.step(sign * 5 * time.Second)
			r.poll()
			r.wantCorrections(1)
			r.to("2026-07-01T06:00:05Z")
			r.wantRuns("today", dailyAt(dailyDay1))
		})
	}
}

// Point 3: small steps in one direction add up across polls.
func TestDailyClockSmallStepsAddUp(t *testing.T) {
	withProcessZone(t, time.UTC)
	r := newDailyClockRig(t, "", "", "2026-07-01T05:00:30Z")
	r.arm()
	r.step(3 * time.Second)
	r.poll()
	r.wantCorrections(0)
	r.to("2026-07-01T05:59:40Z")
	r.step(3 * time.Second)
	r.to("2026-07-01T06:00:12Z")
	r.wantRuns("the sum passed 5 s in the last minute")
	r.wantCorrections(1)
	r.wantNext(dailyDay2)
}

// Point 1: a correction while the start reads its settings has no late run. A
// slow start with a steady clock still has one.
func TestDailyClockCorrectedDuringTheStartReads(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, tc := range []struct {
		name, start, corrected string
		stall                  time.Duration
		next                   string
		today                  []dailyRun
	}{
		{"over 06:00", "2026-07-01T05:50:00Z", "2026-07-01T09:30:00Z", 0, dailyDay2, nil},
		{"back before 06:00", "2026-07-01T09:30:00Z", "2026-07-01T05:30:00Z", 0, dailyDay1, []dailyRun{dailyAt(dailyDay1)}},
		{"to just before 06:00", "2026-07-01T01:00:00Z", "2026-07-01T05:59:40Z", 0, dailyDay1, []dailyRun{dailyAt(dailyDay1)}},
		{"steady and slow", "2026-07-01T05:59:50Z", "", 30 * time.Second, dailyDay2, []dailyRun{dailyAt("2026-07-01T06:00:20.000Z")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, "", "", tc.start)
			release := r.beginHeld()
			r.stall(tc.stall)
			corrections := 0
			if tc.corrected != "" {
				r.set(tc.corrected)
				corrections = 1
			}
			release()
			r.armed()
			r.wantNext(tc.next)
			r.to("2026-07-02T06:00:05Z")
			r.stop()
			r.wantRuns("runs", append(tc.today, dailyAt(dailyDay2))...)
			r.wantCorrections(corrections)
		})
	}
}

// steppingClock corrects the clock by 10 s right after one of its reads.
type steppingClock struct {
	*virtualLoopClock
	mu           sync.Mutex
	reads, after int
}

func (c *steppingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.virtualLoopClock.Now()
	if c.reads++; c.reads == c.after {
		c.step(time.Duration(now.Add(10 * time.Second).UnixNano()))
	}
	return now
}

// Point 1: the correction falls between any two clock reads of the start. The
// day's check, due 1 ms later, is never made up.
func TestDailyClockCorrectedInsideTheStart(t *testing.T) {
	withProcessZone(t, time.UTC)
	run := func(t *testing.T, after int) (reads int) {
		r := newDailyClockRig(t, "", "", "2026-07-01T05:59:59.999Z")
		clock := &steppingClock{virtualLoopClock: r.clock, after: after}
		r.b.calendarClock = clock
		r.arm()
		clock.mu.Lock()
		reads = clock.reads
		clock.mu.Unlock()
		if after == 0 {
			return reads
		}
		r.advance(100 * time.Millisecond)
		r.wantRuns("the first day")
		r.wantNext(dailyDay2)
		r.to("2026-07-02T06:00:05Z")
		r.stop()
		r.wantRuns("the second day", dailyAt(dailyDay2))
		r.wantCorrections(1)
		return reads
	}
	reads := run(t, 0)
	if reads < 3 {
		t.Fatalf("the start read the clock %d times", reads)
	}
	for after := 1; after <= reads; after++ {
		t.Run(fmt.Sprintf("after read %d of %d", after, reads), func(t *testing.T) { run(t, after) })
	}
}

// Point 1 (startup interleavings through runDailyCheck): a steady slow start
// misses 06:00 and blocks in the armed log before the late check is validated.
//   - Forward correction during the armed log: no stale late run is delivered,
//     one warning is logged, and the one-shot zone-change flag transfers to
//     tomorrow's 06:00.
//   - Backward correction to 05:59:40 during the armed log: no stale late run
//     is delivered, one warning is logged, the task is replaced immediately
//     with today's 06:00 without waiting for the 60 s poll, and today's valid
//     06:00 fires 20 s later carrying the preserved one-shot zone-change flag.
func TestDailyClockCorrectedDuringArmedLog(t *testing.T) {
	withProcessZone(t, time.UTC)
	const row = `{"v":1,"zone":"UTC","firstAt":"2026-07-01T06:00:00.000Z"}`
	for _, tc := range []struct {
		name      string
		corrected string
		wantNext  string
		wantRow   string
		advanceTo string
		wantRuns  []dailyRun
	}{
		{
			name:      "forward correction drops stale late run and transfers flag",
			corrected: "2026-07-01T09:30:00Z",
			wantNext:  dailyDay2,
			wantRow:   `{"v":1,"zone":"UTC","firstAt":"2026-07-02T06:00:00.000Z"}`,
			advanceTo: "2026-07-03T06:00:05Z",
			wantRuns:  []dailyRun{{dailyDay2, true}, dailyAt("2026-07-03T06:00:00.000Z")},
		},
		{
			name:      "backward correction replaces task immediately for today's 06:00",
			corrected: "2026-07-01T05:59:40Z",
			wantNext:  dailyDay1,
			wantRow:   row,
			advanceTo: "2026-07-01T06:00:05Z", // 25 s only — well before the 60 s watchClock poll
			wantRuns:  []dailyRun{{dailyDay1, true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, "UTC", row, "2026-07-01T05:59:50Z")
			release := r.beginHeld()
			reached := make(chan struct{})
			proceed := make(chan struct{})
			r.c.afterArmedLog = func() {
				close(reached)
				<-proceed
			}
			r.stall(20 * time.Second) // steady slow read finishes at 06:00:10Z -> misses 06:00
			release()
			<-reached
			r.set(tc.corrected)
			close(proceed)
			r.armed()
			r.wantRuns("no stale late run")
			r.wantNext(tc.wantNext)
			r.wantCorrections(1)
			if tc.wantRow != row {
				dailyEventually(t, "transferred firstAt row", func() bool { return dailyStoredRow(t, r.b) == tc.wantRow })
			}
			r.to(tc.advanceTo)
			r.stop()
			r.wantRuns("scheduled runs", tc.wantRuns...)
			r.wantCorrections(1)
		})
	}
}

// Points 1 and 3: found by the check itself, before the next poll. The other
// tasks of the shared timer still run.
func TestDailyClockCorrectedJustBeforeTheCheck(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, step := range []time.Duration{10 * time.Second, -10 * time.Second} {
		t.Run(step.String(), func(t *testing.T) {
			r := newDailyClockRig(t, "", "", "2026-07-01T05:00:30Z")
			r.arm()
			r.to("2026-07-01T05:59:35Z")
			r.step(step)
			r.to("2026-07-01T06:00:12Z")
			r.wantRuns("the check is refused")
			if r.sibling != 1 {
				t.Errorf("the sibling task ran %d times", r.sibling)
			}
			r.wantCorrections(1)
			r.wantNext(dailyDay2)
			r.to("2026-07-02T06:00:05Z")
			r.wantRuns("the next day", dailyAt(dailyDay2))
		})
	}
}

// Point 1's control: a process held up over 06:00 with a steady clock runs
// the check late, once.
func TestDailyClockStalledProcessStillRunsLate(t *testing.T) {
	withProcessZone(t, time.UTC)
	r := newDailyClockRig(t, "", "", "2026-07-01T05:00:30Z")
	r.arm()
	r.to("2026-07-01T05:59:35Z")
	r.stall(10 * time.Minute)
	r.advance(time.Second)
	r.wantRuns("late", dailyAt("2026-07-01T06:09:35.000Z"))
	r.wantCorrections(0)
}

// Point 2 by design: the re-arm is one step on the loop goroutine with the
// zone in memory. It needs no settings read, so a hanging one cannot hold it.
func TestDailyClockRearmsWhileASettingsReadHangs(t *testing.T) {
	withProcessZone(t, time.UTC)
	r := newDailyClockRig(t, "Europe/Zurich", `{"v":1,"zone":"Europe/Zurich","firstAt":null}`, "2026-07-01T01:00:00Z")
	r.arm()
	release := r.hold()
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		r.b.pollDailyCheck(context.Background(), r.c)
	}()
	dailyEventually(t, "a hanging read", func() bool { return r.waiting() == 1 })
	r.set("2026-07-01T03:56:10Z")
	r.poll()
	r.wantCorrections(1)
	r.wantNext("2026-07-01T04:00:00.000Z")
	r.to("2026-07-01T04:00:05Z")
	r.wantRuns("on time, once, with the read still held", dailyAt("2026-07-01T04:00:00.000Z"))
	if n := r.waiting(); n != 1 {
		t.Errorf("%d database calls wait, want only the held poll", n)
	}
	release()
	<-polled
	r.advance(3 * time.Minute)
	r.wantRuns("nothing is made up after the release", dailyAt("2026-07-01T04:00:00.000Z"))
}

// Point 2 by design: there is no state in which the process lives on without
// its check. A fault in the re-arm is a scheduler fault: the process exits
// with status 1, procd starts it again and the new process arms.
func TestDailyClockRearmFaultEndsTheProcess(t *testing.T) {
	withProcessZone(t, time.UTC)
	r := newDailyClockRig(t, "", "", "2026-07-01T01:00:00Z")
	r.arm()
	var exits []int
	calendarExit = func(code int) { exits = append(exits, code); close(r.clock.dead) }
	calendarFaultHook = func(site, task string) {
		if site == "next" && task == dailyCronName {
			panic("injected re-arm fault")
		}
	}
	t.Cleanup(func() { calendarExit, calendarFaultHook = unexpectedCalendarExit, nil })
	r.step(time.Hour)
	r.poll()
	r.stop()
	if !slices.Equal(exits, []int{1}) {
		t.Fatalf("exits = %v, want one with status 1", exits)
	}
	calendarFaultHook = nil

	// The next process.
	r.clock = newVirtualLoopClock(nil)
	r.set("2026-07-01T02:01:05Z")
	r.b.calendarClock = r.clock
	r.arm()
	r.to("2026-07-01T06:00:05Z")
	r.wantRuns("the new process", dailyAt(dailyDay1))
}

// Point 2 by design during startup replacement: if a correction is observed
// after the armed log and the immediate task replacement faults (either in the
// second daily next calculation or when re-arming the shared timer), the fault
// runs outside constructNode's catch, ends the process with status 1 with zero
// stale delivery, and the restarted process arms and runs today's 06:00.
func TestDailyClockStartupReplacementFaultEndsTheProcess(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, tc := range []struct {
		name string
		site string
	}{
		{"second daily next fault", "next"},
		{"shared timer rearm fault", "rearm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, "", "", "2026-07-01T05:59:50Z")
			release := r.beginHeld()
			reached := make(chan struct{})
			proceed := make(chan struct{})
			r.c.afterArmedLog = func() {
				close(reached)
				<-proceed
			}
			r.stall(20 * time.Second) // steady slow reads finish at 06:00:10Z -> late check pending
			release()
			<-reached

			var exits []int
			calendarExit = func(code int) { exits = append(exits, code); close(r.clock.dead) }
			calendarFaultHook = func(site, task string) {
				if site == tc.site && (tc.site != "next" || task == dailyCronName) {
					panic("injected startup replacement fault")
				}
			}
			t.Cleanup(func() { calendarExit, calendarFaultHook = unexpectedCalendarExit, nil })

			r.set("2026-07-01T05:59:40Z")
			close(proceed)
			if !waitDailyClockClosed(r.clock.dead, 20*time.Second) {
				t.Fatal("timed out waiting for scheduler fault exit")
			}
			r.stop()
			if !slices.Equal(exits, []int{1}) {
				t.Fatalf("exits = %v, want [1]", exits)
			}
			r.wantRuns("no stale delivery on fault")
			r.wantCorrections(1)
			calendarFaultHook = nil

			// Simulated procd respawn at the corrected time arms today's 06:00.
			r.clock = newVirtualLoopClock(nil)
			r.set("2026-07-01T05:59:45Z")
			r.b.calendarClock = r.clock
			r.arm()
			r.wantNext(dailyDay1)
			r.to("2026-07-01T06:00:05Z")
			r.stop()
			r.wantRuns("restarted process runs today's 06:00", dailyAt(dailyDay1))
		})
	}
}

// Point 2 by design: stop returns only when the loop goroutine has ended, and
// its clock check is a timer of that loop. A stopped owner cannot re-arm.
func TestDailyClockStoppedOwnerDoesNotRearm(t *testing.T) {
	withProcessZone(t, time.UTC)
	r := newDailyClockRig(t, "", "", "2026-07-01T01:00:00Z")
	r.arm()
	r.stop()
	old := r.c
	r.clock.pending = nil // the stopped loop's sleep
	r.step(time.Hour)
	r.arm()
	r.poll()
	r.wantCorrections(0)
	r.set("2026-07-01T05:30:00Z")
	r.poll()
	r.wantCorrections(1)
	r.to("2026-07-02T06:00:05Z")
	r.wantRuns("the current owner alone", dailyAt(dailyDay1), dailyAt(dailyDay2))
	old.mu.Lock()
	defer old.mu.Unlock()
	if got := valveISO(old.at); got != dailyDay1 {
		t.Errorf("the stopped owner moved to %s", got)
	}
}

// A dropped check leaves a pending zone edit for the next check that runs.
func TestDailyClockKeepsAPendingZoneEdit(t *testing.T) {
	withProcessZone(t, time.UTC)
	const first, second = "2026-07-03T04:00:00.000Z", "2026-07-04T04:00:00.000Z"
	for _, tc := range []struct {
		name, start string
		correct     func(r *dailyClockRig)
	}{
		{"at a poll", "2026-07-01T01:00:00Z", func(r *dailyClockRig) { r.set("2026-07-01T09:30:00Z"); r.poll() }},
		{"at the check", "2026-07-01T05:00:30Z", func(r *dailyClockRig) {
			r.to("2026-07-01T05:59:35Z")
			r.step(10 * time.Second)
			r.to("2026-07-01T06:00:12Z")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, "Europe/Zurich", "", tc.start)
			r.arm()
			tc.correct(r)
			r.wantNext(dailyDay2)
			if row := dailyStoredRow(t, r.b); row != "" {
				t.Errorf("row = %s, want none", row)
			}
			r.to("2026-07-04T04:00:05Z")
			r.wantRuns("runs", dailyAt(dailyDay2), dailyRun{first, true}, dailyAt(second))
		})
	}
}

// When the dropped check was the first in a new zone, the next one takes its
// place and its 12-hour rule, also in the stored row.
func TestDailyClockSkippedFirstCheckPassesItsFlagOn(t *testing.T) {
	withProcessZone(t, time.UTC)
	const row = `{"v":1,"zone":"Asia/Kolkata","firstAt":"2026-07-01T00:30:00.000Z"}`
	const moved = `{"v":1,"zone":"Asia/Kolkata","firstAt":"2026-07-02T00:30:00.000Z"}`
	for _, tc := range []struct {
		name, start string
		correct     func(r *dailyClockRig)
	}{
		{"at a poll", "2026-07-01T00:00:00Z", func(r *dailyClockRig) {
			r.arm()
			r.set("2026-07-01T02:00:00Z")
			r.poll()
		}},
		{"at the check", "2026-06-30T23:50:30Z", func(r *dailyClockRig) {
			r.arm()
			r.to("2026-07-01T00:29:35Z")
			r.step(10 * time.Second)
			r.to("2026-07-01T00:30:12Z")
		}},
		{"while arming", "2026-07-01T00:00:00Z", func(r *dailyClockRig) {
			release := r.beginHeld()
			r.set("2026-07-01T02:00:00Z")
			release()
			r.armed()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, "Asia/Kolkata", row, tc.start)
			tc.correct(r)
			r.wantRuns("the first check is dropped")
			r.wantNext("2026-07-02T00:30:00.000Z")
			if !t.Failed() {
				dailyEventually(t, "the moved row", func() bool { return dailyStoredRow(t, r.b) == moved })
			}
			r.to("2026-07-03T00:30:05Z")
			r.stop()
			r.wantRuns("runs", dailyRun{"2026-07-02T00:30:00.000Z", true}, dailyAt("2026-07-03T00:30:00.000Z"))
		})
	}
}

// Point 5: a clock set back over a check that ran repeats the check without
// the zone-change flag, so the same-day rule decides and not the 12-hour rule,
// which does not hold a watering in the future.
func TestDailyClockSetBackRepeatsTheCheckUnflagged(t *testing.T) {
	withProcessZone(t, time.UTC)
	const at = "2026-07-01T00:30:00.000Z"
	r := newDailyClockRig(t, "Asia/Kolkata", `{"v":1,"zone":"Asia/Kolkata","firstAt":"`+at+`"}`, "2026-07-01T00:00:00Z")
	r.arm()
	r.to("2026-07-01T01:00:00Z")
	r.set("2026-07-01T00:10:00Z")
	r.to("2026-07-01T00:30:05Z")
	r.wantRuns("runs", dailyRun{at, true}, dailyAt(at))
}

func TestDailyClockCorrectedInOtherZones(t *testing.T) {
	withProcessZone(t, time.UTC)
	for _, tc := range []struct{ name, zone, start, corrected, next string }{
		{"kampala-today", "Africa/Kampala", "2026-07-01T09:00:00Z", "2026-07-02T02:30:00Z", "2026-07-02T03:00:00.000Z"},
		{"kampala-waits", "Africa/Kampala", "2026-07-01T02:00:00Z", "2026-07-02T03:00:00Z", "2026-07-03T03:00:00.000Z"},
		{"zurich-over-spring", "Europe/Zurich", "2026-03-27T12:00:00Z", "2026-03-28T23:30:00Z", "2026-03-29T04:00:00.000Z"},
		{"zurich-over-autumn", "Europe/Zurich", "2026-10-23T12:00:00Z", "2026-10-24T23:30:00Z", "2026-10-25T05:00:00.000Z"},
		{"zurich-back-over-autumn", "Europe/Zurich", "2026-10-26T12:00:00Z", "2026-10-24T01:00:00Z", "2026-10-24T04:00:00.000Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDailyClockRig(t, tc.zone, `{"v":1,"zone":"`+tc.zone+`","firstAt":null}`, tc.start)
			r.arm()
			r.set(tc.corrected)
			r.poll()
			r.wantNext(tc.next)
			r.wantRuns("the correction runs nothing")
			r.advance(dailyInstant(tc.next).Sub(r.clock.Now()) + 5*time.Second)
			r.wantRuns("runs", dailyAt(tc.next))
		})
	}
}

// Point 5 on the production wiring, the farm database and the radio: a check
// waters, the clock is set back, and the second 06:00 of that UTC day stores a
// SKIP and sends nothing. A correction over the next 06:00 then skips it.
func TestDailyClockProductionWiringWatersOnce(t *testing.T) {
	withProcessZone(t, time.UTC)
	saved := nodeRedCrons
	nodeRedCrons = []nodeRedCron{{name: dailyCronName, hour: 6}}
	t.Cleanup(func() { nodeRedCrons = saved })
	logs := captureDailyLogs(t)
	newClockRig(t)
	b := newHistoryWorkspacesBackend(t, "0", respawnZone, respawnPair, respawnDaily)
	radio := startStockRadio(t)
	dailyExec(t, b, "INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,'2026-07-01T05:45:00.000Z',50)", respawnProbe)
	clock := newVirtualLoopClock(nil)
	set := func(at string) { clock.step(time.Duration(dailyInstant(at).UnixNano())) }
	to := func(at string) { clock.advanceTo(clock.Mono() + dailyInstant(at).Sub(clock.Now())) }
	set("2026-07-01T05:40:00Z")
	b.calendarClock = clock
	var workers sync.WaitGroup
	stop := b.startCalendarTimers(context.Background(), &workers)
	stopped := false
	finish := func() {
		if !stopped {
			stopped = true
			stop()
			workers.Wait()
		}
	}
	t.Cleanup(finish)
	events := func() string {
		return jwrDB(t, b, "SELECT COALESCE(group_concat(action||' '||reason,','),'') FROM (SELECT action,reason FROM irrigation_events ORDER BY id)")
	}
	const watered = "IRRIGATE scheduler_threshold"
	const held = watered + ",SKIP clock_jump_backward_suppressed"

	to("2026-07-01T06:00:02Z")
	dailyEventually(t, "the first check", func() bool { return events() != "" })
	var frames []string
	dailyEventually(t, "the frame", func() bool {
		if events() != watered {
			t.Fatalf("first check: %s", events())
		}
		_, sent := radio.takeAll()
		frames = append(frames, sent...)
		return len(frames) > 0
	})
	// tick drops a wake while the check before it still runs. Virtual time
	// would bring the second 06:00 before the first check has ended.
	dailyEventually(t, "the end of the first check", func() bool {
		running := &timers[dailyCronName].running
		if !running.TryLock() {
			return false
		}
		running.Unlock()
		return true
	})
	set("2026-07-01T05:50:00Z")
	to("2026-07-01T06:00:02Z")
	dailyEventually(t, "the second check", func() bool { return events() != watered })
	to("2026-07-02T05:00:00Z")
	set("2026-07-02T09:30:00Z")
	to("2026-07-02T12:00:00Z")
	finish()
	_, more := radio.takeAll()
	if got := events(); got != held {
		t.Errorf("events = %s, want %s", got, held)
	}
	if frames = append(frames, more...); !slices.Equal(frames, []string{respawnFrame(2, "4114")}) {
		t.Errorf("frames = %q", frames)
	}
	if got := strings.Count(logs.String(), dailyCorrectedLog); got != 2 {
		t.Errorf("%d corrections logged, want 2", got)
	}
}
