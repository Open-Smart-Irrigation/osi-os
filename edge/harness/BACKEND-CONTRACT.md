# Backend contract for T1 replay

Any backend that is not the Node-RED oracle runs under T1 as a command line:

    node edge/harness/record.js --replay CASSETTE_DIR --out OUT_DIR --backend-cmd "/abs/path/to/binary ARGS"

The harness copies the cassette's `fixture.db` (the database the Node-RED
oracle left after its own boot) to `OUT_DIR/run/data/db/farming.db`, starts
the fakes (MQTT broker and gRPC DeviceService stand-in, `fakes.js`), then
starts the backend with the environment below and waits for it to be ready.
No Node boot runner touches the database first; the Go farm boot does its own.

Under `OSI_EDGE_DATA_ROOT` the harness also stages what the Go farm boot reads
from the image (`stageGoRoot` in `lib/backend.js`): the 0.9 seed at
`usr/share/db/farming.db` and its migration manifest at
`usr/share/osi-edge/CHECKSUMS.json`, both taken from the commit
`edge/reference.pin` names, plus empty `tmp/lock` and `tmp/run` directories
(mode 0755) for the boot lock and the identity restart sentinel. It writes
neither the lock nor a sentinel. There is no backend selection file and no
process directory. The production ownership policy is root:root with no
override: the Go backend refuses to open the farm unless the harness runs as
root and every directory from `/` down to the run directory is root-owned and
not group- or world-writable (sticky directories such as `/tmp` excepted).

## Environment the backend receives

| Variable | Meaning |
|---|---|
| `OSI_EDGE_DB` | Absolute path of `farming.db`. Open it; never replace it. |
| `OSI_EDGE_DATA_ROOT` | Scratch root, a real path. Map the image paths `/data/...`, `/srv/node-red/...`, `/usr/share/...` and `/tmp/...` under it when you touch files. |
| `OSI_EDGE_GUI_DIR` | Static root for `/gui`. Defaults to `/usr/lib/node-red/gui` on the gateway. T1 stages the same synthetic files and fixed modification times for both backends. |
| `OSI_EDGE_HTTP_ADDR` | `host:port` to listen on (the `:1880` equivalent). |
| `OSI_EDGE_MQTT_URL` | Local broker (ChirpStack MQTT), `tcp://host:port`. MQTT 3.1.1, client id `nodered`, clean session off, QoS 1 subscription to `application/+/device/+/event/up`. |
| `OSI_CLOUD_BROKER_URL` | For a scenario with `"cloud": true`, loopback MQTT 5 proxy backed by a persistent Mosquitto container. |
| `DEVICE_MQTT_PASSWORD` | Synthetic cloud MQTT password. The cloud MQTT username is the synthetic `DEVICE_EUI`. |
| `CHIRPSTACK_API_URL` | gRPC DeviceService stand-in, `http://host:port`, insecure. |
| `OSI_EDGE_TEST_HOOKS` | `1` enables the test endpoints below. Never set on a device. |
| `OSI_EDGE_TEST_NONCE` | A per-run value that `/__test/ready` must echo. |
| `AUTH_TOKEN_SECRET` | Token secret (synthetic). Same precedence as the flows: `AUTH_TOKEN_SECRET`, then `JWT_SECRET`, then `/data/db/osi_auth_token_secret`, then `/var/lib/node-red/.node-red/osi_auth_token_secret`, else generate one. |
| `OSI_SCOPED_ACCESS` | `1` or `0`, read per request as the flows do. |
| `DEVICE_EUI`, `LINK_GATEWAY_DEVICE_EUI`, `TZ`, `CHIRPSTACK_*` | As the Node-RED init script sets them (synthetic values). |
| `DEVICE_EUI_CONFIDENCE`, `OSI_CLOUD_REST_TIMEOUT_MS` | Only for a scenario with `"cloudHttp": true`: `authoritative` and `2000`. |

## Test hooks (only with `OSI_EDGE_TEST_HOOKS=1`)

| Hook | Behaviour |
|---|---|
| `GET /__test/ready` | 200 with `{"ok":true,"nonce":<OSI_EDGE_TEST_NONCE>}` once HTTP, the database and the MQTT subscription are up. The harness rejects any other answer. |
| `POST /__test/settle` | 200 once every received uplink and every queued job has finished its database writes. |
| `POST /__test/timer/<name>` | Runs one tick of the named timer synchronously, then 200. Names: `edge/harness/timers.json`. |

Timers do not run on their own schedule while test hooks are on, exactly
as the oracle pauses its inject timers after boot.

## Synthetic `/sys` and `/proc`

