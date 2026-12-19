package main

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

// The post-commit valve transport of the cloud policy and unclaim commands
// (osi-irrigation-policy routes.js conditionalPolicyCommand and the lifecycle
// adapter at de8abaa0). They run the transport of the local policy routes
// (policy_transport.go) after the ledger commit. A transport failure leaves
// the committed change and its durable ACK as they are and only warns, as
// 0.9 does ("post-commit transport remains pending"). The recorders of a
// disposable test backend still take precedence.

func transportPending(step, eui string, err error) {
	log.Printf("%s %s: post-commit transport remains pending: %v", step, eui, err)
}

// postCommitRetry is completeRetryValveTransport: the clear revision the
// retry committed, sent under its valve writer. The caller holds writes.RLock.
func (b *backend) postCommitRetry(ctx context.Context, eui string, frames []planPush, revision jsvalue.Value, now time.Time) {
	if b.recordValve != nil {
		_ = b.recordValve(eui, "clear", frames)
		return
	}
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		transportPending("retry", eui, err)
		return
	}
	defer unlock()
	if _, err := b.sendPreparedPolicyRevision(ctx, eui, revision, now); err != nil {
		transportPending("retry", eui, err)
	}
}

// postCommitPause is completePauseTransport for one active conditional
// actuation of the paused policy. pauseCancellation takes the valve writer.
// The caller holds writes.RLock.
func (b *backend) postCommitPause(ctx context.Context, intent policyIntent, now time.Time) {
	if b.recordPolicy != nil {
		b.recordPolicy(intent)
		return
	}
	eui := intent.valveEUIs[0]
	if _, err := b.pauseCancellation(ctx, eui, intent.expectationID, now); err != nil {
		transportPending("pause", eui, err)
	}
}

// postCommitEdit is completePolicyEditTransport for a committed edit. It
// returns the valves to notify: revisions, fixed conversions, schedules and
// any active expectations, as routes.js lists them. The caller holds
// writes.RLock.
func (b *backend) postCommitEdit(ctx context.Context, e *policyEdit) []string {
	var keys []string
	if b.recordValve != nil {
		keys = e.recordEdit(b)
	} else {
		if err := b.completePolicyEditTransport(ctx, e); err != nil {
			transportPending("policy edit", e.access.uuid.jsString(), err)
		}
		keys = e.recordEdit(b)
	}
	active := e.result.Get("active")
	if active.Kind != jsvalue.Array {
		active = e.result.Get("active_expectations")
	}
	for _, row := range active.List {
		keys = append(keys, row.Get("device_eui").MustString())
	}
	return keys
}

// unclaimCleanup is the production cancel and clear of a committed unclaim.
// applyUnclaimCleanup calls the cancel under the write gate and every
// affected valve writer; a clear takes the gate and its own valve writer.
func (b *backend) unclaimCleanup(a scheduleCommandAdapter) unclaimCleanupAdapter {
	ctx := context.WithoutCancel(context.Background())
	return unclaimCleanupAdapter{scheduleCommandAdapter: a,
		cancel: func(eui string) (jsvalue.Value, error) {
			return b.cancelForUnclaim(ctx, eui, a.now())
		},
		clear: func(eui string, revision jsvalue.Value) (jsvalue.Value, error) {
			p := jsvalue.Property
			// The lifecycle adapter passes no transport when its ChirpStack
			// client cannot be built (lifecycle.js sendClears).
			if chirpstackClientConfigError() != nil {
				return jsvalue.Obj(p("pending", jsvalue.Bool(true)), p("device_eui", jsvalue.Str(eui)), p("revision", revision),
					p("reason", jsvalue.Str("transport_unavailable"))), nil
			}
			b.writes.RLock()
			defer b.writes.RUnlock()
			unlock, err := b.valves.lock(ctx, eui, "")
			if err != nil {
				return jsvalue.Value{}, err
			}
			defer unlock()
			result, err := b.sendPreparedLifecycleClear(ctx, eui, revision, a.now())
			return lifecyclePendingResult(result), err
		}}
}

// lifecyclePendingResult is the pendingResult of lifecycle.js sendClears: a
// clear that is not yet READY is pending.
func lifecyclePendingResult(result jsvalue.Value) jsvalue.Value {
	state := result.Get("readiness").Get("state")
	if result.Kind != jsvalue.Object || result.Get("pending").Truthy() || result.Get("obsolete").Kind == jsvalue.Boolean && result.Get("obsolete").Truthy() ||
		!state.Truthy() || state.MustString() == "READY" {
		return result
	}
	out := editCopy(result)
	out.Set(jsvalue.Property("pending", jsvalue.Bool(true)))
	return out
}

