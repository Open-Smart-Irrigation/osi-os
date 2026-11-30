# OSI OS and OSI Server architecture

> Snapshot date: **2026-11-30** (`osi-os` `origin/release/0.8.5`, `osi-os` `main`, `osi-os` `edge/rewrite` at `fc1d5a900`, and `osi-server` `origin/main`). Counts drift as features land; operational rules live in [AGENTS.md](../../AGENTS.md) and `osi-server/AGENTS.md`.

OSI splits farm irrigation into two repositories with a strict authority boundary. **OSI OS** runs on a Raspberry Pi gateway at the farm and holds the canonical state of every sensor, zone, schedule, and valve. **OSI Server** runs in the cloud as an asynchronous mirror that adds multi-farm dashboards, weather forecasting, AquaCrop water-balance predictions, and optional SMS or RF planning tools.

Everything required to measure fields and actuate water valves works with no internet connection. When connectivity returns, the gateway pushes changes upward and pulls cloud-originated edits downward as pending commands. The cloud proposes; the gateway validates and applies.

This document covers the production architecture shipped in **OSI OS v0.8.5** and current **OSI Server**, the intervening **0.9 (`main`)** line, and the in-progress **OSI OS 1.0 Go backend rewrite** on `edge/rewrite`.

## Release lines at a glance

Three active edge code lines exist in `osi-os` alongside one cloud line in `osi-server`:

| Line | Branch / ref | Edge runtime | Schema & modules | Status |
|---|---|---|---|---|
| **v0.8.5** | `origin/release/0.8.5` | Node-RED 3.1.15 (`1.93 MB` `flows.json`, 771 nodes, 166 HTTP routes) | 82 ordered SQLite migrations, 51 `osi-*` modules | Shipped field release (atomic payload switch, corrupt-flows recovery, `PRAGMA integrity_check` gate, zone version checks, Tailscale `START=99` boot fix) |
| **0.9 line** | `main` | Node-RED 3.1.15 (`1.71 MB` `flows.json`, 777 nodes, 166 HTTP routes) | 85 ordered migrations, 53 `osi-*` modules (adds `osi-clover-soil`, `osi-command-ingress`, `osi-daily-scheduler`) | Pre-1.0 development line; supplies the final differential oracle for 1.0 |
| **1.0 (Go)** | `edge/rewrite` (324 commits ahead of `main`) | Static Go binary `osi-edge` (`CGO_ENABLED=0`, 24.8k LOC + 9.0k test LOC) beside Node-RED via `osi-backend` | Shares `farming.db` + pinned `run-sync-init.js` boot runner; 21/166 HTTP routes, 3/15 timers, 2/7 uplinks ported | Half-finished; G1 slice, full valve control, boot runner, packaging, and differential/mutation harness built; sync, history, journal, and remaining sensor decoders planned |
| **OSI Server** | `osi-server` `origin/main` | Spring Boot 3.4.3 (Java 17 source / JRE 21), embedded React + Terra UI, Python FastAPI sidecars | PostgreSQL 16 with 137 Flyway migrations | Production cloud platform (`osicloud.ch` and test host `server.opensmartirrigation.org`) |

## End-to-end system topology

```mermaid
flowchart LR
    subgraph Field["Farm field (LoRaWAN, works offline)"]
        S["Sensors (Soil tension, VWC, Dendro, Weather, Rain, SDI-12)"]
        V["Valves (STREGA Gen1/2, Milesight UC512)"]
    end

    subgraph Edge["OSI OS v0.8.5 Gateway (Raspberry Pi, OpenWrt 24.10 · Canonical)"]
        CONC["ChirpStack Concentratord (SX130x HAT)"]
        CS["ChirpStack v4 (:8080 HTTP/gRPC) + Redis"]
        LMQTT["Local Mosquitto (application/+/device/+/event/up)"]
        ID["osi-identityd + UCI + Tailscale (START=99)"]
        NR["Node-RED 3.1.15 (:1880 LAN · 23 tabs, 166 routes, 51 osi-* modules, /gui)"]
        DB[("SQLite /data/db/farming.db (WAL, 1 FIFO conn, 82 migrations)")]

        CONC --> CS
        CS --> LMQTT --> NR
        NR -. "gRPC downlinks" .-> CS
        ID --> NR
        NR <--> DB
    end

    subgraph Cloud["OSI Server (Docker Compose · Mirror)"]
        CADDY["Caddy Reverse Proxy (TLS :443)"]
        CMQTT["Mosquitto (:8883 TLS / :9001 WSS)"]
        SB["Spring Boot 3.4.3 (:8080 · Sync, History, Analytics, SMS, Embedded React + Terra UI)"]
        PG[("PostgreSQL 16 (137 Flyway migrations)")]
        PRED["Prediction Service (:8090 FastAPI · AquaCrop-OSPy + optional FAO :8091)"]
        WX["Weather Stack (OpenAgri + MongoDB, MeteoSwiss, Open-Meteo)"]
        OPT["Optional Profiles (RF Planner, Journal MinIO + ClamAV, Validation)"]

        CADDY --> SB
        CADDY --> CMQTT
        CMQTT --> SB
        SB <--> PG
        SB <--> PRED
        SB <--> WX
        SB -.-> OPT
    end

    S -->|"LoRaWAN uplinks"| CONC
    CONC -->|"LoRaWAN downlinks"| V
    NR <-->|"REST/HTTPS (30 s events & commands, 60 s history, 6 h bootstrap)"| CADDY
    NR -.->|"MQTT/WSS:443 (edge -> cloud telemetry, heartbeat, status, ACK only)"| CADDY
```

