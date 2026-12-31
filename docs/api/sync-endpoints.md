# Sync REST endpoints, MQTT topics and gateway telemetry

Reference detail for the edge side of the sync transport. It moved out of
`AGENTS.md` on 2026-10-22 so that harnesses which read only the start of that
file still receive its binding rules; `AGENTS.md` keeps the transport rules and
a short summary, and this page carries the same authority. The contract itself
lives in [`docs/contracts/sync-schema/`](../contracts/sync-schema/README.md).

## REST endpoints the edge calls

| Endpoint | Method | Purpose | Cadence |
|----------|--------|---------|---------|
| `/auth/local-sync` | POST | Account link + sync token | On-demand |
| `/auth/refresh-sync` | POST | Refresh sync token; renews a correctly signed expired token within the configured grace period | Hourly |
| `/api/v1/sync/edge/bootstrap` | POST | Full state snapshot upload | Every 6 h |
| `/api/v1/sync/edge/events` | POST | Outbox event delivery | Every 30 s |
| `/api/v1/sync/gateways/{eui}/pending-commands` | GET | Pull cloud-originated commands | Every 30 s |
| `/api/v1/sync/gateways/{eui}/command-acks` | POST | Command ACK batch | Every 30 s |
| `/api/v1/sync/edge/history/batches` | POST | Durable history batch | Every 30 s |
| `/api/v1/sync/edge/history/manifests` | POST | History manifest | Every 300 s |
| `/api/v1/sync/gateways/{eui}/environment-bundles` | GET | Zone environment | On-demand |

`/api/v1/sync/gateways/{eui}/status` and `/reconciliation` are cloud diagnostics; the edge never calls them, nor the legacy `/api/v1/devices/claim-bulk`.

