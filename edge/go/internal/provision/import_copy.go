//go:build linux

package provision

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"osi-edge/internal/jsvalue"
	"osi-edge/internal/store"
)

// The checks of a key-only import that run before a key can be created: the
// saved ids, the acknowledged LoraCloud rows, and an independent proof that
// ChirpStack 4.20.2 migrated the copied database completely. ChirpStack
// discards the result of its own migration run (4.20.2,
// src/storage/mod.rs:229-259) and keeps serving a half-migrated database, so
// an answering API proves nothing.

const importManifestMax = 1 << 20

// CheckImportStarted requires the "started" state of an import: both holds,
// and the manifest under dir only by its name manifest.started.
func CheckImportStarted(importHold, recoveryHold, dir string) error {
	for path, want := range map[string]bool{
		importHold: true, recoveryHold: true, filepath.Join(dir, "manifest.started"): true,
		filepath.Join(dir, "manifest"): false, filepath.Join(dir, "manifest.checked"): false,
	} {
		info, err := os.Lstat(path)
		switch {
		case err == nil && want && info.Mode().IsRegular():
		case errors.Is(err, fs.ErrNotExist) && !want:
		default:
			return importRefusal(ImportHoldStateInvalid, "the import is not in the started state")
		}
	}
	return nil
}

// ImportTenantReader names the one tenant of the three saved applications,
// read from the unmigrated 0.9 copy. It must not ask the running ChirpStack.
type ImportTenantReader func(ctx context.Context, apps ExpectedApplicationSlots) (string, error)

// ReadImportIdentity reads the thirteen saved ids from UCI once, requires them
// and the endpoint to equal the copied credential file (ids_missing), and only
// then asks tenant for the common tenant (tenant_mismatch).
//
// The comparison only decides the reported code. RunImportKeyOnly repeats it
// on the file it pins, with the owner and mode checks, before any key exists.
func ReadImportIdentity(ctx context.Context, uci FreshUCI, endpoint, envPath string, tenant ImportTenantReader) (ExpectedImportIdentity, error) {
	refuse := func(code string, err error) (ExpectedImportIdentity, error) {
		return ExpectedImportIdentity{}, importStepError(ctx, code, err)
	}
	if uci.Read == nil {
		return refuse(ImportInternalError, errLocalUCI)
	}
	values, err := uci.Read(ctx, append([]string(nil), freshUCIKeys[:]...))
	if err != nil {
		return refuse(ImportInternalError, err)
	}
	for _, key := range freshUCIKeys {
		if !freshUUID(values[key]) {
			return refuse(ImportIDsMissing, errors.New("provision: a saved id is missing"))
		}
	}
	data, err := readImportFile(envPath, credentialMaxEnv)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse(ImportIDsMissing, err)
	}
	if err != nil {
		return refuse(ImportInternalError, err)
	}
	env, reason := parseCredentialEnv(data, nil)
	if reason != "" {
		return refuse(ImportInternalError, errors.New("provision: "+reason))
	}
	// credentialOwnedKeys is the endpoint, the key, then the ids in UCI order.
	same := env.owned[credentialKeyAPIURL].Value == endpoint
	for i, key := range freshUCIKeys {
		same = same && env.owned[credentialOwnedKeys[i+2]].Value == values[key]
	}
	if !same {
		return refuse(ImportIDsMissing, errors.New("provision: the saved ids differ between UCI and the credential file"))
	}
	if tenant == nil {
		return refuse(ImportTenantMismatch, errImportTenant)
	}
	owner, err := tenant(ctx, ExpectedApplicationSlots{
		Sensors: values[freshUCIKeys[0]], Actuators: values[freshUCIKeys[1]], FieldTester: values[freshUCIKeys[2]],
	})
	if err != nil {
		return refuse(ImportTenantMismatch, err)
	}
	saved := FreshUCI{Read: func(context.Context, []string) (map[string]string, error) { return values, nil }}
	expected, err := ImportIdentityFromUCI(ctx, saved, func(context.Context, string) (string, error) { return owner, nil })
	if err != nil {
		return refuse(ImportTenantMismatch, err)
	}
	return expected, nil
}

func readImportFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("provision: not a regular file of an accepted size")
	}
	return os.ReadFile(path)
}

