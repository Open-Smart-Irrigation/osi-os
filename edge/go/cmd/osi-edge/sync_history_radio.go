package main

import (
	"context"
	"errors"

	"osi-edge/internal/jsvalue"
)

const radioHistoryTable = "radio_uplinks"

var radioHistorySource = durableSource{radioHistoryTable,
	"SELECT * FROM radio_uplinks WHERE installation_uuid=(SELECT installation_uuid FROM radio_store_identity WHERE singleton_id=1 AND state='ACTIVE')",
	"id", "deveui", "recorded_at"}

// Take the capture mutex before opening a farming transaction. Initialization
// itself needs the farm connection. Neither the store nor a transaction may
// escape this step into the transport callback.
func (w *historyWork) radioStep(ctx context.Context, b *backend, build, manifest bool, p *historyProgress, fn func(*farmConn) error) error {
	target, err := readRefreshTarget(ctx, b.db)
	if err != nil || target.peer.token == "" || (!build && target != w.target) {
		return err
	}
	w.target = target
	run := func() error {
		return b.db.withImmediateTx(ctx, func(tx *farmConn) error {
			current, e := readRefreshTarget(ctx, tx)
			if e != nil || current != target {
				return e
			}
			return fn(tx)
		})
	}
	enabled := radioCaptureEnabled()
	if !manifest {
		if build {
			// Radio precedes device_data once per rotation. Consume its slot even
			// when the separate store is unavailable.
			if !enabled || p.next != 0 || p.radioServed {
				return run()
			}
			p.radioServed = true
		} else if w.source.table != radioHistoryTable {
			return run()
		} else if !enabled {
			return nil
		}
	} else if !enabled {
		return run()
	}

	entered := false
	peer := target.peer
	err = b.radio.use(b, jsvalue.Lower(peer.installation), peer.gateway, func(store *radioCaptureStore) error {
		if e := store.initialize(context.WithoutCancel(ctx), b.db); e != nil {
			return e
		}
		// A cached handle still needs a live, matching marker in both stores.
		farmMarker, e := radioCaptureReadMarker(b.db.QueryRowContext(ctx, radioCaptureMarkerSQL))
		if e != nil {
			return e
		}
		marker, e := radioCaptureReadMarker(store.db.QueryRowContext(ctx, radioCaptureMarkerSQL))
		if e != nil {
			return e
		}
		if marker == nil || farmMarker == nil || *farmMarker != *marker || marker.state != "ACTIVE" || marker.installation != store.installation {
			return errors.New("radio history identity mismatch")
		}
		entered = true
		if build && !manifest {
			if e = store.bridgeHistory(ctx, b.db, target, w.now); e != nil {
				return e
			}
		}
		w.radio = store
		defer func() { w.radio = nil }()
		return run()
	})
	if manifest && !entered && ctx.Err() == nil {
		// A closed or unavailable radio store must not block farm comparisons.
		return run()
	}
	return err
}

// One target transaction per key, followed by a generation-conditional
// source mark. A crash between them leaves a replayable pending source.
func (s *radioCaptureStore) bridgeHistory(ctx context.Context, farm *farmDB, target refreshTarget, now string) error {
	pending, err := s.historyRows(ctx, "SELECT * FROM radio_history_dirty WHERE status='pending' ORDER BY changed_at,history_key LIMIT 100")
	if err != nil {
		return err
	}
	for _, row := range pending {
		key := row.Get("history_key").MustString()
		generation := rainArg(row.Get("generation"))
		err = farm.withImmediateTx(ctx, func(tx *farmConn) error {
			current, e := readRefreshTarget(ctx, tx)
			if e != nil {
				return e
			}
			if current != target || !radioCaptureEnabled() {
				return errors.New("radio history peer changed")
			}
			if e = historyExecSQL(ctx, tx, `INSERT INTO sync_history_dirty_keys(peer_node,table_name,row_key,change_kind,source_row_id,changed_at,status)
 VALUES('cloud','radio_uplinks',?,?,?,?,'pending')
 ON CONFLICT(peer_node,table_name,row_key) DO UPDATE SET change_kind=excluded.change_kind,source_row_id=excluded.source_row_id,changed_at=excluded.changed_at,status='pending'`,
				key, rainArg(row.Get("change_kind")), rainArg(row.Get("source_row_id")), rainArg(row.Get("changed_at"))); e != nil {
				return e
			}
			return historyExecSQL(ctx, tx, `INSERT INTO radio_history_bridge(history_key,generation,status,transferred_at)
 VALUES(?,?,'transferred',?) ON CONFLICT(history_key) DO UPDATE SET generation=max(generation,excluded.generation),status='transferred',transferred_at=excluded.transferred_at`, key, generation, now)
		})
		if err != nil {
			return err
		}
		if _, err = s.db.ExecContext(ctx, "UPDATE radio_history_dirty SET status='transferred' WHERE history_key=? AND generation=?", key, generation); err != nil {
			return err
		}
	}
	return nil
}

func (s *radioCaptureStore) historyRows(ctx context.Context, q string, args ...any) ([]jsvalue.Value, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rowsToValues(&farmRows{Rows: rows})
}

type historyReader struct {
	durableSource
	radio *radioCaptureStore
}

func (r historyReader) rows(ctx context.Context, tx *farmConn, q string, args ...any) ([]jsvalue.Value, error) {
	if r.table != radioHistoryTable {
		return rainRows(ctx, tx, q, args...)
	}
	if r.radio == nil {
		return nil, errors.New("radio history unavailable")
	}
	return r.radio.historyRows(ctx, q, args...)
}

func (r historyReader) one(ctx context.Context, tx *farmConn, q string, args ...any) (jsvalue.Value, error) {
	rows, err := r.rows(ctx, tx, q, args...)
	if err != nil || len(rows) == 0 {
		return jsvalue.Value{}, err
	}
	return rows[0], nil
}
