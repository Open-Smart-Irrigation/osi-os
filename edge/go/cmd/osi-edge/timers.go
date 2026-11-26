package main

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

// Timer names match edge/harness/timers.json. Inject initial delays are also
// followed by the periodic runs, as in Node-RED’s Inject node.
type timerFunc func(b *backend, ctx context.Context) error

type edgeTimer struct {
	fn           timerFunc
	period, boot time.Duration
	next         func(time.Time) time.Time
	running      sync.Mutex
}

var timers = map[string]*edgeTimer{}

func registerTimer(name string, period, boot time.Duration, fn timerFunc) {
	if _, dup := timers[name]; dup {
		panic("duplicate timer " + name)
	}
	timers[name] = &edgeTimer{fn: fn, period: period, boot: boot}
}

func registerCalendarTimer(name string, next func(time.Time) time.Time, fn timerFunc) {
	registerTimer(name, 0, 0, fn)
	timers[name].next = next
}

func (b *backend) tick(ctx context.Context, name string) (err error) {
	timer, ok := timers[name]
	if !ok {
		return fmt.Errorf("unknown timer %q", name)
	}
	if !timer.running.TryLock() {
		return nil
	}
	defer timer.running.Unlock()
	defer func() {
		if p := recover(); p != nil {
			if exception, ok := p.(*jsvalue.JSError); ok {
				log.Printf("timer %s: %s: %s", name, exception.Name, exception.Message)
				return
			}
			err = fmt.Errorf("timer %s panic: %v", name, p)
			log.Printf("%v\n%s", err, debug.Stack())
		}
	}()
	b.writes.RLock()
	defer b.writes.RUnlock()
	return timer.fn(b, ctx)
}

func (b *backend) startTimers(parent context.Context) (stop func()) {
	if b.testHooks {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	stopCalendar := b.startCalendarTimers(ctx, &workers)
	for name, timer := range timers {
		if timer.next != nil {
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() {
				if p := recover(); p != nil {
					log.Printf("timer %s scheduler panic: %v\n%s", name, p, debug.Stack())
				}
			}()
			if timer.boot > 0 {
				initial := time.NewTimer(timer.boot)
				defer initial.Stop()
				select {
				case <-ctx.Done():
					return
				case <-initial.C:
				}
			}
			cadence := time.NewTicker(timer.period)
			defer cadence.Stop()
			var lastDone time.Time
			if timer.boot > 0 {
				if err := b.tick(ctx, name); err != nil {
					log.Printf("timer %s: %v", name, err)
				}
				lastDone = time.Now()
			}
			for ctx.Err() == nil {
				var at time.Time
				select {
				case <-ctx.Done():
					return
				case at = <-cadence.C:
				}
				if at.Before(lastDone) {
					continue
				}
				if err := b.tick(ctx, name); err != nil {
					log.Printf("timer %s: %v", name, err)
				}
				lastDone = time.Now()
			}
		}()
	}
	return func() {
		cancel()
		stopCalendar()
		workers.Wait()
	}
}

// calendarClock is the calendar timers' view of time: Now reads the wall
// clock, and AfterFunc arms a monotonic delay, as Node's Date.now and
// setTimeout do. Tests drive it with a fake clock that can step the wall
// clock without moving the monotonic one.
type calendarClock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type systemCalendarClock struct{}

func (systemCalendarClock) Now() time.Time { return time.Now() }

func (systemCalendarClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// calendarFire starts one calendar occurrence of the named cron. It is
// called with the scheduler locked and must not block: Node-RED's cron
// callback only emits the inject node's input, and cronosjs reschedules the
// task before the flow has done its work. done is for callers that track
// the occurrence; the scheduler does not wait for it.
type calendarFire func(name string, done func())

// nodeRedCron is one crontab inject of the shipped flows.json. All five run
// on one cronosjs timer in Node-RED, so the four that Go does not port are
// kept as wake sources: their occurrences wake the shared timer, and a wake
// dispatches every overdue task, including the 06:00 daily schedule.
type nodeRedCron struct {
	name         string // the Go timer name for a ported cron, else the inject id
	hour, minute int
	once         time.Duration // once:true inject: first run and task start after this delay
}

// nodeRedCrons lists the crontab injects in flows.json order, which is the
// order Node-RED creates their tasks in (cronosjs breaks timestamp ties by
// insertion order).
var nodeRedCrons = []nodeRedCron{
	{name: "daily-schedule-0600", hour: 6},                         // 4b7b6d3b8d1f0d31 '00 06 * * *'
	{name: "dendro-daily-inject", hour: 8, once: 30 * time.Second}, // '0 8 * * *', once after 30 s
	{name: "outbox-retention-tick", hour: 2},                       // '0 2 * * *'
	{name: "gateway-health-rollup-tick", hour: 2, minute: 10},      // '10 2 * * *'
	{name: "history-rollups-schedule", hour: 2},                    // '0 2 * * *'
}

func (b *backend) startCalendarTimers(ctx context.Context, workers *sync.WaitGroup) (stop func()) {
	var gate sync.Mutex
	closed := false
	stopSchedule := startCalendarSchedule(systemCalendarClock{}, dailyScheduleLocation(), func(name string, _ func()) {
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
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := b.tick(ctx, name); err != nil {
				log.Printf("timer %s: %v", name, err)
			}
		}()
	})
	stopAll := func() {
		gate.Lock()
		closed = true
		gate.Unlock()
		stopSchedule()
	}
	// Cancelling the parent context alone stops the wakes, as the per-timer
	// loops' select on ctx.Done does.
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-ctx.Done()
		stopAll()
	}()
	return stopAll
}