## Current state: OSI OS v0.8.5 (edge gateway)

### Operating system, hardware profiles, and boot sequence

OSI OS is a buildable OpenWrt 24.10 firmware image with two git submodules: upstream OpenWrt ([openwrt/](../../openwrt)) and the ChirpStack/Node-RED packaging feed ([feeds/chirpstack-openwrt-feed/](../../feeds/chirpstack-openwrt-feed)). Hardware-specific runtime overlays live under [conf/](../../conf):

- `full_raspberrypi_bcm27xx_bcm2712` targets Raspberry Pi 5 (`arm64`) and is the canonical source of truth for every runtime payload file.
- `full_raspberrypi_bcm27xx_bcm2709` targets Raspberry Pi 4/3/2 (`armv7`) and mirrors `bcm2712` byte-for-byte, gated by `scripts/verify-profile-parity.js`.
- `full_raspberrypi_bcm27xx_bcm2711` (`arm64` Pi 4) was added on `edge/rewrite` for the 1.0 test lane.

Fresh full images format their overlay as `ext4` so `90_osi_rootfs_grow` and `osi-rootfs-resize` expand a 14.3 GiB root image to fill larger SD cards online; existing F2FS installs are left unconverted. On first boot, OpenWrt `uci-defaults` scripts configure UCI (`osi-server.cloud.*`), copy the pre-stamped seed database to `/data/db/farming.db` only when absent, and seed `/srv/node-red/`. Then `osi-bootstrap` (`START=99`) waits for ChirpStack and runs `chirpstack-bootstrap.js`, creating the tenant, `Sensors` and `Actuators` applications, and per-family device profiles before writing their UUIDs to `/srv/node-red/.chirpstack.env`.

Two runtime safeguards shape v0.8.5 operations:

1. **Identity ownership:** `osi-identityd` owns the canonical 16-hex uppercase `DEVICE_EUI` after boot via `usr/libexec/osi-gateway-identity.sh` and UCI. During an identity transition, link and sync builders fail closed rather than substituting a cached candidate EUI.
2. **Tailscale boot isolation (v0.8.5):** Stock Tailscale 1.80.3-r1 ran `tailscaled --cleanup` unbounded at `START=80`, blocking ChirpStack and Node-RED if cleanup hung. OSI OS ships a pinned `/etc/init.d/tailscale` that caps cleanup at 15 s and moves startup to `START=99`.

### On-device service stack

Five local services cooperate on the Pi:

| Service | Port / interface | Role |
|---|---|---|
| **ChirpStack Concentratord** | Unix domain socket | Drives the SX130x LoRaWAN concentrator HAT. |
| **ChirpStack v4** | `:8080` (HTTP + gRPC) | LoRaWAN Network Server: OTAA joins, frame decryption, deduplication, downlink queues, device/profile registry (SQLite in WAL mode with 5 s busy wait). |
| **Redis** | localhost | Ephemeral LoRaWAN session and deduplication store for ChirpStack. |
| **Mosquitto (local)** | localhost | Bridges ChirpStack uplinks (`application/+/device/+/event/up`) to the edge backend. Hardcoded application UUIDs are forbidden because every gateway generates unique UUIDs at bootstrap. |
| **Node-RED 3.1.15** | `:1880` (LAN) | Application server, REST API (`/api/*`, `/auth/*`), irrigation scheduler, sync engine, and static host for the farmer React dashboard (`/gui`). |

The Node-RED editor and admin API are disabled by default (`httpAdminRoot: false` in [settings.js](../../feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js)). `uiHost` stays unset so LAN browsers keep access to `/gui` and `/api`.

