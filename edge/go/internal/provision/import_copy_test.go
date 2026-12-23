//go:build linux

package provision

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// Synthetic cards: a 4.12.1 database built from the upstream migrations, its
// consolidated copy, and the same database taken through the nine migrations
// that 4.20.2 adds. No row comes from a gateway.

const (
	copyTestTenant  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	copyTestOther   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	copyTestProfile = "44444444-4444-4444-8444-444444444444"
	copyTestABP     = "55555555-5555-4555-8555-555555555555"
	copyTestForeign = "66666666-6666-4666-8666-666666666666"
)

var copyTestApps = ExpectedApplicationSlots{
	Sensors:     "11111111-1111-4111-8111-111111111111",
	Actuators:   "22222222-2222-4222-8222-222222222222",
	FieldTester: "33333333-3333-4333-8333-333333333333",
}

// copyTestLora has LoraCloud rows for two applications.
var copyTestLora = []string{copyTestApps.Sensors, copyTestApps.Actuators}

type chirpstackMigration struct{ version, sql string }

func upstreamMigrations(t *testing.T) []chirpstackMigration {
	t.Helper()
	var out []chirpstackMigration
	for _, part := range strings.Split(chirpstackUpstreamSQL, "--! ")[1:] {
		version, body, _ := strings.Cut(part, "\n")
		out = append(out, chirpstackMigration{version, body})
	}
	if len(out) != 14 {
		t.Fatalf("%d upstream migrations, want 14", len(out))
	}
	return out
}

// openCopyTest opens a writable database with foreign keys off, as 4.20.2
// sets them for its migration run.
func openCopyTest(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execCopyTest(t *testing.T, path string, statements ...string) {
	t.Helper()
	db := openCopyTest(t, path)
	defer db.Close()
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
}

// migrateCopyTest applies migrations as Diesel does: one transaction each,
// with its version row, stopping at the first failure. It returns that error.
func migrateCopyTest(t *testing.T, path string, list []chirpstackMigration) error {
	t.Helper()
	db := openCopyTest(t, path)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS __diesel_schema_migrations (
       version VARCHAR(50) PRIMARY KEY NOT NULL,
       run_on TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(m.sql); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec("INSERT INTO __diesel_schema_migrations (version) VALUES (?)", m.version); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	return nil
}

const copyTestProfileInsert = `INSERT INTO device_profile (id, tenant_id, created_at, updated_at, name, region, mac_version,
  reg_params_revision, adr_algorithm_id, payload_codec_runtime, uplink_interval, device_status_req_interval, supports_otaa,
  supports_class_b, supports_class_c, tags, payload_codec_script, flush_queue_on_activate, region_config_id, abp_params) VALUES `

func copyTestRows(apps ExpectedApplicationSlots, tenant string) []string {
	const at = "'2026-01-02 03:04:05.678901'"
	app := func(id, name string) string {
		return "INSERT INTO application (id, tenant_id, created_at, updated_at, name, description) VALUES ('" +
			id + "', '" + tenant + "', " + at + ", " + at + ", '" + name + "', '')"
	}
	integration := func(id, kind string) string {
		return "INSERT INTO application_integration VALUES ('" + id + "', '" + kind + "', " + at + ", " + at + ", '{}')"
	}
	profile := func(id, name, otaa, region, abp string) string {
		return copyTestProfileInsert + "('" + id + "', '" + tenant + "', " + at + ", " + at + ", '" + name +
			"', 'EU868', '1.0.3', 'A', 'default', 'JS', 3600, 1, " + otaa + ", 0, 0, '{}', '// codec é' || char(10), " + otaa + ", " + region + ", " + abp + ")"
	}
	device := func(eui, app, profile, session string) string {
		return `INSERT INTO device (dev_eui, application_id, device_profile_id, created_at, updated_at, name, description,
  external_power_source, enabled_class, skip_fcnt_check, is_disabled, tags, variables, battery_level, dev_addr, device_session) VALUES (x'` +
			eui + "', '" + app + "', '" + profile + "', " + at + ", " + at + ", 'synthetic', '', 0, 'A', 0, 0, '{}', '{}', 98.43, x'01020304', " + session + ")"
	}
	keys := func(eui, nonces, join string) string {
		return "INSERT INTO device_keys (dev_eui, created_at, updated_at, nwk_key, app_key, dev_nonces, join_nonce) VALUES (x'" +
			eui + "', " + at + ", " + at + ", x'00112233', x'00', '" + nonces + "', " + join + ")"
	}
	return []string{
		"INSERT INTO tenant (id, created_at, updated_at, name, description, can_have_gateways, max_device_count, max_gateway_count, private_gateways_up) VALUES ('" +
			tenant + "', " + at + ", " + at + ", 'synthetic', '', 1, 0, 0, 0)",
		app(apps.Sensors, "Sensors"), app(apps.Actuators, "Actuators"), app(apps.FieldTester, "Field Tester"),
		integration(apps.Sensors, "LoraCloud"), integration(apps.Actuators, "LoraCloud"), integration(apps.Sensors, "Http"),
		profile(copyTestProfile, "KIWI", "1", "'eu868'", "NULL"),
		profile(copyTestABP, "not used", "0", "NULL", `'{"rx1_delay":1}'`),
		device("A840410000000001", apps.Sensors, copyTestProfile, "x'0A0B0C'"),
		device("A840410000000002", apps.Actuators, copyTestProfile, "NULL"),
		keys("A840410000000001", `{"0000000000000000":[1,2]}`, "7"), keys("A840410000000002", "{}", "0"),
		"INSERT INTO device_queue_item (id, dev_eui, created_at, f_port, confirmed, data, is_pending) VALUES ('" +
			copyTestForeign + "', x'A840410000000001', " + at + ", 1, 0, x'0100', 0)",
	}
}

type copyFixture struct {
	t          *testing.T
	copy, live string
}

// newCopyFixture builds the copy, lets edit change it before the migration,
// and migrates a second file. A migration failure is left as 4.20.2 leaves it.
func newCopyFixture(t *testing.T, apps ExpectedApplicationSlots, tenant string, edit ...string) *copyFixture {
	t.Helper()
	dir := t.TempDir()
	f := &copyFixture{t: t, copy: filepath.Join(dir, "chirpstack-0.9.sqlite"), live: filepath.Join(dir, "chirpstack.sqlite")}
	list := upstreamMigrations(t)
	if err := migrateCopyTest(t, f.copy, list[:5]); err != nil {
		t.Fatal(err)
	}
	execCopyTest(t, f.copy, append(copyTestRows(apps, tenant), edit...)...)
	data, err := os.ReadFile(f.copy)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.live, data, 0o600)
	_ = migrateCopyTest(t, f.live, list[5:])
	return f
}

func standardCopy(t *testing.T, edit ...string) *copyFixture {
	t.Helper()
	return newCopyFixture(t, copyTestApps, copyTestTenant, edit...)
}

func wantImportCode(t *testing.T, err error, code string) {
	t.Helper()
	got, ok := ImportRefusalCode(err)
	if err == nil || !ok || got != code {
		t.Fatalf("err = %v, code %q, want %q", err, got, code)
	}
	if text := err.Error(); text != "provision: import refused: "+code {
		t.Fatalf("text = %q, want only the fixed code", text)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// The pinned schema was written from a database that ChirpStack 4.20.2 made.
// Here the upstream migrations give the same versions, tables and indexes.
func TestImportMigrationPinnedSchema(t *testing.T) {
	list := upstreamMigrations(t)
	for i, m := range list {
		if chirpstackMigrations[i] != m.version {
			t.Fatalf("version %d = %q, want %q", i, chirpstackMigrations[i], m.version)
		}
	}
	if tables, indexes := strings.Count(chirpstackTables, "\n")-1, strings.Count(chirpstackIndexes, "\n")-1; tables != 27 || indexes != 36 {
		t.Fatalf("%d tables and %d indexes pinned, want 27 and 36", tables, indexes)
	}
	path := filepath.Join(t.TempDir(), "clean.sqlite")
	if err := migrateCopyTest(t, path, list); err != nil {
		t.Fatal(err)
	}
	if err := withLiveChirpStack(t.Context(), path, func(tx *sql.Tx) error { return compareChirpStackSchema(t.Context(), tx) }); err != nil {
		t.Fatalf("a clean database: %v", errors.Unwrap(err))
	}
}

func TestImportMigrationAccepts(t *testing.T) {
	f := standardCopy(t)
	before, _ := os.ReadFile(f.copy)
	if err := CheckImportLoraCloud(t.Context(), f.copy, copyTestLora); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	if err := CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora); err != nil {
		t.Fatal(errors.Unwrap(err))
	}
	if got := dirNames(t, filepath.Dir(f.copy)); !slices.Equal(got, []string{"chirpstack-0.9.sqlite", "chirpstack.sqlite"}) {
		t.Fatalf("the check left %v", got)
	}
	requireBytes(t, f.copy, before)

	t.Run("a running WAL database with rows only in the WAL", func(t *testing.T) {
		db := openCopyTest(t, f.live)
		for _, s := range []string{
			"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0",
			// What a running ChirpStack may change does not count.
			"UPDATE device SET last_seen_at = '2026-01-03 00:00:00', scheduler_run_after = '2026-01-03 00:00:00'",
		} {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		if err := CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora); err != nil {
			t.Fatal(errors.Unwrap(err))
		}
		if _, err := db.Exec("UPDATE device SET f_cnt_up = 1"); err != nil {
			t.Fatal(err)
		}
		wantImportCode(t, CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora), ImportMigrationFailed)
	})
}

// A table that is in the way stops the ninth migration. 4.20.2 drops that
// error and serves the database as it is.
func TestImportMigrationSilentFailure(t *testing.T) {
	f := standardCopy(t, "CREATE TABLE device_profile_vendor (id text)")
	db := openCopyTest(t, f.live)
	var versions, devices int
	if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM __diesel_schema_migrations), (SELECT COUNT(*) FROM device)").Scan(&versions, &devices); err != nil || versions != 8 || devices != 2 {
		t.Fatalf("the half-migrated database: %d versions, %d devices, %v", versions, devices, err)
	}
	wantImportCode(t, CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora), ImportMigrationFailed)
	// Complete version rows do not hide the missing schema.
	for _, v := range chirpstackMigrations[8:] {
		if _, err := db.Exec("INSERT INTO __diesel_schema_migrations (version) VALUES (?)", v); err != nil {
			t.Fatal(err)
		}
	}
	err := CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora)
	wantImportCode(t, err, ImportMigrationFailed)
	if !strings.Contains(errors.Unwrap(err).Error(), "tables differ") {
		t.Fatalf("cause = %v", errors.Unwrap(err))
	}
}

