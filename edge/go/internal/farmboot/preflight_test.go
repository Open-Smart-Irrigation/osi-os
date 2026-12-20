package farmboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"osi-edge/internal/store"
)

// The pinned candidate seed and its checksum manifest are the only reference
// source. Every fixture is a copy in a temp directory; the repository files
// are only read.
const (
	pinnedSeedSHA     = "f39018a1cc57b6b63ef59c49c8cf9da2014a6dadadbc2249272784a5b57d1cc0"
	pinnedManifestSHA = "5c06e6fa111f9aa6c245a588440e3e439bed1af51edf42632b05df78c8d13c6c"
	seedPath          = "../../../../database/farming.db"
	manifestPath      = "../../../../database/migrations/ordered/CHECKSUMS.json"
)

func readPinned(t *testing.T, path, want string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pinned input: %v", err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != want {
		t.Fatalf("pinned input %s differs from its recorded digest", filepath.Base(path))
	}
	return raw
}

func pinnedReference(t *testing.T) *Reference {
	t.Helper()
	manifest := readPinned(t, manifestPath, pinnedManifestSHA)
	ref, err := ReferenceFromSeed(context.Background(), seedPath, pinnedSeedSHA, manifest, pinnedManifestSHA)
	if err != nil {
		t.Fatalf("ReferenceFromSeed: %v", err)
	}
	if ref == nil {
		t.Fatal("ReferenceFromSeed returned no reference")
	}
	return ref
}

func seedCopy(t *testing.T) string {
	t.Helper()
	raw := readPinned(t, seedPath, pinnedSeedSHA)
	path := filepath.Join(t.TempDir(), "farming.db")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// mutate runs statements on a writable connection in the default rollback
// journal mode and checks it left no sidecar behind.
func mutate(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			db.Close()
			t.Fatalf("fixture statement failed: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			t.Fatalf("the fixture left a %s sidecar", suffix)
		}
	}
}

// rewriteSQL swaps text inside one object's stored SQL, proving the text was
// there first.
func rewriteSQL(t *testing.T, path, kind, name, old, replacement string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var text string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type=? AND name=?", kind, name).Scan(&text); err != nil {
		t.Fatalf("object lookup: %v", err)
	}
	if !strings.Contains(text, old) {
		t.Fatalf("the fixture object does not contain the text to replace")
	}
	for _, s := range []string{"PRAGMA writable_schema=ON"} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("UPDATE sqlite_master SET sql=? WHERE type=? AND name=?", strings.Replace(text, old, replacement, 1), kind, name); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA writable_schema=OFF"); err != nil {
		t.Fatal(err)
	}
}

