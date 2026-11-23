package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestRegisteredTimerSkipsOverlappingTick(t *testing.T) {
	const name = "test-timer-overlap"
	started := make(chan struct{})
	release := make(chan struct{})
	var running atomic.Int32
	registerTimer(name, time.Millisecond, time.Millisecond, func(_ *backend, ctx context.Context) error {
		if n := running.Add(1); n != 1 {
			t.Errorf("overlapping timer tick: %d running", n)
		}
		defer running.Add(-1)
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil
	})
	t.Cleanup(func() { delete(timers, name) })

	b := &backend{}
	stop := b.startTimers()
	defer stop()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("registered timer did not run with test hooks off")
	}

	// The automatic tick is blocked inside the timer. A second entry point
	// must skip it even when it is requested synchronously.
	if err := b.tick(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	if got := running.Load(); got != 1 {
		t.Fatalf("running ticks = %d, want 1", got)
	}
	close(release)
}
