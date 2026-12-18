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

// Categories of a refused read-only snapshot. They are fixed words: no path,
// SQL text or row ever appears in a SnapshotError.
const (
	SnapshotMissing    = "missing"
	SnapshotNotRegular = "not_regular"
	SnapshotTooSmall   = "too_small"
	SnapshotSidecar    = "sidecar"
	SnapshotBadHeader  = "bad_header"
	SnapshotNotDelete  = "not_delete_mode"
	SnapshotIO         = "io"
	SnapshotOpen       = "open"
	SnapshotBegin      = "begin"
)

// SnapshotError reports why a database was not opened for inspection.
type SnapshotError struct{ Category string }

func (e *SnapshotError) Error() string { return "database snapshot refused: " + e.Category }

var sqliteMagic = []byte("SQLite format 3\x00")

// WithReadOnlySnapshot runs fn in one deferred read transaction on one
// connection to a standalone rollback-journal database, without creating,
// writing or enabling WAL. Before SQLite sees the path it must be a regular,
// non-symlink file of at least 100 bytes with the SQLite magic and the DELETE
// journal header versions (bytes 18 and 19 both 1), and no -wal, -shm or
// -journal sibling may exist, dangling links included. The connection is
// mode=ro with query_only ON; immutable=1 is never used, so a committed WAL
// is never silently ignored: a WAL-mode file is refused.
//
// The caller owns quiescence. This is an inspection of a database nothing
// else is writing; it does not prove that the path is not swapped between the
// checks and the open, nor that another process is not about to open the file
// for writing. Close and rollback run on every exit.
func WithReadOnlySnapshot(ctx context.Context, path string, fn func(context.Context, *sql.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return &SnapshotError{Category: SnapshotIO}
	}
	if err := checkSnapshotCandidate(absolute); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: absolute}
	dsn.RawQuery = url.Values{
		"mode":    {"ro"},
		"_pragma": {"query_only(ON)", "busy_timeout(5000)"},
	}.Encode()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return &SnapshotError{Category: SnapshotOpen}
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return snapshotFailure(ctx, SnapshotOpen)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return snapshotFailure(ctx, SnapshotBegin)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(ctx, tx)
}

func snapshotFailure(ctx context.Context, category string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &SnapshotError{Category: category}
}

func checkSnapshotCandidate(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &SnapshotError{Category: SnapshotMissing}
		}
		return &SnapshotError{Category: SnapshotIO}
	}
	if !info.Mode().IsRegular() {
		return &SnapshotError{Category: SnapshotNotRegular}
	}
	if info.Size() < 100 {
		return &SnapshotError{Category: SnapshotTooSmall}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
			// Present, dangling or unreadable all count as evidence.
			return &SnapshotError{Category: SnapshotSidecar}
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return &SnapshotError{Category: SnapshotIO}
	}
	defer file.Close()
	header := make([]byte, 100)
	if _, err := io.ReadFull(file, header); err != nil {
		return &SnapshotError{Category: SnapshotIO}
	}
	if !bytes.Equal(header[:len(sqliteMagic)], sqliteMagic) {
		return &SnapshotError{Category: SnapshotBadHeader}
	}
	if header[18] != 1 || header[19] != 1 {
		return &SnapshotError{Category: SnapshotNotDelete}
	}
	return nil
}
