package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"osi-edge/internal/farmboot"
)

// The real runActive entry over disposable copies of the pinned candidate
// seed, under a private data root, with an invalid loopback bind so a run that
// gets past the gate stops at the listener. The pin is the regression input
// only: a correct-seed pass here proves the gate, not full runtime admission.

const (
	farmBootSeedSHA     = "20f4275639b2df37f1be6ac47a4c25a5168485f05003b067e44623d8983d90e8"
	farmBootManifestSHA = "718499a58952286f8cfdb9b75a383b227e39c96f92663b730f26b72eef15c8a7"
	farmBootSeedPath    = "../../../../database/farming.db"
	farmBootManifest    = "../../../../database/migrations/ordered/CHECKSUMS.json"
)

func farmBootRead(path, want string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != want {
		return nil, errors.New("pinned input differs from its recorded digest")
	}
	return raw, nil
}

// farmBootFixture copies the pinned seed to <root>/data/db/farming.db, sets
// the environment so runActive stays inside the root and stops at an invalid
// bind, and optionally changes only the last ledger checksum.
func farmBootFixture(t *testing.T, wrongChecksum bool) (root, dbPath string) {
	t.Helper()
	seed, err := farmBootRead(farmBootSeedPath, farmBootSeedSHA)
	if err != nil {
		t.Fatalf("pinned seed: %v", err)
	}
	root = t.TempDir()
	dbDir := filepath.Join(root, "data", "db")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dbDir, "farming.db")
	if err := os.WriteFile(dbPath, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if wrongChecksum {
		db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		result, err := db.Exec("UPDATE schema_migrations SET checksum = ? WHERE version = (SELECT max(version) FROM schema_migrations)", strings.Repeat("a", 64))
		if err != nil {
			db.Close()
			t.Fatalf("fixture update: %v", err)
		}
		if n, _ := result.RowsAffected(); n != 1 {
			db.Close()
			t.Fatalf("fixture changed %d rows, want 1", n)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// The ownership evidence names these; they exist before the state is taken
	// so a refusal that never touches them leaves the tree identical.
	for _, dir := range []string{filepath.Join(root, "var", "lock"), filepath.Join(root, "var", "run")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "var", "lock", "osi-edge-boot.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	state := farmBootCapture(t, root, dbPath)
	if state.walHeader || len(state.sidecars) != 0 || state.marker {
		t.Fatal("the fixture is not a standalone rollback-journal database")
	}
	t.Setenv("OSI_EDGE_DATA_ROOT", root)
	t.Setenv("OSI_EDGE_DB", dbPath)
	t.Setenv("OSI_EDGE_HTTP_ADDR", "127.0.0.1:-1")
	t.Setenv("OSI_EDGE_MQTT_URL", "")
	t.Setenv("OSI_CLOUD_BROKER_URL", "")
	t.Setenv("OSI_EDGE_TEST_HOOKS", "")
	return root, dbPath
}

type farmBootState struct {
	bytes     []byte
	entries   []string
	walHeader bool
	sidecars  []string
	marker    bool
}

func farmBootCapture(t *testing.T, root, dbPath string) farmBootState {
	t.Helper()
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	s := farmBootState{bytes: raw, walHeader: len(raw) > 19 && (raw[18] != 1 || raw[19] != 1)}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		s.entries = append(s.entries, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(s.entries)
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(dbPath + suffix); err == nil {
			s.sidecars = append(s.sidecars, suffix)
		}
	}
	_, err = os.Lstat(filepath.Join(root, "data", "db", "osi_session_refresh_v1"))
	s.marker = err == nil
	return s
}

// farmBootRun calls the real runActive with a bounded context.
func farmBootRun(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return runActive(ctx, func() error { return nil })
}

func reachedInvalidBind(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid port")
}

// farmBootAncestors lists the owners of the directories above path, so a temp
// root under a differently owned parent still passes the test policy.
func farmBootAncestors(path string) []uint32 {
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

// farmBootOwnership builds the in-process evidence for a fixture at
// <root>/data/db/farming.db: the reference from the pinned seed, digests of the
// staged file as it stands when the provider is called, and lock and hold paths
// under the same root. The reference is built lazily, so a run that never
// reaches the gate never builds one.
func farmBootOwnership(ctx context.Context, path string) (farmboot.OwnershipRequest, error) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	manifest, err := farmBootRead(farmBootManifest, farmBootManifestSHA)
	if err != nil {
		return farmboot.OwnershipRequest{}, err
	}
	ref, err := farmboot.ReferenceFromSeed(ctx, farmBootSeedPath, farmBootSeedSHA, manifest, farmBootManifestSHA)
	if err != nil {
		return farmboot.OwnershipRequest{}, err
	}
	staged, err := os.ReadFile(path)
	if err != nil {
		return farmboot.OwnershipRequest{}, err
	}
	sum := sha256.Sum256(staged)
	return farmboot.OwnershipRequest{
		Reference: ref,
		Stage: farmboot.StageEvidence{
			SelectedGeneration: "gen-1", HeldGeneration: "gen-1", HoldActive: true, DisposableStage: true,
			MainSHA256: hex.EncodeToString(sum[:]),
		},
		DBPath:                 path,
		LockPath:               filepath.Join(root, "var", "lock", "osi-edge-boot.lock"),
		AccountLinkJournalPath: filepath.Join(filepath.Dir(path), "osi-account-link-config.json"),
		IdentitySentinelPath:   filepath.Join(root, "var", "run", "osi-identity-restart.json"),
		Recheck:                func(context.Context) error { return nil },
		Policy:                 farmboot.FSPolicy{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), AllowNonRoot: true, AncestorUIDs: farmBootAncestors(root)},
	}, nil
}

// farmBootInject installs that provider as the production provider for one test.
func farmBootInject(t *testing.T) {
	t.Helper()
	previous := productionFarmBoot
	productionFarmBoot = farmBootInputProvider(farmBootOwnership)
	t.Cleanup(func() { productionFarmBoot = previous })
}

func TestRunActiveRefusesWrongFarmLedgerBeforeWAL(t *testing.T) {
	t.Run("a wrong last checksum is refused before any runtime effect", func(t *testing.T) {
		farmBootInject(t)
		root, dbPath := farmBootFixture(t, true)
		before := farmBootCapture(t, root, dbPath)
		err := farmBootRun(t)
		after := farmBootCapture(t, root, dbPath)
		var oe *farmboot.OwnershipError
		if !errors.As(err, &oe) || oe.Phase != "inspect" || oe.Detail != "ledger/checksum" {
			t.Fatalf("runActive did not refuse the wrong ledger: reached invalid bind %t, WAL header %t, sidecars %v, session marker %t",
				reachedInvalidBind(err), after.walHeader, after.sidecars, after.marker)
		}
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) || after.walHeader || len(after.sidecars) != 0 || after.marker {
			t.Fatalf("the refusal changed the farm: WAL header %t, sidecars %v, session marker %t", after.walHeader, after.sidecars, after.marker)
		}
	})
	t.Run("the unchanged seed clears the gate and stops at the invalid bind", func(t *testing.T) {
		farmBootInject(t)
		root, dbPath := farmBootFixture(t, false)
		err := farmBootRun(t)
		if !reachedInvalidBind(err) {
			t.Fatalf("runActive did not reach the deliberate bind failure: %v", err)
		}
		after := farmBootCapture(t, root, dbPath)
		if !after.walHeader {
			t.Fatal("the run never opened the database for writing, so the gate was not what stopped the other case")
		}
	})
}

func TestFarmBootProductionProvider(t *testing.T) {
	if productionFarmBoot != nil {
		t.Fatal("a production reference provider exists; it must stay nil until an approved release reference does")
	}
	ctx := context.Background()
	if _, _, err := openOwnedFarmDB(ctx, filepath.Join(t.TempDir(), "absent.db"), nil); !errors.Is(err, errFarmBootUnavailable) {
		t.Fatalf("a nil provider returned %v, want the unavailable error", err)
	}
	failing := func(context.Context, string) (farmboot.OwnershipRequest, error) {
		return farmboot.OwnershipRequest{}, errors.New("PROVIDER-CANARY")
	}
	_, _, err := openOwnedFarmDB(ctx, filepath.Join(t.TempDir(), "absent.db"), farmBootInputProvider(failing))
	if !errors.Is(err, errFarmBootUnavailable) || strings.Contains(err.Error(), "CANARY") {
		t.Fatalf("a failing provider returned %v, want the fixed unavailable error", err)
	}
	empty := func(context.Context, string) (farmboot.OwnershipRequest, error) {
		return farmboot.OwnershipRequest{DBPath: "/elsewhere/farming.db"}, nil
	}
	if _, _, err := openOwnedFarmDB(ctx, filepath.Join(t.TempDir(), "absent.db"), farmBootInputProvider(empty)); !errors.Is(err, errFarmBootPath) {
		t.Fatalf("evidence for another database returned %v, want the path error", err)
	}

	t.Run("runActive with no production reference refuses before WAL", func(t *testing.T) {
		root, dbPath := farmBootFixture(t, false)
		before := farmBootCapture(t, root, dbPath)
		err := farmBootRun(t)
		after := farmBootCapture(t, root, dbPath)
		if !errors.Is(err, errFarmBootUnavailable) {
			t.Fatalf("runActive did not fail closed: reached invalid bind %t, WAL header %t, sidecars %v, session marker %t",
				reachedInvalidBind(err), after.walHeader, after.sidecars, after.marker)
		}
		if !bytes.Equal(after.bytes, before.bytes) || !slices.Equal(after.entries, before.entries) {
			t.Fatal("the refusal changed the farm")
		}
	})
	t.Run("an injected provider opens and checks a real database", func(t *testing.T) {
		farmBootInject(t)
		_, good := farmBootFixture(t, false)
		db, lease, err := openOwnedFarmDB(ctx, good, productionFarmBoot)
		if err != nil || db == nil || lease == nil {
			t.Fatalf("the pinned seed was refused: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := lease.Close(); err != nil {
			t.Fatal(err)
		}
		_, bad := farmBootFixture(t, true)
		var oe *farmboot.OwnershipError
		if _, _, err := openOwnedFarmDB(ctx, bad, productionFarmBoot); !errors.As(err, &oe) || oe.Phase != "inspect" {
			t.Fatalf("a wrong ledger returned %v, want an inspect refusal", err)
		}
	})
}
