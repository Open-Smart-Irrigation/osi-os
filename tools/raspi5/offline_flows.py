"""Powered-off staging and the normal-boot control for the later flows cut."""
from contextlib import contextmanager
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import struct
import subprocess
import tempfile
import time

from boot_safety import LATER_FLOWS_JS, STALE_BROKER
from suite_vm import FLOWS_COMMITTED, POWER_DOWN, SLOW_BOOT_SECONDS, timed
from upgrade_suite import checked, wait_for_api


RESTART_DRAINED = r"""
drained() {
    run=/var/run
    # identityd writes the sentinel before it unlinks the request.
    for path in "$run"/osi-node-red-restart-requests/*.json "$run/osi-identity-restart.json" "$run/osi-identity-restart-complete.json"; do
        if [ -e "$path" ] || [ -L "$path" ]; then return 1; fi
    done
}
api_status() {
    curl -s --max-time 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:1880/api/me
}
"""

BOOT_ONE_READY = 'set -e\n' + RESTART_DRAINED + r"""
bootstrap_valid() {
    test -f /etc/osi-bootstrap.done &&
        grep -q 'CHIRPSTACK_APP_SENSORS=[0-9a-f]\{8\}-' /srv/node-red/.chirpstack.env
}
bootstrap_valid
logread | grep -Fq 'osi-bootstrap: bootstrap completed successfully'
logread | grep -Fq 'osi-bootstrap: Node-RED restart requested after bootstrap'
drained
[ "$(api_status)" = 401 ]
drained
bootstrap_valid
"""

GEOMETRY = r"""set -e
. /usr/libexec/osi-rootfs-grow.sh
osi_rootfs_target
test "$ROOT_MOUNT" = /overlay
test "$ROOT_OFFSET" -gt 0
osi_rootfs_geometry
printf '%s %s %s\n' "$PART_START" "$PART_SECTORS" "$ROOT_OFFSET"
"""
STAMP = Path('etc/osi-bootstrap.done')
LOG = Path('data/log/osi-system.log')
LIVE = Path('srv/node-red/flows.json')
GROWTH_IDLE = '''test ! -e /etc/osi-rootfs-grow-needs-resize &&
test ! -L /etc/osi-rootfs-grow-needs-resize'''
GROWTH_COMPLETE = 'test -f /etc/osi-rootfs-grow.partitioned &&\n' + GROWTH_IDLE
# What a guest wait raises when the guest ends under it.
GUEST_LOST = (RuntimeError, TimeoutError, BrokenPipeError)
# From the interrupted shell command to the end of QEMU. A Pi 4 guest has taken about 7 s.
GROWTH_EXIT_SECONDS = 60


def read_mbr(disk):
    with disk.open('rb') as image:
        return image.read(512)


def read_archive_mbr(archive):
    # The staged candidate keeps its input format under one name, so the suffix cannot tell.
    with archive.open('rb') as raw:
        compressed = raw.read(2) == b'\x1f\x8b'
        raw.seek(0)
        return (gzip.GzipFile(fileobj=raw) if compressed else raw).read(512)


def grew_to_disk_end(disk, before, after):
    # Parted changes the ending CHS address (467:470) and the sector count (474:478).
    if (len(before) != 512 or len(after) != 512 or before[510:] != b'\x55\xaa'
            or before[:467] != after[:467] or before[470:474] != after[470:474]
            or before[478:] != after[478:]):
        return False
    start, old_sectors = struct.unpack_from('<II', before, 470)
    sectors, = struct.unpack_from('<I', after, 474)
    return start > 0 and 0 < old_sectors < sectors and (start + sectors) * 512 == disk.stat().st_size


def factory_growth_check(disk, before):
    after = read_mbr(disk)
    if after == before:
        return GROWTH_IDLE
    if not grew_to_disk_end(disk, before, after):
        raise RuntimeError('unexpected factory MBR change')
    return GROWTH_COMPLETE