func dirEntries(t *testing.T, path string) []string {
	t.Helper()
	list, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// requireRefusal runs the preflight and checks the category, the detail and
// that neither the file nor its directory changed.
func requireRefusal(t *testing.T, path string, ref *Reference, category Category, detail string) {
	t.Helper()
	requireCheckRefusal(t, Preflight, path, ref, category, detail)
}

// requireCheckRefusal is requireRefusal for either gate: Preflight or
// PreflightImportedCopy.
func requireCheckRefusal(t *testing.T, check func(context.Context, string, *Reference) error, path string, ref *Reference, category Category, detail string) {
	t.Helper()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries := dirEntries(t, path)
	err = check(context.Background(), path, ref)
	var pe *PreflightError
	if !errors.As(err, &pe) || pe.Category != category || (detail != "" && pe.Detail != detail) {
		t.Fatalf("error = %v, want %s/%s", err, category, detail)
	}
	after, rerr := os.ReadFile(path)
	if rerr != nil || !bytes.Equal(after, before) || !slices.Equal(dirEntries(t, path), entries) {
		t.Fatal("a refused preflight changed the file or its directory")
	}
}

// unreferencedPage adds one page to the file and to the header's page count.
// No b-tree and no freelist uses it: PRAGMA integrity_check (and quick_check)
// report it, and the ledger, catalog and fingerprint reads never see it.
func unreferencedPage(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pageSize := int(binary.BigEndian.Uint16(data[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	binary.BigEndian.PutUint32(data[28:32], binary.BigEndian.Uint32(data[28:32])+1)
	data = append(data, make([]byte, pageSize)...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFarmBootImportedCopyIntegrity pins the import gate: an offline copy
// with the 0.9 schema passes only when PRAGMA integrity_check also answers
// "ok". A copy whose schema matches but which carries an unreferenced page
// passes Preflight (what the start-up ownership check reads) and is refused
// by PreflightImportedCopy, changing nothing.
func TestFarmBootImportedCopyIntegrity(t *testing.T) {
	ref := pinnedReference(t)
	t.Run("a clean copy passes and is left as it was", func(t *testing.T) {
		path := seedCopy(t)
		mutate(t, path, "INSERT INTO app_settings (key, value) VALUES ('synthetic_import', 'yes')")
		before, entries := ownSHA(t, path), dirEntries(t, path)
		if err := PreflightImportedCopy(context.Background(), path, ref); err != nil {
			t.Fatalf("PreflightImportedCopy: %v", err)
		}
		if ownSHA(t, path) != before || !slices.Equal(dirEntries(t, path), entries) {
			t.Fatal("the import check changed the copy or its directory")
		}
	})
	t.Run("an unreferenced page passes Preflight and is refused as integrity/failed", func(t *testing.T) {
		path := seedCopy(t)
		unreferencedPage(t, path)
		if err := Preflight(context.Background(), path, ref); err != nil {
			t.Fatalf("Preflight saw the unreferenced page: %v", err)
		}
		requireCheckRefusal(t, PreflightImportedCopy, path, ref, CategoryIntegrity, "failed")
	})
	t.Run("a schema refusal comes before the integrity check", func(t *testing.T) {
		path := seedCopy(t)
		mutate(t, path, "UPDATE schema_migrations SET checksum='"+strings.Repeat("b", 64)+"' WHERE version=86")
		unreferencedPage(t, path)
		requireCheckRefusal(t, PreflightImportedCopy, path, ref, CategoryLedger, "checksum")
	})
	t.Run("a WAL-mode copy is refused before it is read", func(t *testing.T) {
		path := seedCopy(t)
		mutate(t, path, "PRAGMA journal_mode=WAL")
		requireCheckRefusal(t, PreflightImportedCopy, path, ref, CategorySnapshot, store.SnapshotNotDelete)
	})
	t.Run("a -journal beside the copy is refused before it is read", func(t *testing.T) {
		path := seedCopy(t)
		if err := os.WriteFile(path+"-journal", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		requireCheckRefusal(t, PreflightImportedCopy, path, ref, CategorySnapshot, store.SnapshotSidecar)
	})
	t.Run("a nil reference refuses", func(t *testing.T) {
		requireCheckRefusal(t, PreflightImportedCopy, seedCopy(t), nil, CategoryReference, "missing")
	})
}

func TestFarmBootNormalize(t *testing.T) {
	vectors := []struct{ name, in, want string }{
		{"spacing and case", "CREATE TABLE  t ( a INTEGER ,b TEXT )", "create table t(a integer,b text)"},
		{"an apostrophe in a comment", "a -- someone's x\n b", "a b"},
		{"a double unary minus is not a comment", "x - -y", "x--y"},
		{"a comment glued to a token", "x--c\ny", "x y"},
		{"a block comment", "/* c */ y", "y"},
		{"gateway EUI literal", "COALESCE(NEW.gateway_device_eui, '0016C001F1000001')", "coalesce(new.gateway_device_eui,'<gateway_eui>')"},
		{"gateway EUI null", "coalesce(NEW.gateway_device_eui, NULL)", "coalesce(new.gateway_device_eui,'<gateway_eui>')"},
		{"a bare 16-hex literal stays", "NEW.deveui <> '0016C001F1000001'", "new.deveui<>'0016C001F1000001'"},
		{"a nested coalesce", "coalesce(x, coalesce(NEW.gateway_device_eui, NULL))", "coalesce(x,coalesce(new.gateway_device_eui,'<gateway_eui>'))"},
		{"quoted identifiers fold", "SELECT \"Id\" , [Name] FROM `T`", "select id,name from t"},
		{"literal case and escapes are kept", "x = 'it''s -- not a comment'", "x='it''s -- not a comment'"},
		{"an unterminated bracket", "[abc", "[abc"},
		{"a non-ASCII literal", "y = 'café'", "y='café'"},
		{"an unterminated coalesce keeps the JavaScript result", "coalesce(a", "coalesce()"},
		{"null without the gateway column", "coalesce(a, null)", "coalesce(a,null)"},
	}
	for _, tc := range vectors {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeSQLV3(tc.in)
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeSQLV3 = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	t.Run("a non-ASCII character outside a literal is refused", func(t *testing.T) {
		if _, err := NormalizeSQLV3("select café"); !errors.Is(err, ErrNonASCII) {
			t.Fatalf("error = %v, want ErrNonASCII", err)
		}
	})
	t.Run("comments are removed outside quotes only", func(t *testing.T) {
		if got := StripSQLComments("a--b\nc"); got != "a \nc" {
			t.Fatalf("StripSQLComments = %q", got)
		}
		if got := StripSQLComments("'--x' /*y*/z"); got != "'--x'  z" {
			t.Fatalf("StripSQLComments = %q", got)
		}
	})
	t.Run("all 310 stored stamps of the pinned seed are reproduced", func(t *testing.T) {
		readPinned(t, seedPath, pinnedSeedSHA)
		var snap *snapshot
		err := store.WithReadOnlySnapshot(context.Background(), seedPath, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			snap, err = readSnapshot(ctx, tx)
			return err
		})
		if err != nil || snap == nil {
			t.Fatalf("readSnapshot: %v", err)
		}
		if len(snap.prints) != 310 || len(snap.stored) != 310 || !samePrints(snap.prints, snap.stored) {
			t.Fatalf("live %d stored %d, want 310 and an exact match", len(snap.prints), len(snap.stored))
		}
		if len(snap.ledger) != 86 || len(snap.views) != 1 || snap.legacy != 0 {
			t.Fatalf("ledger %d views %d legacy %d, want 86, 1, 0", len(snap.ledger), len(snap.views), snap.legacy)
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(seedPath + suffix); err == nil {
				t.Fatalf("reading the pinned seed left a %s file", suffix)
			}
		}
	})
}

func TestFarmBootLedger(t *testing.T) {
	ref := pinnedReference(t)
	t.Run("the pinned seed passes against its own reference", func(t *testing.T) {
		path := seedCopy(t)
		if err := Preflight(context.Background(), path, ref); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
	})
	t.Run("formatting inside a trigger does not matter", func(t *testing.T) {
		path := seedCopy(t)
		var name string
		db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name LIMIT 1").Scan(&name); err != nil {
			t.Fatal(err)
		}
		db.Close()
		rewriteSQL(t, path, "trigger", name, "END", "END -- a trailing comment\n")
		if err := Preflight(context.Background(), path, ref); err != nil {
			t.Fatalf("Preflight after a formatting-only change: %v", err)
		}
	})
	ledger := []struct {
		name      string
		statement string
		detail    string
	}{
		{"a missing ledger table", "DROP TABLE schema_migrations", "unreadable"},
		{"an empty ledger", "DELETE FROM schema_migrations", "length"},
		{"a failed row at the head", "UPDATE schema_migrations SET status='failed' WHERE version=86", "status"},
		{"a repair_required row", "UPDATE schema_migrations SET status='repair_required' WHERE version=10", "status"},
		{"an extra failed row", "INSERT INTO schema_migrations (version,name,checksum,status) VALUES (87,'x','" + strings.Repeat("a", 64) + "','failed')", "status"},
		{"a higher applied head", "INSERT INTO schema_migrations (version,name,checksum,status) VALUES (87,'x','" + strings.Repeat("a", 64) + "','applied')", "length"},
		{"a gap in the ledger", "DELETE FROM schema_migrations WHERE version=40", "length"},
		{"a lower head", "DELETE FROM schema_migrations WHERE version=86", "length"},
		{"a changed checksum at the right head", "UPDATE schema_migrations SET checksum='" + strings.Repeat("b", 64) + "' WHERE version=86", "checksum"},
		{"a renumbered head", "UPDATE schema_migrations SET version=88 WHERE version=86", "version"},
	}
	for _, tc := range ledger {
		t.Run(tc.name, func(t *testing.T) {
			path := seedCopy(t)
			mutate(t, path, tc.statement)
			requireRefusal(t, path, ref, CategoryLedger, tc.detail)
		})
	}
	t.Run("a nil reference refuses", func(t *testing.T) {
		requireRefusal(t, seedCopy(t), nil, CategoryReference, "missing")
	})
	t.Run("a cancelled context refuses without reading", func(t *testing.T) {
		path := seedCopy(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := Preflight(ctx, path, ref)
		var pe *PreflightError
		if !errors.As(err, &pe) || pe.Category != CategoryCanceled {
			t.Fatalf("error = %v, want the canceled category", err)
		}
	})
	t.Run("storage refusals keep their category", func(t *testing.T) {
		path := seedCopy(t)
		if err := os.WriteFile(path+"-wal", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		requireRefusal(t, path, ref, CategorySnapshot, store.SnapshotSidecar)
		err := Preflight(context.Background(), filepath.Join(filepath.Dir(path), "absent.db"), ref)
		var pe *PreflightError
		if !errors.As(err, &pe) || pe.Category != CategorySnapshot || pe.Detail != store.SnapshotMissing {
			t.Fatalf("error = %v, want snapshot/missing", err)
		}
	})
	t.Run("the checksum manifest is read strictly", func(t *testing.T) {
		entries, err := ParseChecksumsManifest(readPinned(t, manifestPath, pinnedManifestSHA))
		if err != nil || len(entries) != 86 || entries[0].Version != 1 || entries[85].Version != 86 {
			t.Fatalf("ParseChecksumsManifest = %d entries, %v, want 86 from 1 to 86", len(entries), err)
		}
		good := strings.Repeat("c", 64)
		bad := []string{
			"", "{}", "[]", `{"0001__a.sql":"` + good + `"} x`,
			`{"0001__a.sql":"` + good + `","0001__a.sql":"` + good + `"}`,
			`{"0001__a.sql":"` + good + `","0001__b.sql":"` + good + `"}`,
			`{"1__a.sql":"` + good + `"}`, `{"0001__A.sql":"` + good + `"}`,
			`{"0001__a.sql":"` + strings.Repeat("C", 64) + `"}`, `{"0001__a.sql":"abc"}`,
			`{"0001__a.sql" "` + good + `"}`, "{\"0001__a.sql\":\"" + good + "\"\xff}",
		}
		for _, text := range bad {
			if _, err := ParseChecksumsManifest([]byte(text)); err == nil {
				t.Fatalf("a malformed manifest was accepted: %q", text[:min(len(text), 20)])
			}
		}
	})
	t.Run("a reference needs both pinned digests", func(t *testing.T) {
		manifest := readPinned(t, manifestPath, pinnedManifestSHA)
		ctx := context.Background()
		if _, err := ReferenceFromSeed(ctx, seedPath, strings.Repeat("0", 64), manifest, pinnedManifestSHA); err == nil {
			t.Fatal("a wrong seed digest was accepted")
		}
		if _, err := ReferenceFromSeed(ctx, seedPath, pinnedSeedSHA, manifest, strings.Repeat("0", 64)); err == nil {
			t.Fatal("a wrong manifest digest was accepted")
		}
		changed := bytes.Replace(manifest, []byte("0001__baseline.sql\": \"b"), []byte("0001__baseline.sql\": \"c"), 1)
		if bytes.Equal(changed, manifest) {
			t.Fatal("the fixture manifest was not changed")
		}
		sum := sha256.Sum256(changed)
		if _, err := ReferenceFromSeed(ctx, seedPath, pinnedSeedSHA, changed, hex.EncodeToString(sum[:])); err == nil {
			t.Fatal("a manifest that disagrees with the seed's ledger was accepted")
		}
	})
}

func TestFarmBootCatalog(t *testing.T) {
	ref := pinnedReference(t)
	var firstTrigger string
	probe := seedCopy(t)
	db, err := sql.Open("sqlite", "file:"+probe+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name LIMIT 1").Scan(&firstTrigger); err != nil {
		t.Fatal(err)
	}
	db.Close()

	cases := []struct {
		name     string
		category Category
		detail   string
		change   func(t *testing.T, path string)
	}{
		{"a missing trigger", CategoryCatalog, "objects", func(t *testing.T, p string) { mutate(t, p, `DROP TRIGGER "`+firstTrigger+`"`) }},
		{"a changed trigger body", CategoryCatalog, "fingerprints", func(t *testing.T, p string) {
			rewriteSQL(t, p, "trigger", firstTrigger, "BEGIN", "BEGIN SELECT 1;")
		}},
		{"a changed devices CHECK", CategoryCatalog, "fingerprints", func(t *testing.T, p string) {
			rewriteSQL(t, p, "table", "devices", "'KIWI_SENSOR'", "'KIWI_SENSOR_X'")
		}},
		{"a missing required column", CategoryCatalog, "fingerprints", func(t *testing.T, p string) {
			mutate(t, p, "ALTER TABLE schema_migrations DROP COLUMN backup_path")
		}},
		{"a missing view", CategoryCatalog, "objects", func(t *testing.T, p string) {
			mutate(t, p, "DROP VIEW journal_v2_pending_proposal_overlay")
		}},
		{"a changed view", CategoryCatalog, "views", func(t *testing.T, p string) {
			mutate(t, p, "DROP VIEW journal_v2_pending_proposal_overlay", "CREATE VIEW journal_v2_pending_proposal_overlay AS SELECT 1 AS entry_uuid")
		}},
		{"an extra view", CategoryCatalog, "objects", func(t *testing.T, p string) {
			mutate(t, p, "CREATE VIEW zz_extra_view AS SELECT 1 AS a")
		}},
		{"an extra table", CategoryCatalog, "objects", func(t *testing.T, p string) { mutate(t, p, "CREATE TABLE zz_extra (a)") }},
		{"an extra index", CategoryCatalog, "objects", func(t *testing.T, p string) {
			mutate(t, p, "CREATE INDEX zz_extra_idx ON schema_migrations (status)")
		}},
		{"a devices_old foreign key", CategoryLegacy, "devices_old", func(t *testing.T, p string) {
			mutate(t, p, "CREATE TABLE zz_child (id INTEGER REFERENCES devices_old(id))")
		}},
		{"stored stamps dropped", CategoryStamps, "stored", func(t *testing.T, p string) {
			mutate(t, p, "DELETE FROM schema_object_fingerprints WHERE rowid IN (SELECT rowid FROM schema_object_fingerprints LIMIT 1)")
		}},
		{"a stored stamp changed", CategoryStamps, "stored", func(t *testing.T, p string) {
			mutate(t, p, "UPDATE schema_object_fingerprints SET fingerprint='"+strings.Repeat("0", 64)+"' WHERE rowid IN (SELECT rowid FROM schema_object_fingerprints LIMIT 1)")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := seedCopy(t)
			tc.change(t, path)
			requireRefusal(t, path, ref, tc.category, tc.detail)
		})
	}
	t.Run("mutually consistent live and stored stamps that were never approved", func(t *testing.T) {
		path := seedCopy(t)
		mutate(t, path, "ALTER TABLE schema_migrations DROP COLUMN backup_path")
		var live []ObjectFingerprint
		err := store.WithReadOnlySnapshot(context.Background(), path, func(ctx context.Context, tx *sql.Tx) error {
			snap, err := readSnapshot(ctx, tx)
			if err != nil {
				return err
			}
			live = snap.prints
			return nil
		})
		if err != nil {
			t.Fatalf("readSnapshot: %v", err)
		}
		statements := []string{"DELETE FROM schema_object_fingerprints"}
		for _, f := range live {
			statements = append(statements, "INSERT INTO schema_object_fingerprints (object_type, object_name, fingerprint) VALUES ('"+f.Type+"','"+f.Name+"','"+f.Fingerprint+"')")
		}
		mutate(t, path, statements...)
		requireRefusal(t, path, ref, CategoryCatalog, "fingerprints")
	})
	t.Run("the reference cannot be changed through the value it was built from", func(t *testing.T) {
		own := pinnedReference(t)
		copyOf := own.clone()
		copyOf.ledger[0].Checksum = strings.Repeat("0", 64)
		copyOf.prints[0].Fingerprint = strings.Repeat("0", 64)
		copyOf.views["x"] = "y"
		if own.ledger[0].Checksum == copyOf.ledger[0].Checksum || own.prints[0] == copyOf.prints[0] || len(own.views) == len(copyOf.views) {
			t.Fatal("a copy shares memory with its source")
		}
		if err := Preflight(context.Background(), seedCopy(t), own); err != nil {
			t.Fatalf("Preflight: %v", err)
		}
	})
}
