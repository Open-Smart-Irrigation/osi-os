//go:build linux

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const startupCoreTables = `CREATE TABLE users(id INTEGER PRIMARY KEY);
CREATE TABLE devices(id INTEGER PRIMARY KEY);
CREATE TABLE irrigation_zones(id INTEGER PRIMARY KEY);`

// startupSynthetic writes a small database and leaves it closed.
func startupSynthetic(t *testing.T, statements string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "farm.db")
	db, err := sql.Open(nodeTextDriver, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
	return path
}

func startupWait(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// startupStats is the database object of the stats answer.
func startupStats(t *testing.T, h *startupHealth) map[string]any {
	t.Helper()
	b := &backend{db: &farmDB{startup: h}}
	w := httptest.NewRecorder()
	sendJSON(w, 200, b.statsDatabase())
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return out
}

func TestStartupHealthVerdicts(t *testing.T) {
	check := func(t *testing.T, path, status, detail string) {
		t.Helper()
		got, why := checkFarmDB(context.Background(), &farmDB{path: path})
		if got != status || !strings.Contains(why, detail) || detail == "" && why != "" {
			t.Fatalf("checkFarmDB = %q %q, want %q %q", got, why, status, detail)
		}
	}
	t.Run("healthy", func(t *testing.T) {
		check(t, startupSynthetic(t, startupCoreTables), "healthy", "")
	})
	t.Run("missing core tables", func(t *testing.T) {
		check(t, startupSynthetic(t, "CREATE TABLE users(id INTEGER PRIMARY KEY)"),
			"missing_core_tables", "core tables present: 1")
	})
	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent.db")
		check(t, path, "missing", "file is missing")
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the check created the file: %v", err)
		}
	})
	t.Run("unreadable path", func(t *testing.T) {
		// A regular file as the parent gives ENOTDIR even when run as root.
		parent := filepath.Join(t.TempDir(), "file")
		writeFixture(t, parent, []byte("synthetic"))
		check(t, filepath.Join(parent, "farm.db"), "unreadable", "not a directory")
	})
	t.Run("damaged page", func(t *testing.T) {
		// Page 2 is the root of the first table.
		path := startupSynthetic(t, "PRAGMA page_size=4096;"+startupCoreTables)
		raw := readFixture(t, path)
		if len(raw) < 3*4096 {
			t.Fatalf("fixture has %d bytes", len(raw))
		}
		copy(raw[4096:8192], bytes.Repeat([]byte{0xff}, 4096))
		writeFixture(t, path, raw)
		got, why := checkFarmDB(context.Background(), &farmDB{path: path})
		if got != "damaged" || why == "" {
			t.Fatalf("checkFarmDB = %q %q", got, why)
		}
	})
	t.Run("not a database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "farm.db")
		writeFixture(t, path, bytes.Repeat([]byte("synthetic "), 512))
		got, why := checkFarmDB(context.Background(), &farmDB{path: path})
		if got != "damaged" || why == "" {
			t.Fatalf("checkFarmDB = %q %q", got, why)
		}
	})
}

// The check sees committed WAL content, runs while the shared gate is held by
// a writer and changes neither the database nor the WAL.
func TestStartupHealthReadOnlyWAL(t *testing.T) {
	path := startupSynthetic(t, "CREATE TABLE unrelated(id INTEGER PRIMARY KEY)")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, startupCoreTables); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DROP TABLE users"); err != nil {
		t.Fatal(err)
	}
	main, wal := readFixture(t, path), readFixture(t, path+"-wal")
	if status, detail := checkFarmDB(ctx, db); status != "healthy" {
		t.Fatalf("checkFarmDB = %q %q", status, detail)
	}
	if !bytes.Equal(main, readFixture(t, path)) || !bytes.Equal(wal, readFixture(t, path+"-wal")) {
		t.Fatal("the check changed the database or the WAL")
	}
}

func TestStartupHealthCancelledBeforeRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	db := &farmDB{path: startupSynthetic(t, startupCoreTables)}
	if status, _ := checkFarmDB(ctx, db); status != "not_checked" {
		t.Fatalf("status = %q", status)
	}
}

