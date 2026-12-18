package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"osi-edge/internal/farmboot"
)

// Fixtures for the production farm-boot provider: a fresh card, a 0.9 card
// copy (checkpointed, and with a committed WAL), a restart over the same
// database, refusals that change no farm file, and a Go-only start through
// run() with no backend selection. Every database is synthetic: a disposable
// copy of the committed 0.9 seed, with one synthetic row or one deliberate
// mismatch at most.

const farmProdUser = "INSERT INTO users (id,username,password_hash,created_at,user_uuid,server_offline_verifier_version) " +
	"VALUES (7,'synthetic-import','synthetic-hash','2026-01-01','0123456789abcdef0123456789abcdef',0)"

// farmProdRoot prepares an image root for the production provider: the 0.9
// seed and manifest at their image paths, the lock and run directories, the
// test ownership policy and the environment runActive reads. It creates no
// database.
func farmProdRoot(t *testing.T) (root, dbPath string) {
	t.Helper()
	root = t.TempDir()
	farmBootStageRelease(t, root)
	for _, dir := range []string{"tmp/lock", "tmp/run"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath = filepath.Join(root, "data", "db", "farming.db")
	previousPolicy, previousProvider := farmBootPolicy, productionFarmBoot
	farmBootPolicy = farmboot.FSPolicy{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), AllowNonRoot: true, AncestorUIDs: farmBootAncestors(root)}
	productionFarmBoot = productionFarmBootInput
	t.Cleanup(func() { farmBootPolicy, productionFarmBoot = previousPolicy, previousProvider })
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("OSI_EDGE_DB", dbPath)
	t.Setenv("OSI_EDGE_HTTP_ADDR", "127.0.0.1:-1")
	t.Setenv("OSI_EDGE_MQTT_URL", "")
	t.Setenv("OSI_CLOUD_BROKER_URL", "")
	t.Setenv("OSI_EDGE_TEST_HOOKS", "")
	t.Setenv("DEVICE_EUI", "0016C001F1000001")
	return root, dbPath
}

func farmProdSeed(t *testing.T) []byte {
	t.Helper()
	seed, err := farmBootRead(farmBootSeedPath, farmBootSeedSHA)
	if err != nil {
		t.Fatalf("the committed 0.9 seed: %v", err)
	}
	return seed
}

// TestFarmReleasePin ties the provider's pin to the repository: the commit is
// the one in edge/reference.pin, and the committed seed every image ships and
// the manifest the package stages have the pinned digests.
func TestFarmReleasePin(t *testing.T) {
	if pin := strings.TrimSpace(readRepoFile(t, "../../../reference.pin")); pin != farmReleaseCommit {
		t.Fatalf("edge/reference.pin names %s, the provider pins %s", pin, farmReleaseCommit)
	}
	for _, file := range []struct{ path, sum string }{
		{"../../../../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db", farmReleaseSeedSHA},
		{"../../../../conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/db/farming.db", farmReleaseSeedSHA},
		{farmBootSeedPath, farmReleaseSeedSHA},
		{farmBootManifest, farmReleaseManifestSHA},
	} {
		if _, err := farmBootRead(file.path, file.sum); err != nil {
			t.Errorf("%s: %v", file.path, err)
		}
	}
}

// farmProdMismatch writes a disposable copy of the 0.9 seed at dbPath with one
// deliberate difference. With wal set the copy is left in WAL mode,
// checkpointed, with no -wal or -shm, as a cleanly stopped gateway leaves it.
func farmProdMismatch(t *testing.T, dbPath, statement string, wal bool) {
	t.Helper()
	writeFixture(t, dbPath, farmProdSeed(t))
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}
	farmBootMismatch(t, dbPath, statement)
	if !wal {
		return
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if !farmBootAbsent(dbPath + suffix) {
			t.Fatalf("the WAL-mode fixture kept its %s", suffix)
		}
	}
}

// farmProdCapture records every entry of the database directory with its bytes.
func farmProdCapture(t *testing.T, dbPath string) map[string][]byte {
	t.Helper()
	dir := filepath.Dir(dbPath)
	out := map[string][]byte{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = data
	}
	return out
}

// farmProdTree lists every path under root.
func farmProdTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// farmProdCreateTemps lists the entries beside the database that carry the
// create's temporary prefix.
func farmProdCreateTemps(t *testing.T, dbPath string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dbPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(dbPath)+".osi-create") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func farmProdUnchanged(t *testing.T, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("the refusal changed the database directory: %d entries before, %d after", len(before), len(after))
	}
	for name, data := range before {
		if got, ok := after[name]; !ok || !bytes.Equal(got, data) {
			t.Fatalf("the refusal changed %s", name)
		}
	}
}

