# 04 — Edge database

[← Edge backend](03-edge-backend-flows.md) · [Index](README.md) · [→ Edge GUI](05-dashboard-gui.md)

Canonical state is one SQLite file per gateway, `/data/db/farming.db`, WAL
mode, written through `osi-db-helper`'s serialized queue. The file lives for
the device's operational life; farm history in it is not reproducible.
Consequences: no reseeding, no ad-hoc DDL, schema changes only through the
ordered migration ledger.

Schema source of truth for a fresh database:
[database/seed-blank.sql](../../../database/seed-blank.sql). Seven bundled
`farming.db` copies (five profile payloads plus `database/farming.db` and
`web/react-gui/farming.db`) must stay schema-identical to it and pre-stamped at
the migration head (`0086` at `6d694eff`); `scripts/verify-db-schema-consistency.js`
and `scripts/verify-seed-db-ledger.js` check all seven.

A companion SQLite store, `/data/db/radio.db`, holds LoRaWAN radio observations
and dirty-history tracking under its own ordered migration set
(`database/radio-migrations/ordered/0001__radio_store.sql`:
`radio_store_schema_ledger`, `radio_store_identity`, `radio_uplinks`, and
`radio_history_dirty`).

## Tables by domain

At `6d694eff`, `database/seed-blank.sql` defines 112 application tables.
The seven stamped seed databases also contain `schema_migrations` and
`schema_object_fingerprints`, for 114 tables each.

| Domain | Tables | Notes |
|---|---|---|
| Accounts/structure | `users`, `farms`, `irrigation_zones`, `zone_seasons` | bcrypt password hashes; per-row UUIDs stamped by triggers; zones soft-delete via `deleted_at`. |
| Telemetry | `device_data` | One row per uplink; one column per channel (`swt_1..3` kPa canonical, `swt_wm1/2` read-only legacy aliases, temperatures, humidity, wind, `rain_gauge_cumulative_mm`/`rain_mm_delta`, `bat_v`/`bat_pct`, valve states, `pipe_pressure_kpa`). Hot index: `idx_device_data_deveui_recorded_at`. |
| Devices | `devices` | Registry keyed by `deveui`; `type_id` constrained by a CHECK list (rebuild governance below); per-device config columns (Chameleon depths, dendro calibration); `current_state` for valves. |
| Chameleon | `chameleon_readings`, `chameleon_calibrations`, `chameleon_calibration_misses` | Raw resistances + status flags; global calibration curves keyed by 16-hex `array_id`; 24 h negative cache. `device_data.swt_*` stays the application-facing copy. |
| Dendrometry | `dendrometer_readings`, `dendrometer_daily`, `dendro_baselines` | µm-resolution history with validity/outlier flags; daily v5 indicators (`mds_um`, `twd_um`, stress); reference baselines. |
| Irrigation | `irrigation_schedules`, `irrigation_events`, `actuator_log`, `valve_actuation_expectations`, `zone_valve_assignments`, `zone_irrigation_calibration`, `zone_irrigation_state` | Schedules carry `trigger_metric` + `threshold_kpa` (stress level 1–4 when metric is DENDRO). Expectations: `commanded_at`, `expected_close_at`, observed timestamps, `reconciliation_state`, `estimated_gross_liters` with `volume_source`. Estimated liters never mix with measured `flow_liters`. |
| Zone environment | `zone_daily_environment`, `zone_daily_recommendations`, `zone_shared_environment`, `weather_station_zones`, `zone_weather_cache`, `gateway_locations` | Daily per-zone aggregates with `rain_source` provenance; station→zones many-to-many. |
| History/analysis UI | `history_channel_rollups`, `history_workspaces`, `history_card_preferences`, `analysis_views` | Pre-aggregation for chart latency on Pi hardware; saved layouts and views. |
| Sync | `sync_outbox`, `sync_inbox`, `sync_cursor`, `sync_link_state`, `command_ack_outbox`, `applied_commands`, `sync_history_cursors`, `sync_history_dirty_keys`, `sync_history_segments`, `sync_history_quarantine`, `ingest_quarantine` | Delivery state, inbound dedupe, cursors, effect-key ledger, history shadow bookkeeping, malformed-payload quarantine. Chapter [06](06-edge-cloud-sync.md). |
| Ops/support | `gateway_health_samples` (14 d), `gateway_health_hourly` (365 d), `improvement_requests`, `field_tester_uplinks`, `field_tester_rxinfo`, `lsn50_shadow_diff` | Health persistence from osi-os #68; work-request intake; RAK10701 coverage data; writer-cutover shadow diffs. |
| Runner-owned | `schema_migrations`, `schema_object_fingerprints` | Ledger and fingerprint baseline. Managed by `lib/osi-migrate/ledger.js`; pre-stamped at the migration head (`0086`) in all seven bundled seeds (`scripts/verify-seed-db-ledger.js`), never hand-edited. |