// heldClear is the station unclaim's clear: its attempt already holds the
// write gate and every affected valve writer.
func (b *backend) heldClear(plan jsvalue.Value, now time.Time) {
	eui := plan.Get("device_eui").MustString()
	if _, err := b.sendPreparedLifecycleClear(context.WithoutCancel(context.Background()), eui, plan.Get("revision"), now); err != nil {
		transportPending("station unclaim", eui, err)
	}
}

// unclaimCancelRank is cancel.js UNCLAIM_CANCEL_RANK: the outcome that
// matters most to the operator wins.
var unclaimCancelRank = []string{"none_active", "cancelled", "already_running", "handed_off", "uncertain"}

// cancelForUnclaim is cancel.js cancelForUnclaim (de8abaa0 cancel.js:665-694):
// every active actuation of a valve that leaves the gateway, one at a time
// through the whole-queue cancellation with reason device_unclaimed. An open
// the valve already runs is left to close by itself. The caller holds the
// valve writer.
func (b *backend) cancelForUnclaim(ctx context.Context, eui string, now time.Time) (jsvalue.Value, error) {
	p, str := jsvalue.Property, jsvalue.Str
	eui = jsvalue.Upper(jsvalue.Trim(eui))
	active, err := b.cancellableValves(ctx, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	empty := func(state string, problem jsvalue.Value, results []jsvalue.Value) jsvalue.Value {
		return jsvalue.Obj(p("state", str(state)), p("error", problem), p("results", jsvalue.Arr(results...)),
			p("collateral", jsvalue.Arr()), p("whole_queue_flushed", jsvalue.Bool(false)))
	}
	if len(active) == 0 {
		return empty("none_active", jsvalue.Nil(), nil), nil
	}
	// The lifecycle adapter passes no transport when its ChirpStack client
	// cannot be built.
	if chirpstackClientConfigError() != nil {
		var results []jsvalue.Value
		for _, row := range active {
			results = append(results, jsvalue.Obj(p("expectation_id", str(row.id)), p("outcome", str("not_attempted")), p("error", str("transport_unavailable"))))
		}
		return empty("not_attempted", str("transport_unavailable"), results), nil
	}
	var results, collateral []jsvalue.Value
	flushed := false
	for _, row := range active {
		if row.state == "OBSERVED_RUNNING" {
			results = append(results, jsvalue.Obj(p("expectation_id", str(row.id)), p("outcome", str("already_running")),
				p("error", jsvalue.Nil()), p("expected_close_at", str(row.expectedCloseAt))))
		}
	}
	for _, row := range active {
		if row.state == "OBSERVED_RUNNING" {
			continue
		}
		out, err := b.wholeQueueCancellation(ctx, eui, row.id, "device_unclaimed", now)
		if err != nil {
			out = jsvalue.Obj(p("ok", jsvalue.Bool(false)), p("outcome", str("uncertain")), p("error", str(err.Error())))
		}
		ok := out.Get("ok").Truthy()
		outcome := "cancelled"
		if !ok {
			switch code := dispatchText(out.Get("error")); {
			case out.Get("outcome").Truthy():
				outcome = out.Get("outcome").MustString()
			case code == "actuation_not_active" || code == "no_active_actuation":
				outcome = "none_active"
			default:
				outcome = "uncertain"
			}
		}
		if dispatchText(out.Get("queueScope")) == "full_flush" {
			flushed = true
		}
		for _, c := range out.Get("collateral").List {
			id := c.Get("expectation_id")
			if !slices.ContainsFunc(active, func(a cancellableValve) bool { return id.Kind == jsvalue.String && a.id == id.MustString() }) {
				collateral = append(collateral, c)
			}
		}
		problem := jsvalue.Nil()
		if !ok {
			problem = commandFirst(out.Get("error"))
		}
		results = append(results, jsvalue.Obj(p("expectation_id", str(row.id)), p("outcome", str(outcome)), p("error", problem)))
	}
	state := "none_active"
	var errs []string
	for _, r := range results {
		outcome := r.Get("outcome").MustString()
		if slices.Index(unclaimCancelRank, outcome) > slices.Index(unclaimCancelRank, state) {
			state = outcome
		}
		if outcome == "uncertain" {
			text := "uncertain"
			if e := r.Get("error"); e.Truthy() {
				text = e.MustString()
			}
			errs = append(errs, r.Get("expectation_id").MustString()+": "+text)
		}
	}
	problem := jsvalue.Nil()
	if len(errs) > 0 {
		problem = str(strings.Join(errs, "; "))
	}
	return jsvalue.Obj(p("state", str(state)), p("error", problem), p("results", jsvalue.Arr(results...)),
		p("collateral", jsvalue.Arr(collateral...)), p("whole_queue_flushed", jsvalue.Bool(flushed))), nil
}