### Node-RED backend, extracted modules, and atomic deploys

In v0.8.5, Node-RED runs a single 1.93 MB `flows.json` organized into 23 tabs (20 active, 3 disabled dev/simulation tabs), 314 function nodes, 33 periodic injects, and 166 HTTP routes:

- **Core API and control:** Authentication (13 routes), Device Management (65), Valve Control (8), System Admin (9), Account Link (4), OSI-Server Cloud Integration (3).
- **Agronomy, history, and field records:** History API (23 routes), Dendrometer Analytics (22), Field Journal API (17), Download Sensor Data (1; `/download/database` is permanently refused).
- **Radio ingest tabs:** Dedicated uplink tabs decode and normalize KIWI, Dragino LSN50 (soil tension, WATERMARK, Chameleon, dendrometer, rain/flow), SenseCAP S2120 weather stations, LoRain rain gauges, Milesight UC512 valves, SDI-12 multi-depth probes, STREGA valves (Gen1 and Gen2), and radio observations.

To stop `flows.json` from growing further, CI enforces a size ratchet (`scripts/verify-flows-size-ratchet.js`). New edge logic lives in unit-tested CommonJS packages under `/usr/share/node-red/osi-*` (51 modules in v0.8.5; 53 on `main`), loaded inside thin function nodes via `osiLib.require('<name>')`. Key modules include `osi-db-helper` (single shared SQLite connection with a FIFO queue), `osi-valve-control` and `osi-command-ledger` (idempotent valve actuation and Gen1/Gen2 radio schedules), `osi-history-router` and `osi-history-sync-helper`, `osi-cloud-http` (enforcing TLS for every non-loopback cloud call), `osi-dendro-analytics`, `osi-zone-env`, and `osi-irrigation-policy`.

Since v0.8.3, `deploy.sh` checks `/data/db/farming.db` with a read-only `PRAGMA integrity_check`, runs pending migrations offline while Node-RED is stopped, and flips `/srv/node-red/payloads/active` via a single atomic symlink rename so an interrupted deploy never leaves mixed flows, GUI assets, and helper modules. For flaky cellular or Tailscale links, `scripts/deploy-bundle.sh` and `deploy-offline.sh` push a self-contained bundle and execute detached under `setsid`.

### Edge SQLite database and schema control

Canonical state lives in `/data/db/farming.db` (WAL mode, `foreign_keys=ON`, `busy_timeout=5000`, `synchronous=NORMAL`), accessed through one serialized connection in `osi-db-helper` so overlapping valve commands and uplinks cannot corrupt the database or trigger SQLite lock races.

The schema ([database/seed-blank.sql](../../database/seed-blank.sql)) spans over 100 tables across six domains:

1. **Identity and farm layout:** `users`, `farms`, `irrigation_zones`, `user_zone_assignments`, `user_plot_assignments`, `installation_identity`, `gateway_locations`, `app_settings`.
2. **Devices and telemetry:** `devices`, `device_data` (canonical readings including `swt_1..3`), `chameleon_readings`, `chameleon_calibrations`, `watermark_readings` (edge-local diagnostics), `watermark_calibrations`, `dendrometer_readings`, `dendrometer_daily`, `tensiomark_observations`, `sdi12_transmissions`, `rain_observations`, `weather_station_hours`.
3. **Irrigation and valve safety:** `irrigation_schedules`, `irrigation_policies`, `irrigation_runtime_state`, `irrigation_occurrences`, `irrigation_events`, `valve_settings`, `valve_schedules`, `valve_schedule_pushes`, `valve_once_dispatch_intents`, `valve_actuation_expectations`, `actuator_log`.
4. **History and analysis:** `history_workspaces`, `history_card_preferences`, `history_channel_rollups`, `analysis_views`, `zone_daily_environment`, `zone_daily_agronomy`, `zone_daily_recommendations`.
5. **Field journal:** `journal_entries`, `journal_plots`, `journal_v2_*` (replicated plots, crop cycles, entry heads, conflicts, attachments).
6. **Sync state:** `sync_link_state`, `sync_outbox`, `sync_inbox`, `applied_commands`, `command_ack_outbox`, `sync_cursor`, `sync_history_cursors`, `sync_history_dirty_keys`, `sync_history_segments`, `sync_history_quarantine`.

Schema evolution follows two strict rules:

