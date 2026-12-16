# OSI OS architecture

This hub summarizes the edge runtime architecture verified at `6d694eff` and indexes all 29 architecture documents under `docs/architecture/`. Operational invariants live in [AGENTS.md](../../AGENTS.md) and [docs/architecture/repo-file-locations.md](repo-file-locations.md); when a snapshot-dated chapter disagrees with `AGENTS.md`, `AGENTS.md` wins.

## Edge runtime overview

An OSI OS gateway runs OpenWrt 24.10 (`full_raspberrypi_bcm27xx_bcm2712` on Raspberry Pi 5; byte-identical runtime payload mirrored to `bcm2709` for Pi 4/400/3/2). All farm state lives locally on the gateway so sensing, scheduling, and valve control continue without internet access.

```mermaid
flowchart TB
    Browser["Farmer browser (HTTP :1880/gui)"]
    NodeRED["Node-RED runtime (:1880, editor closed)"]
    OsiLib["osi-lib loader and helper modules"]
    FarmingDB[("SQLite /data/db/farming.db (86 migrations, 114 tables including 2 runner tables)")]
    RadioDB[("SQLite /data/db/radio.db (1 migration)")]
    ChirpStack["ChirpStack LoRaWAN NS (:8080) + 10 codecs"]
    Identity["osi-identityd + osi-gateway-identity.sh (isolated UCI)"]
    Bootstrap["osi-bootstrap (first-boot ChirpStack + profiles)"]
    Payloads["Atomic payloads/active symlink + .payload-swap.js"]
    Field["LoRaWAN sensors, weather stations, valves, RAK10701"]
    Cloud["OSI Server (optional cloud mirror)"]

    Browser <-->|"HTTP /api/*, /auth/*, /gui"| NodeRED
    NodeRED --> OsiLib
    OsiLib -->|"serialized queue (osi-db-helper)"| FarmingDB
    OsiLib -->|"radio capture (osi-radio-helper)"| RadioDB
    NodeRED <-->|"Local MQTT QoS 1"| ChirpStack
    ChirpStack <-->|"SX130x concentratord + LoRa"| Field
    Identity -->|"UCI device_eui*"| NodeRED
    Bootstrap -->|"gRPC device profiles + codecs"| ChirpStack
    Payloads -->|"flows.json, gui, osi-*"| NodeRED
    NodeRED <-->|"REST/HTTPS polling (sync + commands)"| Cloud
    NodeRED -->|"MQTT/WSS :443 (telemetry + ACKs only)"| Cloud
```

### Core subsystems verified at `6d694eff`

