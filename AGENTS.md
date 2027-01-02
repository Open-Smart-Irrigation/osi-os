# AGENTS.md — OSI OS (Edge)

Operational source of truth for `osi-os`. The edge is canonical; `osi-server` mirrors edge-backed farms. Cloud-originated edits are pending until the edge applies them. Sister repo: [`osi-server`](../osi-server/AGENTS.md).

Before your first non-trivial change, read the [engineering playbook](docs/engineering-playbook.md): §2 is the working loop, and a harness without workflow skills applies it by hand. Hold every PR to its §8 definition of done.

Every request carries this file. Binding rules stay here: holds, live systems, water, secrets, approvals. Put reference detail and the working rules of one area into the document named below. CI limits the size (`node scripts/verify-agents-size.js`).

## Agent skills

Load the owning skill or document **before** the change it covers: every row that fits, and also any skill whose `description` matches. Skills are in `.claude/skills/`; if your harness does not load them, open `<name>/SKILL.md`. These documents carry the same authority as this file; if they disagree, this file wins.

| Before you touch | Read |
|---|---|
| A real gateway: deploy, repair, restart, SSH, valve test | `osi-live-ops-runbook` |
| A shell script or command that runs on the Pi (BusyBox) | [BusyBox traps](.claude/skills/osi-live-ops-runbook/references/busybox-traps.md) |
| Schema, migrations, seed or bundled databases, `sync-init-fn` | `osi-schema-change-control` |
| `flows.json`, function nodes, routes, MQTT nodes, `scripts/flows-growth-exceptions.json`, `scripts/verify-flows-size-ratchet-allowances.json` | `osi-flows-json-editing` |
| Sync, pending commands, contracts, MQTT topics | `osi-sync-contract-awareness`, [sync endpoints](docs/api/sync-endpoints.md) |
| WATERMARK or Chameleon calibration, any release | [WATERMARK parity](docs/sync/watermark-cloud-parity.md), [Chameleon calibration](docs/sync/chameleon-calibration.md) |
| Sensors, valves, soil water tension, SWT history repairs | `osi-agronomy-sensors-reference` |
| A new device type | Follow the [checklist](docs/architecture/adding-a-device-type.md); there is no plugin registry. A new `devices.type_id` member is a `destructive` ordered migration that rebuilds `devices`, under the boot-node merge gate. |
| UCI options, flags, gateway identity | `osi-config-and-flags` |
| `web/react-gui` | `osi-react-gui-patterns`, `architect.yaml`, `RULES.yaml`, [TypeScript rules](docs/agents/typescript-rule-overlays.md) |
| Firmware image or overlay growth | [Image filesystem growth](docs/operations/image-rootfs-growth.md) |
| Docs, issues, PR text, multi-line commit messages | `anti-slop-writing` |
| The skill layout itself | [Cross-harness skills](docs/agents/cross-harness-skills.md); keep the single `.agents/skills` symlink, never add a second real copy |
| Running checks, or work on a stacked branch (base ref) | `osi-verification-commands` |

Where files live: [file locations](docs/architecture/repo-file-locations.md). What each module does: [system map](docs/architecture/system-map-technical/README.md).

## Simplest change first

Before you add a format, protocol or payload version, service, flag, delivery path or other machinery, find out what actually changed at the source. Answer in the plan, brief or PR body: what is the simplest change that reuses what already exists? Choose it unless it is shown to be unsafe or wrong. Diagnostics-only data belongs in logs, not in wire formats, schemas or APIs. Reviewers treat overengineering as a finding.

## Architecture

- **Gateway (Raspberry Pi):** Node-RED (`:1880`, LAN-reachable) runs the REST API, scheduler and sync. It keeps canonical state in SQLite (`/data/db/farming.db`) and serves the React GUI (`/gui`). ChirpStack (`:8080`) handles LoRaWAN. `osi-bootstrap` sets up ChirpStack and the UCI identity on first boot.
- Existing media is never converted; growth on F2FS is a logged no-op.
- Edge writes canonical local state first, then emits events to the outbox.
- Cloud mirrors via REST polling; cloud-originated edits arrive via pending-commands.
- Tables: `sync_outbox` (pending → cloud), `sync_inbox` (dedupe incoming), `sync_cursor` (progress).
- **REST is the only cloud→edge command path.** MQTT carries only edge→cloud telemetry, heartbeats, status, and ACKs. The edge is **not** subscribed to the cloud broker. MQTT is telemetry only.

## Host access gate