func TestStartupHealthTimeoutRetries(t *testing.T) {
	blocked := func(ctx context.Context) (string, string) {
		<-ctx.Done()
		return "not_checked", "interrupted"
	}
	t.Run("the second attempt answers", func(t *testing.T) {
		var calls atomic.Int32
		h := startStartupHealth(context.Background(), func(ctx context.Context) (string, string) {
			if calls.Add(1) == 1 {
				return blocked(ctx)
			}
			return "healthy", ""
		}, time.Second, time.Millisecond)
		defer h.stop()
		startupWait(t, h.done, "the retry")
		got := startupStats(t, h)
		if calls.Load() != 2 || got["status"] != "healthy" || got["attempts"] != 2.0 || got["detail"] != nil ||
			got["retry_in_ms"] != nil || got["health_state"] != nil || got["check_ms"] == nil {
			t.Fatalf("calls = %d, database = %v", calls.Load(), got)
		}
	})
	t.Run("one retry only", func(t *testing.T) {
		var calls atomic.Int32
		h := startStartupHealth(context.Background(), func(ctx context.Context) (string, string) {
			calls.Add(1)
			return blocked(ctx)
		}, 10*time.Millisecond, time.Millisecond)
		defer h.stop()
		startupWait(t, h.done, "the last attempt")
		got := startupStats(t, h)
		if calls.Load() != 2 || got["status"] != "not_checked_timeout" || got["detail"] != "check exceeded 10 ms" ||
			got["retry_in_ms"] != nil || got["health_state"] != "database_not_checked" || got["timeout_ms"] != 10.0 {
			t.Fatalf("calls = %d, database = %v", calls.Load(), got)
		}
	})
	t.Run("a verdict is not retried", func(t *testing.T) {
		var calls atomic.Int32
		h := startStartupHealth(context.Background(), func(context.Context) (string, string) {
			calls.Add(1)
			return "damaged", "synthetic"
		}, time.Minute, time.Millisecond)
		defer h.stop()
		startupWait(t, h.done, "the verdict")
		if got := startupStats(t, h); calls.Load() != 1 || got["health_state"] != "database_damaged" || got["detail"] != "synthetic" {
			t.Fatalf("calls = %d, database = %v", calls.Load(), got)
		}
	})
}

func TestStartupHealthCancel(t *testing.T) {
	t.Run("during an attempt", func(t *testing.T) {
		entered := make(chan struct{})
		var left atomic.Bool
		h := startStartupHealth(context.Background(), func(ctx context.Context) (string, string) {
			close(entered)
			<-ctx.Done()
			left.Store(true)
			return "not_checked", "interrupted"
		}, time.Hour, time.Hour)
		startupWait(t, entered, "the attempt")
		if got := startupStats(t, h); got["status"] != "checking" || got["health_state"] != "database_checking" ||
			got["attempts"] != 1.0 || got["check_ms"] != nil {
			t.Fatalf("database = %v", got)
		}
		h.stop()
		h.stop()
		if !left.Load() {
			t.Fatal("stop returned before the attempt did")
		}
	})
	t.Run("while a retry waits", func(t *testing.T) {
		var calls atomic.Int32
		h := startStartupHealth(context.Background(), func(context.Context) (string, string) {
			calls.Add(1)
			return "not_checked", "synthetic"
		}, time.Hour, startupRetryDelay)
		defer h.stop()
		for deadline := time.Now().Add(30 * time.Second); startupStats(t, h)["retry_in_ms"] != 900000.0; {
			if time.Now().After(deadline) {
				t.Fatalf("no retry is waiting: %v", startupStats(t, h))
			}
			time.Sleep(time.Millisecond)
		}
		h.stop()
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
}

// A poll answers from the cache: a later change of the file is not scanned.
func TestStartupHealthCachedResult(t *testing.T) {
	db := &farmDB{path: startupSynthetic(t, startupCoreTables)}
	var calls atomic.Int32
	h := startStartupHealth(context.Background(), func(ctx context.Context) (string, string) {
		calls.Add(1)
		return checkFarmDB(ctx, db)
	}, startupCheckTimeout, startupRetryDelay)
	defer h.stop()
	startupWait(t, h.done, "the check")
	first := startupStats(t, h)
	if first["status"] != "healthy" || first["timeout_ms"] != 600000.0 || first["health_state"] != nil {
		t.Fatalf("database = %v", first)
	}
	if err := os.Remove(db.path); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := startupStats(t, h); got["status"] != "healthy" || got["check_ms"] != first["check_ms"] {
			t.Fatalf("database = %v", got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

// runActive starts the check without waiting for it, and joins it before the
// lease is released on every way out.
func TestStartupHealthRunActiveLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, mqtt, want string }{
		{"invalid bind", "", "invalid port"},
		// Refused from its scheme alone; nothing is dialled.
		{"failed MQTT", "ssl://broker.invalid:1", "local MQTT:"},
		{"cancellation", "tcp://broker.invalid:1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			farmBootInject(t)
			root, _ := farmBootFixture(t, false)
			t.Setenv("OSI_EDGE_MQTT_URL", tc.mqtt)
			lock := filepath.Join(root, "var", "lock", "osi-edge-boot.lock")
			var left, held atomic.Bool
			previous := runStartupCheck
			runStartupCheck = func(ctx context.Context, _ *farmDB) (string, string) {
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond) // a return without the join would win
				held.Store(farmOwnLockBusy(lock))
				left.Store(true)
				return "not_checked", "interrupted"
			}
			t.Cleanup(func() { runStartupCheck = previous })
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := runActive(ctx, func() error {
				cancel()
				return errors.New("synthetic: no dial")
			})
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("runActive = %v, want %q", err, tc.want)
			}
			if !left.Load() || !held.Load() {
				t.Fatalf("check joined = %t, lease held while it ran = %t", left.Load(), held.Load())
			}
			if farmOwnLockBusy(lock) {
				t.Fatal("runActive returned but the lock is still held")
			}
		})
	}
}
