package main

// osi-sdi12-archive maintain and liveMaintain: the SDI-12 archive retention
// tick. Rows older than 365 days go in batches of eight. Below 1 GiB free,
// rows older than 30 days go too, at most 32 per pressure episode, and only
// while each batch is seen to free space. The tick runs on the guarded farm
// connection with busy_timeout=0 and wal_autocheckpoint=0 for the tick only.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"modernc.org/sqlite"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/procfence"
)

const (
	sdi12RetentionAge          = 365 * 24 * time.Hour
	sdi12PressureMinAge        = 30 * 24 * time.Hour
	sdi12EmergencyFreeBytes    = 16 * 1024 * 1024
	sdi12PressureRecoveryBytes = sdi12MinFreeBytes + 64*1024*1024
	sdi12PressureEpisodeCap    = 32
	sdi12PressureKey           = "sdi12_archive_pressure_v1"
	sdi12RetentionBatch        = 8
	sdi12OrderedRows           = "FROM sdi12_transmissions INDEXED BY idx_sdi12_transmissions_receipt_time"
	sdi12ReadPressure          = "SELECT value FROM app_settings WHERE key = ?"
	sdi12ClearPressure         = "DELETE FROM app_settings WHERE key = ? AND value IS ?"
)

func init() {
	registerTimer("sdi12-archive-retention-tick", time.Minute, 45*time.Second, (*backend).sdi12ArchiveRetention)
}

// Test seams: the filesystem probe and the warning throttle of liveMaintain.
var (
	sdi12RetentionFreeBytes = sdi12FreeBytes
	sdi12RetentionWarned    = map[string]time.Time{}
)

// sdi12Maintenance is maintain's result. freeBytes is absent (hasFree false)
// where the Node result has no freeBytes.
type sdi12Maintenance struct {
	reason    string
	deleted   int64
	freeBytes int64
	hasFree   bool
	reusable  *int64
	detail    string
}

func sdi12Busy(err error) bool {
	var failure *sqlite.Error
	if !errors.As(err, &failure) {
		return false
	}
	code := failure.Code() & 0xff
	return code == 5 || code == 6 // SQLITE_BUSY, SQLITE_LOCKED
}

// sdi12ArchiveRetention is sdi12-archive-retention-fn (liveMaintain). The
// timer's own lock stands in for maintenanceRunning.
func (b *backend) sdi12ArchiveRetention(ctx context.Context) error {
	result, err := b.sdi12Maintain(ctx)
	if err != nil {
		log.Printf("SDI12 retention failed: %v", err)
		return nil
	}
	lowDisk := result.hasFree && result.freeBytes < sdi12MinFreeBytes
	healthy := !lowDisk && slices.Contains([]string{"idle", "expired", "pressure"}, result.reason)
	blocked := slices.Contains([]string{"pressure_cap", "pressure_stalled", "pressure_protected", "pressure_empty"}, result.reason)
	status := "SDI12 retention"
	if blocked {
		status = "SDI12 archive cannot recover space"
	}
	text := fmt.Sprintf("%s: %s (%d removed)", status, result.reason, result.deleted)
	if healthy || result.reason == "busy" {
		return nil
	}
	if lowDisk {
		reusable := "unknown"
		if result.reusable != nil {
			reusable = strconv.FormatInt(*result.reusable, 10)
		}
		text += fmt.Sprintf(", filesystem free %d bytes, SQLite reusable %s bytes", result.freeBytes, reusable)
	}
	if result.detail != "" {
		text += ": " + result.detail
	}
	kind, now := "maintenance:"+result.reason, time.Now()
	if last, seen := sdi12RetentionWarned[kind]; seen && now.Sub(last) < sdi12DiskWarnEvery {
		return nil
	}
	sdi12RetentionWarned[kind] = now
	log.Print(text)
	return nil
}

