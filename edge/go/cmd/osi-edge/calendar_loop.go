package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Node-RED main runs its five crontab injects as tasks of one cronosjs 1.7.1
// scheduler inside Node's single event loop. This file reproduces that:
//
//   - calendarLoop is the loop. One goroutine runs every scheduler callback,
//     one at a time and to completion, as Node runs JavaScript.
//   - nodeTimers is Node 20's timer phase (lib/internal/timers.js,
//     insert/processTimers/listOnTimeout and lib/timers.js unenroll): timers
//     are kept in one list per duration, lists are ordered by (expiry, list
//     id), each list runs first in, first out, and one processTimers call
//     uses one fixed `now`.
//   - The cronosjs scheduler (dist-node/index.js:807-958) and the inject
//     node's once timer (20-inject.js:88-92) run on those timers.
//
// Every timer source goes through setTimeout/clearTimeout and every callback
// through runCallback; all of them assert that they run on the loop goroutine.

// nodeRedCron is one crontab inject of the shipped flows.json. The four that
// Go does not port are kept as wake sources: their occurrences wake the
// shared timer, and a wake dispatches every overdue task, including the 06:00
// daily schedule.
type nodeRedCron struct {
	name         string // the Go timer name for a ported cron, else the inject id
	hour, minute int
	once         time.Duration // once:true inject: first run and task start after this delay
}

// nodeRedCrons lists the crontab injects in flows.json order, which is the
// order Node-RED constructs them in: their timers are created in this order,
// and cronosjs breaks timestamp ties by insertion order.
var nodeRedCrons = []nodeRedCron{
	{name: "daily-schedule-0600", hour: 6},                         // 4b7b6d3b8d1f0d31 '00 06 * * *'
	{name: "dendro-daily-inject", hour: 8, once: 30 * time.Second}, // '0 8 * * *', once after 30 s
	{name: "outbox-retention-tick", hour: 2},                       // '0 2 * * *'
	{name: "gateway-health-rollup-tick", hour: 2, minute: 10},      // '10 2 * * *'
	{name: "history-rollups-schedule", hour: 2},                    // '0 2 * * *'
}

// nodeRedCronNext is the cron's next occurrence: the ported timer's own next
// for a cron Go runs, else cronosjs's for "minute hour * * *" in the process
// zone.
func nodeRedCronNext(cron nodeRedCron, loc *time.Location) func(time.Time) time.Time {
	if timer, ok := timers[cron.name]; ok && timer.next != nil {
		return timer.next
	}
	return func(after time.Time) time.Time { return cronosDailyNext(after, loc, cron.hour, cron.minute) }
}

// loopClock is the loop's time: Now is the wall clock (Date.now), Mono the
// monotonic clock (libuv's loop time). Sleep returns once Mono has reached
// until or ctx is done; it may return early, and the loop then checks again.
type loopClock interface {
	Now() time.Time
	Mono() time.Duration
	Sleep(ctx context.Context, until time.Duration)
}

type systemLoopClock struct{ start time.Time }

func (c systemLoopClock) Now() time.Time      { return time.Now() }
func (c systemLoopClock) Mono() time.Duration { return time.Since(c.start) }