- Gated hosts: the production OSI Server (`osicloud.ch`) and every customer-hosted cloud instance (listed in the private operations docs, never here).
- Before any SSH session, file inspection, environment read, secret copy or command on a gated host, the user must name that host in the current turn. A loaded key, a local alias or a successful `ssh` probe is never consent.
- Ambiguous requests such as "the other server" are not enough; clarify, or use the test host `server.opensmartirrigation.org` instead. The test host can carry production gateway data (noted 2026-10-22); treat data-changing operations there as production-affecting.
- **Fleet-check exception** (owner decision 2026-10-29): the scheduled fleet-check agent needs no per-turn naming for two things. On `osicloud.ch` it may send HTTPS GET requests to `/api/v1/admin/sync-health` and `/api/v1/admin/sync-dead-letters` as its own `FLEET_READER` account. On every gateway in the private fleet inventory, the production site in Uganda included, it may run its fixed read-only SSH checks. Nothing else is covered: no SSH to a cloud host, no environment or file reads there, no other endpoint or method, no customer-hosted instance, and no restart, deploy or write on a gateway. The checks and inventory live in the private repository.

## Branch and tag visibility

Customer branches and `archive/*` tags live in a private repository. Never push
either ref class to the public `origin`; keep the public repository's branches
and tags free of customer-specific history.

## Live-deploy safety rules

- **Upgrade blocker:** [daily check zone](docs/operations/daily-check-zone.md).
- **Flaky link (Uganda-class Tailscale/cellular):** the default `deploy.sh`
  tunnel flow dies with the SSH session, mid-deploy. Use the bundle path
  (`scripts/deploy-bundle.sh`, `deploy-push-bundle.sh`, `deploy-offline.sh`
  under `setsid`):
  [docs/operations/deploying-over-a-flaky-link.md](docs/operations/deploying-over-a-flaky-link.md).
  The tunnel flow stays the default on a stable LAN.
- **Never** overwrite `/data/db/farming.db` on a running or previously provisioned Pi. `deploy.sh` only seeds on a fresh device (target file absent and no orphaned WAL/SHM/journal sidecars). The bundled seed ships already stamped at the migration head (full `schema_migrations` ledger plus `schema_object_fingerprints`); an unstamped seed sends every fresh install into a 1..head rebuild that is not a viable deploy step on a Pi (why: `osi-live-ops-runbook`, rule 1). `scripts/verify-seed-db-ledger.js` is the gate; regenerate with `node scripts/build-seed-db.js`, never by applying a migration to the bundled `.db` files by hand.
- `deploy.sh` pins the command ledger (`osi-command-ledger/index.js` and
  `package.json`), the WATERMARK binding
  (`osi-watermark-binding/canonicalization.js`) and the staging installer
  (`scripts/deploy-command-ledger-dependency.js`) by SHA-256
  (`COMMAND_LEDGER_*_SHA256`). A change to any of them updates its pin in the
  same commit; `node --test scripts/deploy-command-ledger-dependency.test.js`
  fails otherwise, and a deploy with a stale pin aborts before activation.
- **Tailscale boot init:** `deploy.sh` replaces `/etc/init.d/tailscale` with the
  OSI copy (`conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/tailscale`,
  mirrored in `bcm2709`), pinned by `TAILSCALE_INIT_SHA256`, only while the
  gateway's file still is the tailscale 1.80.3-r1 package file
  (`TAILSCALE_PACKAGE_INIT_SHA256`) or already the OSI copy; anything else is
  left alone with one line saying why. It never restarts tailscale. A change
  to the init updates its pin in the same commit;
  `node --test scripts/test-tailscale-init.js scripts/test-deploy-tailscale-init.js`.
  Detail: `osi-live-ops-runbook`, deploy step 12.