- **Ordered migration runner (`lib/osi-migrate`):** Every new schema change ships as a checksummed SQL file in `database/migrations/ordered/` (82 in v0.8.5, 85 on `main`), classified as `additive`, `destructive` (requires stopped writers, backup, and FK-off fence), or `data`. Bundled seed DBs ship pre-stamped at the migration head with `schema_object_fingerprints`.
- **Boot-DDL freeze:** The legacy `sync-init-fn` boot node in `flows.json` (which still executes 150 idempotent setup statements and recreates 30 sync triggers) is frozen against new schema behavior; `scripts/verify-runtime-schema-parity.js` fails CI if flows diverge from `seed-blank.sql`.

### Farmer dashboard (React GUI)

The gateway serves a React 18 + TypeScript + Vite application ([web/react-gui/](../../web/react-gui)) from `/usr/lib/node-red/gui` at `:1880/gui`. It uses `swr`, `axios`, `react-router-dom`, `i18next` (English, Swiss German, French, Italian, Spanish, Portuguese, and Luganda locales), `leaflet` for maps, and `@osi/history-uplot` plus `echarts`/`recharts` for sensor history and cross-zone analysis. Farmers authenticate locally with HMAC-signed JWTs and bcrypt passwords (linked accounts verify offline against `bcrypt(password::installation_uuid)` or legacy `bcrypt(password::DEVICE_EUI)` without syncing cloud password hashes).

## Edge-cloud sync protocol

Sync is defined by JSON schemas and golden vectors owned by `osi-os` under [docs/contracts/sync-schema/](../contracts/sync-schema) and vendored into `osi-server` for CI parity verification. Every cross-boundary record carries stable identifiers (`user_uuid`, `zone_uuid`, `gateway_device_eui`, `sync_version`) and uses `deleted_at` tombstones instead of hard deletes.

```mermaid
sequenceDiagram
    autonumber
    participant Sensor as LoRaWAN Sensor / Valve
    participant Edge as OSI OS Gateway (Canonical)
    participant Cloud as OSI Server (Mirror)
    participant User as Cloud Browser

    Sensor->>Edge: LoRaWAN uplink (via ChirpStack + local MQTT)
    Edge->>Edge: Commit to farming.db (SQLite trigger appends sync_outbox)
    Edge-->>Cloud: MQTT WSS:443 telemetry / status / heartbeat (edge -> cloud only)
    Edge->>Cloud: POST /api/v1/sync/edge/events (every 30 s)
    Cloud->>Cloud: Validate schema, canonical hash, watermark -> commit Postgres mirror
    Cloud-->>User: STOMP/SockJS WebSocket update

    User->>Cloud: Edit zone / valve / calibration
    Cloud->>Cloud: Persist pending DeviceCommand (mirror unchanged for protected ops)
    Edge->>Cloud: GET /api/v1/sync/gateways/{eui}/pending-commands (every 30 s)
    Cloud-->>Edge: Leased commands
    Edge->>Edge: Dedupe (sync_inbox + effect_key), version check, apply locally
    Edge-->>Cloud: MQTT command_ack (fast lane) + REST ACK batch (30 s)
    Edge->>Cloud: Authoritative state event / bootstrap -> mirror converges
```

### Transport separation

- **REST over HTTPS (primary, bidirectional, always edge-initiated):** Handles account linking (`POST /auth/local-sync`), hourly token refresh (`POST /auth/refresh-sync`), 30 s outbox event delivery (`POST /api/v1/sync/edge/events`), 30 s pending-command polling (`GET /api/v1/sync/gateways/{eui}/pending-commands`), 30 s command ACK batches, 60 s history shadow segments plus 300 s hash manifests, 6-hourly full bootstrap snapshots (`POST /api/v1/sync/edge/bootstrap`), Chameleon calibration lookups, and Journal V2 replication.
- **MQTT over WSS:443 (edge → cloud only):** Publishes `devices/{eui}/heartbeat` (60 s), `telemetry` (per uplink), `status` (on valve change), and `command_ack` (low-latency ACK mirror). The gateway never subscribes to the cloud broker, and `MqttPublisherService` on the cloud is deprecated.

### Consistency, idempotency, and protected writes

1. **Deduplication and physical safety:** Incoming commands are checked against `sync_inbox` (by command ID) and `applied_commands` (by deterministic `effect_key`) so a retried valve open never actuates twice. In v0.8.4+, cloud zone mutations also verify `sync_version` and reject stale writes or resurrections of deleted zones with an explicit `CONFLICT` ACK.
2. **Protected exact-base commands:** Calibrations and soil-depth commands (`SET_WATERMARK_CALIBRATION`, `DELETE_WATERMARK_CALIBRATION`, `SET_CHAMELEON_CONFIG`, `UPSERT_DEVICE_SOIL_DEPTHS`) stay pending on the cloud until both the edge ACK and mirror convergence (`sync_version > base_sync_version`) arrive. A super-admin downgrade fence blocks capability removal until all in-flight protected operations drain.
3. **History shadow sync:** Updates to `device_data` and daily tables mark rows in `sync_history_dirty_keys`. The edge packs segments hashed with `history-hash-v1` and sends periodic manifests; invalid rows quarantine on either side rather than stalling the stream.
4. **Dead-letter isolation:** On the cloud, `SyncExceptionClassifier` routes poison events to `SyncDeadLetter` so one malformed record never blocks a gateway's outbox.