func (c systemLoopClock) Sleep(ctx context.Context, until time.Duration) {
	d := until - c.Mono()
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// calendarLoopStrict makes an off-loop callback panic instead of only being
// logged. Tests set it.
var calendarLoopStrict = false

// cronosMaxTimeout is the longest delay cronosjs gives setTimeout, in ms.
const cronosMaxTimeout = 1<<31 - 1

// nodeTimer is a Timeout of Node's timers module.
type nodeTimer struct {
	cb        func()
	msecs     int64
	start     int64
	list      *nodeTimerList
	destroyed bool
}

type nodeTimerList struct {
	msecs, expiry, id int64
	timers            []*nodeTimer
}

type calendarTask struct {
	name  string
	next  func(time.Time) time.Time
	at    int64 // ms since the epoch; cronosjs's _timestamp
	retry bool  // re-armed after a panic: recompute next when due, never fire
}

// calendarLoop is Node's event loop for the calendar crons.
type calendarLoop struct {
	clock  loopClock
	loc    *time.Location
	crons  []nodeRedCron
	fire   func(name string)
	gid    uint64
	lists  map[int64]*nodeTimerList
	listID int64

	// cronosjs module state: scheduledTasks (descending timestamp) and
	// runningTimer.
	tasks   []*calendarTask
	running *nodeTimer
}

func newCalendarLoop(clock loopClock, loc *time.Location, crons []nodeRedCron, fire func(name string)) *calendarLoop {
	return &calendarLoop{clock: clock, loc: loc, crons: crons, fire: fire, lists: map[int64]*nodeTimerList{}}
}

// runCalendarLoop runs the loop until ctx is done. The flows start first:
// the crontab injects are constructed in flows.json order.
func (l *calendarLoop) run(ctx context.Context) {
	l.gid = goroutineID()
	l.runCallback("flow start", l.flowStart)
	for ctx.Err() == nil {
		until := time.Duration(math.MaxInt64)
		if list := l.peek(); list != nil {
			until = time.Duration(list.expiry) * time.Millisecond
		}
		l.clock.Sleep(ctx, until)
		if ctx.Err() != nil {
			return
		}
		l.processTimers(l.monoMs())
	}
}

func (l *calendarLoop) flowStart() {
	for _, cron := range l.crons {
		task := &calendarTask{name: cron.name, next: nodeRedCronNext(cron, l.loc)}
		if cron.once <= 0 {
			l.startTask(task) // 20-inject.js:94 repeaterSetup -> scheduleTask
			continue
		}
		// 20-inject.js:88-92: emit once, then create the cron task.
		l.setTimeout(func() {
			l.dispatch(task.name)
			l.startTask(task)
		}, cron.once.Milliseconds())
	}
}

func (l *calendarLoop) monoMs() int64 { return int64(l.clock.Mono() / time.Millisecond) }

// dateNow is Date.now(): wall milliseconds.
func (l *calendarLoop) dateNow() int64 { return l.clock.Now().UnixMilli() }

// assertLoop reports a scheduler callback or timer call that is not running
// on the loop goroutine.
func (l *calendarLoop) assertLoop(what string) {
	if id := goroutineID(); id != l.gid {
		msg := fmt.Sprintf("CALENDAR LOOP VIOLATION: %s ran on goroutine %d, loop is %d", what, id, l.gid)
		if calendarLoopStrict {
			panic(msg)
		}
		log.Print(msg)
	}
}

// runCallback runs one loop callback to completion. A panic is logged
// loudly and the loop goes on, as Node-RED logs a node error and keeps the
// shared timer.
func (l *calendarLoop) runCallback(what string, cb func()) {
	l.assertLoop(what)
	defer func() {
		if p := recover(); p != nil {
			if s, ok := p.(string); ok && calendarLoopStrict && len(s) > 25 && s[:25] == "CALENDAR LOOP VIOLATION: " {
				panic(p)
			}
			log.Printf("CALENDAR TIMER PANIC in %s: %v\n%s", what, p, debug.Stack())
		}
	}()
	cb()
}

// setTimeout is Node's setTimeout plus timers.js insert.
func (l *calendarLoop) setTimeout(cb func(), after int64) *nodeTimer {
	l.assertLoop("setTimeout")
	if !(after >= 1 && after <= cronosMaxTimeout) {
		after = 1
	}
	t := &nodeTimer{cb: cb, msecs: after, start: l.monoMs()}
	list := l.lists[after]
	if list == nil {
		list = &nodeTimerList{msecs: after, expiry: t.start + after, id: l.listID}
		l.listID++
		l.lists[after] = list
	}
	t.list = list
	list.timers = append(list.timers, t)
	return t
}

// clearTimeout is Node's clearTimeout (timers.js unenroll): the timer leaves
// its list, and an empty list leaves the queue.
func (l *calendarLoop) clearTimeout(t *nodeTimer) {
	l.assertLoop("clearTimeout")
	if t == nil || t.destroyed {
		return
	}
	t.destroyed = true
	if t.list != nil {
		t.list.timers = slices.DeleteFunc(t.list.timers, func(x *nodeTimer) bool { return x == t })
		t.list = nil
	}
	if list := l.lists[t.msecs]; list != nil && len(list.timers) == 0 {
		delete(l.lists, t.msecs)
	}
}

// peek is timerListQueue.peek(): the list with the smallest (expiry, id).
func (l *calendarLoop) peek() *nodeTimerList {
	var best *nodeTimerList
	for _, list := range l.lists {
		if best == nil || list.expiry < best.expiry || list.expiry == best.expiry && list.id < best.id {
			best = list
		}
	}
	return best
}

// processTimers is Node 20's processTimers(now).
func (l *calendarLoop) processTimers(now int64) {
	l.assertLoop("processTimers")
	for {
		list := l.peek()
		if list == nil || list.expiry > now {
			return
		}
		l.listOnTimeout(list, now)
	}
}

// listOnTimeout is Node 20's listOnTimeout(list, now).
func (l *calendarLoop) listOnTimeout(list *nodeTimerList, now int64) {
	for len(list.timers) > 0 {
		t := list.timers[0]
		if now-t.start < list.msecs {
			list.expiry = max(t.start+list.msecs, now+1)
			list.id = l.listID
			l.listID++
			return
		}
		list.timers = list.timers[1:]
		t.list = nil
		if t.destroyed {
			continue
		}
		t.destroyed = true
		l.runCallback("timer callback", t.cb)
	}
	if l.lists[list.msecs] == list {
		delete(l.lists, list.msecs)
	}
}

// addTask is cronosjs addTask: insert before the first task with a smaller
// timestamp, so equal timestamps keep insertion order.
func (l *calendarLoop) addTask(task *calendarTask) {
	i := slices.IndexFunc(l.tasks, func(t *calendarTask) bool { return t.at < task.at })
	if i < 0 {
		i = len(l.tasks)
	}
	l.tasks = slices.Insert(l.tasks, i, task)
}

// startTask is CronosTask.start: first timestamp, add, run the scheduler.
func (l *calendarLoop) startTask(task *calendarTask) {
	l.assertLoop("task start")
	task.at = task.next(time.UnixMilli(l.dateNow())).UnixMilli()
	l.addTask(task)
	l.runScheduledTasks()
}

// runScheduledTasks is cronosjs runScheduledTasks (skipRun false): clear the
// running timer, run every task whose timestamp is not after Date.now() once
// in list order, give each its next timestamp from a fresh Date, and arm one
// timer toward the earliest task.
func (l *calendarLoop) runScheduledTasks() {
	l.clearTimeout(l.running)
	l.running = nil
	now := l.dateNow()
	i := slices.IndexFunc(l.tasks, func(t *calendarTask) bool { return t.at <= now })
	var due []*calendarTask
	if i >= 0 {
		due = slices.Clone(l.tasks[i:])
		l.tasks = l.tasks[:i]
	}
	for _, task := range due {
		l.runTask(task)
		l.addTask(task)
	}
	if len(l.tasks) == 0 {
		return
	}
	delay := min(l.tasks[len(l.tasks)-1].at-l.dateNow(), cronosMaxTimeout)
	l.running = l.setTimeout(func() { l.runScheduledTasks() }, delay)
}

// calendarRetryDelay is how long a task whose next occurrence could not be
// computed waits before the loop tries again.
const calendarRetryDelay = time.Hour

// runTask runs one due task and gives it its next timestamp. A panic is
// logged loudly and the task is re-armed from now with no catch-up: next
// from the current clock, or, if next panics again, a recompute-only retry
// that never fires. Every other task keeps its schedule.
func (l *calendarLoop) runTask(task *calendarTask) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("CALENDAR TASK PANIC in %s: %v\n%s", task.name, p, debug.Stack())
			l.rearmAfterPanic(task)
		}
	}()
	if task.retry {
		task.retry = false
	} else {
		l.dispatch(task.name)
	}
	task.at = task.next(time.UnixMilli(l.dateNow())).UnixMilli()
}