// ReadImportLoraCloudAcknowledged reads loraCloudAcknowledged from the
// manifest at path. check-copy has already read the same bytes strictly, so
// only this field is looked at here.
func ReadImportLoraCloudAcknowledged(path string) ([]string, error) {
	data, err := readImportFile(path, importManifestMax)
	if err != nil {
		return nil, &ImportRefusalError{Code: ImportInternalError, Err: err}
	}
	var manifest map[string]json.RawMessage
	var acknowledged []string
	if json.Unmarshal(data, &manifest) != nil || json.Unmarshal(manifest["loraCloudAcknowledged"], &acknowledged) != nil || acknowledged == nil {
		return nil, importRefusal(ImportInternalError, "the manifest has no loraCloudAcknowledged list")
	}
	return acknowledged, nil
}

// CheckImportLoraCloud requires the LoraCloud rows of the unmigrated copy to
// be exactly the acknowledged applications: lower-case UUIDs, sorted, none
// twice. The migration to 4.20.2 deletes these rows for good.
func CheckImportLoraCloud(ctx context.Context, copyPath string, acknowledged []string) error {
	for i, id := range acknowledged {
		if !freshUUID(id) || id != jsvalue.Lower(id) || (i > 0 && acknowledged[i-1] >= id) {
			return importRefusal(ImportLoraCloudUnacknowledged, "the acknowledged list is not a sorted set of ids")
		}
	}
	err := store.WithReadOnlySnapshot(ctx, copyPath, func(ctx context.Context, tx *sql.Tx) error {
		found, err := ImportLoraCloudApplications(ctx, tx)
		if err != nil {
			return err
		}
		if !slices.Equal(found, acknowledged) {
			return importRefusal(ImportLoraCloudUnacknowledged, "the LoraCloud rows are not the acknowledged set")
		}
		return nil
	})
	return importStepError(ctx, ImportInternalError, err)
}

// CheckImportMigration proves the migration of the live ChirpStack database at
// livePath against the unmigrated copy. The live database is read in one
// transaction with mode=ro and query_only while ChirpStack runs. Any
// difference, and any failure to read either side, is migration_failed.
func CheckImportMigration(ctx context.Context, livePath, copyPath string, acknowledged []string) error {
	err := store.WithReadOnlySnapshot(ctx, copyPath, func(ctx context.Context, old *sql.Tx) error {
		return withLiveChirpStack(ctx, livePath, func(live *sql.Tx) error {
			return compareMigration(ctx, old, live, acknowledged)
		})
	})
	return importStepError(ctx, ImportMigrationFailed, err)
}

func withLiveChirpStack(ctx context.Context, path string, fn func(*sql.Tx) error) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: absolute, RawQuery: url.Values{
		"mode": {"ro"}, "_pragma": {"query_only(ON)", "busy_timeout(5000)"},
	}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

func compareMigration(ctx context.Context, old, live *sql.Tx, acknowledged []string) error {
	const versions = "SELECT version FROM __diesel_schema_migrations ORDER BY version"
	for _, side := range []struct {
		tx   *sql.Tx
		want []string
	}{
		// A copy that is not at 4.12.1 cannot show what the migration kept.
		{old, chirpstackMigrations[:chirpstackCopiedMigrations]},
		{live, chirpstackMigrations[:]},
	} {
		got, err := importStrings(ctx, side.tx, versions)
		if err != nil {
			return err
		}
		if !slices.Equal(got, side.want) {
			return migrationDifference("the migration list differs")
		}
	}
	integrity, err := importStrings(ctx, live, "PRAGMA integrity_check(1)")
	if err != nil {
		return err
	}
	if !slices.Equal(integrity, []string{"ok"}) {
		return migrationDifference("integrity_check failed")
	}
	if err := compareChirpStackSchema(ctx, live); err != nil {
		return err
	}
	if err := checkForeignKeys(ctx, live); err != nil {
		return err
	}
	for _, table := range migratedTables {
		if err := table.compare(ctx, old, live, acknowledged); err != nil {
			return err
		}
	}
	// 4.20.2 fills the counter from the old session on the first uplink.
	return importCount(ctx, live, ImportMigrationFailed, "a device has a counter before any uplink",
		"SELECT COUNT(*) FROM device WHERE f_cnt_up IS NOT 0")
}

