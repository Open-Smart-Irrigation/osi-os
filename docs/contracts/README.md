# OSI OS contracts

`docs/contracts/` is the cross-repository contract surface owned by `osi-os` (21 Markdown specifications, 69 JSON files and three Python scripts across 14 domains at `6d694eff`). `osi-server` mirrors shared fixtures from here and enforces parity in CI (see [ADR 2026-06-30](../adr/2026-06-30-schema-and-contract-ownership.md)).

Do not rename or move JSON schemas or fixtures under `docs/contracts/` without updating their verifier scripts and `osi-server` mirrors in lockstep.

## Sync schema, outbox, and command deduplication

| Document | Machine-readable artifacts | Scope |
|---|---|---|
| [sync-schema/README.md](sync-schema/README.md) | `events.schema.json`, `commands.schema.json`, `resources.schema.json`, `conditional-irrigation-v1.schema.json`, `conditional-irrigation-runtime-validation-cases.json`, `journal-v2.schema.json`, `journal-v2-golden.json`, `journal-mutation-rejection-v1.schema.json`, `journal-mutation-rejection-v1-golden.json`, `rejection-recovery-v1.json`, `watermark-cloud-parity-v1.json` | Master index of sync event, command, resource, conditional irrigation, Field Journal V2, rejection recovery, and WATERMARK parity schemas |
| [sync-schema/canonicalization.md](sync-schema/canonicalization.md) | Referenced by `scripts/verify-sync-contract.js` and `scripts/verify-history-hash-fixtures.js` | Canonical JSON projection and hashing rules for V1 sync payloads |
| [sync-schema/canonicalization-v2.md](sync-schema/canonicalization-v2.md) | `journal-v2-golden.json` | Canonical UTF-8 JSON encoding rules for Field Journal V2 (separate from V1) |
| [sync-schema/effect-keys.md](sync-schema/effect-keys.md) | `commands.schema.json` | Originator-generated `effect_key` deduplication for physical command effects across replays |

## Authority boundaries and valve commands

| Document | Machine-readable artifacts | Scope |
|---|---|---|
| [authority/v1.md](authority/v1.md) | `authority/MANIFEST.json`, `vectors.schema.json`, `fixtures/{admin-upgrade,authorization,decisions,pause-continuations,revocation}.json` | Edge and cloud authority handoff rules (0.9 K1 decisions R1-R8) |
| [authority/auth-consumers.md](authority/auth-consumers.md) | `authority/fixtures/auth-consumers.json` | Source audit of Node-RED route/function and module auth consumers pinned for EB5b |
| [valve-command/v1.md](valve-command/v1.md) | `valve-command/MANIFEST.json`, `fixtures/{cloud-activation,devices,once,outcomes,policy,schedules-history}.json` | Valve command lifecycle, command ledger evidence, cancellation semantics, and conditional watering v1 (K3) |

## History API, source preservation, and journal catalog

| Document | Machine-readable artifacts | Scope |
|---|---|---|
| [history-router/README.md](history-router/README.md) | `history-router/MANIFEST.json`, `cases/{card-summary,csv-export,series-aggregate,workspace-create}.{input,expected}.json` | Golden vectors pinning `history-api-router-fn` and `osi-history-router` (summaries, series aggregation, workspaces, CSV exports) |
| [history-source-v2/README.md](history-source-v2/README.md) | `history-source-v2/MANIFEST.json`, `identity-vectors.json`, `synthetic-cases.json` | Source-preserving measurement history v2 tying traces to physical devices and channels |
| [journal-catalog/README.md](journal-catalog/README.md) | `journal-catalog/journal-catalog.json` (mirrored from `docs/journal/catalog.json`) | Shared Field Journal catalog contract artifact checked by `.github/workflows/journal-catalog.yml` |

## Agronomy, zone environment, dendrometer, and rainfall