func (l *calendarLoop) rearmAfterPanic(task *calendarTask) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("CALENDAR TASK PANIC in %s (re-arm): %v; retry in %v", task.name, p, calendarRetryDelay)
			task.at = l.dateNow() + calendarRetryDelay.Milliseconds()
			task.retry = true
		}
	}()
	task.at = task.next(time.UnixMilli(l.dateNow())).UnixMilli()
	task.retry = false
}

// dispatch is the inject node's emit: the cron's occurrence.
func (l *calendarLoop) dispatch(name string) {
	l.assertLoop("dispatch " + name)
	l.fire(name)
}

// goroutineID reads the current goroutine's id from its stack header.
func goroutineID() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		b = b[:i]
	}
	id, _ := strconv.ParseUint(string(b), 10, 64)
	return id
}

// startCalendarLoop starts the loop goroutine. stop cancels it and waits
// until it has returned.
func startCalendarLoop(ctx context.Context, clock loopClock, loc *time.Location, crons []nodeRedCron, fire func(name string)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	l := newCalendarLoop(clock, loc, crons, fire)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				log.Printf("CALENDAR LOOP PANIC: %v\n%s", p, debug.Stack())
				if calendarLoopStrict {
					panic(p)
				}
			}
		}()
		l.run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func (b *backend) startCalendarTimers(ctx context.Context, workers *sync.WaitGroup) (stop func()) {
	var gate sync.Mutex
	closed := false
	stopLoop := startCalendarLoop(ctx, systemLoopClock{start: time.Now()}, dailyScheduleLocation(), nodeRedCrons, func(name string) {
		if timer, ok := timers[name]; !ok || timer.next == nil {
			return // a Node-RED cron Go does not port: a wake source only
		}
		gate.Lock()
		defer gate.Unlock()
		// A wake that races shutdown never starts a tick on a cancelled
		// context.
		if closed || ctx.Err() != nil {
			return
		}
		// The tick runs off the loop, as Node-RED delivers the inject's
		// message to the flow after the timer callback has returned.
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := b.tick(ctx, name); err != nil {
				log.Printf("timer %s: %v", name, err)
			}
		}()
	})
	return func() {
		gate.Lock()
		closed = true
		gate.Unlock()
		stopLoop()
	}
}