def start_factory(vm, *, before_console=None):
    """Follow at most one growth reboot before arming either fresh-card flows cut."""
    disk = vm.work/'sd.img'
    before = read_mbr(disk)

    def boot():
        if before_console is not None:
            return vm.start(before_console=before_console)
        vm.start()
        return finish_first_boot(vm)

    try:
        return boot(), before
    except GUEST_LOST as error:
        accept_growth_reboot(vm, before, error)
    return boot(), before


def accept_growth_reboot(vm, before, error):
    """Reap a fresh card's one growth reboot. Raises `error` when the guest ended for any other reason."""
    if vm.process is None or vm.private or not vm.direct_io:
        raise error
    # Serial EOF or a failed shell command can race the -no-reboot exit.
    try:
        status = vm.process.wait(timeout=GROWTH_EXIT_SECONDS)
    except subprocess.TimeoutExpired:
        status = None
    if status != 0:
        raise error
    vm.stop()
    vm.require_qemu_exit(0)
    serial = vm.complete_serial()
    disk = vm.work/'sd.img'
    if (re.search(POWER_DOWN, serial) or re.search(FLOWS_COMMITTED, serial)
            or not grew_to_disk_end(disk, before, read_mbr(disk))):
        raise error
    vm.note(f'factory growth: QEMU exit 0, partition 2 extended to disk end; resuming once ({error})')


def check_host_tools():
    help_text = subprocess.run(
        ['fuse2fs', '--help'], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=5,
    ).stdout
    if b'offset=<bytes>' not in help_text:
        raise RuntimeError('fuse2fs must support mounting at a byte offset')
    subprocess.run(['fusermount3', '--version'], capture_output=True, check=True, timeout=5)
    os.close(os.open('/dev/fuse', os.O_RDWR))


def finish_first_boot(vm):
    # The request and success messages survive a completed restart. No PID
    # sampled while the coordinator is restarting is passed off as the old one.
    budget = SLOW_BOOT_SECONDS - 10
    script = f"""set -e
cat >/tmp/osi-r8-first-boot <<'SH'
{BOOT_ONE_READY}SH
end=$(( $(cut -d. -f1 /proc/uptime) + {budget} ))
while [ "$(cut -d. -f1 /proc/uptime)" -lt "$end" ]; do
    if sh /tmp/osi-r8-first-boot; then exit 0; fi
    sleep 2
done
exit 1"""
    with timed(vm, 'first boot bootstrap, drain and API', SLOW_BOOT_SECONDS):
        checked(vm, script, SLOW_BOOT_SECONDS)
    observed = checked(vm, GEOMETRY)
    if not re.fullmatch(r'[1-9][0-9]* [1-9][0-9]* [1-9][0-9]*', observed):
        raise RuntimeError('missing factory setup overlay geometry')
    return tuple(map(int, observed.split()))


def ext4_region(disk, geometry):
    """Corroborate the guest geometry against the bounded ext4 volume."""
    info = disk.lstat()
    if not stat.S_ISREG(info.st_mode):
        raise RuntimeError('expected a regular disposable disk')
    with disk.open('rb') as image:
        mbr = image.read(512)
        if len(mbr) != 512 or mbr[510:] != b'\x55\xaa' or any(mbr[478:510]):
            raise RuntimeError('unsupported scratch MBR partition table')
        boot_start, boot_sectors = struct.unpack_from('<II', mbr, 454)
        start, sectors = struct.unpack_from('<II', mbr, 470)
        if (not boot_start or not boot_sectors or boot_start + boot_sectors > start
                or not sectors or (start + sectors) * 512 > info.st_size
                or (start, sectors) != geometry[:2]):
            raise RuntimeError('scratch root partition differs from Boot 1 geometry')
        image.seek(start * 512)
        squash = image.read(96)
        if len(squash) != 96 or squash[:4] != b'hsqs' or struct.unpack_from('<H', squash, 28)[0] != 4:
            raise RuntimeError('scratch root partition is not SquashFS 4')
        squash_size, = struct.unpack_from('<Q', squash, 40)
        relative = geometry[2]
        if (squash_size < len(squash) or relative % 65536
                or not 0 <= relative - squash_size < 65536 or relative + 2048 > sectors * 512):
            raise RuntimeError('scratch overlay offset differs from SquashFS and Boot 1 geometry')
        offset = start * 512 + relative
        return offset, *ext4_volume(image, offset, sectors * 512 - relative)