// sdi12Maintain is maintain: a trusted clock, a filesystem probe, then one
// pruning step on the guarded farm connection. Both settings are restored
// before the gate is released; a connection whose state cannot be confirmed
// is discarded.
func (b *backend) sdi12Maintain(ctx context.Context) (result sdi12Maintenance, err error) {
	clock := b.checkValveObservationClock()
	if clock.reason != "trusted" {
		return sdi12Maintenance{reason: clock.reason}, nil
	}
	dir := filepath.Dir(b.db.path)
	statFree := func() (int64, error) { return sdi12RetentionFreeBytes(dir) }
	free, err := statFree()
	if err != nil {
		return sdi12Maintenance{reason: "disk_probe_failed", detail: err.Error()}, nil
	}
	if free < sdi12EmergencyFreeBytes {
		return sdi12Maintenance{reason: "disk_critical", freeBytes: free, hasFree: true}, nil
	}
	procfence.Admit()
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	// Runs before Close releases the gate. The shared connection already has
	// synchronous=NORMAL.
	restore, err := sdi12MaintenancePragmas(ctx, conn.Conn)
	openTx := false
	defer func() { err = errors.Join(err, restore(openTx)) }()
	if err == nil {
		result, err = sdi12Prune(ctx, conn.Conn, clock.now, statFree, free)
		openTx = errors.Is(err, errSDI12OpenTx)
	}
	if err != nil && sdi12Busy(err) {
		return sdi12Maintenance{reason: "busy"}, nil
	}
	return result, err
}

