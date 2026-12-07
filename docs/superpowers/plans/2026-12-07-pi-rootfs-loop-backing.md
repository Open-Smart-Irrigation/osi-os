# Identify the Pi rootfs loop backing device

Queue this boot-path fix after EB22 and before the 23 December 0.9 candidate image build. The native Pi 5 run of `ac40c18a` passed 17 of 18 cases. The later-boot flows case stopped in the read-only geometry probe before it could stage the stale flows or cut power. A disposable boot reproduced the same result. The reported overlay was ext4 rw on `/dev/loop0` with backing path `/mmcblk0p2`, offset `76808192` and size limit `0`.

## Cause

Live main `f80acd54970bec42539040c616d03a1b94a4af12` ships the same `osi-rootfs-grow.sh` bytes as the failed build in both maintained profiles. The loop case sends the sysfs path to `osi_rootfs_partition_source`. After `readlink -f`, that function accepts `/dev/mmcblk0p2` or verifies `/dev/root` against the mount's device number. It rejects `/mmcblk0p2` before reading the offset. The same target selection runs in S07 writeback monitoring, S08 resize and the automatic grow and reboot paths.

OpenWrt fstools attaches the loop to an open root partition descriptor. Linux renders `backing_file` from the retained file's mount and dentry with `file_path`. When the mount walk ends at a detached device filesystem, the reported path can start at that filesystem's root. This explains the short spelling after an early-boot device mount handoff. The reported snapshot does not identify the exact mount transition that detached the path.

[Pinned fstools loop setup](https://github.com/openwrt/fstools/blob/408c2cc48e6694446c89da7f8121b399063e1067/libfstools/rootdisk.c#L136-L179) · [Linux loop attributes](https://github.com/torvalds/linux/blob/v6.6/drivers/block/loop.c#L630-L649) · [Linux mount path walk](https://github.com/torvalds/linux/blob/v6.6/fs/d_path.c#L99-L129)

## Proposed patch

Use the existing `osi-rootfs-flush` binary for one read-only command, `check-loop-backing LOOP MAJOR:MINOR`. It is in both image profiles. A loop status ioctl exposes the underlying block device number even when its saved path is detached. The kernel fills `lo_rdevice` from the backing inode's device number. `lo_device` identifies the backing inode's filesystem. [Linux loop status](https://github.com/torvalds/linux/blob/v6.6/drivers/block/loop.c#L1268-L1279)

1. In `feeds/chirpstack-openwrt-feed/apps/osi-rootfs-flush/src/osi-rootfs-flush.c`, add `<linux/loop.h>`, `<sys/ioctl.h>` and `<sys/sysmacros.h>`. Dispatch `argc == 4 && !strcmp(argv[1], "check-loop-backing")` at the start of `main`. Open `argv[2]` with `O_RDONLY | O_CLOEXEC`, issue `ioctl(fd, LOOP_GET_STATUS64, &status)` into a zero-initialized `struct loop_info64` and close the descriptor. Preserve the ioctl errno across close on failure. Reject a failed open or ioctl and a zero `lo_rdevice`. Format `major((dev_t)status.lo_rdevice)` and `minor((dev_t)status.lo_rdevice)` as `%u:%u` and compare with `argv[3]`. Return 0 only on equality. Use the existing error format and extend the usage line. Bump `PKG_RELEASE` from 2 to 3 in the package Makefile so the image build picks up the revised executable.
2. In both `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-rootfs-grow.sh` and its bcm2709 mirror, replace the loop branch's call to `osi_rootfs_partition_source "$backing" /rom` with this case. Add `expected` to the function's local declarations.

   ```sh
   case "$backing" in
   /mmcblk0p2)
     [ "$ROOT_MOUNT" = /overlay ] || return 1
     expected="$(cat /sys/class/block/mmcblk0p2/dev)" || return 1
     [ -n "$expected" ] || return 1
     /usr/libexec/osi-rootfs-flush check-loop-backing "$ROOT_SRC" "$expected" || return 1
     ;;
   *)
     osi_rootfs_partition_source "$backing" /rom || return 1
     ;;
   esac
   ```

   The checked loop still has to pass the ext4 rw, positive aligned offset and zero size-limit tests. The growth callers still check the partition and loop capacities. A same-named regular file or different device number fails the probe. Source and package edits follow boot-path review.

## Verification after EB22

1. With the regression-only commit, run `node --test --test-name-pattern='verifies early-boot loop backing' scripts/test-image-boot-growth.js` inside the normal `osi-heavy` slot. Expect the matching-device case to fail under ash and dash because the shell rejects the short path. Expect the three rejection controls per shell to pass. The test runs the real S08 init with scratch mounts and stubs the new read-only command's result.
2. After the fix, repeat the focused command. Expect all eight cases to pass with BusyBox and dash installed. Run `node --test scripts/test-image-boot-growth.js`, `node --test scripts/test-rootfs-writeback.js`, `node scripts/verify-profile-parity.js` and the POSIX formatting check from `.github/workflows/image-boot-growth.yml`. Expect exit 0 and no skipped fault cases. Run the same verification independently on the review head.
3. On `osi-build-01`, obtain a checksum-verified Pi 5 diagnostic archive built from the reviewed fix and a matching offline release tree. In the disposable guest, capture the overlay and ROM mount records, the loop backing path, offset and size limit, and `/sys/class/block/mmcblk0p2/dev`. Record an exit 0 from `osi-rootfs-flush check-loop-backing /dev/loop0 "$(cat /sys/class/block/mmcblk0p2/dev)"`. The same read-only probe must fail on the wrong partition number and on a loop with a regular-file backing. Use a scratch guest for the latter control. Record whether the short spelling recurs. If it does not, retain the original-image reproduction as the observed failure and label the diagnostic run's spelling in its receipt.
4. Run the command in `docs/build/raspi5-emulator-acceptance.md` on those pinned inputs with `--flows-power-cut-only` appended. The focus includes the first-boot and upgrade cuts as well as the later-boot case. Require `Flows cut on later boot` PASS, the no-cut clone control, a Boot 2 marker followed by QEMU exit `-9`, the corrected flows digest and stamp on the inspection clone, and HTTP 401 after normal recovery. Keep `inputs.txt`, `results.log`, `later-boot.log` and terminal cleanup evidence. This is the pre-candidate diagnostic. The release images still run their ordinary Pi 4 and Pi 5 acceptance gates.
