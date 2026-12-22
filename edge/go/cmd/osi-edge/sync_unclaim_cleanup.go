package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

// The post-commit continuation of an unclaim. Production passes
// unclaimCleanup (sync_command_transport.go); a test may pass its own
// callbacks. The cancel and every clear run under the write gate and the
// valve writers the commit held.
type unclaimCleanupAdapter struct {
	scheduleCommandAdapter
	cancel func(string) (jsvalue.Value, error)
	clear  func(string, jsvalue.Value) (jsvalue.Value, error)
}

func (b *backend) applyUnclaimCleanup(ctx context.Context, cmd jsvalue.Value, a unclaimCleanupAdapter) error {
	if a.cancel == nil || a.clear == nil {
		return errors.New("missing unclaim cleanup callbacks")
	}
	return b.runUnclaimCommand(ctx, cmd, a.scheduleCommandAdapter, func(held map[string]struct{}, mutation, ack jsvalue.Value, release func()) jsvalue.Value {
		valve, flight, results := b.unclaimValveWork(held, mutation, a, release)
		if !valve {
			return ack
		}
		next := finalUnclaimAck(ack, flight, results)
		if err := b.amendUnclaimAck(ctx, ack, next, a.now()); err != nil {
			return ack
		}
		return next
	})
}

// errValveWriterExpansion is dispatch.js valve_writer_expansion: work under
// a held writer set reached a valve outside it.
var errValveWriterExpansion = errors.New("cannot expand a held valve writer set")

// holdsValveWriter says whether the committed writer set covers eui.
func holdsValveWriter(held map[string]struct{}, eui string) bool {
	key, ok := normalizeValveDispatchEUI(eui)
	_, in := held[key]
	return ok && in
}

// unclaimValveWork is what follows a committed unclaim, on the cloud and the
// local path, still under the write gate and the valve writers the commit
// held (lifecycle.js:1136-1158): for a valve the in-flight cancel, then
// each clear. A cancel may flush the entire queue, so no other writer may
// put a clear or an open between them. It calls release when done. A clear
// for a valve outside the held set is refused, as dispatch.js
// withValveWriter refuses to expand a held set; it never waits.
//
// A stored EUI that is not 16 hex digits has no writer: lifecycle.js
// uniqueEuis leaves it out of the held set, and cancel.js cancelActuation
// takes the writer only for a 16-hex key. Its cancel still runs, as in 0.9;
// nothing in it reaches the radio (flushPlanQueue and
// pendingConditionalValveFrame refuse the EUI first).
func (b *backend) unclaimValveWork(held map[string]struct{}, mutation jsvalue.Value, a unclaimCleanupAdapter, release func()) (valve bool, flight jsvalue.Value, results []jsvalue.Value) {
	defer release()
	device := mutation.Get("device")
	// #877: a preserved pending removal gets no second cancellation.
	valve = upperTrim(device.Get("type_id").MustString()) == valveType && !mutation.Get("preservedRemoval").Truthy()
	if valve {
		eui := upperTrim(device.Get("deveui").MustString())
		err := errValveWriterExpansion
		if _, dispatchable := normalizeValveDispatchEUI(eui); !dispatchable || holdsValveWriter(held, eui) {
			flight, err = a.cancel(eui)
		}
		if err != nil {
			flight = jsvalue.Obj(jsvalue.Property("state", jsvalue.Str("uncertain")), jsvalue.Property("error", jsvalue.Str("cancel_failed")))
		}
	}
	for _, plan := range mutation.Get("clears").List {
		eui := plan.Get("device_eui")
		var result jsvalue.Value
		err := errValveWriterExpansion
		if holdsValveWriter(held, eui.MustString()) {
			result, err = a.clear(eui.MustString(), plan.Get("revision"))
		}
		if err != nil {
			reason := "transport_failed"
			if errors.Is(err, errValveWriterExpansion) {
				reason = "valve_writer_expansion"
			}
			p := jsvalue.Property
			result = jsvalue.Obj(p("pending", jsvalue.Bool(true)), p("transport_uncertain", jsvalue.Bool(true)), p("device_eui", eui),
				p("revision", plan.Get("revision")), p("reason", jsvalue.Str(reason)), p("error", jsvalue.Str(err.Error())))
		}
		results = append(results, result)
	}
	return valve, flight, results
}

