//go:build linux

package farmboot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Every fixture is a synthetic stage in a temp root. The two-process controls
// re-execute this test binary only, with captured output and no shell.

func ownSHA(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// walStageFiles builds a committed-WAL stage in a fresh directory and returns
// the paths of its main file and -wal. A second connection holds a read mark
// while the change commits, so nothing is checkpointed.
func walStageFiles(t *testing.T, statements ...string) (mainPath, walPath string) {
	t.Helper()
	ctx := context.Background()
	src := seedCopy(t)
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
	mainPath = filepath.Join(t.TempDir(), "farming.db")
	walPath = mainPath + "-wal"
	for _, pair := range [][2]string{{src, mainPath}, {src + "-wal", walPath}} {
		raw, err := os.ReadFile(pair[0])
		if err != nil || len(raw) == 0 {
			t.Fatalf("the stage has no %s", filepath.Base(pair[0]))
		}
		if err := os.WriteFile(pair[1], raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Rollback()
	_ = conn.Close()
	_ = holder.Close()
	return mainPath, walPath
}

func ownAncestors(path string) []uint32 {
	var owners []uint32
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				owners = append(owners, st.Uid)
			}
		}
		if dir == "/" {
			return owners
		}
	}
}

type ownFixture struct {
	t                                                *testing.T
	root, dbDir, dbPath, lockPath, journal, sentinel string
	req                                              OwnershipRequest
	rechecks, opened, closed                         int
	recheckFn                                        func(n int) error
	beforeGuard, afterGuard                          func()
	closeErr                                         error
	openErr                                          error
	afterGuardErr                                    error // the opener fails after a passing guard
	skipGuard                                        bool  // the opener never runs the guard
}

// newOwnFixture lays out <root>/data/db (the stage), <root>/var/lock and
// <root>/var/run. A nil walPath makes a rollback-journal stage from the seed.
func newOwnFixture(t *testing.T, mainPath, walPath string) *ownFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &ownFixture{t: t, root: root}
	f.dbDir = filepath.Join(root, "data", "db")
	for _, dir := range []string{f.dbDir, filepath.Join(root, "var", "lock"), filepath.Join(root, "var", "run")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.dbPath = filepath.Join(f.dbDir, "farming.db")
	f.lockPath = filepath.Join(root, "var", "lock", "osi-edge-boot.lock")
	f.journal = filepath.Join(f.dbDir, "osi-account-link-config.json")
	f.sentinel = filepath.Join(root, "var", "run", "osi-identity-restart.json")
	if mainPath == "" {
		mainPath = seedCopy(t)
	}
	copyFile := func(from, to string) {
		raw, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(mainPath, f.dbPath)
	stage := StageEvidence{
		SelectedGeneration: "gen-1", HeldGeneration: "gen-1", HoldActive: true,
		DisposableStage: true, MainSHA256: ownSHA(t, f.dbPath),
	}
	if walPath != "" {
		copyFile(walPath, f.dbPath+"-wal")
		stage.WALPresent, stage.WALSHA256 = true, ownSHA(t, f.dbPath+"-wal")
	}
	if err := os.WriteFile(f.lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.req = OwnershipRequest{
		Reference: pinnedReference(t), Stage: stage,
		DBPath: f.dbPath, LockPath: f.lockPath, AccountLinkJournalPath: f.journal, IdentitySentinelPath: f.sentinel,
		Policy: FSPolicy{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), AllowNonRoot: true, AncestorUIDs: ownAncestors(root)},
	}
	f.req.Recheck = func(ctx context.Context) error {
		f.rechecks++
		if f.recheckFn != nil {
			return f.recheckFn(f.rechecks)
		}
		return nil
	}
	return f
}

// acquire runs the handoff with a fake writable opener that calls the guard as
// the real one does, between connecting and the first write.
func (f *ownFixture) acquire(ctx context.Context) (*Lease, error) {
	return AcquireAndHandoff(ctx, f.req,
		func(ctx context.Context, p string, guard func(context.Context) error) error {
			f.opened++
			if f.beforeGuard != nil {
				f.beforeGuard()
			}
			if f.openErr != nil {
				return f.openErr
			}
			if !f.skipGuard {
				if err := guard(ctx); err != nil {
					return err
				}
			}
			if f.afterGuard != nil {
				f.afterGuard()
			}
			return f.afterGuardErr
		},
		func() error {
			f.closed++
			return f.closeErr
		})
}

func wantOwn(t *testing.T, err error, phase, detail string) *OwnershipError {
	t.Helper()
	var oe *OwnershipError
	if !errors.As(err, &oe) {
		t.Fatalf("error = %v, want *OwnershipError", err)
	}
	if !oe.HoldKept || (phase != "" && oe.Phase != phase) || (detail != "" && oe.Detail != detail) {
		t.Fatalf("error = %s/%s hold-kept %t, want %s/%s", oe.Phase, oe.Detail, oe.HoldKept, phase, detail)
	}
	return oe
}

// lockFree reports whether another open file description can take the flock.
func lockFree(t *testing.T, lockPath string) bool {
	t.Helper()
	fd, err := unix.Open(lockPath, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open the lock: %v", err)
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false
	}
	_ = unix.Flock(fd, unix.LOCK_UN)
	return true
}

func memberBytes(t *testing.T, f *ownFixture) (mainSum, walSum string) {
	t.Helper()
	mainSum = ownSHA(t, f.dbPath)
	if _, err := os.Lstat(f.dbPath + "-wal"); err == nil {
		walSum = ownSHA(t, f.dbPath+"-wal")
	}
	return
}

// refusedStageIntact checks what a refused inspection may leave behind: the
// main file and the WAL at exactly their claimed digests, no -journal, and the
// same file set. The one documented exception is SQLite's own: it may create
// or update the derived -shm and, as root, advance the WAL ctime.
// A pre-existing -shm must still be there.
func refusedStageIntact(t *testing.T, f *ownFixture, entries []string) {
	t.Helper()
	mainSum, walSum := memberBytes(t, f)
	if mainSum != f.req.Stage.MainSHA256 || walSum != f.req.Stage.WALSHA256 {
		t.Fatal("a refused inspection changed the main file or the WAL")
	}
	if _, err := os.Lstat(f.dbPath + "-journal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused inspection left a -journal: %v", err)
	}
	shm := filepath.Base(f.dbPath) + "-shm"
	drop := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == shm })
	}
	after := dirEntries(t, f.dbPath)
	if !slices.Equal(drop(after), drop(entries)) || (slices.Contains(entries, shm) && !slices.Contains(after, shm)) {
		t.Fatalf("a refused inspection changed the file set: %v, was %v", after, entries)
	}
}

