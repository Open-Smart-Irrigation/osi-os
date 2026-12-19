package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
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
	// ownLocks: the job takes the write gate's read lock itself, after its
	// network call. tick must not hold it around such a job: a second
	// RLock queued behind a waiting writer would never be granted.
	ownLocks bool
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
		eventTrace("timer-busy", name)
		return nil
	}
	defer timer.running.Unlock()
	if err := eventTraceSchedulerGate(ctx, name); err != nil {
		return err
	}
	eventTrace("timer-admitted", name)
	defer func() {
		if p := recover(); p != nil {
			if exception, ok := p.(*jsvalue.JSError); ok {
				log.Printf("timer %s: %s: %s", name, exception.Name, exception.Message)
				b.errorCounts.record(name, errors.New(exception.Message), eventTraceNow())
				return
			}
			err = fmt.Errorf("timer %s panic: %v", name, p)
			log.Printf("%v\n%s", err, debug.Stack())
			b.errorCounts.record(name, err, eventTraceNow())
		}
	}()
	if !timer.ownLocks {
		b.writes.RLock()
		defer b.writes.RUnlock()
	}
	err = timer.fn(b, ctx)
	b.errorCounts.record(name, err, eventTraceNow())
	return err
}

func (b *backend) startTimers(parent context.Context) (stop func()) {
	if b.testHooks && !eventTraceLiveTimers() {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	if b.cloudJobs != nil {
		b.cloudJobs.timers = ctx
	}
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
				initial, stopInitial := edgeWake(ctx, timer.boot, false)
				defer stopInitial()
				if name == "valve-clock-tick" || name == "valve-once-tick" {
					eventTraceTimerAt(name, eventTraceTimerNow().Add(timer.boot))
				}
				select {
				case <-ctx.Done():
					return
				case <-initial:
				}
			}
			cadence, stopCadence := edgeWake(ctx, timer.period, true)
			defer stopCadence()
			var lastDone time.Time
			if timer.boot > 0 {
				eventTrace("timer-wake", name)
				if err := b.tick(ctx, name); err != nil {
					log.Printf("timer %s: %v", name, err)
				}
				lastDone = eventTraceTimerNow()
			}
			for ctx.Err() == nil {
				var at time.Time
				select {
				case <-ctx.Done():
					return
				case at = <-cadence:
				}
				if at.Before(lastDone) {
					continue
				}
				eventTrace("timer-wake", name)
				if err := b.tick(ctx, name); err != nil {
					log.Printf("timer %s: %v", name, err)
				}
				lastDone = eventTraceTimerNow()
			}
		}()
	}
	return func() {
		cancel()
		stopCalendar()
		workers.Wait()
	}
}

func edgeWake(ctx context.Context, duration time.Duration, repeat bool) (<-chan time.Time, func()) {
	if ticks, stop := eventTraceWake(ctx, duration, repeat); ticks != nil {
		return ticks, stop
	}
	if repeat {
		ticker := time.NewTicker(duration)
		return ticker.C, ticker.Stop
	}
	timer := time.NewTimer(duration)
	return timer.C, func() { timer.Stop() }
}