An unlinked gateway (no `osi-server.cloud.mqtt_password`, so Node-RED starts
with an empty `DEVICE_MQTT_PASSWORD`) sends none of these except
`/auth/local-sync`, which links it. `osi-cloud-http` refuses every request
whose path contains `api/v1/sync/`, `api/v2/journal/` or `auth/refresh-sync`,
also under a base path, with error code `gateway_unlinked`, and the cloud
MQTT guards drop every message. A linked gateway refuses the same requests
at send time while a link, an unlink or an identity change waits for the
Node-RED restart (account journal, queued account restart request or
identity sentinel), with `account_restart_pending`, and with
`account_gate_unavailable` when that check cannot be loaded or run. The
http nodes report these as transport failures (status 0), for example in
`lastHistorySyncError` or a journal replication error. One route stays open on purpose: support
work requests (`/api/v1/support/edge/work-requests`), which the farmer starts
and which carry only the support request. Unlinking requires an enabled
gateway admin; on a gateway without an enabled admin, the enabled, linked
account that is not a viewer may unlink it (#766).

Cloud endpoints require TLS (the cloud endpoint scheme policy). `osi-cloud-http`
sends to an `http:` address only when its host is loopback (`127.0.0.0/8`,
`::1`, `localhost`). The zone environment summary has its own transport and
applies the same rule. Any other plain address is refused before a request is
sent, with error code `cloud_endpoint_scheme`; the http nodes report it as a
transport failure (status 0). The first refusal of a start is logged once,
naming the fix: relink the gateway with its `https` address.
`osi-server.cloud.allow_private_target` does not change this. With it set, the
account-link form accepts a plain address for any host, and the link request
is then refused unless the host is loopback.

The cloud accepts an expired sync token on `/auth/refresh-sync` only, up to the
configured `jwt.sync-refresh-grace-ms` limit (365 days by default). Other sync
routes still require an unexpired token. Refresh refuses any token revoked by
an active cloud unlink; reclaiming does not restore a revoked token. It also
refuses an expired token that a newer token presented at bootstrap has
superseded; an unexpired token is not checked for supersession. Password changes
and force-sync do not revoke tokens. A deployed gateway retries refresh hourly
and recovers after the cloud upgrade without an edge change. A manual account
re-link is needed when the token is past the configured grace period, the
gateway was unlinked in the cloud, or the local database was restored from a
backup and its token is both expired and superseded.

## Cloud to edge command types

Delivered via pending-commands:
`UPSERT_ZONE`, `DELETE_ZONE`, `UPSERT_SCHEDULE`, `UPDATE_SCHEDULE`, `UPSERT_ZONE_CONFIG`, `UPSERT_ZONE_LOCATION`, `ASSIGN_DEVICE_TO_ZONE`, `REMOVE_DEVICE_FROM_ZONE`, `UPSERT_DEVICE_FLAGS`, `UNCLAIM_DEVICE`, `SYNC_LINKED_AUTH`, `FORCE_EDGE_SYNC`, `VALVE_COMMAND`, `SET_LSN50_*`, `SET_KIWI_*`, `SET_STREGA_*`, `SET_FAN`, `REBOOT`, `REGISTER_DEVICE`, `UPSERT_ZONE_NAME`, `UPSERT_DEVICE_NAME`.

WATERMARK cloud parity adds four protected exact-base commands:
`SET_WATERMARK_CALIBRATION`, `DELETE_WATERMARK_CALIBRATION`,
`SET_CHAMELEON_CONFIG`, and `UPSERT_DEVICE_SOIL_DEPTHS`. An applied write stays
pending until both the authoritative acknowledgement and mirror convergence
arrive, in either order. A definitive non-application acknowledgement settles
without mirror convergence. The cloud never updates the confirmed edge-owned
value when it queues a command. Effect keys, base rules and deploy order:
[WATERMARK cloud parity](../sync/watermark-cloud-parity.md).

`UPSERT_ZONE_NAME` and `UPSERT_DEVICE_NAME` are applied by
`entity-name-command-apply-fn`. Cloud main does not issue them yet; when it
does, only to a gateway that reported `entity_name_commands_v1`.

## Edge rename routes

Local dashboard to gateway, HMAC bearer:
`PUT /api/irrigation-zones/:id/name` answers
`200 { id, zone_uuid, name, sync_version, changed }`, and
`PUT /api/devices/:deveui/name` answers
`200 { deveui, name, sync_version, changed, chirpstack }` with `chirpstack` in
`updated` / `failed` / `skipped`. Both answer `400 { message, reason }` with a
reason code from the shared name rule in `osi-entity-name`, which is also what
zone create, device create, `REGISTER_DEVICE` and both `UPSERT_ZONE` paths
apply. The `chirpstack` update is best effort, and its read and its write share
one 5 s gRPC budget instead of the 20 s default: a ChirpStack that accepts the
connection and never answers costs the caller five seconds in total, not five
per call.

## Sync capabilities the edge reports

Built identically by `sync-bootstrap-build`, `al-link-build-req` and
`sync-force-build`: `linked_auth_sync_v1`,
`force_edge_sync_v1`, `installation_recovery_v1`, `installation_locations_v1`,
`entity_name_commands_v1`, `zone_config_weather_source_v1`,
`zone_config_stage_started_on_v1`, `watermark_v1`,
`chameleon_config_commands_v1`, `device_soil_depth_commands_v1`,
`conditional_irrigation_v1`, `zone_apply_versioned_v1`, and `field_journal_v1` when the journal is enabled. `watermark_v1` covers the
calibration resource, its set/delete commands, snapshots, and events. The other
two tokens independently gate their named exact-base device commands. Two
tokens are conditional on their backing module loading: the list drops
`conditional_irrigation_v1` while `osi-irrigation-policy` cannot load, and
drops `zone_apply_versioned_v1` while `osi-zone-commands` does not expose the
version-checked legacy zone apply (`applyLegacyZoneCommand`). The cloud
offers cloud-side zone editing only to a gateway that reported
`zone_apply_versioned_v1` or runs a stable version >= 0.8.4. The cloud
reads the list as `gatewayIdentity.syncCapabilities()`. It puts `weatherSource`
into `UPSERT_ZONE` and `UPSERT_ZONE_CONFIG` only for a gateway that reported
`zone_config_weather_source_v1`, and `stageStartedOn` only for one that
reported `zone_config_stage_started_on_v1`. The edge itself, on every zone
update event and in the bootstrap and force-sync snapshots, sends `weather_source` only when the stored value is not
`auto` or (update event only) changed in that update, never as an unconditional
default -- see "Zone weather_source" in `docs/contracts/sync-schema/README.md` and
the deploy-order note there. `stage_started_on` is an ordinary zone field: every
zone update event and both snapshots carry it, null when unset (see "Zone
`stage_started_on`" in the same README).

## MQTT broker and topics (edge to cloud only)

Broker: `${OSI_CLOUD_BROKER_URL}` in the "OSI Cloud Broker" node, set by
`node-red.init` from `osi-server.cloud.mqtt_broker_url`, else
`wss://<osi-server.cloud.server_host>/mqtt`, else the default
`wss://server.opensmartirrigation.org/mqtt`. The connection verifies the
server certificate (`verifyservercert` is the literal boolean `true` on the
node; `scripts/verify-communication-contract.js` pins it). If the broker
serves a certificate that does not verify, the gateway retries on the usual
reconnect interval and recovers by itself once a verifying chain is served;
cloud REST traffic verifies the same way.

A stored `ws://` or `mqtt://` broker address is used only for a loopback host.
The scheme is read without regard to letter case; any other scheme that is
not TLS counts as plain. Any other stored value that `node-red.init` does not
use as given is treated the same way, a value without a scheme or with
whitespace or a control character included: it is ignored with one warning
that does not print the value, and `wss://<server_host>/mqtt` takes over.
Without a `server_host`, the default broker takes over only when the ignored
value named the default broker's host, letter case aside; otherwise the
gateway gets the broker name that never resolves until it is relinked,
because its credential belongs to another cloud. Whenever a stored value is
not used, a literal broker address in an older `flows.json` is replaced by
the broker chosen at start. Account link refuses such an address in the
cloud's reply, and one with whitespace or a control character inside it. It
reads the address the way the MQTT client does as well, so none is stored.

All topics use the prefix `devices/{eui}/`:

| Suffix | Payload | Cadence |
|---|---|---|
| `heartbeat` | CPU, memory, firmware | 60 s |
| `telemetry` | Sensor readings | Real-time |
| `status` | Valve state | On change |
| `command_ack` | Command result | Per command |

## Heartbeat error counters

Error-counter heartbeat fields: catch nodes feed `Record Error` (`global.error_counts`); `Gather Edge Health` copies them into `edge_health`, and the heartbeat carries `health.errors_total` / `health.errors_last_at`.

A request that a token guard rejected with 401 (missing, invalid or expired token, tagged `msg._osiAuthFailure`) is not counted (#462). It leaves `errors_total` and `health_state` unchanged and shows only as a rate-limited warning in the gateway log. Untagged errors, including 401s in the cloud sync flows, still count.

The farm database state sets `health_state` from the first heartbeat after a start (`checking` until the read-only check answers, then its verdict). A fault, one of `sqlite_driver_unavailable`, `sqlite_module_conflict`, `database_damaged`, `database_missing_core_tables`, `database_missing` or `database_unreadable`, replaces every other state, `crash_looping` and the payload states `held` and `unverified` included. `database_checking` and `database_not_checked` replace only `healthy`. `GET /api/system/stats` carries the same state in its `database` object. States and causes: [farm-database-startup-check.md](../operations/farm-database-startup-check.md).

## Fan telemetry/control

Gateway stats expose `fan_available`, `fan_mode`, `fan_value`, `fan_max` and `fan_control_mode` (`auto`, `manual`, or `null` when the kernel's thermal control cannot be observed); cloud fan control arrives as `SET_FAN`. The one implementation lives in `osi-health-helper` (`findFanControl`, `readFanState`, `applyFanSpeed`, `enforceThermalSafety`), reached through `osiLib.require('health-helper')` by Fan Control, System Stats, Build Heartbeat, Persist Gateway Health and the `SET_FAN` router. Detection prefers the `pwmfan` hwmon device (`/sys/class/hwmon/*/pwm1`, `pwm1_enable`; the Pi 5 image enables it through `dtparam=cooling_fan=okay` and `kmod-hwmon-pwmfan`) and falls back to raw `/sys/class/pwm/pwmchip2/pwm3` only when no `pwmfan` hwmon exists; raw writes fail with `EBUSY` while the driver owns the channel. A gateway without the fan (a Pi 4) reports `fan_available: false`, refuses `SET_FAN` with `fan hardware not found` and is never written to.

`pwm1_enable` does not switch the Pi 5 fan to manual control. The `step_wise` governor of `thermal_zone0` sets the cooling level whenever one of its trip targets changes, so a speed written to `pwm1` is overwritten at the next change; on a quiet board that happens within a few falling temperature ticks, which is why a manual speed used to fall back to 0. Holding a manual speed means taking the governor out of the loop, and the only way the helper does that is `policy=user_space`. The zone stays `enabled`, so the kernel's 110 C critical trip keeps acting. The helper never writes `mode=disabled`: a disabled zone runs no trips at all, the critical one included, and nothing outside Node-RED would notice.

What the helper writes:

- A speed above 0 writes `policy=user_space`, then `pwm1_enable=1` and `pwm1`. The kernel must list `user_space` in `available_policies`. The 6.6.86 images shipped before 0.9 do not, so on them a positive speed is refused with `manual_unsupported` (HTTP 503, `FAILED` acknowledgement, "manual fan speed needs the user_space thermal governor") and nothing is written. Auto and the telemetry fields work on every kernel. Pi 5 images from 0.9 build the governor in (`CONFIG_THERMAL_GOV_USER_SPACE=y`); that image and the physical fan behaviour are still to be proven on hardware.
- A speed above 0 is refused with `thermal_limit` (HTTP 409) at 75 C and above, and when the temperature cannot be read. 75 C is the top trip of the device tree and the temperature at which the safety tick takes a manual speed back, so a request above it would be cancelled at once. Max (255) is allowed below 75 C.
- Speed 0 (Auto) while the kernel already controls the fan writes nothing. The governor writes `pwm1` only when a trip target changes, so writing 0 on a settled hot board would leave the fan off until the next target change, up to the critical trip.
- Speed 0 on a manual fan hands it back: `pwm1` first (0 when the CPU is known to be below 45 C, otherwise 255), then `policy=step_wise`, then a readback of `mode` and `policy` from the zone path. The governor kept its old targets while it was out of the loop and does not rewrite a fan that its cache says is current, so the helper sets `pwm1` itself; 255 errs toward cooling. After a manual session begun at 67.5 C or above, warm hand-back can leave the fan at 255 until the CPU next crosses 75 C or reboots; convergence below that threshold is not guaranteed.
- A write that fails after the takeover starts hands the zone back through the path the takeover wrote to, even if a later lookup finds no zone. Any failed restore write, and any readback that does not show `mode=enabled` with a policy other than `user_space`, answers `restore_failed` (HTTP 500) and sets the next health tick to retry.
- A zone whose `mode` or `policy` cannot be read is treated as unsafe, never as automatic: the safety tick tries to restore it and logs `Thermal safety override FAILED` when it cannot confirm the result. `fan_control_mode` is `null` while it cannot be read.

`Persist Gateway Health` runs `enforceThermalSafety` first in every 60 s tick. It hands a manual fan back at 75 C and above or when the temperature cannot be read, with a visible `Thermal safety override` warning and `pwm1=255` first. The first tick after a Node-RED start hands any manual fan back whatever the temperature, so a manual speed does not outlive a restart of the software; a speed set before that tick is not cancelled by it.

This is a bounded check, not a proof of protection, and it needs Node-RED. While a manual speed is set and Node-RED is stopped, crashed or hung, nothing hands the fan back: it keeps the manual `pwm1`, and the governor makes no cooling decision. The 110 C critical trip still acts, because the zone is enabled. The check also does not cover a CPU that heats from below 75 C to a damaging temperature inside one 60 s interval, a restore write the kernel refuses (retried every tick, logged as `Thermal safety override FAILED`), or a zone whose sysfs lookup returns nothing after the takeover. Whether the Pi 5 firmware throttles independently of the Linux zone is not verified here and not relied on.

## Gateway health persistence

The same CPU/memory/load/fan facts the 60 s heartbeat reports are also persisted locally (osi-os #68) via its own 60s inject `gateway-health-sample-tick`: `gateway_health_samples` (raw, default 14 d) and `gateway_health_hourly` (min/mean/max rollups, default 365 d) in `/data/db/farming.db`, written by the `Persist Gateway Health` node and rolled up + pruned daily at 02:10 by `Gateway Health Rollup`. Includes the best-effort `get_throttled` bitfield. Schema: `database/migrations/ordered/0002__gateway_health.sql`; local-only (not cloud-synced) in v1. Operator guide: [edge-history-retention.md](../operations/edge-history-retention.md).

Pi 5 bench checklist: include a manual session begun at 67.5 C or above, followed by warm Auto hand-back. Record whether PWM remains at 255 below 75 C and what happens at the next 75 C crossing or reboot. This scenario is unverified on hardware.
