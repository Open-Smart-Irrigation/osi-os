//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"osi-edge/internal/farmboot"
)

// The real runActive over disposable staged copies of the pinned seed, with
// the ownership provider injected in process. Every refusal below happens
// before any WAL, health, session or worker effect; each test says whether a
// writable connection was attempted and what may have changed.

type farmOwnRun struct {
	t        *testing.T
	rechecks int
	busy     []bool // whether the lock was held by someone at each recheck
	recheck  func(n int) error
	edit     func(*farmboot.OwnershipRequest)
	lockPath string
}

func farmOwnLockBusy(lockPath string) bool {
	fd, err := unix.Open(lockPath, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.Is(err, unix.EAGAIN)
	}
	_ = unix.Flock(fd, unix.LOCK_UN)
	return false
}

// provider computes the evidence from the staged files as they stand when the
// runtime asks for it.
func (r *farmOwnRun) provider() farmBootProvider {
	return farmBootInputProvider(func(ctx context.Context, path string) (farmboot.OwnershipRequest, error) {
		root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
		r.lockPath = filepath.Join(root, "var", "lock", "osi-edge-boot.lock")
		req, err := farmBootOwnership(ctx, path)
		if err != nil {
			return req, err
		}
		if wal, err := os.ReadFile(path + "-wal"); err == nil {
			sum := sha256.Sum256(wal)
			req.Stage.WALPresent, req.Stage.WALSHA256 = true, hex.EncodeToString(sum[:])
		}
		req.Recheck = func(ctx context.Context) error {
			r.rechecks++
			r.busy = append(r.busy, farmOwnLockBusy(r.lockPath))
			if r.recheck != nil {
				return r.recheck(r.rechecks)
			}
			return nil
		}
		if r.edit != nil {
			r.edit(&req)
		}
		return req, nil
	})
}

func (r *farmOwnRun) install() {
	previous := productionFarmBoot
	productionFarmBoot = r.provider()
	r.t.Cleanup(func() { productionFarmBoot = previous })
}

// farmOwnWALStage places a committed-WAL stage (main file and -wal) at the
// fixture path. A second connection holds a read mark while the change
// commits, so nothing is checkpointed.
func farmOwnWALStage(t *testing.T, statements ...string) (root, dbPath string) {
	t.Helper()
	ctx := context.Background()
	seed, err := farmBootRead(farmBootSeedPath, farmBootSeedSHA)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "farming.db")
	if err := os.WriteFile(src, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	holder, err := sql.Open("sqlite", "file:"+src+"?mode=rw&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	holder.SetMaxOpenConns(1)
	conn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatal(err)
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
	root, dbPath = farmBootFixture(t, false)
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(src + suffix)
		if err != nil || len(raw) == 0 {
			t.Fatalf("the stage has no %s", filepath.Base(src+suffix))
		}
		if err := os.WriteFile(dbPath+suffix, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Rollback()
	_ = conn.Close()
	_ = holder.Close()
	return root, dbPath
}

func TestFarmOwnershipRunActive(t *testing.T) {
	t.Run("a committed WAL opens the same generation and the lease outlives the open", func(t *testing.T) {
		root, dbPath := farmOwnWALStage(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		run := &farmOwnRun{t: t}
		run.install()
		lock := filepath.Join(root, "var", "lock", "osi-edge-boot.lock")
		var before unix.Stat_t
		if err := unix.Stat(lock, &before); err != nil {
			t.Fatal(err)
		}
		err := farmBootRun(t)
		if !reachedInvalidBind(err) {
			t.Fatalf("runActive did not reach the deliberate bind failure: %v", err)
		}
		// The post-connect guard is the last ownership check before SQL writes.
		if run.rechecks != 3 {
			t.Fatalf("rechecks = %d, want 3 (before inspection, before open, at guard)", run.rechecks)
		}
		for i, held := range run.busy {
			if !held {
				t.Fatalf("recheck %d found the lock free: the lease did not hold it across the handoff", i)
			}
		}
		if farmOwnLockBusy(lock) {
			t.Fatal("runActive returned but the lock is still held")
		}
		var after unix.Stat_t
		if err := unix.Stat(lock, &after); err != nil || after.Ino != before.Ino {
			t.Fatalf("the lock file was unlinked or replaced: %v", err)
		}
		db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=query_only(ON)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM app_settings WHERE key='wal_only'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("the WAL-only row was not carried into the runtime database: %d, %v", n, err)
		}
	})
	t.Run("a busy lock refuses before any write", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		run := &farmOwnRun{t: t}
		run.install()
		lock := filepath.Join(root, "var", "lock", "osi-edge-boot.lock")
		fd, err := unix.Open(lock, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		before := farmBootCapture(t, root, dbPath)
		err = farmBootRun(t)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "lock" || oe.Detail != "busy" {
			t.Fatalf("runActive did not refuse a busy lock: reached invalid bind %t: %v", reachedInvalidBind(err), err)
		}
		after := farmBootCapture(t, root, dbPath)
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) || after.walHeader || after.marker {
			t.Fatal("a busy lock still changed the farm (no writable connection was attempted)")
		}
	})
	t.Run("a hold refuses before any write", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		run := &farmOwnRun{t: t}
		run.install()
		if err := os.WriteFile(dbPath+".osi-recovery", []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := farmBootCapture(t, root, dbPath)
		err := farmBootRun(t)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "hold" || oe.Detail != "present" {
			t.Fatalf("runActive did not refuse a hold: reached invalid bind %t: %v", reachedInvalidBind(err), err)
		}
		after := farmBootCapture(t, root, dbPath)
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) || after.walHeader || after.marker {
			t.Fatal("a hold still changed the farm (no writable connection was attempted)")
		}
	})
	t.Run("a WAL-only wrong ledger refuses before any runtime effect", func(t *testing.T) {
		root, dbPath := farmOwnWALStage(t, "UPDATE schema_migrations SET checksum='"+strings.Repeat("c", 64)+"' WHERE version=86")
		run := &farmOwnRun{t: t}
		run.install()
		mainBefore, _ := os.ReadFile(dbPath)
		walBefore, _ := os.ReadFile(dbPath + "-wal")
		err := farmBootRun(t)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "inspect" || oe.Detail != "ledger/checksum" {
			t.Fatalf("runActive did not refuse the WAL-only ledger: reached invalid bind %t: %v", reachedInvalidBind(err), err)
		}
		mainAfter, _ := os.ReadFile(dbPath)
		walAfter, _ := os.ReadFile(dbPath + "-wal")
		if !bytes.Equal(mainAfter, mainBefore) || !bytes.Equal(walAfter, walBefore) {
			t.Fatal("the refusal changed the main file or the WAL (a derived -shm may have been created; no writable connection was attempted)")
		}
		if _, err := os.Lstat(filepath.Join(root, "data", "db", "osi_session_refresh_v1")); err == nil {
			t.Fatal("a session marker was written")
		}
	})
	t.Run("a replaced database is caught after connecting and before WAL is enabled", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		seed, err := farmBootRead(farmBootSeedPath, farmBootSeedSHA)
		if err != nil {
			t.Fatal(err)
		}
		run := &farmOwnRun{t: t}
		moved := dbPath + ".moved"
		// The second recheck is the last check before the writable opener runs:
		// the swap makes the opener connect to the other file.
		run.recheck = func(n int) error {
			if n != 2 {
				return nil
			}
			if err := os.Rename(dbPath, moved); err != nil {
				return err
			}
			return os.WriteFile(dbPath, seed, 0o600)
		}
		run.install()
		err = farmBootRun(t)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "verify" || oe.Detail != "member_replaced" {
			t.Fatalf("runActive did not refuse the swapped database: reached invalid bind %t: %v", reachedInvalidBind(err), err)
		}
		for _, p := range []string{dbPath, moved} {
			raw, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(raw, seed) {
				t.Fatalf("%s changed: a writable connection was attempted but nothing was written", filepath.Base(p))
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(p + suffix); err == nil {
					t.Fatalf("%s grew a %s: WAL was enabled before the guard", filepath.Base(p), suffix)
				}
			}
		}
		if _, err := os.Lstat(filepath.Join(root, "data", "db", "osi_session_refresh_v1")); err == nil {
			t.Fatal("a session marker was written")
		}
	})
}

