package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"osi-edge/internal/jsvalue"
)

const historyCursorWhere = " WHERE peer_node='cloud' AND table_name=?"

func (w *historyWork) boundary(v jsvalue.Value) string {
	key := dispatchText(v)
	if w.source.valve() && strings.HasPrefix(key, "VALVE_ACTUATION|") {
		prefix := "VALVE_ACTUATION|" + w.target.peer.gateway + "|"
		if !strings.HasPrefix(key, prefix) {
			return ""
		}
		return strings.TrimPrefix(key, prefix)
	}
	return key
}

func (s durableSource) compare(a, b string) int {
	if s.ids() {
		x, _ := strconv.ParseInt(a, 10, 64)
		y, _ := strconv.ParseInt(b, 10, 64)
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
		return 0
	}
	return slices.Compare(jsvalue.Str(a).Text, jsvalue.Str(b).Text)
}

func (s durableSource) suffix() string {
	if s.ids() {
		return "id"
	}
	return "key"
}

func (s durableSource) cursorRow(ctx context.Context, tx *farmConn) (jsvalue.Value, error) {
	return rainRow(ctx, tx, "SELECT * FROM sync_history_cursors"+historyCursorWhere, s.table)
}

func (s durableSource) tail(ctx context.Context, tx *farmConn, now string) error {
	return historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET state='tail',backfill_completed_at=coalesce(backfill_completed_at,?),next_attempt_at=NULL"+historyCursorWhere, now, s.table)
}

func (w *historyWork) batch(ctx context.Context, tx *farmConn, p *historyProgress) ([]byte, error) {
	sources := durableSources
	if w.radio != nil {
		w.source = radioHistorySource
		sources = append([]durableSource{radioHistorySource}, durableSources...)
	} else {
		w.source = durableSources[p.next]
		p.next = (p.next + 1) % len(durableSources)
		p.radioServed = false
	}
	s := historyReader{w.source, w.radio}
	w.fence = p.manifest
	for _, source := range sources {
		if err := historyExecSQL(ctx, tx, "INSERT INTO sync_history_cursors(peer_node,table_name,state) VALUES('cloud',?,'shadow') ON CONFLICT DO NOTHING", source.table); err != nil {
			return nil, err
		}
	}
	c, err := s.cursorRow(ctx, tx)
	if err != nil {
		return nil, err
	}
	if dispatchText(c.Get("next_attempt_at")) > w.now {
		return nil, nil
	}
	state := dispatchText(c.Get("state"))
	if !c.Get("shadow_completed_at").Truthy() && state != "shadow" {
		state = "shadow"
		if err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET state='shadow'"+historyCursorWhere, s.table); err != nil {
			return nil, err
		}
	}
	w.phase = state
	highCol := "snapshot_high_" + s.suffix()
	high := c.Get(highCol)
	if high.Kind == jsvalue.Null {
		row, e := s.one(ctx, tx, "SELECT max("+s.cursor+") AS high FROM ("+s.query+")")
		if e != nil {
			return nil, e
		}
		value := dispatchText(row.Get("high"))
		if s.ids() && value == "" {
			value = "0"
		}
		high = jsvalue.Str(value)
		if err = historyExecSQL(ctx, tx, "UPDATE sync_history_cursors SET "+highCol+"=?,backfill_started_at=coalesce(backfill_started_at,?),last_error=NULL"+historyCursorWhere, value, w.now, s.table); err != nil {
			return nil, err
		}
	}
	prefix := "last_acked_"
	if state == "shadow" {
		prefix = "last_shadow_acked_"
	}
	after := w.boundary(c.Get(prefix + s.suffix()))
	complete := s.compare(after, high.MustString()) >= 0
	if state == "backfill" && complete {
		return nil, s.tail(ctx, tx, w.now)
	}
	if s.ids() && after == "" {
		after = "0"
	}
	q := s.selectSQL() + " WHERE " + s.cursor + ">?"
	args := []any{after}
	if state != "tail" {
		q += " AND " + s.cursor + "<=?"
		args = append(args, high.MustString())
	}
	q += " ORDER BY " + s.cursor
	if state == "tail" {
		skip := false
		if p.repairTurn[s.table] {
			row, e := s.one(ctx, tx, q+" LIMIT 1", args...)
			if e != nil {
				return nil, e
			}
			skip = row.Kind == jsvalue.Object
		}
		if err = w.loadDirty(ctx, tx, skip); err != nil {
			return nil, err
		}
	}
	if len(w.records) == 0 {
		rows, e := s.rows(ctx, tx, q+" LIMIT 250", args...)
		if e != nil {
			return nil, e
		}
		if len(rows) == 0 && state != "shadow" {
			return nil, nil
		}
		w.emptyComplete = len(rows) == 0 && complete
		for _, row := range rows {
			w.records = append(w.records, s.prepare(w.target.peer.gateway, row))
		}
	}
	if p.repairTurn == nil {
		p.repairTurn = map[string]bool{}
	}
	p.repairTurn[s.table] = w.phase == "repair"
	rows := make([]jsvalue.Value, 0, len(w.records))
	f := jsvalue.Property
	for _, r := range w.records {
		rows = append(rows, jsvalue.Obj(f("historyKey", jsvalue.Str(r.key)), f("naturalKey", jsvalue.Str(r.natural)), f("payloadHash", jsvalue.Str(r.hash)), f("payload", r.payload)))
	}
	id, key := c.Get("snapshot_high_id"), c.Get("snapshot_high_key")
	if s.ids() {
		id = high
	} else {
		key = high
	}
	ack := c.Get(prefix + "key")
	if s.valve() && ack.Kind != jsvalue.Null {
		ack = jsvalue.Nil()
		if after != "" {
			ack = jsvalue.Str(after)
		}
	}
	cursor := jsvalue.Obj(f("state", jsvalue.Str(state)), f("snapshot_high_id", id), f("snapshot_high_key", key), f("last_acked_id", c.Get(prefix+"id")), f("last_acked_key", ack), f("batchSize", jsvalue.Num(250)))
	w.batchID = strconv.FormatInt(w.clock().UnixMilli(), 36) + "-" + s.table
	return []byte(rainJSON(jsvalue.Obj(f("protocolVersion", jsvalue.Num(1)), f("gatewayDeviceEui", jsvalue.Str(w.target.peer.gateway)), f("batchId", jsvalue.Str(w.batchID)), f("tableName", jsvalue.Str(s.table)), f("phase", jsvalue.Str(w.phase)), f("hashVersion", jsvalue.Num(1)), f("cursor", cursor), f("rows", jsvalue.Arr(rows...))))), nil
}

