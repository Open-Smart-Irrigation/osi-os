# OSI OS operations and field runbooks

This hub organizes all 36 documents under `docs/operations/` by operator task, separating active runbooks and policy guides from dated execution records and audits. Before connecting to any live gateway or gated cloud host, verify the host access gate and live-deploy safety rules in [AGENTS.md](../../AGENTS.md).

## Offline and tunnel deployment

Use the reverse-tunnel `deploy.sh` flow on a stable LAN and the detached offline bundle path (`scripts/deploy-bundle.sh`, `scripts/deploy-push-bundle.sh`, `scripts/deploy-offline.sh` under `setsid`) on cellular or Tailscale links that can drop mid-session. An early preflight refusal leaves `/srv/node-red/.payload-swap.js` untouched (#851). A [later refusal during migration](damaged-farm-database.md#what-a-refused-deploy-leaves-on-the-gateway) can leave replaced runtime files and a staged payload.

| Document | When to use |
|---|---|
| [deploying-over-a-flaky-link.md](deploying-over-a-flaky-link.md) | Building, pushing, and running a detached offline deploy bundle on an unreliable link |
| [migration-manifest-trust.md](migration-manifest-trust.md) | Mandatory SSH and migration-source trust prerequisites before any live deploy |
| [daily-check-zone.md](daily-check-zone.md) | **Pre-upgrade blocker:** checking saved and process time zones before the first `0.9` upgrade (`F-TZ-1` 06:00 local irrigation check) |
| [deploy-canary-gate-runbook.md](deploy-canary-gate-runbook.md) | Running `scripts/deploy-canary-gate.js` as the go/no-go gate between staged gateway deploys |
| [image-rootfs-growth.md](image-rootfs-growth.md) | First-boot partition 2 and ext4 overlay growth policy on fresh Pi 5 and Pi 4 images |
| [ledger-catchup-runbook.md](ledger-catchup-runbook.md) | Planning a pre-ledger schema catch-up on an older gateway |
| [lsn50-writer-cutover-runbook.md](lsn50-writer-cutover-runbook.md) | Gated runbook for LSN50 narrow-waist writer cutover (do not execute until shadow-parity criteria pass) |

### Interrupted valve commands from before an upgrade

If the log says `Valve reservation … has no stored effect key`, assume
the valve may have opened. The older gateway could lose the key before
sending the command. A matching command number and device cannot prove
that a later delivery refers to that same watering. The gateway keeps
the reservation, sends no answer and does not queue another opening.

1. Check the physical valve and recent observations with the operator.
   A cloud expiry or failed delivery alone cannot tell you whether water flowed.
2. On an authorized, consistent backup, inspect the rows with this read-only
   query. Compare the reservation time and device with the original cloud
   command and any available radio queue history. Keep the evidence private.

   ```sql
   SELECT a.command_id, a.device_eui, a.applied_at, e.device_eui AS target,
          e.commanded_at, e.observed_open_at, e.observed_close_at, e.transport_json
     FROM applied_commands AS a
     LEFT JOIN valve_actuation_expectations AS e ON e.command_id = a.command_id
    WHERE a.command_type = 'VALVE_COMMAND' AND a.result = 'IN_PROGRESS'
      AND a.effect_key IS NULL;
   ```

3. Record the observed outcome with the operator. If the outcome remains
   uncertain, escalate before any further watering. Leave the reservation
   intact even if the valve is closed now. Never copy a retry's key into the
   old row, delete the row or resend the command to clear the warning.

## Database integrity and recovery

Never overwrite `/data/db/farming.db` on a provisioned gateway. Node-RED runs the read-only check in `osi-db-helper/startup.js` (#651). The separate `osi-db-integrity` service does not dispatch its checker at boot (#717). During manual recovery it checks a private copy when sidecars exist and validates each staged backup before restore (#852).

| Document | When to use |
|---|---|
| [damaged-farm-database.md](damaged-farm-database.md) | Full operator recovery procedure when `/data/db/farming.db` fails startup checks or deploy preflight |
| [farm-database-startup-check.md](farm-database-startup-check.md) | How Node-RED selects the SQLite driver and reports startup check results |
| [edge-history-retention.md](edge-history-retention.md) | Foreign-key fencing rules preventing `ON DELETE CASCADE` history loss during table rebuilds |
| [cloud-parity-dr.md](cloud-parity-dr.md) | Cloud parity disaster-recovery posture and recovery boundaries |

## ChirpStack backup, restore, and gateway identity

Hardened ChirpStack backup and restore scripts (`#670`, `#673`, `#674`, `#682`, WAL journal mode with 5 s busy wait, verified service stop, atomic set swap, reversible restore) live at `feeds/chirpstack-openwrt-feed/chirpstack/chirpstack/files/backup.sh` and `restore.sh` (installed at `/opt/chirpstack/` and verified in `.github/workflows/chirpstack-backup-restore.yml`).

Read the full restore log. Only `ROLLED BACK` confirms restoration of the original files (#684). If recovery verifies the original inventory but cannot restart it, the helper checks both ChirpStack and Redis (#854). It reports `services remain stopped` only when both are confirmed absent. If either is running or a probe fails, it reports `service stop unverified`. Check both services before retrying `restore.sh`. See the [recovery procedures](../../.claude/skills/osi-live-ops-runbook/references/repair.md).

- **ChirpStack codec repair (`#842`):** `osi-chirpstack-helper` (`setDeviceProfileCodec`) updates KIWI and CLOVER codec scripts in place on the fetched protobuf profile message without resetting other profile fields.
- **Gateway identity writes (`#843`):** `osi-gateway-identity.sh` writes `device_eui*` via an isolated temporary UCI directory and symlink package name so identity convergence never commits unrelated staged `osi-server` UCI edits. See [docs/sync/gateway-identity-convergence.md](../sync/gateway-identity-convergence.md).

## Diagnostics, logs, access, and troubleshooting

Repeated gateway and Journal wait warnings are throttled per worker to once every 15 minutes (`osi-lib` `logWait`, `#849`) while health refresh and retries continue on every tick.

| Document | When to use |
|---|---|
| [node-red-editor-access.md](node-red-editor-access.md) | Explaining why the Node-RED editor is closed (`httpAdminRoot: false`) and safe inspection rules |
| [node-red-log-capture-verification.md](node-red-log-capture-verification.md) | Recipe for verifying Node-RED log capture on a gateway (issue #223) |
| [mqtt-uplink-restart.md](mqtt-uplink-restart.md) | Diagnosing local MQTT QoS 1 uplink queuing across Node-RED restarts |
| [account-recovery-runbook.md](account-recovery-runbook.md) | Local user accounts, scoped access enablement, and password recovery |
| [field-work-requests-stage0.md](field-work-requests-stage0.md) | Operating Stage 0 in-GUI bug, improvement, and feedback submissions |
| [history-csv-exports.md](history-csv-exports.md) | CSV encoding and limits. The input budget covers `device_data` reads. A Chameleon array lookup can scan the requested range before HTTP 413 (#853). |

## Irrigation, sensing, and simulator operations

| Document | When to use |
|---|---|
| [conditional-irrigation.md](conditional-irrigation.md) | Conditional irrigation operational status and qualification boundaries |
| [unified-soil-tension.md](unified-soil-tension.md) | Canonical kPa tension handling across KIWI, Tensiomark, and WATERMARK, plus clipped-value repair |
| [watermark-field-qualification.md](watermark-field-qualification.md) | Field qualification recording runbook for WATERMARK sensors |
| [public-simulator-release.md](public-simulator-release.md) | Publishing and rolling back the static OSI OS web simulator at `/simulator/` |

## Dated execution records, pilots, and audits

These 15 records document completed field investigations, rehearsals, audits, and UI pilots. Use them as historical evidence rather than live procedures.

| Date | Record | Scope |
|---|---|---|
| 2026-11-09 | [deploy-module-ordering-audit-2026-11-09.md](deploy-module-ordering-audit-2026-11-09.md) | Audit of `deploy.sh` helper-module publication order for v0.8.1 upgrades |
| 2026-10-24 | [mobile-history-loading-baseline-2026-10-24.md](mobile-history-loading-baseline-2026-10-24.md) | Mobile history viewport latency baseline |
| 2026-10-18 | [mobile-history-legend-2026-10-18.md](mobile-history-legend-2026-10-18.md) | Expandable multi-series legend rollout on shared uPlot view |
| 2026-10-17 | [2026-10-17-unified-soil-tension-verification.md](2026-10-17-unified-soil-tension-verification.md) | Verification record for unified kPa soil tension across sensor types |
| 2026-10-08 | [field-gateway-history-cursor-deploy-2026-10-08.md](field-gateway-history-cursor-deploy-2026-10-08.md) | Field gateway history acknowledgement cursor deployment record |
| 2026-10-08 | [mobile-soil-history-canary-2026-10-08.md](mobile-soil-history-canary-2026-10-08.md) | Mobile soil history uPlot canary preview record |
| 2026-10-07 | [data-device-discovery-implementation-2026-10-07.md](data-device-discovery-implementation-2026-10-07.md) | Data-view device discovery fix execution record |
| 2026-10-07 | [history-coverage-and-sync-cursor-2026-10-07.md](history-coverage-and-sync-cursor-2026-10-07.md) | History coverage and upload cursor field investigation |
| 2026-10-07 | [mobile-history-zoom-prototypes-2026-10-07.md](mobile-history-zoom-prototypes-2026-10-07.md) | Comparison of uPlot, ECharts, and alternative mobile zoom prototypes |
| 2026-10-07 | [uplot-history-coverage-recovery-2026-10-07.md](uplot-history-coverage-recovery-2026-10-07.md) | uPlot 90-day navigation limit and empty-interval recovery record |
| 2026-10-07 | [uplot-loading-optimization-2026-10-07.md](uplot-loading-optimization-2026-10-07.md) | uPlot response caching and neighbor prefetch release record |
| 2026-10-07 | [uplot-real-history-pilot-2026-10-07.md](uplot-real-history-pilot-2026-10-07.md) | Initial opt-in uPlot real-history pilot execution record |
| 2026-09-11 | [uganda-catchup-rehearsal-20260911-report.md](uganda-catchup-rehearsal-20260911-report.md) | Local rehearsal report for additive migration catch-up (PR #209) |
| 2026-09-11 | [uganda-schema-rebuild-20260911-report.md](uganda-schema-rebuild-20260911-report.md) | Addendum rehearsal report for table-rebuild schema reconciliation |
| 2026-08-31 | [sentek-dragino-sdi12-commissioning-2026-08-31.md](sentek-dragino-sdi12-commissioning-2026-08-31.md) | Bench and field commissioning record for Sentek EnviroSCAN/TriSCAN over Dragino SDI-12 |
