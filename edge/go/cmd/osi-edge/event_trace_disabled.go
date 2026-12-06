//go:build !eventtrace

package main

import (
	"context"
	"time"

	"osi-edge/internal/ingest"
)

func eventTraceLiveTimers() bool                                 { return false }
func eventTrace(string, string)                                  {}
func eventTraceBeforeValveReply(context.Context, string, string) {}
func eventTraceIngest(*ingest.Service)                           {}
func eventTraceNow() time.Time                                   { return time.Now() }
func eventTraceSchedulerBoot()                                   {}
func eventTraceTimerAt(string, time.Time)                        {}
func eventTraceGate(context.Context, string, string) error       { return nil }
func eventTraceLoopClock(c loopClock) loopClock                  { return c }
func eventTraceTimerNow() time.Time                              { return time.Now() }
func eventTraceSchedulerGate(context.Context, string) error      { return nil }
func eventTraceWake(context.Context, time.Duration, bool) (<-chan time.Time, func()) {
	return nil, nil
}