func farmProdOpen(t *testing.T, dbPath string) (*farmDB, *farmboot.Lease) {
	t.Helper()
	db, lease, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot)
	if err != nil || db == nil || lease == nil {
		t.Fatalf("the production provider refused: %v", err)
	}
	return db, lease
}

func farmProdClose(t *testing.T, db *farmDB, lease *farmboot.Lease) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func farmProdQuery(t *testing.T, db *farmDB, query string) string {
	t.Helper()
	var out sql.NullString
	if err := db.QueryRowContext(context.Background(), query).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return out.String
}

// farmProdCardCopy writes a 0.9 card copy at dbPath: the pinned seed with one
// synthetic user, in WAL mode, copied while the source connection is open.
// With wal set the committed -wal is copied too, as from a running gateway;
// without it the source is checkpointed first. It returns the source path.
func farmProdCardCopy(t *testing.T, dbPath string, wal bool) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "farming.db")
	if err := os.WriteFile(source, farmProdSeed(t), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+source+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", farmProdUser} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("fixture %q: %v", statement, err)
		}
	}
	if !wal {
		if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		db.Close()
		t.Fatal(err)
	}
	copyFile := func(from, to string) {
		data, err := os.ReadFile(from)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, 0o600); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	copyFile(source, dbPath)
	if wal {
		copyFile(source+"-wal", dbPath+"-wal")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return source
}

func TestFarmBootProductionFreshCard(t *testing.T) {
	_, dbPath := farmProdRoot(t)
	db, lease := farmProdOpen(t, dbPath)
	if got := farmProdQuery(t, db, "SELECT count(*) FROM schema_migrations WHERE status = 'applied'"); got != "86" {
		farmProdClose(t, db, lease)
		t.Fatalf("the created database has %s applied migrations, want the 86 of the 0.9 release", got)
	}
	if _, err := db.ExecContext(context.Background(), farmProdUser); err != nil {
		farmProdClose(t, db, lease)
		t.Fatal(err)
	}
	farmProdClose(t, db, lease)
	if left := farmProdCreateTemps(t, dbPath); len(left) != 0 {
		t.Fatalf("the create left its temporary file: %v", left)
	}

	t.Run("a restart reopens the same database and never recreates it", func(t *testing.T) {
		db, lease := farmProdOpen(t, dbPath)
		defer farmProdClose(t, db, lease)
		if got := farmProdQuery(t, db, "SELECT username FROM users WHERE id = 7"); got != "synthetic-import" {
			t.Fatalf("the restart lost the row written before it: %q", got)
		}
	})
}