func TestImportMigrationRefuses(t *testing.T) {
	const extraDevice = `INSERT INTO device (dev_eui, application_id, device_profile_id, created_at, updated_at, name, description,
  external_power_source, enabled_class, skip_fcnt_check, is_disabled, tags, variables)
  SELECT x'A840410000000003', application_id, device_profile_id, created_at, updated_at, 'extra', '', 0, 'A', 0, 0, '{}', '{}' FROM device LIMIT 1`
	for _, tc := range []struct{ name, cause, edit string }{
		{"a missing version", "migration list", "DELETE FROM __diesel_schema_migrations WHERE version = '202606301506410000'"},
		{"a shortened version", "migration list", "UPDATE __diesel_schema_migrations SET version = '20260630150641' WHERE version = '202606301506410000'"},
		{"an extra version", "migration list", "INSERT INTO __diesel_schema_migrations (version) VALUES ('20990101000000')"},
		{"an extra table", "tables differ", "CREATE TABLE extra (id text)"},
		{"an extra column", "tables differ", "ALTER TABLE gateway ADD COLUMN extra text"},
		{"a missing table", "tables differ", "DROP TABLE tenant_user_application"},
		{"a missing index", "indexes differ", "DROP INDEX idx_device_dev_addr"},
		{"an index that is not unique", "indexes differ", `DROP INDEX idx_user_email; CREATE INDEX idx_user_email on "user"(email)`},
		{"a trigger", "indexes differ", "CREATE TRIGGER t AFTER INSERT ON device BEGIN SELECT 1; END"},
		{"a dangling reference", "foreign_key_check", "UPDATE application SET tenant_id = '" + copyTestOther + "'"},
		{"a lost tenant", "missing in tenant", "DELETE FROM tenant WHERE name = 'ChirpStack'"},
		{"a lost application", "missing in application", "DELETE FROM application_integration; DELETE FROM application WHERE name = 'Field Tester'"},
		{"a lost integration that is not LoraCloud", "missing in application_integration", "DELETE FROM application_integration WHERE kind = 'Http'"},
		{"a lost profile", "missing in device_profile", "DELETE FROM device_profile WHERE name = 'not used'"},
		{"a changed profile value", "changed in device_profile", "UPDATE device_profile SET uplink_interval = 3601 WHERE name = 'KIWI'"},
		{"a changed profile codec", "changed in device_profile", "UPDATE device_profile SET payload_codec_script = payload_codec_script || ' '"},
		{"a profile value of another type", "changed in device_profile", "UPDATE device_profile SET region_config_id = CAST(region_config_id AS blob)"},
		{"a profile value set from null", "changed in device_profile", "UPDATE device_profile SET region_config_id = '' WHERE region_config_id IS NULL"},
		{"an extra device", "added in device", extraDevice},
		{"a lost device", "missing in device", "DELETE FROM device_keys WHERE join_nonce = 0; DELETE FROM device WHERE device_session IS NULL"},
		{"a changed session", "changed in device", "UPDATE device SET device_session = x'0A0B0D' WHERE device_session IS NOT NULL"},
		{"a cleared session", "changed in device", "UPDATE device SET device_session = NULL"},
		{"a changed address", "changed in device", "UPDATE device SET dev_addr = x'01020305'"},
		{"a counter", "counter", "UPDATE device SET f_cnt_up = 12 WHERE device_session IS NOT NULL"},
		{"changed nonces", "changed in device_keys", "UPDATE device_keys SET dev_nonces = '{}'"},
		{"a changed join nonce", "changed in device_keys", "UPDATE device_keys SET join_nonce = 8 WHERE join_nonce = 7"},
		{"a changed key", "changed in device_keys", "UPDATE device_keys SET app_key = x'01'"},
		{"lost keys", "missing in device_keys", "DELETE FROM device_keys WHERE join_nonce = 0"},
		{"an extra queue row", "added in device_queue_item", `INSERT INTO device_queue_item (id, dev_eui, created_at, f_port, confirmed, data, is_pending)
  SELECT '77777777-7777-4777-8777-777777777777', dev_eui, created_at, 1, 0, x'01', 0 FROM device LIMIT 1`},
		{"a lost queue row", "missing in device_queue_item", "DELETE FROM device_queue_item"},
		{"a changed queue row", "changed in device_queue_item", "UPDATE device_queue_item SET is_pending = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := standardCopy(t)
			execCopyTest(t, f.live, tc.edit)
			err := CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora)
			wantImportCode(t, err, ImportMigrationFailed)
			if cause := errors.Unwrap(err).Error(); !strings.HasSuffix(cause, tc.cause) && !strings.Contains(cause, tc.cause+" ") {
				t.Fatalf("cause = %q, want %q", cause, tc.cause)
			}
		})
	}
	t.Run("a LoraCloud loss nobody acknowledged", func(t *testing.T) {
		f := standardCopy(t)
		wantImportCode(t, CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora[:1]), ImportMigrationFailed)
	})
	t.Run("a damaged index", func(t *testing.T) {
		f := standardCopy(t)
		// An index that no longer matches its table opens and reads cleanly.
		execCopyTest(t, f.live, "PRAGMA writable_schema=ON",
			"UPDATE sqlite_schema SET sql = 'CREATE INDEX idx_device_tags on device (name)' WHERE name = 'idx_device_tags'")
		err := CheckImportMigration(t.Context(), f.live, f.copy, copyTestLora)
		wantImportCode(t, err, ImportMigrationFailed)
		if !strings.Contains(errors.Unwrap(err).Error(), "integrity_check") {
			t.Fatalf("cause = %v", errors.Unwrap(err))
		}
	})
	t.Run("a copy that was already migrated", func(t *testing.T) {
		f := standardCopy(t)
		wantImportCode(t, CheckImportMigration(t.Context(), f.live, f.live, copyTestLora), ImportMigrationFailed)
	})
	t.Run("no live database", func(t *testing.T) {
		f := standardCopy(t)
		missing := f.live + ".missing"
		wantImportCode(t, CheckImportMigration(t.Context(), missing, f.copy, copyTestLora), ImportMigrationFailed)
		if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("the check created the live database")
		}
	})
	t.Run("a canceled run is not a finding", func(t *testing.T) {
		f := standardCopy(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		wantImportCode(t, CheckImportMigration(ctx, f.live, f.copy, copyTestLora), ImportInternalError)
		_, err := ReadImportTenant(ctx, f.copy, copyTestApps)
		wantImportCode(t, err, ImportInternalError)
	})
}

