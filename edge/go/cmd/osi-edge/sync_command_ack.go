package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

type commandAckRow struct {
	id       int64
	key, raw string
	retries  int
}
type commandAckGroup struct {
	payload  jsvalue.Value
	rows     []commandAckRow
	conflict bool
}

func loadCommandAcks(ctx context.Context, tx *farmConn) ([]*commandAckGroup, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,command_id,payload_json,retry_count FROM command_ack_outbox WHERE delivered_at IS NULL ORDER BY created_at,id LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []*commandAckGroup
	byKey := map[string]*commandAckGroup{}
	for rows.Next() {
		var row commandAckRow
		if err := rows.Scan(&row.id, &row.key, &row.raw, &row.retries); err != nil {
			return nil, err
		}
		payload := jsvalue.Obj()
		if row.raw != "" {
			v, e := jsvalue.Parse([]byte(row.raw))
			if e != nil {
				continue
			}
			payload = v
		}
		g := byKey[row.key]
		if row.key == "" || g == nil {
			g = &commandAckGroup{payload: payload}
			groups = append(groups, g)
			byKey[row.key] = g
		} else if g.rows[0].raw != row.raw {
			g.conflict = true
		}
		g.rows = append(g.rows, row)
	}
	return groups, rows.Err()
}

// Compare the queued bytes again after the request. A replacement must
// never inherit the result of a different upload.
func (r commandAckRow) mark(ctx context.Context, tx *farmConn, at string, terminal, retry bool, reason string) error {
	var delivered, last any
	n := r.retries
	if retry {
		n++
		if n >= 20 {
			terminal = true
			reason = "dead_letter: retry_cap_exceeded - " + reason
		}
	}
	if terminal {
		delivered = at
	}
	if reason != "" {
		last = reason
	}
	_, err := tx.ExecContext(ctx, `UPDATE command_ack_outbox SET delivered_at=?,last_error=?,retry_count=?
 WHERE id=? AND delivered_at IS NULL AND command_id=? AND payload_json=? AND retry_count=?`, delivered, last, n, r.id, r.key, r.raw, r.retries)
	return err
}

func correlateCommandAcks(batch []commandAckRow, reply jsvalue.Value) map[int64]jsvalue.Value {
	matched := map[int64]jsvalue.Value{}
	seen := map[string]bool{}
	keyed := map[string][]int64{}
	for _, r := range batch {
		if r.key != "" {
			keyed[r.key] = append(keyed[r.key], r.id)
		}
	}
	for _, entry := range reply.Get("results").List {
		id := entry.Get("commandId")
		if id.Kind == jsvalue.Null || id.Kind == jsvalue.Undefined {
			continue
		}
		key, err := id.CoerceString()
		if err != nil {
			continue
		}
		if seen[key] {
			entry = jsvalue.Obj(jsvalue.Property("status", jsvalue.Str("AMBIGUOUS_RESULT")))
		}
		seen[key] = true
		ids := keyed[key]
		if len(ids) == 0 {
			// Older responses identify a local row by number.
			n, _ := jsvalue.Str(key).CoerceNumber()
			for _, r := range batch {
				if float64(r.id) == n {
					ids = []int64{r.id}
					break
				}
			}
		}
		for _, local := range ids {
			matched[local] = entry
		}
	}
	return matched
}

// Keep remote free text out of diagnostic state and durable errors.
func commandAckOutcome(code int, entry jsvalue.Value) (terminal, retry, dead bool, reason string) {
	switch code {
	case 400, 404, 409, 413, 415, 422:
		return true, false, true, fmt.Sprintf("dead_letter: http %d", code)
	}
	if code < 200 || code >= 300 {
		return false, false, false, fmt.Sprintf("transport: http %d", code)
	}
	if entry.Kind == jsvalue.Undefined {
		return false, true, false, "missing_result_entry"
	}
	if entry.Get("terminal").Bool {
		return true, false, false, ""
	}
	text, _ := entry.Get("status").OrEmpty().CoerceString()
	status := jsvalue.Upper(text)
	switch status {
	case "ACKED", "NACKED", "EXPIRED", "CONFLICT", "PENDING", "STALE", "UNKNOWN":
		return true, false, false, ""
	case "CORRELATION_MISMATCH", "UNKNOWN_RESULT":
		return true, false, true, "dead_letter: " + status
	case "ERROR", "LEASE_MISMATCH", "AMBIGUOUS_RESULT", "RETRYABLE":
		return false, true, false, status
	default:
		return false, true, false, "unspecified"
	}
}

// Each local phase owns the generation and validates the peer inside
// its transaction. The transport runs outside both locks and SQLite.
func (b *backend) runCommandAcks(ctx context.Context, tr http.RoundTripper, clock func() time.Time, prior jsvalue.Value) (result outboxResult, err error) {
	if tr == nil || commandPaused(prior) {
		return result, nil
	}
	d := &b.outboxDelivery
	gen := d.claim(clock(), false)
	if gen == 0 {
		return result, nil
	}
	defer d.release(gen, &result)
	var target refreshTarget
	var batch []commandAckRow
	var body []byte
	phase := func(build bool, code int, reply jsvalue.Value) error {
		b.writes.RLock()
		defer b.writes.RUnlock()
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.generation != gen {
			return nil
		}
		now := clock()
		stamp := jsdate.ISOString(now)
		dead := 0
		err := b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			current, e := readRefreshTarget(ctx, tx)
			if e != nil || current.peer.token == "" {
				return e
			}
			if build {
				if d.commandPeer != (dispatchPeer{}) && d.commandPeer != dispatchPeerOf(current) {
					return nil
				}
				target = current
				groups, e := loadCommandAcks(ctx, tx)
				if e != nil {
					return e
				}
				var acks []jsvalue.Value
				for _, g := range groups {
					if g.conflict {
						for _, r := range g.rows {
							if e := r.mark(ctx, tx, stamp, false, true, "conflicting_local_acks: queued rows for this commandId disagree"); e != nil {
								return e
							}
							if r.retries+1 >= 20 {
								dead++
							}
						}
						continue
					}
					acks = append(acks, g.payload)
					batch = append(batch, g.rows...)
				}
				body, e = jsvalue.Stringify(jsvalue.Obj(jsvalue.Property("acks", jsvalue.Arr(acks...))))
				return e
			}
			if current != target {
				return nil
			}
			answers := correlateCommandAcks(batch, reply)
			for _, r := range batch {
				done, retry, rejected, why := commandAckOutcome(code, answers[r.id])
				if e := r.mark(ctx, tx, stamp, done, retry, why); e != nil {
					return e
				}
				if rejected {
					dead++
				}
			}
			return nil
		})
		if err == nil && dead > 0 {
			result.patch = d.commands.failure(now, "commandAck", fmt.Sprintf("Command ACK dead-letter: %d", dead), code)
		}
		return err
	}
	if err = phase(true, -1, jsvalue.Value{}); err != nil || len(batch) == 0 {
		return result, err
	}
	current, err := readRefreshTarget(ctx, b.db)
	if err != nil || current != target {
		return result, err
	}
	d.mu.Lock()
	active := d.generation == gen
	d.mu.Unlock()
	if !active || diagnosticRestartPending() {
		return result, nil
	}
	code, reply := postSyncJSON(ctx, tr, commandEndpoint(target, "/command-acks"), target.peer.token, body, true)
	err = phase(false, code, reply)
	return result, err
}
