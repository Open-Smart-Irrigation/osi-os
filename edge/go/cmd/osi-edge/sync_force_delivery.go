package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/syncoutbox"
)

type forceMarks struct {
	applied, duplicate []jsvalue.Value
	plan               syncoutbox.Plan
	protocol           int
}

// Manual sync counts each stray result and accepts the result alias.
// Reuse the regular classifier for the terminal rejection allowlist.
func classifyForce(ids, data jsvalue.Value) (m forceMarks, err error) {
	defer jsvalue.CatchConversion(&err)
	results := data.Get("results")
	if results.Kind != jsvalue.Array {
		results = data.Get("eventResults")
	}
	groups := make(map[string][]jsvalue.Value, len(ids.List))
	for _, v := range ids.List {
		groups[v.MustString()] = nil
	}
	for _, r := range results.List {
		id := jsvalue.Trim(commandFirst(r.Get("eventUuid"), r.Get("event_uuid")).OrEmpty().MustString())
		if _, ok := groups[id]; !ok || id == "" {
			m.protocol++
			continue
		}
		groups[id] = append(groups[id], r)
	}
	for _, id := range ids.List {
		rows := groups[id.MustString()]
		if len(rows) == 1 {
			r := rows[0]
			status := upperTrim(commandFirst(r.Get("status"), r.Get("result")).OrEmpty().MustString())
			switch status {
			case "APPLIED":
				m.applied = append(m.applied, id)
				continue
			case "DUPLICATE":
				m.duplicate = append(m.duplicate, id)
				continue
			case "RETRYABLE_ERROR":
				m.plan.Retryable = append(m.plan.Retryable, id)
				continue
			case "REJECTED":
				r.Set(jsvalue.Property("status", jsvalue.Str(status)))
				plan, e := syncoutbox.Classify(jsvalue.Num(200), jsvalue.Arr(id), jsvalue.Obj(jsvalue.Property("results", jsvalue.Arr(r))), true)
				if e != nil {
					return m, e
				}
				if len(plan.Rejected) == 1 {
					m.plan.Rejected = append(m.plan.Rejected, plan.Rejected[0])
					continue
				}
			}
		}
		m.protocol++
		m.plan.Retryable = append(m.plan.Retryable, id)
	}
	return m, nil
}

func (x *forceCycle) deliver(stop bool) error {
	p := jsvalue.Property
	body, ids, err := buildOutboxBatch(x.ctx, x.db, x.peer, x.guarded, x.accountChanges.now())
	n := len(ids.List)
	if err != nil {
		query := outboxEligible
		if !x.guarded {
			query += outboxLegacyOnly
		}
		if e := x.db.QueryRowContext(x.ctx, "SELECT count(*) FROM ("+query+" LIMIT 100)", x.accountChanges.now().Unix()).Scan(&n); e != nil {
			return e
		}
	}
	x.outbox.Set(p("selected", jsvalue.Num(float64(n))))
	x.outbox.Set(p("beforeCount", jsvalue.Num(float64(n))))
	var deliveryErr error
	if !stop && n > 0 {
		if err != nil {
			forceAttempt(&x.outbox, 0)
			x.fail(&x.outbox, "outbox", "Invalid outbox payload", 0)
		} else {
			deliveryErr = x.sendEvents(body, ids)
		}
	}
	var after int
	if err := x.db.QueryRowContext(x.ctx, "SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL").Scan(&after); err != nil {
		return err
	}
	x.outbox.Set(p("pendingAfter", jsvalue.Num(float64(after))))
	x.outbox.Set(p("afterCount", jsvalue.Num(float64(after))))
	return deliveryErr
}