## Current state: OSI Server (cloud platform)

OSI Server (`osi-server`) is a Docker Compose monorepo fronted by Caddy (TLS termination on `:443`, routing `/api`, `/auth`, and `/ws` to Spring Boot `:8080`, and `/mqtt` to Mosquitto WebSockets `:9001`).

### Core Spring Boot monolith and embedded UIs

A single Spring Boot 3.4.3 JAR (`Java 17` source, `JRE 21` runtime) serves the REST API, WebSocket broker, background schedulers, and two Vite-built frontends compiled into `classpath:/static/` during the Gradle build:

- **Cloud dashboard (`frontend/`):** React 18 + TypeScript mirror of the edge GUI. Cloud edits on gateway-backed farms render as pending until edge ACKs arrive. `services/api.ts` bridges backend camelCase JSON to the snake_case field shapes shared with `osi-os`. Live updates stream over STOMP/SockJS WebSockets.
- **Terra Intelligence (`terra-intelligence/`):** Standalone React + Mapbox GL digital-twin view served at `/terra-intelligence/zones/<id>`. Displays field geometry, soil-moisture depth profiles, and crop visuals backed by live cloud endpoints (or demo data when opened directly).
- **Android wrapper (`android/`):** Kotlin app (`org.opensmartirrigation.osiserver`) wrapping the web experience for mobile users.

The Spring backend is organized into domain packages under `org.osi.server.*`:

| Domain group | Key packages | Responsibility |
|---|---|---|
| **Sync & commands** | `sync/`, `sync/history/`, `command/`, `desiredstate/`, `outgoing/`, `capability/`, `recovery/` | Event/bootstrap/history ingest, canonical hashing, dead letters, resource watermarks, command leasing, protected-command fences, and desired-state reconciliation. |
| **Telemetry & devices** | `mqtt/`, `telemetry/`, `device/`, `zone/`, `zonemutation/`, `zoneread/`, `valve/`, `gateway/`, `watermark/`, `chameleon/` | Paho MQTTv5 inbound routing, per-gateway broker credential provisioning, mirrored devices/zones/field geometry, via.farm Chameleon calibration cache + recompute, WATERMARK calibration mirror. |
| **History & analysis** | `history/`, `analysis/`, `analytics/`, `channels/`, `agronomy/`, `soil/` | Cloud twin of edge history and cross-zone analysis, weather resolution chain (zone source / MeteoSwiss → OpenAgri → AgroMonitoring → Open-Meteo), cloud-only ET0 (FAO-56 Penman-Monteith / Hargreaves-Samani), Dendro v6 `TWD_rel`, RDI and partner-institute shadow controllers, SoilHive OAuth2 soil profiles. |
| **Prediction & advisory** | `prediction/`, `sms/`, `irrigation/` | Orchestrates Python prediction runs (live, shadow, and FAO reference tracks), admin-gated SMS irrigation advisories (BudgetSMS / `sms.ug`, off by default, dry-run unless explicitly armed), cloud mirror of conditional irrigation policies (`conditional_irrigation_v1`, never evaluating conditions in Java). |
| **Security, ops & extensions** | `security/`, `user/`, `scopedaccess/`, `settings/`, `retention/`, `journal/`, `workrequest/`, `planner/` | JWT auth, Bucket4j IP/route rate limiting, `FLEET_READER` and scoped multi-gateway access, uncached runtime toggles in `app_settings`, gated raw-telemetry retention jobs, Journal V2 + S3 attachments, work-request intake/Forge API, and RF planner proxy. |

### Data stores and sidecar microservices

PostgreSQL 16 (managed strictly by Flyway with `ddl-auto: validate` and 137 immutable migrations on `origin/main`) stores all mirrored farm state, history rollups, pending commands, predictions, and audit logs. Alongside Postgres and Mosquitto (`:8883` TLS / `:9001` WSS with auto-generated CA certs), `docker/docker-compose.yml` orchestrates specialized sidecars:

