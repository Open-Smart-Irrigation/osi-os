package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"osi-edge/internal/jsvalue"
)

// The post-commit transport of the local policy writes (api.js
// completePolicyEditTransport, completePauseTransport and the retry send).
// They reuse the valve plan writer, flush and cancellation paths. A disposable
// backend with recordValve or recordPolicy set takes the recorder path
// instead. The cloud policy and unclaim commands run the same functions after
// their ledger commit (sync_command_transport.go).

// sendPreparedPolicyRevision is push.js sendPreparedRevision for a revision
// the request committed. The caller holds the valve writer. A transport
// refusal is part of the result, never an error: the policy write is already
// committed.
func (b *backend) sendPreparedPolicyRevision(ctx context.Context, eui string, revision jsvalue.Value, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	control, err := loadValveControl(ctx, b.db, eui)
	if err == nil {
		err = validatePlanControl(control)
	}
	if err != nil {
		return jsvalue.Value{}, errPlanControlMalformed
	}
	if !revision.Truthy() || !planSameRevision(control.Get("desired_revision"), revision) {
		return jsvalue.Obj(p("obsolete", jsvalue.Bool(true)), p("sent", jsvalue.Num(0))), nil
	}
	result, _, err := b.sendConditionalClear(ctx, eui, control, now, true)
	return result, err
}

// policyFixedConversion is push.js compileAndQueue with force for a valve
// the edit converted: the resend clear while the valve is still conditional,
// otherwise the fixed snapshot, which stays pending for the valve tick.
func (b *backend) policyFixedConversion(ctx context.Context, eui, fallback string, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	var none jsvalue.Value
	schedules, err := queryZones(ctx, b.db, planRowsSQL, eui)
	if err != nil {
		return none, err
	}
	conditional, err := planScheduleMode(ctx, b.db, schedules)
	if err != nil {
		return none, err
	}
	empty := jsvalue.Arr()
	if conditional {
		settings, err := planSettings(ctx, b.db, eui)
		if err != nil {
			return none, err
		}
		var sent, revision, required, predecessors jsvalue.Value
		_, err = b.prepareValveClear(ctx, eui, "resend", now, func(prepared jsvalue.Value, _ []planPush) error {
			revision, required, predecessors = prepared.Get("desired_revision"), prepared.Get("required_push_ids"), prepared.Get("predecessor_push_ids")
			var sendErr error
			sent, _, sendErr = b.sendConditionalClear(ctx, eui, prepared, now, true)
			return sendErr
		})
		if err != nil {
			return none, err
		}
		rows, err := planPushRows(ctx, b.db, eui, required)
		if err != nil {
			return none, err
		}
		days := make([]jsvalue.Value, 7)
		for i := range days {
			days[i] = jsvalue.Arr()
		}
		return jsvalue.Obj(p("compiled", jsvalue.Obj(p("days", jsvalue.Arr(days...)), p("errors", jsvalue.Arr()))),
			p("generation", settings.Get("strega_generation")), p("rows", jsvalue.Arr(rows...)), p("messages", empty),
			p("revision", revision), p("required_push_ids", required),
			p("predecessor_push_ids", predecessors), p("sent", sent)), nil
	}
	snap, err := b.queueFixedSnapshotResult(ctx, eui, fallback, now, jsvalue.Value{}, b.flushPlanQueue, nil)
	if err != nil {
		return none, err
	}
	rows, err := planPushRows(ctx, b.db, eui, jsvalue.Arr(snap.ids...))
	if err != nil {
		return none, err
	}
	flushResult := jsvalue.Nil()
	if snap.flushRan {
		flushResult = snap.flush.wire()
	}
	result := jsvalue.Obj(p("compiled", snap.plan.wire()), p("generation", snap.generation), p("rows", jsvalue.Arr(rows...)),
		p("messages", empty), p("flushed", jsvalue.Bool(snap.flushRan && snap.flush.ok)), p("flushResult", flushResult),
		p("superseded", jsvalue.Num(float64(snap.superseded))), p("deferred", jsvalue.Bool(true)),
		p("transportResults", jsvalue.Arr()), p("requeued", jsvalue.Num(0)))
	if snap.waits.Truthy() {
		result.Set(p("conversion_waits_for", snap.waits))
	}
	return result, nil
}

