package main

import (
	"context"
	"slices"
	"strconv"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

func (w *historyWork) markBatch(ctx context.Context, tx *farmConn, status int, response jsvalue.Value) error {
	s := historyReader{w.source, w.radio}
	cursor, err := s.cursorRow(ctx, tx)
	if err != nil {
		return err
	}
	retry := func(reason string) error {
		n := int(cursor.Get("retry_count").Num) + 1
		next := jsdate.ISOString(w.clock().Add(time.Second << min(max(0, n), 8)))
		w.failure("lastHistorySyncError", reason, status)
		return historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET retry_count=?,next_attempt_at=?,last_error=?,last_batch_id=?,last_batch_at=?"+historyCursorWhere, n, next, reason, w.batchID, w.now, s.table)
	}
	if status < 200 || status >= 300 || response.Kind != jsvalue.Object {
		return retry("History batch delivery failed")
	}
	shadow := w.phase == "shadow"
	confirmed := response.Get("durableMirrorConfirmed").Bool && jsvalue.Lower(dispatchText(response.Get("phase"))) == w.phase
	if !shadow && !confirmed {
		return retry("durable mirror confirmation missing or phase mismatch")
	}
	ack := w.boundary(response.Get("ackedThroughKey"))
	if s.ids() {
		value := response.Get("ackedThroughId")
		ack = dispatchText(value)
		if n, e := strconv.ParseInt(ack, 10, 64); e != nil || n < 0 || !(value.Kind == jsvalue.String || deliveryInteger(value)) {
			ack = ""
		}
	}
	message, next := "", ""
	isolated := false
	accepted := map[string]bool{}
	for _, item := range response.Get("results").List {
		key := dispatchText(item.Get("historyKey"))
		switch dispatchText(item.Get("status")) {
		case "APPLIED", "UPDATED", "DUPLICATE", "QUARANTINED":
			accepted[key] = true
		case "REJECTED_PERMANENT":
			if message != "" {
				continue
			}
			reason := dispatchText(item.Get("reason"))
			if reason == "" {
				reason = "rejected"
			}
			message = "permanent: " + reason
			next = "9999-12-31T00:00:00.000Z"
			if len(w.dirty[key]) > 0 && (reason == "hash_mismatch" || reason == "out_of_order_history_key") {
				isolated = true
				next = ""
				for _, d := range w.dirty[key] {
					if err = historyExecSQL(ctx, tx, `UPDATE sync_history_dirty_keys SET attempts=attempts+1,last_error=?,next_attempt_at=?,status=CASE WHEN attempts+1>=3 THEN 'rejected' ELSE status END`+historyCursorWhere+" AND row_key=? AND status='pending' AND changed_at=?", message, jsdate.ISOString(w.clock().Add(300*time.Second)), s.table, rainArg(d.Get("row_key")), rainArg(d.Get("changed_at"))); err != nil {
						return err
					}
				}
			}
		}
	}
	if ack == "" && !isolated && !w.emptyComplete {
		if message == "" {
			message = "missing ACK boundary"
		}
		return retry(message)
	}
	high := cursor.Get("snapshot_high_" + s.suffix())
	complete := s.compare(ack, dispatchText(high)) >= 0
	f := jsvalue.Property
	if shadow {
		if ack != "" {
			err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET last_shadow_acked_"+s.suffix()+"=?,last_shadow_error=?,last_batch_id=?,last_batch_at=?,retry_count=0,next_attempt_at=?"+historyCursorWhere, ack, rainTextArg(message), w.batchID, w.now, rainTextArg(next), s.table)
			if err != nil {
				return err
			}
		}
		if confirmed && (complete || w.emptyComplete) && next == "" {
			err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET state='backfill',shadow_completed_at=coalesce(shadow_completed_at,?),durable_enabled_at=coalesce(durable_enabled_at,?),last_shadow_error=NULL,next_attempt_at=NULL"+historyCursorWhere, w.now, w.now, s.table)
		}
		w.patch = jsvalue.Obj(f("lastHistoryShadowSyncAt", jsvalue.Str(w.now)), f("lastHistoryShadowTable", jsvalue.Str(s.table)), f("lastHistoryServerDurableConfirmed", jsvalue.Bool(confirmed)))
		return err
	}
	// A correction acknowledges a version of a row, never a stream offset.
	if w.phase == "tail" || w.phase == "backfill" {
		col := "last_acked_" + s.suffix()
		previous := w.boundary(cursor.Get(col))
		if s.compare(previous, ack) > 0 {
			ack = previous
		}
		if err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET "+col+"=?"+historyCursorWhere, ack, s.table); err != nil {
			return err
		}
	}
	if err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET last_batch_id=?,last_batch_at=?,last_error=?,retry_count=0,next_attempt_at=?"+historyCursorWhere, w.batchID, w.now, rainTextArg(message), rainTextArg(next), s.table); err != nil {
		return err
	}
	// In record order, as in 0.9: it sets the row order of
	// sync_history_segments.
	var segments []string
	for _, r := range w.records {
		if r.segment != "" && !slices.Contains(segments, r.segment) {
			segments = append(segments, r.segment)
		}
		for _, d := range w.dirty[r.key] {
			if !accepted[r.key] && !accepted[dispatchText(d.Get("row_key"))] {
				continue
			}
			current, e := s.lookup(ctx, tx, r.key)
			if e != nil {
				return e
			}
			if current.Kind == jsvalue.Undefined {
				continue
			}
			fresh := s.prepare(w.target.peer.gateway, current)
			if fresh.hash != r.hash || (s.table == radioHistoryTable && current.Get("dirty_generation").Num != r.payload.Get("dirty_generation").Num) {
				continue
			}
			q := "UPDATE sync_history_dirty_keys SET status='done',last_error=NULL,next_attempt_at=NULL" + historyCursorWhere + " AND row_key=? AND status='pending' AND changed_at=?"
			args := []any{s.table, rainArg(d.Get("row_key")), rainArg(d.Get("changed_at"))}
			if s.table == radioHistoryTable {
				q += " AND EXISTS(SELECT 1 FROM radio_history_bridge rb WHERE rb.history_key=sync_history_dirty_keys.row_key AND rb.generation=?)"
				args = append(args, rainArg(r.payload.Get("dirty_generation")))
			}
			res, e := tx.ExecContext(ctx, q, args...)
			if e != nil {
				return e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return e
			}
			if n > 0 {
				key := repairCheckpoint(s.table, fresh.segment)
				state, found, e := loadRepair(ctx, tx, key)
				if e != nil {
					return e
				}
				if found {
					state.LastAckAt = w.now
					if w.fence.Epoch != "" {
						state.AckFence = &w.fence
					}
					if e = saveHistorySetting(ctx, tx, key, state, w.now); e != nil {
						return e
					}
				}
			}
		}
	}
	for _, key := range segments {
		if err = w.recompute(ctx, tx, key, rainArg(cursor.Get("snapshot_high_id"))); err != nil {
			return err
		}
	}
	w.patch = jsvalue.Obj(f("lastHistoryDurableAckAt", jsvalue.Str(w.now)), f("lastHistoryTable", jsvalue.Str(s.table)), f("lastHistorySyncError", jsvalue.Nil()))
	if message != "" {
		w.failure("lastHistorySyncError", message, status)
	}
	if w.phase == "backfill" && complete && next == "" {
		return s.tail(ctx, tx, w.now)
	}
	return nil
}