func TestImportLoraCloudSet(t *testing.T) {
	f := standardCopy(t)
	upper := []string{copyTestApps.Sensors, "ABCDEFAB-2222-4222-8222-222222222222"}
	for name, list := range map[string][]string{
		"none acknowledged":     {},
		"one too few":           copyTestLora[:1],
		"one too many":          append(slices.Clone(copyTestLora), copyTestApps.FieldTester),
		"another application":   {copyTestApps.Sensors, copyTestApps.FieldTester},
		"an old integration id": {copyTestApps.Sensors, copyTestForeign},
		"not sorted":            {copyTestApps.Actuators, copyTestApps.Sensors},
		"one twice":             {copyTestApps.Sensors, copyTestApps.Sensors, copyTestApps.Actuators},
		"upper case":            upper,
		"not an id":             {""},
	} {
		t.Run(name, func(t *testing.T) {
			wantImportCode(t, CheckImportLoraCloud(t.Context(), f.copy, list), ImportLoraCloudUnacknowledged)
		})
	}
	none := standardCopy(t, "DELETE FROM application_integration WHERE kind = 'LoraCloud'")
	if err := CheckImportLoraCloud(t.Context(), none.copy, []string{}); err != nil {
		t.Fatal(err)
	}
	wantImportCode(t, CheckImportLoraCloud(t.Context(), none.copy, copyTestLora), ImportLoraCloudUnacknowledged)
}

func TestImportLoraCloudManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.started")
	_, err := ReadImportLoraCloudAcknowledged(path)
	wantImportCode(t, err, ImportInternalError)
	for text, want := range map[string][]string{
		`{"createdAt":"x","loraCloudAcknowledged":[]}`:                              {},
		`{"loraCloudAcknowledged":["` + copyTestApps.Sensors + `"],"rowCounts":{}}`: {copyTestApps.Sensors},
		`{}`:                                 nil,
		`{"loraCloudAcknowledged":null}`:     nil,
		`{"loracloudacknowledged":[]}`:       nil,
		`{"loraCloudAcknowledged":[1]}`:      nil,
		`{"loraCloudAcknowledged":"x"}`:      nil,
		`{"loraCloudAcknowledged":[]} extra`: nil,
	} {
		writeFile(t, path, []byte(text), 0o600)
		got, err := ReadImportLoraCloudAcknowledged(path)
		if want == nil {
			wantImportCode(t, err, ImportInternalError)
		} else if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: %v, %v", text, got, err)
		}
	}
}

func TestReadImportTenant(t *testing.T) {
	got, err := ReadImportTenant(t.Context(), standardCopy(t).copy, copyTestApps)
	if err != nil || got != copyTestTenant {
		t.Fatalf("tenant = %q, %v", got, err)
	}
	one := " WHERE id = '" + copyTestApps.FieldTester + "'"
	for name, edit := range map[string]string{
		"a missing application": "DELETE FROM application" + one,
		"two tenants":           "UPDATE application SET tenant_id = '" + copyTestOther + "'" + one,
		"an empty tenant":       "UPDATE application SET tenant_id = ''",
		"a blob tenant":         "UPDATE application SET tenant_id = CAST(tenant_id AS blob)",
		"no table":              "DROP TABLE application",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadImportTenant(t.Context(), standardCopy(t, edit).copy, copyTestApps)
			wantImportCode(t, err, ImportTenantMismatch)
		})
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run("a "+suffix+" file", func(t *testing.T) {
			f := standardCopy(t)
			writeFile(t, f.copy+suffix, nil, 0o600)
			_, err := ReadImportTenant(t.Context(), f.copy, copyTestApps)
			wantImportCode(t, err, ImportTenantMismatch)
		})
	}
	t.Run("a WAL-mode copy", func(t *testing.T) {
		f := standardCopy(t)
		execCopyTest(t, f.copy, "PRAGMA journal_mode=WAL")
		before := dirNames(t, filepath.Dir(f.copy))
		_, err := ReadImportTenant(t.Context(), f.copy, copyTestApps)
		wantImportCode(t, err, ImportTenantMismatch)
		if after := dirNames(t, filepath.Dir(f.copy)); !slices.Equal(after, before) {
			t.Fatalf("the refused read left %v", after)
		}
	})
	t.Run("no copy", func(t *testing.T) {
		_, err := ReadImportTenant(t.Context(), filepath.Join(t.TempDir(), "absent"), copyTestApps)
		wantImportCode(t, err, ImportTenantMismatch)
	})
}