// planPushRows reads push rows as push.js toRow builds them.
func planPushRows(ctx context.Context, db scheduleQueryer, eui string, ids jsvalue.Value) ([]jsvalue.Value, error) {
	return queryZones(ctx, db, `SELECT push_id,device_eui,purpose,weekday,fport,payload_hex,plan_hash,transport_json FROM valve_schedule_pushes
 WHERE device_eui=? AND push_id IN (SELECT value FROM json_each(?)) ORDER BY rowid`, eui, valveJSON(ids))
}

// completePolicyEditTransport is api.js completePolicyEditTransport and the
// status rule after it. A hard error leaves the request failed after the
// commit, without results or notification, as in 0.9.
func (b *backend) completePolicyEditTransport(ctx context.Context, e *policyEdit) error {
	p := jsvalue.Property
	revisions := []jsvalue.Value{}
	for _, r := range e.result.Get("revisions").List {
		eui := r.Get("device_eui").MustString()
		unlock, err := b.valves.lock(ctx, eui, "")
		if err != nil {
			return err
		}
		result, err := b.sendPreparedPolicyRevision(ctx, eui, r.Get("revision"), e.now)
		unlock()
		if err != nil {
			return err
		}
		revisions = append(revisions, result)
	}
	fixed := []jsvalue.Value{}
	fallback := e.result.Get("policy").Get("timezone").OrEmpty().MustString()
	for _, v := range e.result.Get("fixed_conversions").List {
		eui := v.MustString()
		unlock, err := b.valves.lock(ctx, eui, "")
		if err != nil {
			return err
		}
		result, err := b.policyFixedConversion(ctx, eui, fallback, e.now)
		unlock()
		if err != nil {
			return err
		}
		fixed = append(fixed, result)
	}
	status := 200
	if len(revisions) > 0 || slices.ContainsFunc(fixed, func(f jsvalue.Value) bool {
		return f.Get("pending").Truthy() || len(f.Get("messages").List) > 0
	}) {
		status = 202
	}
	e.result.Set(p("status", jsvalue.Num(float64(status))))
	e.result.Set(p("revision_results", jsvalue.Arr(revisions...)))
	e.result.Set(p("fixed_results", jsvalue.Arr(fixed...)))
	return nil
}

// pauseCancellation is cancel.js cancelActuation with wholeQueue for one
// active expectation: the conditional flush path, under the valve writer.
func (b *backend) pauseCancellation(ctx context.Context, eui, id string, now time.Time) (jsvalue.Value, error) {
	unlock, err := b.valves.lock(ctx, eui, "")
	if err != nil {
		return jsvalue.Value{}, err
	}
	defer unlock()
	return b.wholeQueueCancellation(ctx, eui, id, "conditional_policy_paused", now)
}

