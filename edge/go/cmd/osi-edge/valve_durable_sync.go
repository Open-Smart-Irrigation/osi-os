package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"osi-edge/internal/jsvalue"
)

// durableRestoreTimeout bounds the reset to synchronous=NORMAL.
const durableRestoreTimeout = 5 * time.Second

// beginDurableTx is BeginTx for the last commit before a frame that may open a
// valve is handed to ChirpStack. farming.db runs in WAL mode with
// synchronous=NORMAL, where a commit survives a process crash but a power cut
// can take it back. The next start would then find no attempt and open the
// valve a second time. Under FULL the commit returns only after the WAL is on
// disk. That sync covers the whole WAL, so the reservation committed before it
// under NORMAL is on disk too.
//
// The level is set before BEGIN, because SQLite refuses to change it inside a
// transaction, and read back, because modernc skips a statement whose context
// is already cancelled without an error. Any failure here, or in Commit, must
// stop the send.
//
// The connection returns to NORMAL when the transaction ends, on a context
// that the caller's cancellation does not reach. A failed reset is logged and
// the commit's result stands. The connection is then dropped, because the
// backend has only one and a CLOSE must not find it at FULL; the pool opens the
// next one with synchronous(NORMAL).
func (db *farmDB) beginDurableTx(ctx context.Context) (*farmTx, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var tx *sql.Tx
	release := sync.OnceFunc(func() {
		defer conn.Close()
		if tx != nil {
			// Commit leaves the transaction open when its context has ended.
			// After any other Commit or Rollback this does nothing.
			tx.Rollback()
		}
		work, stop := context.WithTimeout(context.WithoutCancel(ctx), durableRestoreTimeout)
		defer stop()
		if _, err := conn.ExecContext(work, "PRAGMA synchronous=NORMAL"); err != nil {
			log.Printf("valve claim: synchronous=NORMAL not restored, connection dropped: %v", err)
			conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	})
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		release()
		return nil, fmt.Errorf("valve claim: set synchronous=FULL: %w", err)
	}
	var level int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&level); err != nil || level != 2 {
		release()
		return nil, errors.Join(fmt.Errorf("valve claim: synchronous is %d, want 2 (FULL)", level), err)
	}
	tx, err = conn.BeginTx(ctx, nil)
	if err != nil {
		release()
		return nil, err
	}
	return &farmTx{Tx: tx, release: release}, nil
}

// beginValveClaim starts the transaction that records an attempt. Only a frame
// that may open the valve waits for the disk: a failing sync must never delay
// or refuse a CLOSE.
func (db *farmDB) beginValveClaim(ctx context.Context, mayOpen bool) (*farmTx, error) {
	if mayOpen {
		return db.beginDurableTx(ctx)
	}
	return db.BeginTx(ctx, nil)
}

// opaqueClaimMayOpen reports whether an opaque frame may open the valve:
// valveOpaqueMayOpen (partial opening on 27, flushing on 28, timed opens on 2)
// and any frame actuatingValveEffect classifies as MAY_END_OPEN or
// SELF_CLOSING_OPEN (permanent open on port 1 0x31, and timed CLOSE on port 2
// 0x20/0x40/0x80 which re-opens the valve after its dry interval). Plain CLOSE
// (CLOSE_ONLY), partial close, intervals and magnet mode do not.
func opaqueClaimMayOpen(entry jsvalue.Value, frame []byte) bool {
	if class, _ := actuatingValveEffect(entry.Get("fPort").MustNumber(), frame); class == "MAY_END_OPEN" || class == "SELF_CLOSING_OPEN" {
		return true
	}
	return valveOpaqueMayOpen(entry)
}