def ext4_volume(image, offset, capacity):
    image.seek(offset + 1024)
    superblock = image.read(1024)
    if len(superblock) != 1024 or superblock[56:58] != b'\x53\xef':
        raise RuntimeError('scratch overlay has no ext4 superblock')
    state, = struct.unpack_from('<H', superblock, 58)
    compat, incompat, ro_compat = struct.unpack_from('<III', superblock, 92)
    journal_inode, journal_device, orphan_head = struct.unpack_from('<III', superblock, 224)
    needs_replay = bool(incompat & 4)  # EXT4_FEATURE_INCOMPAT_RECOVER
    if state != 1 or (not needs_replay and (orphan_head or ro_compat & 0x10000)):
        # EXT4_VALID_FS and EXT4_FEATURE_RO_COMPAT_ORPHAN_PRESENT
        raise RuntimeError('scratch ext4 overlay requires recovery')
    if needs_replay and (not compat & 4 or not journal_inode or journal_device):
        raise RuntimeError('scratch ext4 overlay requires recovery')
    block_shift, = struct.unpack_from('<I', superblock, 24)
    blocks, = struct.unpack_from('<I', superblock, 4)
    if incompat & 0x80:  # EXT4_FEATURE_INCOMPAT_64BIT
        high, = struct.unpack_from('<I', superblock, 336)
        blocks |= high << 32
    size = blocks * (1024 << block_shift) if block_shift <= 6 else 0
    if not 2048 <= size <= capacity:
        raise RuntimeError('scratch ext4 extent is outside its MBR partition')
    return size, needs_replay


def ext4_offset(disk, geometry):
    offset, _, needs_replay = ext4_region(disk, geometry)
    if needs_replay:
        raise RuntimeError('scratch ext4 overlay requires recovery')
    return offset


def replay_overlay_journal(disk, geometry, log):
    offset, size, needs_replay = ext4_region(disk, geometry)
    if not needs_replay:
        return
    # e2fsck reopens the volume during replay without its initial I/O offset.
    # Give it a standalone copy bounded to the validated filesystem instead.
    with tempfile.TemporaryDirectory(prefix='journal-', dir=disk.parent) as work:
        volume = Path(work)/'overlay.ext4'
        with log.open('ab') as trace:
            trace.write(f'{disk.name}: replaying ext4 journal, offset={offset} size={size}\n'.encode())
            trace.flush()
            subprocess.run(['dd', f'if={disk}', f'of={volume}', 'bs=1M', 'iflag=skip_bytes,count_bytes',
                            f'skip={offset}', f'count={size}', 'conv=sparse', 'status=none'],
                           stdout=trace, stderr=trace, check=True, timeout=300)
            if volume.stat().st_size != size:
                raise RuntimeError('incomplete scratch ext4 journal copy')
            subprocess.run(['e2fsck', '-p', '-E', 'journal_only,nodiscard', volume],
                           env={**os.environ, 'LC_ALL': 'C'}, stdout=trace, stderr=trace, check=True, timeout=300)
        with volume.open('rb') as replayed, disk.open('r+b') as image:
            if volume.stat().st_size != size or ext4_volume(replayed, 0, size) != (size, False):
                raise RuntimeError('journal replay did not produce the same clean ext4 extent')
            replayed.seek(0)
            image.seek(offset)
            for remaining in range(size, 0, -1024 * 1024):
                count = min(remaining, 1024 * 1024)
                new, old = replayed.read(count), image.read(count)
                if len(new) != count or len(old) != count:
                    raise RuntimeError('scratch ext4 extent changed during journal replay')
                if new != old:
                    image.seek(-count, os.SEEK_CUR)
                    image.write(new)
            image.flush()
            os.fsync(image.fileno())
    ext4_offset(disk, geometry)
    with log.open('a') as trace:
        print(f'{disk.name}: journal replay verified clean', file=trace)


