package main

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
)

// Timer registry. Names match edge/harness/timers.json. Under test hooks the
// harness fires ticks through POST /__test/timer/<name>; otherwise each timer
// runs on its own schedule (scheduling arrives with the first timer port).
type timerFunc func(b *backend, ctx context.Context) error

var timers = map[string]timerFunc{}

func registerTimer(name string, fn timerFunc) {
	if _, dup := timers[name]; dup {
		panic("duplicate timer " + name)
	}
	timers[name] = fn
}

// tick runs one timer tick with recover-and-log at its boundary.
func (b *backend) tick(ctx context.Context, name string) (err error) {
	fn, ok := timers[name]
	if !ok {
		return fmt.Errorf("unknown timer %q", name)
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("timer %s panic: %v", name, p)
			log.Printf("%v\n%s", err, debug.Stack())
		}
	}()
	b.writes.RLock()
	defer b.writes.RUnlock()
	return fn(b, ctx)
}
