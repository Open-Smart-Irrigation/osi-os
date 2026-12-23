#!/usr/bin/env python3
"""Copy a powered-off 0.9 gateway card to a new 1.0 card on an offline Linux host.

The old card is read, never mounted or written. The new card cannot boot until
everything on it was read back. A run that stops is started again; there is no
resume. Standard output carries one OSI_IMPORT line at most; the reasons, which
can name devices and networks, go to the private report in the work folder.
"""
import argparse
import contextlib
import errno
import fcntl
import hashlib
import json
import os
import re
import shutil
import signal
import stat
import struct
import subprocess
import sys
import traceback
from collections import namedtuple
from pathlib import Path

import card_data
from card_data import Refused, Stage, Tree, build_stage, file_sha256, require

SECTOR = 512
CHUNK = 4 << 20
MIB = 1 << 20
FREE_SPACE = 2 << 30
CHECK_CODES = frozenset('''region_unsupported manifest_invalid file_mismatch schema_mismatch integrity_failed
    uuid_missing uuid_mismatch recovery_active eui_mismatch water_pending valve_uncertain exception_unapproved
    hold_state_invalid internal_error'''.split())
CHECK_OK = b'OSI_IMPORT CHECK_COPY OK\n'
# The ext4 defaults of e2fsprogs 1.47.0, which formats the overlay on a 1.0 gateway.
EXT4_FEATURES = ('none,sparse_super,large_file,filetype,resize_inode,dir_index,ext_attr,has_journal,extent,huge_file,'
                 'flex_bg,metadata_csum,metadata_csum_seed,64bit,dir_nlink,extra_isize,orphan_file')
# The 1.0 board for each 0.9 board. bcm2709 is the 32-bit image that a Pi 4 ran.
BOARDS = {'bcm27xx/bcm2712': 'bcm27xx/bcm2712', 'bcm27xx/bcm2709': 'bcm27xx/bcm2711', 'bcm27xx/bcm2711': 'bcm27xx/bcm2711'}

Layout = namedtuple('Layout', 'boot boot_size root root_size squash_size overlay')


# ---- disk layout

def read_at(path, offset, size):
    with open(path, 'rb') as stream:
        stream.seek(offset)
        return stream.read(size)


def device_size(path):
    with open(path, 'rb') as stream:
        return stream.seek(0, os.SEEK_END)


OSI_TARGET = ('The target looks like an OSI card. Check whose data it holds. '
              'If you intend to reuse it, erase it first with a separate command.')


def check_target(path):
    # Even a damaged overlay or an older SquashFS version can hold farm data.
    mbr = read_at(path, 0, SECTOR)
    require(len(mbr) == SECTOR, 'internal_error', 'cannot read the target partition table')
    if mbr[510:] == b'\x55\xaa' and mbr[450] and mbr[466]:
        root = struct.unpack_from('<I', mbr, 470)[0]
        magic = read_at(path, root * SECTOR, 4)
        require(root and len(magic) == 4, 'internal_error', 'cannot check the second target partition')
        if magic == b'hsqs':
            raise Refused('internal_error', OSI_TARGET)


def read_layout(path, code):
    """The two partitions, and where the writable overlay starts in the second."""
    mbr = read_at(path, 0, SECTOR)
    require(len(mbr) == SECTOR and mbr[510:] == b'\x55\xaa' and not any(mbr[478:510]), code, 'not two MBR partitions')
    boot, boot_size, root, root_size = (n * SECTOR for at in (454, 470) for n in struct.unpack_from('<II', mbr, at))
    require(0 < boot and 0 < boot_size and boot + boot_size <= root and root_size, code, 'odd partition table')
    squash = read_at(path, root, 96)
    require(len(squash) == 96 and squash[:4] == b'hsqs' and struct.unpack_from('<H', squash, 28)[0] == 4, code, 'no SquashFS 4')
    used = struct.unpack_from('<Q', squash, 40)[0]
    # The overlay starts at the next 64 KiB step, counted from the partition.
    overlay = root + (used + 65535) // 65536 * 65536
    require(96 <= used and overlay < root + root_size, code, 'odd SquashFS size')
    return Layout(boot, boot_size, root, root_size, used, overlay)