@contextmanager
def mounted_overlay(vm, disk, geometry, *, writable=False, replay_journal=False):
    if vm.process is not None or vm.bridge is not None or not vm.direct_io:
        raise RuntimeError('offline mount requires a reaped direct-I/O guest')
    vm.require_poweroff()
    log_path = vm.receipts/'offline-overlay.log'
    if replay_journal:
        replay_overlay_journal(disk, geometry, log_path)
    offset = ext4_offset(disk, geometry)
    # fuse2fs supplies backing inode numbers itself. Newer libfuse rejects use_ino as an option.
    opts = f'offset={offset},fakeroot,' + ('rw' if writable else 'ro,norecovery')
    # The receipt directory is retained on failure. Never recursively remove
    # a mountpoint, even if FUSE could not be cleanly unmounted.
    mount = Path(tempfile.mkdtemp(prefix='mount-', dir=vm.receipts))
    try:
        with log_path.open('ab') as log:
            fuse = subprocess.Popen(['fuse2fs', '-f', '-o', opts, disk, mount], stdout=log, stderr=log)
            mounted = False
            try:
                deadline = time.monotonic() + 15
                while not mount.is_mount():
                    if fuse.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError('fuse2fs did not mount the verified scratch overlay')
                    time.sleep(0.05)
                mounted = True
                upper = mount/'upper'
                if not upper.is_dir() or upper.resolve(strict=True) != upper:
                    raise RuntimeError('scratch overlay has no regular upper directory')
                yield upper
            finally:
                try:
                    if mount.is_mount():
                        subprocess.run(['fusermount3', '-u', mount], check=True, timeout=15)
                        if fuse.wait(timeout=15) or mount.is_mount():
                            raise RuntimeError('fuse2fs did not unmount the scratch overlay cleanly')
                    elif mounted:
                        raise RuntimeError('fuse2fs mount disappeared before controlled unmount')
                finally:
                    if fuse.poll() is None:
                        fuse.kill()
                        fuse.wait(timeout=5)
    finally:
        mount.rmdir()
    if writable:
        with disk.open('rb') as stream:
            os.fsync(stream.fileno())
        ext4_offset(disk, geometry)


def upper_file(upper, relative):
    path = upper/relative
    if not stat.S_ISREG(path.lstat().st_mode) or path.resolve(strict=True) != path:
        raise RuntimeError(f'expected a regular scratch upper file: {relative}')
    return path


def stamp_receipt(upper):
    stamp = upper_file(upper, STAMP)
    info = stamp.stat()
    return info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns, hashlib.sha256(stamp.read_bytes()).hexdigest()


def stage_offline_flows(upper, good):
    live = upper_file(upper, LIVE)
    before = live.stat()
    if hashlib.sha256(live.read_bytes()).hexdigest() != good['digest']:
        raise RuntimeError('offline flows differ from the Boot 1 checkpoint')
    result = subprocess.run(['node', '-', live.parent, '-', 'stale', good['eui'], good['origin']],
                            input=LATER_FLOWS_JS, text=True, capture_output=True, timeout=15, check=True)
    original, stale = json.loads(result.stdout)
    with live.open('rb') as stream:
        os.fsync(stream.fileno())
        actual = hashlib.file_digest(stream, 'sha256').hexdigest()
    after = live.stat()
    if (before.st_ino, before.st_mode, before.st_uid, before.st_gid) != (
            after.st_ino, after.st_mode, after.st_uid, after.st_gid):
        raise RuntimeError('offline staging changed upper flows inode, mode or ownership')
    if (original != good or stale['digest'] == good['digest']
            or stale['broker'] != STALE_BROKER or actual != stale['digest']):
        raise RuntimeError('offline staging did not produce the exact stale flows')
    return stale