A scenario with a `"host"` object runs alone, on a synthetic Pi 5 host below
the run directory (`lib/host-fs.js`). The object maps image paths to file
content, laid over `DEFAULT_HOST`; `null` removes a file and
`{"unreadable": true}` makes reads of it fail. A `{"host": {...}}` step changes
files between steps.

After every step the recorder stores each entry below `<run>/sys` and
`<run>/proc` as `{"type": "file"}` with its bytes as `utf8`, or as `base64` when
they are not UTF-8, as `{"type": "symlink"}` with its target in the same form, or
as `{"type": "dir"}` for an empty directory. These are compared exactly, without
normalisation.

A backend maps `/sys/...` and `/proc/...` under `OSI_EDGE_DATA_ROOT` like every
other image path. With a host it also starts in its own mount namespace, where
`<run>/sys` and `<run>/proc` are mounted over `/sys` and `/proc`, so an absolute
path reaches the same files and never the machine's. This needs `unshare`,
`mount` and `setpriv` from util-linux and an unprivileged user namespace. A
runner that is itself in a bubblewrap sandbox as uid 0 must start it with
`--cap-add CAP_SETFCAP`, or the kernel refuses the nested one. If the
namespace cannot be made, the backend does not start.

The oracle never reads the machine's `/sys` or `/proc`, with or without a host:
its `node:fs` and the procfs readers of `node:os` see only the run's trees, a
path they do not hold is `ENOENT`. A path is refused when one of its links leaves
them, even to come back, or when a name is not UTF-8. `/proc/self` is absent as
well: the oracle's `osi-db-helper` logs one line that it
could not count the native SQLite addons, and its health reports
`native_addons` as `null`.

With a host both sides get `FIRMWARE_VERSION=0.0.0-synthetic`, as the init script
passes the version stored in UCI. The default without one differs on purpose
(`edge/DELTAS.md`) and is not exercised here. `statfs` of `/data` answers for
`<run>/data`. That filesystem's free space changes between a recording and its
replay, so a whole `disk_free_pct` from 0 to 100 is compared as the number 0; `null`
or any other value is compared as it is.

Before any process starts, the recorder refuses a malformed `"host"`, a `"timer"`
that `timers.json` does not list, a request to `/__test/`, and a scenario without a
host that fires `fan-thermal-safety` or `cloud-heartbeat` or calls
`/api/system/fan` or `/api/system/stats`. A command backend without a host is
not in the mount namespace.

## What is compared

Per step: HTTP status, the contract headers (`content-type`,
`content-disposition`, `location`, `cache-control`, CORS headers), the body
after normalisation (`lib/normalize.js`: volatile ids and clocks become
placeholders that keep their text form), the UTF-8 BOM, the database diff
of every table (rows added, removed, changed), the gRPC calls, the MQTT
publications and the cloud HTTP requests. JSON key order alone is reported as a warning.

Cloud scenarios require Podman. The `cloud` field records packets in both
directions, with PUBLISH payloads as base64 so comparison preserves every byte.
The comparator matches packet IDs across PUBLISH and PUBACK and normalizes
the numeric value of message expiry when present.

A blank `cloudConnect.password` is an unlinked gateway (`lib/cloud-unlinked.js`).
The oracle gets what the init script exports then: `OSI_CLOUD_BROKER_AUTOCONNECT=false`
and a broker name that never resolves. A command backend still gets the stand-in's
address. After the start and after the last step the recorder requires that nothing
opened a TCP connection to the stand-in, that no packet was seen and that the oracle
did not look the name up. Otherwise the run fails and writes no cassette.

`cloudHoldPuback` on an uplink step intercepts the next broker PUBACK and
marks it `forwarded: false`. A `cloudBroker: "restart"` step stops the
container, sends its `outageUplinks` to the local broker, then starts the
same container and waits for a fresh CONNACK.

## Cloud HTTP stand-in

A scenario with `"cloudHttp": true` runs against a loopback stand-in for the
osi-server REST API (`lib/cloud-http.js`), started by the recorder for both
backends. Setup SQL writes its address with the `{{cloudHttp}}` token. Each
step lists the requests it must cause, with the answer to each:

    { "id": "flush", "timer": "command-ack-flush",
      "cloudHttp": [{ "route": "acks", "drop": true }] }

An answer is a status with a JSON body, `drop` (reset the connection after the
request arrived) or `hang` (never answer). `delayMs` postpones it. The module
refuses an answer osi-server (`059232c7`, where `implemented()` is hardcoded
true) cannot give (fields, statuses, counts, lease and expiry times) and names
the source line of each shape. Protocol-2 200 replies on `events` and
`conditional` carry `supportedSyncCapabilities: ["conditional_irrigation_v1"]`.
Simulated capability-off or pre-`#525` (`44d39fd2`) peer states that `059232c7`
does not emit require a `hypothetical` field saying why: `events` 200 with `[]`
or no `supportedSyncCapabilities`, `conditional` 200 with no
`supportedSyncCapabilities`, or `conditional` 503 for absent/null `capabilities`.
Scenarios are checked before a backend starts.