| Document | Machine-readable artifacts | Scope |
|---|---|---|
| [agronomy/README.md](agronomy/README.md) | `crop-kc.json`, `et0-vectors.json`, `kc-vectors.json`, `sources/` (FAO-56 Table 11 generators and hourly ET0 reference script) | Crop coefficient (Kc) catalogue, growth-stage vocabulary, and FAO-56 ET0/Kc golden vectors |
| [zone-env/README.md](zone-env/README.md) | `zone-env/MANIFEST.json`, `cases/{crop-curve-kc,crop-table-kc,local-openmeteo-water,provider-unavailable,shared-server,shared-server-stale}.{input,expected}.json` | Golden vectors for `osi-zone-env` daily zone environment summary assembly |
| [dendro/README.md](dendro/README.md) | `dendro/MANIFEST.json`, `cases/*.json`, `edge-node-cases/daily-analytics.{input,expected}.json` | Cross-repo golden vectors for dendrometer daily analytics (`osi-dendro-analytics`) |
| [rainfall/README.md](rainfall/README.md) | Index for rainfall instrument contracts | Entry point for instrument-specific rainfall rules and advice resolution |
| [rainfall/lorain.md](rainfall/lorain.md) | Validated by `scripts/verify-lorain-codec.js` | Aqua-Scope LoRain FPort 10 / legacy FPort 2 additive interval rainfall contract |
| [rainfall/rain-resolution-policy.md](rainfall/rain-resolution-policy.md) | Referenced by `osi-rain` and `osi-zone-env` | Policy deciding which rain source an advice rule trusts for one zone and farm day |
| [rainfall/zone-day-projection.md](rainfall/zone-day-projection.md) | Referenced by `osi-rain` and `osi-zone-env` | Contract for `zone_daily_environment` rain projection fields across edge and cloud |

## Soil moisture display, matric potential, and radio observations

| Document | Machine-readable artifacts | Scope |
|---|---|---|
| [matric-potential/v1.md](matric-potential/v1.md) | `matric-potential/observation-v1.json`, `vectors.json` | Shared kPa-to-pF conversion (hPa convention) used by `osi-matric-potential` and both GUIs |
| [swt-water-status/README.md](swt-water-status/README.md) | `swt-water-status/vectors.json` | Wet / Moist / Dry pill classifier operating on canonical positive kPa magnitudes |
| [vwc-display/README.md](vwc-display/README.md) | `vwc-display/vectors.json` | Volumetric water content (VWC) formatting, validity, and probe-profile display rules |
| [radio-observations/v1.md](radio-observations/v1.md) | `radio-observations/fixtures/uplink-v1.json` | `radio.db` (`radio_uplinks`) row schema, history key `RADIO_UPLINK\|<gatewayEui>\|<id>`, and history sync hash v1 rules |

## Companion sync and API docs

- [docs/api/sync-endpoints.md](../api/sync-endpoints.md) for REST sync routes, MQTT topics, and telemetry payloads.
- [docs/channel-manifest.md](../channel-manifest.md) for canonical sensor channel IDs and units.
- [docs/sync/gateway-identity-convergence.md](../sync/gateway-identity-convergence.md), [docs/sync/chameleon-calibration.md](../sync/chameleon-calibration.md), and [docs/sync/watermark-cloud-parity.md](../sync/watermark-cloud-parity.md) for edge sync state and parity guides.
- [docs/release/contract-order-v0.8.1-to-main-2026-11-09.md](../release/contract-order-v0.8.1-to-main-2026-11-09.md) for edge/cloud rollout ordering across contract versions.

## Contract verification commands

Run these commands from the edge repository root. Set `server` to your
cloud checkout. The example assumes sibling repositories. Without a path,
the agronomy check covers only the edge and the dendrometer check looks
for `osi-server/` inside the edge repository.

The sync parity check searches for `EdgeSyncService.java` in a sibling
`osi-server` checkout and in nearby worktrees. To select the checkout
explicitly, the example sets `OSI_SERVER_EDGE_SYNC_SERVICE` to the Java
file for that command.

```bash
server=../osi-server
node scripts/verify-communication-contract.js
node scripts/verify-sync-contract.js
OSI_SERVER_EDGE_SYNC_SERVICE="$server/backend/src/main/java/org/osi/server/sync/EdgeSyncService.java" \
  node scripts/verify-sync-op-parity.js
node scripts/verify-agronomy-contract.js "$server"
node scripts/verify-dendro-contract-mirror.js "$server"
node scripts/verify-history-api-contract.js
node scripts/verify-history-hash-fixtures.js
HISTORY_SOURCE_CLOUD_ROOT="$server" node scripts/verify-history-source-v2-fixtures.js
node scripts/verify-valve-command-fixtures.js
node scripts/verify-channel-manifest-parity.js
```