## Trigger architecture

Each stamped seed has 70 triggers. Their main roles include the following.

- Outbox enqueue (`trg_dp_*_outbox_ai/au`, `trg_sync_*_outbox_au`): synced
  tables emit `sync_outbox` events on insert/update. The `device_data`
  trigger fires on INSERT only; a historical UPDATE repair is instead carried
  by `trg_sync_device_data_dirty_au` → `sync_history_dirty_keys` → the
  history correction phase. Do not enqueue an explicit `DEVICE_DATA_APPENDED`
  event for such a repair — it lands at `sync_version` 0 and the cloud
  rejects it as `equal_version_payload_conflict`; update by row `id`.
- Dirty-key marking (`trg_sync_*_dirty_ai/au`): feeds history shadow sync.
- Defaults (`trg_sync_*_defaults_ai`, `*_uuid_ai`): stamps UUIDs and sync
  defaults on insert; `sync_dendro_to_readings` bridges live and history
  dendro tables.

## Migration system

Governed by the ADR
[docs/adr/2026-06-30-schema-and-contract-ownership.md](../../adr/2026-06-30-schema-and-contract-ownership.md):
edge DDL belongs to ordered migrations; cloud DDL belongs to Flyway; cross-repo
compatibility belongs to versioned sync contracts, not shared DDL.

Files: [database/migrations/ordered/](../../../database/migrations/ordered),
`NNNN__slug.sql` with a mandatory first-line header
`-- risk: additive|destructive|data`, checksummed (SHA-256 over raw bytes)
into `CHECKSUMS.json` and the ledger. `0001__baseline.sql` through
`0086__dendrometer_projection_evidence.sql` at `6d694eff` (86 migrations).
Merged files are immutable; a checksum mismatch marks the ledger row
`repair_required` and blocks the runner.

Runner: [lib/osi-migrate/](../../../lib/osi-migrate) (`runner.js`,
`migrations-loader.js`, `ledger.js`, `fingerprints.js`, `backup.js`,
`sql-normalize.js`, tests in `__tests__/`). Risk-class mechanics:

| Class | Fence | Backup | Gate |
|---|---|---|---|
| `additive` | `BEGIN IMMEDIATE … COMMIT` | none | none |
| `destructive` | `PRAGMA foreign_keys=OFF` outside the transaction, DDL inside `BEGIN IMMEDIATE … COMMIT`, `foreign_keys=ON` restored after | online backup, keep 5 | refuses without `writersStopped: true` |
| `data` | normal transaction | online backup | idempotency against pre-migration rows is the author's contract |

All classes run a postflight (`PRAGMA integrity_check` = `ok`,
`PRAGMA foreign_key_check` empty). Fingerprints re-stamp per migration, so a
failed batch leaves migrations 1..k-1 consistently stamped and retryable. A
preflight compares live fingerprints against the stored baseline and refuses
on drift, pointing at `scripts/restamp-fingerprints.js` as the sanctioned
recovery for a verified-good schema (`--report` prints the stored-vs-live
diff without writing; the default/`--apply` form restamps).

**Two provably-safe grace paths sit ahead of that refusal, both in
`runner.js`, both self-healing with zero operator action:**