// cronosMaxTimeout is the longest delay cronosjs gives setTimeout.
const cronosMaxTimeout = (1<<31 - 1) * time.Millisecond

type calendarTask struct {
	name string
	next func(time.Time) time.Time
	at   time.Time
}

// calendarScheduler is cronosjs 1.7.1's module-level scheduler
// (dist-node/index.js:807-958): one list of tasks ordered by descending
// timestamp and one timer toward the earliest. Node-RED's crontab injects
// all share it.
type calendarScheduler struct {
	clock  calendarClock
	fire   calendarFire
	mu     sync.Mutex
	tasks  []*calendarTask
	cancel func() bool
	// armed counts the timers run has armed. A wake carries the value it
	// was armed with and does nothing once a later run has replaced it:
	// Go's Stop cannot stop a callback the runtime has already started,
	// while Node's clearTimeout always prevents the replaced callback.
	armed  uint64
	closed bool
}

// add is cronosjs addTask: insert before the first task with a smaller
// timestamp, so equal timestamps keep insertion order.
func (s *calendarScheduler) add(task *calendarTask) {
	i := slices.IndexFunc(s.tasks, func(t *calendarTask) bool { return t.at.Before(task.at) })
	if i < 0 {
		i = len(s.tasks)
	}
	s.tasks = slices.Insert(s.tasks, i, task)
}

// start is CronosTask.start: compute the first timestamp, add the task and
// run the scheduler, which dispatches every task already overdue.
func (s *calendarScheduler) start(task *calendarTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.startLocked(task)
	}
}

func (s *calendarScheduler) startLocked(task *calendarTask) {
	task.at = task.next(s.clock.Now())
	s.add(task)
	s.run()
}

// wake is the callback of the timer run armed as number armed.
func (s *calendarScheduler) wake(armed uint64) {
	defer recoverCalendarPanic()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && armed == s.armed {
		s.run()
	}
}

// recoverCalendarPanic logs a panic in a calendar callback, as the timer
// goroutines' recover does; that callback's timer chain then ends.
func recoverCalendarPanic() {
	if p := recover(); p != nil {
		log.Printf("calendar timer scheduler panic: %v\n%s", p, debug.Stack())
	}
}

// run is cronosjs runScheduledTasks: take every task whose timestamp is not
// after now, run each once in list order (latest timestamp first), give it
// its next timestamp from the clock as it reads after the run, and arm one
// timer toward the earliest task. A wake before the earliest timestamp (the
// wall clock went back) runs nothing and re-arms toward the same timestamp.
func (s *calendarScheduler) run() {
	s.armed++ // invalidates the current timer's callback even if it has started
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	now := s.clock.Now()
	i := slices.IndexFunc(s.tasks, func(t *calendarTask) bool { return !t.at.After(now) })
	var due []*calendarTask
	if i >= 0 {
		due = slices.Clone(s.tasks[i:])
		s.tasks = s.tasks[:i]
	}
	for _, task := range due {
		s.fire(task.name, func() {})
		task.at = task.next(s.clock.Now())
		s.add(task)
	}
	if len(s.tasks) == 0 {
		return
	}
	// Node's setTimeout runs a delay below 1 ms after 1 ms.
	delay := min(s.tasks[len(s.tasks)-1].at.Sub(s.clock.Now()), cronosMaxTimeout)
	armed := s.armed
	s.cancel = s.clock.AfterFunc(max(delay, time.Millisecond), func() { s.wake(armed) })
}

// startCalendarSchedule creates Node-RED main's crontab tasks on one shared
// scheduler, as a flow start does: each cron's task starts at once, except a
// once:true inject's, which runs once and starts its task after its delay.
func startCalendarSchedule(clock calendarClock, loc *time.Location, fire calendarFire) (stop func()) {
	s := &calendarScheduler{clock: clock, fire: fire}
	var onces []func() bool
	for _, cron := range nodeRedCrons {
		task := &calendarTask{name: cron.name, next: nodeRedCronNext(cron, loc)}
		if cron.once <= 0 {
			s.start(task)
			continue
		}
		s.mu.Lock()
		// The once-run and the task start are one callback, as in
		// 20-inject.js:89-92: no wake runs between them.
		onces = append(onces, clock.AfterFunc(cron.once, func() {
			defer recoverCalendarPanic()
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.closed {
				s.fire(task.name, func() {})
				s.startLocked(task)
			}
		}))
		s.mu.Unlock()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closed = true
		s.armed++
		for _, cancel := range onces {
			cancel()
		}
		if s.cancel != nil {
			s.cancel()
		}
	}
}

// nodeRedCronNext is the cron's next occurrence: the ported timer's own
// next for a cron Go runs, else cronosjs's for "minute hour * * *" in the
// process zone.
func nodeRedCronNext(cron nodeRedCron, loc *time.Location) func(time.Time) time.Time {
	if timer, ok := timers[cron.name]; ok && timer.next != nil {
		return timer.next
	}
	return func(after time.Time) time.Time { return cronosDailyNext(after, loc, cron.hour, cron.minute) }
}