func TestImportProfileChecks(t *testing.T) {
	kiwi, unused := " WHERE name = 'KIWI'", " WHERE name = 'not used'"
	classes, region := CheckImportDeviceClasses, CheckImportProfileRegion
	join := func(ctx context.Context, tx *sql.Tx) error { return CheckImportJoinProfiles(ctx, tx, copyTestApps) }
	for _, tc := range []struct {
		name, edit, code string
		check            func(context.Context, *sql.Tx) error
	}{
		{"classes: class A", "SELECT 1", "", classes},
		{"classes: class C", "UPDATE device_profile SET supports_class_c = 1" + unused, ImportClassCPresent, classes},
		{"classes: class B", "UPDATE device_profile SET supports_class_b = 1" + unused, ImportProfileUnsafe, classes},
		{"classes: device enabled_class C", "UPDATE device SET enabled_class = 'C'", ImportProfileUnsafe, classes},
		{"classes: device enabled_class B", "UPDATE device SET enabled_class = 'B'", ImportProfileUnsafe, classes},
		{"classes: device enabled_class NULL", "CREATE TABLE dev_tmp AS SELECT * FROM device; DROP TABLE device; CREATE TABLE device(dev_eui blob, application_id text, device_profile_id text, enabled_class char(1)); INSERT INTO device VALUES(x'A840410000000001','" + copyTestApps.Sensors + "','p1',NULL)", ImportProfileUnsafe, classes},
		{"classes: class C is reported first", "UPDATE device_profile SET supports_class_b = 1, supports_class_c = 1", ImportClassCPresent, classes},
		{"classes: no table", "DROP TABLE device_profile", ImportInternalError, classes},
		{"join: an unused ABP profile", "SELECT 1", "", join},
		{"join: no OTAA", "UPDATE device_profile SET supports_otaa = 0" + kiwi, ImportProfileUnsafe, join},
		{"join: no queue flush", "UPDATE device_profile SET flush_queue_on_activate = 0" + kiwi, ImportProfileUnsafe, join},
		{"join: no profile", "DELETE FROM device_profile" + kiwi, ImportProfileUnsafe, join},
		{"region: EU868, with null", "SELECT 1", "", region},
		{"region: an empty config id", "UPDATE device_profile SET region_config_id = ''", "", region},
		{"region: US915", "UPDATE device_profile SET region = 'US915'" + unused, ImportRegionUnsupported, region},
		{"region: lower case", "UPDATE device_profile SET region = 'eu868'" + unused, ImportRegionUnsupported, region},
		{"region: another config id", "UPDATE device_profile SET region_config_id = 'us915_0'" + unused, ImportRegionUnsupported, region},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openCopyTest(t, standardCopy(t, tc.edit).copy)
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			err = tc.check(t.Context(), tx)
			if tc.code != "" {
				wantImportCode(t, err, tc.code)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckImportStarted(t *testing.T) {
	root := t.TempDir()
	hold, recovery, dir := filepath.Join(root, "hold"), filepath.Join(root, "recovery"), filepath.Join(root, "import")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(dir, "manifest.started")
	for _, path := range []string{hold, recovery, started} {
		wantImportCode(t, CheckImportStarted(hold, recovery, dir), ImportHoldStateInvalid)
		writeFile(t, path, nil, 0o600)
	}
	if err := CheckImportStarted(hold, recovery, dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"manifest", "manifest.checked"} {
		extra := filepath.Join(dir, name)
		writeFile(t, extra, nil, 0o600)
		wantImportCode(t, CheckImportStarted(hold, recovery, dir), ImportHoldStateInvalid)
		if err := os.Remove(extra); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Remove(hold), os.Symlink(recovery, hold)); err != nil {
		t.Fatal(err)
	}
	wantImportCode(t, CheckImportStarted(hold, recovery, dir), ImportHoldStateInvalid)
}

// importRun is the provider's sequence in front of the real orchestration and
// a counted CLI.
type importRun struct {
	o            *orchFixture
	f            *copyFixture
	uci          map[string]string
	exp          ExpectedImportIdentity
	acknowledged []string
}

func newImportRun(t *testing.T, edit ...string) *importRun {
	t.Helper()
	o := newOrchFixture(t)
	exp, _ := o.setupImport(orchStale)
	r := &importRun{o: o, exp: exp, uci: map[string]string{}, f: newCopyFixture(t, exp.Applications, exp.TenantID, edit...)}
	for i, value := range orchWant("", "", exp) {
		if i >= 2 {
			r.uci[freshUCIKeys[i-2]] = value
		}
	}
	r.acknowledged = []string{exp.Applications.Sensors, exp.Applications.Actuators}
	slices.Sort(r.acknowledged)
	return r
}

func (r *importRun) run(ctx context.Context) error {
	uci := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { return r.uci, nil }}
	exp, err := ReadImportIdentity(ctx, uci, credEndpoint, r.o.cf.target, func(ctx context.Context, apps ExpectedApplicationSlots) (string, error) {
		return ReadImportTenant(ctx, r.f.copy, apps)
	})
	if err != nil {
		return err
	}
	if err := CheckImportLoraCloud(ctx, r.f.copy, r.acknowledged); err != nil {
		return err
	}
	if err := CheckImportMigration(ctx, r.f.live, r.f.copy, r.acknowledged); err != nil {
		return err
	}
	_, err = RunImportKeyOnly(ctx, r.o.importReq(exp))
	return err
}

// Every refusal comes before the CLI. The first case shows that the same run
// does call it once when the card is good.
func TestImportRefusesBeforeCLI(t *testing.T) {
	lost := func(r *importRun) { delete(r.uci, freshUCIKeys[12]) }
	for _, tc := range []struct {
		name, code string
		edit       func(r *importRun)
	}{
		{"a good card", "", func(*importRun) {}},
		{"a missing saved id", ImportIDsMissing, lost},
		{"a saved id that differs", ImportIDsMissing, func(r *importRun) { r.uci[freshUCIKeys[5]] = copyTestForeign }},
		{"another endpoint", ImportIDsMissing, func(r *importRun) {
			writeFile(r.o.t, r.o.cf.target, []byte(strings.Replace(orchCopied(r.exp, orchStale), credEndpoint, "http://localhost:9090", 1)), 0o600)
		}},
		{"no credential file", ImportIDsMissing, func(r *importRun) { _ = os.Remove(r.o.cf.target) }},
		{"an ambiguous credential file", ImportInternalError, func(r *importRun) {
			writeFile(r.o.t, r.o.cf.target, []byte(orchCopied(r.exp, orchStale)+"\nCHIRPSTACK_API_KEY=again\n"), 0o600)
		}},
		{"a missing application", ImportTenantMismatch, func(r *importRun) { execCopyTest(r.o.t, r.f.copy, "DELETE FROM application") }},
		{"a LoraCloud row nobody acknowledged", ImportLoraCloudUnacknowledged, func(r *importRun) { r.acknowledged = nil }},
		{"an extra device", ImportMigrationFailed, func(r *importRun) {
			execCopyTest(r.o.t, r.f.live, "UPDATE device SET dev_eui = x'A840410000000009' WHERE device_session IS NULL", "DELETE FROM device_keys WHERE join_nonce = 0")
		}},
		// The first cause in the order of the contract decides.
		{"everything wrong", ImportIDsMissing, func(r *importRun) {
			lost(r)
			r.acknowledged = nil
			execCopyTest(r.o.t, r.f.copy, "DELETE FROM application")
			execCopyTest(r.o.t, r.f.live, "DELETE FROM device")
		}},
		{"tenant, LoraCloud and migration wrong", ImportTenantMismatch, func(r *importRun) {
			r.acknowledged = nil
			execCopyTest(r.o.t, r.f.copy, "DELETE FROM application")
			execCopyTest(r.o.t, r.f.live, "DELETE FROM device")
		}},
		{"LoraCloud and migration wrong", ImportLoraCloudUnacknowledged, func(r *importRun) {
			r.acknowledged = nil
			execCopyTest(r.o.t, r.f.live, "DELETE FROM device")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newImportRun(t)
			tc.edit(r)
			before, _ := os.ReadFile(r.o.cf.target)
			err := r.run(t.Context())
			if tc.code == "" {
				if err != nil || r.o.cf.cli.calls != 1 {
					t.Fatalf("err = %v, %d CLI calls, want one", err, r.o.cf.cli.calls)
				}
				return
			}
			wantImportCode(t, err, tc.code)
			if r.o.cf.cli.calls != 0 || len(r.o.binds) != 0 || callCount(r.o.ff.world) != 0 {
				t.Fatalf("%d CLI calls, %d binds, %d RPCs before the refusal", r.o.cf.cli.calls, len(r.o.binds), callCount(r.o.ff.world))
			}
			wantEntries(t, r.o.cf.workDir)
			if after, _ := os.ReadFile(r.o.cf.target); !bytes.Equal(after, before) {
				t.Fatal("the refused import changed the credential file")
			}
		})
	}
	t.Run("a silently failed migration", func(t *testing.T) {
		r := newImportRun(t, "CREATE TABLE device_profile_vendor (id text)")
		wantImportCode(t, r.run(t.Context()), ImportMigrationFailed)
		if r.o.cf.cli.calls != 0 {
			t.Fatal("the CLI ran on a half-migrated database")
		}
	})
	t.Run("a UCI read failure", func(t *testing.T) {
		failing := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { return nil, errLocalUCI }}
		for _, uci := range []FreshUCI{failing, {}} {
			_, err := ReadImportIdentity(t.Context(), uci, credEndpoint, "/nonexistent", nil)
			wantImportCode(t, err, ImportInternalError)
		}
	})
}

func TestImportRefusalCode(t *testing.T) {
	outcome := func(phase, reason, issuance string) error {
		return &OrchestrationError{Phase: phase, Reason: reason, Issuance: issuance}
	}
	for _, tc := range []struct {
		err  error
		code string
		ok   bool
	}{
		{nil, "", false},
		{errors.New("other"), "", false},
		{errors.Join(errors.New("other"), importRefusal(ImportTenantMismatch, "x")), ImportTenantMismatch, true},
		{outcome(orchPhaseCorrelate, orchReasonCorrelation, issuanceNone), ImportIDsMissing, true},
		{outcome(orchPhaseCorrelate, orchReasonCanceled, issuanceNone), ImportInternalError, true},
		{outcome(orchPhaseValidate, reasonInheritedConflict, issuanceNone), ImportInternalError, true},
		{outcome(phaseLock, reasonBusy, issuanceNone), ImportInternalError, true},
		{outcome(orchPhaseEvidence, orchReasonEvidence, issuanceNone), ImportInternalError, true},
		{outcome(orchPhaseEvidence, orchReasonEvidence, issuanceReady), ImportInternalError, true},
		{outcome(orchPhaseClose, orchReasonCloseFailed, issuanceReady), ImportInternalError, true},
		{outcome(orchPhaseCandidate, orchReasonBindFailed, issuanceNone), ImportKeyChangeFailed, true},
		{outcome(phaseIssue, reasonCLIFailed, issuanceUncertain), ImportKeyChangeFailed, true},
		{outcome(orchPhasePreflight, orchReasonMismatch, issuanceReady), ImportKeyChangeFailed, true},
		{outcome(orchPhasePublish, reasonOSError, issuanceReady), ImportKeyChangeFailed, true},
		{outcome(phaseRead, reasonOSError, issuanceReady), ImportKeyChangeFailed, true},
		{outcome(orchPhasePostCheck, orchReasonPostCheck, issuanceReady), ImportKeyChangeFailed, true},
	} {
		if code, ok := ImportRefusalCode(tc.err); code != tc.code || ok != tc.ok {
			t.Errorf("%v: %q, %v, want %q, %v", tc.err, code, ok, tc.code, tc.ok)
		}
	}
}

// chirpstackUpstreamSQL is up.sql of the 14 folders in migrations_sqlite of
// ChirpStack 4.20.2 (MIT license, Orne Brocaar), each after its Diesel version. The first
// five are those of 4.12.1. The insert of the default admin user is left out.
const chirpstackUpstreamSQL = `
--! 00000000000000
-- user
create table "user" (
    id text not null primary key,
    external_id text null,
    created_at datetime not null,
    updated_at datetime not null,
    is_admin boolean not null,
    is_active boolean not null,
    email text not null,
    email_verified boolean not null,
    password_hash varchar(200) not null,
    note text not null
);
create unique index idx_user_email on "user"(email);
create unique index idx_user_external_id on "user"(external_id);
-- tenant
create table tenant (
    id text not null primary key,
    created_at datetime not null,
    updated_at datetime not null,
    name varchar(100) not null,
    description text not null,
    can_have_gateways boolean not null,
    max_device_count integer not null,
    max_gateway_count integer not null,
    private_gateways_up boolean not null,
    private_gateways_down boolean not null default FALSE,
    tags text not null default '{}'
);
-- sqlite has advanced text search with https://www.sqlite.org/fts5.html
-- but looks like it is for a full table and not specific per column, to investigate
create index idx_tenant_name_trgm on "tenant"(name);
insert into "tenant" (
    id,
    created_at,
    updated_at,
    name,
    description,
    can_have_gateways,
    max_device_count,
    max_gateway_count,
    private_gateways_up
) values (
    '52f14cd4-c6f1-4fbd-8f87-4025e1d49242',
    datetime('now'),
    datetime('now'),
    'ChirpStack',
    '',
    TRUE,
    0,
    0,
    FALSE
);
-- tenant user
create table tenant_user (
    tenant_id text not null references tenant on delete cascade,
    user_id text not null references "user" on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    is_admin boolean not null,
    is_device_admin boolean not null,
    is_gateway_admin boolean not null,
    primary key (tenant_id, user_id)
);
create index idx_tenant_user_user_id on tenant_user (user_id);
-- gateway
create table gateway (
    gateway_id blob not null primary key,
    tenant_id text not null references tenant on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    last_seen_at datetime,
    name varchar(100) not null,
    description text not null,
    latitude double precision not null,
    longitude double precision not null,
    altitude real not null,
    stats_interval_secs integer not null,
    tls_certificate blob,
    tags text not null,
    properties text not null
);
create index idx_gateway_tenant_id on gateway (tenant_id);
create index idx_gateway_name_trgm on gateway (name);
create index idx_gateway_id_trgm on gateway (hex(gateway_id));
create index idx_gateway_tags on gateway (tags);
-- application
create table application (
    id text not null primary key,
    tenant_id text not null references tenant on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    name varchar(100) not null,
    description text not null,
    mqtt_tls_cert blob,
    tags text not null default '{}'
);
create index idx_application_tenant_id on application (tenant_id);
create index idx_application_name_trgm on application (name);
-- application integration
create table application_integration (
    application_id text not null references application on delete cascade,
    kind varchar(20) not null,
    created_at datetime not null,
    updated_at datetime not null,
    configuration text not null,
    primary key (application_id, kind)
);
-- api-key
create table api_key (
    id text not null primary key,
    created_at datetime not null,
    name varchar(100) not null,
    is_admin boolean not null,
    tenant_id text null references tenant on delete cascade
);
create index idx_api_key_tenant_id on api_key (tenant_id);
-- device-profile
create table device_profile (
    id text not null primary key,
    tenant_id text not null references tenant on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    name varchar(100) not null,
    region varchar(10) not null,
    mac_version varchar(10) not null,
    reg_params_revision varchar(20) not null,
    adr_algorithm_id varchar(100) not null,
    payload_codec_runtime varchar(20) not null,
    uplink_interval integer not null,
    device_status_req_interval integer not null,
    supports_otaa boolean not null,
    supports_class_b boolean not null,
    supports_class_c boolean not null,
    class_b_timeout integer not null,
    class_b_ping_slot_nb_k integer not null,
    class_b_ping_slot_dr smallint not null,
    class_b_ping_slot_freq bigint not null,
    class_c_timeout integer not null,
    abp_rx1_delay smallint not null,
    abp_rx1_dr_offset smallint not null,
    abp_rx2_dr smallint not null,
    abp_rx2_freq bigint not null,
    tags text not null,
    payload_codec_script text not null default '',
    flush_queue_on_activate boolean not null default FALSE,
    description text not null default '',
    measurements text not null default '{}',
    auto_detect_measurements boolean not null default TRUE,
    region_config_id varchar(100) null,
    is_relay boolean not null default FALSE,
    is_relay_ed boolean not null default FALSE,
    relay_ed_relay_only boolean not null default FALSE,
    relay_enabled boolean not null default FALSE,
    relay_cad_periodicity smallint not null default 0,
    relay_default_channel_index smallint not null default 0,
    relay_second_channel_freq bigint not null default 0,
    relay_second_channel_dr smallint not null default 0,
    relay_second_channel_ack_offset smallint not null default 0,
    relay_ed_activation_mode smallint not null default 0,
    relay_ed_smart_enable_level smallint not null default 0,
    relay_ed_back_off smallint not null default 0,
    relay_ed_uplink_limit_bucket_size smallint not null default 0,
    relay_ed_uplink_limit_reload_rate smallint not null default 0,
    relay_join_req_limit_reload_rate smallint not null default 0,
    relay_notify_limit_reload_rate smallint not null default 0,
    relay_global_uplink_limit_reload_rate smallint not null default 0,
    relay_overall_limit_reload_rate smallint not null default 0,
    relay_join_req_limit_bucket_size smallint not null default 0,
    relay_notify_limit_bucket_size smallint not null default 0,
    relay_global_uplink_limit_bucket_size smallint not null default 0,
    relay_overall_limit_bucket_size smallint not null default 0,
    allow_roaming boolean not null default TRUE,
    rx1_delay smallint not null default 0
);
create index idx_device_profile_tenant_id on device_profile (tenant_id);
create index idx_device_profile_name_trgm on device_profile (name);
create index idx_device_profile_tags on device_profile (tags);
-- device
create table device (
    dev_eui blob not null primary key,
    application_id text not null references application on delete cascade,
    device_profile_id text not null references device_profile on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    last_seen_at datetime,
    scheduler_run_after datetime,
    name varchar(100) not null,
    description text not null,
    external_power_source boolean not null,
    battery_level numeric(5, 2),
    margin int,
    dr smallint,
    latitude double precision,
    longitude double precision,
    altitude real,
    dev_addr blob,
    enabled_class char(1) not null,
    skip_fcnt_check boolean not null,
    is_disabled boolean not null,
    tags text not null,
    variables text not null,
    join_eui blob not null default x'00000000',
    secondary_dev_addr blob,
    device_session blob
);
create index idx_device_application_id on device (application_id);
create index idx_device_device_profile_id on device (device_profile_id);
create index idx_device_name_trgm on device (name);
create index idx_device_dev_eui_trgm on device (hex(dev_eui));
create index idx_device_dev_addr_trgm on device (hex(dev_addr));
create index idx_device_tags on device (tags);
create table device_keys (
    dev_eui blob not null primary key references device on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    nwk_key blob not null,
    app_key blob not null,
    dev_nonces text not null,
    join_nonce int not null
);
create table device_queue_item (
    id text not null primary key,
    dev_eui blob references device on delete cascade not null,
    created_at datetime not null,
    f_port smallint not null,
    confirmed boolean not null,
    data blob not null,
    is_pending boolean not null,
    f_cnt_down bigint null,
    timeout_after datetime,
    is_encrypted boolean default FALSE not null
);
create index idx_device_queue_item_dev_eui on device_queue_item (dev_eui);
create index idx_device_queue_item_created_at on device_queue_item (created_at);
create index idx_device_queue_item_timeout_after on device_queue_item (timeout_after);
-- multicast groups
create table multicast_group (
    id text not null primary key,
    application_id text not null references application on delete cascade,
    created_at datetime not null,
    updated_at datetime not null,
    name varchar(100) not null,
    region varchar(10) not null,
    mc_addr blob not null,
    mc_nwk_s_key blob not null,
    mc_app_s_key blob not null,
    f_cnt bigint not null,
    group_type char(1) not null,
    dr smallint not null,
    frequency bigint not null,
    class_b_ping_slot_nb_k smallint not null,
    class_c_scheduling_type varchar(20) not null default 'delay'
);
create index idx_multicast_group_application_id on multicast_group (application_id);
create index idx_multicast_group_name_trgm on multicast_group (name);
create table multicast_group_device (
    multicast_group_id text not null references multicast_group on delete cascade,
    dev_eui blob not null references device on delete cascade,
    created_at datetime not null,
    primary key (multicast_group_id, dev_eui)
);
create table multicast_group_queue_item (
    id text not null primary key,
    created_at datetime not null,
    scheduler_run_after datetime not null,
    multicast_group_id text not null references multicast_group on delete cascade,
    gateway_id blob not null references gateway on delete cascade,
    f_cnt bigint not null,
    f_port smallint not null,
    data blob not null,
    emit_at_time_since_gps_epoch bigint
);
create index idx_multicast_group_queue_item_multicast_group_id on multicast_group_queue_item (multicast_group_id);
create index idx_multicast_group_queue_item_scheduler_run_after on multicast_group_queue_item (scheduler_run_after);
create table device_profile_template (
    id text not null primary key,
    created_at datetime not null,
    updated_at datetime not null,
    name varchar(100) not null,
    description text not null,
    vendor varchar(100) not null,
    firmware varchar(100) not null,
    region varchar(10) not null,
    mac_version varchar(10) not null,
    reg_params_revision varchar(20) not null,
    adr_algorithm_id varchar(100) not null,
    payload_codec_runtime varchar(20) not null,
    payload_codec_script text not null,
    uplink_interval integer not null,
    device_status_req_interval integer not null,
    flush_queue_on_activate boolean not null,
    supports_otaa boolean not null,
    supports_class_b boolean not null,
    supports_class_c boolean not null,
    class_b_timeout integer not null,
    class_b_ping_slot_nb_k integer not null,
    class_b_ping_slot_dr smallint not null,
    class_b_ping_slot_freq bigint not null,
    class_c_timeout integer not null,
    abp_rx1_delay smallint not null,
    abp_rx1_dr_offset smallint not null,
    abp_rx2_dr smallint not null,
    abp_rx2_freq bigint not null,
    tags text not null,
    measurements text not null default '{}',
    auto_detect_measurements boolean not null default TRUE
);
create table multicast_group_gateway (
    multicast_group_id text not null references multicast_group on delete cascade,
    gateway_id blob not null references gateway on delete cascade,
    created_at datetime not null,
    primary key (multicast_group_id, gateway_id)
);
create table relay_device (
    relay_dev_eui blob not null references device on delete cascade,
    dev_eui blob not null references device on delete cascade,
    created_at datetime not null,
    primary key (relay_dev_eui, dev_eui)
);
create index idx_tenant_tags on tenant (tags);
create index idx_application_tags on application (tags);
create index idx_device_dev_addr on device (dev_addr);
create index idx_device_secondary_dev_addr on device (secondary_dev_addr);
-- relay gateway
create table relay_gateway (
  tenant_id text not null references tenant on delete cascade,
  relay_id blob not null,
  created_at datetime not null,
  updated_at datetime not null,
  last_seen_at datetime,
  name varchar(100) not null,
  description text not null,
  stats_interval_secs integer not null,
  region_config_id varchar(100) not null,
  primary key (tenant_id, relay_id)
);
--! 20240917104125
alter table multicast_group_queue_item
  add column expires_at datetime null;
alter table device_queue_item
  add column expires_at datetime null;
--! 20241112161305
update device_keys set dev_nonces = '{}';
--! 20250113163304
alter table device_profile add column abp_params text null;
alter table device_profile add column class_b_params text null;
alter table device_profile add column class_c_params text null;
alter table device_profile add column relay_params text null;
alter table device_profile add column app_layer_params text not null default '{}';
update device_profile
  set abp_params = json_object(
    'rx1_delay', abp_rx1_delay,
    'rx1_dr_offset', abp_rx1_dr_offset,
    'rx2_dr', abp_rx2_dr,
    'rx2_freq', abp_rx2_freq)
  where supports_otaa = false;
update device_profile
  set class_b_params = json_object(
    'timeout', class_b_timeout,
    'ping_slot_nb_k', class_b_ping_slot_nb_k,
    'ping_slot_dr', class_b_ping_slot_dr,
    'ping_slot_freq', class_b_ping_slot_freq)
  where supports_class_b = true;
update device_profile
  set class_c_params = json_object(
    'timeout', class_c_timeout)
  where supports_class_c = true;
update device_profile
  set relay_params = json_object(
    'is_relay', is_relay,
    'is_relay_ed', is_relay_ed,
    'ed_relay_only', relay_ed_relay_only,
    'relay_enabled', relay_enabled,
    'relay_cad_periodicity', relay_cad_periodicity,
    'default_channel_index', relay_default_channel_index,
    'second_channel_freq', relay_second_channel_freq,
    'second_channel_dr', relay_second_channel_dr,
    'second_channel_ack_offset', relay_second_channel_ack_offset,
    'ed_activation_mode', relay_ed_activation_mode,
    'ed_smart_enable_level', relay_ed_smart_enable_level,
    'ed_back_off', relay_ed_back_off,
    'ed_uplink_limit_bucket_size', relay_ed_uplink_limit_bucket_size,
    'ed_uplink_limit_reload_rate', relay_ed_uplink_limit_reload_rate,
    'relay_join_req_limit_reload_rate', relay_join_req_limit_reload_rate,
    'relay_notify_limit_reload_rate', relay_notify_limit_reload_rate,
    'relay_global_uplink_limit_reload_rate', relay_global_uplink_limit_reload_rate,
    'relay_overall_limit_reload_rate', relay_overall_limit_reload_rate,
    'relay_join_req_limit_bucket_size', relay_join_req_limit_bucket_size,
    'relay_notify_limit_bucket_size', relay_notify_limit_bucket_size,
    'relay_global_uplink_limit_bucket_size', relay_global_uplink_limit_bucket_size,
    'relay_overall_limit_bucket_size', relay_overall_limit_bucket_size)
  where is_relay = true or is_relay_ed is true;
alter table device_profile drop column abp_rx1_delay;
alter table device_profile drop column abp_rx1_dr_offset;
alter table device_profile drop column abp_rx2_dr;
alter table device_profile drop column abp_rx2_freq;
alter table device_profile drop column class_b_timeout;
alter table device_profile drop column class_b_ping_slot_nb_k;
alter table device_profile drop column class_b_ping_slot_dr;
alter table device_profile drop column class_b_ping_slot_freq;
alter table device_profile drop column class_c_timeout;
alter table device_profile drop column is_relay;
alter table device_profile drop column is_relay_ed;
alter table device_profile drop column relay_ed_relay_only;
alter table device_profile drop column relay_enabled;
alter table device_profile drop column relay_cad_periodicity;
alter table device_profile drop column relay_default_channel_index;
alter table device_profile drop column relay_second_channel_freq;
alter table device_profile drop column relay_second_channel_dr;
alter table device_profile drop column relay_second_channel_ack_offset;
alter table device_profile drop column relay_ed_activation_mode;
alter table device_profile drop column relay_ed_smart_enable_level;
alter table device_profile drop column relay_ed_back_off;
alter table device_profile drop column relay_ed_uplink_limit_bucket_size;
alter table device_profile drop column relay_ed_uplink_limit_reload_rate;
alter table device_profile drop column relay_join_req_limit_reload_rate;
alter table device_profile drop column relay_notify_limit_reload_rate;
alter table device_profile drop column relay_global_uplink_limit_reload_rate;
alter table device_profile drop column relay_overall_limit_reload_rate;
alter table device_profile drop column relay_join_req_limit_bucket_size;
alter table device_profile drop column relay_notify_limit_bucket_size;
alter table device_profile drop column relay_global_uplink_limit_bucket_size;
alter table device_profile drop column relay_overall_limit_bucket_size;
--! 20250127100007
create table fuota_deployment (
    id text not null primary key,
    created_at datetime not null,
    updated_at datetime not null,
    started_at datetime null,
    completed_at datetime null,
    name varchar(100) not null,
    application_id text not null references application on delete cascade,
    device_profile_id text not null references device_profile on delete cascade,
    multicast_addr blob not null,
    multicast_key blob not null,
    multicast_group_type char(1) not null,
    multicast_class_c_scheduling_type varchar(20) not null,
    multicast_dr smallint not null,
    multicast_class_b_ping_slot_nb_k smallint not null,
    multicast_frequency bigint not null,
    multicast_timeout smallint not null,
    multicast_session_start datetime null,
    multicast_session_end datetime null,
    unicast_max_retry_count smallint not null,
    fragmentation_fragment_size smallint not null,
    fragmentation_redundancy_percentage smallint not null,
    fragmentation_session_index smallint not null,
    fragmentation_matrix smallint not null,
    fragmentation_block_ack_delay smallint not null,
    fragmentation_descriptor blob not null,
    request_fragmentation_session_status varchar(20) not null,
    payload blob not null,
    on_complete_set_device_tags text not null
);
create table fuota_deployment_device (
    fuota_deployment_id text not null references fuota_deployment on delete cascade,
    dev_eui blob not null references device on delete cascade,
    created_at datetime not null,
    completed_at datetime null,
    mc_group_setup_completed_at datetime null,
    mc_session_completed_at datetime null,
    frag_session_setup_completed_at datetime null,
    frag_status_completed_at datetime null,
    error_msg text not null,
    primary key (fuota_deployment_id, dev_eui)
);
create table fuota_deployment_gateway (
    fuota_deployment_id text not null references fuota_deployment on delete cascade,
    gateway_id blob not null references gateway on delete cascade,
    created_at datetime not null,
    primary key (fuota_deployment_id, gateway_id)
);
create table fuota_deployment_job (
    fuota_deployment_id text not null references fuota_deployment on delete cascade,
    job varchar(20) not null,
    created_at datetime not null,
    completed_at datetime null,
    max_retry_count smallint not null,
    attempt_count smallint not null,
    scheduler_run_after datetime not null,
    warning_msg text not null,
    error_msg text not null,
    primary key (fuota_deployment_id, job)
);
create index idx_fuota_deployment_job_completed_at on fuota_deployment_job(completed_at);
create index idx_fuota_deployment_job_scheduler_run_after on fuota_deployment_job(scheduler_run_after);
alter table device_keys
    add column gen_app_key blob not null default x'00000000000000000000000000000000';
alter table device
    add column app_layer_params text not null default '{}';
--! 20250605110620
alter table device_profile_template
    rename column class_b_ping_slot_nb_k to class_b_ping_slot_periodicity;
alter table multicast_group
    rename column class_b_ping_slot_nb_k to class_b_ping_slot_periodicity;
alter table fuota_deployment
    rename column multicast_class_b_ping_slot_nb_k to multicast_class_b_ping_slot_periodicity;
--! 20250804085827
delete from
    application_integration
where
    kind = 'LoraCloud';
--! 20251003080542
alter table device
    add column f_cnt_up bigint not null default 0;
--! 202512081354280000
create table device_profile_vendor (
  id text not null primary key,
  created_at datetime not null,
  updated_at datetime not null,
  name text not null,
  vendor_id integer not null,
  ouis text not null,
  metadata text not null
);
create index idx_device_profile_vendor_name_trgm on device_profile_vendor (name);
create index idx_device_profile_vendor_ouis on device_profile_vendor (ouis);
create index idx_device_profile_vendor_vendor_id on device_profile_vendor (vendor_id);
create table device_profile_device (
  id text not null primary key,
  vendor_id text not null references device_profile_vendor on delete cascade,
  created_at datetime not null,
  updated_at datetime not null,
  name varchar(100) not null,
  description text not null,
  metadata text not null
);
create index idx_device_profile_device_vendor_id on device_profile_device (vendor_id);
create index idx_device_profile_device_name_trgm on device_profile_device (name);
-- We can not alter the tenant_id column to drop the 'not null'.
-- Therefore, we create a new table where tenant_id is nullable and then copy
-- over the data.
create table device_profile_new (
  id text not null primary key,
  tenant_id text null references tenant on delete cascade,
  created_at datetime not null,
  updated_at datetime not null,
  name varchar(100) not null,
  region varchar(10) not null,
  mac_version varchar(10) not null,
  reg_params_revision varchar(20) not null,
  adr_algorithm_id varchar(100) not null,
  payload_codec_runtime varchar(20) not null,
  uplink_interval integer not null,
  device_status_req_interval integer not null,
  supports_otaa boolean not null,
  supports_class_b boolean not null,
  supports_class_c boolean not null,
  tags text not null,
  payload_codec_script text not null,
  flush_queue_on_activate boolean not null,
  description text not null,
  measurements text not null,
  auto_detect_measurements boolean not null,
  region_config_id varchar(100) null,
  allow_roaming boolean not null,
  rx1_delay smallint not null,
  abp_params text null,
  class_b_params text null,
  class_c_params text null,
  relay_params text null,
  app_layer_params text not null
);
insert into device_profile_new select * from device_profile;
drop table device_profile;
alter table device_profile_new rename to device_profile;
alter table device_profile
  add column device_id text null references device_profile_device on delete cascade;
alter table device_profile
  add column firmware_version varchar(20) not null default '';
alter table device_profile
  add column vendor_profile_id integer not null default 0;
create index idx_device_profile_device_id on device_profile (device_id);
--! 202512121051180000
alter table device_profile
  add column supported_uplink_data_rates text not null default '[]';
--! 202602181102510000
alter table api_key
  add column is_read_only boolean not null default false;
--! 202605210908520000
alter table tenant
  add column dev_addr_prefixes text not null default '[]';
--! 202606150940020000
alter table gateway
  add column downlink_priority smallint not null default 10;
--! 202606301506410000
create table tenant_user_application (
  user_id text not null references "user" on delete cascade,
  application_id text not null references application on delete cascade,
  created_at datetime not null,
  is_read_only boolean not null,
  primary key (user_id, application_id)
);
create table tenant_user_device_profile (
  user_id text not null references "user" on delete cascade,
  device_profile_id text not null references device_profile on delete cascade,
  created_at datetime not null,
  primary key (user_id, device_profile_id)
);
`
