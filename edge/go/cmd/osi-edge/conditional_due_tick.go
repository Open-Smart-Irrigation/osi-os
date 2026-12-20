package main

import (
	"context"
	"log"
	"time"
)

// conditional-due-tick is flows.json conditional-due-fn: runDue, then the
// projection reconciliation with the runtime clock status, which runs even
// when the clock is refused and whose failure leaves the decisions alone.
// The stock tick has no recorder, no qualification provider and no radio: a
// MET result is SKIPPED qualification_unavailable before any reservation,
// and a RESERVED or ATTEMPTED owner is deferred with the checkpoint held.
func init() {
	registerTimer("conditional-due-tick", time.Minute, 25*time.Second, (*backend).policyDueTick)
}

// conditionalDueTraceTick is the eventtrace worker's runDue. That build sets
// it only on opt-in (OSI_TRACE_CONDITIONAL_DUE=1); it then replaces the stock
// tick under the same read lock.
var conditionalDueTraceTick func(*backend, context.Context) error

// policyDueClockSample is the runtimeClockStatus diagnostic openClockStatus
// takes at each 0.9 sampling point (worker.js clockStatus): its verdict is
// not used, only the rejection records it writes or clears. Tests replace it
// to count the samples.
var policyDueClockSample = func(b *backend) { b.checkValveObservationClock() }

func (b *backend) policyDueTick(ctx context.Context) error {
	if conditionalDueTraceTick != nil {
		return conditionalDueTraceTick(b, ctx)
	}
	// The flow node's node.error: the Valve Control tab has no Record Error
	// catch, so a failure is only logged. tick() holds the read lock.
	if _, err := b.policyDueHeld(ctx, eventTraceNow(), nil); err != nil {
		log.Printf("Conditional due worker failed: %v", err)
	}
	return nil
}