func (x *forceCycle) sendEvents(body []byte, ids jsvalue.Value) error {
	if !x.current() {
		return errForceStale
	}
	code, data := postOutbox(x.ctx, x.forceSync.transport, x.peer, x.guarded, body)
	forceAttempt(&x.outbox, code)
	if code < 200 || code >= 300 {
		x.fail(&x.outbox, "outbox", "Outbox delivery failed", code)
		x.invalidate(code)
		return nil
	}
	m, err := classifyForce(ids, data)
	if err != nil {
		x.fail(&x.outbox, "outbox", "Invalid event results", 0)
		return nil
	}
	now := x.accountChanges.now()
	err = x.transaction(func(tx *farmConn) error {
		if e := x.checkPeer(tx); e != nil {
			return e
		}
		if e := markOutbox(x.ctx, tx, syncoutbox.Plan{Delivered: m.applied}, now); e != nil {
			return e
		}
		m.plan.Delivered = m.duplicate
		return markOutbox(x.ctx, tx, m.plan, now)
	})
	if err != nil {
		if errors.Is(err, errForceStale) {
			return err
		}
		x.fail(&x.outbox, "outbox", "Outbox persistence failed", 0)
		return nil
	}
	p := jsvalue.Property
	count := func(k string, n int) jsvalue.Field { return p(k, jsvalue.Num(float64(n))) }
	applied, dup, retry, rejected := len(m.applied), len(m.duplicate), len(m.plan.Retryable), len(m.plan.Rejected)
	codes := jsvalue.Obj()
	var keys []string
	for _, r := range m.plan.Rejected {
		if codes.Get(r.Code).Kind == jsvalue.Undefined {
			keys = append(keys, r.Code)
		}
		codes.Set(p(r.Code, jsvalue.Num(codes.Get(r.Code).Num+1)))
	}
	for k, n := range map[string]int{"applied": applied, "duplicate": dup, "rejected": rejected, "retryable": retry, "protocolErrors": m.protocol, "skipped": dup + retry + rejected, "deliveredCount": applied + dup, "appliedLegacy": applied} {
		x.outbox.Set(count(k, n))
	}
	x.outbox.Set(p("rejectedByCode", codes))
	x.state.Set(count("lastOutboxBatchCount", applied+dup+rejected))
	x.state.Set(count("lastOutboxRetryableCount", retry))
	x.state.Set(count("lastOutboxRejectedCount", rejected))
	if applied+dup > 0 {
		x.state.Set(p("lastOutboxDeliverySuccessAt", x.stamp()))
	}
	if m.protocol > 0 {
		x.fail(nil, "outbox", fmt.Sprintf("%d protocol error(s) in cloud event results", m.protocol), code)
	} else if rejected > 0 {
		slices.Sort(keys)
		var parts []string
		for _, key := range keys[:min(len(keys), 5)] {
			parts = append(parts, key+" x"+codes.Get(key).MustString())
		}
		x.fail(nil, "outbox", fmt.Sprintf("%d event(s) rejected by cloud: %s", rejected, strings.Join(parts, "; ")), code)
	}
	return nil
}

func (x *forceCycle) poll() {
	const source = "pending-commands"
	if !x.current() {
		x.fail(&x.pending, source, "Pending command context is stale", 409)
		return
	}
	code, data := syncJSONRequest(x.ctx, x.forceSync.transport, http.MethodGet, x.peer.server+"/api/v1/sync/gateways/"+x.peer.gateway+"/pending-commands", x.peer.token, nil, true)
	forceAttempt(&x.pending, code)
	if code < 200 || code >= 300 {
		x.fail(&x.pending, source, "Pending command poll failed", code)
		return
	}
	if data.Kind != jsvalue.Array {
		data = data.Get("commands")
	}
	if data.Kind != jsvalue.Array {
		x.fail(&x.pending, source, "Unexpected pending command response", 0)
		return
	}
	// Run Force Sync queues every command but a camel-case FORCE_EDGE_SYNC
	// (sync-force-build:1458 at de8abaa0), WORK_REQUEST_STATUS included: on
	// this path Reject Indefinite Open refuses it, as it is not a
	// registered command type.
	var queue, sources []jsvalue.Value
	for _, raw := range data.List {
		cmd, err := pendingEnvelope(raw)
		if err != nil {
			x.fail(&x.pending, source, "Unexpected pending command response", 0)
			return
		}
		kind := cmd.Get("_pendingCommandEnvelope").Get("commandType")
		if kind.MustString() == "" {
			cmd.Set(jsvalue.Property("commandType", kind))
			cmd.Set(jsvalue.Property("command_type", kind))
		}
		if raw.Get("commandType").Truthy() && kind.MustString() == "FORCE_EDGE_SYNC" {
			continue
		}
		queue = append(queue, cmd)
		sources = append(sources, raw)
	}
	if !x.current() {
		x.fail(&x.pending, source, "Pending command context is stale", 409)
		return
	}
	x.queue, x.sources = queue, sources
	p := jsvalue.Property
	n := jsvalue.Num(float64(len(data.List)))
	x.pending.Set(p("fetchedCount", n))
	x.pending.Set(p("queuedCount", jsvalue.Num(float64(len(queue)))))
	if len(queue) > 0 {
		x.pending.Set(p("appliesAfterResponse", jsvalue.Bool(true)))
		x.pending.Set(p("applyPhase", jsvalue.Str("QUEUED_LOCAL_APPLY")))
	}
	x.state.Set(p("lastPendingCommandPollSuccessAt", x.stamp()))
	x.state.Set(p("lastPendingCommandCount", n))
}
