package main

// "08:00 Daily" (dendro-daily-inject -> dendro-compute-fn at 86d3e16c): one run
// 30 s after start, then one at 08:00 process-local time. The shared calendar
// loop delivers both (nodeRedCrons), and each zone computes its own previous
// zone-local day.

import (
	"context"
	"log"
	"time"
)

// dendroDailyCron is the inject node's id.
const dendroDailyCron = "dendro-daily-inject"

func init() {
	registerCalendarTimer(dendroDailyCron, func(after time.Time) time.Time {
		return cronosDailyNext(after, dailyScheduleLocation(), 8, 0)
	}, (*backend).dendroDailyTick)
	// Provider requests run between the job's database steps; daExec takes
	// the read lock around each write.
	timers[dendroDailyCron].ownLocks = true
}

func (b *backend) dendroDailyTick(ctx context.Context) error {
	result, err := b.computeDendroAnalytics(ctx, b.calendarNow())
	for _, line := range result.logs {
		log.Printf("dendro analytics: %s", line)
	}
	for _, line := range result.warnings {
		log.Printf("dendro analytics warning: %s", line)
	}
	return err
}
