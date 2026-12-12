# Identify the Pi rootfs loop backing device

The native Pi 5 run of `ac40c18a` passed 17 of 18 cases. During Boot 1 setup for the later-boot flows cut, `finish_first_boot()` completed its bootstrap, outbox and API checks, then stopped in the read-only `GEOMETRY` probe. Offline staging and the Boot 2 cut never started. The archived console shows an ext4 rw overlay on `/dev/loop0` and a reduction of 150,016 sectors in loop capacity, equivalent to 76,808,192 bytes. The separate disposable-boot account reports backing path `/mmcblk0p2`, offset `76808192` and size limit `0`. The raw receipt for that account has not been located.

## Cause

Main `ac6f41b25d7c81eea36f7a05c67d20e25fe72e93` ships the same `osi-rootfs-grow.sh` bytes as the failed build in both maintained profiles. The loop case sends the sysfs path to `osi_rootfs_partition_source`. After `readlink -f`, that function accepts `/dev/mmcblk0p2` or verifies `/dev/root` against the mount's device number. It rejects `/mmcblk0p2` before reading the offset.

The original geometry observation leaves the growth stamp, pending marker, and growth logs unverified. A completed overlay would bypass the startup growth checks. A pending S08 resize can encounter the same short path on a later boot even if the original partition step succeeded. S07, S10 and S96 also use this helper when their existing state checks call for growth. Correct the shared target selection so each caller gets the same verified partition identity, then verify growth separately on the fixed image.

OpenWrt fstools attaches the loop to an open root partition descriptor. Linux renders `backing_file` from the retained file's mount and dentry with `file_path`. When the mount walk ends at a detached device filesystem, the reported path can start at that filesystem's root. This explains the short spelling after an early-boot device mount handoff. The reported snapshot does not identify the exact mount transition that detached the path.

[Pinned fstools loop setup](https://github.com/openwrt/fstools/blob/408c2cc48e6694446c89da7f8121b399063e1067/libfstools/rootdisk.c#L136-L179) · [Linux loop attributes](https://github.com/torvalds/linux/blob/v6.6/drivers/block/loop.c#L630-L649) · [Linux mount path walk](https://github.com/torvalds/linux/blob/v6.6/fs/d_path.c#L99-L129)

## Proposed patch

Use the existing `osi-rootfs-flush` binary for one read-only command, `check-loop-backing LOOP MAJOR:MINOR`. It is in both image profiles. A loop status ioctl exposes the underlying block device number even when its saved path is detached. The kernel fills `lo_rdevice` from the backing inode's device number. `lo_device` identifies the backing inode's filesystem. [Linux loop status](https://github.com/torvalds/linux/blob/v6.6/drivers/block/loop.c#L1351-L1359)

1. In `feeds/chirpstack-openwrt-feed/apps/osi-rootfs-flush/src/osi-rootfs-flush.c`, add `<linux/loop.h>`, `<sys/ioctl.h>` and `<sys/sysmacros.h>`. Dispatch `argc == 4 && !strcmp(argv[1], "check-loop-backing")` at the start of `main`. Open `argv[2]` with `O_RDONLY | O_CLOEXEC`, issue `ioctl(fd, LOOP_GET_STATUS64, &status)` into a zero-initialized `struct loop_info64` and close the descriptor. Preserve the ioctl errno across close on failure. Format `major((dev_t)status.lo_rdevice)` and `minor((dev_t)status.lo_rdevice)` as `%u:%u` with unsigned casts. Use `ENODEV` for zero `lo_rdevice` or a device-number mismatch and the existing `perror` for all failures. Extend usage with the new command. Bump `PKG_RELEASE` from 2 to 3.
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

1. With the regression-only commits, use the normal `osi-heavy` slot for:

   ```sh
   CI=1 node --test --test-concurrency=1 \
     --test-name-pattern='verifies early-boot loop backing|compiled helper checks loop backing' \
     scripts/test-image-boot-growth.js
   ```

   On ash and dash, the matching-device case must fail because S08 refuses the short path. The four rejection controls per shell must pass. The three compiled-helper tests must fail because the command is absent. They exercise a regular file passed as the loop device, a missing path, and incomplete arguments through the existing `packagedFlush()` build.
2. After the fix, repeat the focused command and require all 13 cases to pass. Run `node --test scripts/test-image-boot-growth.js`, `node --test scripts/test-rootfs-writeback.js`, `node scripts/verify-profile-parity.js` and the POSIX formatting check from `.github/workflows/image-boot-growth.yml`. Expect exit 0 and no skipped fault cases. Run the same verification independently on the review head. The regular-file command test exercises a real failed ioctl. The working block-backed loop and the zero-device result on a file-backed loop are guest checks.
3. On `osi-build-01`, use a checksum-verified Pi 5 diagnostic archive built from the reviewed fix and a matching offline release tree. Save the original partition 2 start and sector count from the archive. Boot the harness's 16 GiB scratch disk through the normal growth sequence, allowing the requested clean growth reboot. Require the final partition to keep the original start, gain sectors and end at the disk boundary. Capture `/etc/osi-rootfs-grow.partitioned`, confirm `/etc/osi-rootfs-grow-needs-resize` is absent, and retain `osi-rootfs-grow` log lines or their recorded absence. Save the overlay and ROM mounts, loop backing path, offset, size limit, partition and loop sector counts, and the ext4 size from `df -P /overlay`. Require the loop to cover partition 2 after the squashfs offset and ext4 to occupy 95–100% of the loop. Record exit 0 from `/usr/libexec/osi-rootfs-flush check-loop-backing /dev/loop0 "$(cat /sys/class/block/mmcblk0p2/dev)"`. For `/usr/libexec/osi-rootfs-flush check-loop-backing /dev/loop0 "$(cat /sys/class/block/mmcblk0p1/dev)"` require exit 1 with `No such device`. In a separate scratch guest, use `mkfs.ext4` on a temporary file and BusyBox `mount -t ext4 -o loop,ro`. Confirm the loop backs that file, require the same exit 1 and diagnostic, and unmount it. Record whether the short path recurs and verify the archive's checksum after both guests stop.
4. Run the command in `docs/build/raspi5-emulator-acceptance.md` on those pinned inputs with `--flows-power-cut-only` appended. The focus includes the first-boot and upgrade cuts as well as the later-boot case. Require `Flows cut on later boot` PASS, the no-cut clone control, a Boot 2 marker followed by QEMU exit `-9`, the corrected flows digest and stamp on the inspection clone, and HTTP 401 after normal recovery. Keep `inputs.txt`, `results.log`, `later-boot.log` and terminal cleanup evidence. If the normal growth reboot interrupts the baseline, preserve that failure as a harness issue. The release images still run their ordinary Pi 4 and Pi 5 acceptance gates.