def verify_factory_flows(upper, state):
    live = upper_file(upper, LIVE)
    origin = upper_file(upper, LIVE.parent/'.image-flows-origin')
    active = live.parent/'payloads/active'
    if (active.exists() or active.is_symlink()
            or hashlib.sha256(live.read_bytes()).hexdigest() != state['digest']
            or hashlib.sha256(origin.read_bytes()).hexdigest() != state['originBytes']):
        raise RuntimeError('offline flows, factory origin or topology differ')


def verify_no_cut_boot(log_before, log_after, *, serving_pid, marker, stamp_before, stamp_after):
    if not log_before.endswith(b'\n') or not log_after.startswith(log_before):
        raise RuntimeError('control clone lost early boot log coverage')
    if stamp_before != stamp_after:
        raise RuntimeError('bootstrap stamp changed on the control clone')
    log = log_after[len(log_before):].decode('utf-8', errors='replace')
    lines = log.splitlines()
    witnesses = [i for i, line in enumerate(lines) if line.endswith('osi-r8-control: ' + marker)]
    starts = re.findall(r'(?m)\bnode\[(\d+)\]: .*\[info\] Node-RED version:', log)
    init_calls = re.findall(r'(?m)\bnode-red\.init: persistent syslog sink (?:already set|enabled) ', log)
    if (len(witnesses) != 1 or len(init_calls) != 1 or starts != [str(serving_pid)]
            or 'osi-bootstrap:' in log
            or re.search(r'\bnode\[\d+\]: .*\[info\] Stopp(?:ing|ed) flows', '\n'.join(lines[:witnesses[0]]))):
        raise RuntimeError('control clone did not show one boot init and one serving Node-RED start')


def observe_control(vm):
    output = checked(vm, 'set -e\n' + RESTART_DRAINED + r"""
node_pid() {
    info=$(ubus call service list '{"name":"node-red"}') || return 1
    jsonfilter -s "$info" -e '@["node-red"].instances.*.pid'
}
drained
before=$(node_pid)
[ -n "$before" ]
[ "$(api_status)" = 401 ]
[ "$(node_pid)" = "$before" ]
drained
boot=$(cat /proc/sys/kernel/random/boot_id)
logger -t osi-r8-control "$boot $before"
printf '%s %s\n' "$boot" "$before"
""")
    if not re.fullmatch(r'[0-9a-f-]{36} [1-9][0-9]*', output):
        raise RuntimeError('missing stable control-boot process receipt')
    return output


def run_no_cut_control(vm, original, geometry, good, stamp_before, log_before):
    clone = vm.work/'control.img'
    if clone.exists() or clone.is_symlink():
        raise RuntimeError('control clone already exists')
    try:
        subprocess.run(['cp', '--reflink=auto', '--sparse=always', original, clone], check=True)
        vm.launch(control=True)
        vm.console()
        wait_for_api(vm)
        marker = observe_control(vm)
        vm.poweroff()
        serial = (vm.receipts/f'qemu-{vm.boots}.serial').read_bytes()
        expected = good['digest'].encode(), b'image'
        if re.findall(FLOWS_COMMITTED, serial) != [expected]:
            raise RuntimeError('control clone did not publish the expected flows exactly once')
        with mounted_overlay(vm, clone, geometry, replay_journal=True) as upper:
            log_after = upper_file(upper, LOG).read_bytes()
            verify_no_cut_boot(log_before, log_after, serving_pid=marker.split()[1], marker=marker,
                               stamp_before=stamp_before, stamp_after=stamp_receipt(upper))
            verify_factory_flows(upper, good)
        (vm.receipts/'later-boot-control.syslog').write_bytes(log_after[len(log_before):])
        vm.note(f'Boot 2 control: kernel_boot_pid={marker} one start, API 401, bootstrap unchanged and drain verified',
                name='later-boot.log')
    finally:
        vm.stop()
        clone.unlink(missing_ok=True)
