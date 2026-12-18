package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
)

// Additional snapshot categories for an owned stage.
const (
	SnapshotWALNotAllowed = "wal_not_allowed"
	SnapshotBadMode       = "bad_mode"
	SnapshotChanged       = "changed"
	SnapshotClose         = "close"
)

// SidecarReport says what a read-only open of a WAL database did to the
// derived -shm file. Reading a WAL database can create or touch it, so the
// effect is measured and reported; it is only acceptable on a disposable stage.
type SidecarReport struct {
	SHM string // "absent", "preexisting", "created" or "modified"
}

type memberState struct {
	present bool
	info    os.FileInfo
}

func memberOf(path string) (memberState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return memberState{}, nil
	}
	if err != nil {
		return memberState{}, err
	}
	return memberState{present: true, info: info}, nil
}

func (m memberState) same(o memberState) bool {
	if m.present != o.present {
		return false
	}
	return !m.present || (os.SameFile(m.info, o.info) && m.info.Size() == o.info.Size() && m.info.ModTime().Equal(o.info.ModTime()))
}

// WithOwnedWALSnapshot is WithReadOnlySnapshot for a database a caller owns
// outright and has already drained, possibly with a committed -wal beside it.
// It runs fn in one deferred read transaction on one mode=ro, query_only
// connection, never immutable=1, so frames committed to the WAL are visible.
//
// The header must be DELETE (1,1) or, when allowWAL is set, WAL (2,2). A
// -journal sibling is always refused, and a DELETE header with a -wal or -shm
// is refused. The main file and the -wal must be byte-for-byte untouched by
// the read (size, modification time and identity are compared before and
// after); the derived -shm may be created or modified, and the report says
// which. Closing the transaction, the connection and the pool is checked and a
// failure is returned when the callback itself succeeded.
//
// It opens exactly the path it is given. It never opens a source card, copies
// anything, publishes anything or deletes a sidecar.
func WithOwnedWALSnapshot(ctx context.Context, path string, allowWAL bool, fn func(context.Context, *sql.Tx) error) (SidecarReport, error) {
	return ownedSnapshot(ctx, path, allowWAL, false, fn)
}

// WithOwnedCheckpointedSnapshot is the one immutable=1 read, for a WAL (2,2)
// header with no -wal to read. An ordinary mode=ro open of that shape creates
// an empty -wal and a -shm, which changes the stage. It is only for a caller
// that holds the lock on a drained, disposable stage, has pinned and digested
// the main file and attests that there is no WAL: immutable=1 takes no locks,
// ignores any -wal and trusts that nothing changes the file.
//
// The header must be 2,2, and -wal, -shm and -journal must all be absent by
// Lstat before and after the read; a dangling link or an Lstat error refuses.
// Nothing is copied or deleted. A drained stage with an attested WAL uses
// WithOwnedWALSnapshot instead.
func WithOwnedCheckpointedSnapshot(ctx context.Context, path string, fn func(context.Context, *sql.Tx) error) (SidecarReport, error) {
	return ownedSnapshot(ctx, path, true, true, fn)
}

func ownedSnapshot(ctx context.Context, path string, allowWAL, immutable bool, fn func(context.Context, *sql.Tx) error) (SidecarReport, error) {
	if err := ctx.Err(); err != nil {
		return SidecarReport{}, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return SidecarReport{}, &SnapshotError{Category: SnapshotIO}
	}
	walHeader, err := checkOwnedCandidate(absolute, allowWAL)
	if err != nil {
		return SidecarReport{}, err
	}
	if immutable && !walHeader {
		return SidecarReport{}, &SnapshotError{Category: SnapshotBadMode}
	}
	before, err := captureMembers(absolute)
	if err != nil {
		return SidecarReport{}, err
	}
	if immutable && (before.wal.present || before.shm.present) {
		return SidecarReport{}, &SnapshotError{Category: SnapshotSidecar}
	}
	dsn := url.URL{Scheme: "file", Path: absolute}
	query := url.Values{
		"mode":    {"ro"},
		"_pragma": {"query_only(ON)", "busy_timeout(5000)"},
	}
	if immutable {
		query.Set("immutable", "1")
	}
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return SidecarReport{}, &SnapshotError{Category: SnapshotOpen}
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	primary := runOwnedRead(ctx, db, fn)
	closeErr := db.Close()
	if primary == nil && closeErr != nil {
		primary = &SnapshotError{Category: SnapshotClose}
	}
	after, err := captureMembers(absolute)
	report := SidecarReport{SHM: shmEffect(before.shm, after.shm)}
	if primary != nil {
		return report, primary
	}
	if err != nil || !before.main.same(after.main) || !before.wal.same(after.wal) {
		return report, &SnapshotError{Category: SnapshotChanged}
	}
	if immutable {
		// before had no -wal or -shm; wal.same above covers the -wal.
		journal, err := memberOf(absolute + "-journal")
		if err != nil || journal.present || after.shm.present {
			return report, &SnapshotError{Category: SnapshotChanged}
		}
	}
	return report, nil
}