func (w *historyWork) loadDirty(ctx context.Context, tx *farmConn, skip bool) error {
	s := historyReader{w.source, w.radio}
	started := w.clock()
	rows, err := rainRows(ctx, tx, "SELECT * FROM sync_history_dirty_keys"+historyCursorWhere+" AND status='pending' AND (next_attempt_at IS NULL OR next_attempt_at<=?) AND (?=0 OR change_kind<>'repair') ORDER BY changed_at,row_key LIMIT 250", s.table, w.now, skip)
	if err != nil || len(rows) == 0 {
		return err
	}
	kind := dispatchText(rows[0].Get("change_kind"))
	if kind != "repair" {
		rows = rows[:min(50, len(rows))]
	}
	rows = slices.DeleteFunc(rows, func(v jsvalue.Value) bool { return dispatchText(v.Get("change_kind")) != kind })
	slices.SortStableFunc(rows, func(a, b jsvalue.Value) int {
		return historyOrder(a.Get("row_key").MustString(), b.Get("row_key").MustString())
	})
	w.dirty = map[string][]jsvalue.Value{}
	for i, d := range rows {
		if i > 0 && w.clock().Sub(started) >= 200*time.Millisecond {
			break
		}
		key := d.Get("row_key").MustString()
		row, e := s.lookup(ctx, tx, key)
		if e != nil {
			return e
		}
		if row.Kind == jsvalue.Undefined {
			change := "status='dropped',attempts=attempts+1,last_error='source row missing'"
			if s.valve() {
				parts := strings.SplitN(key, "|", 3)
				if len(parts) == 3 {
					exists, e := rainRow(ctx, tx, "SELECT 1 AS found FROM valve_actuation_expectations WHERE expectation_id=?", parts[2])
					if e != nil {
						return e
					}
					if exists.Kind == jsvalue.Object {
						change = "status='done',last_error=NULL"
					}
				}
			}
			if err = historyExecSQL(ctx, tx, "UPDATE sync_history_dirty_keys SET "+change+",next_attempt_at=NULL"+historyCursorWhere+" AND row_key=? AND status='pending' AND changed_at=?", s.table, key, rainArg(d.Get("changed_at"))); err != nil {
				return err
			}
			continue
		}
		r := s.prepare(w.target.peer.gateway, row)
		if len(w.dirty[r.key]) == 0 {
			w.records = append(w.records, r)
		}
		w.dirty[r.key] = append(w.dirty[r.key], d)
	}
	if len(w.records) > 0 {
		slices.SortStableFunc(w.records, func(a, b historyRecord) int { return historyOrder(a.key, b.key) })
		w.phase = "derived"
		if s.ids() {
			w.phase = "correction"
		}
		if kind == "repair" {
			w.phase = "repair"
		}
	}
	return nil
}
