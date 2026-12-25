# OSI OS

OSI OS is an open-source, offline-first smart irrigation gateway operating system built on [ChirpStack Gateway OS](https://www.chirpstack.io/docs/chirpstack-gateway-os/) (OpenWrt 25.12). It runs on Raspberry Pi LoRaWAN gateways and combines field sensing, automated valve scheduling, local SQLite storage, and a farmer-facing React dashboard without requiring internet connectivity. `main` targets the `0.9.0` release line (default `osi-server.cloud.firmware_version=0.9.0` in `96_osi_server_config`).

Start with the [documentation hub](docs/README.md) for architecture guides, field runbooks, sync contracts, and device references. Operational rules for contributors and agents live in [AGENTS.md](AGENTS.md) and [docs/engineering-playbook.md](docs/engineering-playbook.md).

## OSI Academy

Open [OSI Academy](web/academy/index.html) from a local checkout in a browser.
Choose a level to practise installation and irrigation decisions on a sample
farm. [The field guide](web/academy/README.md) covers offline use and testing.

## Supported hardware targets

| Target hardware | OpenWrt config | Role |
|---|---|---|
| Raspberry Pi 5 | `full_raspberrypi_bcm27xx_bcm2712` | Primary target and canonical source of truth for all OSI runtime payload files (`flows.json`, `osi-*` helpers, codecs, bootstrap scripts, seed DB) |
| Raspberry Pi 4 / 400 / 3 / 2 | `full_raspberrypi_bcm27xx_bcm2709` | 32-bit ARMv7 universal image mirroring the `bcm2712` runtime payload byte-for-byte (`scripts/verify-profile-parity.js`) |

Other board configs under `conf/` (`base_*`, `full_raspberrypi_bcm27xx_bcm2708`, third-party concentrator directories) come from the upstream ChirpStack Gateway OS tree and are not the primary OSI 0.9 targets.

## Architecture at a glance

The edge gateway owns canonical farm state. When linked to an optional `osi-server` cloud instance, REST over HTTPS is the only cloud-to-edge command path (edge-initiated polling), and MQTT over WebSocket (`wss`, port 443) carries edge-to-cloud telemetry, heartbeats, status, and ACKs only. The edge never subscribes to the cloud MQTT broker.

```text
Farmer browser  -->  Node-RED (:1880/gui/ and /api/)
                       |-- Local scheduler and device helpers
                       |-- SQLite: farming.db and radio.db
                       |-- Local MQTT <--> ChirpStack <--> LoRaWAN devices
                       |-- HTTPS polling <--> OSI Server (optional)
                       +-- MQTT over WSS:443 --> OSI Server (optional)
```

For full component diagrams, payload switching mechanics, and runtime internals, see [docs/architecture/README.md](docs/architecture/README.md).

## Supported field devices

Nine `devices.type_id` values are supported in `database/seed-blank.sql` and provisioned across 10 ChirpStack device profiles by `scripts/chirpstack-bootstrap.js`. See the [device catalog](docs/devices/README.md) for codec paths, commissioning guides, and protocol audits.

| Device type | Default ChirpStack app | Measurements and capabilities |
|---|---|---|
| `KIWI_SENSOR` | `OSI Sensors` | Soil water tension (kPa), ambient temperature, humidity, light |
| `TEKTELIC_CLOVER` | `OSI Sensors` | Light, ambient temperature and humidity. Supported soil reports include soil temperature and gravimetric water content (by mass). The VWC field stays empty. |
| `DRAGINO_LSN50` | `OSI Sensors` | Multi-mode: temperature probe, ADC dendrometer, rain gauge, flow meter, Chameleon or WATERMARK SWT |
| `DRAGINO_SDI12` | `OSI Sensors` | SDI-12 probes (VWC, soil temperature, EC, pF/kPa), including Sentek EnviroSCAN/TriSCAN, PR2, TEROS, Tensiomark |
| `SENSECAP_S2120` | `OSI Sensors` | 8-in-1 weather station (wind, rain, UV, light, barometric pressure, temperature, humidity) |
| `AQUASCOPE_LORAIN` | `OSI Sensors` | Interval rain gauge with ambient temperature and battery |
| `STREGA_VALVE` | `OSI Actuators` | Gen1 and Gen2 (SV2) motorized or solenoid valve with timed `OPEN_FOR_DURATION` and on-valve scheduler |
| `MILESIGHT_UC512` | `OSI Actuators` | Dual-channel solenoid valve controller with pulse counters and pipe pressure |
| `RAK10701_FIELD_TESTER` | `OSI Field Tester` | LoRaWAN coverage tester; requires `osi-server.cloud.radio_capture_enabled=1` |

## Repository layout

| Path | Purpose |
|---|---|
| `web/react-gui/` | React + TypeScript + Tailwind + Vite farmer dashboard (builds to `web/react-gui/build/`) |
| `conf/full_raspberrypi_bcm27xx_bcm2712/files/` | Canonical Pi 5 OpenWrt rootfs overlay: `flows.json`, 54 `osi-*` helpers, 10 codecs, init scripts, `uci-defaults`, stamped seed `farming.db` |
| `conf/full_raspberrypi_bcm27xx_bcm2709/files/` | Pi 4/400/3/2 mirror of the canonical runtime payload |
| `database/` | Source-of-truth schema (`seed-blank.sql`), 86 ordered `farming.db` migrations (`migrations/ordered/`), `radio.db` migration (`radio-migrations/ordered/`) |
| `lib/osi-migrate/` | Checksummed SQLite migration runner, ledger, backup/restore, and fingerprint verification library |
| `feeds/chirpstack-openwrt-feed/` | OpenWrt packages for ChirpStack, Node-RED (`settings.js`, `node-red.init`), and ChirpStack backup/restore scripts |
| `openwrt/` | OpenWrt 25.12.6 source tree |
| `scripts/` | Deploy tooling (`deploy-bundle.sh`, `deploy-push-bundle.sh`, `deploy-offline.sh`, `migrate-cli.js`), verification gates, and unit tests |
| `deploy.sh` | Live gateway update script (atomic payload switching, deploy-time migrations, DB integrity preflight) |
| `docs/` | Architecture, operations runbooks, cross-repo contracts, device guides, build docs, ADRs, and historical plans |

## Local development

Prerequisites: Node.js `^22.12.0 || >=24.0.0` (`web/react-gui/package.json`), npm, a local or remote Node-RED instance with OSI flows loaded, and a readable `farming.db`.

```bash
cd web/react-gui
npm ci
npm run dev
```

The Vite dev server listens on `http://localhost:3000/gui/` and proxies `/api` and `/auth` to `http://localhost:1880`. To target a remote Pi, run `VITE_NODERED_URL=http://<pi-ip>:1880 npm run dev`. Build production assets with `npm run build` (outputs to `web/react-gui/build/`).

Never copy `flows.json` or GUI files onto a running gateway by hand. On a managed gateway, `/srv/node-red/flows.json`, `/usr/lib/node-red/gui`, and most `/srv/node-red/osi-*` modules are symlinks through `payloads/active` into one versioned payload directory, and manual copies bypass `lib/osi-migrate` schema migrations.

## Building firmware images

Requirements: Docker, 20 GB free disk space, and 8 GB RAM. See [docs/build/building-firmware.md](docs/build/building-firmware.md) for the full build walkthrough and [docs/build/rpi5-full-osi-image.md](docs/build/rpi5-full-osi-image.md) for release gates and known build pitfalls.

```bash
make init
make devshell
make switch-env ENV=full_raspberrypi_bcm27xx_bcm2712
make
```

Output images land in `openwrt/bin/targets/bcm27xx/bcm2712/` (or `bcm2709/` for Pi 4/400/3/2).

## Device setup and deployment

Check the [first-boot seed retry release gate](https://github.com/Open-Smart-Irrigation/osi-os/issues/729) before shipping an image. An image re-flash erases all farm data. Never upgrade a gateway in use by flashing an image: use `deploy.sh` on a stable LAN or the detached offline bundle path on a flaky cellular or Tailscale link.

| Setup path | When to use | Starting image | Next step |
|---|---|---|---|
| Path A (pre-built image) | New gateway or deliberate reset using a release | OSI OS `.img.gz` from GitHub Releases | Boot, wait for `osi-bootstrap`, open `http://<pi-ip>:1880/gui` |
| Path B (stock CGOS + deploy) | Latest code from `main` or custom branch | ChirpStack Gateway OS Full | Run `deploy.sh` (or offline bundle), then `/etc/init.d/osi-bootstrap start` |

### Path A — Flash the OSI OS image

1. For a new gateway, download the [factory image](https://github.com/Open-Smart-Irrigation/osi-os/releases) for your board. Choose `rpi5` for Pi 5 or `rpi4` for Pi 4, 400, 3 or 2.
2. Write the `.img.gz` to a blank microSD card. Keep cards with farm records separate.
3. Insert the card and power up the assembled Pi with Ethernet unplugged.
4. Commission the gateway in this order, with the Ethernet cable still unplugged:
   1. Join the setup Wi-Fi using the name and password in the [OSI OS firmware row](#default-wi-fi-access-point-first-boot).
   2. Open `http://192.168.0.1` and set a private system password (user `root`).
   3. Set your own Wi-Fi password under Network > Wireless, then join the Wi-Fi again with it.
   4. Open `http://192.168.0.1:1880/gui/` and create the first dashboard account.
   5. Only then connect the gateway to the farm network.

### Path B first boot

A stock ChirpStack Gateway OS Full image accepts SSH as `root` without a password. Connect only through the gateway’s own Wi-Fi access point. Run `ssh -t root@192.168.0.1 passwd` and set a root password before connecting the gateway to the LAN or any other network.

### Deploying over a stable LAN (reverse tunnel)

Before deployment, follow the [preflight checks](.claude/skills/osi-live-ops-runbook/references/deploy.md). Build the GUI archive, serve the repository on loopback and have the gateway fetch the script.

```bash
cd web/react-gui && npm ci && npm run build && cd ../..
bash scripts/package-deploy-gui.sh web/react-gui/build react_gui.tar.gz

# Terminal 1 (repo root):
python3 -m http.server 9876 --bind 127.0.0.1

# Terminal 2:
ssh -R 9876:localhost:9876 root@<pi-ip> \
  'curl -fsSL http://127.0.0.1:9876/deploy.sh -o /tmp/osi-os-deploy.sh && sh /tmp/osi-os-deploy.sh; rc=$?; rm -f /tmp/osi-os-deploy.sh; exit "$rc"'
```

`deploy.sh` verifies `/data/db/farming.db` read-only during preflight, backs up the database, applies pending ordered migrations via `scripts/migrate-cli.js`, stages the new payload and `osi-*` helper modules, switches `payloads/active` atomically, restarts Node-RED, and prints an explicit verdict (`OK`, `UNVERIFIED`, `ERROR`, or `HELD`). It never overwrites an existing `/data/db/farming.db` and refuses to seed if orphaned `-wal`, `-shm`, or `-journal` sidecars exist.

### Deploying over a flaky link (offline bundle)

A dropped SSH session kills the tunnel deploy loop. On rural cellular or unreliable Tailscale links, build a self-contained bundle with `scripts/deploy-bundle.sh`, push it with `scripts/deploy-push-bundle.sh`, and let `scripts/deploy-offline.sh` execute detached under `setsid` (logging to `/data/deploy-<time>.log`). Full procedure: [docs/operations/deploying-over-a-flaky-link.md](docs/operations/deploying-over-a-flaky-link.md).

Read the deploy verdict before restarting any service. Open `http://<pi-ip>:1880/gui/` to check the dashboard.

### ChirpStack provisioning and Tailscale

On Path A images, `/etc/init.d/osi-bootstrap` (`START=99`) provisions ChirpStack applications, 10 device profiles, codecs, and UCI identity keys on first boot and writes `/etc/osi-bootstrap.done`. On Path B, run `ssh root@<pi-ip> '/etc/init.d/osi-bootstrap start'` after `deploy.sh` rather than invoking `chirpstack-bootstrap.js` directly. To re-provision while keeping the existing API key:

```bash
rm -f /etc/osi-bootstrap.done && CHIRPSTACK_API_KEY="$(sed -n 's/^CHIRPSTACK_API_KEY=//p' /srv/node-red/.chirpstack.env | head -1)" /etc/init.d/osi-bootstrap start
```

The bootstrap service can return zero even when provisioning fails. Before rebooting, check the stamp on the gateway.

```sh
ls -l /etc/osi-bootstrap.done || logread | grep -i osi-bootstrap | tail -20
```

If the stamp is missing, correct the logged error and repeat provisioning with the existing key. Rebooting without the stamp can create a second API key.

OSI Pi images include Tailscale and `/usr/share/nftables.d/chain-pre/input/10-osi-tailscale.nft` so `fw4` allows input on `tailscale0`. On a new card Tailscale is off until the first login. It stays on, login or not, on a card where Tailscale has run before, and on one imported from 0.9 once its first boot has accepted the copy. Until then, and after a refusal, Tailscale stays off; a refused card must be written again from the untouched old card. Join a tailnet with `ssh root@<pi-ip> '/etc/init.d/tailscale enable; /etc/init.d/tailscale start; tailscale up --accept-dns=false --hostname=<device-name>'`. A key in `/etc/tailscale/authkey` before the first boot logs the gateway in without these commands, and is tried again at each boot until the login succeeds. A key added later also needs `/etc/init.d/tailscale enable` and a restart.

### Default Wi-Fi access point (first boot)

| Image | SSID | Password | Gateway IP |
|---|---|---|---|
| OSI OS firmware (Path A) | `OSI-OS-<mac6>` | `opensmartirrigation` | `192.168.0.1` |
| ChirpStack Gateway OS base (Path B) | `ChirpstackAP-<mac6>` | `ChirpStackAP` | `192.168.0.1` |

## Verification and test entry points

Run targeted checks locally before opening a pull request. See [the CI workflows](.github/workflows/) for the checks that run on each change.

```bash
node scripts/verify-sync-flow.js                   # flows, schema consistency, profile parity
node scripts/verify-migrations.js                  # 86 ordered migrations and CHECKSUMS.json
node scripts/verify-seed-db-ledger.js              # stamped migration head on all 7 seed DBs
node scripts/verify-communication-contract.js      # edge/cloud sync contract preflight
node scripts/verify-no-new-silent-catch.js         # empty catch block ratchet
node scripts/verify-doc-hygiene.js                 # deployment identity guard across docs
node scripts/verify-agents-size.js                 # AGENTS.md byte budget and headings
node .claude/skills/anti-slop-writing/slop-check.js README.md docs/README.md

cd web/react-gui && npm run test:unit && npm run typecheck && npm run build
```

## Documentation map

| Area | Entry point | Covers |
|---|---|---|
| Master index | [docs/README.md](docs/README.md) | All active docs, playbooks, ADRs, build guides, UX specs, and historical archive |
| Architecture | [docs/architecture/README.md](docs/architecture/README.md) | Node-RED runtime, SQLite `farming.db` + `radio.db`, `osi-lib`, `osi-identityd`, atomic payloads, Option B status |
| Operations and runbooks | [docs/operations/README.md](docs/operations/README.md) | Flaky-link deploy, DB integrity recovery, ChirpStack restore, diagnostics, troubleshooting |
| Contracts and sync | [docs/contracts/README.md](docs/contracts/README.md) | Sync schemas, authority boundaries, conditional irrigation, valve commands, golden vectors |
| Devices and hardware | [docs/devices/README.md](docs/devices/README.md) | All 9 supported device types, codecs, SDI-12 guides, Chameleon and STREGA references |
| Engineering process | [docs/engineering-playbook.md](docs/engineering-playbook.md) | Working loops, risk classes, definition of done, and versioning ([docs/versioning-workflow.md](docs/versioning-workflow.md)) |
