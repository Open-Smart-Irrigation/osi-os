# OSI OS — Firmware Build Guide

For release images, use the full workflow in
[`rpi5-full-osi-image.md`](rpi5-full-osi-image.md). Despite the historical file
name, that workflow covers both current release targets:

- Raspberry Pi 5: `bcm27xx/bcm2712`, device `rpi-5`.
- Raspberry Pi 4 / 400 / 3 / 2: `bcm27xx/bcm2709`, device `rpi-2`.

This page is the shorter orientation guide for the OpenWrt build environment.

The Go-only images of `foundation/1.0` build from a different tree. Their steps are
in [The 1.0 cold build](#the-10-cold-build).

## Prerequisites

- OpenWrt submodule initialized under `openwrt/`.
- Build dependencies available on the host or inside the Docker devshell.
- `quilt` available on `PATH` for `make switch-env`.
- Node/npm available for `web/react-gui`.
- At least 20 GB free disk space; more is better for dual-target builds.
- At least 8 GB RAM recommended.
- Stable internet connection for first-time package/feed downloads.

If `quilt` is not installed globally and `sudo` is unavailable, build it from
the OpenWrt download cache and use the local binary:

```bash
tar -xzf openwrt/dl/quilt-0.68.tar.gz -C /tmp
cd /tmp/quilt-0.68
./configure --prefix="$HOME/.local"
make -j2
make install
cd /home/phil/Repos/osi-os
export PATH="$HOME/.local/bin:$PATH"
```

## Initialize The Build Tree

First-time setup:

```bash
make init
```

This initializes the OpenWrt submodule, copies the feed config, sets the initial
symlinks, updates feeds, installs feed packages, and initializes quilt.

If using the Docker devshell:

```bash
make devshell
```

The successful 2026-05-22 release builds were run directly on the host with
`PATH="$HOME/.local/bin:$PATH"` so local `quilt` was available. Either host or
devshell is acceptable as long as the same verifiers and post-build checks pass.

## Pre-Build Checks

Run from repo root before every release build:

```bash
git status --short --branch
git fetch --all --prune

node scripts/verify-profile-parity.js
node scripts/verify-chameleon-calibration.js
node scripts/verify-db-schema-consistency.js
node scripts/verify-sync-flow.js
node scripts/verify-strega-gen1.js
node scripts/verify-communication-contract.js
scripts/check-mqtt-topics.sh
```

Do not build release images if any verifier fails.

If the GUI changed:

```bash
cd web/react-gui
npm run test:unit
npm run build
cd ../..
rm -rf feeds/chirpstack-openwrt-feed/apps/node-red/files/gui
mkdir -p feeds/chirpstack-openwrt-feed/apps/node-red/files/gui
cp -a web/react-gui/build/. feeds/chirpstack-openwrt-feed/apps/node-red/files/gui/
```

## Build Commands

### Raspberry Pi 5

```bash
export PATH="$HOME/.local/bin:$PATH"
make switch-env ENV=full_raspberrypi_bcm27xx_bcm2712

mkdir -p tmp
cd openwrt
CARGO_BUILD_JOBS=2 make -j4 > ../tmp/build-pi5-full-image.log 2>&1
cd ..
```

Output directory:

```text
openwrt/bin/targets/bcm27xx/bcm2712/
```

Factory image pattern:

```text
chirpstack-gateway-os-4.9.0-full-bcm27xx-bcm2712-rpi-5-squashfs-factory.img.gz
```

### Raspberry Pi 4 / 400 / 3 / 2

```bash
export PATH="$HOME/.local/bin:$PATH"
make switch-env ENV=full_raspberrypi_bcm27xx_bcm2709

cd openwrt
CARGO_BUILD_JOBS=2 make -j4 > ../tmp/build-pi4-full-image.log 2>&1
cd ..
```

Output directory:

```text
openwrt/bin/targets/bcm27xx/bcm2709/
```

Factory image pattern:

```text
chirpstack-gateway-os-4.9.0-full-bcm27xx-bcm2709-rpi-2-squashfs-factory.img.gz
```

The bcm2709 image is a universal 32-bit ARMv7 image for Pi 2 / 3 / 4 / 400.

### Raspberry Pi 4 / 400, 64-bit (1.0)

`full_raspberrypi_bcm27xx_bcm2711` builds a 64-bit (aarch64, Cortex-A72)
image for the Pi 4, 400 and CM4, device `rpi-4`. It is the Pi 4 image of 1.0
(see [The 1.0 cold build](#the-10-cold-build)); bcm2709 is the 0.9 image and
1.0 does not build it. Its `files/` is a symlink to the
bcm2712 payload, so it ships the same payload bytes without a third copy.
Its `.config` is the bcm2709 package selection with the target and
architecture switched; run `make defconfig` inside `openwrt/` after
`switch-env` and before the first build, and keep the resulting `.config`.

```bash
make switch-env ENV=full_raspberrypi_bcm27xx_bcm2711
cd openwrt && make defconfig
CARGO_BUILD_JOBS=2 make -j4 > ../tmp/build-pi4-64-full-image.log 2>&1
```

Output: `openwrt/bin/targets/bcm27xx/bcm2711/`. A Pi 4 moves between the
32-bit and the 64-bit image only by reflashing; a script upgrade cannot
change the architecture.

## Monitoring

Low CPU during package install, package index, and image generation stages is
normal. Check progress with:

```bash
tail -n 80 tmp/build-pi5-full-image.log
tail -n 80 tmp/build-pi4-full-image.log
pgrep -af 'make -j4|make\[|mksquashfs|mkfs|gen_rpi|gzip|opkg|ipkg'
```

## Post-Build Verification

Run checksum verification in each target output directory:

```bash
cd openwrt/bin/targets/bcm27xx/bcm2712
sha256sum -c sha256sums

cd ../bcm2709
sha256sum -c sha256sums
```

Then inspect the generated rootfs. Paths differ by target:

```bash
# Pi 5
ROOT=/home/phil/Repos/osi-os/openwrt/build_dir/target-aarch64_cortex-a76_musl/root-bcm27xx

# Pi 4 / 400 / 3 / 2
ROOT=/home/phil/Repos/osi-os/openwrt/build_dir/target-arm_cortex-a7+neon-vfpv4_musl_eabi/root-bcm27xx
```

For each target:

```bash
test -f "$ROOT/etc/uci-defaults/98_osi_node_red_seed"
test -f "$ROOT/usr/share/flows.json"
test -f "$ROOT/usr/share/db/farming.db"
test -f "$ROOT/usr/share/node-red/node_modules/@grpc/grpc-js/package.json"
test -f "$ROOT/usr/share/node-red/node_modules/@chirpstack/chirpstack-api/package.json"
test -f "$ROOT/usr/share/node-red/node_modules/google-protobuf/package.json"
grep -E 'location /(gui|auth|api|download)/' "$ROOT/etc/nginx/conf.d/node-red.locations"
sqlite3 "$ROOT/usr/share/db/farming.db" 'SELECT COUNT(*) FROM chameleon_calibrations;'
```

An image is not release-ready until checksum verification and rootfs inspection
both pass.

## The 1.0 cold build

The images of `foundation/1.0` carry the Go runtime and no Node payload. Their tree differs from the 0.9 one in four ways, and each changes a step above:

- `openwrt/` and `feeds/chirpstack-openwrt-feed` are tracked trees, not submodules. `make init` and `make update` cannot run: their submodule steps name the upstream repositories for both paths.
- The Pi 5 overlay carries no Node payload. Six of the seven checks under Pre-Build Checks read it, or the parity of the two Node-RED profiles, and fail on this branch. See [Known red on foundation/1.0](#known-red-on-foundation10-and-why). Do not run `deploy.sh` or `scripts/deploy-bundle.sh` from this branch: 1.0 reaches a gateway on a fresh card (owner ruling, 6 December 2026), and 213 of the 231 Pi 5 files that `deploy.sh` names were removed.
- The packages feed gets a Node patch and two Rust patches, and the toolchain needs LLVM 21.
- Node is only a build tool here, for ChirpStack's web interface, and no profile can select it for an image. The 0.9 images need Node in the image, so they are built from `main`.

No 1.0 build has run yet. This section is written from the tree. The first build corrects it.

Targets, in this order: `full_raspberrypi_bcm27xx_bcm2712` (Pi 5), then `full_raspberrypi_bcm27xx_bcm2711` (Pi 4, 64-bit). The second's `files/` is a link to the first's.

### Before the build

- **The Go side.** `edge/rewrite` is merged forward into `foundation/1.0` first. The first such merge is `dda592c6`; with it the image verifier passes 9 of 9. A build that takes newer Go code needs the merge again. When it reports a modify/delete conflict under a path that `27632c3d` removed from `conf/full_raspberrypi_bcm27xx_bcm2712/files`, it resolves as the deletion. Any other conflict is a real one: it goes to the CTO and the Go lead, and nothing is built until it is settled.
- **The Node archives.** The Node patch installs the official binary from nodejs.org, checked against a hash. Keep `node-v22.23.4-linux-x64.tar.gz` (sha256 `b8492284c76a54baf58d61668dd0e41ee0fc98adabf9503d30f05d08f55b4406`) with the other build inputs. The recipe also names the source archive `node-v22.23.4.tar.gz` (sha256 `4dd79de8cdc85d65cb32f48a75aee1067bf00bf94b96ecc8e4c2f82f6f0272c2`), which nothing here compiles: keep it too. Copy both into `openwrt/dl`, so that a rebuild does not depend on that site.
- **Only tested Go code.** The image takes `edge/go` only from a commit whose Edge Go run on GitHub is green. A forward merge has another commit id, so compare the trees: `git rev-parse <build commit>:edge/go` must equal `git rev-parse <green commit>:edge/go`. Record both commits and the run's address with the build.
- **The `osi-edge` binary.** Cross-compiled in a sealed run from the merged commit, with the Go lane's pinned toolchain: in `edge/go`, `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' ./cmd/osi-edge`. It stays outside the repository. Record its sha256 and its `go version -m` output with the build. Before the image build uses it, run `edge/package/test/staging-recipe.test.sh` with it: six cases, and the last line is `STAGING_RECIPE_OK (6 cases)`. The package recipe checks the binary with `go version -m`, so the build container needs a `go` command on its path.
- **The GUI.** The `osi-edge` package installs what lies in `feeds/chirpstack-openwrt-feed/apps/node-red/files/gui`. The files committed there are an older build (0.8.3). Build the GUI from `web/react-gui` at the build commit (`npm ci`, `npm run test:unit`, `npm run build`), replace that folder with `web/react-gui/build`, and record the hash of each file. After the build, compare the files in the image with those hashes.
- **The toolchain, after the 22 Dec 0.9 cut. The 0.9 builder image and its tag stay unchanged, and the sealed 0.9 tooling digest is re-checked afterwards.** The 1.0 build needs an LLVM of major 20 or later. Where the build runs: in the builder guest, as for 0.9, and there inside a container from the image `osi-image-builder`. The guest is Debian 13 (trixie), 13.7, and its own system has no LLVM. The 0.9 image is Debian stable at one package snapshot, `20260715T000000Z`, with LLVM 19 and a Rust 1.85.0 of its own. Debian 13 has no LLVM 20 package: its own are 22 in `trixie` main and 21 in `trixie-backports`.

  For 1.0 the image is built again, from the recipe on this branch, `tools/firmware-image-builder/builder/Dockerfile`, under a new tag. It is the 0.9 recipe at the same package snapshot, with three lines added. `SOURCE.txt` beside it lists them. The new packages are `llvm-21-dev` and `libpolly-21-dev`, from `trixie-backports`, at `1:21.1.8-3~bpo13+2`. `llvm-21-dev` brings `llvm-21`, which installs `/usr/bin/llvm-config-21`, the path the feed patch names. `trixie-backports` is not automatic, so the line names the suite on each package, and nothing else comes from it. The line, inside that Dockerfile:

  ```bash
  apt-get install --no-install-recommends --no-install-suggests --yes llvm-21-dev/trixie-backports libpolly-21-dev/trixie-backports
  ```

  Everything else in the recipe is as in 0.9. The image's own Rust stays 1.85.0, as in 0.9. OpenWrt's Rust package builds the 1.94.1 compiler against `llvm-config-21`.

  After the cut, in the guest, build it from a clone of this branch with the command the 0.9 build script uses: in `tools/firmware-image-builder`, `docker buildx build --builder osi-buildkit --platform linux/amd64 --load -f builder/Dockerfile -t osi-image-builder:1.0.0-candidate .` Then pin the digest it prints here. `feed-patches/packages/SOURCE.txt` says why 21.

### Steps

All paths are from the repository root. Every command below runs inside the 1.0 builder container in the guest, exactly as the 0.9 build commands do: through the same guest-build flow, with the new tag.

1. **Fresh clone** at the build commit. Then:

   ```bash
   cp feeds.conf.default openwrt/feeds.conf
   cd openwrt
   ./scripts/feeds update -a
   cd feeds/packages
   for patch in ../../../feed-patches/packages/*.patch; do git apply "$patch"; done
   cd ../..
   ./scripts/feeds install -a
   cd ..
   ```

   `scripts/feeds` turns the `src-link` line into a link inside `openwrt/feeds`, so its path starts from there: `../../feeds/chirpstack-openwrt-feed`. `feeds.conf` takes precedence over the tracked `openwrt/feeds.conf.default`, git ignores it, and `switch-env` leaves it alone.

   The three patches apply in name order: `node-22.23.4.patch`, `rust-1.94.1.patch`, then `rust-llvm-workaround.patch`, which fails without the second. If one fails, the feed checkout is not what this branch pins: stop, and do not build.

2. **Signing key.** Open step, for the owner to decide: who creates the release pair, where it is kept, and who can use it. Until then only test images exist. Their pair lies in a private folder outside the repository (folder mode 700, key mode 600), the image files carry `TEST-KEY` in their names, and none of them goes to a gateway. No signing key goes into the repository, an evidence folder, an archive or a prompt.

   For the release: one pair for both boards, outside the repository and in no synced folder: `key-build` and `key-build.pub` in a private folder chosen by the owner, mode 600. It is created with `usign -G`. Before each profile's build, link the private key into `openwrt/` and copy the public one. The build puts `key-build.pub` into the image as it finds it, so a linked one arrives as a dead link and opkg trusts no package signed with the pair; `scripts/verify-go-image.sh` refuses such an image.

   ```bash
   ln -s <private folder>/key-build openwrt/key-build
   cp <private folder>/key-build.pub openwrt/key-build.pub
   ```

   Without them, `package/base-files/Makefile` (lines 133 to 137) mints a new pair in the tree, which is how 0.9 got two. `switch-env` keeps both, because the tree ignores `key-build*`; `make dirclean` removes them. The build derives `openwrt/key-build.ucert` from the pair each time. The signing rule itself (`include/image-commands.mk`, lines 94 to 98) is unchanged.

3. **Checks.** From the repository root:

   ```bash
   sh scripts/verify-go-image.sh --source .
   OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/osi-bootstrap-fresh.test.sh
   OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/verify-go-image.test.sh
   OSI_TEST_SCRATCH=<directory outside /tmp> sh scripts/chirpstack-api-key.test.sh
   node scripts/verify-db-schema-consistency.js
   ```

   Do not build if any of them fails. The six other checks under Pre-Build Checks do not gate this build. They are the known red below.

4. **Per profile**, bcm2712 first, then bcm2711 with its own name:

   ```bash
   make switch-env ENV=full_raspberrypi_bcm27xx_bcm2712
   mkdir -p tmp
   cd openwrt
   make defconfig
   git diff --exit-code -- ../conf/full_raspberrypi_bcm27xx_bcm2712/.config
   make OSI_EDGE_BINARY=/path/to/osi-edge download
   CARGO_BUILD_JOBS=2 make OSI_EDGE_BINARY=/path/to/osi-edge -j4 > ../tmp/build-pi5-1.0.log 2>&1
   cd ..
   ```

   `openwrt/.config` is a link to the profile's committed `.config`, and `make defconfig` writes through it. Comparing the two files compares one with itself, so the check asks git. If it shows a difference, stop: the committed profile is not in `defconfig` form. Read the diff, commit it as the profile's `.config`, and start again from a clean tree. Both 1.0 profiles are committed in that form.

   The host job that starts the guest and runs that flow holds the heavy gate, in the background class, as the 0.9 job does.

5. **After each profile.** In the output directory, `sha256sum -c sha256sums`. Then the verifier on the root filesystem, from the repository root:

   ```bash
   sh scripts/verify-go-image.sh --source . --rootfs <root-bcm27xx directory under openwrt/build_dir> --goarch arm64
   ```

### Updating a gateway that runs 1.0

There is no tested way yet to update a 1.0 gateway in place. `sysupgrade` does not keep `/data/db`, so it loses the farm data, and it is not supported on any 1.0 gateway, moved from 0.9 or new. `deploy.sh` does not work from this branch.

The image therefore hides LuCI's page "Backup / Flash Firmware" with `usr/share/luci/menu.d/zz-osi-no-flash-page.json`. LuCI reads the menu files in name order, and the last entry for a page decides. The page is hidden, not removed: its file is still in LuCI's package, and its address answers 404. "Perform reset", which would erase the farm data too, was on that page. So were the download and the restore of the settings backup; they are hidden with it. The commands `sysupgrade` and `firstboot` still work over SSH. `verify-go-image.sh --rootfs` checks the built image for all of this.

### Known limits of 1.0

If an open command expires while it waits for the valve, the cloud can show the valve as open although it stayed closed. The gateway tells the cloud "open" as soon as the command waits for the radio, as OSI OS 0.9 does. The dashboard on the gateway shows the command as pending, not the valve as open. The cloud is expected to correct itself with the next report of the valve (not tested).

A gateway that stalls for more than about 200 ms can lose a single uplink. ChirpStack puts a received frame into Redis for 400 ms, waits 200 ms for copies from other gateways and then reads it back; if that read comes too late, the entry has expired and ChirpStack drops the frame. OSI OS 0.9 has the same code (4.12.1 and 4.20.2 compared). It was seen in the emulator at half speed, not on a board.

The bench test on a real Pi 4 and on a real Pi 5 counts it. The first number is the frames lost this way, the second all frames received in the same log, which holds at most two files of 2 MiB:

```bash
cat /data/log/osi-system.log* | grep -c 'Zero items in collect set'
cat /data/log/osi-system.log* | grep -c 'Frame received, uplink_id'
```

Record both numbers. One or more in the first is a finding to report before the image goes further.

### The release smoke on foundation/1.0

Both jobs must pass. Any failure blocks the release. There is no exceptions file.

| Job | Local command |
|---|---|
| `release-runtime-smoke` | `sh scripts/go-release-smoke.sh arm64` |
| `release-stock-runtime-smoke` | `sh scripts/go-release-smoke.sh amd64` |

Use Go, bubblewrap and a populated module cache. On amd64, the arm64 run needs qemu-user registered with binfmt and counts as emulated.

On a fresh synthetic card, the backend sends a five-minute open and a close. The smoke checks the requests that reach the ChirpStack stand-in and the valve state shown after synthetic reports. It leaves a second open queued for 100 seconds after a restart. The queue must still contain one frame, with no new calls. Cancel must empty it. Four broken builds must fail at the expected step. They change the open byte, the destination device, the close byte or the queue flush on cancel.

This test cannot prove radio transmission, valve movement or cloud redelivery. Image and hardware checks remain separate.

### Known red on foundation/1.0, and why

Up to 2026-12-21 no workflow had run on `foundation/1.0` or `edge/rewrite`. Since then a push to `foundation/1.0` starts the hygiene scan (`doc-hygiene.yml`), the GUI checks (`typecheck.yml`, `ui-core.yml`, `history-uplot-core.yml`) and the tests of the image's gates and first-boot scripts (`go-image.yml`). Pushes also run the Go suite and both release smoke jobs. The list below was measured by hand on 2026-12-21, at `dda592c6`, by running each step of the 21 workflows on a workstation. Of 367 steps, 238 fail because of what this branch is, 96 pass, 2 could not run there, and 31 were left out (package installs, pull-request steps, browsers, other shells).

**Red by design, 226 steps.** The Pi 5 overlay carries no Node payload, and the Pi 4 image of 1.0 is `bcm2711`, whose `files/` is a link to the Pi 5's. Nobody fixes these by copying files into `bcm2709`.

| Reason | Steps |
|---|---|
| The step reads a removed payload path: `flows.json`, an `osi-*` helper module or `chirpstack-bootstrap.js` | 179 |
| The step runs a test file that was removed with the payload | 41 |
| `verify-profile-parity.js` compares the Pi 5 profile with `bcm2709`, the 32-bit profile that 1.0 does not build | 4 |
| `verify-test-inventory.js` and its test: 96 lines name removed test files. Another 19 lines are not by design, see below | 2 |

Six of the pre-build checks above are among them: `verify-profile-parity.js`, `verify-chameleon-calibration.js`, `verify-strega-gen1.js`, `verify-communication-contract.js`, `check-mqtt-topics.sh` and `verify-sync-flow.js`. They go to the Go-only layout commit on `edge/rewrite`, which removes `bcm2709` with its references renamed, retargets or removes the parity verifier, and updates the wording of `AGENTS.md`.

**Red, and not by design, 12 steps.** What they test is still in 1.0, and the check was not adapted when its surroundings changed:

- `test-chirpstack-log-capture.js`: `chirpstack.init` now reads the API secret from UCI, and the test's stand-in does not know that key.
- `web/farm-sim`, three steps: it imports `et0`, `crop-kc` and `zone-env` from the removed payload, so it cannot be built here.
- `tools/raspi5/test_acceptance.py` and `tools/raspi4/test_acceptance.py`: the emulator suites look for `updated_bootstrap_verified()` in `osi-bootstrap`. The 1.0 script has no such function, so the suites cannot accept a 1.0 image yet.
- `test-image-boot-growth.js`, 40 of 203 cases: they read `etc/init.d/osi-db-integrity`, which was removed.
- `test-osi-identityd.sh` reads `openwrt/osi-os.config`, removed with the move to 24.10.7.
- The inventory workflow's step 10, 1 of 28 tests: it reads `98_osi_node_red_seed`, which was removed.
- `test-deploy-gateway-setup.js`, 5 of 36: they test the 0.9 caller of the bootstrap, which `27632c3d` replaced.
- `test-deploy-gateway-commands.js`, `test-tailscale-init.js` and `test-deploy-tailscale-init.js`, two steps: `deploy.sh` pins the 0.9 tailscale init by hash, and `27632c3d` changed a comment in that file.

The 19 remaining inventory lines name tests under `edge/harness` and `edge/package/test` that no workflow runs. They are red on `edge/rewrite` too. No workflow runs a Go test either.

## Troubleshooting

### `quilt: command not found`

Install `quilt` system-wide or build it locally from `openwrt/dl/quilt-0.68.tar.gz`
as shown above, then rerun with `PATH="$HOME/.local/bin:$PATH"`.

### `image-with-padded-rootfs.patch can be reverse-applied`

This can happen when the OpenWrt tree already contains the rootfs padding logic.
Proceed only after confirming:

```bash
grep -n 'ROOTFSPADDING' openwrt/target/linux/bcm27xx/image/gen_rpi_sdcard_img.sh
```

and after the remaining target patches are applied.

### Build fails with missing packages

Run `make update` only when intentionally refreshing feeds for the current
checkout, then retry. If the feed state is corrupted:

```bash
make clean
make init
```

### Rust compilation OOM

Keep `CARGO_BUILD_JOBS=2` unless the build host has enough RAM for more.

### No space left on device

Free disk space. If Docker is used:

```bash
docker system prune -a
```