func (w *historyWork) recompute(ctx context.Context, tx *farmConn, key string, high any) error {
	s := historyReader{w.source, w.radio}
	rows, err := s.segmentRows(ctx, tx, key, -1)
	if err != nil {
		return err
	}
	prepared := make([]historyRecord, 0, len(rows))
	for _, row := range rows {
		r := s.prepare(w.target.peer.gateway, row)
		prepared = append(prepared, r)
		if r.reason != "" {
			err = historyExecSQL(ctx, tx, `INSERT INTO sync_history_quarantine(peer_node,table_name,history_key,payload_hash,reason,first_seen_at,last_seen_at,attempts)
 VALUES('cloud',?,?,?,?,?,?,1) ON CONFLICT(peer_node,table_name,history_key) DO UPDATE SET payload_hash=excluded.payload_hash,reason=excluded.reason,last_seen_at=excluded.last_seen_at,attempts=attempts+1`, s.table, r.key, r.hash, r.reason, w.now, w.now)
			if err != nil {
				return err
			}
		}
	}
	m := buildHistorySegment(s.table, key, prepared)
	return historyExecSQL(ctx, tx, `INSERT INTO sync_history_segments(peer_node,table_name,segment_key,hash_version,canonical_row_count,syncable_row_count,syncable_payload_hash,quarantined_count,tombstone_count,covered_max_id,computed_at)
 VALUES('cloud',?,?,1,?,?,?,?,0,?,?) ON CONFLICT(peer_node,table_name,segment_key,hash_version) DO UPDATE SET canonical_row_count=excluded.canonical_row_count,syncable_row_count=excluded.syncable_row_count,syncable_payload_hash=excluded.syncable_payload_hash,quarantined_count=excluded.quarantined_count,tombstone_count=0,covered_max_id=excluded.covered_max_id,computed_at=excluded.computed_at`, s.table, key, m.Count, m.Syncable, m.Hash, m.Quarantined, high, w.now)
}
