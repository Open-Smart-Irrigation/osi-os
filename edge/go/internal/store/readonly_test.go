package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func snapshotEntries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

func TestFarmReadOnlySnapshot(t *testing.T) {
	ctx := context.Background()
	refusals := []struct {
		name  string
		setup func(t *testing.T, dir string) string
		want  string
	}{
		{"a missing path", func(t *testing.T, dir string) string { return filepath.Join(dir, "absent.db") }, SnapshotMissing},
		{"a directory", func(t *testing.T, dir string) string { return dir }, SnapshotNotRegular},
		{"a symlink to a good database", func(t *testing.T, dir string) string {
			seed := copySeed(t, dir)
			link := filepath.Join(dir, "link.db")
			if err := os.Symlink(seed, link); err != nil {
				t.Fatal(err)
			}
			return link
		}, SnapshotNotRegular},
		{"a dangling symlink", func(t *testing.T, dir string) string {
			link := filepath.Join(dir, "dangling.db")
			if err := os.Symlink(filepath.Join(dir, "nowhere"), link); err != nil {
				t.Fatal(err)
			}
			return link
		}, SnapshotNotRegular},
		{"an empty file", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "empty.db")
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotTooSmall},
		{"a file of 99 bytes", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "short.db")
			if err := os.WriteFile(p, append([]byte("SQLite format 3\x00"), make([]byte, 83)...), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotTooSmall},
		{"a file without the SQLite magic", func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "corrupt.db")
			if err := os.WriteFile(p, bytes.Repeat([]byte("x"), 4096), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotBadHeader},
		{"a WAL-mode file with no sidecars", func(t *testing.T, dir string) string {
			p := copySeed(t, dir)
			db, err := sql.Open("sqlite", "file:"+p+"?mode=rw")
			if err != nil {
				t.Fatal(err)
			}
			var mode string
			if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
				t.Fatalf("could not make the fixture WAL: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Lstat(p + suffix); err == nil {
					t.Fatalf("the fixture kept a %s sidecar", suffix)
				}
			}
			return p
		}, SnapshotNotDelete},
		{"a -wal sidecar", func(t *testing.T, dir string) string {
			p := copySeed(t, dir)
			if err := os.WriteFile(p+"-wal", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotSidecar},
		{"a -shm sidecar", func(t *testing.T, dir string) string {
			p := copySeed(t, dir)
			if err := os.WriteFile(p+"-shm", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotSidecar},
		{"a -journal sidecar", func(t *testing.T, dir string) string {
			p := copySeed(t, dir)
			if err := os.WriteFile(p+"-journal", []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotSidecar},
		{"a dangling -wal link", func(t *testing.T, dir string) string {
			p := copySeed(t, dir)
			if err := os.Symlink(filepath.Join(dir, "nowhere"), p+"-wal"); err != nil {
				t.Fatal(err)
			}
			return p
		}, SnapshotSidecar},
	}
	for _, tc := range refusals {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.setup(t, dir)
			before := snapshotEntries(t, dir)
			var beforeBytes []byte
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				beforeBytes, _ = os.ReadFile(path)
			}
			called := false
			err := WithReadOnlySnapshot(ctx, path, func(context.Context, *sql.Tx) error {
				called = true
				return nil
			})
			var se *SnapshotError
			if !errors.As(err, &se) || se.Category != tc.want {
				t.Fatalf("error = %v, want category %q", err, tc.want)
			}
			if called {
				t.Fatal("the callback ran for a refused database")
			}
			if !slices.Equal(snapshotEntries(t, dir), before) {
				t.Fatal("a refused database changed the directory")
			}
			if beforeBytes != nil {
				if after, _ := os.ReadFile(path); !bytes.Equal(after, beforeBytes) {
					t.Fatal("a refused database's bytes changed")
				}
			}
		})
	}

	t.Run("reads a standalone database and leaves it byte for byte alone", func(t *testing.T) {
		dir := t.TempDir()
		path := copySeed(t, dir)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		entries := snapshotEntries(t, dir)
		var rows int
		var writes [2]error
		err = WithReadOnlySnapshot(ctx, path, func(ctx context.Context, tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&rows); err != nil {
				return err
			}
			_, writes[0] = tx.ExecContext(ctx, "CREATE TABLE written_by_a_snapshot (a)")
			_, writes[1] = tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, checksum, status) VALUES (9999, 'x', 'y', 'applied')")
			return nil
		})
		if err != nil {
			t.Fatalf("WithReadOnlySnapshot: %v", err)
		}
		if rows != 84 {
			t.Fatalf("ledger rows = %d, want the seed's 84", rows)
		}
		if writes[0] == nil || writes[1] == nil {
			t.Fatal("a write inside the snapshot was accepted")
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, before) || !slices.Equal(snapshotEntries(t, dir), entries) {
			t.Fatal("the snapshot changed the file or the directory")
		}
	})
	t.Run("passes the callback's error through and still rolls back", func(t *testing.T) {
		dir := t.TempDir()
		path := copySeed(t, dir)
		sentinel := errors.New("callback failed")
		err := WithReadOnlySnapshot(ctx, path, func(context.Context, *sql.Tx) error { return sentinel })
		if !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want the callback's", err)
		}
		if got := snapshotEntries(t, dir); !slices.Equal(got, []string{"farming.db"}) {
			t.Fatalf("directory = %v", got)
		}
	})
	t.Run("a cancelled context stops before and during the read", func(t *testing.T) {
		dir := t.TempDir()
		path := copySeed(t, dir)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		called := false
		err := WithReadOnlySnapshot(cancelled, path, func(context.Context, *sql.Tx) error {
			called = true
			return nil
		})
		if !errors.Is(err, context.Canceled) || called {
			t.Fatalf("error = %v, called %t, want context.Canceled and no call", err, called)
		}
		during, cancelDuring := context.WithCancel(ctx)
		err = WithReadOnlySnapshot(during, path, func(ctx context.Context, tx *sql.Tx) error {
			cancelDuring()
			var n int
			return tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n)
		})
		if err == nil {
			t.Fatal("a read after cancellation succeeded")
		}
		if got := snapshotEntries(t, dir); !slices.Equal(got, []string{"farming.db"}) {
			t.Fatalf("directory = %v", got)
		}
	})
}