// wholeQueueCancellation is cancelActuation with a transport and wholeQueue
// for one named expectation. The caller holds the valve writer; the policy
// pause and the unclaim cleanup (cancelForUnclaim) differ only in reason.
func (b *backend) wholeQueueCancellation(ctx context.Context, eui, id, reason string, now time.Time) (jsvalue.Value, error) {
	p := jsvalue.Property
	refused := func(code string, extra ...jsvalue.Field) jsvalue.Value {
		return jsvalue.Obj(append([]jsvalue.Field{p("ok", jsvalue.Bool(false)), p("error", jsvalue.Str(code))}, append(extra, p("downlinks", jsvalue.Arr()))...)...)
	}
	valve, err := b.findValve(ctx, eui, true)
	if errors.Is(err, sql.ErrNoRows) {
		return refused("not_found"), nil
	}
	if err != nil {
		return jsvalue.Value{}, err
	}
	if valve.kind != valveType {
		return refused("not_a_valve"), nil
	}
	active, err := b.cancellableValves(ctx, eui)
	if err != nil {
		return jsvalue.Value{}, err
	}
	target, _, _, err := b.selectValveCancel(ctx, eui, active, id)
	if err != nil {
		return jsvalue.Value{}, err
	}
	if target.id == "" {
		return refused("no_active_actuation", p("permanent", jsvalue.Bool(false))), nil
	}
	if target.state == "" {
		return refused("actuation_not_active", p("permanent", jsvalue.Bool(true))), nil
	}
	var reply capturedReply
	if err := b.cancelConditionalValve(&reply, ctx, eui, target, reason, now); err != nil {
		return jsvalue.Value{}, err
	}
	body, err := jsvalue.Parse(reply.body.Bytes())
	if err != nil {
		return jsvalue.Value{}, err
	}
	base := []jsvalue.Field{p("downlinks", jsvalue.Arr()), p("expectationId", jsvalue.Str(target.id)),
		p("previousState", jsvalue.Str(target.state)), p("reason", jsvalue.Str(reason)), p("timestamp", jsvalue.Str(valveISO(now)))}
	collateral := body.Get("collateral")
	switch reply.status {
	case 200:
		return jsvalue.Obj(p("ok", jsvalue.Bool(true)), base[0], base[1], base[2], base[3],
			p("queueScope", body.Get("queue_scope")), p("queueItemsKept", jsvalue.Num(0)), p("queueItemsLost", jsvalue.Num(0)),
			p("droppedOpens", body.Get("dropped_opens")), p("chirpstackQueueStatus", body.Get("chirpstack_queue_status")),
			p("outcome", jsvalue.Str("cancelled")), p("pending", jsvalue.Bool(false)), p("collateral", collateral),
			p("transport_uncertain", jsvalue.Bool(false)), base[4]), nil
	case 409:
		return jsvalue.Obj(append(base, p("ok", jsvalue.Bool(false)), p("error", jsvalue.Str("actuation_handed_off")),
			p("permanent", jsvalue.Bool(true)), p("outcome", body.Get("outcome")), p("pending", jsvalue.Bool(true)),
			p("uncertainty", jsvalue.Nil()), p("queueScope", body.Get("queue_scope")), p("queueItemsKept", jsvalue.Num(0)),
			p("queueItemsLost", jsvalue.Num(0)), p("droppedOpens", body.Get("dropped_opens")), p("collateral", collateral))...), nil
	case 503:
		var dropped []jsvalue.Value
		for _, entry := range collateral.List {
			if entry.Get("owner_type").MustString() == "expectation" {
				dropped = append(dropped, entry.Get("expectation_id"))
			}
		}
		return jsvalue.Obj(append(base, p("ok", jsvalue.Bool(false)), p("error", jsvalue.Str("transport_uncertain")),
			p("permanent", jsvalue.Bool(false)), p("outcome", jsvalue.Str("uncertain")), p("pending", jsvalue.Bool(true)),
			p("uncertainty", body.Get("uncertainty")), p("queueScope", jsvalue.Str("flush_uncertain")), p("queueItemsKept", jsvalue.Num(0)),
			p("queueItemsLost", jsvalue.Num(0)),
			p("droppedOpens", jsvalue.Obj(p("count", jsvalue.Num(float64(len(dropped)))), p("expectationIds", jsvalue.Arr(dropped...)))),
			p("collateral", collateral))...), nil
	}
	return jsvalue.Value{}, errors.New("unexpected valve cancellation reply")
}

// capturedReply keeps the reply of the shared cancellation writer, so the
// pause reuses cancelConditionalValve unchanged.
type capturedReply struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capturedReply) Header() http.Header {
	if c.header == nil {
		c.header = http.Header{}
	}
	return c.header
}

func (c *capturedReply) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *capturedReply) Write(data []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(data)
}
