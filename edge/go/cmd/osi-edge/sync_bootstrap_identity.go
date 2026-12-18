package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"

	"osi-edge/internal/jsvalue"
)

var bootstrapCatalogHash = regexp.MustCompile("^[a-f0-9]{64}$")

// Journal advertises its catalog and version watermark, never entry contents.
// A missing or invalid catalog suppresses the entire optional advertisement.
func bootstrapJournal(ctx context.Context, db farmReadQueries, identity *jsvalue.Value) bool {
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN (
 'journal_catalog_state','journal_entries','journal_entry_values','journal_vocab','journal_vocab_mappings',
 'journal_plots','journal_plot_settings','journal_plot_groups','journal_plot_group_members','journal_templates','journal_layouts','journal_products')`).Scan(&tables); err != nil || tables != 12 {
		return false
	}
	var version int64
	var hash string
	if err := db.QueryRowContext(ctx, "SELECT catalog_version,catalog_hash FROM journal_catalog_state WHERE id=1").Scan(&version, &hash); err != nil || version <= 0 || version > 9007199254740991 || !bootstrapCatalogHash.MatchString(hash) {
		return false
	}
	rows, err := queryValues(ctx, db, bootstrapJournalSQL)
	if err != nil {
		return false
	}
	counts := map[string]int{}
	tuples := make([]string, 0, len(rows))
	for _, row := range rows {
		kind := row.Get("aggregate_type").MustString()
		key := row.Get("aggregate_key").OrEmpty().MustString()
		n := row.Get("sync_version").MustNumber()
		if key == "" || strings.ContainsRune(key, 0) || n < 0 || n > 9007199254740991 || math.Trunc(n) != n {
			return false
		}
		counts[kind]++
		tuples = append(tuples, fmt.Sprintf("%s\x00%s\x00%d", kind, key, int64(n)))
	}
	slices.Sort(tuples)
	digest := sha256.New()
	for _, tuple := range tuples {
		digest.Write([]byte(tuple))
	}
	identity.Set(jsvalue.Property("journal_catalog_version", jsvalue.Num(float64(version))))
	identity.Set(jsvalue.Property("journal_catalog_hash", jsvalue.Str(hash)))
	identity.Set(jsvalue.Property("journal_manifest", jsvalue.Obj(
		jsvalue.Property("version", jsvalue.Num(1)),
		jsvalue.Property("entries_count", jsvalue.Num(float64(counts["JOURNAL_ENTRY"]))),
		jsvalue.Property("custom_vocab_count", jsvalue.Num(float64(counts["JOURNAL_VOCAB"]))),
		jsvalue.Property("plots_count", jsvalue.Num(float64(counts["JOURNAL_PLOT"]))),
		jsvalue.Property("plot_groups_count", jsvalue.Num(float64(counts["JOURNAL_PLOT_GROUP"]))),
		jsvalue.Property("resource_watermark_hash", jsvalue.Str(fmt.Sprintf("%x", digest.Sum(nil)))),
		jsvalue.Property("hash_scope", jsvalue.Str(`sorted aggregate_type\0aggregate_key\0sync_version tuples`)))))
	return true
}

func bootstrapIdentity(ctx context.Context, db farmReadQueries, p outboxPeer, manual bool) (jsvalue.Value, error) {
	var raw, operation, recovery string
	if !networkWriteUUID.MatchString(p.installation) {
		return jsvalue.Value{}, fmt.Errorf("invalid bootstrap installation")
	}
	err := db.QueryRowContext(ctx, `SELECT coalesce(nullif(previous_gateway_device_euis_json,''),'[]'),coalesce(recovery_operation_uuid,''),recovery_state FROM installation_identity WHERE singleton_id=1 AND installation_uuid=? AND (? OR recovery_state='ACTIVE')`, p.installation, manual).Scan(&raw, &operation, &recovery)
	if err != nil {
		return jsvalue.Value{}, err
	}
	list, err := jsvalue.Parse([]byte(raw))
	if err != nil || list.Kind != jsvalue.Array {
		return jsvalue.Value{}, fmt.Errorf("invalid gateway history")
	}
	previous := jsvalue.Arr()
	seen := map[string]bool{p.gateway: true}
	for _, v := range list.List {
		eui := diagnosticEUI(v.OrEmpty().MustString())
		if eui.Kind == jsvalue.String && !seen[eui.MustString()] {
			previous.List = append(previous.List, eui)
			seen[eui.MustString()] = true
		}
	}
	caps, version := accountSyncCapabilities()
	identity := jsvalue.Obj(jsvalue.Property("previousGatewayDeviceEuis", previous), jsvalue.Property("installationUuid", jsvalue.Str(p.installation)),
		jsvalue.Property("recoveryState", jsvalue.Str(recovery)), jsvalue.Property("recoveryOperationUuid", storedOf(operation).orNull()),
		jsvalue.Property("edgeBuildVersion", storedOf(version).orNull()), jsvalue.Property("syncCapabilities", caps))
	if bootstrapJournal(ctx, db, &identity) {
		caps.List = append(caps.List, jsvalue.Str("field_journal_v1"))
		identity.Set(jsvalue.Property("syncCapabilities", caps))
	}
	return identity, nil
}

func accountSyncCapabilities() (jsvalue.Value, string) {
	// Synthetic parity request only. No runtime capability publication.
	caps := jsvalue.Arr()
	for _, name := range []string{"linked_auth_sync_v1", "force_edge_sync_v1", "installation_recovery_v1", "installation_locations_v1", "entity_name_commands_v1", "zone_config_weather_source_v1", "zone_config_stage_started_on_v1", "watermark_v1", "chameleon_config_commands_v1", "device_soil_depth_commands_v1", "conditional_irrigation_v1", "zone_apply_versioned_v1"} {
		caps.List = append(caps.List, jsvalue.Str(name))
	}
	version := jsvalue.Trim(cmp.Or(os.Getenv("FIRMWARE_VERSION"), os.Getenv("IMAGE_VERSION")))
	return caps, version
}
