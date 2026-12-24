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
of every table (rows added, removed, changed), the gRPC calls and the MQTT
publications. JSON key order alone is reported as a warning.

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

## Byte-exact vectors

`edge/vectors/*.vectors.json` are generated from the shipped JavaScript
(`node edge/vectors/generate.js`). A backend must reproduce every `expect`
exactly; the value encoding is described at the top of `generate.js`.