// TestFarmBootProductionCreateKeepsOtherFiles leaves files the create does not
// own beside a fresh card: a leftover under the former fixed temporary name
// that is a hard link to a file elsewhere, another temporary-looking file and a
// symlink. The create writes its own new file and touches none of them.
func TestFarmBootProductionCreateKeepsOtherFiles(t *testing.T) {
	root, dbPath := farmProdRoot(t)
	keep := filepath.Join(root, "keep")
	writeFixture(t, keep, []byte("synthetic linked file"))
	writeFixture(t, dbPath+".osi-create-unrelated", []byte("synthetic unrelated temp"))
	if err := os.Link(keep, dbPath+".osi-create"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keep, dbPath+".osi-create-link"); err != nil {
		t.Fatal(err)
	}
	before := farmProdCapture(t, dbPath)
	db, lease := farmProdOpen(t, dbPath)
	got := farmProdQuery(t, db, "SELECT count(*) FROM schema_migrations WHERE status = 'applied'")
	farmProdClose(t, db, lease)
	if got != "86" {
		t.Fatalf("the created database has %s applied migrations, want 86", got)
	}
	after := farmProdCapture(t, dbPath)
	for name, data := range before {
		if !bytes.Equal(after[name], data) {
			t.Fatalf("the create changed %s", name)
		}
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "synthetic linked file" {
		t.Fatalf("the create changed the linked file: %q, %v", data, err)
	}
	if target, err := os.Readlink(dbPath + ".osi-create-link"); err != nil || target != keep {
		t.Fatalf("the create changed the symlink: %q, %v", target, err)
	}
	want := []string{"farming.db.osi-create", "farming.db.osi-create-link", "farming.db.osi-create-unrelated"}
	if left := farmProdCreateTemps(t, dbPath); !slices.Equal(left, want) {
		t.Fatalf("temporary entries after the create: %v, want only %v", left, want)
	}
}

func TestFarmBootProductionCardImport(t *testing.T) {
	for _, tc := range []struct {
		name string
		wal  bool
	}{{"a checkpointed 0.9 copy", false}, {"a 0.9 copy with a committed WAL", true}} {
		t.Run(tc.name, func(t *testing.T) {
			_, dbPath := farmProdRoot(t)
			source := farmProdCardCopy(t, dbPath, tc.wal)
			sourceBefore := farmProdCapture(t, source)
			db, lease := farmProdOpen(t, dbPath)
			if got := farmProdQuery(t, db, "SELECT username FROM users WHERE id = 7"); got != "synthetic-import" {
				farmProdClose(t, db, lease)
				t.Fatalf("the import lost the copied row: %q", got)
			}
			if got := farmProdQuery(t, db, "SELECT count(*) FROM schema_migrations"); got != "86" {
				farmProdClose(t, db, lease)
				t.Fatalf("the imported ledger has %s rows, want 86", got)
			}
			farmProdClose(t, db, lease)
			farmProdUnchanged(t, sourceBefore, farmProdCapture(t, source))

			db, lease = farmProdOpen(t, dbPath)
			defer farmProdClose(t, db, lease)
			if got := farmProdQuery(t, db, "SELECT username FROM users WHERE id = 7"); got != "synthetic-import" {
				t.Fatalf("the restart after the import lost the row: %q", got)
			}
		})
	}
}

func TestFarmBootProductionRefusals(t *testing.T) {
	ownershipRefusal := func(t *testing.T, dbPath, detail string) {
		t.Helper()
		before := farmProdCapture(t, dbPath)
		_, _, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "inspect" || oe.Detail != detail {
			t.Fatalf("openOwnedFarmDB = %v, want inspect/%s", err, detail)
		}
		if strings.Contains(err.Error(), dbPath) {
			t.Fatal("the refusal names the path")
		}
		farmProdUnchanged(t, before, farmProdCapture(t, dbPath))
	}

	for _, tc := range []struct {
		name, statement, detail string
	}{
		{"an older ledger", "DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)", "ledger/length"},
		{"a changed migration checksum", "UPDATE schema_migrations SET checksum = '" + strings.Repeat("b", 64) + "' WHERE version = 1", "ledger/checksum"},
		{"an extra table", "CREATE TABLE synthetic_extra (id INTEGER)", "catalog/objects"},
	} {
		for _, wal := range []bool{false, true} {
			mode := "rollback-journal"
			if wal {
				mode = "checkpointed WAL"
			}
			t.Run(tc.name+" ("+mode+") is refused and no file changes", func(t *testing.T) {
				_, dbPath := farmProdRoot(t)
				farmProdMismatch(t, dbPath, tc.statement, wal)
				ownershipRefusal(t, dbPath, tc.detail)
				for _, suffix := range []string{"-wal", "-shm", "-journal"} {
					if !farmBootAbsent(dbPath + suffix) {
						t.Fatalf("the refusal created %s", suffix)
					}
				}
			})
		}
	}

	t.Run("a 0.9 database that fails the integrity check is refused", func(t *testing.T) {
		_, dbPath := farmProdRoot(t)
		// One more page in the header count and in the file: no b-tree uses
		// it, which integrity_check reports and the catalog reads never see.
		data := farmProdSeed(t)
		pageSize := int(binary.BigEndian.Uint16(data[16:18]))
		if pageSize == 1 {
			pageSize = 65536
		}
		binary.BigEndian.PutUint32(data[28:32], binary.BigEndian.Uint32(data[28:32])+1)
		data = append(data, make([]byte, pageSize)...)
		writeFixture(t, dbPath, data)
		ownershipRefusal(t, dbPath, "integrity/failed")
	})

	// Nothing at the database path, but something that is not a fresh card:
	// the provider refuses before it writes anything.
	providerRefusal := func(t *testing.T, root, dbPath string) {
		t.Helper()
		before, beforeTree := farmProdCapture(t, dbPath), farmProdTree(t, root)
		if _, _, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot); !errors.Is(err, errFarmBootUnavailable) {
			t.Fatalf("openOwnedFarmDB = %v, want the fixed unavailable error", err)
		}
		farmProdUnchanged(t, before, farmProdCapture(t, dbPath))
		if afterTree := farmProdTree(t, root); !slices.Equal(afterTree, beforeTree) {
			t.Fatalf("the refusal changed the image root: %v, then %v", beforeTree, afterTree)
		}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run("a "+suffix+" without a database is refused and nothing is created", func(t *testing.T) {
			root, dbPath := farmProdRoot(t)
			writeFixture(t, dbPath+suffix, []byte("synthetic orphan"))
			providerRefusal(t, root, dbPath)
		})
	}
	for _, suffix := range farmBootHoldSuffixes {
		t.Run("a "+suffix+" hold on a fresh card is refused and nothing is created", func(t *testing.T) {
			root, dbPath := farmProdRoot(t)
			writeFixture(t, dbPath+suffix, []byte("synthetic hold"))
			providerRefusal(t, root, dbPath)
		})
	}
	t.Run("an identity restart sentinel on a fresh card is refused and nothing is created", func(t *testing.T) {
		root, dbPath := farmProdRoot(t)
		writeFixture(t, filepath.Join(root, farmBootSentinelPath), []byte("{}"))
		providerRefusal(t, root, dbPath)
	})
	t.Run("an account-link journal on a fresh card is refused and nothing is created", func(t *testing.T) {
		root, dbPath := farmProdRoot(t)
		writeFixture(t, filepath.Join(filepath.Dir(dbPath), "osi-account-link-config.json"), []byte("{}"))
		providerRefusal(t, root, dbPath)
	})
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, root, dbPath string)
	}{
		{"a symlinked database directory", func(t *testing.T, root, dbPath string) {
			elsewhere := filepath.Join(root, "elsewhere")
			for _, dir := range []string{elsewhere, filepath.Dir(filepath.Dir(dbPath))} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(elsewhere, filepath.Dir(dbPath)); err != nil {
				t.Fatal(err)
			}
		}},
		{"a symlinked ancestor of the database directory", func(t *testing.T, root, dbPath string) {
			elsewhere := filepath.Join(root, "elsewhere")
			if err := os.MkdirAll(filepath.Join(elsewhere, filepath.Base(filepath.Dir(dbPath))), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, filepath.Dir(filepath.Dir(dbPath))); err != nil {
				t.Fatal(err)
			}
		}},
		{"a group-writable database directory", func(t *testing.T, root, dbPath string) {
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Dir(dbPath), 0o770); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name+" refuses a fresh card before anything is written", func(t *testing.T) {
			root, dbPath := farmProdRoot(t)
			tc.prepare(t, root, dbPath)
			providerRefusal(t, root, dbPath)
			if left := farmProdCreateTemps(t, dbPath); len(left) != 0 {
				t.Fatalf("the refusal left %v", left)
			}
		})
	}
	t.Run("a held boot lock refuses a fresh card before the database is written", func(t *testing.T) {
		root, dbPath := farmProdRoot(t)
		held, err := os.OpenFile(filepath.Join(root, farmBootLockPath), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if _, _, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot); !errors.Is(err, errFarmBootUnavailable) {
			t.Fatalf("openOwnedFarmDB = %v, want the fixed unavailable error", err)
		}
		if !farmBootAbsent(dbPath) {
			t.Fatal("the refusal created the database")
		}
		// The fixture root has no data directory: a busy lock makes none of
		// the missing database directory components.
		if !farmBootAbsent(filepath.Join(root, "data")) {
			t.Fatal("the refusal created a missing database directory")
		}
		if left := farmProdCreateTemps(t, dbPath); len(left) != 0 {
			t.Fatalf("the refusal left %v", left)
		}
	})
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string)
	}{
		{"a missing image seed", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, farmReleaseSeedPath)); err != nil {
				t.Fatal(err)
			}
		}},
		{"a changed image seed", func(t *testing.T, root string) {
			farmBootMismatch(t, filepath.Join(root, farmReleaseSeedPath), "CREATE TABLE synthetic_extra (id INTEGER)")
		}},
		{"a missing staged manifest", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, farmReleaseManifestPath)); err != nil {
				t.Fatal(err)
			}
		}},
		{"a changed staged manifest", func(t *testing.T, root string) {
			writeFixture(t, filepath.Join(root, farmReleaseManifestPath), []byte("{}\n"))
		}},
	} {
		t.Run(tc.name+" refuses a fresh card and a 0.9 copy alike", func(t *testing.T) {
			root, dbPath := farmProdRoot(t)
			tc.change(t, root)
			providerRefusal(t, root, dbPath)
			farmProdCardCopy(t, dbPath, false)
			providerRefusal(t, root, dbPath)
		})
	}

	t.Run("an active recovery hold refuses a 0.9 database", func(t *testing.T) {
		_, dbPath := farmProdRoot(t)
		farmProdCardCopy(t, dbPath, false)
		writeFixture(t, dbPath+".osi-recovery", []byte("synthetic hold"))
		before := farmProdCapture(t, dbPath)
		_, _, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "hold" || oe.Detail != "present" {
			t.Fatalf("openOwnedFarmDB = %v, want hold/present", err)
		}
		farmProdUnchanged(t, before, farmProdCapture(t, dbPath))
	})

	t.Run("a second owner is refused while the first holds the lock", func(t *testing.T) {
		_, dbPath := farmProdRoot(t)
		db, lease := farmProdOpen(t, dbPath)
		defer farmProdClose(t, db, lease)
		_, _, err := openOwnedFarmDB(context.Background(), dbPath, productionFarmBoot)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "lock" || oe.Detail != "busy" {
			t.Fatalf("a second open = %v, want lock/busy", err)
		}
	})
}