func runOwnedRead(ctx context.Context, db *sql.DB, fn func(context.Context, *sql.Tx) error) (err error) {
	conn, cerr := db.Conn(ctx)
	if cerr != nil {
		return snapshotFailure(ctx, SnapshotOpen)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil && err == nil {
			err = &SnapshotError{Category: SnapshotClose}
		}
	}()
	tx, berr := conn.BeginTx(ctx, nil)
	if berr != nil {
		return snapshotFailure(ctx, SnapshotBegin)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) && err == nil {
			err = &SnapshotError{Category: SnapshotClose}
		}
	}()
	return fn(ctx, tx)
}

type memberSet struct{ main, wal, shm memberState }

func captureMembers(path string) (memberSet, error) {
	var s memberSet
	var err error
	if s.main, err = memberOf(path); err != nil {
		return s, &SnapshotError{Category: SnapshotIO}
	}
	if s.wal, err = memberOf(path + "-wal"); err != nil {
		return s, &SnapshotError{Category: SnapshotIO}
	}
	if s.shm, err = memberOf(path + "-shm"); err != nil {
		return s, &SnapshotError{Category: SnapshotIO}
	}
	return s, nil
}

func shmEffect(before, after memberState) string {
	switch {
	case !before.present && !after.present:
		return "absent"
	case !before.present:
		return "created"
	case !after.present || !before.same(after):
		return "modified"
	}
	return "preexisting"
}

// checkOwnedCandidate applies the checks that need no SQLite and reports
// whether the header is WAL (2,2).
func checkOwnedCandidate(path string, allowWAL bool) (walHeader bool, _ error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, &SnapshotError{Category: SnapshotMissing}
		}
		return false, &SnapshotError{Category: SnapshotIO}
	}
	if !info.Mode().IsRegular() {
		return false, &SnapshotError{Category: SnapshotNotRegular}
	}
	if info.Size() < 100 {
		return false, &SnapshotError{Category: SnapshotTooSmall}
	}
	if _, err := os.Lstat(path + "-journal"); !errors.Is(err, fs.ErrNotExist) {
		return false, &SnapshotError{Category: SnapshotSidecar}
	}
	file, err := os.Open(path)
	if err != nil {
		return false, &SnapshotError{Category: SnapshotIO}
	}
	defer file.Close()
	header := make([]byte, 100)
	if _, err := io.ReadFull(file, header); err != nil {
		return false, &SnapshotError{Category: SnapshotIO}
	}
	if !bytes.Equal(header[:len(sqliteMagic)], sqliteMagic) {
		return false, &SnapshotError{Category: SnapshotBadHeader}
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
				return false, &SnapshotError{Category: SnapshotSidecar}
			}
		}
		return false, nil
	case header[18] == 2 && header[19] == 2:
		if !allowWAL {
			return false, &SnapshotError{Category: SnapshotWALNotAllowed}
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if m, err := os.Lstat(path + suffix); err == nil && !m.Mode().IsRegular() {
				return false, &SnapshotError{Category: SnapshotSidecar}
			}
		}
		return true, nil
	}
	return false, &SnapshotError{Category: SnapshotBadMode}
}