- Before risky repair: timestamped backup under `/data/db/backups/osi-os-<timestamp>/` taken with `sqlite3 /data/db/farming.db ".backup '<dir>/farming.db'"` (online and WAL-consistent; never copy the DB and its `-wal`/`-shm` separately while Node-RED runs), plus `cp -aL` of `/srv/node-red/flows.json`, `settings.js`, `flows_cred.json` and `/usr/lib/node-red/gui/`. Procedure: `osi-live-ops-runbook`. `/srv/node-red/flows.json` is a symlink; copy with `cp -L`.
- Schema changes go via migrations or idempotent SQL; never replace `farming.db`.
- **After an integration merge, reconcile artifacts against both parents even when Git reports a clean merge.** Reconcile ordered SQL and `CHECKSUMS.json` against approved source history, then run `node scripts/verify-migrations.js`; never hash suspect SQL. Compare the approved migration head with the head stamped in the result's seed images. Run `node scripts/verify-seed-db-ledger.js` after every merge, whether or not you rebuild. A result seed ahead of or otherwise inconsistent with the approved migration head is a ledger failure: stop for a separate approved-schema disposition; it does not authorize a rebuild by itself. Rebuild with `node scripts/build-seed-db.js` only when the approved head is newer. Every unmatched entry from either parent needs its own SHA-bound disposition with a measured justification, including an unchanged value superseded by the other parent's raise, remeasurement, or rewording. The comparison is conservative: it does not infer intent from a merge base or automatically waive unchanged entries. Full procedure, read before such a merge: [merge reconciliation](.claude/skills/osi-schema-change-control/references/merge-reconciliation.md).
- **Stale-stamp recovery:** if `applyPending`/`verifyHead` report fingerprint drift after a crash between a migration commit and its stamp, and the live schema is confirmed correct, re-baseline with `node scripts/restamp-fingerprints.js /data/db/farming.db`. This is the ONLY sanctioned way to overwrite the fingerprint baseline; do not hand-edit `schema_object_fingerprints`.
- **Foreign-numbered ledger recovery:** a gateway that ran a customer line can
  carry `schema_migrations` rows numbered under that line's own scheme;
  `applyPending` refuses on the checksum mismatch (`repair_required`) and
  `deploy.sh` aborts before the payload flip. `node scripts/reconcile-ledger-numbering.js <db> --report`
  (dry run; add `--apply` plus `--backup-dir` to act) is the ONLY sanctioned
  recovery; it refuses and touches nothing on any unproven row, and
  `deploy.sh`'s `run_schema_migration()` calls it automatically when an applied
  row above version 21 disagrees with main's `CHECKSUMS.json`.
  `--clear-repair-required` is the narrower recovery for a row stuck
  `repair_required` whose checksum already matches main; it never clears one
  that still disagrees. Never hand-edit `schema_migrations` outside these two
  sanctioned tools. Rehearse on a copy with `scripts/rehearse-ledger-cutover.js`.
  A deploy cut after the renumber is answered with the same release's deploy
  again, never an older release (#759). Long form: `osi-live-ops-runbook`.
- Stale `/srv/node-red/.chirpstack.env` `DEVICE_EUI*` values are legacy
  artifacts. Current `node-red.init` does not read identity from that file, and
  `settings.js` protects identity keys, but operators should still remove stale
  identity lines during repair so no future or manual env-file path can revive
  them. Canonical EUI is uppercase and comes from the helper / UCI path.
- **Legacy `devices_old` catalog recovery:** deploy and migration preflights refuse these references. Only `scripts/repair-legacy-device-fk.js` may record the durable `.osi-recovery` writer hold and perform the offline, backed-up, verified-copy atomic replacement and computed fingerprint refresh; never patch `sqlite_master`. Procedure: [Legacy device foreign-key repair](.claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair).

## Water and valves

- **WATERMARK scheduler interlock:** the scheduler still rejects every
  `device_data` row linked to `watermark_readings`, regardless of legacy device
  flags. Cloud parity and field qualification records do not lift it.
- Dendrometer provider observations are collected with their irrigation effect off by default. The per-gateway operator gate and the distinction between stored observations and control inputs are specified in [dendrometer provider control](docs/development/dendro-provider-control.md).
- STREGA user opens use `OPEN_FOR_DURATION`. The valve closes itself. Local timed CLOSE is refused because it can reopen the valve. Ordinary dispatch follows 0.8.1 (no gateway expiry, `valve_busy` only for a stored conditional occurrence). See `scripts/test-valve-v081-equivalence.js`. Ordinary `POST /api/v1/valves/:deveui/cancel` refills omit timed closes, timed and permanent opens, partial openings and flushing. Only conditional irrigation can return `handed_off` and keep the valve reserved. See the agronomy skill for `osi-irrigation-policy`.
- Valve control: schedules pushed only on user change or explicit re-send, never on a timer.
- `device_data.swt_1`, `swt_2`, `swt_3` are canonical positive kPa magnitudes; derive pF only for display or export through the shared conversion in [matric-potential/v1.md](docs/contracts/matric-potential/v1.md); aggregate kPa before deriving pF; preserve calculated doubles and round display strings only.
- **SWT history repairs:** Chameleon SWT analysis reads canonical kPa values from `device_data.swt_1`, `swt_2`, and `swt_3`. `chameleon_readings` is the raw/diagnostic mirror. If historical SWT values are repaired from `chameleon_readings` plus `chameleon_calibrations`, update `device_data` too. Historical repairs that UPDATE `device_data` rows are carried by the `trg_sync_device_data_dirty_au` trigger → `sync_history_dirty_keys` → history correction phase. Do not enqueue explicit `DEVICE_DATA_APPENDED` events for them: every such event has `sync_version` 0, and the cloud rejects a changed payload at an equal version as `equal_version_payload_conflict`. Update by row `id`: `device_data` has no UNIQUE(deveui, recorded_at). Historical clipped WATERMARK nulls use the explicit backed-up correction tool ([unified soil tension](docs/operations/unified-soil-tension.md)), never replacement append events.
- **Chameleon reader:** Power the reader from
  LSN50 `VDD`, never from switched 5 V without a bidirectional level shifter
  and power isolation. Before a release run
  `OSI_ADMIN_TOKEN=… node scripts/refresh-chameleon-calibrations.js`, then
  `node scripts/apply-chameleon-calibration-seed.js`.

## Schema and migration rules

Load `osi-schema-change-control` before any schema change.

- SQLite startup migrations must preserve local history. If a parent table such as `devices` is rebuilt with a drop/rename swap, fence the swap with `PRAGMA foreign_keys=OFF` and restore `PRAGMA foreign_keys=ON` after the final drop; otherwise `ON DELETE CASCADE` child tables such as `device_data` and `chameleon_readings` can be wiped on Node-RED startup. See [docs/operations/edge-history-retention.md](docs/operations/edge-history-retention.md).
- **Profile parity invariant:** `bcm2712 / DEVICE_rpi-5` is the canonical source-of-truth for all OSI runtime payload files (flows, codecs, DB, bootstrap, helpers). `bcm2709 / DEVICE_rpi-2` mirrors that payload byte-for-byte; `scripts/verify-profile-parity.js` enforces this for the paths in its `CANONICAL_PAYLOAD` list and is chained from `scripts/verify-sync-flow.js`. Any change to a file under `conf/full_raspberrypi_bcm27xx_bcm2712/files/` must also be propagated to `conf/full_raspberrypi_bcm27xx_bcm2709/files/`, listed or not.
- **Boot-DDL freeze:** `sync-init-fn` runs schema DDL on every boot. This node is FROZEN: do not add new schema behavior there. New schema changes go through the migration runner (`lib/osi-migrate`). Replacing the inline boot DDL with the runner ("Option B") is a separate boot-path project — see the ADR trigger conditions. The boot node remains frozen for *schema* changes; the guarded + fail-closed `devices` rebuild (2026-07, both profiles) is the sanctioned exception, because it is a safety fix rather than new schema behavior: the rebuild only runs when the live `devices` CHECK differs from the required `type_id` list (one missing or one too many), copies rows with a plain `INSERT` inside `_db.transaction()` (a CHECK violation throws → ROLLBACK, `devices` left intact — no more silent `INSERT OR IGNORE` drops), and restores `PRAGMA foreign_keys=ON` in a `finally` on every exit path; errors are surfaced via `node.error`, never swallowed. Merge gate for any further touch to this block: `verify-runtime-schema-parity.js` + `verify-profile-parity.js` + `verify-devices-rebuild-fence.js` + `node --test scripts/rehearse-devices-rebuild.test.js` green, plus a production-copy rehearsal.

Migration risk classes:

- `additive` — append-only schema (new tables, columns, indexes, views, triggers). No backup, no FK toggle; runs in one `BEGIN IMMEDIATE` transaction with its ledger row.
- `destructive` — schema mutation (drop/rename/rebuild/alter). Requires `writersStopped=true` (deploy pre-start), toggles `PRAGMA foreign_keys` outside the transaction, and takes a backup. Fenced: `BEGIN`/`COMMIT` inside the FK toggle.
- `data` — data backfill/mutation: takes an online backup, applies in a normal transaction (no FK fence, no writers-stopped gate). Run at deploy (a long backfill holds the write lock past the 5s runtime busy timeout); write it idempotently against the pre-migration row format.

## Sync rules

- Identifiers: `user_uuid`, `zone_uuid`, `gateway_device_eui`, `sync_version`. Tombstones via `deleted_at`.
- **Protected exact-base commands** (`SET_WATERMARK_CALIBRATION`,
  `DELETE_WATERMARK_CALIBRATION`, `SET_CHAMELEON_CONFIG`,
  `UPSERT_DEVICE_SOIL_DEPTHS`): an applied write stays pending until both the
  authoritative acknowledgement and mirror convergence arrive, in either order.
  A definitive non-application acknowledgement settles without mirror
  convergence. The cloud never updates the confirmed edge-owned value when it
  queues a command. Deploy the cloud contract, appliers, pending-command
  support, and read-only UI before an edge that advertises the three
  WATERMARK-related capabilities.
- **Zone `weather_source`:** the cloud puts `weatherSource` into zone commands
  only for a gateway that reported `zone_config_weather_source_v1` (and
  `stageStartedOn` only with `zone_config_stage_started_on_v1`); the edge sends
  `weather_source` only when the stored value is not `auto` or (update event
  only) changed in that update, never as an unconditional default.
- **Live gateway identity:** `osi-identityd` owns it after boot. During a live
  identity transition, link and sync builders read only the restart sentinel
  and fail closed; they never substitute the cache's candidate EUI. Bootstrap,
  link and unlink publish restart requests instead of restarting Node-RED
  directly. Do not route identity transitions through the GUI
  `/api/system/reboot` route, and do not edit `sync-init-fn` or any
  `runGatewayMigrationPreflight` body as part of this path. Detail: [gateway identity](docs/sync/gateway-identity-convergence.md).

## Security

- Local auth tokens: HMAC-signed JWT.
- Local passwords: bcrypt-hashed.
- `/download/database`: disabled (always refused).
- Linked login uses an offline verifier, **not** cloud password hash sync: v2 `bcrypt(password::installation_uuid)` for gateways reporting `installation_recovery_v1`, v1 `bcrypt(password::DEVICE_EUI)` otherwise.
- `osi-server.cloud.link_gateway_device_eui`, preset by an operator, bypasses the provisional-identity block on concentrator-less gateways during account-link. Test/demo path only; production uses a configured concentrator that resolves an authoritative EUI. The override risks stranding cloud data and breaking v1 offline login if the linked EUI later changes.
- **Node-RED editor/admin API is disabled by default.** `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js` sets `httpAdminRoot: false`, which closes the editor and the `/flows`, `/settings` (Node-RED admin route, distinct from the product `/api/system/settings`), and `/nodes` admin routes on the shared `:1880` listener. `uiHost` stays unset: setting it would bind that whole listener to loopback and remove LAN access to `/gui` and `/api` for every farmer browser, not just the editor. Static guard: `node --test scripts/test-node-red-admin-root-off.js`. Re-enabling the editor for field repair is a deliberate operator action on the gateway itself, closed again before leaving; there is no in-repo toggle. Procedure, the nginx 404, the smoke check and the planned per-device `adminAuth` fix: [docs/operations/node-red-editor-access.md](docs/operations/node-red-editor-access.md).
- **Cloud endpoints require TLS.** `osi-cloud-http` sends to an `http:` address only when its host is loopback (`127.0.0.0/8`, `::1`, `localhost`). A new cloud call goes through `osi-cloud-http`; one with its own transport applies the same rule with `cloudEndpointRefusal()`. Account link refuses an `mqtt:`/`ws:` broker address outside loopback, and `node-red.init` ignores a stored one.
- The LoRain AppKey is retrieved from Aqua-Scope and must not be stored in this repo.
- **No deployment identities in public text.** Documents, guidance files,
  skills, commit messages, issues and pull requests do not name customers,
  farms or individual gateways, and carry no real EUI or tailnet address.
  Write "the customer test gateway", "the demo gateway", "a customer
  gateway", "a customer cloud instance", "the partner institute". The
  production site in Uganda is named as such; that is allowed. Example
  values: gateway EUI `0016C001F1000001`, device EUI `A840410000000001`,
  address `100.x.y.z`. A 16-digit hex value that is not an identifier,
  such as a Node-RED node id, needs an entry in
  `scripts/verify-doc-hygiene-allowlist.json` with a reason.
  `node scripts/verify-doc-hygiene.js` enforces this in CI for files,
  pull-request text and commit messages; maintainers hold the name list.
  Maintainers install the matching pre-push guard once per clone and
  reinstall the copy when the script changes; the install commands are in
  the header of `scripts/hooks/pre-push-doc-hygiene.sh`. It scans the pushed
  commits and their messages before anything reaches the public repository.

## Conventions

- Commit prefixes: `feat:` for new features, `fix:` for bug fixes, `chore:` / `docs:` / `release:` as appropriate.
- New features go into a tested `osi-*` module, loaded by a thin node through `osiLib.require`, not into `flows.json`. Keep function-node `libs` minimal. New function code must not swallow errors silently. CI rejects growth without a merged bug-fix exception, a higher count of empty `catch` blocks, and bare `require()` of a non-builtin module.
- All MQTT IN nodes subscribe to `application/+/device/+/event/up`; never hardcode an application UUID. Device types are told apart downstream, through `CHIRPSTACK_PROFILE_*` and the `deviceProfileName` fallback. `verify-sync-flow.js` checks the topic in CI.

## Session closeout

When the user says `finish the session`, load `osi-session-closeout` and follow it.
