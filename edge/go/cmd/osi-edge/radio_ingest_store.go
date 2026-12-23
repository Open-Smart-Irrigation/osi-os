package main

// radio.db: osi-radio-helper's store.js. The farming.db marker
// (radio_store_identity) binds one radio file to one installation; a missing,
// unmarked or foreign file is refused, never recreated.
// The opt-in history worker transfers pending generations in bridgeHistory.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"

	"osi-edge/internal/jsdate"
	"osi-edge/internal/jsvalue"
	"osi-edge/internal/procfence"
	"osi-edge/internal/store"
)

const (
	radioCaptureBudgetBytes    = 512 * 1024 * 1024
	radioCaptureFreeFloorBytes = 32 * 1024 * 1024
)

type radioCaptureStore struct {
	installation, gateway, path string
	budgetBytes                 int64
	freeFloorBytes              uint64
	db                          *sql.DB // nil until initialized
}

// use runs fn on the shared store, one caller at a time. After close it
// refuses, so a late request cannot reopen radio.db.
func (r *radioIngest) use(b *backend, installation, gateway string, fn func(*radioCaptureStore) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("radio store is closed")
	}
	s, err := r.sharedStore(b, installation, gateway)
	if err != nil {
		return err
	}
	return fn(s)
}

// sharedStore keeps one opened store, as getSharedStore does per path,
// installation and gateway. The caller holds r.mu.
func (r *radioIngest) sharedStore(b *backend, installation, gateway string) (*radioCaptureStore, error) {
	if !radioCaptureUUID4.MatchString(installation) {
		return nil, errors.New("installation UUID required")
	}
	if !radioCaptureEUI.MatchString(gateway) {
		return nil, errors.New("gateway EUI required")
	}
	path := r.dbPath
	if path == "" {
		path = filepath.Join(filepath.Dir(b.db.path), "radio.db")
	}
	if s := r.store; s != nil && s.installation == installation && s.gateway == gateway && s.path == path {
		return s, nil
	}
	if err := r.release(); err != nil {
		return nil, err
	}
	r.store = &radioCaptureStore{installation: installation, gateway: gateway, path: path,
		budgetBytes: r.budgetBytes, freeFloorBytes: r.freeFloorBytes}
	if r.store.budgetBytes == 0 {
		r.store.budgetBytes = radioCaptureBudgetBytes
	}
	if r.store.freeFloorBytes == 0 {
		r.store.freeFloorBytes = radioCaptureFreeFloorBytes
	}
	return r.store, nil
}

// close releases radio.db and the reply client for good, after any use in
// progress. Call it after the ingest service has stopped.
func (r *radioIngest) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return errors.Join(r.release(), r.closeDownlink())
}