def overlay_kind(path, layout):
    block = read_at(path, layout.overlay + 1024, 1024)
    if block[56:58] == b'\x53\xef':
        return 'ext4'
    if block[:4] == b'\x10\x20\xf5\xf2':
        return 'f2fs'
    raise Refused('filesystem_unsupported', 'the overlay is neither ext4 nor F2FS')


def grown_sector0(image, card_size):
    """Sector 0 with partition 2 up to the end of the card and nothing else changed."""
    mbr = bytearray(read_at(image, 0, SECTOR))
    start = struct.unpack_from('<I', mbr, 470)[0]
    struct.pack_into('<I', mbr, 474, card_size // SECTOR - start)
    return bytes(mbr)


# ---- raw copies

def drop_cache(path):
    """Flush, then make the next read come from the device and not from memory."""
    with open(path, 'rb') as stream:
        os.fsync(stream.fileno())
        os.posix_fadvise(stream.fileno(), 0, 0, os.POSIX_FADV_DONTNEED)


def fresh_sha256(path):
    drop_cache(path)
    return file_sha256(path)


def copy_range(source, offset, size, target):
    """Copy a byte range into a new sparse file and return its SHA-256."""
    digest, left = hashlib.sha256(), size
    with open(source, 'rb') as src, open(target, 'xb') as dst:
        os.chmod(target, 0o600)
        src.seek(offset)
        while left:
            data = src.read(min(CHUNK, left))
            require(data, 'internal_error', f'{source} is shorter than expected')
            digest.update(data)
            left -= len(data)
            if data.count(0) == len(data):
                dst.seek(len(data), os.SEEK_CUR)
            else:
                dst.write(data)
        dst.truncate(size)
        dst.flush()
        os.fsync(dst.fileno())
    return digest.hexdigest()


def media_id(stream):
    info = os.fstat(stream.fileno())
    if stat.S_ISBLK(info.st_mode):
        # Linux BLKGETDISKSEQ, _IOR(0x12, 128, __u64). Device paths and
        # major/minor numbers can be reused after a reader is unplugged.
        return info.st_rdev, fcntl.ioctl(stream, 0x80081280, bytes(8))
    return info.st_dev, info.st_ino  # regular scratch files


def write_back(card, offset, chunks, expected=None):
    """Write chunks to the card, flush, and read all of them back from it."""
    digest, size = hashlib.sha256(), 0
    with open(card, 'r+b', buffering=0) as stream:
        if expected is not None:
            require(media_id(stream) == expected, 'internal_error', 'target media changed')
        stream.seek(offset)
        for chunk in chunks:
            digest.update(chunk)
            size += len(chunk)
            view = memoryview(chunk)
            while view:
                view = view[stream.write(view):]
        os.fsync(stream.fileno())
    drop_cache(card)
    found, left = hashlib.sha256(), size
    with open(card, 'rb', buffering=0) as stream:
        if expected is not None:
            require(media_id(stream) == expected, 'internal_error', 'target media changed before read-back')
        stream.seek(offset)
        while left:
            data = stream.read(min(CHUNK, left))
            if not data:
                break
            found.update(data)
            left -= len(data)
    require(found.digest() == digest.digest(), 'write_verify_failed', f'the card reads back differently from byte {offset}')


def file_chunks(path, offset):
    with open(path, 'rb') as stream:
        stream.seek(offset)
        yield stream.read(CHUNK - offset % CHUNK)
        while chunk := stream.read(CHUNK):
            yield chunk


# ---- everything that needs root or a real device

class Host:
    """The operations of a real host. The tests replace this class."""

    def run(self, *argv, code='internal_error'):
        result = subprocess.run([str(a) for a in argv], stdin=subprocess.DEVNULL, capture_output=True, text=True,
                                env={'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'LC_ALL': 'C'})
        require(result.returncode == 0, code, f'{argv[0]} exit {result.returncode}: {result.stdout}{result.stderr}')
        return result.stdout

    def _disk(self, path, code):
        """The kernel names of a whole, unused disk and its partitions."""
        info = os.stat(path)
        require(stat.S_ISBLK(info.st_mode), code, f'{path} is not a block device')
        sysfs = Path(f'/sys/dev/block/{os.major(info.st_rdev)}:{os.minor(info.st_rdev)}').resolve()
        require(not (sysfs / 'partition').exists(), code, f'{path} is a partition, not a card')
        nodes = [sysfs] + [p.parent for p in sysfs.glob('*/partition')]
        numbers = {(n / 'dev').read_text().strip() for n in nodes}
        mounted = {line.split()[2] for line in Path('/proc/self/mountinfo').read_text().splitlines()}
        swaps = Path('/proc/swaps').read_text()
        for node in nodes:
            held = any((node / 'holders').iterdir()) if (node / 'holders').is_dir() else False
            require(not held and f'/dev/{node.name} ' not in swaps, code, f'/dev/{node.name} is in use')
        require(not numbers & mounted, code, f'{path} is mounted; turn automount off')
        return nodes

    def prove_cards(self, source, target):
        require(os.geteuid() == 0, 'internal_error', 'run this as root')
        source_nodes = self._disk(source, 'filesystem_unsupported')
        target_nodes = self._disk(target, 'internal_error')
        require(source_nodes[0] != target_nodes[0], 'internal_error', 'both cards are the same device')
        disk = target_nodes[0]
        require((disk / 'removable').read_text().strip() == '1' or disk.name.startswith('mmcblk'), 'internal_error',
                f'{target} is not a removable card')
        for node in source_nodes:
            self.run('blockdev', '--setro', f'/dev/{node.name}', code='filesystem_unsupported')
            locked = self.run('blockdev', '--getro', f'/dev/{node.name}', code='filesystem_unsupported').strip()
            require(locked == '1', 'filesystem_unsupported', f'/dev/{node.name} is not write-blocked')

    def prove_filesystem(self, kind):
        def known():
            return any(line.split()[-1] == kind for line in Path('/proc/filesystems').read_text().splitlines())
        if not known():
            self.run('modprobe', kind, code='filesystem_unsupported')
        require(known(), 'filesystem_unsupported', f'this kernel cannot mount {kind}')
        tool = {'ext4': 'e2fsck', 'f2fs': 'fsck.f2fs'}[kind]
        require(shutil.which(tool, path='/usr/sbin:/usr/bin:/sbin:/bin'), 'filesystem_unsupported', f'{tool} is not installed')

    def mount(self, kind, source, folder, options, code='internal_error'):
        self.run('mount', '-t', kind, '-o', options, source, folder, code=code)

    def unmount(self, folder):
        self.run('umount', folder)

    def check_source(self, kind, volume):
        """Check without a repair; the journal was replayed by a mount before."""
        if kind == 'ext4':
            self.run('e2fsck', '-f', '-n', volume, code='source_dirty')
        else:
            out = self.run('fsck.f2fs', '-f', '--dry-run', volume, code='source_dirty')
            require('[Fail]' not in out, 'source_dirty', out)

    def attach(self, card, offset, size, read_only=False):
        flags = ['--read-only'] if read_only else []
        return self.run('losetup', '--find', '--show', *flags, '--offset', offset, '--sizelimit', size, card).strip()

    def detach(self, volume):
        self.run('losetup', '--detach', volume)

    def make_ext4(self, volume):
        self.run('mkfs.ext4', '-q', '-F', '-L', 'rootfs_data', '-O', EXT4_FEATURES,
                 '-E', 'lazy_itable_init=0,lazy_journal_init=0', volume)

    def check_ext4(self, volume):
        self.run('e2fsck', '-f', '-n', volume, code='write_verify_failed')

    def mounts_below(self, folder):
        return any(line.split()[4].startswith(f'{folder}/') for line in Path('/proc/self/mountinfo').read_text().splitlines())


def accepted_target(image_hash, host_hash):
    # Both input copies were hashed by trusted(). Caller-supplied hashes
    # alone cannot establish that these builds implement the import holds.
    try:
        release = json.loads(card_data.RELEASE_FILE.read_text())
    except ValueError as error:
        raise Refused('source_release_mismatch', 'invalid release file') from error
    targets = release.get('targets') if isinstance(release, dict) else None
    require(isinstance(targets, list) and all(
        isinstance(item, dict) and isinstance(item.get('imageSha256'), str)
        and isinstance(item.get('hostSha256'), str) and isinstance(item.get('files'), dict)
        for item in targets), 'source_release_mismatch', 'incomplete target release')
    matches = [item for item in targets
               if item['imageSha256'] == image_hash and item['hostSha256'] == host_hash]
    require(len(matches) == 1, 'source_release_mismatch', 'no unique accepted image and host checker pair')
    return matches[0]['files']


def verify_target_guards(image_root, pins):
    tree = Tree(image_root)
    required = {'/usr/libexec/osi-import-state.sh', '/etc/uci-defaults/00_osi_import_check',
                '/etc/uci-defaults/94_osi_identityd_enable',
                '/etc/uci-defaults/95_osi_bootstrap_enable',
                '/etc/uci-defaults/96_osi_server_config',
                '/etc/uci-defaults/99_config_chirpstack_ap',
                '/etc/uci-defaults/99_set_hostname',
                '/etc/uci-defaults/99_set_sx1301_gateway_id',
                '/etc/uci-defaults/99_tailscale_init',
                '/lib/functions/chirpstack-concentratord.sh',
                '/etc/init.d/osi-bootstrap', '/etc/init.d/osi-identityd', '/etc/init.d/osi-edge',
                '/etc/init.d/chirpstack', '/etc/init.d/chirpstack-concentratord', '/usr/bin/osi-edge'}
    # Include the installed variants, including slot-specific forwarders.
    required.update('/etc/init.d/' + name for name in tree.names('/etc/init.d') if name.startswith('chirpstack-'))
    require(set(pins) == required, 'source_release_mismatch', 'incomplete or unexpected target guard list')
    for name in sorted(required):
        path = tree.resolve(name)
        require(path is not None and path.is_file() and file_sha256(path) == pins[name],
                'source_release_mismatch', f'missing or different import guard: {name}')


def check_copy(binary, root, image_root):
    """Run `osi-edge provision check-copy`; pass on its one refusal code.

    The seed and CHECKSUMS.json come from the 1.0 image. osi-edge has both
    hashes built in, so a wrong image refuses.
    """
    result = subprocess.run([binary, 'provision', 'check-copy', str(root)], stdin=subprocess.DEVNULL, capture_output=True,
                            env={'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'OSI_EDGE_DATA_ROOT': str(image_root)})
    if result.returncode == 0 and result.stdout == CHECK_OK:
        return
    line = re.fullmatch(rb'OSI_IMPORT REFUSED ([a-z_]+)\n', result.stdout)
    code = line[1].decode() if line and result.returncode == 1 else ''
    raise Refused(code if code in CHECK_CODES else 'internal_error',
                  f'check-copy on {root}: exit {result.returncode}, {code or "no single known line"}')


# ---- one import

class Import:
    def __init__(self, options, host, report):
        self.options, self.host, self.report = options, host, report
        self.scratch = options.work / 'scratch'
        self.scratch.mkdir(mode=0o700)

    @contextlib.contextmanager
    def mounted(self, kind, source, name, options, code='internal_error'):
        folder = self.scratch / name
        folder.mkdir()
        self.host.mount(kind, source, folder, options, code)
        try:
            yield folder
        finally:
            self.host.unmount(folder)
            folder.rmdir()

    @contextlib.contextmanager
    def overlay_volume(self, layout, card_size, read_only=False):
        volume = self.host.attach(self.options.target, layout.overlay, card_size - layout.overlay, read_only)
        try:
            yield volume
        finally:
            self.host.detach(volume)

    def run(self):
        o = self.options
        self.host.prove_cards(o.source, o.target)
        with open(o.target, 'rb') as target:
            self.target_id = media_id(target)
            self.prepare()

    def prepare(self):
        o = self.options
        check_target(o.target)
        source_layout = read_layout(o.source, 'source_dirty')
        kind = overlay_kind(o.source, source_layout)
        self.host.prove_filesystem(kind)
        binary = self.trusted(o.osi_edge, o.osi_edge_sha256, 'osi-edge')
        image = self.trusted(o.target_image, o.target_image_sha256, 'target.img')
        pins = accepted_target(o.target_image_sha256, o.osi_edge_sha256)
        os.chmod(binary, 0o700)
        layout = read_layout(image, 'internal_error')
        new_rom = self.scratch / 'new-rom.img'
        copy_range(image, layout.root, layout.squash_size, new_rom)

        with self.mounted('squashfs', new_rom, 'new-rom', 'ro') as image_root:
            verify_target_guards(image_root, pins)
            self.capture()

            rom, overlay = self.scratch / 'old-rom.img', self.scratch / 'old-overlay.img'
            copy_range(o.source_image, source_layout.root, source_layout.squash_size, rom)
            copy_range(o.source_image, source_layout.overlay,
                       source_layout.root + source_layout.root_size - source_layout.overlay, overlay)
            # A mount replays the journal. That happens on this scratch copy only.
            with self.mounted(kind, overlay, 'replay', 'rw', 'source_dirty'):
                pass
            self.host.check_source(kind, overlay)
            require(fresh_sha256(o.source_image) == o.source_sha256, 'source_changed', 'source image changed')
            self.mark_import(image, layout)
            stage = self.stage(kind, rom, overlay, image_root)
            check_copy(binary, stage.root, image_root)
            card_size = device_size(o.target)
            self.require_space(stage, layout, image, card_size)
            self.host.prove_cards(o.source, o.target)  # hours can have passed since the first proof
            self.write_card(image, layout, card_size, stage, binary, image_root)
        self.report('The new card was written, checked and made bootable.')

    def trusted(self, path, sha256, name):
        """A private copy of an input whose hash the operator gave."""
        copy = self.scratch / name
        found = copy_range(path, 0, device_size(path), copy)
        require(found == sha256, 'internal_error', f'{path} has the hash {found}')
        return copy

    def capture(self):
        """Image the old card, or prove that it still equals its earlier image."""
        o = self.options
        if o.source_image.exists():
            o.source_sha256 = fresh_sha256(o.source_image)
            require(fresh_sha256(o.source) == o.source_sha256, 'source_changed', 'the old card differs from its image')
        else:
            o.source_sha256 = copy_range(o.source, 0, device_size(o.source), o.source_image)
            require(fresh_sha256(o.source_image) == o.source_sha256, 'source_changed', 'the image differs from the card')
        self.report(f'Source image SHA-256: {o.source_sha256}')

    def mark_import(self, image, layout):
        """Add osi.import=1 to cmdline.txt in the scratch copy of the 1.0 image."""
        boot = self.scratch / 'boot.img'
        copy_range(image, layout.boot, layout.boot_size, boot)
        with self.mounted('vfat', boot, 'boot', 'rw') as folder:
            path = folder / 'cmdline.txt'
            lines = path.read_text('ascii').splitlines()
            require(len(lines) == 1 and lines[0].strip(), 'internal_error', 'cmdline.txt is not one line')
            words = [w for w in lines[0].split() if not w.startswith('osi.import')]
            path.write_text(' '.join(words + ['osi.import=1']) + '\n', 'ascii')
        with self.mounted('vfat', boot, 'boot', 'ro') as folder:
            require((folder / 'cmdline.txt').read_text('ascii').split() == words + ['osi.import=1'],
                    'write_verify_failed', 'import marker did not survive the boot partition read-back')
        write_back(image, layout.boot, file_chunks(boot, 0))

    def stage(self, kind, rom, overlay, image_root):
        with self.mounted('squashfs', rom, 'old-rom', 'ro', 'source_dirty') as lower, \
                self.mounted(kind, overlay, 'old-overlay', 'ro', 'source_dirty') as upper:
            state = upper / '.fs_state'
            require(state.is_symlink() and os.readlink(state) == '2', 'source_dirty', 'the overlay is not READY')
            with self.mounted('overlay', 'overlay', 'old-root', f'ro,lowerdir={upper}/upper:{lower}', 'source_dirty') as root:
                source, old_image, new_image = Tree(root), Tree(lower), Tree(image_root)
                boards = [self.board(tree) for tree in (source, new_image)]
                require(BOARDS.get(boards[0]) == boards[1], 'internal_error', f'image for {boards[1]}, card from {boards[0]}')
                stage = Stage(self.scratch / 'stage', new_image)
                build_stage(source, old_image, new_image, stage, self.scratch, self.options, self.report)
                return stage

    @staticmethod
    def board(tree):
        text = tree.file('/etc/openwrt_release', required=True).read_text()
        found = re.search(r'''^DISTRIB_TARGET=['"]?([^'"\n]+)''', text, re.M)
        return found[1] if found else None

    def require_space(self, stage, layout, image, card_size):
        room = card_size - layout.overlay
        # Inode tables, journal and reserved blocks of an ext4 of this size.
        overhead = room // 12 + 256 * MIB
        data = sum((stage.root / p[1:]).stat().st_size // 4096 * 4096 + 8192 for p in stage.paths)
        require(device_size(image) <= card_size <= 0xffffffff * SECTOR and data + overhead + FREE_SPACE <= room,
                'space_insufficient', f'{data} bytes of data, {room} bytes of room')

    def write_card(self, image, layout, card_size, stage, binary, image_root):
        """Design 4.6. The card has no partition table until the last write."""
        target, sector0 = self.options.target, grown_sector0(image, card_size)
        check_target(target)
        write_back(target, 0, [bytes(SECTOR)], self.target_id)
        write_back(target, SECTOR, file_chunks(image, SECTOR), self.target_id)
        with self.overlay_volume(layout, card_size) as volume:
            with open(target, 'rb') as current:
                require(media_id(current) == self.target_id, 'internal_error', 'target changed before format')
            self.host.make_ext4(volume)
            with self.mounted('ext4', volume, 'card', 'rw') as card:
                self.fill(stage, card)
        drop_cache(target)
        with self.overlay_volume(layout, card_size, read_only=True) as volume:
            self.host.check_ext4(volume)
            with self.mounted('ext4', volume, 'card', 'ro') as card:
                require(os.readlink(card / '.fs_state') == '2' and (card / 'work').is_dir()
                        and (card / 'upper/etc/osi-rootfs-grow.partitioned').is_file(),
                        'write_verify_failed', 'the overlay is not complete')
                check_copy(binary, card / 'upper', image_root)
        require(fresh_sha256(self.options.source) == self.options.source_sha256, 'source_changed',
                'the old card changed during the import')
        require(fresh_sha256(self.options.source_image) == self.options.source_sha256,
                'source_changed', 'retained source image changed')
        require(read_at(target, 0, SECTOR) == bytes(SECTOR), 'internal_error', 'target sector 0 changed')
        try:
            write_back(target, 0, [sector0], self.target_id)
        except BaseException:
            # A damaged sector can still boot. write_back checks the medium before clearing it.
            write_back(target, 0, [bytes(SECTOR)], self.target_id)
            raise

    def fill(self, stage, card):
        upper = card / 'upper'
        upper.mkdir()
        upper.chmod(0o755)
        for path in card_data.HOLDS:
            self.put(stage, upper, path)
        for path in card_data.HOLDS:
            info = (upper / path[1:]).lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_size == 0 and stat.S_IMODE(info.st_mode) == 0o600,
                    'write_verify_failed', 'a hold reads back differently')
        for path in stage.paths:  # the manifest was staged last
            if path not in card_data.HOLDS:
                self.put(stage, upper, path)
        stamp = upper / 'etc/osi-rootfs-grow.partitioned'
        stamp.touch()
        stamp.chmod(0o644)
        sync_path(stamp)
        (card / 'work').mkdir()
        (card / 'work').chmod(0o755)
        os.symlink('2', card / '.fs_state')
        for folder in (stamp.parent, card):
            sync_path(folder)

    @staticmethod
    def put(stage, upper, path):
        parts = path[1:].split('/')
        for depth in range(1, len(parts)):
            folder = upper.joinpath(*parts[:depth])
            if not folder.is_dir():
                folder.mkdir()
                folder.chmod(stat.S_IMODE(stage.root.joinpath(*parts[:depth]).stat().st_mode))
                sync_path(folder.parent)
        source, target = stage.root / path[1:], upper / path[1:]
        shutil.copyfile(source, target)
        info = source.stat()
        os.utime(target, ns=(info.st_atime_ns, info.st_mtime_ns))
        target.chmod(stat.S_IMODE(info.st_mode))
        sync_path(target)
        sync_path(target.parent)


def sync_path(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


# ---- command line

def parse_args(argv):
    def matching(pattern):
        def convert(text):
            if not re.fullmatch(pattern, text):
                raise argparse.ArgumentTypeError('wrong form')
            return text
        return convert

    def absolute(text):
        if not re.fullmatch(r'/[\w./+-]+', text):  # also safe inside a mount option
            raise argparse.ArgumentTypeError('give an absolute path without spaces, commas or colons')
        return Path(text)

    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sha256 = matching('[0-9a-f]{64}')
    p.add_argument('--source', type=absolute, required=True, help='old card, a whole block device')
    p.add_argument('--source-image', type=absolute, required=True, help='image of the old card; made if it is not there')
    p.add_argument('--target', type=absolute, required=True, help='new card, a whole block device; it is erased')
    p.add_argument('--target-image', type=absolute, required=True, help='uncompressed 1.0 image for the board')
    p.add_argument('--target-image-sha256', type=sha256, required=True)
    p.add_argument('--osi-edge', type=absolute, required=True, help='osi-edge of the same 1.0 release, built for this host')
    p.add_argument('--osi-edge-sha256', type=sha256, required=True)
    p.add_argument('--work', type=absolute, required=True, help='new private folder for the report and scratch files')
    p.add_argument('--board-mac', type=matching('[0-9A-Fa-f]{6}'), help='last six digits of the old eth0 MAC')
    p.add_argument('--ack-loracloud', type=matching('[0-9a-f-]{36}'), action='append', default=[], metavar='APPLICATION',
                   help='application whose LoraCloud integration may be lost; repeat for each')
    p.add_argument('--valve-exceptions', type=absolute, help='JSON list of approved water_shut exceptions')
    return p.parse_args(argv)


def exception_list(path, report):
    def unique(pairs):
        obj = dict(pairs)
        require(len(obj) == len(pairs), 'internal_error', 'duplicate exception field')
        return obj

    data = path.read_bytes()
    report(f'Valve exception file SHA-256: {hashlib.sha256(data).hexdigest()}')
    entries = json.loads(data.decode('utf-8'), object_pairs_hook=unique)
    require(isinstance(entries, list), 'internal_error', 'expected a list of valve exceptions')
    return entries


def main(argv=None, host=None, out=None):
    out = out or sys.stdout
    options = parse_args(argv)
    os.umask(0o077)
    try:
        options.work.mkdir(mode=0o700)
        log = open(options.work / 'report.txt', 'x', encoding='utf-8')
    except OSError as error:
        print(f'cannot create the work folder: {error}', file=sys.stderr)
        return 2
    host = host or Host()

    def report(text):
        print(text, file=log, flush=True)

    code = None
    with log:
        try:
            path = options.valve_exceptions
            options.valve_exceptions = exception_list(path, report) if path else []
            Import(options, host, report).run()
        except Refused as refusal:
            if refusal.detail == OSI_TARGET:
                print(OSI_TARGET, file=sys.stderr)
            known = refusal.code in card_data.HOST_CODES | CHECK_CODES
            code = refusal.code if known else 'internal_error'
            report(f'{refusal.code}: {refusal.detail}')
        except BaseException as error:  # also a stop signal: the run must end with its one line
            code = 'space_insufficient' if isinstance(error, OSError) and error.errno == errno.ENOSPC else 'internal_error'
            report(traceback.format_exc())
        # The scratch files hold passwords and device keys. Never delete through a mount.
        if host.mounts_below(options.work):
            report('A mount is left over: unmount it by hand, then delete the scratch folder.')
        else:
            shutil.rmtree(options.work / 'scratch', ignore_errors=True)
    if code:
        print(f'OSI_IMPORT REFUSED {code}', file=out, flush=True)
    print(f"{'Do not use the new card. ' if code else 'Host checks passed. The card still needs a boot test. '}Private report: {options.work}/report.txt",
          file=sys.stderr)
    return 1 if code else 0


if __name__ == '__main__':
    def stopped(number, _frame):
        raise SystemExit(f'stopped by signal {number}')

    for stop in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(stop, stopped)
    sys.exit(main())
