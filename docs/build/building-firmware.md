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
cd /path/to/osi-os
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
osi-os-1.0.0-bcm27xx-bcm2712-rpi-5-squashfs-factory.img.gz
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
Its `.config` is the bcm2712 one with the target, the architecture and the
Pi 4 differences switched; run `make defconfig` inside `openwrt/` after
`switch-env` and before the first build, and keep the resulting `.config`.

```bash
make switch-env ENV=full_raspberrypi_bcm27xx_bcm2711
cd openwrt && make defconfig
CARGO_BUILD_JOBS=2 make -j4 > ../tmp/build-pi4-64-full-image.log 2>&1
```

Output: `openwrt/bin/targets/bcm27xx/bcm2711/`. A Pi 4 moves between the
32-bit and the 64-bit image only by reflashing; a script upgrade cannot
change the architecture.

To boot a Pi 4 image in the emulator, take the binary that fits its device
tree. The emulator has one fixed PCIe window, at CPU address 0x600000000, and
0.9 and 1.0 need different ones:

| Image | Device tree | PCIe window | Emulator |
|---|---|---|---|
| 0.9, 32-bit, bcm2709 | Linux 6.6 | bus 0x80000000, 2 GiB | built before commit 8e93a2334 |
| 1.0, 64-bit, bcm2711 | Linux 6.12 | bus 0xc0000000, 1 GiB | built from commit 8e93a2334 or later |