// flipLastByte changes a member's content in place, on the same inode the
// owner has pinned.
func flipLastByte(t *testing.T, p string) {
	t.Helper()
	h, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	info, err := h.Stat()
	if err != nil || info.Size() == 0 {
		t.Fatalf("stat %s: %v", filepath.Base(p), err)
	}
	b := make([]byte, 1)
	if _, err := h.ReadAt(b, info.Size()-1); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xff
	if _, err := h.WriteAt(b, info.Size()-1); err != nil {
		t.Fatal(err)
	}
}

// TestFarmOwnershipRefusalRedigest pins the re-digest after an inspection
// refusal: the refusal stands only while the main file and the claimed WAL
// still match their claims through the pinned descriptors, and a write to
// either member before the refusal is reported as a changed digest. The
// integrity refusal is injected after a real read, because a stage that fails
// only PRAGMA integrity_check is not built here.
func TestFarmOwnershipRefusalRedigest(t *testing.T) {
	ctx := context.Background()
	refusals := []struct {
		name, statement, detail string
		inject                  bool
	}{
		{"a ledger refusal", "UPDATE schema_migrations SET checksum='" + strings.Repeat("b", 64) + "' WHERE version=86", "ledger/checksum", false},
		{"a catalog refusal", "CREATE TABLE zz_extra (a)", "catalog/objects", false},
		{"an integrity refusal", "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')", "integrity/failed", true},
	}
	read := func(o *owner, inject bool, write func()) func(context.Context) error {
		return func(ctx context.Context) error {
			err := o.inspect(ctx)
			if inject && err == nil {
				err = ownInspectError(ctx, refuse(CategoryIntegrity, "failed"))
			}
			if write != nil {
				write()
			}
			return err
		}
	}
	for _, rc := range refusals {
		for _, shm := range []string{"absent", "preexisting"} {
			t.Run(rc.name+" stands with the -shm "+shm, func(t *testing.T) {
				m, w := walStageFiles(t, rc.statement)
				f := newOwnFixture(t, m, w)
				if shm == "preexisting" {
					if err := os.WriteFile(f.dbPath+"-shm", nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				o := pinnedOwner(t, f)
				entries := dirEntries(t, f.dbPath)
				wantOwn(t, o.inspectOwned(ctx, unix.Geteuid(), read(o, rc.inject, nil)), "inspect", rc.detail)
				refusedStageIntact(t, f, entries)
			})
		}
		for member, label := range map[string]string{"": "main file", "-wal": "WAL"} {
			t.Run(rc.name+" after a write to the "+label+" is a changed digest", func(t *testing.T) {
				m, w := walStageFiles(t, rc.statement)
				f := newOwnFixture(t, m, w)
				o := pinnedOwner(t, f)
				err := o.inspectOwned(ctx, unix.Geteuid(), read(o, rc.inject, func() { flipLastByte(t, f.dbPath+member) }))
				wantOwn(t, err, "verify", "digest")
			})
		}
	}
}

func TestFarmOwnershipCommittedWAL(t *testing.T) {
	ctx := context.Background()
	t.Run("a committed WAL passes, is untouched and its shm effect is reported", func(t *testing.T) {
		mainPath, walPath := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		f := newOwnFixture(t, mainPath, walPath)
		lease, err := f.acquire(ctx)
		if err != nil || lease == nil {
			t.Fatalf("AcquireAndHandoff: %v", err)
		}
		if got := lease.SidecarEffect().SHM; got != "created" {
			t.Fatalf("shm effect = %q, want created", got)
		}
		mainSum, walSum := memberBytes(t, f)
		if mainSum != f.req.Stage.MainSHA256 || walSum != f.req.Stage.WALSHA256 {
			t.Fatal("inspection changed the main file or the WAL")
		}
		if f.opened != 1 || f.closed != 0 || f.rechecks < 3 {
			t.Fatalf("opened %d closed %d rechecks %d, want 1, 0, at least 3", f.opened, f.closed, f.rechecks)
		}
		if lockFree(t, f.lockPath) {
			t.Fatal("the lease does not hold the lock")
		}
		if err := lease.Close(); err != nil || lease.Close() != nil {
			t.Fatalf("Close: %v", err)
		}
		if !lockFree(t, f.lockPath) {
			t.Fatal("closing the lease did not release the lock")
		}
		if _, err := os.Lstat(f.lockPath); err != nil {
			t.Fatal("releasing the lock removed the lock file")
		}
	})
	stageRefusals := []struct {
		name       string
		statements []string
		detail     string
	}{
		{"a WAL-only wrong ledger checksum", []string{"UPDATE schema_migrations SET checksum='" + strings.Repeat("b", 64) + "' WHERE version=86"}, "ledger/checksum"},
		{"a WAL-only extra ledger row", []string{"INSERT INTO schema_migrations (version,name,checksum,status) VALUES (87,'x','" + strings.Repeat("a", 64) + "','applied')"}, "ledger/length"},
		{"a WAL-only catalog change", []string{"CREATE TABLE zz_extra (a)"}, "catalog/objects"},
		{"a WAL-only changed table", []string{"ALTER TABLE schema_migrations DROP COLUMN backup_path"}, "catalog/fingerprints"},
	}
	for _, tc := range stageRefusals {
		for _, shm := range []string{"absent", "preexisting"} {
			t.Run("refuses "+tc.name+" with the -shm "+shm, func(t *testing.T) {
				mainPath, walPath := walStageFiles(t, tc.statements...)
				f := newOwnFixture(t, mainPath, walPath)
				if shm == "preexisting" {
					if err := os.WriteFile(f.dbPath+"-shm", nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				entries := dirEntries(t, f.dbPath)
				lease, err := f.acquire(ctx)
				wantOwn(t, err, "inspect", tc.detail)
				if lease != nil || f.opened != 0 || f.closed != 0 {
					t.Fatalf("lease %v opened %d closed %d, want none", lease, f.opened, f.closed)
				}
				refusedStageIntact(t, f, entries)
				if !lockFree(t, f.lockPath) {
					t.Fatal("a refused inspection kept the lock")
				}
			})
		}
	}
	t.Run("the WAL-only row is really read", func(t *testing.T) {
		mainPath, walPath := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		f := newOwnFixture(t, mainPath, walPath)
		lease, err := f.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		db, err := sql.Open("sqlite", "file:"+f.dbPath+"?mode=ro&_pragma=query_only(ON)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM app_settings WHERE key='wal_only'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("WAL-only rows = %d, %v, want 1", n, err)
		}
	})
	t.Run("claims that do not match the staged set refuse before SQLite", func(t *testing.T) {
		otherMain, otherWAL := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('other', 'set')")
		_ = otherMain
		cases := []struct {
			name   string
			wal    bool
			edit   func(f *ownFixture)
			detail string
		}{
			{"a wrong main digest", true, func(f *ownFixture) { f.req.Stage.MainSHA256 = strings.Repeat("0", 64) }, "digest"},
			{"a wrong WAL digest", true, func(f *ownFixture) { f.req.Stage.WALSHA256 = strings.Repeat("0", 64) }, "digest"},
			{"a WAL that is not claimed", true, func(f *ownFixture) { f.req.Stage.WALPresent, f.req.Stage.WALSHA256 = false, "" }, "wal_claim"},
			{"a claimed WAL that is missing", true, func(f *ownFixture) {
				if err := os.Remove(f.dbPath + "-wal"); err != nil {
					f.t.Fatal(err)
				}
			}, "wal_claim"},
			{"a stage that may not have its shm touched", true, func(f *ownFixture) { f.req.Stage.DisposableStage = false }, "disposable_required"},
			{"a WAL from another stage beside this main file", true, func(f *ownFixture) {
				raw, err := os.ReadFile(otherWAL)
				if err != nil {
					f.t.Fatal(err)
				}
				if err := os.WriteFile(f.dbPath+"-wal", raw, 0o600); err != nil {
					f.t.Fatal(err)
				}
			}, "digest"},
			{"a rollback-journal header with a claimed WAL", false, func(f *ownFixture) {
				f.req.Stage.WALPresent, f.req.Stage.WALSHA256 = true, strings.Repeat("a", 64)
			}, "delete_with_wal"},
			{"a rollback-journal database with a stray shm", false, func(f *ownFixture) {
				if err := os.WriteFile(f.dbPath+"-shm", []byte("x"), 0o600); err != nil {
					f.t.Fatal(err)
				}
			}, "delete_with_wal"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var f *ownFixture
				if tc.wal {
					m, w := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
					f = newOwnFixture(t, m, w)
				} else {
					f = newOwnFixture(t, "", "")
				}
				tc.edit(f)
				entries := dirEntries(t, f.dbPath)
				lease, err := f.acquire(ctx)
				wantOwn(t, err, "members", tc.detail)
				if lease != nil || f.opened != 0 {
					t.Fatal("a refused set produced a lease or an open")
				}
				if !slices.Equal(dirEntries(t, f.dbPath), entries) {
					t.Fatal("a refused set changed the directory: SQLite was opened")
				}
			})
		}
	})
	t.Run("a stage without a claimed digest or an active hold is refused up front", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		for name, edit := range map[string]func(){
			"a short digest": func() { f.req.Stage.MainSHA256 = "abc" },
			"no active hold": func() { f.req.Stage.HoldActive = false },
			"generations differ": func() {
				f.req.Stage.HeldGeneration = "gen-2"
			},
			"no recheck":      func() { f.req.Recheck = nil },
			"no reference":    func() { f.req.Reference = nil },
			"a relative path": func() { f.req.DBPath = "farming.db" },
		} {
			saved := f.req
			edit()
			lease, err := f.acquire(ctx)
			if lease != nil || f.opened != 0 {
				t.Fatalf("%s: the request was accepted", name)
			}
			wantOwn(t, err, "request", "")
			f.req = saved
		}
	})
}

func TestFarmOwnershipUnsafePathsMembersAndHolds(t *testing.T) {
	ctx := context.Background()
	type refusal struct {
		name          string
		wal           bool
		edit          func(f *ownFixture)
		phase, detail string
	}
	link := func(oldname, newname string) func(f *ownFixture) {
		return func(f *ownFixture) {
			if err := os.Link(oldname, newname); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	cases := []refusal{
		{"the database is a symlink", false, func(f *ownFixture) {
			real := filepath.Join(f.root, "real.db")
			if err := os.Rename(f.dbPath, real); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(real, f.dbPath); err != nil {
				f.t.Fatal(err)
			}
		}, "members", "unsafe"},
		{"the database has two links", false, func(f *ownFixture) { link(f.dbPath, filepath.Join(f.root, "second.db"))(f) }, "members", "unsafe"},
		{"the database is writable by others", false, func(f *ownFixture) {
			if err := os.Chmod(f.dbPath, 0o666); err != nil {
				f.t.Fatal(err)
			}
		}, "members", "unsafe"},
		{"the database is missing", false, func(f *ownFixture) { _ = os.Remove(f.dbPath) }, "members", "missing"},
		{"an orphan -wal without a database", false, func(f *ownFixture) {
			_ = os.Remove(f.dbPath)
			_ = os.WriteFile(f.dbPath+"-wal", []byte("x"), 0o600)
		}, "members", "orphan_sidecar"},
		{"a -journal beside the database", false, func(f *ownFixture) { _ = os.WriteFile(f.dbPath+"-journal", []byte("x"), 0o600) }, "members", "journal"},
		{"the -wal is a FIFO", true, func(f *ownFixture) {
			_ = os.Remove(f.dbPath + "-wal")
			if err := unix.Mkfifo(f.dbPath+"-wal", 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "members", "unsafe"},
		{"the -wal has two links", true, func(f *ownFixture) { link(f.dbPath+"-wal", filepath.Join(f.root, "second-wal"))(f) }, "members", "unsafe"},
		{"the -shm is a symlink", true, func(f *ownFixture) {
			_ = os.Symlink(filepath.Join(f.root, "nowhere"), f.dbPath+"-shm")
		}, "members", "unsafe"},
		{"the -shm is writable by the group", true, func(f *ownFixture) {
			if err := os.WriteFile(f.dbPath+"-shm", nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Chmod(f.dbPath+"-shm", 0o660); err != nil {
				f.t.Fatal(err)
			}
		}, "members", "unsafe"},
		{"the database directory is writable by the group", false, func(f *ownFixture) {
			if err := os.Chmod(f.dbDir, 0o770); err != nil {
				f.t.Fatal(err)
			}
		}, "path", "unsafe"},
		{"a parent component is a symlink", false, func(f *ownFixture) {
			if err := os.Symlink(filepath.Join(f.root, "data"), filepath.Join(f.root, "linkdata")); err != nil {
				f.t.Fatal(err)
			}
			f.req.DBPath = filepath.Join(f.root, "linkdata", "db", "farming.db")
		}, "path", "unsafe"},
		{"the lock directory is missing", false, func(f *ownFixture) { _ = os.RemoveAll(filepath.Dir(f.lockPath)) }, "path", "missing"},
		{"the account-link directory is missing", false, func(f *ownFixture) {
			f.req.AccountLinkJournalPath = filepath.Join(f.root, "absent", "osi-account-link-config.json")
		}, "path", "missing"},
		{"the lock is a symlink", false, func(f *ownFixture) {
			real := filepath.Join(f.root, "real.lock")
			_ = os.Rename(f.lockPath, real)
			_ = os.Symlink(real, f.lockPath)
		}, "lock", "open"},
		{"the lock has two links", false, func(f *ownFixture) { link(f.lockPath, filepath.Join(f.root, "second.lock"))(f) }, "lock", "unsafe"},
		{"the lock is writable by others", false, func(f *ownFixture) { _ = os.Chmod(f.lockPath, 0o666) }, "lock", "unsafe"},
		{"the lock is a directory", false, func(f *ownFixture) {
			_ = os.Remove(f.lockPath)
			_ = os.Mkdir(f.lockPath, 0o700)
		}, "lock", "open"},
		{"a hold leaf name the filesystem cannot stat", false, func(f *ownFixture) {
			f.req.IdentitySentinelPath = filepath.Join(f.root, "var", "run", strings.Repeat("a", 300))
		}, "hold", "unreadable"},
	}
	holdPaths := func(f *ownFixture) map[string]string {
		return map[string]string{
			"recovery marker":      f.dbPath + ".osi-recovery",
			"repair lock":          f.dbPath + ".legacy-device-fk-repair.lock",
			"writer hold":          f.dbPath + ".legacy-device-fk-writer-hold",
			"account-link journal": f.journal,
			"identity sentinel":    f.sentinel,
		}
	}
	for name := range holdPaths(&ownFixture{dbPath: "/x/farming.db", journal: "/x/j", sentinel: "/x/s"}) {
		name := name
		cases = append(cases,
			refusal{"a regular " + name, false, func(f *ownFixture) { _ = os.WriteFile(holdPaths(f)[name], []byte("{}"), 0o600) }, "hold", "present"},
			refusal{"a dangling link as the " + name, false, func(f *ownFixture) {
				_ = os.Symlink(filepath.Join(f.root, "nowhere"), holdPaths(f)[name])
			}, "hold", "present"},
			refusal{"a directory as the " + name, false, func(f *ownFixture) { _ = os.Mkdir(holdPaths(f)[name], 0o700) }, "hold", "present"},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var f *ownFixture
			if tc.wal {
				m, w := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
				f = newOwnFixture(t, m, w)
			} else {
				f = newOwnFixture(t, "", "")
			}
			tc.edit(f)
			before := dirEntries(t, f.dbPath)
			lease, err := f.acquire(ctx)
			wantOwn(t, err, tc.phase, tc.detail)
			if lease != nil || f.opened != 0 || f.closed != 0 {
				t.Fatalf("lease %v opened %d closed %d, want none", lease, f.opened, f.closed)
			}
			if tc.phase == "members" || tc.phase == "hold" {
				if !slices.Equal(dirEntries(t, f.dbPath), before) {
					t.Fatal("a refusal changed the database directory: SQLite was opened or a hold was touched")
				}
			}
			if tc.phase == "hold" || tc.phase == "members" {
				if !lockFree(t, f.lockPath) {
					t.Fatal("a refusal kept the lock")
				}
			}
		})
	}
}

func TestFarmOwnershipHandoffReplacement(t *testing.T) {
	ctx := context.Background()
	replaceInode := func(f *ownFixture) {
		raw, err := os.ReadFile(f.dbPath)
		if err != nil {
			f.t.Fatal(err)
		}
		tmp := f.dbPath + ".new"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Rename(tmp, f.dbPath); err != nil {
			f.t.Fatal(err)
		}
	}
	cases := []struct {
		name          string
		setup         func(f *ownFixture)
		phase, detail string
	}{
		{"a late hold before the guard", func(f *ownFixture) {
			f.beforeGuard = func() { _ = os.WriteFile(f.dbPath+".osi-recovery", nil, 0o600) }
		}, "hold", "present"},
		{"another generation (inode) before the guard", func(f *ownFixture) { f.beforeGuard = func() { replaceInode(f) } }, "verify", "member_replaced"},
		// The guard refuses the changed stat (member_changed); the re-digest
		// after that refusal reports the changed bytes, which take precedence.
		{"the database changed in place before the guard", func(f *ownFixture) {
			f.beforeGuard = func() {
				h, err := os.OpenFile(f.dbPath, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					f.t.Fatal(err)
				}
				_, _ = h.Write([]byte{0})
				_ = h.Close()
			}
		}, "verify", "digest"},
		{"the parent directory replaced", func(f *ownFixture) {
			f.beforeGuard = func() {
				_ = os.Rename(f.dbDir, f.dbDir+".old")
				_ = os.Mkdir(f.dbDir, 0o700)
			}
		}, "verify", "path_replaced"},
		{"the lock unlinked and recreated", func(f *ownFixture) {
			f.beforeGuard = func() {
				_ = os.Remove(f.lockPath)
				_ = os.WriteFile(f.lockPath, nil, 0o600)
			}
		}, "lock", "replaced"},
		{"a recheck that fails in the guard", func(f *ownFixture) {
			f.recheckFn = func(n int) error {
				if n == 3 {
					return errors.New("RECHECK-CANARY")
				}
				return nil
			}
		}, "verify", "recheck"},
		{"an opener that never runs the guard", func(f *ownFixture) { f.skipGuard = true }, "open", "guard"},
		// The opener's failure after a passing guard is an open failure: the
		// runtime may have written, so it is neither re-digested nor an
		// ownership refusal, even though the main file changed here.
		{"an open failure after the guard", func(f *ownFixture) {
			f.afterGuard = func() { flipLastByte(f.t, f.dbPath) }
			f.afterGuardErr = errors.New("AFTER-GUARD-CANARY")
		}, "open", "after_guard"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnFixture(t, "", "")
			tc.setup(f)
			lease, err := f.acquire(ctx)
			wantOwn(t, err, tc.phase, tc.detail)
			if lease != nil || f.opened != 1 || f.closed != 1 {
				t.Fatalf("lease %v opened %d closed %d, want no lease and the writable resources closed once", lease, f.opened, f.closed)
			}
			if strings.Contains(err.Error(), "CANARY") {
				t.Fatal("the error carries callback text")
			}
			if !lockFree(t, f.lockPath) {
				t.Fatal("a failed handoff kept the lock")
			}
		})
	}
	// The guard is the final ownership refusal point: what happens after it
	// passed (a late hold, another inode, a recheck that would fail) refuses
	// nothing, and Recheck is not called again.
	after := []struct {
		name  string
		setup func(f *ownFixture)
	}{
		{"a late hold after the guard", func(f *ownFixture) {
			f.afterGuard = func() { _ = os.WriteFile(f.journal, []byte("{}"), 0o600) }
		}},
		{"the database replaced after the guard", func(f *ownFixture) { f.afterGuard = func() { replaceInode(f) } }},
		{"a recheck that would fail after the guard", func(f *ownFixture) {
			f.recheckFn = func(n int) error {
				if n > 3 {
					return errors.New("RECHECK-CANARY")
				}
				return nil
			}
		}},
	}
	for _, tc := range after {
		t.Run(tc.name+" is not a refusal", func(t *testing.T) {
			f := newOwnFixture(t, "", "")
			tc.setup(f)
			lease, err := f.acquire(ctx)
			if err != nil || lease == nil {
				t.Fatalf("AcquireAndHandoff: %v, want a lease: the guard is the final refusal point", err)
			}
			if f.rechecks != 3 || f.opened != 1 || f.closed != 0 {
				t.Fatalf("rechecks %d opened %d closed %d, want 3 (before inspection, before open, at guard), 1, 0", f.rechecks, f.opened, f.closed)
			}
			if err := lease.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("a truncated lock file and runtime writes are not replacement", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		f.beforeGuard = func() {
			if err := os.Truncate(f.lockPath, 0); err != nil {
				f.t.Fatal(err)
			}
		}
		f.afterGuard = func() {
			h, err := os.OpenFile(f.dbPath, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				f.t.Fatal(err)
			}
			_, _ = h.Write([]byte{0})
			_ = h.Close()
		}
		lease, err := f.acquire(ctx)
		if err != nil || lease == nil {
			t.Fatalf("AcquireAndHandoff: %v", err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// checkpointedMain is a WAL-mode (2,2) copy of the seed with no -wal or -shm.
func checkpointedMain(t *testing.T) string {
	t.Helper()
	path := seedCopy(t)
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

func TestFarmOwnershipCheckpointedWAL(t *testing.T) {
	ctx := context.Background()
	sidecars := []string{"-wal", "-shm", "-journal"}
	absent := func(f *ownFixture) {
		for _, suffix := range sidecars {
			if _, err := os.Lstat(f.dbPath + suffix); !errors.Is(err, os.ErrNotExist) {
				f.t.Fatalf("%s is present: %v", suffix, err)
			}
		}
	}
	empty := func(f *ownFixture, suffix string) {
		if err := os.WriteFile(f.dbPath+suffix, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	dangling := func(f *ownFixture, suffix string) {
		if err := os.Symlink(filepath.Join(f.root, "nowhere"), f.dbPath+suffix); err != nil {
			f.t.Fatal(err)
		}
	}
	t.Run("hands off with no sidecar through the guard", func(t *testing.T) {
		f := newOwnFixture(t, checkpointedMain(t), "")
		f.beforeGuard, f.afterGuard = func() { absent(f) }, func() { absent(f) }
		lease, err := f.acquire(ctx)
		if err != nil {
			t.Fatalf("AcquireAndHandoff: %v", err)
		}
		defer lease.Close()
		absent(f)
		if got := lease.SidecarEffect().SHM; got != "absent" || f.opened != 1 || ownSHA(t, f.dbPath) != f.req.Stage.MainSHA256 {
			t.Fatalf("shm effect %q, opened %d, or the main file changed", got, f.opened)
		}
	})
	before := []struct {
		name, suffix, detail string
		add                  func(*ownFixture, string)
	}{
		{"an empty -wal", "-wal", "wal_claim", empty},
		{"an empty -shm", "-shm", "shm_unexpected", empty},
		{"an empty -journal", "-journal", "journal", empty},
		{"a dangling -wal", "-wal", "unsafe", dangling},
		{"a dangling -shm", "-shm", "unsafe", dangling},
		{"a dangling -journal", "-journal", "journal", dangling},
	}
	for _, tc := range before {
		t.Run("refuses "+tc.name+" before the read", func(t *testing.T) {
			f := newOwnFixture(t, checkpointedMain(t), "")
			tc.add(f, tc.suffix)
			entries := dirEntries(t, f.dbPath)
			lease, err := f.acquire(ctx)
			wantOwn(t, err, "members", tc.detail)
			if lease != nil || f.opened != 0 || !slices.Equal(dirEntries(t, f.dbPath), entries) {
				t.Fatal("a refused set was opened or changed")
			}
		})
	}
	details := map[string]string{"-wal": "wal_appeared", "-shm": "shm_appeared", "-journal": "journal"}
	for _, suffix := range sidecars {
		for kind, create := range map[string]func(*ownFixture, string){"empty": empty, "dangling": dangling} {
			t.Run("refuses a late "+kind+" "+suffix+" at the guard", func(t *testing.T) {
				f := newOwnFixture(t, checkpointedMain(t), "")
				f.beforeGuard = func() { create(f, suffix) }
				lease, err := f.acquire(ctx)
				wantOwn(t, err, "verify", details[suffix])
				if lease != nil || f.opened != 1 || f.closed != 1 {
					t.Fatalf("lease %v opened %d closed %d, want one closed open", lease, f.opened, f.closed)
				}
				if _, err := os.Lstat(f.dbPath + suffix); err != nil {
					t.Fatalf("the unexpected %s was removed: %v", suffix, err)
				}
			})
		}
	}
}

// pinnedOwner runs the handoff's own steps up to the inspection: the four
// directory pins, the lock and the pinned, digested members.
func pinnedOwner(t *testing.T, f *ownFixture) *owner {
	t.Helper()
	req := f.req
	o := &owner{req: req, ref: req.Reference.clone(), lockFD: -1, mainFD: -1, walFD: -1,
		dbBase: filepath.Base(req.DBPath), lockBase: filepath.Base(req.LockPath),
		journalBase: filepath.Base(req.AccountLinkJournalPath), sentBase: filepath.Base(req.IdentitySentinelPath)}
	t.Cleanup(func() { _ = o.closeAll() })
	for _, pin := range []struct {
		to     *dirPin
		path   string
		strict bool
	}{
		{&o.lockParent, req.LockPath, false},
		{&o.dbParent, req.DBPath, true},
		{&o.journalPin, req.AccountLinkJournalPath, false},
		{&o.sentPin, req.IdentitySentinelPath, false},
	} {
		got, err := o.walkDir(filepath.Dir(pin.path), pin.strict)
		if err != nil {
			t.Fatalf("walkDir: %v", err)
		}
		*pin.to = got
	}
	if err := o.acquireLock(); err != nil {
		t.Fatalf("acquireLock: %v", err)
	}
	if err := o.pinMembers(context.Background()); err != nil {
		t.Fatalf("pinMembers: %v", err)
	}
	return o
}

// touchCtime stands in for SQLite's fchown of the -wal as root: it sets the
// same mode again until the ctime has moved, and changes nothing else.
func touchCtime(t *testing.T, p string) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	before := snapOf(&st)
	for i := 0; i < 1000000; i++ {
		if err := unix.Chmod(p, st.Mode&0o7777); err != nil {
			t.Fatal(err)
		}
		if err := unix.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		if snapOf(&st).ctimeNs > before.ctimeNs {
			return
		}
	}
	t.Fatal("the ctime did not move")
}

func TestFarmOwnershipRootWALCtimeAcrossInspection(t *testing.T) {
	ctx := context.Background()
	newOwner := func(t *testing.T) (*ownFixture, *owner) {
		m, w := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
		f := newOwnFixture(t, m, w)
		return f, pinnedOwner(t, f)
	}
	restoreMtime := func(t *testing.T, p string, o *owner) {
		at := time.Unix(0, o.walSnap.mtimeNs)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("as root only the WAL ctime moves once, and every later check is exact", func(t *testing.T) {
		f, o := newOwner(t)
		mainBefore, walBefore := o.mainSnap, o.walSnap
		err := o.inspectOwned(ctx, 0, func(ctx context.Context) error {
			if err := o.inspect(ctx); err != nil {
				return err
			}
			touchCtime(t, f.dbPath+"-wal")
			return nil
		})
		if err != nil {
			t.Fatalf("inspectOwned: %v", err)
		}
		rest := o.walSnap
		rest.ctimeNs = walBefore.ctimeNs
		if o.mainSnap != mainBefore || rest != walBefore || o.walSnap.ctimeNs <= walBefore.ctimeNs {
			t.Fatal("more than the WAL ctime was taken as the new baseline")
		}
		if err := o.verify(ctx); err != nil {
			t.Fatalf("exact verify after the read: %v", err)
		}
		touchCtime(t, f.dbPath+"-wal")
		wantOwn(t, o.verify(ctx), "verify", "member_changed")
	})
	cases := []struct {
		name           string
		euid           int
		before, during func(t *testing.T, f *ownFixture, o *owner)
		detail         string // the refusal from inspectOwned; empty: it passes and the exact verify refuses
	}{
		{"as root, a content-only WAL change with the same size and mtime", 0, nil, func(t *testing.T, f *ownFixture, o *owner) {
			p := f.dbPath + "-wal"
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			h, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.WriteAt([]byte{raw[len(raw)-1] ^ 0xff}, int64(len(raw)-1)); err != nil {
				t.Fatal(err)
			}
			_ = h.Close()
			restoreMtime(t, p, o)
		}, "digest"},
		{"as root, a WAL size change", 0, nil, func(t *testing.T, f *ownFixture, o *owner) {
			p := f.dbPath + "-wal"
			h, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = h.Write([]byte{0})
			_ = h.Close()
			restoreMtime(t, p, o)
		}, "member_changed"},
		{"as root, a WAL mode change", 0, nil, func(t *testing.T, f *ownFixture, o *owner) {
			if err := os.Chmod(f.dbPath+"-wal", 0o400); err != nil {
				t.Fatal(err)
			}
		}, "member_changed"},
		{"as root, a WAL ctime move before the read", 0, func(t *testing.T, f *ownFixture, o *owner) {
			touchCtime(t, f.dbPath+"-wal")
		}, nil, "member_changed"},
		{"as root, a main-file ctime move", 0, nil, func(t *testing.T, f *ownFixture, o *owner) {
			touchCtime(t, f.dbPath)
		}, ""},
		{"not root, the same WAL ctime move", 1000, nil, func(t *testing.T, f *ownFixture, o *owner) {
			touchCtime(t, f.dbPath+"-wal")
		}, ""},
	}
	for _, tc := range cases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			f, o := newOwner(t)
			walBefore := o.walSnap
			if tc.before != nil {
				tc.before(t, f, o)
			}
			read := false
			err := o.inspectOwned(ctx, tc.euid, func(ctx context.Context) error {
				read = true
				if err := o.inspect(ctx); err != nil {
					return err
				}
				if tc.during != nil {
					tc.during(t, f, o)
				}
				return nil
			})
			if tc.detail != "" {
				wantOwn(t, err, "verify", tc.detail)
				if o.walSnap != walBefore {
					t.Fatal("a refusal moved the WAL baseline")
				}
				if tc.before != nil && read {
					t.Fatal("a change before the read did not stop the read")
				}
				return
			}
			if err != nil {
				t.Fatalf("inspectOwned: %v", err)
			}
			if tc.euid == 0 {
				rest := o.walSnap
				rest.ctimeNs = walBefore.ctimeNs
				if rest != walBefore || o.walSnap.ctimeNs < walBefore.ctimeNs {
					t.Fatal("the WAL baseline changed beyond a ctime advance")
				}
			} else if o.walSnap != walBefore {
				t.Fatal("the WAL baseline moved")
			}
			wantOwn(t, o.verify(ctx), "verify", "member_changed")
		})
	}
}

// TestFarmOwnershipHelperProcess is the child of the two-process controls. It
// does nothing unless the parent set its mode, so a normal run passes through.
func TestFarmOwnershipHelperProcess(t *testing.T) {
	mode := os.Getenv("OSI_FARM_OWNERSHIP_HELPER")
	if mode == "" {
		return
	}
	fd, err := unix.Open(os.Getenv("OSI_FARM_OWNERSHIP_LOCK"), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		os.Exit(4)
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			os.Exit(3)
		}
		os.Exit(4)
	}
	if mode == "try" {
		os.Exit(0)
	}
	fmt.Println("READY")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func helperCommand(t *testing.T, mode, lockPath string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFarmOwnershipHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), "OSI_FARM_OWNERSHIP_HELPER="+mode, "OSI_FARM_OWNERSHIP_LOCK="+lockPath)
	return cmd
}

func tryLockInChild(t *testing.T, lockPath string) int {
	t.Helper()
	cmd := helperCommand(t, "try", lockPath)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	t.Fatalf("the helper process did not run: %v", err)
	return -1
}

// startHolder starts a child that holds the flock until its stdin closes.
func startHolder(t *testing.T, lockPath string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd := helperCommand(t, "hold", lockPath)
	stdin, err := cmd.StdinPipe()
	t.Cleanup(func() {
		if stdin != nil {
			_ = stdin.Close()
		}
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the helper: %v", err)
	}
	ready := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		ready <- err == nil && strings.TrimSpace(line) == "READY"
	}()
	select {
	case ok := <-ready:
		if !ok {
			_ = cmd.Process.Kill()
			t.Fatal("the helper did not take the lock")
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the helper never reported ready")
	}
	return cmd, stdin
}

func TestFarmOwnershipTwoProcessContention(t *testing.T) {
	ctx := context.Background()
	t.Run("a held lock refuses the second process with no database activity, and a kill releases it", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		inode := func() uint64 {
			var st unix.Stat_t
			if err := unix.Stat(f.lockPath, &st); err != nil {
				t.Fatal(err)
			}
			return st.Ino
		}
		before := inode()
		child, stdin := startHolder(t, f.lockPath)
		entries := dirEntries(t, f.dbPath)
		lease, err := f.acquire(ctx)
		wantOwn(t, err, "lock", "busy")
		if lease != nil || f.opened != 0 || !slices.Equal(dirEntries(t, f.dbPath), entries) {
			t.Fatal("a busy lock produced a lease, an open or database activity")
		}
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = child.Wait()
		_ = stdin.Close()
		lease, err = f.acquire(ctx)
		if err != nil {
			t.Fatalf("AcquireAndHandoff after the holder was killed: %v", err)
		}
		if inode() != before {
			t.Fatal("the lock inode changed: the file was unlinked or recreated")
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a normal exit releases the lock too", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		child, stdin := startHolder(t, f.lockPath)
		if _, err := f.acquire(ctx); err == nil {
			t.Fatal("the lock was taken while the child held it")
		}
		_ = stdin.Close()
		if err := child.Wait(); err != nil {
			t.Fatalf("the helper exited with %v", err)
		}
		lease, err := f.acquire(ctx)
		if err != nil {
			t.Fatalf("AcquireAndHandoff after the holder exited: %v", err)
		}
		_ = lease.Close()
	})
	t.Run("a held lease refuses another process until it is closed", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		lease, err := f.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if code := tryLockInChild(t, f.lockPath); code != 3 {
			t.Fatalf("the second process exit code = %d, want 3 (busy)", code)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		if code := tryLockInChild(t, f.lockPath); code != 0 {
			t.Fatalf("the second process exit code after Close = %d, want 0", code)
		}
	})
}

func TestFarmOwnershipSanitizedErrorsCancelAndCleanup(t *testing.T) {
	ctx := context.Background()
	noLeak := func(t *testing.T, f *ownFixture, err error) {
		t.Helper()
		text := fmt.Sprintf("%v|%+v|%#v", err, err, err)
		for _, canary := range []string{"CANARY", f.root, "SELECT", "schema_migrations"} {
			if strings.Contains(text, canary) {
				t.Fatalf("the error leaks %q", canary)
			}
		}
		if errors.Unwrap(err) != nil {
			t.Fatal("the error has a cause")
		}
	}
	t.Run("cancellation at each phase", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := f.acquire(cancelled)
		wantOwn(t, err, "cancel", "context")
		if f.opened != 0 || !lockFree(t, f.lockPath) {
			t.Fatal("a cancelled handoff opened or kept the lock")
		}

		f = newOwnFixture(t, "", "")
		inRecheck, cancelRecheck := context.WithCancel(ctx)
		f.recheckFn = func(n int) error {
			cancelRecheck()
			return inRecheck.Err()
		}
		_, err = f.acquire(inRecheck)
		wantOwn(t, err, "cancel", "context")
		if f.opened != 0 || !lockFree(t, f.lockPath) {
			t.Fatal("cancellation during the first recheck opened or kept the lock")
		}

		f = newOwnFixture(t, "", "")
		duringOpen, cancelOpen := context.WithCancel(ctx)
		f.beforeGuard = cancelOpen
		_, err = f.acquire(duringOpen)
		wantOwn(t, err, "cancel", "context")
		if f.opened != 1 || f.closed != 1 || !lockFree(t, f.lockPath) {
			t.Fatalf("cancellation during the open: opened %d closed %d", f.opened, f.closed)
		}
	})
	// Once the read has started, a cancellation is confirmed like any other
	// refusal: the members are re-digested under a bounded context that
	// ignores the cancellation, and changed bytes are reported as such. With
	// the caller's cancelled context the digest could not run at all.
	t.Run("cancellation during the read re-digests the members", func(t *testing.T) {
		for _, write := range []string{"", "-main", "-wal"} {
			t.Run("write"+write, func(t *testing.T) {
				m, w := walStageFiles(t, "INSERT INTO app_settings (key, value) VALUES ('wal_only', 'yes')")
				f := newOwnFixture(t, m, w)
				o := pinnedOwner(t, f)
				readCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				err := o.inspectOwned(readCtx, unix.Geteuid(), func(ctx context.Context) error {
					if err := o.inspect(ctx); err != nil {
						return err
					}
					switch write {
					case "-main":
						flipLastByte(t, f.dbPath)
					case "-wal":
						flipLastByte(t, f.dbPath+"-wal")
					}
					cancel()
					return ownInspectError(ctx, ctx.Err())
				})
				if write == "" {
					wantOwn(t, err, "cancel", "context")
					mainSum, walSum := memberBytes(t, f)
					if mainSum != f.req.Stage.MainSHA256 || walSum != f.req.Stage.WALSHA256 {
						t.Fatal("the cancelled read changed the main file or the WAL")
					}
					return
				}
				wantOwn(t, err, "verify", "digest")
			})
		}
	})
	t.Run("cancellation after the read, before the open and at the guard, re-digests the members", func(t *testing.T) {
		for _, at := range []struct {
			name            string
			recheck, opened int
		}{{"before the open", 2, 0}, {"at the guard", 3, 1}} {
			for _, write := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, main written %t", at.name, write), func(t *testing.T) {
					f := newOwnFixture(t, "", "")
					runCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					f.recheckFn = func(n int) error {
						if n != at.recheck {
							return nil
						}
						if write {
							flipLastByte(t, f.dbPath)
						}
						cancel()
						return runCtx.Err()
					}
					lease, err := f.acquire(runCtx)
					if write {
						wantOwn(t, err, "verify", "digest")
					} else {
						wantOwn(t, err, "cancel", "context")
						if ownSHA(t, f.dbPath) != f.req.Stage.MainSHA256 {
							t.Fatal("the cancelled handoff changed the main file")
						}
					}
					if lease != nil || f.opened != at.opened || f.closed != at.opened || !lockFree(t, f.lockPath) {
						t.Fatalf("lease %v opened %d closed %d, want none, %d, %d and the lock free", lease, f.opened, f.closed, at.opened, at.opened)
					}
				})
			}
		}
	})
	t.Run("a failing writable open and a failing writable close", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		f.openErr = errors.New("OPEN-CANARY " + f.root)
		_, err := f.acquire(ctx)
		oe := wantOwn(t, err, "open", "writable")
		if oe.CleanupFailed || f.closed != 1 {
			t.Fatalf("cleanup failed %t closed %d, want a clean single close", oe.CleanupFailed, f.closed)
		}
		noLeak(t, f, err)

		f = newOwnFixture(t, "", "")
		f.openErr, f.closeErr = errors.New("OPEN-CANARY"), errors.New("CLOSE-CANARY")
		_, err = f.acquire(ctx)
		oe = wantOwn(t, err, "open", "writable")
		if !oe.CleanupFailed {
			t.Fatal("a failing close was lost")
		}
		noLeak(t, f, err)
	})
	t.Run("a failing descriptor close does not hide the primary error", func(t *testing.T) {
		previous := closeDescriptor
		closeDescriptor = func(fd int) error {
			_ = unix.Close(fd)
			return unix.EIO
		}
		t.Cleanup(func() { closeDescriptor = previous })
		f := newOwnFixture(t, "", "")
		f.req.Stage.MainSHA256 = strings.Repeat("0", 64)
		_, err := f.acquire(ctx)
		oe := wantOwn(t, err, "members", "digest")
		if !oe.CleanupFailed {
			t.Fatal("the failed descriptor close was not reported")
		}
		noLeak(t, f, err)

		f = newOwnFixture(t, "", "")
		lease, err := f.acquire(ctx)
		if err != nil {
			t.Fatalf("AcquireAndHandoff: %v", err)
		}
		err = lease.Close()
		wantOwn(t, err, "close", "descriptor")
		if lease.Close() != nil {
			t.Fatal("a second Close failed")
		}
		noLeak(t, f, err)
	})
	t.Run("a callback error is a fixed recheck refusal", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		f.recheckFn = func(int) error { return errors.New("RECHECK-CANARY " + f.root) }
		_, err := f.acquire(ctx)
		wantOwn(t, err, "verify", "recheck")
		noLeak(t, f, err)
	})
	t.Run("missing callbacks are refused", func(t *testing.T) {
		f := newOwnFixture(t, "", "")
		if _, err := AcquireAndHandoff(ctx, f.req, nil, func() error { return nil }); err == nil {
			t.Fatal("a nil opener was accepted")
		}
	})
}
