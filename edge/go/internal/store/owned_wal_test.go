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

// walStage builds a committed-WAL stage: a database in WAL mode whose last
// change exists only in the -wal. A second connection holds a read mark while
// the change commits, so nothing is checkpointed; the main file and the -wal are
// then copied to a fresh directory as an owner-supplied stage. Neither copied
// file is touched by SQLite afterwards.
func walStage(t *testing.T, statements ...string) string {
	t.Helper()
	ctx := context.Background()
	src := copySeed(t, t.TempDir())
	holder, err := sql.Open("sqlite", "file:"+src+"?mode=rw&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	holder.SetMaxOpenConns(1)
	conn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatalf("holder: %v", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite", "file:"+src+"?mode=rw&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	writer.SetMaxOpenConns(1)
	for _, statement := range statements {
		if _, err := writer.Exec(statement); err != nil {
			t.Fatalf("stage statement: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(t.TempDir(), "farming.db")
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(src + suffix)
		if err != nil || (suffix == "-wal" && len(raw) == 0) {
			t.Fatalf("the stage has no %s to copy", suffix)
		}
		if err := os.WriteFile(stage+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Rollback()
	_ = conn.Close()
	_ = holder.Close()
	return stage
}

func TestFarmOwnedWALSnapshot(t *testing.T) {
	ctx := context.Background()
	count := func(ctx context.Context, tx *sql.Tx, query string) (n int, err error) {
		err = tx.QueryRowContext(ctx, query).Scan(&n)
		return
	}
	t.Run("a committed WAL is read, untouched, and its shm effect is reported", func(t *testing.T) {
		stage := walStage(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		mainBefore, _ := os.ReadFile(stage)
		walBefore, _ := os.ReadFile(stage + "-wal")
		var seen int
		report, err := WithOwnedWALSnapshot(ctx, stage, true, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			seen, err = count(ctx, tx, "SELECT count(*) FROM app_settings WHERE key='wal_only'")
			return err
		})
		if err != nil || seen != 1 {
			t.Fatalf("WithOwnedWALSnapshot: %v, WAL-only rows seen %d, want nil and 1", err, seen)
		}
		if report.SHM != "created" {
			t.Fatalf("shm effect = %q, want created", report.SHM)
		}
		mainAfter, _ := os.ReadFile(stage)
		walAfter, _ := os.ReadFile(stage + "-wal")
		if !bytes.Equal(mainAfter, mainBefore) || !bytes.Equal(walAfter, walBefore) {
			t.Fatal("the read changed the main file or the WAL")
		}
		again, err := WithOwnedWALSnapshot(ctx, stage, true, func(ctx context.Context, tx *sql.Tx) error { return nil })
		if err != nil || (again.SHM != "preexisting" && again.SHM != "modified") {
			t.Fatalf("second read: %v, shm effect %q", err, again.SHM)
		}
	})
	t.Run("a WAL header is refused unless WAL is allowed", func(t *testing.T) {
		stage := walStage(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		called := false
		_, err := WithOwnedWALSnapshot(ctx, stage, false, func(context.Context, *sql.Tx) error {
			called = true
			return nil
		})
		var se *SnapshotError
		if !errors.As(err, &se) || se.Category != SnapshotWALNotAllowed || called {
			t.Fatalf("error = %v, called %t, want %s", err, called, SnapshotWALNotAllowed)
		}
		if _, err := os.Lstat(stage + "-shm"); err == nil {
			t.Fatal("a refusal created a -shm")
		}
	})
	t.Run("a rollback-journal database reads with no shm and takes no WAL sidecar", func(t *testing.T) {
		path := copySeed(t, t.TempDir())
		report, err := WithOwnedWALSnapshot(ctx, path, true, func(ctx context.Context, tx *sql.Tx) error {
			n, err := count(ctx, tx, "SELECT count(*) FROM schema_migrations")
			if n != 84 {
				t.Errorf("ledger rows = %d, want 84", n)
			}
			return err
		})
		if err != nil || report.SHM != "absent" {
			t.Fatalf("error %v, shm effect %q, want nil and absent", err, report.SHM)
		}
	})
	refusals := []struct {
		name  string
		setup func(t *testing.T) string
		want  string
	}{
		{"a -journal beside a rollback-journal database", func(t *testing.T) string {
			p := copySeed(t, t.TempDir())
			_ = os.WriteFile(p+"-journal", []byte("x"), 0o600)
			return p
		}, SnapshotSidecar},
		{"a -journal beside a WAL database", func(t *testing.T) string {
			p := walStage(t, "INSERT INTO app_settings (key, value) VALUES ('a', 'b')")
			_ = os.WriteFile(p+"-journal", []byte("x"), 0o600)
			return p
		}, SnapshotSidecar},
		{"a -wal beside a rollback-journal database", func(t *testing.T) string {
			p := copySeed(t, t.TempDir())
			_ = os.WriteFile(p+"-wal", nil, 0o600)
			return p
		}, SnapshotSidecar},
		{"a -shm beside a rollback-journal database", func(t *testing.T) string {
			p := copySeed(t, t.TempDir())
			_ = os.WriteFile(p+"-shm", nil, 0o600)
			return p
		}, SnapshotSidecar},
		{"a symlinked -shm beside a WAL database", func(t *testing.T) string {
			p := walStage(t, "INSERT INTO app_settings (key, value) VALUES ('a', 'b')")
			_ = os.Symlink(filepath.Join(filepath.Dir(p), "nowhere"), p+"-shm")
			return p
		}, SnapshotSidecar},
		{"an unknown journal mode", func(t *testing.T) string {
			p := copySeed(t, t.TempDir())
			raw, _ := os.ReadFile(p)
			raw[18], raw[19] = 3, 3
			_ = os.WriteFile(p, raw, 0o600)
			return p
		}, SnapshotBadMode},
	}
	for _, tc := range refusals {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			p := tc.setup(t)
			dir := filepath.Dir(p)
			before := snapshotEntries(t, dir)
			called := false
			_, err := WithOwnedWALSnapshot(ctx, p, true, func(context.Context, *sql.Tx) error {
				called = true
				return nil
			})
			var se *SnapshotError
			if !errors.As(err, &se) || se.Category != tc.want || called {
				t.Fatalf("error = %v, called %t, want %s", err, called, tc.want)
			}
			if !slices.Equal(snapshotEntries(t, dir), before) {
				t.Fatal("a refusal changed the directory")
			}
		})
	}
	t.Run("a cancelled context stops before opening, and a callback error passes through", func(t *testing.T) {
		stage := walStage(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := WithOwnedWALSnapshot(cancelled, stage, true, func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if _, err := os.Lstat(stage + "-shm"); err == nil {
			t.Fatal("a cancelled read created a -shm")
		}
		sentinel := errors.New("callback failed")
		if _, err := WithOwnedWALSnapshot(ctx, stage, true, func(context.Context, *sql.Tx) error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want the callback's", err)
		}
	})
}

// checkpointedStage is a WAL-mode (2,2) database whose last connection closed
// cleanly: no -wal and no -shm.
func checkpointedStage(t *testing.T) string {
	t.Helper()
	path := copySeed(t, t.TempDir())
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode %q, %v", mode, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFarmOwnedCheckpointedSnapshot(t *testing.T) {
	ctx := context.Background()
	read := func(ctx context.Context, tx *sql.Tx) error {
		var n int
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n)
	}
	refuses := func(t *testing.T, path, want string) {
		t.Helper()
		before := snapshotEntries(t, filepath.Dir(path))
		called := false
		_, err := WithOwnedCheckpointedSnapshot(ctx, path, func(context.Context, *sql.Tx) error {
			called = true
			return nil
		})
		var se *SnapshotError
		if !errors.As(err, &se) || se.Category != want || called {
			t.Fatalf("error = %v, called %t, want %s", err, called, want)
		}
		if !slices.Equal(snapshotEntries(t, filepath.Dir(path)), before) {
			t.Fatal("a refusal changed the directory")
		}
	}
	t.Run("reads a checkpointed stage and creates no sidecar", func(t *testing.T) {
		path := checkpointedStage(t)
		before := snapshotEntries(t, filepath.Dir(path))
		main, _ := os.ReadFile(path)
		report, err := WithOwnedCheckpointedSnapshot(ctx, path, read)
		if err != nil || report.SHM != "absent" {
			t.Fatalf("error %v, shm effect %q, want nil and absent", err, report.SHM)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(after, main) || !slices.Equal(snapshotEntries(t, filepath.Dir(path)), before) {
			t.Fatal("the read changed the stage")
		}
	})
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run("refuses an empty "+suffix, func(t *testing.T) {
			path := checkpointedStage(t)
			if err := os.WriteFile(path+suffix, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			refuses(t, path, SnapshotSidecar)
		})
		t.Run("refuses a dangling "+suffix, func(t *testing.T) {
			path := checkpointedStage(t)
			if err := os.Symlink(filepath.Join(filepath.Dir(path), "nowhere"), path+suffix); err != nil {
				t.Fatal(err)
			}
			refuses(t, path, SnapshotSidecar)
		})
		t.Run("refuses a "+suffix+" that appears during the read and keeps it", func(t *testing.T) {
			path := checkpointedStage(t)
			_, err := WithOwnedCheckpointedSnapshot(ctx, path, func(ctx context.Context, tx *sql.Tx) error {
				if err := read(ctx, tx); err != nil {
					return err
				}
				return os.WriteFile(path+suffix, nil, 0o600)
			})
			var se *SnapshotError
			if !errors.As(err, &se) || se.Category != SnapshotChanged {
				t.Fatalf("error = %v, want %s", err, SnapshotChanged)
			}
			if _, err := os.Lstat(path + suffix); err != nil {
				t.Fatalf("the unexpected %s was removed: %v", suffix, err)
			}
		})
	}
	t.Run("refuses a committed WAL", func(t *testing.T) {
		refuses(t, walStage(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')"), SnapshotSidecar)
	})
	t.Run("refuses a rollback-journal header", func(t *testing.T) {
		refuses(t, copySeed(t, t.TempDir()), SnapshotBadMode)
	})
}
