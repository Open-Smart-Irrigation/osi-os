package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"osi-edge/internal/jsvalue"
)

type historyClock struct {
	Epoch    string `json:"epoch"`
	Sequence int64  `json:"sequence"`
	Scope    string `json:"scope"`
}

type historyRank struct {
	Scope string `json:"scope"`
	Order int64  `json:"order"`
}

type historyRepairState struct {
	Version        int           `json:"version"`
	Round          int           `json:"round"`
	Scope          string        `json:"scope,omitempty"`
	Fingerprint    string        `json:"fingerprint,omitempty"`
	BudgetFailures int           `json:"budgetFailures"`
	Unresolved     string        `json:"unresolved,omitempty"`
	StartedAt      string        `json:"startedAt,omitempty"`
	LastRequest    *historyClock `json:"lastRequest,omitempty"`
	AckFence       *historyClock `json:"ackFence,omitempty"`
	LastAckAt      string        `json:"lastAckAt,omitempty"`
	MatchedAt      string        `json:"matchedAt,omitempty"`
	LastExamined   historyRank   `json:"lastExamined"`
}

func repairCheckpoint(table, key string) string {
	return "history_repair_segment:" + rainJSON(jsvalue.Arr(jsvalue.Str(table), jsvalue.Str(key)))
}

func loadRepair(ctx context.Context, tx *farmConn, key string) (historyRepairState, bool, error) {
	var st historyRepairState
	row, err := rainRow(ctx, tx, "SELECT value FROM app_settings WHERE key=?", key)
	if err != nil {
		return st, false, err
	}
	raw := dispatchText(row.Get("value"))
	if raw != "" && raw != "matched" && raw[0] != '[' {
		if err = json.Unmarshal([]byte(raw), &st); err != nil {
			return st, false, err
		}
	}
	if st.Version != 2 {
		st = historyRepairState{Version: 2}
	}
	return st, row.Kind == jsvalue.Object, nil
}