| Subsystem | Runtime location | Verified behavior |
|---|---|---|
| Node-RED flows | `/srv/node-red/flows.json` (symlink via `payloads/active`) | 770 nodes across 23 tabs, 321 function nodes (1,370,172 chars), 157 HTTP inputs, 34 inject nodes, 10 MQTT inputs, 14 MQTT outputs. The editor and admin API are disabled by `httpAdminRoot: false` in `settings.js`. |
| 54 `osi-*` directories including `osi-lib` | Most modules under `/srv/node-red/osi-*` switch with `payloads/active`. The deploy keeps `osi-command-ledger` and `osi-watermark-binding` in place and installs `osi-db-integrity` directly under `/usr/share/node-red/`. | Shared loader (`osi-lib/index.js`) with 30 s quarantine cooldown on failed loads and per-worker 15-minute wait-log throttling (`logWait`, `#849`) so repeated gateway or Journal wait warnings do not flood logs while retries continue on every tick. |
| Canonical farm database | `/data/db/farming.db` | SQLite WAL database accessed through `osi-db-helper`'s serialized queue and checked read-only at startup (`osi-db-helper/startup.js`, #651). Governed by 86 ordered migrations in `database/migrations/ordered/` (`0001` through `0086`) and `lib/osi-migrate/`. All 7 bundled seed DBs ship pre-stamped at head (112 application tables, two runner-owned tables and 70 triggers). Manual recovery with `osi-db-integrity` (#852) checks a private copy when sidecars exist and validates each backup before restore. |
| Separate radio database | `/data/db/radio.db` | Dedicated SQLite store for LoRaWAN radio observations (`database/radio-migrations/ordered/0001__radio_store.sql`, managed by `osi-radio-helper/store.js` with a 512 MiB default budget and 32 MiB free-space floor). |
| Gateway identity daemon | `/usr/libexec/osi-identityd.sh`, `/usr/libexec/osi-gateway-identity.sh`, `/etc/init.d/osi-identityd` | Converges gateway EUI across concentrator hardware, UCI, and Node-RED. `gateway_identity_persist()` (`#843`) commits `device_eui*` through an isolated temporary UCI directory and unique symlink package name so identity writes never commit unrelated staged `osi-server` edits. |
| ChirpStack and codecs | `localhost:8080`, `/srv/node-red/codecs/` (10 files), `osi-chirpstack-helper` | `osi-bootstrap` provisions 3 ChirpStack applications (`OSI Sensors`, `OSI Actuators`, `OSI Field Tester`) and 10 device profiles. Codec repair (`#842`) updates the fetched protobuf `DeviceProfile` message in place (`setDeviceProfileCodec`), preserving existing KIWI and CLOVER settings. |
| Atomic payload switching | `deploy.sh`, `scripts/deploy-payload-swap.js`, `scripts/deploy-offline.sh` | Stages `flows.json`, GUI, and `osi-*` helper modules into a timestamped `payloads/<stamp>/` directory, runs deploy-time migrations with backups, and switches `payloads/active` atomically (`#636`). Early preflight refusals leave `/srv/node-red/.payload-swap.js` untouched (#851). [Later failures](../operations/damaged-farm-database.md#what-a-refused-deploy-leaves-on-the-gateway) can leave staged files. |
| Cloud transport boundary | `osi-cloud-http`, sync workers | REST over HTTPS is the only cloud-to-edge command path (edge-initiated polling); MQTT over WSS:443 carries one-way edge-to-cloud telemetry, heartbeats, status, and ACKs with TLS certificate verification enabled. |

## Two uses of Option B

The project uses “Option B” for two separate decisions.

1. **Boot-path DDL cutover (Option B in [ADR 2026-06-30](../adr/2026-06-30-schema-and-contract-ownership.md) and [refactor-program-2026.md](refactor-program-2026.md)):** Stage 0 (schema canonicalization, PR #120) and Stage 1 (deploy-time migration runner invocation via `lib/osi-migrate/`, delivering all 86 ordered migrations) are complete. Stage 2 (removing frozen inline DDL from the Node-RED `sync-init-fn` boot node) stays deferred until fleet-wide `schema_sig` convergence is proven.
2. **Contained Node-RED (Option B in [independent-architecture-review-2026-09-01.md](independent-architecture-review-2026-09-01.md)):** Keep Node-RED as protocol and timing adapters while extracting domain logic into tested `osi-*` helper modules (54 modules shipped at `6d694eff`), preserving a designed exit to a hybrid second edge process (Option C) if measured reliability or platform triggers fire.

## Guided index of architecture documents

### System maps (snapshot dated 2026-07-12)

Both editions mirror the same eight-chapter structure across `osi-os` and `osi-server`. Treat their 2026-07-12 measured counts (579 nodes, ~44 tables, unstamped seed) as historical orientation; use the verified `6d694eff` counts above and [AGENTS.md](../../AGENTS.md) for current numbers.

| Chapter | Technical edition (`system-map-technical/`) | Plain-language edition (`system-map/`) | Topic |
|---|---|---|---|
| Overview index | [system-map-technical/README.md](system-map-technical/README.md) | [system-map/README.md](system-map/README.md) | Snapshot metadata and cross-repo system summary |
| 01 | [01-big-picture.md](system-map-technical/01-big-picture.md) | [01-big-picture.md](system-map/01-big-picture.md) | End-to-end edge and cloud architecture |
| 02 | [02-edge-gateway.md](system-map-technical/02-edge-gateway.md) | [02-edge-gateway.md](system-map/02-edge-gateway.md) | Raspberry Pi OS, OpenWrt 24.10, ChirpStack, hardware layout |
| 03 | [03-edge-backend-flows.md](system-map-technical/03-edge-backend-flows.md) | [03-edge-backend-flows.md](system-map/03-edge-backend-flows.md) | Node-RED tabs, HTTP routes, scheduler, MQTT paths |
| 04 | [04-edge-database.md](system-map-technical/04-edge-database.md) | [04-edge-database.md](system-map/04-edge-database.md) | SQLite `farming.db` domains, triggers, migration ledger |
| 05 | [05-dashboard-gui.md](system-map-technical/05-dashboard-gui.md) | [05-dashboard-gui.md](system-map/05-dashboard-gui.md) | Farmer-facing React TypeScript GUI |
| 06 | [06-edge-cloud-sync.md](system-map-technical/06-edge-cloud-sync.md) | [06-edge-cloud-sync.md](system-map/06-edge-cloud-sync.md) | Outbox/inbox sync protocol, history cursors, conflict rules |
| 07 | [07-cloud-server.md](system-map-technical/07-cloud-server.md) | [07-cloud-server.md](system-map/07-cloud-server.md) | `osi-server` Spring Boot and PostgreSQL companion architecture |
| 08 | [08-operations.md](system-map-technical/08-operations.md) | [08-operations.md](system-map/08-operations.md) | Deployment mechanics, CI gates, resilience tooling |

### Runtime references and checklists

| Document | Purpose |
|---|---|
| [repo-file-locations.md](repo-file-locations.md) | Authoritative repo paths, Pi image rootfs growth, Journal V2 media cache UCI keys, and provider weather / daily agronomy store |
| [adding-a-device-type.md](adding-a-device-type.md) | Manual checklist for introducing a new `devices.type_id` (see [ADR 2026-05-28](../adr/2026-05-28-static-device-plugin-registry.md)) |

### Architecture reviews and refactor program

| Document | Purpose |
|---|---|
| [independent-architecture-review-2026-09-01.md](independent-architecture-review-2026-09-01.md) | Independent evaluation of edge/cloud runtime options recommending contained Node-RED (Option B) and Debian/Pi OS target evaluation |
| [refactor-program-2026.md](refactor-program-2026.md) | Master 2026 refactor program covering module extraction, CI ratchets, and Option B migration stages |
| [refactor-program-2026-open-decisions.md](refactor-program-2026-open-decisions.md) | Status and deferred design decisions from the 2026 refactor program |
| [refactor-program-2026-intake-2026-07-11.md](refactor-program-2026-intake-2026-07-11.md) | Program intake reviewing mobile history and rollup architecture |

### Domain design specifications and implementation plans

| Document | Domain and status |
|---|---|
| [dendrometer-analytics-v6.md](dendrometer-analytics-v6.md) | Dendrometer Analytics v6 algorithm and daily indicator design |
| [closed-loop-rdi-controller-design.md](closed-loop-rdi-controller-design.md) | Closed-loop Regulated Deficit Irrigation (RDI) shadow controller design spec |
| [closed-loop-rdi-controller-plan.md](closed-loop-rdi-controller-plan.md) | Implementation plan for the v6 shadow RDI controller |
| [per-zone-weather-source-design.md](per-zone-weather-source-design.md) | Per-zone weather source selection (`open_meteo`, `meteoswiss`, local S2120) design spec |
| [per-zone-weather-source-plan-cloud.md](per-zone-weather-source-plan-cloud.md) | Companion cloud implementation plan (Phases 1-2) for per-zone weather sources |

## Related ADRs

- [2026-05-28: Static device plugin registry](../adr/2026-05-28-static-device-plugin-registry.md)
- [2026-06-30: Schema and cross-repo contract ownership](../adr/2026-06-30-schema-and-contract-ownership.md)
- [2026-07-19: Scoped multi-user access model](../adr/2026-07-19-scoped-multiuser-access-model.md)
