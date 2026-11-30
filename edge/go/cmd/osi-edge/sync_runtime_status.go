package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/syncdbhealth"
)

// syncRuntimeStatus contains the database-backed portion of sync-state-build.
// The REST delivery, poll and migration workers own the other status fields.
type syncRuntimeStatus struct {
	outbox   []jsvalue.Field
	dbHealth syncdbhealth.Health
}

func (db *farmDB) readSyncRuntimeStatus(ctx context.Context, now time.Time) (syncRuntimeStatus, error) {
	outbox, err := readSyncStateOutbox(ctx, db, now)
	if err != nil {
		return syncRuntimeStatus{}, err
	}
	return syncRuntimeStatus{outbox: outbox, dbHealth: db.readSyncDBHealth(ctx)}, nil
}

func (db *farmDB) readSyncDBHealth(ctx context.Context) syncdbhealth.Health {
	snapshot := db.syncStartupHealth
	var synchronous int
	// An unreadable setting stays unknown. quick_check has its own result
	// and remains independently observable, as in sync-state-build.
	if err := db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err == nil {
		snapshot.Synchronous = &synchronous
	}
	check := db.runSyncQuickCheck(ctx)
	if check.Err != nil {
		check.Err = errors.New(zoneDBMessage(check.Err))
	}
	return syncdbhealth.Project(snapshot, &check)
}

func (db *farmDB) runSyncQuickCheck(ctx context.Context) syncdbhealth.QuickCheckResult {
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return syncdbhealth.QuickCheckResult{Err: err}
	}
	defer rows.Close()

	var findings []string
	for rows.Next() {
		var result sql.NullString
		if err := rows.Scan(&result); err != nil {
			return syncdbhealth.QuickCheckResult{Err: err}
		}
		findings = append(findings, result.String)
	}
	return syncdbhealth.QuickCheckResult{Rows: findings, Err: rows.Err()}
}