With the wrong binary the kernel panics in `quirk_usb_early_handoff` less than
a second after the start. That panic says nothing about the image. The launcher
of the 64-bit image refuses a wrong pair before the start, see
[tools/go-image/pi4-arm64](../../tools/go-image/pi4-arm64/README.md#which-emulator);
the 0.9 launcher in `tools/raspi4` does not check.

## Monitoring

Low CPU during package install, package index, and image generation stages is
normal. Check progress with:

```bash
tail -n 80 tmp/build-pi5-full-image.log
tail -n 80 tmp/build-pi4-full-image.log
pgrep -af 'make -j4|make\[|mksquashfs|mkfs|gen_rpi|gzip|apk'
```

## Post-Build Verification

Run checksum verification in each target output directory:

```bash
cd openwrt/bin/targets/bcm27xx/bcm2712
sha256sum -c sha256sums

cd ../bcm2709
sha256sum -c sha256sums
```

Then inspect the generated rootfs, from the root of the checkout. Paths differ by target:

```bash
# Pi 5
ROOT=$PWD/openwrt/build_dir/target-aarch64_cortex-a76_musl/root-bcm27xx

# Pi 4 / 400 / 3 / 2
ROOT=$PWD/openwrt/build_dir/target-arm_cortex-a7+neon-vfpv4_musl_eabi/root-bcm27xx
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
- `openwrt/` is OpenWrt 25.12.6, the base of ChirpStack Gateway OS 4.13.0. Packages are `.apk` files, and the image carries `apk` where 24.10 had `opkg`. The packages feed is used at its pinned commit with one patch, for the mosquitto recipe (step 1).
- The image is called OSI OS 1.0.0. `VERSION_NUMBER` in both profiles, `etc/banner` and the login page of the GUI carry the number that `96_osi_server_config` reports to the server; `scripts/verify-go-image.sh` fails when one of them differs. The base stays named beside it, in the login banner and in `/etc/openwrt_release`, which LuCI shows as the firmware version: based on ChirpStack Gateway OS 4.13.0, OpenWrt 25.12.6. The file is `osi-os-1.0.0-bcm27xx-bcm2712-rpi-5-squashfs-factory.img.gz`, for the Pi 4 the same with `bcm2711-rpi-4`.
- Node is only a build tool here, for ChirpStack's web interface, and no profile can select it for an image. The 0.9 images need Node in the image, so they are built from `main`.

The first Pi 5 image on 25.12.6 was built on 25 December 2026: a development image, signed with the test key. This section is corrected from that build. The first 64-bit Pi 4 image on this base followed on 26 December 2026, also a development image. It has started in the emulator; no real board has run either of them.

Targets, in this order: `full_raspberrypi_bcm27xx_bcm2712` (Pi 5), then `full_raspberrypi_bcm27xx_bcm2711` (Pi 4, 64-bit). The second's `files/` is a link to the first's.

### Before the build

- **The Go side.** `edge/rewrite` is merged forward into `foundation/1.0` first. The first such merge is `dda592c6`; with it the image verifier passes 9 of 9. A build that takes newer Go code needs the merge again. When it reports a modify/delete conflict under a path that `27632c3d` removed from `conf/full_raspberrypi_bcm27xx_bcm2712/files`, it resolves as the deletion. Any other conflict is a real one: the maintainers of the image and of the Go code settle it, and nothing is built before that.
- **The Node archives.** The feed's own recipe installs the official binary from nodejs.org, checked against a hash. Keep `node-v22.23.4-linux-x64.tar.gz` (sha256 `b8492284c76a54baf58d61668dd0e41ee0fc98adabf9503d30f05d08f55b4406`) with the other build inputs. The recipe also names the source archive `node-v22.23.4.tar.gz` (sha256 `4dd79de8cdc85d65cb32f48a75aee1067bf00bf94b96ecc8e4c2f82f6f0272c2`), which nothing here compiles: keep it too. Copy both into `openwrt/dl`, so that a rebuild does not depend on that site.
- **Only tested Go code.** The image takes `edge/go` only from a commit whose Edge Go run on GitHub is green. A forward merge has another commit id, so compare the trees: `git rev-parse <build commit>:edge/go` must equal `git rev-parse <green commit>:edge/go`. Record both commits and the run's address with the build.
- **The `osi-edge` binary.** Cross-compiled in a sealed run from the merged commit, with the Go lane's pinned toolchain: in `edge/go`, `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' ./cmd/osi-edge`. It stays outside the repository. Record its sha256 and its `go version -m` output with the build. Before the image build uses it, run `edge/package/test/staging-recipe.test.sh` with it: six cases, and the last line is `STAGING_RECIPE_OK (6 cases)`. The package recipe checks the binary with `go version -m`, so the build container needs a `go` command on its path.
- **The GUI.** The `osi-edge` package installs what lies in `feeds/chirpstack-openwrt-feed/apps/node-red/files/gui`. The files committed there are an older build (0.8.3). Build the GUI from `web/react-gui` at the build commit (`npm ci`, `npm run test:unit`, `npm run build`), replace that folder with `web/react-gui/build`, and record the hash of each file. After the build, compare the files in the image with those hashes.
- **The builder image.** The build runs in the builder guest, inside a container from the image `osi-image-builder`. The recipe is `tools/firmware-image-builder/builder/Dockerfile`, the same file as for 0.9, so the 0.9 image `osi-image-builder:0.1.52-candidate` serves. It is Debian 13 with GCC 14 and has everything OpenWrt 25.12.6 asks for in `include/prereq-build.mk`. OpenWrt builds CMake, Ninja, Meson and `apk` itself. Two things are missing: a `go` command on the path, which the `osi-edge` recipe needs, and `swig`, which only U-Boot needs and no bcm27xx image builds.
- **The Rust compiler, and its memory.** Rust 1.96.0 accepts an installed LLVM only from version 21, and the image has 19. The feed's recipe does not look for one: it builds the LLVM 22.1.2 that comes with Rust's source, as ChirpStack's own build does. That compiles about 3,600 more C and C++ files. Rust's build starts one job per CPU it can see, whatever `make -j` says, and a job can take about 2 GB. In a container that sees 32 CPUs under a 20 GB limit it would run out of memory. Give the container for this step fewer CPUs, for example `docker run --cpus 8`. Measured with 8 CPUs and a 20 GB limit on 24 and 25 December: 53 and 56 minutes. The container reached its limit, file cache included, and nothing was killed for lack of memory.
- **One package version for each package that leaves the build.** `apk` calls a package newer by its version alone. Raise `PKG_RELEASE` in `openwrt/package/utils/osi-edge/Makefile` by one for every later `osi-edge` of the same `PKG_VERSION`: 1.0.0-r1, then 1.0.0-r2. A new `PKG_VERSION` starts at 1 again. Commit the new number before `make switch-env`, which restores the `openwrt` folder from the commit.

### Steps

All paths are from the repository root. Every command below runs inside the 1.0 builder container in the guest, exactly as the 0.9 build commands do: through the same guest-build flow, with the new tag.

1. **Fresh clone** at the build commit. Then:

   ```bash
   cp feeds.conf.default openwrt/feeds.conf
   cd openwrt
   ./scripts/feeds update -a
   git -C feeds/packages apply "$PWD/../feed-patches/packages/mosquitto-source.patch"
   ./scripts/feeds update -i
   ./scripts/feeds install -a
   cd ..
   ```

   The patch is OpenWrt's own repair of the mosquitto recipe. The mosquitto project replaced its 2.0.23 archive after the pinned commit, and without the patch the build refuses the download. If `git apply` fails, stop. The patch goes when the pinned feed has both commits that its header names.

   `scripts/feeds` turns the `src-link` line into a link inside `openwrt/feeds`, so its path starts from there: `../../feeds/chirpstack-openwrt-feed`. `feeds.conf` takes precedence over the tracked `openwrt/feeds.conf.default`, git ignores it, and `switch-env` leaves it alone.

   Fetch the feeds before the first `make switch-env`. `feeds update` runs `defconfig` on `openwrt/.config`, which `switch-env` turns into a link to the committed profile; without the feeds' packages in OpenWrt's list, `defconfig` drops their settings from that profile. To fetch the feeds again later, first run `rm -f openwrt/.config` and `git checkout -- conf`.

   `git -C openwrt/feeds/packages rev-parse HEAD` must print `edfb777ba8f968e7b937bc887ec9016441145f1a`. That commit already has Node 22.23.4 and Rust 1.96.0, so the mosquitto patch is the only one. `feeds install` prints `WARNING: Not overriding core package 'parted'`, as it should: OSI's `parted` in `openwrt/package/utils/parted` is the one that gets built, and it has to be, because the feed's copy changes the disk ID when the image grows its partition.

2. **Signing key.** Packages are signed with an elliptic-curve key pair (prime256v1), `private-key.pem` and `public-key.pem` in `openwrt/`. If the private key is missing, `openwrt/package/Makefile` (lines 62 to 66) makes a new pair without asking, and the image then trusts a key that nobody recorded.

   Only the owner makes the release key: one pair for both boards, in a private folder outside the repository and in no synced folder. Until it exists there are only test images. Their pair lies in a private folder too, the image files carry `TEST-KEY` in their names, and none of them goes to a gateway. No private key goes into the repository, an evidence folder, an archive or a prompt. The owner's commands, run once:

   ```bash
   mkdir -m 700 <private folder>
   (umask 077; openssl ecparam -name prime256v1 -genkey -noout -out <private folder>/private-key.pem)
   openssl ec -in <private folder>/private-key.pem -pubout -out <private folder>/public-key.pem
   sha256sum <private folder>/public-key.pem
   ```

   The last line is the record that every release image is compared with. Before each profile's build, link the private key and copy the public one. The container must see the private folder under the same path.

   ```bash
   ln -s <private folder>/private-key.pem openwrt/private-key.pem
   install -m 644 <private folder>/public-key.pem openwrt/public-key.pem
   ```

   The public key has to be a copy. The build puts it into the image as it finds it, and a link would arrive there as a dead link; `scripts/verify-go-image.sh` refuses such an image. Git ignores both files, so `switch-env` keeps them. `make dirclean` and `make distclean` keep them too: remove both by hand after the build.

   The older pair `key-build` is not needed. With `apk` it signs no package, and the build does not make one. It would only sign the image file for `sysupgrade`, which 1.0 does not support.

   **What proves the key in an image.** `etc/apk/keys/public-key.pem` in the root filesystem has the recorded sha256. The only other key there is `openwrt-25.12.pem`, from OpenWrt's keyring package. The second proof is a signature made with the private key. The build signs the package index, not each `.apk`, so check the index with a folder that holds only the recorded public key:

   ```bash
   openwrt/staging_dir/host/bin/apk --keys-dir <folder with only public-key.pem> verify openwrt/bin/targets/bcm27xx/bcm2712/packages/packages.adb
   ```

   An `osi-edge` package that is installed by hand needs its own signature. It is made where the private key is, with the same `apk`: `apk adbsign --allow-untrusted --sign-key <private folder>/private-key.pem osi-edge-1.0.0-r2.apk`. The `verify` command above then checks the file.

   The package does not stop the running service. Installed over a running `osi-edge`, it would leave the old program running beside the new file. So stop it first with `/etc/init.d/osi-edge stop`, wait until `pidof osi-edge` prints nothing, and only then call `apk`. There is no field update for 1.0 yet; this is for test boards.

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
   diff <(git show HEAD:conf/full_raspberrypi_bcm27xx_bcm2712/.config | grep '^CONFIG_' | sort) <(grep '^CONFIG_' .config | sort)
   make OSI_EDGE_BINARY=/path/to/osi-edge download
   CARGO_BUILD_JOBS=2 make OSI_EDGE_BINARY=/path/to/osi-edge -j4 > ../tmp/build-pi5-1.0.log 2>&1
   cd ..
   ```

   `openwrt/.config` is a link to the profile's committed `.config`, and `make defconfig` writes through it. Comparing the two files compares one with itself, so the check takes the committed one from git. It compares the settings only: `defconfig` also adds lines of the form `# CONFIG_... is not set`, which change nothing. If the check prints a line, stop: a setting was lost or added. Find out why before you build. Both 1.0 profiles passed this check on 25 December.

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

The Gateway Mesh of ChirpStack is off, and OSI OS does not test it. Version 4.1.4 reads the setting `root_key` and no longer `signing_key`. A mesh switched on without a `root_key` does not start, because the empty value is written into its configuration.

Tailscale sends no logs to its maker (`TS_NO_LOGS_NO_SUPPORT=true` in `/etc/init.d/tailscale`). Its maker gives no support for a gateway without them. In a tailnet with network flow logs switched on, Tailscale can refuse to run on such a gateway. This has not been tried with a 1.0 board; the first permitted contact of one with the tailnet checks it.

ChirpStack Gateway OS 4.13.0 shows statistics pages in LuCI (collectd). OSI OS leaves them out, as in every earlier version.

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
- `test-image-boot-growth.js`, 40 of 206 cases: they read `etc/init.d/osi-db-integrity`, which was removed.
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

and after the remaining target patches are applied. Only the 0.9 profile bcm2709
still has this patch. OpenWrt 25.12 has the padding itself.

### Build fails with missing packages

Run `make update` only when intentionally refreshing feeds for the current
checkout, then retry. If the feed state is corrupted:

```bash
make clean
make init
```

### Rust compilation OOM

Keep `CARGO_BUILD_JOBS=2` unless the build host has enough RAM for more. That
variable limits the packages written in Rust. The compiler itself takes one job
per CPU it can see; limit it as described under [Before the build](#before-the-build).

### No space left on device

Free disk space. If Docker is used:

```bash
docker system prune -a
```