func TestFarmOwnershipRunActiveCancelAndRedaction(t *testing.T) {
	t.Run("a cancelled context and an evidence provider that fails", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		run := &farmOwnRun{t: t}
		run.install()
		before := farmBootCapture(t, root, dbPath)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := runActive(ctx, func() error { return nil })
		if err == nil || reachedInvalidBind(err) {
			t.Fatalf("a cancelled run returned %v, want a refusal", err)
		}
		productionFarmBoot = farmBootInputProvider(func(context.Context, string) (farmboot.OwnershipRequest, error) {
			return farmboot.OwnershipRequest{}, errors.New("PROVIDER-CANARY " + root)
		})
		err = farmBootRun(t)
		if !errors.Is(err, errFarmBootUnavailable) || strings.Contains(err.Error(), "CANARY") || strings.Contains(err.Error(), root) {
			t.Fatalf("a failing provider returned %v, want the fixed unavailable error", err)
		}
		after := farmBootCapture(t, root, dbPath)
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) || after.walHeader || after.marker {
			t.Fatal("a refusal before the open changed the farm")
		}
	})
	t.Run("evidence for another database is refused before any lock", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		run := &farmOwnRun{t: t, edit: func(r *farmboot.OwnershipRequest) { r.DBPath = r.DBPath + "-other" }}
		run.install()
		before := farmBootCapture(t, root, dbPath)
		err := farmBootRun(t)
		if !errors.Is(err, errFarmBootPath) {
			t.Fatalf("runActive returned %v, want the path error", err)
		}
		if run.rechecks != 0 || !slices.Equal(farmBootCapture(t, root, dbPath).entries, before.entries) {
			t.Fatal("work started for evidence naming another database")
		}
	})
	t.Run("refusal text names no path, SQL or callback text", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, true)
		run := &farmOwnRun{t: t}
		run.install()
		err := farmBootRun(t)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) {
			t.Fatalf("runActive returned %v, want an ownership refusal", err)
		}
		text := fmt.Sprintf("%v|%+v|%#v", err, err, err)
		for _, leak := range []string{root, dbPath, "SELECT", "UPDATE", "schema_migrations", strings.Repeat("a", 64)} {
			if strings.Contains(text, leak) {
				t.Fatal("the refusal leaks a path, SQL or ledger value")
			}
		}
	})
}