func sdi12DeleteBatch(ctx context.Context, conn *sql.Conn, cutoff string, limit int) (int64, error) {
	result, err := conn.ExecContext(ctx, "DELETE FROM sdi12_transmissions WHERE id IN (SELECT id "+sdi12OrderedRows+
		" WHERE received_at <= ? ORDER BY received_at, id LIMIT ?)", cutoff, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func sdi12Exists(ctx context.Context, conn *sql.Conn, query string, args ...any) (bool, error) {
	var id any
	err := conn.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func sdi12ReusableBytes(ctx context.Context, conn *sql.Conn) (*int64, error) {
	var pages, size int64
	if err := conn.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&pages); err != nil {
		return nil, err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size); err != nil {
		return nil, err
	}
	bytes := pages * size
	return &bytes, nil
}

// sdi12Prune is prune.
func sdi12Prune(ctx context.Context, conn *sql.Conn, now time.Time, statFree func() (int64, error), free int64) (sdi12Maintenance, error) {
	if free >= sdi12PressureRecoveryBytes {
		var prior sql.NullString
		err := conn.QueryRowContext(ctx, sdi12ReadPressure, sdi12PressureKey).Scan(&prior)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sdi12Maintenance{}, err
		}
		if err == nil {
			if _, err := conn.ExecContext(ctx, sdi12ClearPressure, sdi12PressureKey, prior); err != nil {
				return sdi12Maintenance{}, err
			}
		}
	}
	cutoff := sdi12ISO(now.Add(-sdi12RetentionAge))
	expired, err := sdi12Exists(ctx, conn, "SELECT id "+sdi12OrderedRows+" WHERE received_at <= ? LIMIT 1", cutoff)
	if err != nil {
		return sdi12Maintenance{}, err
	}
	if expired {
		deleted, err := sdi12DeleteBatch(ctx, conn, cutoff, sdi12RetentionBatch)
		return sdi12Maintenance{reason: "expired", deleted: deleted, freeBytes: free, hasFree: true}, err
	}
	if free >= sdi12MinFreeBytes {
		return sdi12Maintenance{reason: "idle"}, nil
	}
	return sdi12PrunePressure(ctx, conn, sdi12ISO(now.Add(-sdi12PressureMinAge)), statFree, free)
}

// sdi12Episode is the stored pressure episode.
type sdi12Episode struct {
	deleted   int64
	batchID   string
	confirmed bool
}

func (e sdi12Episode) json() string {
	p := jsvalue.Property
	return sdi12JSON(jsvalue.Obj(p("deleted", jsvalue.Num(float64(e.deleted))),
		p("batchId", jsvalue.Str(e.batchID)), p("confirmed", jsvalue.Bool(e.confirmed))))
}

// sdi12PressureState is readPressureState: a state written before batch
// receipts existed counts as unconfirmed.
func sdi12PressureState(ctx context.Context, conn *sql.Conn) (sdi12Episode, error) {
	var value sql.NullString
	err := conn.QueryRowContext(ctx, sdi12ReadPressure, sdi12PressureKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return sdi12Episode{confirmed: true}, nil
	}
	if err != nil {
		return sdi12Episode{}, err
	}
	state, err := jsvalue.Parse([]byte(value.String))
	if err != nil {
		return sdi12Episode{}, err
	}
	deleted := state.Get("deleted")
	if !sdi12Range(deleted, 1, sdi12PressureEpisodeCap) {
		return sdi12Episode{}, errors.New("invalid SDI12 archive pressure state")
	}
	batch, confirmed := state.Get("batchId"), state.Get("confirmed")
	return sdi12Episode{deleted: int64(deleted.Num),
		confirmed: batch.Kind == jsvalue.String && confirmed.Kind == jsvalue.Boolean && confirmed.Bool}, nil
}

func sdi12PressureStop(state sdi12Episode) string {
	switch {
	case state.deleted >= sdi12PressureEpisodeCap:
		return "pressure_cap"
	case !state.confirmed:
		return "pressure_stalled"
	}
	return ""
}

// errSDI12OpenTx marks a pressure transaction whose rollback failed: the
// connection may still hold it, so the restore discards the connection.
var errSDI12OpenTx = errors.New("SDI12 retention transaction may still be open")

// sdi12DeleteUnderPressure deletes one batch and records the episode in the
// same transaction, re-reading the episode under the write lock.
func sdi12DeleteUnderPressure(ctx context.Context, conn *sql.Conn, cutoff string) (reason string, deleted int64, episode sdi12Episode, err error) {
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return
	}
	defer func() {
		if err != nil {
			// The batch error is the one reported. A canceled tick must not
			// leave the transaction open on the shared connection.
			if _, rollback := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); rollback != nil {
				err = errors.Join(err, errSDI12OpenTx)
			}
		}
	}()
	state, err := sdi12PressureState(ctx, conn)
	if err != nil {
		return
	}
	if stopped := sdi12PressureStop(state); stopped != "" {
		_, err = conn.ExecContext(ctx, "COMMIT")
		return stopped, 0, episode, err
	}
	deleted, err = sdi12DeleteBatch(ctx, conn, cutoff, int(min(sdi12RetentionBatch, sdi12PressureEpisodeCap-state.deleted)))
	if err != nil {
		return
	}
	episode = sdi12Episode{deleted: state.deleted + deleted, batchID: uuid.NewString()}
	if deleted > 0 {
		if _, err = conn.ExecContext(ctx, `INSERT INTO app_settings(key, value, updated_at)
        VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
        ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			sdi12PressureKey, episode.json()); err != nil {
			return
		}
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return
	}
	reason = "pressure_protected"
	if deleted > 0 {
		reason = "pressure"
	}
	return reason, deleted, episode, nil
}

// sdi12ConfirmPressure is confirmPressure: only the process that measured
// this batch may confirm it.
func sdi12ConfirmPressure(ctx context.Context, conn *sql.Conn, episode sdi12Episode, statFree func() (int64, error), free int64) (sdi12Maintenance, error) {
	after, err := statFree()
	if err != nil {
		return sdi12Maintenance{reason: "pressure_stalled", freeBytes: free, hasFree: true, detail: err.Error()}, nil
	}
	stalled := sdi12Maintenance{reason: "pressure_stalled", freeBytes: after, hasFree: true}
	pending := episode.json()
	switch {
	case after >= sdi12PressureRecoveryBytes:
		_, err = conn.ExecContext(ctx, sdi12ClearPressure, sdi12PressureKey, pending)
		if err == nil {
			return sdi12Maintenance{reason: "pressure", freeBytes: after, hasFree: true}, nil
		}
	case episode.deleted >= sdi12PressureEpisodeCap:
		return sdi12Maintenance{reason: "pressure_cap", freeBytes: after, hasFree: true}, nil
	case after > free:
		confirmed := episode
		confirmed.confirmed = true
		var result sql.Result
		result, err = conn.ExecContext(ctx, `UPDATE app_settings SET value = ?,
        updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE key = ? AND value IS ?`,
			confirmed.json(), sdi12PressureKey, pending)
		if err == nil {
			if changed, _ := result.RowsAffected(); changed > 0 {
				return sdi12Maintenance{reason: "pressure", freeBytes: after, hasFree: true}, nil
			}
		}
	}
	if err != nil {
		if !sdi12Busy(err) {
			return sdi12Maintenance{}, err
		}
		stalled.detail = err.Error()
	}
	return stalled, nil
}

// sdi12PrunePressure is prunePressure.
func sdi12PrunePressure(ctx context.Context, conn *sql.Conn, cutoff string, statFree func() (int64, error), free int64) (sdi12Maintenance, error) {
	state, err := sdi12PressureState(ctx, conn)
	if err != nil {
		return sdi12Maintenance{}, err
	}
	withReusable := func(result sdi12Maintenance) (sdi12Maintenance, error) {
		reusable, err := sdi12ReusableBytes(ctx, conn)
		result.reusable = reusable
		return result, err
	}
	if stopped := sdi12PressureStop(state); stopped != "" {
		return withReusable(sdi12Maintenance{reason: stopped, freeBytes: free, hasFree: true})
	}
	eligible, err := sdi12Exists(ctx, conn, "SELECT id "+sdi12OrderedRows+" WHERE received_at <= ? LIMIT 1", cutoff)
	if err != nil {
		return sdi12Maintenance{}, err
	}
	if !eligible {
		stored, err := sdi12Exists(ctx, conn, "SELECT id "+sdi12OrderedRows+" LIMIT 1")
		if err != nil {
			return sdi12Maintenance{}, err
		}
		reason := "pressure_empty"
		if stored {
			reason = "pressure_protected"
		}
		return withReusable(sdi12Maintenance{reason: reason, freeBytes: free, hasFree: true})
	}
	reason, deleted, episode, err := sdi12DeleteUnderPressure(ctx, conn, cutoff)
	if err != nil {
		return sdi12Maintenance{}, err
	}
	outcome := sdi12Maintenance{reason: reason, freeBytes: free, hasFree: true}
	if deleted > 0 {
		if outcome, err = sdi12ConfirmPressure(ctx, conn, episode, statFree, free); err != nil {
			return sdi12Maintenance{}, err
		}
	}
	outcome.deleted = deleted
	return withReusable(outcome)
}

// sdi12MaintenancePragmas reads the connection's busy_timeout and
// wal_autocheckpoint, then sets both to 0 as maintain does on its own handle:
// another writer's lock is an immediate SQLITE_BUSY, and the tick's commits
// leave checkpoints to the regular writers. restore puts the values back
// with a context cancellation cannot interrupt and reads them back. When they
// cannot be confirmed, or discard is set, it discards the connection so the
// pool opens the next one from the shared DSN pragmas, and reports that.
func sdi12MaintenancePragmas(ctx context.Context, conn *sql.Conn) (restore func(discard bool) error, err error) {
	var busy, checkpoint int64
	if err = conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err == nil {
		err = conn.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&checkpoint)
	}
	if err != nil {
		return func(bool) error { return nil }, err // nothing changed yet
	}
	restore = func(discard bool) error {
		quiet := context.WithoutCancel(ctx)
		if !discard && sdi12SetPragmas(quiet, conn, busy, checkpoint) == nil {
			var gotBusy, gotCheckpoint int64
			if conn.QueryRowContext(quiet, "PRAGMA busy_timeout").Scan(&gotBusy) == nil &&
				conn.QueryRowContext(quiet, "PRAGMA wal_autocheckpoint").Scan(&gotCheckpoint) == nil &&
				gotBusy == busy && gotCheckpoint == checkpoint {
				return nil
			}
		}
		if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
			return fmt.Errorf("SDI12 retention could not discard the farm connection: %w", err)
		}
		return errors.New("SDI12 retention discarded the farm connection")
	}
	return restore, sdi12SetPragmas(ctx, conn, 0, 0)
}

func sdi12SetPragmas(ctx context.Context, conn *sql.Conn, busy, checkpoint int64) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout="+strconv.FormatInt(busy, 10)); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, "PRAGMA wal_autocheckpoint="+strconv.FormatInt(checkpoint, 10))
	return err
}
