package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
)

const syncStatePendingOutboxQuery = `SELECT COUNT(*) AS pending_outbox_count,
	MIN(occurred_at) AS oldest_pending_outbox_at, MAX(occurred_at) AS newest_pending_outbox_at
	FROM sync_outbox WHERE delivered_at IS NULL AND rejected_at IS NULL`

// The single MAX makes SQLite take both bare columns from a maximum row.
// Equal maxima retain SQLite's scan-dependent choice, as in sync-state-build.
const syncStateRejectedOutboxQuery = `SELECT COUNT(*) AS rejected_outbox_count,
	SUM(CASE WHEN rejected_at >= ? THEN 1 ELSE 0 END) AS rejected_last_24h,
	MAX(rejected_at) AS last_rejected_at, op AS last_rejected_op, rejection_reason AS last_rejection_reason
	FROM sync_outbox WHERE rejected_at IS NOT NULL`

const syncStateCloudCursorQuery = `SELECT last_full_backfill_at,last_event_at
	FROM sync_cursor WHERE peer_node = 'cloud' LIMIT 1`

// readSyncStateOutbox contributes the durable fields in sync-state-build's
// payload. now is the clock sample used for the inclusive 24-hour cutoff.
func readSyncStateOutbox(ctx context.Context, db *farmDB, now time.Time) ([]jsvalue.Field, error) {
	var pending, oldest, newest storedValue
	if err := db.QueryRowContext(ctx, syncStatePendingOutboxQuery).Scan(&pending, &oldest, &newest); err != nil {
		return nil, err
	}

	cutoff := jsdate.ISOString(now.Add(-24 * time.Hour))
	var rejected, recent, rejectedAt, rejectedOp, reason storedValue
	if err := db.QueryRowContext(ctx, syncStateRejectedOutboxQuery, cutoff).
		Scan(&rejected, &recent, &rejectedAt, &rejectedOp, &reason); err != nil {
		return nil, err
	}

	var bootstrapAt, mirroredAt storedValue
	if err := db.QueryRowContext(ctx, syncStateCloudCursorQuery).Scan(&bootstrapAt, &mirroredAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	lastRejection := jsvalue.Nil()
	if rejectedAt.truthy() {
		lastRejection = jsvalue.Obj(
			jsvalue.Property("at", rejectedAt.json()),
			jsvalue.Property("op", rejectedOp.orNull()),
			jsvalue.Property("reason", reason.orNull()),
		)
	}
	return []jsvalue.Field{
		jsvalue.Property("pendingOutboxCount", jsvalue.Num(pending.number())),
		jsvalue.Property("pendingOutboxOldestAt", oldest.orNull()),
		jsvalue.Property("pendingOutboxNewestAt", newest.orNull()),
		jsvalue.Property("rejectedOutboxCount", jsvalue.Num(rejected.number())),
		jsvalue.Property("rejectedLast24h", jsvalue.Num(recent.number())),
		jsvalue.Property("lastRejection", lastRejection),
		jsvalue.Property("lastBootstrapSuccessAt", bootstrapAt.orNull()),
		jsvalue.Property("lastMirroredEventAt", mirroredAt.orNull()),
	}, nil
}
