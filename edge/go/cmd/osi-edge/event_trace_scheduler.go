//go:build eventtrace

package main

import (
	"context"
	"time"
)

type traceLoopClock struct{ boot time.Time }

func (c traceLoopClock) Now() time.Time      { return eventTraceNow() }
func (c traceLoopClock) Mono() time.Duration { return c.Now().Sub(c.boot) }

func (c traceLoopClock) Sleep(ctx context.Context, deadline time.Duration) {
	traceWait(ctx, c.boot.Add(deadline))
}

func eventTraceLoopClock(clock loopClock) loopClock {
	if traceScheduler() {
		return traceLoopClock{boot: eventTraceNow()}
	}
	return clock
}

func eventTraceTimerNow() time.Time {
	if traceScheduler() {
		return eventTraceNow()
	}
	return time.Now()
}

func eventTraceSchedulerGate(ctx context.Context, name string) error {
	if traceScheduler() && (name == "valve-clock-tick" || name == "daily-schedule-0600") {
		return eventTraceGate(ctx, "tie-"+name, name)
	}
	return nil
}

func traceWait(ctx context.Context, deadline time.Time) time.Time {
	poll := time.NewTicker(2 * time.Millisecond)
	defer poll.Stop()
	for {
		if now := eventTraceNow(); !now.Before(deadline) {
			return now
		}
		select {
		case <-ctx.Done():
			return time.Time{}
		case <-poll.C:
		}
	}
}

func eventTraceWake(parent context.Context, duration time.Duration, repeat bool) (<-chan time.Time, func()) {
	if !traceScheduler() {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(parent)
	ticks := make(chan time.Time)
	done := make(chan struct{})
	first := eventTraceNow().Add(duration)
	go func() {
		defer close(done)
		for due := first; ctx.Err() == nil; {
			at := traceWait(ctx, due)
			if at.IsZero() {
				return
			}
			select {
			case ticks <- due:
			case <-ctx.Done():
				return
			}
			if !repeat {
				return
			}
			due = due.Add((at.Sub(due)/duration + 1) * duration)
		}
	}()
	return ticks, func() { cancel(); <-done }
}