func migrationDifference(finding string) error {
	return importRefusal(ImportMigrationFailed, finding)
}

func checkForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return migrationDifference("foreign_key_check found a row")
	}
	return rows.Err()
}

// compareChirpStackSchema compares every table's columns and every index with
// the clean 4.20.2 database, and refuses a view or a trigger. Tables are
// compared by columns, not by CREATE text: Diesel's own table is written
// differently by different Diesel versions, and SQLite rewrites the text of
// an altered table.
func compareChirpStackSchema(ctx context.Context, tx *sql.Tx) error {
	columns, err := importStrings(ctx, tx, `SELECT m.name || ': ' || x.name || ' ' || x.type
		|| iif(x."notnull", ' not null', '') || iif(x.pk, ' pk' || x.pk, '') || iif(x.hidden, ' hidden', '')
		FROM sqlite_schema m, pragma_table_xinfo(m.name) x
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY m.name, x.cid`)
	if err != nil {
		return err
	}
	var want []string
	for line := range strings.SplitSeq(strings.TrimSpace(chirpstackTables), "\n") {
		table, list, _ := strings.Cut(line, ": ")
		for column := range strings.SplitSeq(list, "; ") {
			want = append(want, table+": "+column)
		}
	}
	// SQLite versions differ in the case they report a standard type in.
	if !slices.EqualFunc(columns, want, func(got, want string) bool {
		return jsvalue.Lower(got) == jsvalue.Lower(want)
	}) {
		return migrationDifference("the tables differ from a clean 4.20.2 database")
	}
	others, err := importStrings(ctx, tx, `SELECT coalesce(sql, name) FROM sqlite_schema
		WHERE type <> 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return err
	}
	compact := strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "", `"`, "")
	if !slices.EqualFunc(others, strings.Split(strings.TrimSpace(chirpstackIndexes), "\n"), func(got, want string) bool {
		return jsvalue.Lower(compact.Replace(got)) == jsvalue.Lower(compact.Replace(want))
	}) {
		return migrationDifference("the indexes differ from a clean 4.20.2 database")
	}
	return nil
}

// migratedTable says what the migration must keep of one table. Every old row
// must still be there by its key. The listed columns, or all old columns, must
// hold the old value, and a closed table may not have a new row.
type migratedTable struct {
	name    string
	key     []string
	columns []string
	all     bool
	closed  bool
}

var migratedTables = []migratedTable{
	{name: "tenant", key: []string{"id"}},
	{name: "application", key: []string{"id"}},
	{name: "application_integration", key: []string{"application_id", "kind"}},
	// 2025-12-08-135428-0000_refactor_device_profiles rebuilds this table.
	{name: "device_profile", key: []string{"id"}, all: true},
	{name: "device", key: []string{"dev_eui"}, columns: []string{"dev_addr", "device_session"}, closed: true},
	{name: "device_keys", key: []string{"dev_eui"}, all: true, closed: true},
	{name: "device_queue_item", key: []string{"id"}, all: true, closed: true},
}

func (t migratedTable) compare(ctx context.Context, old, live *sql.Tx, acknowledged []string) error {
	columns := t.columns
	if t.all {
		var err error
		if columns, err = importStrings(ctx, old, "SELECT name FROM pragma_table_info(?) ORDER BY cid", t.name); err != nil {
			return err
		}
	}
	before, err := t.rows(ctx, old, columns)
	if err != nil {
		return err
	}
	after, err := t.rows(ctx, live, columns)
	if err != nil {
		return err
	}
	if t.name == "application_integration" {
		for _, app := range acknowledged {
			delete(before, exactText(app)+","+exactText("LoraCloud"))
		}
	}
	for key, want := range before {
		got, ok := after[key]
		if !ok {
			return migrationDifference("a row is missing in " + t.name)
		}
		if got != want {
			return migrationDifference("a value changed in " + t.name)
		}
	}
	if t.closed && len(after) != len(before) {
		return migrationDifference("a row was added in " + t.name)
	}
	return nil
}

// rows maps each row's key to its column values. Both are exact: the storage
// class and every byte, and nothing passes through a Go type.
func (t migratedTable) rows(ctx context.Context, tx *sql.Tx, columns []string) (map[string]string, error) {
	exact := func(names []string) string {
		if len(names) == 0 {
			return "''"
		}
		parts := make([]string, len(names))
		for i, name := range names {
			parts[i] = fmt.Sprintf(`CASE typeof("%[1]s") WHEN 'text' THEN 'T' || hex("%[1]s") ELSE quote("%[1]s") END`, name)
		}
		return strings.Join(parts, " || ',' || ")
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+exact(t.key)+", "+exact(columns)+` FROM "`+t.name+`"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

// exactText is how rows writes a text value.
func exactText(v string) string { return fmt.Sprintf("T%X", v) }

// chirpstackMigrations are the values of __diesel_schema_migrations.version in
// a database that ChirpStack 4.20.2 created itself. Diesel stores the folder
// name up to the first underscore without its hyphens, so the "-0000" of the
// newer folders is part of the value. 0.9 ships 4.12.1, which has the first
// chirpstackCopiedMigrations of them.
var chirpstackMigrations = [...]string{
	"00000000000000",
	"20240917104125",
	"20241112161305",
	"20250113163304",
	"20250127100007",
	"20250605110620",
	"20250804085827",
	"20251003080542",
	"202512081354280000",
	"202512121051180000",
	"202602181102510000",
	"202605210908520000",
	"202606150940020000",
	"202606301506410000",
}

const chirpstackCopiedMigrations = 5

// chirpstackTables and chirpstackIndexes are the schema of the same clean
// 4.20.2 database, sorted by name: one line per table with its columns in
// order, and one line per index.
const chirpstackTables = `
__diesel_schema_migrations: version varchar(50) not null pk1; run_on timestamp not null
api_key: id text not null pk1; created_at datetime not null; name varchar(100) not null; is_admin boolean not null; tenant_id text; is_read_only boolean not null
application: id text not null pk1; tenant_id text not null; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; description text not null; mqtt_tls_cert blob; tags text not null
application_integration: application_id text not null pk1; kind varchar(20) not null pk2; created_at datetime not null; updated_at datetime not null; configuration text not null
device: dev_eui blob not null pk1; application_id text not null; device_profile_id text not null; created_at datetime not null; updated_at datetime not null; last_seen_at datetime; scheduler_run_after datetime; name varchar(100) not null; description text not null; external_power_source boolean not null; battery_level numeric(5, 2); margin int; dr smallint; latitude double precision; longitude double precision; altitude real; dev_addr blob; enabled_class char(1) not null; skip_fcnt_check boolean not null; is_disabled boolean not null; tags text not null; variables text not null; join_eui blob not null; secondary_dev_addr blob; device_session blob; app_layer_params text not null; f_cnt_up bigint not null
device_keys: dev_eui blob not null pk1; created_at datetime not null; updated_at datetime not null; nwk_key blob not null; app_key blob not null; dev_nonces text not null; join_nonce int not null; gen_app_key blob not null
device_profile: id text not null pk1; tenant_id text; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; region varchar(10) not null; mac_version varchar(10) not null; reg_params_revision varchar(20) not null; adr_algorithm_id varchar(100) not null; payload_codec_runtime varchar(20) not null; uplink_interval integer not null; device_status_req_interval integer not null; supports_otaa boolean not null; supports_class_b boolean not null; supports_class_c boolean not null; tags text not null; payload_codec_script text not null; flush_queue_on_activate boolean not null; description text not null; measurements text not null; auto_detect_measurements boolean not null; region_config_id varchar(100); allow_roaming boolean not null; rx1_delay smallint not null; abp_params text; class_b_params text; class_c_params text; relay_params text; app_layer_params text not null; device_id text; firmware_version varchar(20) not null; vendor_profile_id integer not null; supported_uplink_data_rates text not null
device_profile_device: id text not null pk1; vendor_id text not null; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; description text not null; metadata text not null
device_profile_template: id text not null pk1; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; description text not null; vendor varchar(100) not null; firmware varchar(100) not null; region varchar(10) not null; mac_version varchar(10) not null; reg_params_revision varchar(20) not null; adr_algorithm_id varchar(100) not null; payload_codec_runtime varchar(20) not null; payload_codec_script text not null; uplink_interval integer not null; device_status_req_interval integer not null; flush_queue_on_activate boolean not null; supports_otaa boolean not null; supports_class_b boolean not null; supports_class_c boolean not null; class_b_timeout integer not null; class_b_ping_slot_periodicity integer not null; class_b_ping_slot_dr smallint not null; class_b_ping_slot_freq bigint not null; class_c_timeout integer not null; abp_rx1_delay smallint not null; abp_rx1_dr_offset smallint not null; abp_rx2_dr smallint not null; abp_rx2_freq bigint not null; tags text not null; measurements text not null; auto_detect_measurements boolean not null
device_profile_vendor: id text not null pk1; created_at datetime not null; updated_at datetime not null; name text not null; vendor_id integer not null; ouis text not null; metadata text not null
device_queue_item: id text not null pk1; dev_eui blob not null; created_at datetime not null; f_port smallint not null; confirmed boolean not null; data blob not null; is_pending boolean not null; f_cnt_down bigint; timeout_after datetime; is_encrypted boolean not null; expires_at datetime
fuota_deployment: id text not null pk1; created_at datetime not null; updated_at datetime not null; started_at datetime; completed_at datetime; name varchar(100) not null; application_id text not null; device_profile_id text not null; multicast_addr blob not null; multicast_key blob not null; multicast_group_type char(1) not null; multicast_class_c_scheduling_type varchar(20) not null; multicast_dr smallint not null; multicast_class_b_ping_slot_periodicity smallint not null; multicast_frequency bigint not null; multicast_timeout smallint not null; multicast_session_start datetime; multicast_session_end datetime; unicast_max_retry_count smallint not null; fragmentation_fragment_size smallint not null; fragmentation_redundancy_percentage smallint not null; fragmentation_session_index smallint not null; fragmentation_matrix smallint not null; fragmentation_block_ack_delay smallint not null; fragmentation_descriptor blob not null; request_fragmentation_session_status varchar(20) not null; payload blob not null; on_complete_set_device_tags text not null
fuota_deployment_device: fuota_deployment_id text not null pk1; dev_eui blob not null pk2; created_at datetime not null; completed_at datetime; mc_group_setup_completed_at datetime; mc_session_completed_at datetime; frag_session_setup_completed_at datetime; frag_status_completed_at datetime; error_msg text not null
fuota_deployment_gateway: fuota_deployment_id text not null pk1; gateway_id blob not null pk2; created_at datetime not null
fuota_deployment_job: fuota_deployment_id text not null pk1; job varchar(20) not null pk2; created_at datetime not null; completed_at datetime; max_retry_count smallint not null; attempt_count smallint not null; scheduler_run_after datetime not null; warning_msg text not null; error_msg text not null
gateway: gateway_id blob not null pk1; tenant_id text not null; created_at datetime not null; updated_at datetime not null; last_seen_at datetime; name varchar(100) not null; description text not null; latitude double precision not null; longitude double precision not null; altitude real not null; stats_interval_secs integer not null; tls_certificate blob; tags text not null; properties text not null; downlink_priority smallint not null
multicast_group: id text not null pk1; application_id text not null; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; region varchar(10) not null; mc_addr blob not null; mc_nwk_s_key blob not null; mc_app_s_key blob not null; f_cnt bigint not null; group_type char(1) not null; dr smallint not null; frequency bigint not null; class_b_ping_slot_periodicity smallint not null; class_c_scheduling_type varchar(20) not null
multicast_group_device: multicast_group_id text not null pk1; dev_eui blob not null pk2; created_at datetime not null
multicast_group_gateway: multicast_group_id text not null pk1; gateway_id blob not null pk2; created_at datetime not null
multicast_group_queue_item: id text not null pk1; created_at datetime not null; scheduler_run_after datetime not null; multicast_group_id text not null; gateway_id blob not null; f_cnt bigint not null; f_port smallint not null; data blob not null; emit_at_time_since_gps_epoch bigint; expires_at datetime
relay_device: relay_dev_eui blob not null pk1; dev_eui blob not null pk2; created_at datetime not null
relay_gateway: tenant_id text not null pk1; relay_id blob not null pk2; created_at datetime not null; updated_at datetime not null; last_seen_at datetime; name varchar(100) not null; description text not null; stats_interval_secs integer not null; region_config_id varchar(100) not null
tenant: id text not null pk1; created_at datetime not null; updated_at datetime not null; name varchar(100) not null; description text not null; can_have_gateways boolean not null; max_device_count integer not null; max_gateway_count integer not null; private_gateways_up boolean not null; private_gateways_down boolean not null; tags text not null; dev_addr_prefixes text not null
tenant_user: tenant_id text not null pk1; user_id text not null pk2; created_at datetime not null; updated_at datetime not null; is_admin boolean not null; is_device_admin boolean not null; is_gateway_admin boolean not null
tenant_user_application: user_id text not null pk1; application_id text not null pk2; created_at datetime not null; is_read_only boolean not null
tenant_user_device_profile: user_id text not null pk1; device_profile_id text not null pk2; created_at datetime not null
user: id text not null pk1; external_id text; created_at datetime not null; updated_at datetime not null; is_admin boolean not null; is_active boolean not null; email text not null; email_verified boolean not null; password_hash varchar(200) not null; note text not null
`

const chirpstackIndexes = `
CREATE INDEX idx_api_key_tenant_id on api_key (tenant_id)
CREATE INDEX idx_application_name_trgm on application (name)
CREATE INDEX idx_application_tags on application (tags)
CREATE INDEX idx_application_tenant_id on application (tenant_id)
CREATE INDEX idx_device_application_id on device (application_id)
CREATE INDEX idx_device_dev_addr on device (dev_addr)
CREATE INDEX idx_device_dev_addr_trgm on device (hex(dev_addr))
CREATE INDEX idx_device_dev_eui_trgm on device (hex(dev_eui))
CREATE INDEX idx_device_device_profile_id on device (device_profile_id)
CREATE INDEX idx_device_name_trgm on device (name)
CREATE INDEX idx_device_profile_device_id on device_profile (device_id)
CREATE INDEX idx_device_profile_device_name_trgm on device_profile_device (name)
CREATE INDEX idx_device_profile_device_vendor_id on device_profile_device (vendor_id)
CREATE INDEX idx_device_profile_vendor_name_trgm on device_profile_vendor (name)
CREATE INDEX idx_device_profile_vendor_ouis on device_profile_vendor (ouis)
CREATE INDEX idx_device_profile_vendor_vendor_id on device_profile_vendor (vendor_id)
CREATE INDEX idx_device_queue_item_created_at on device_queue_item (created_at)
CREATE INDEX idx_device_queue_item_dev_eui on device_queue_item (dev_eui)
CREATE INDEX idx_device_queue_item_timeout_after on device_queue_item (timeout_after)
CREATE INDEX idx_device_secondary_dev_addr on device (secondary_dev_addr)
CREATE INDEX idx_device_tags on device (tags)
CREATE INDEX idx_fuota_deployment_job_completed_at on fuota_deployment_job(completed_at)
CREATE INDEX idx_fuota_deployment_job_scheduler_run_after on fuota_deployment_job(scheduler_run_after)
CREATE INDEX idx_gateway_id_trgm on gateway (hex(gateway_id))
CREATE INDEX idx_gateway_name_trgm on gateway (name)
CREATE INDEX idx_gateway_tags on gateway (tags)
CREATE INDEX idx_gateway_tenant_id on gateway (tenant_id)
CREATE INDEX idx_multicast_group_application_id on multicast_group (application_id)
CREATE INDEX idx_multicast_group_name_trgm on multicast_group (name)
CREATE INDEX idx_multicast_group_queue_item_multicast_group_id on multicast_group_queue_item (multicast_group_id)
CREATE INDEX idx_multicast_group_queue_item_scheduler_run_after on multicast_group_queue_item (scheduler_run_after)
CREATE INDEX idx_tenant_name_trgm on "tenant"(name)
CREATE INDEX idx_tenant_tags on tenant (tags)
CREATE INDEX idx_tenant_user_user_id on tenant_user (user_id)
CREATE UNIQUE INDEX idx_user_email on "user"(email)
CREATE UNIQUE INDEX idx_user_external_id on "user"(external_id)
`