func (r *radioIngest) release() error {
	s := r.store
	r.store = nil
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

type radioCaptureMarker struct{ uuid, installation, state string }

func radioCaptureReadMarker(row interface{ Scan(...any) error }) (*radioCaptureMarker, error) {
	var marker radioCaptureMarker
	err := row.Scan(&marker.uuid, &marker.installation, &marker.state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &marker, nil
}

const radioCaptureMarkerSQL = "SELECT radio_store_uuid,installation_uuid,state FROM radio_store_identity WHERE singleton_id=1"

// Release the radio store's only connection before the next marker read.
func radioCaptureTx(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return store.ImmediateTxOnConn(ctx, conn, fn)
}

func (s *radioCaptureStore) initialize(ctx context.Context, farm *farmDB) (err error) {
	if s.db != nil {
		return nil
	}
	var installation, recovery string
	err = farm.QueryRowContext(ctx, "SELECT installation_uuid, recovery_state FROM installation_identity WHERE singleton_id=1").Scan(&installation, &recovery)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("active installation identity missing")
	}
	if err != nil {
		return err
	}
	if installation != s.installation || recovery != "ACTIVE" {
		return errors.New("installation recovery required")
	}
	marker, err := radioCaptureReadMarker(farm.QueryRowContext(ctx, radioCaptureMarkerSQL))
	if err != nil {
		return err
	}
	present := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	exists := present(s.path)
	switch {
	case !exists && (present(s.path+"-wal") || present(s.path+"-shm") || present(s.path+"-journal")):
		return errors.New("orphaned radio sidecars; recovery required")
	case marker != nil && (marker.installation != s.installation || marker.state != "ACTIVE"):
		return errors.New("radio store recovery required")
	case exists && marker == nil:
		return errors.New("radio store identity marker missing; recovery required")
	case !exists && marker != nil:
		return errors.New("radio store file missing; recovery required")
	}
	stamp := func() string { return jsdate.ISOString(time.Now()) }
	if marker == nil {
		marker = &radioCaptureMarker{uuid: uuid.NewString(), installation: s.installation, state: "CREATING"}
		err = farm.withImmediateTx(ctx, func(tx *farmConn) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO radio_store_identity(singleton_id,radio_store_uuid,installation_uuid,state,created_at,updated_at) VALUES(1,?,?, 'CREATING',?,?)",
				marker.uuid, s.installation, stamp(), stamp())
			return err
		})
		if err != nil {
			return err
		}
	}

	absolute, err := filepath.Abs(s.path)
	if err != nil {
		return err
	}
	mode := "rw"
	if !exists {
		mode = "rwc"
	}
	dsn := url.URL{Scheme: "file", Path: absolute}
	dsn.RawQuery = url.Values{"mode": {mode}, "_pragma": {"busy_timeout(5000)", "foreign_keys(ON)", "wal_autocheckpoint(1000)"}}.Encode()
	procfence.Admit()
	db, err := sql.Open(nodeTextDriver, dsn.String())
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if s.db == nil {
			if closeErr := db.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()

	if exists {
		stored, err := radioCaptureReadMarker(db.QueryRowContext(ctx, radioCaptureMarkerSQL))
		if err != nil {
			return err
		}
		if stored == nil || stored.uuid != marker.uuid || stored.installation != s.installation || stored.state != "ACTIVE" {
			return errors.New("radio store identity mismatch")
		}
		if err := radioCaptureCheckLedger(ctx, db); err != nil {
			return err
		}
	}
	for _, pragma := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL", "PRAGMA busy_timeout=5000"} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			return err
		}
	}
	err = radioCaptureTx(ctx, db, func(tx *sql.Conn) error {
		for _, migration := range radioCaptureMigrations {
			digest := sha256.Sum256([]byte(migration.sql))
			checksum := hex.EncodeToString(digest[:])
			var ledger int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='radio_store_schema_ledger'").Scan(&ledger); err != nil {
				return err
			}
			if ledger > 0 {
				var applied string
				err := tx.QueryRowContext(ctx, "SELECT checksum FROM radio_store_schema_ledger WHERE version=?", migration.version).Scan(&applied)
				if err == nil {
					if applied != checksum {
						return fmt.Errorf("radio schema checksum mismatch: %s", migration.name)
					}
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, migration.sql); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO radio_store_schema_ledger(version,name,checksum,applied_at) VALUES(?,?,?,?)",
				migration.version, migration.name, checksum, stamp()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO radio_store_identity(singleton_id,radio_store_uuid,installation_uuid,state,created_at,updated_at) VALUES(1,?,?, 'ACTIVE',?,?)",
			marker.uuid, s.installation, stamp(), stamp())
		return err
	})
	if err != nil {
		return err
	}
	bound, err := radioCaptureReadMarker(db.QueryRowContext(ctx, radioCaptureMarkerSQL))
	if err != nil {
		return err
	}
	if bound == nil || bound.uuid != marker.uuid || bound.installation != s.installation || bound.state != "ACTIVE" {
		return errors.New("radio store identity mismatch")
	}
	if marker.state == "CREATING" {
		err = farm.withImmediateTx(ctx, func(tx *farmConn) error {
			_, err := tx.ExecContext(ctx, "UPDATE radio_store_identity SET state='ACTIVE',updated_at=? WHERE singleton_id=1 AND radio_store_uuid=?", stamp(), marker.uuid)
			return err
		})
		if err != nil {
			return err
		}
	}
	s.db = db
	return nil
}

