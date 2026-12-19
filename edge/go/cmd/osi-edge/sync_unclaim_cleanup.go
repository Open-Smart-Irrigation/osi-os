package main

import (
	"context"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
)

// The post-commit continuation of an unclaim. Production passes
// unclaimCleanup (sync_command_transport.go); a test may pass its own
// callbacks. The cancel runs under the write gate and every affected valve
// writer; each clear takes its own.
type unclaimCleanupAdapter struct {
	scheduleCommandAdapter
	cancel func(string) (jsvalue.Value, error)
	clear  func(string, jsvalue.Value) (jsvalue.Value, error)
}

func (b *backend) applyUnclaimCleanup(ctx context.Context, cmd jsvalue.Value, a unclaimCleanupAdapter) error {
	if a.cancel == nil || a.clear == nil {
		return errors.New("missing unclaim cleanup callbacks")
	}
	return b.runUnclaimCommand(ctx, cmd, a.scheduleCommandAdapter, func(held map[string]struct{}, mutation, ack jsvalue.Value) jsvalue.Value {
		device := mutation.Get("device")
		valve := upperTrim(device.Get("type_id").MustString()) == valveType
		var flight jsvalue.Value
		if valve {
			// A cancel may flush the entire queue. Never put a clear ahead of
			// it. The write gate comes before the valve writers, as everywhere.
			b.writes.RLock()
			unlock, err := b.valves.lockPolicy(ctx, held)
			if err != nil {
				b.writes.RUnlock()
				return ack
			}
			func() {
				defer b.writes.RUnlock()
				defer unlock()
				flight, err = a.cancel(upperTrim(device.Get("deveui").MustString()))
			}()
			if err != nil {
				flight = jsvalue.Obj(jsvalue.Property("state", jsvalue.Str("uncertain")), jsvalue.Property("error", jsvalue.Str("cancel_failed")))
			}
		}
		// Each clear takes its own valve writer (unclaimCleanup), as push.js
		// sendPreparedLifecycleClear does.
		var results []jsvalue.Value
		for _, plan := range mutation.Get("clears").List {
			eui := plan.Get("device_eui")
			result, err := a.clear(eui.MustString(), plan.Get("revision"))
			if err != nil {
				p := jsvalue.Property
				result = jsvalue.Obj(p("pending", jsvalue.Bool(true)), p("transport_uncertain", jsvalue.Bool(true)), p("device_eui", eui),
					p("revision", plan.Get("revision")), p("reason", jsvalue.Str("transport_failed")), p("error", jsvalue.Str(err.Error())))
			}
			results = append(results, result)
		}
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
			if failed == "" && (r.Get("transport_uncertain").Truthy() || dispatchText(ready.Get("state")) == "FAILED") {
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