An answer is also checked against the request it is given to (including answers
marked `hypothetical`). On `bootstrapConditional`, a 200 requires
`gatewayIdentity.syncCapabilities` to list the capability. On `conditional`
(`059232c7`), an absent or `null` `capabilities` field delegates to `applyEvents`
(200 unmarked, 503 only when marked `hypothetical`), while a present non-null
list without the capability gets 503 before authorization or batch-size checks
(so 200, 400 and 403 are refused even when marked `hypothetical`, while 429 from
`RateLimitFilter` runs earlier). A bootstrap answer
applies or rejects every item sent. A batch answer covers the rows sent, in
order, up to the first one refused. For `device_data` the stand-in reads each
row as osi-server does: a row with a value the server cannot read is
quarantined with that reason, a row with another hash is refused as
`hash_mismatch`, and no other row is. A batch out of order gets one result, for
the first row that broke the order. A manifest answer names exactly the counts
and hashes that differ. A support answer names the request it accepts, and is a
400 exactly when the report fails the public contract, with that reason. A
mismatch is a problem of the run, like an unscripted request.

A batch id comes from the gateway's clock, so a scripted batch answer writes
`"batchId": "{{batchId}}"` and the stand-in echoes the id of the request. The
comparator numbers the clock part of the id, apart from the UUIDs, in the
`batchId` of a history batch request and in
`sync_history_cursors.last_batch_id`, and compares the rest. Sync tokens need no
such rule: scenarios script them with fixed dates.

`node check-moved-farm.js CASSETTE...` reads a run of
`cloud-http-bootstrap-moved-farm` and checks that both attempts carry every
seeded farm row once, with its seeded values.

A `"restart": true` step stops the backend and starts it again on the same
database. What the new process does while it starts belongs to that step.

The `cloudHttp` area compares method, path with query, the `authorization`,
`content-type` and `x-osi-*` headers, and the body, in arrival order. An empty
body, JSON `null` and text that is not JSON are different bodies. The replay
listens on the recording's port, so the address needs no normalisation.

A request counts from its first line, even if its body never ends. These
problems are collected over the whole run and judged after the backend has
stopped: an unscripted request (during a step, between steps or during
shutdown), a request cut short, and an answer nobody asked for. Any of them
refuses a recording. In a replay they fail the extra result `cloud-http-run`.

`support-delivery-tick` falls back to the production cloud when no server
address is configured. The recorder therefore refuses it, before anything
starts, in a scenario without `"cloudHttp": true`; it refuses any address
outside `127.0.0.1` in the steps of a scenario that has it; and it sets
`OSI_CLOUD_SERVER_URL` to the stand-in for both backends.

Neither backend may reach another host. A recording is refused if the oracle
tried a destination outside loopback. A replay of a command backend starts
only where every network interface is loopback, for example under
`bwrap --unshare-net`. There the kernel refuses every other destination, and
the recorder compares its counters before the start and after the stop: sends
without a route (`OutNoRoutes`), and UDP to a closed port (`NoPorts`), which is
what a name lookup causes. Any increase fails `cloud-http-run`. A lookup
through a Unix socket would not count, so the box should also hide `/run`.

Four differences are accepted, each with a row in `edge/DELTAS.md`:

- The text of `command_ack_outbox.last_error` after a failed delivery (D3). The
  comparator still requires the same kind and HTTP status.
- The text of `sync_history_cursors.last_error` after a history batch without a
  2xx answer. Go's text must be exactly `History batch delivery failed`, 0.9's
  must not be empty, and the row must belong to that batch.
- A missing top-level `budgetFailures` in the state of a
  `history_repair_segment:*` row of `app_settings`, which equals the number 0.
- `occurred_at` on an item of `irrigationEvents` in the request body of either
  bootstrap route. 0.9 must not have the field on that event, and Go's value must
  be exactly the `created_at` that the scenario's SQL gave the row, as ISO UTC
  with milliseconds and `Z`. The row and both events must have the same
  `event_id` and `event_uuid`, and the backend must not have changed the row.

Every other column, value and row is compared as recorded.

## Byte-exact vectors

`edge/vectors/*.vectors.json` are generated from the shipped JavaScript
(`node edge/vectors/generate.js`). A backend must reproduce every `expect`
exactly; the value encoding is described at the top of `generate.js`.