// radioCaptureCheckLedger refuses an empty, gapped or newer ledger.
func radioCaptureCheckLedger(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT version FROM radio_store_schema_ledger ORDER BY version")
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for ; rows.Next(); count++ {
		var version int
		if err := rows.Scan(&version); err != nil {
			return err
		}
		if count >= len(radioCaptureMigrations) || version != radioCaptureMigrations[count].version {
			count = -1
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count <= 0 {
		return errors.New("radio schema ledger missing, noncontiguous, or newer than runtime")
	}
	return nil
}

// overBudget reports that the radio files reached the budget or the filesystem
// fell below the free-space floor. Capture then pauses; nothing is deleted.
func (s *radioCaptureStore) overBudget() (bool, error) {
	var used int64
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Stat(s.path + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, fmt.Errorf("filesystem size inspection failed: %w", err)
		}
		used += info.Size()
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(s.path), &filesystem); err != nil {
		return false, fmt.Errorf("filesystem free-space inspection failed: %w", err)
	}
	free := uint64(filesystem.Bavail) * uint64(filesystem.Bsize)
	return used >= s.budgetBytes || free < s.freeFloorBytes, nil
}

// capture stores one observation, or merges the receivers of a repeated event
// id. A change raises dirty_generation and marks the row for history sync in
// the same transaction.
func (s *radioCaptureStore) capture(ctx context.Context, farm *farmDB, row radioCaptureRow) error {
	if err := s.initialize(ctx, farm); err != nil {
		return err
	}
	paused, err := s.overBudget()
	if err != nil {
		return err
	}
	if paused {
		return errors.New("radio capture paused: storage budget")
	}
	return radioCaptureTx(ctx, s.db, func(tx *sql.Conn) error {
		var id, generation int64
		var deveui, recordedAt, metadata string
		err := tx.QueryRowContext(ctx, "SELECT id,deveui,recorded_at,metadata_json,dirty_generation FROM radio_uplinks WHERE installation_uuid=? AND deduplication_id=?",
			s.installation, row.eventID).Scan(&id, &deveui, &recordedAt, &metadata, &generation)
		now := jsdate.ISOString(time.Now())
		if errors.Is(err, sql.ErrNoRows) {
			inserted, err := tx.ExecContext(ctx, "INSERT INTO radio_uplinks(installation_uuid,deveui,recorded_at,deduplication_id,metadata_json,dirty_generation) VALUES(?,?,?,?,?,1)",
				s.installation, row.deveui, row.recordedAt, row.eventID, row.metadata)
			if err != nil {
				return err
			}
			if id, err = inserted.LastInsertId(); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO radio_history_dirty(history_key,generation,source_row_id,changed_at,status) VALUES(?,?,?,?,'pending')",
				s.historyKey(id), 1, id, now)
			return err
		}
		if err != nil {
			return err
		}
		if deveui != row.deveui || recordedAt != row.recordedAt {
			return errors.New("deduplication id conflicts with device or timestamp")
		}
		before, err := jsvalue.Parse([]byte(metadata))
		if err != nil {
			return err
		}
		incoming, err := jsvalue.Parse([]byte(row.metadata))
		if err != nil {
			return err
		}
		known := before.Get("receivers").List
		receivers, err := radioCaptureReceivers(append(append([]jsvalue.Value(nil), known...), incoming.Get("receivers").List...))
		if err != nil {
			return err
		}
		unchanged := len(receivers) == len(known)
		before.Set(jsvalue.Property("receivers", jsvalue.Arr(receivers...)))
		merged := rainJSON(before)
		if len(receivers) > radioCaptureMaxReceivers || len(merged) > radioCaptureMaxMetadata {
			return errors.New("merged radio metadata exceeds limit")
		}
		if unchanged {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE radio_uplinks SET metadata_json=?, dirty_generation=? WHERE id=?", merged, generation+1, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO radio_history_dirty(history_key,generation,source_row_id,changed_at,status) VALUES(?,?,?,?,'pending') ON CONFLICT(history_key) DO UPDATE SET generation=excluded.generation,source_row_id=excluded.source_row_id,changed_at=excluded.changed_at,status='pending'",
			s.historyKey(id), generation+1, id, now)
		return err
	})
}

func (s *radioCaptureStore) historyKey(id int64) string {
	return fmt.Sprintf("RADIO_UPLINK|%s|%d", s.gateway, id)
}