1. **Normalizer-scheme upgrade (osi-os#153).** `fingerprints.js` tags every
   hash with its normalizer version, so bumping `NORMALIZER_VERSION` alone
   makes every stored hash mismatch the live recompute even when nothing
   about the schema changed. The preflight recomputes live fingerprints under
   `PREVIOUS_NORMALIZER_VERSION` too; if that matches the stored stamp
   exactly, only the scheme advanced — restamp and proceed.
2. **Boot-node-owned trigger body drift (osi-os#212).** The legacy
   `sync-init-fn` boot node (see "Boot-DDL freeze" above) re-creates ~20
   trigger names it shares with the ordered migrations on every Node-RED
   start, substituting this gateway's real `gateway_device_eui` for the
   migration-baked fallback literal and reformatting the SQL as a compact
   single-line template literal. When `deploy.sh` stamps fingerprints right
   after the migration runner commits (Node-RED stopped) and Node-RED then
   restarts before the *next* stamp, the live schema no longer matches the
   stamp under *either* normalizer scheme, because the mismatch is a real
   content difference, not a hash-scheme artifact. Root-cause investigation
   (2026-09-11, live demo-gateway evidence) found **no parity gap at `main` HEAD**
   between `sync-init-fn`'s literal and the migrations —
   `scripts/verify-trigger-body-parity.js` already canonicalizes both the
   gateway-EUI literal and formatting spacing and passes — the gap was
   purely in the runner's drift check, which only had the normalizer-scheme
   comparison to fall back on. The fix: build `reference(appliedHead)` (the
   schema `scripts/baseline-existing-db.js`'s migrations-only bootstrap chain
   would produce for exactly the migrations already applied on this device)
   and compare it against the live schema with
   `scripts/semantic-schema-compare.js`. Every diff must be a `changed`
   trigger body, and that trigger's name must be in the boot-node-owned set —
   everything the reference migrations create that is **not** in
   `scripts/verify-runtime-schema-parity.js`'s `MIGRATION_OWNED_TRIGGERS` map
   (existence is still required for those triggers; only body content is
   exempted) — or the preflight refuses exactly as before. A real
   table/column/index/view diff, a missing trigger, or a non-boot-owned
   trigger body diff is never tolerated.

Execution happens at deploy time, not boot. `deploy.sh run_schema_migration()`
fetches the migration corpus, `scripts/migrate-cli.js`, and the runner onto
the Pi; stops Node-RED (30 s wait), checkpoints WAL, runs the Stage 0
first-baseline path on ledger-less databases
(`scripts/repair-sync-outbox-v2.js`, then `scripts/baseline-existing-db.js`
gated by `scripts/semantic-schema-compare.js`), and applies pending
migrations with backups under `/data/backups/migrate`.

The boot node `sync-init-fn` ("Sync Init Schema + Triggers") still executes
legacy inline DDL each boot (~93 `ADD COLUMN`s) and is frozen for new schema
behavior. Its sanctioned exception is the fail-closed `devices` CHECK
rebuild: set-equality guard on the required type list, plain `INSERT` copy
inside `_db.transaction()` so a CHECK violation rolls back, FK toggle
restored in `finally`. Any touch to that block re-runs four gates
(`verify-runtime-schema-parity.js`, `verify-profile-parity.js`,
`verify-devices-rebuild-fence.js`, `node --test
scripts/rehearse-devices-rebuild.test.js`).

In Node-RED, `osi-db-helper/sqlite-driver.js` selects the native `sqlite3`
addon used by the SQLite nodes. The helper refuses farm connections if it
cannot find that addon. `osi-db-helper/startup.js` reports a second loaded
addon without blocking farm database access. It also runs a read-only
startup check (#651; see
[farm-database-startup-check.md](../../operations/farm-database-startup-check.md)).
Manual recovery via `osi-db-integrity` inspects live sidecars in a private
copy and validates each staged `.bak-*` candidate with standalone
`PRAGMA integrity_check` under `/data/db/farming.db.osi-recovery` (#852; see
[damaged-farm-database.md](../../operations/damaged-farm-database.md)).

## Verifier matrix

| Script (`scripts/`) | Invariant |
|---|---|
| `verify-migrations.js` | Migration files well-formed, versions contiguous, checksums consistent. |
| `verify-seed-replay.js` | Fingerprints of replayed migrations equal fingerprints of the seed. |
| `verify-seed-db-ledger.js` | All 7 bundled `farming.db` seeds are pre-stamped at the current migration head with matching checksums and fingerprints. |
| `verify-db-schema-consistency.js` | All 7 bundled DBs match the hand-maintained contract; history query uses `idx_device_data_deveui_recorded_at` (EXPLAIN QUERY PLAN). |
| `verify-runtime-schema-parity.js` | Boot node cannot downgrade the seed (devices CHECK set, trigger set, both profiles). |
| `verify-devices-rebuild-fence.js` + `rehearse-devices-rebuild.test.js` | Rebuild stays fail-closed; rehearsal executes the shipped function text against `node:sqlite` across four seeded cases. |
| `verify-no-stray-ddl.js` | Git-anchored ratchet against DDL markers in flows.json and deploy.sh. |
| `verify-profile-parity.js` | bcm2712 and bcm2709 payloads byte-identical. |