func saveHistorySetting(ctx context.Context, tx *farmConn, key string, v any, now string) error {
	var value any
	if v != nil {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		value = string(raw)
	}
	return historyExecSQL(ctx, tx, `INSERT INTO app_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, value, now)
}

func (w *historyWork) manifestPage(ctx context.Context, tx *farmConn, p *historyProgress) ([]byte, error) {
	row, err := rainRow(ctx, tx, "SELECT value FROM app_settings WHERE key='history_manifest_cursor'")
	if err != nil {
		return nil, err
	}
	after, _ := jsvalue.Parse([]byte(dispatchText(row.Get("value"))))
	names := make([]any, 0, len(durableSources))
	for _, s := range durableSources {
		names = append(names, s.table)
	}
	if w.radio != nil {
		names = append(names, radioHistoryTable)
	}
	page := func(t, k string) error {
		rows, e := tx.QueryContext(ctx, `SELECT table_name,segment_key,hash_version,canonical_row_count,syncable_row_count,quarantined_count,tombstone_count,syncable_payload_hash FROM sync_history_segments
 WHERE peer_node='cloud' AND hash_version=1 AND table_name IN (`+journalPlaceholders(len(names))+`) AND (table_name,segment_key)>(?,?) ORDER BY table_name,segment_key LIMIT 500`, append(names, t, k)...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var m historySegment
			if e = rows.Scan(&m.Table, &m.Key, &m.Version, &m.Count, &m.Syncable, &m.Quarantined, &m.Tombstones, &m.Hash); e != nil {
				return e
			}
			w.sent = append(w.sent, m)
		}
		return rows.Err()
	}
	if err = page(dispatchText(after.Get("t")), dispatchText(after.Get("k"))); err != nil {
		return nil, err
	}
	if len(w.sent) == 0 && after.Kind == jsvalue.Object {
		if err = page("", ""); err != nil {
			return nil, err
		}
	}
	var cursor any
	if len(w.sent) == 500 {
		last := w.sent[499]
		cursor = map[string]string{"t": last.Table, "k": last.Key}
	}
	if err = saveHistorySetting(ctx, tx, "history_manifest_cursor", cursor, w.now); err != nil || len(w.sent) == 0 {
		return nil, err
	}
	peer := w.target.peer
	stamp := jsvalue.Nil()
	if w.target.linkedAt != "" {
		stamp = jsvalue.Str(w.target.linkedAt)
	}
	scope := historyDigest(rainJSON(jsvalue.Arr(jsvalue.Str(peer.gateway), jsvalue.Str(peer.server), jsvalue.Str(peer.user), jsvalue.Num(float64(w.target.id)), stamp)))
	if p.manifest.Epoch == "" {
		p.manifest.Epoch = uuid.NewString()
	}
	p.manifest.Sequence++
	p.manifest.Scope = scope
	w.fence = p.manifest
	return json.Marshal(map[string]any{"gatewayDeviceEui": peer.gateway, "generatedAt": w.now, "segments": w.sent})
}

type repairComparison struct {
	m                  historySegment
	source             durableSource
	key                string
	rank               int64
	requested, matched bool
}

func (w *historyWork) markManifest(ctx context.Context, tx *farmConn, status int, response jsvalue.Value) error {
	comparisons := response.Get("segments")
	if status < 200 || status >= 300 || comparisons.Kind != jsvalue.Array || len(comparisons.List) > 500 {
		w.failure("lastHistoryManifestError", "History manifest delivery failed", status)
		return nil
	}
	deadline := w.clock().Add(2 * time.Second)
	sent := map[string]historySegment{}
	for _, m := range w.sent {
		sent[repairCheckpoint(m.Table, m.Key)] = m
	}
	var work []repairComparison
	rank := historyRank{Scope: w.fence.Scope, Order: 1}
	for _, entry := range comparisons.List {
		key := repairCheckpoint(dispatchText(entry.Get("tableName")), dispatchText(entry.Get("segmentKey")))
		m, ok := sent[key]
		if !ok {
			w.failure("lastHistoryManifestError", "Unknown history segment", status)
			return nil
		}
		requested, fields := entry.Get("repairRequested"), entry.Get("mismatchFields")
		item := repairComparison{m: m, key: key, requested: requested.Bool, matched: requested.Kind == jsvalue.Boolean && !requested.Bool && fields.Kind == jsvalue.Array && len(fields.List) == 0}
		for _, s := range durableSources {
			if s.table == m.Table {
				item.source = s
				break
			}
		}
		if m.Table == radioHistoryTable {
			if w.radio == nil {
				continue
			}
			item.source = radioHistorySource
		}
		prior, _, err := loadRepair(ctx, tx, key)
		if err != nil {
			return err
		}
		if prior.LastExamined.Scope == rank.Scope {
			item.rank = prior.LastExamined.Order
			rank.Order = max(rank.Order, item.rank+1)
		}
		work = append(work, item)
	}
	slices.SortStableFunc(work, func(a, b repairComparison) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.m.Table, b.m.Table), cmp.Compare(a.m.Key, b.m.Key))
	})
	examined, count, added, skipped := 0, 0, 0, 0
	for i, c := range work {
		if examined >= 2000 || added >= 2000 || count >= 32 || !w.clock().Before(deadline) {
			for _, rest := range work[i:] {
				if rest.requested {
					skipped++
				}
			}
			break
		}
		st, _, err := loadRepair(ctx, tx, c.key)
		if err != nil {
			return err
		}
		obsolete := false
		for _, f := range []*historyClock{st.LastRequest, st.AckFence} {
			if f != nil && f.Epoch == w.fence.Epoch && w.fence.Sequence <= f.Sequence {
				obsolete = true
			}
		}
		if obsolete {
			if err = historyExecSQL(ctx, tx, `UPDATE app_settings SET value=json_set(value,'$.lastExamined',json_object('scope',?,'order',max(?,coalesce(json_extract(value,'$.lastExamined.order'),0)+1))) WHERE key=?`, rank.Scope, rank.Order, c.key); err != nil {
				return err
			}
			continue
		}
		count++
		st.LastExamined = rank
		if c.matched {
			if err = c.clear(ctx, tx); err != nil {
				return err
			}
			st = historyRepairState{Version: 2, Scope: rank.Scope, LastExamined: rank, MatchedAt: w.now, LastRequest: &w.fence}
		} else if c.requested && !(st.Unresolved != "" && st.Scope == rank.Scope && st.Fingerprint == c.m.fingerprint()) {
			var pending int
			if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sync_history_dirty_keys"+historyCursorWhere+" AND status='pending'", c.m.Table).Scan(&pending); err != nil {
				return err
			}
			if pending >= 2000 {
				skipped++
			} else {
				limit := 2001 - examined
				if examined == 0 {
					limit = 10001
				}
				rows, e := (historyReader{c.source, w.radio}).segmentRows(ctx, tx, c.m.Key, limit)
				if e != nil && c.m.Table == radioHistoryTable && ctx.Err() == nil {
					// Radio is optional. Leave this comparison pending without
					// rolling back independent farming segments on the page.
					skipped++
					continue
				}
				if e != nil {
					return e
				}
				examined += len(rows)
				switch {
				case len(rows) > 10000:
					st.Scope = rank.Scope
					st.Fingerprint = c.m.fingerprint()
					st.Round = 3
					st.Unresolved = "segment_row_limit"
					st.LastRequest = &w.fence
					if err = c.quarantine(ctx, tx, st, w.now); err != nil {
						return err
					}
				case pending > 0 && pending+len(rows) > 2000:
					skipped++
				case examined > 2000 && examined != len(rows):
					skipped++
					continue
				default:
					n, e := w.repair(ctx, tx, c, &st, rows, deadline)
					if e != nil {
						return e
					}
					added += n
					if st.BudgetFailures > 0 && st.Unresolved == "" {
						skipped++
						st.LastExamined = historyRank{Scope: rank.Scope, Order: c.rank}
					}
				}
			}
		}
		if err = saveHistorySetting(ctx, tx, c.key, st, w.now); err != nil {
			return err
		}
	}
	if err := historyExecSQL(ctx, tx, "DELETE FROM app_settings WHERE key IN (SELECT key FROM app_settings WHERE key>='history_repair_cursor:' AND key<'history_repair_cursor;' ORDER BY key LIMIT 32)"); err != nil {
		return err
	}
	f := jsvalue.Property
	w.patch = jsvalue.Obj(f("lastHistoryManifestAt", jsvalue.Str(w.now)), f("lastHistoryManifestSegmentCount", jsvalue.Num(float64(len(w.sent)))), f("lastHistoryManifestMatched", jsvalue.Bool(response.Get("matched").Bool)), f("lastHistoryManifestRepairCount", jsvalue.Num(float64(added))), f("lastHistoryManifestRepairSkipped", jsvalue.Num(float64(skipped))), f("lastHistoryManifestError", jsvalue.Nil()))
	return nil
}

func (c repairComparison) clear(ctx context.Context, tx *farmConn) error {
	return historyExecSQL(ctx, tx, "DELETE FROM sync_history_quarantine"+historyCursorWhere+" AND history_key=? AND reason='manifest_repair_exhausted'", c.m.Table, "REPAIR_SEGMENT|"+c.m.Key)
}

func (c repairComparison) quarantine(ctx context.Context, tx *farmConn, st historyRepairState, now string) error {
	return historyExecSQL(ctx, tx, `INSERT INTO sync_history_quarantine(peer_node,table_name,history_key,payload_hash,reason,first_seen_at,last_seen_at,attempts)
 VALUES('cloud',?,?,?,'manifest_repair_exhausted',?,?,?) ON CONFLICT(peer_node,table_name,history_key) DO UPDATE SET payload_hash=excluded.payload_hash,reason=excluded.reason,last_seen_at=excluded.last_seen_at,attempts=excluded.attempts`, c.m.Table, "REPAIR_SEGMENT|"+c.m.Key, historyDigest(st.Fingerprint), now, now, max(st.Round, st.BudgetFailures))
}

var errRepairDeadline = errors.New("manifest work deadline")

// A timeout rolls back the current segment only. Keep previously completed
// segments and record the failed attempt against this content generation.
func (w *historyWork) repair(ctx context.Context, tx *farmConn, c repairComparison, state *historyRepairState, rows []jsvalue.Value, deadline time.Time) (int, error) {
	fingerprint := c.m.fingerprint()
	reset := func(st *historyRepairState) error {
		st.Round = 0
		st.BudgetFailures = 0
		st.Unresolved = ""
		return c.clear(ctx, tx)
	}
	apply := func(st *historyRepairState) (int, error) {
		records := make([]historyRecord, 0, len(rows))
		for _, row := range rows {
			if !w.clock().Before(deadline) {
				return 0, errRepairDeadline
			}
			records = append(records, c.source.prepare(w.target.peer.gateway, row))
		}
		fingerprint = buildHistorySegment(c.m.Table, c.m.Key, records).fingerprint()
		changed := st.Fingerprint != fingerprint || st.Scope != w.fence.Scope
		if changed {
			if err := reset(st); err != nil {
				return 0, err
			}
		}
		existing := make([]string, len(records))
		active := false
		for i, r := range records {
			if !w.clock().Before(deadline) {
				return 0, errRepairDeadline
			}
			entry, e := rainRow(ctx, tx, "SELECT status FROM sync_history_dirty_keys"+historyCursorWhere+" AND row_key=?", c.m.Table, r.key)
			if e != nil {
				return 0, e
			}
			existing[i] = dispatchText(entry.Get("status"))
			if existing[i] == "pending" && st.Round > 0 {
				active = true
			}
		}
		if !active && st.Round >= 3 {
			st.Unresolved = "round_limit"
			st.LastRequest = &w.fence
			return 0, c.quarantine(ctx, tx, *st, w.now)
		}
		if !active {
			st.Round++
		}
		n := 0
		for i, r := range records {
			if !w.clock().Before(deadline) {
				return 0, errRepairDeadline
			}
			if existing[i] == "pending" || existing[i] == "rejected" || (existing[i] == "done" && active) {
				continue
			}
			err := historyExecSQL(ctx, tx, `INSERT INTO sync_history_dirty_keys(peer_node,table_name,row_key,change_kind,source_row_id,changed_at,status,attempts,next_attempt_at,last_error)
 VALUES('cloud',?,?,'repair',?,?,'pending',0,NULL,NULL) ON CONFLICT(peer_node,table_name,row_key) DO UPDATE SET change_kind='repair',source_row_id=excluded.source_row_id,changed_at=excluded.changed_at,status='pending',attempts=0,next_attempt_at=NULL,last_error=NULL`, c.m.Table, r.key, rainArg(rows[i].Get("id")), w.now)
			if err != nil {
				return 0, err
			}
			n++
		}
		if !w.clock().Before(deadline) {
			return 0, errRepairDeadline
		}
		st.Scope = w.fence.Scope
		st.Fingerprint = fingerprint
		st.BudgetFailures = 0
		st.LastRequest = &w.fence
		if st.StartedAt == "" {
			st.StartedAt = w.now
		}
		return n, nil
	}
	prior := *state
	if err := historyExecSQL(ctx, tx, "SAVEPOINT history_repair"); err != nil {
		return 0, err
	}
	n, err := apply(state)
	if err == errRepairDeadline {
		if e := historyExecSQL(ctx, tx, "ROLLBACK TO history_repair"); e != nil {
			return 0, e
		}
		*state = prior
		if state.Scope != w.fence.Scope || state.Fingerprint != fingerprint {
			if e := reset(state); e != nil {
				return 0, e
			}
		}
		state.Scope = w.fence.Scope
		state.Fingerprint = fingerprint
		state.BudgetFailures++
		if state.BudgetFailures >= 3 {
			state.Unresolved = "work_deadline"
			if e := c.quarantine(ctx, tx, *state, w.now); e != nil {
				return 0, e
			}
		}
	} else if err != nil {
		return 0, err
	}
	return n, historyExecSQL(ctx, tx, "RELEASE history_repair")
}