- **Prediction service (`:8090`, Python FastAPI + uvicorn):** Runs **AquaCrop-OSPy** daily root-zone water-balance simulations per field spatial unit, nudged by sensor observations (`RuleBasedAssimilator` behind an `OpenDAAdapterStub` boundary) and optimized via Pyomo + HiGHS. Supports dual-track shadow evaluation (ParFlow+CLM adapter) and an optional **FAO-56 reference service (`:8091`)**.
- **Weather stack (`openagri-weather` + `openagri-mongodb`):** Local weather ingestion and caching backing `WeatherResolver`.
- **Optional Compose profiles (off by default):**
  - `planner` (`planner-service`): Python RF LoRaWAN coverage and terrain-profile planner.
  - `journal-attachments` (`journal-minio`, `journal-clamav`, `journal-scanner`): Server-side S3 object storage with antivirus scanning for field journal media; browsers and gateways never receive bucket credentials.
  - `validation` (`prediction-validation`): Offline evaluation harness for prediction models.

Production hosts (such as the 4 CPU / 4 GB VPS) never build Docker images on-host; GitHub Actions publishes immutable `sha-<short>` images to GHCR for pull-and-recreate rollouts. Customer-specific branding and overlays live on overlay-thin `customer/<name>` branches run as isolated Compose projects with independent PostgreSQL databases.

## Planned and half-finished state: OSI OS 1.0 (Go backend rewrite)

On `edge/rewrite` (324 commits ahead of `main`, tracked as public draft PR `#784`), OSI OS is replacing the Node-RED runtime with a compiled, dependency-free Go binary named **`osi-edge`**. The motivation is operational reliability on constrained Raspberry Pi hardware: removing the Node.js/Node-RED runtime footprint, eliminating dynamic flow-graph failure modes, enforcing compile-time type safety, and packaging the edge backend as a single static executable (`CGO_ENABLED=0`) for both `arm64` (Pi 5 / 64-bit Pi 4) and `armv7` (Pi 4/3/2).

The 1.0 release keeps the database schema, HTTP API, React GUI, MQTT topics, ChirpStack integration, and OSI Server sync contract unchanged. OSI Server does not need a protocol rewrite to talk to a 1.0 gateway.

### v0.8.5 vs. v1.0 runtime and rollback flow

```mermaid
flowchart TD
    SW["/usr/sbin/osi-backend use edge|node-red (writes /etc/osi-backend atomically)"]
    TLS["Pre-switch check: osi-edge tls-check"]
    SW -->|"target = edge"| TLS
    TLS -->|"pass"| INIT["/etc/init.d/osi-edge (procd)"]
    TLS -->|"fail (abort)"| KEEP["Stay on Node-RED (no change)"]
    SW -->|"target = node-red"| NR["Node-RED 3.1.15 (:1880)"]

    INIT --> BOOT["/usr/libexec/osi-boot/run-sync-init.js (pinned sync-init-fn under Node, 30 s timeout)"]
    BOOT -->|"exit 0 or 1"| GO["/usr/bin/osi-edge (Static Go binary, CGO=0)"]
    BOOT -->|"timeout, crash, or pin mismatch"| FALL["Detached fallback worker -> osi-backend use node-red --reason boot-runner"]
    FALL --> NR

    subgraph GoRuntime["osi-edge internal runtime (:1880)"]
        SEL["backend_selection.go (polls /proc every 5 s; yields if Node-RED starts)"]
        HTTP["Express-compatible HTTP router + /gui static server"]
        MQTT["Local MQTT 3.1.1 ingest + Cloud MQTT 5 publisher"]
        GRPC["ChirpStack v4 gRPC client + Valve timers"]
        PARITY["JS/SQLite parity layer (jsvalue, jsdate, jscollate ICU 75.1, nodeTextDriver)"]
        SQL["modernc.org/sqlite 3.45.1 (1 FIFO conn + db_watchdog)"]
    end

    GO --> GoRuntime
    SQL <--> DB[("/data/db/farming.db (shared WAL schema)")]
    NR <--> DB
```

### Target 1.0 runtime architecture

The 1.0 architecture introduces four deliberate structural patterns so gateways can adopt Go incrementally and roll back safely:

1. **Dual-backend mutual exclusion (`osi-backend`):** Both Node-RED and `osi-edge` use port `:1880`, `/data/db/farming.db`, and the same MQTT client IDs (`nodered` locally, gateway EUI in cloud). `/usr/sbin/osi-backend use edge|node-red` atomically writes `/etc/osi-backend`, stops and disables the outgoing service, verifies every process has exited, and starts the target. Before permitting a switch to `edge`, it executes `osi-edge tls-check` to confirm cloud broker TLS verification passes. Inside `osi-edge`, `backend_selection.go` polls `/proc` every 5 s and stays idle or cancels its own context if a Node-RED process appears or `/etc/osi-backend` changes.
2. **Standalone boot runner (`run-sync-init.js`) with automatic fallback:** For 1.0, Go does **not** port the frozen `sync-init-fn` boot DDL node. Instead, `etc/init.d/osi-edge` runs `/usr/libexec/osi-boot/run-sync-init.js` once per boot under Node (with a 30 s default timeout, executing the SHA-256-pinned `sync-init-fn` body verbatim against the same native `node_sqlite3.node` addon and `osi-db-helper`). If the boot runner crashes, times out, or refuses a pin mismatch, a detached fallback worker automatically invokes `osi-backend use node-red --reason boot-runner`, records the failure in `/data/osi-backend/fallback.log`, and restores Node-RED across reboots. A later post-1.0 step ("Option B") can retire the boot runner once inline boot DDL is replaced by `lib/osi-migrate`.
3. **Single static binary with pure-Go SQLite (`modernc.org/sqlite` v1.29.0 / SQLite 3.45.1):** `edge/go/cmd/osi-edge` compiles to one static binary embedding HTTP routing (Express-compatible case-insensitive matcher), `/gui` static asset serving with byte ranges, ChirpStack v4 gRPC client, local MQTT 3.1.1 subscriber (`paho.mqtt.golang`), cloud MQTT 5 publisher (`paho.golang` + WebSocket/TLS), calendar and interval timers, and a shared single-connection FIFO SQLite pool (`SetMaxOpenConns(1)`) matching `osi-db-helper` pragmas plus a deadlock watchdog (`db_watchdog.go`).
4. **JavaScript/SQLite parity layer (`edge/go/internal/*`):** Because existing databases, sync hashes, and UI clients depend on subtle V8/Node-RED behaviors, `osi-edge` isolates compatibility primitives in dedicated internal packages:
   - `internal/jsvalue`, `internal/jsnum`, `internal/jsdate`, `internal/jstimezone`, `internal/jscollate` (reproducing V8 type coercion, ISO date parsing, host TZ detection, and ICU 75.1 `localeCompare` root collation for schedule ordering).
   - `sqlite_text.go` (`nodeTextDriver`, matching `node-sqlite3` text decoding for every SQLite storage class).
   - `internal/auth` (byte-compatible HMAC JWTs and bcrypt offline verifiers) and `internal/canon` (canonical payload hashing matching `SyncPayloadCanonicalizer`).
   - `internal/cloudmqtt` (persistent MQTT 5 session state, keepalive, TLS verification, and outage PUBACK recovery).
   - `internal/procfence` (fencing side effects if a scheduler fault occurs, exiting cleanly for procd respawn just like Node-RED).

### Differential and mutation verification harness

Rather than rewriting by hand from specs, the 1.0 effort treats Node-RED as an executable oracle (`edge/harness/`):

- **T1 cassette replay (`record.js`, `oracle-node-red.js`):** Records HTTP requests, MQTT uplinks, timer ticks, cloud MQTT 5 packets (via Podman Mosquitto), ChirpStack gRPC calls, and full per-table SQLite diffs against Node-RED, then replays identical inputs against `osi-edge` (via `OSI_EDGE_TEST_HOOKS=1` endpoints `/__test/ready`, `/__test/settle`, `/__test/timer/<name>`). Any unexplained diff fails.
- **Byte-exact vectors (`edge/vectors/`):** Generated directly from the shipped JavaScript for auth tokens, canonicalization, history hashes, SQLite engine edge cases, and gateway `Intl`/TZ behavior.
- **Dispatch inventory and mutation testing (`DISPATCH-INVENTORY.md`, `inventory-mutate.js`):** Systematically mutates inputs and database column storage classes across valve dispatch and auth paths to prove Go matches Node-RED's exact error codes, refusal order, and side-effect boundaries.
- **QEMU arm64 Pi 5 emulator comparison (`edge/emulator/compare.py`):** Boots full factory images under `raspi5b` QEMU for both backends, replays 500 QoS 1 KIWI uplinks, tests mid-dispatch power cuts, measures RSS and high-water memory, and verifies MQTT 5 broker-restart recovery.

### Exact 1.0 implementation status (done vs. half-finished vs. planned)

As of `edge/rewrite` commit `fc1d5a900`, the core runtime, safety-critical valve engine, and verification infrastructure are built, while most peripheral HTTP routes, sensor decoders, and cloud REST sync loops remain to be ported:

| Subsystem | Completed on `edge/rewrite` | Remaining for 1.0 release |
|---|---|---|
| **Runtime, DB & packaging** | `osi-edge` static `arm64`/`armv7` binary, `farmDB` single-connection WAL pool + watchdog, `/gui` static server, `osi-backend` switcher, `osi-edge` procd init, `run-sync-init.js` boot runner (0 residual diffs across 23 DB sources), auto-fallback to Node-RED | Live hardware boot qualification on physical Pi 4/5 boards; port `al-link-finalize` startup recovery journal; OpenWrt image package integration |
| **Auth & settings** | `POST /auth/register`, `POST /auth/login`, `GET /api/me`, `GET/PUT /api/system/settings`, session refresh, legacy + scoped access enforcement | Remaining 10 Auth routes (user admin, password reset, scoped user management) and 9 System Admin routes |
| **Zones, devices & scheduler** | `GET/POST /api/irrigation-zones`, `PUT .../name`, `PUT .../config` (byte-exact outbox emission), `PUT .../schedule`, `GET/POST /api/devices`, `PUT .../name`, `daily-schedule-0600` calendar timer | Remaining ~59 Device Management routes (zone deletion, calibration CRUD, device delete/settings, weather station mapping, soil depths) |
| **Valve control (STREGA Gen1/Gen2)** | All 8 Valve Control routes (`GET /api/valves`, `POST /api/valve/:deveui`, cancel endpoints, schedules GET/POST, plan resend), ChirpStack gRPC downlink client, `valve-once-tick` & `valve-clock-tick` timers, STREGA uplink ack/reconciliation, conditional hold & cloud status/ACK publishes | `valve-observe-tick`, `strega-reconciliation-tick`, `conditional-due-tick` timers; UC512 valve family port |
| **Sensor uplinks** | Local MQTT 3.1.1 ingest pipeline + dedup; **KIWI** (500-message differential parity + cloud telemetry publish) and **STREGA** uplinks | **LSN50** (SWT, WATERMARK, Chameleon, dendro, rain/flow), **S2120**, **LoRain**, **UC512**, **SDI-12** decoders and narrow-waist device writer |
| **Cloud sync & account link** | Cloud MQTT 5 client (`internal/cloudmqtt`) with TLS check, telemetry publish, valve status/ACK publish, and broker-outage replay | REST sync workers (`sync-outbox-flush`, `sync-pending-commands`, `command-ack-flush`, `sync-token-refresh`, `sync-bootstrap`, `cloud-heartbeat`), 4 Account Link routes + recovery journal, Chameleon calibration worker |
| **History, dendro & field journal** | `GET /api/history/workspaces`, `internal/history` & `internal/csv` foundations | Remaining 22 History API routes, `sync-history-batch` / `sync-history-manifest` timers, 22 Dendrometer Analytics routes, 17 Field Journal API routes + `journal-v2-replication` timer |
| **0.9 oracle delta closure (`DELTAS.md`)** | Drift ledger tracking 5 post-pin `main` changes (`#768` unlink `DEVICE_MQTT_PASSWORD`, `#773` first-account admin role, `#763` zone apply capability, `#774/#775/#777` TLS/broker checks, `#778` Tailscale boot order) | Integrate and re-verify all 5 deltas against the frozen 0.9 release candidate oracle |

## Key source locations

- Edge operational source of truth: [AGENTS.md](../../AGENTS.md)
- Detailed 8-chapter system map (plain and engineering editions): [system-map/README.md](system-map/README.md) and [system-map-technical/README.md](system-map-technical/README.md)
- Edge-cloud sync contracts: [docs/contracts/sync-schema/](../contracts/sync-schema) and [docs/api/sync-endpoints.md](../api/sync-endpoints.md)
- Cloud server source of truth (sister repo): `osi-server/AGENTS.md` and `osi-server/docs/prediction/architecture.md`
- 1.0 Go rewrite codebase and specs (`edge/rewrite` branch):
  - Entry point and router: `edge/go/cmd/osi-edge/main.go`, `edge/go/cmd/osi-edge/routes.go`, `edge/go/cmd/osi-edge/backend_selection.go`
  - Scope, boot runner, and deltas: `edge/G1-SCOPE.md`, `edge/boot/INVENTORY.md`, `edge/DELTAS.md`
  - Switcher and init packaging: `edge/package/files/usr/sbin/osi-backend`, `edge/package/files/etc/init.d/osi-edge`
  - Replay and emulator harness: `edge/harness/BACKEND-CONTRACT.md`, `edge/emulator/README.md`