// TestFarmBootGuardIsTheFinalRefusal drives the production wiring (the
// production provider, AcquireAndHandoff and the real modernc opener in
// openDBGuarded) with only Recheck replaced, so that it refuses inside the
// post-connect guard: the third recheck, after the inspection and the
// pre-open check. The writable connection exists by then, but the guard runs
// before any SQL that can write, so the refusal leaves the main file and any
// committed WAL byte-for-byte as staged, creates no -journal, and a rollback
// stage grows no -wal or -shm. A cancellation at the guard is held to the same.
func TestFarmBootGuardIsTheFinalRefusal(t *testing.T) {
	for _, stage := range []struct {
		name string
		wal  bool
	}{{"rollback-journal", false}, {"committed WAL", true}} {
		for _, refusal := range []struct {
			name          string
			cancel        bool
			phase, detail string
		}{{"a failing recheck", false, "verify", "recheck"}, {"a cancellation", true, "cancel", "context"}} {
			t.Run(refusal.name+" in the guard leaves the "+stage.name+" stage exact", func(t *testing.T) {
				root, dbPath := farmProdRoot(t)
				if stage.wal {
					farmProdCardCopy(t, dbPath, true)
				} else {
					writeFixture(t, dbPath, farmProdSeed(t))
				}
				mainBefore := readFixture(t, dbPath)
				var walBefore []byte
				if stage.wal {
					walBefore = readFixture(t, dbPath+"-wal")
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rechecks := 0
				provide := func(ctx context.Context, path string) (farmBootInput, error) {
					in, err := productionFarmBootInput(ctx, path)
					in.Recheck = func(ctx context.Context) error {
						rechecks++
						if rechecks != 3 {
							return nil
						}
						if refusal.cancel {
							cancel()
							return ctx.Err()
						}
						return errors.New("GUARD-CANARY")
					}
					return in, err
				}
				db, lease, err := openOwnedFarmDB(ctx, dbPath, provide)
				var oe *farmboot.OwnershipError
				if !errors.As(err, &oe) || oe.Phase != refusal.phase || oe.Detail != refusal.detail || db != nil || lease != nil {
					t.Fatalf("openOwnedFarmDB = %v, want %s/%s and nothing open", err, refusal.phase, refusal.detail)
				}
				if rechecks != 3 {
					t.Fatalf("rechecks = %d, want 3: the refusal was not in the guard", rechecks)
				}
				if !bytes.Equal(readFixture(t, dbPath), mainBefore) {
					t.Fatal("the guard refusal changed the main file")
				}
				if stage.wal {
					if !bytes.Equal(readFixture(t, dbPath+"-wal"), walBefore) {
						t.Fatal("the guard refusal changed or checkpointed the committed WAL")
					}
				} else {
					for _, suffix := range []string{"-wal", "-shm"} {
						if !farmBootAbsent(dbPath + suffix) {
							t.Fatalf("the guard refusal created %s on a rollback-journal stage", suffix)
						}
					}
				}
				if !farmBootAbsent(dbPath + "-journal") {
					t.Fatal("the guard refusal left a -journal")
				}
				held, err := os.OpenFile(filepath.Join(root, farmBootLockPath), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer held.Close()
				if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
					t.Fatalf("the refused handoff kept the boot lock: %v", err)
				}
			})
		}
	}
}

// TestFarmBootFileSHA256RefusesNonRegular keeps a FIFO, a device and a
// directory at a digested path from stalling the start: each is refused
// promptly, and the stage evidence turns that into its fixed reason.
func TestFarmBootFileSHA256RefusesNonRegular(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{fifo, dir}
	if _, err := os.Stat("/dev/zero"); err == nil {
		paths = append(paths, "/dev/zero")
	}
	for _, path := range paths {
		done := make(chan error, 1)
		go func() {
			_, err := fileSHA256(path)
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("fileSHA256(%s) digested a non-regular file", path)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("fileSHA256(%s) did not return", path)
		}
	}

	main := filepath.Join(dir, "farming.db")
	writeFixture(t, main, []byte("synthetic"))
	if sum, err := fileSHA256(main); err != nil || sum != sha256Hex([]byte("synthetic")) {
		t.Fatalf("fileSHA256 of a regular file = %q, %v", sum, err)
	}
	if err := unix.Mkfifo(main+"-wal", 0o600); err != nil {
		t.Fatal(err)
	}
	if _, reason := farmStageEvidence(main); reason != "wal_unreadable" {
		t.Fatalf("a FIFO -wal gave %q, want wal_unreadable", reason)
	}
	if _, reason := farmStageEvidence(fifo); reason != "database_unreadable" {
		t.Fatalf("a FIFO database gave %q, want database_unreadable", reason)
	}
}

// TestFarmBootProductionGoOnlyStartup runs the real run() on a fresh root with
// no /etc/osi-backend, no process directory seam and no Node boot runner: it
// creates the database and reaches the HTTP listener. A second run() over what
// the first left is the restart: it keeps the database and starts again.
func TestFarmBootProductionGoOnlyStartup(t *testing.T) {
	root, dbPath := farmProdRoot(t)
	t.Setenv("OSI_EDGE_HTTP_ADDR", "invalid-test-address")
	for _, gone := range []string{"etc/osi-backend", "usr/libexec/osi-boot"} {
		if _, err := os.Lstat(filepath.Join(root, gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the fixture root has %s", gone)
		}
	}
	var listenErr *net.OpError
	if err := run(); !errors.As(err, &listenErr) || listenErr.Op != "listen" {
		t.Fatalf("run() did not reach the HTTP listener: %v", err)
	}
	if got := farmDMLRead(t, dbPath, "SELECT count(*) FROM schema_migrations"); got != "86" {
		t.Fatalf("the Go-only start left %s ledger rows, want 86", got)
	}
	farmBootMismatch(t, dbPath, farmProdUser)
	if err := run(); !errors.As(err, &listenErr) || listenErr.Op != "listen" {
		t.Fatalf("the restart did not reach the HTTP listener: %v", err)
	}
	if got := farmDMLRead(t, dbPath, "SELECT username FROM users WHERE id = 7"); got != "synthetic-import" {
		t.Fatalf("the restart lost the row written before it: %q", got)
	}
}

// TestGoOnlyPackaging keeps the selector, the Node boot runner and the
// fallback out of the init script and the package.
func TestGoOnlyPackaging(t *testing.T) {
	initScript := readRepoFile(t, "../../../package/files/etc/init.d/osi-edge")
	recipe := readRepoFile(t, "../../../../openwrt/package/utils/osi-edge/Makefile")
	for _, gone := range []string{"osi-backend", "run-sync-init", "osi-boot", "fallback-monitor", "fallback.log", "pgrep", "red.js", "admit-start", "watch-edge"} {
		if strings.Contains(initScript, gone) {
			t.Errorf("the init script still mentions %q", gone)
		}
	}
	if strings.Contains(recipe, "osi-backend") {
		t.Error("the package recipe still installs the backend selector")
	}
	if !strings.Contains(recipe, "database/migrations/ordered/CHECKSUMS.json") || !strings.Contains(recipe, "$(1)"+farmReleaseManifestPath) {
		t.Errorf("the package recipe does not stage the 0.9 manifest at %s", farmReleaseManifestPath)
	}
	if !strings.Contains(initScript, "procd_set_param respawn 60 5 2") {
		t.Error("the init script no longer bounds the runtime's retries")
	}
	if _, err := os.Lstat("../../../package/files/usr/sbin/osi-backend"); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the backend selector is still a package file")
	}
	for _, hold := range []string{".osi-recovery", ".legacy-device-fk-repair.lock", ".legacy-device-fk-writer-hold"} {
		if !strings.Contains(initScript, hold) {
			t.Errorf("the init script no longer checks the %s hold", hold)
		}
	}
}
