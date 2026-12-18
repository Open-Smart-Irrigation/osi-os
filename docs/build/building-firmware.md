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

### Raspberry Pi 4 / 400, 64-bit (edge rewrite lane)

`full_raspberrypi_bcm27xx_bcm2711` builds a 64-bit (aarch64, Cortex-A72)
image for the Pi 4, 400 and CM4, device `rpi-4`. It is not a 1.0 release
target; the 1.0 Pi 4 image stays bcm2709. Its `files/` is a symlink to the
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

The images of `foundation/1.0` carry the Go runtime and no Node payload. Their tree differs from the 0.9 one in three ways, and each changes a step above:

- `openwrt/` and `feeds/chirpstack-openwrt-feed` are tracked trees, not submodules. `make init` and `make update` cannot run: their submodule steps name the upstream repositories for both paths.
- The Pi 5 overlay carries no Node payload. Six of the seven checks under Pre-Build Checks read it, or the parity of the two Node-RED profiles, and fail on this branch. See [Known red on foundation/1.0](#known-red-on-foundation10-and-why).
- The packages feed gets two Rust patches, and the toolchain needs LLVM 21.

No 1.0 build has run yet. This section is written from the tree. The first build corrects it.

Targets, in this order: `full_raspberrypi_bcm27xx_bcm2712` (Pi 5), then `full_raspberrypi_bcm27xx_bcm2711` (Pi 4, 64-bit). The second's `files/` is a link to the first's.

### Before the build

- **The Go side.** `edge/rewrite` is merged forward into `foundation/1.0` first. The image verifier's ninth check fails until it is. When that merge reports a modify/delete conflict under a path that `27632c3d` removed from `conf/full_raspberrypi_bcm27xx_bcm2712/files`, it resolves as the deletion. Any other conflict is a real one: it goes to the CTO and the Go lead, and nothing is built until it is settled.
- **The `osi-edge` binary.** Cross-compiled in a sealed run from the merged commit, with the Go lane's pinned toolchain: in `edge/go`, `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' ./cmd/osi-edge`. It stays outside the repository. Record its sha256 and its `go version -m` output with the build.
- **The toolchain, after the 22 December cut.** The 1.0 build needs LLVM 21. The 0.9 build does not run on the builder guest's own system, which has no LLVM. It runs in a container from the image `osi-image-builder`, built from `tools/firmware-image-builder/builder/Dockerfile`, which is on `integration/builder-install-20261110` and not on this branch: Debian stable at one package snapshot, with LLVM 19 and a Rust 1.85.0 of its own. For 1.0 that image is built again, with Rust 1.94.1 and LLVM 21. On Debian 13 the package is `llvm-21-dev`, from `trixie-backports`. It brings `llvm-21`, which installs `/usr/bin/llvm-config-21`. The line, inside that Dockerfile:

  ```bash
  apt-get install --yes llvm-21-dev
  ```

  The Dockerfile also names LLVM 19 in one other package and on three lines with paths. Those change with it. In the guest, `/home/builder/build-image.sh` builds the image from `tools/firmware-image-builder`: `docker buildx build -f builder/Dockerfile -t osi-image-builder:<tag> .` Pin the digest it prints. The 0.9 image stays as it is, with its digest. `feed-patches/packages/SOURCE.txt` says why 21.

### Steps

All paths are from the repository root.

1. **Fresh clone** at the build commit. Then:

   ```bash
   cp feeds.conf.default openwrt/feeds.conf.default
   cd openwrt
   ./scripts/feeds update -a
   cd feeds/packages
   for patch in ../../../feed-patches/packages/*.patch; do git apply "$patch"; done
   cd ../..
   ./scripts/feeds install -a
   cd ..
   ```

   The two patches apply in name order: `rust-1.94.1.patch`, then `rust-llvm-workaround.patch`, which fails without the first. If either fails, the feed checkout is not what this branch pins: stop, and do not build.

2. **Signing key.** One pair for both boards, outside the repository and in no synced folder: `/home/phil/builds/osi-10-signing/key-build` and `key-build.pub`, mode 600. The first 1.0 build creates it with `usign -G` if it is absent. Link both into `openwrt/` before each profile's build:

   ```bash
   ln -s /home/phil/builds/osi-10-signing/key-build openwrt/key-build
   ln -s /home/phil/builds/osi-10-signing/key-build.pub openwrt/key-build.pub
   ```

   Without the links, `package/base-files/Makefile` (lines 133 to 137) mints a new pair in the tree, which is how 0.9 got two. `switch-env` keeps the links, because the tree ignores `key-build*`; `make dirclean` removes them. The build derives `openwrt/key-build.ucert` from the pair each time. The signing rule itself (`include/image-commands.mk`, lines 94 to 98) is unchanged.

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
   cmp .config ../conf/full_raspberrypi_bcm27xx_bcm2712/.config
   make OSI_EDGE_BINARY=/path/to/osi-edge download
   CARGO_BUILD_JOBS=2 make OSI_EDGE_BINARY=/path/to/osi-edge -j4 > ../tmp/build-pi5-1.0.log 2>&1
   cd ..
   ```

   `make defconfig` leaves its result as a regular file `openwrt/.config`; the profile's committed `.config` is not touched. If the two differ, the committed one is not in `defconfig` form: move the result into the profile, read the diff, commit it as the profile's `.config`, and start again from a clean tree. A1 carried the profiles' configuration to 24.10.7 without a `defconfig`, so the first build is where this comparison is first made.

   The whole step runs through the heavy gate, in the background class: `osi-heavy run --priority background -- <command>`.

5. **After each profile.** In the output directory, `sha256sum -c sha256sums`. Then the verifier on the root filesystem, from the repository root:

   ```bash
   sh scripts/verify-go-image.sh --source . --rootfs <root-bcm27xx directory under openwrt/build_dir> --goarch arm64
   ```

### Known red on foundation/1.0, and why

On this branch these fail by design, and nobody makes them pass by copying files into place: `node scripts/verify-profile-parity.js` (10 checks), `node scripts/verify-sync-flow.js`, `node --test scripts/test-tailscale-init.js` (2 of 12), the four pre-build checks above that load the Node payload (`verify-chameleon-calibration.js`, `verify-strega-gen1.js`, `verify-communication-contract.js`, `check-mqtt-topics.sh`), and 96 of the lines of `node scripts/verify-test-inventory.js`, which name workflow steps that run removed Node tests. Two things cause all of them. The Pi 5 overlay carries no Node payload. And the parity checks compare the Pi 5 profile with `bcm2709`, the old 32-bit profile, which 1.0 does not build: the Pi 4 image of 1.0 is `bcm2711`, whose `files/` is a link to the Pi 5's. They go green only with the Go-only layout commit on `edge/rewrite`, which removes `bcm2709` with its references renamed, retargets or removes the parity verifier, and updates the wording of `AGENTS.md`.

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