func unclaimFlightNote(flight jsvalue.Value) string {
	switch dispatchText(flight.Get("state")) {
	case "already_running":
		latest := ""
		for _, r := range flight.Get("results").List {
			if dispatchText(r.Get("outcome")) == "already_running" {
				latest = max(latest, dispatchText(r.Get("expected_close_at")))
			}
		}
		note := "open_running: closes by itself"
		if latest != "" {
			note += " at " + latest
		}
		return note
	case "handed_off":
		return "queued_open_may_have_been_sent"
	case "uncertain", "not_attempted":
		note := "in_flight_cancel_" + flight.Get("state").MustString()
		if e := flight.Get("error"); e.Truthy() {
			note += ": " + e.MustString()
		}
		return note
	}
	return ""
}

func finalUnclaimAck(prior, flight jsvalue.Value, results []jsvalue.Value) jsvalue.Value {
	p, str := jsvalue.Property, jsvalue.Str
	cleanup := editCopy(prior.Get("valveCleanup"))
	cleanup.Set(p("in_flight_cancel", flight.Get("state")))
	cleanup.Set(p("in_flight_cancel_error", commandFirst(flight.Get("error"))))
	cleanup.Set(p("final", jsvalue.Bool(true)))
	isTrue := func(v jsvalue.Value) bool { return v.Kind == jsvalue.Boolean && v.Truthy() }
	flushed := isTrue(flight.Get("whole_queue_flushed"))
	outcome := cleanup.Get("outcome").MustString()
	note := ""
	if outcome == "clearing_scheduled" {
		var waiting, failed string
		var sent float64
		for _, r := range results {
			if e := r.Get("device_eui"); nullish(e).Kind != jsvalue.Null && upperTrim(e.MustString()) != cleanup.Get("device_eui").MustString() {
				continue
			}
			sent += r.Get("sent").OrEmpty().MustNumber()
			flush, ready := r.Get("flush"), r.Get("readiness")
			if flush.Get("skipped").Truthy() {
				if waiting == "" {
					waiting = "clear_waits_for: " + commandFirst(flush.Get("phase"), str("owner")).MustString()
				}
			} else if isTrue(flush.Get("ok")) {
				flushed = true
			}
			unavailable := r.Get("pending").Truthy() && dispatchText(r.Get("reason")) == "transport_unavailable"
			if failed == "" && (r.Get("transport_uncertain").Truthy() || dispatchText(ready.Get("state")) == "FAILED" || unavailable) {
				failed = "clear_send_pending: " + commandFirst(r.Get("reason"), ready.Get("reason"), str("retry")).MustString()
			}
		}
		cleanup.Set(p("clearing_downlinks_sent", jsvalue.Num(sent)))
		note = failed
		if waiting != "" {
			note = waiting
		}
	}
	cleanup.Set(p("whole_queue_flushed", jsvalue.Bool(flushed)))
	if extra := unclaimFlightNote(flight); extra != "" {
		if note != "" {
			note += "; "
		}
		note += extra
	}
	cleanup.Set(p("reason", commandFirst(str(note))))
	reason := "valve_cleanup_" + outcome
	if note != "" {
		reason += ": " + note
	}
	ack := editCopy(prior)
	ack.Set(p("valveCleanup", cleanup))
	ack.Set(p("reason", str(reason)))
	ack.Set(p("detail", str(reason)))
	return ack
}

// Only amend the marker we just committed. A delivered provisional ACK
// remains history, so append a follow-up only when no pending row exists.
func (b *backend) amendUnclaimAck(ctx context.Context, prior, next jsvalue.Value, now time.Time) error {
	id, body := prior.Get("commandId").MustString(), rainJSON(next)
	b.writes.RLock()
	defer b.writes.RUnlock()
	return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
		if err := checkCommandPeer(ctx, tx); err != nil {
			return err
		}
		row, err := tx.ExecContext(ctx, `UPDATE applied_commands SET result_detail=? WHERE command_id=? AND command_type=? AND result='APPLIED' AND result_detail=? AND binding_hash IS NULL AND intent_hash IS NULL`, body, id, unclaimCommandType, rainJSON(prior))
		if err != nil {
			return err
		}
		if n, err := row.RowsAffected(); err != nil || n != 1 {
			return errors.New("unclaim marker changed")
		}
		if _, err = tx.ExecContext(ctx, `UPDATE command_ack_outbox SET payload_json=? WHERE command_id=? AND delivered_at IS NULL`, body, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO command_ack_outbox(command_id,payload_json,created_at)
 SELECT ?,?,? WHERE EXISTS (SELECT 1 FROM command_ack_outbox WHERE command_id=?)
 AND NOT EXISTS (SELECT 1 FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL)`, id, body, valveISO(now), id, id)
		return err
	})
}
