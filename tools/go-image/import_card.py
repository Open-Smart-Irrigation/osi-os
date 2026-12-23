"""Cards for the import gate: a 1.0 image and a finished copy become a card, in the order of section 4.6 of the
import design. STAND-IN for the writing half of scripts/card-import until that exists; it writes to files only.

Also the tools to look at a card without booting it.
"""
import os
from pathlib import Path
import re
import shutil
import stat
import struct
import subprocess
import sys
import tempfile

import import_cases
from gatelib import NotJudged, RASPI5

sys.path.insert(0, str(RASPI5))
from run import expand_image  # noqa: E402

SECTOR = 512
WORD = 'osi.import=1'
GIB = 1 << 30
POINTS = ('image', 'overlay', 'sector 0')      # what is on the card when `stop` ends the writing


def partitions(sector0):
    """((start, sectors) of the boot partition, the same of the root partition)."""
    if sector0[510:] != b'\x55\xaa':
        raise NotJudged('no MBR partition table')
    return struct.unpack_from('<II', sector0, 454), struct.unpack_from('<II', sector0, 470)


def overlay_offset(card, sector0):
    """4.6 step 4: the SquashFS length rounded up to 64 KiB, counted from the start of the partition."""
    start = partitions(sector0)[1][0] * SECTOR
    with Path(card).open('rb') as f:
        f.seek(start)
        head = f.read(96)
    if head[:4] != b'hsqs':
        raise NotJudged('the root partition is not a SquashFS')
    used, = struct.unpack_from('<Q', head, 40)
    return start + (used + 65535) // 65536 * 65536


def run(*argv, **options):
    done = subprocess.run([str(a) for a in argv], capture_output=True, **options)
    if done.returncode:
        raise NotJudged(f'{argv[0]} returned {done.returncode}: {done.stderr.decode(errors="replace")[-300:]}')
    return done.stdout


def mark(card, boot_start):
    """Add osi.import=1 to cmdline.txt on the boot partition."""
    volume = f'{card}@@{boot_start * SECTOR}'
    line = run('mtype', '-i', volume, '::cmdline.txt').decode().strip()
    if WORD not in line.split():
        run('mcopy', '-o', '-i', volume, '-', '::cmdline.txt', input=f'{line} {WORD}\n'.encode())


def write_card(image, root, card, *, size=4*GIB, stop=None, word=True, overlay=True, ready='2', blind=False):
    """Write a card. stop names the point of POINTS before which the writing ends, as a power cut would.
    blind: a control, a writer that makes the card bootable first."""
    image, root, card = Path(image), Path(root), Path(card)
    expand_image(image, card)
    with card.open('r+b') as f:
        sector0 = bytearray(f.read(SECTOR))
        (boot_start, _), (start, _) = partitions(sector0)
        f.seek(0)
        f.write(sector0 if blind else bytes(SECTOR))                # step 2: unbootable from here on
        f.truncate(size)
        os.fsync(f.fileno())
    struct.pack_into('<I', sector0, 474, size // SECTOR - start)    # partition 2 ends with the card
    if word:
        mark(card, boot_start)
    if stop == 'overlay':
        return card
    if overlay:
        write_overlay(root, card, overlay_offset(card, sector0), size, ready)
    if stop == 'sector 0':
        return card
    with card.open('r+b') as f:
        f.write(sector0)
        os.fsync(f.fileno())
    return card


def write_overlay(root, card, offset, size, ready='2'):
    """Steps 4 to 8 at once: a finished ext4 file system with the holds, the data and the READY mark."""
    with tempfile.TemporaryDirectory(dir=card.parent) as stage:
        stage = Path(stage)
        run('cp', '-al', root, stage/'upper')
        for name in ('work', 'upper/etc'):
            (stage/name).mkdir(exist_ok=True)
        stage.chmod(0o755)
        (stage/'work').chmod(0o755)
        (stage/'upper/etc/osi-rootfs-grow.partitioned').write_bytes(b'')
        (stage/'.fs_state').symlink_to(ready)
        blocks = (size - offset) // 4096
        run(*import_cases.AS_ROOT, 'mke2fs', '-q', '-F', '-t', 'ext4', '-b', 4096, '-L', 'rootfs_data',
            '-E', f'offset={offset},lazy_itable_init=0,lazy_journal_init=0,root_owner=0:0', '-d', stage, card, blocks)
    run('e2fsck', '-fn', f'{card}?offset={offset}')
    with card.open('rb') as f:
        os.fsync(f.fileno())


# ---------------------------------------------------------------- looking at a card

def sector0(card):
    with Path(card).open('rb') as f:
        return f.read(SECTOR)


def bootable(card):
    return sector0(card) != bytes(SECTOR)


def starts(card):
    """A card with a partition table; a new card may hold anything else before."""
    return sector0(card)[510:] == b'\x55\xaa'


def debugfs(volume, command):
    return run('debugfs', '-R', command, volume).decode(errors='replace')


def read_file(volume, path):
    """The bytes of a file in the overlay, None when it does not exist."""
    with tempfile.TemporaryDirectory() as folder:
        out = Path(folder)/'out'
        subprocess.run(['debugfs', '-R', f'dump {path} {out}', volume], capture_output=True)
        return out.read_bytes() if out.exists() else None


INODE = re.compile(r'Type: (?P<type>[\w ]+?)\s+Mode:\s+(?P<mode>0\d+).*?User:\s+(?P<uid>\d+)\s+Group:\s+(?P<gid>\d+)', re.S)


def inode(volume, path):
    """(type, mode, uid, gid) of an entry in the overlay, None when it does not exist."""
    match = INODE.search(debugfs(volume, f'stat {path}'))
    return (match['type'], int(match['mode'], 8), int(match['uid']), int(match['gid'])) if match else None


def features(volume):
    out = debugfs(volume, 'stats -h')
    return set(re.search(r'^Filesystem features:\s+(.*)$', out, re.M)[1].split())


def volume(card, sector=None):
    return f'{card}?offset={overlay_offset(card, sector or sector0(card))}'


def replay(card, clone):
    """A copy of a card with its journal replayed; a power cut leaves the original as it was."""
    run('cp', '--sparse=always', card, clone)
    done = subprocess.run(['e2fsck', '-fy', volume(clone)], capture_output=True)
    if done.returncode not in (0, 1):
        raise NotJudged(f'the overlay cannot be repaired: e2fsck returned {done.returncode}')
    return clone


def copy_out(card, folder):
    """The copied farm on a card as a folder for check-copy: content and modes, owners as this user.

    debugfs rdump keeps no owners for a user who is not root, so foreign owners are named separately.
    """
    folder.mkdir()
    run('debugfs', '-R', f'rdump /upper {folder}', volume(card))
    names = [str(p.relative_to(folder/'upper')) for p in (folder/'upper').rglob('*')]
    foreign = [n for n in names if (entry := inode(volume(card), f'/upper/{n}')) and entry[2:] != (0, 0)]
    return folder/'upper', foreign


def same_content(a, b):
    """Names, bytes and modes of two folders; the differences."""
    def listing(root):
        out = {}
        for path in root.rglob('*'):
            info = path.lstat()
            kind = stat.S_IFMT(info.st_mode)
            out[str(path.relative_to(root))] = (info.st_mode, path.read_bytes() if kind == stat.S_IFREG else None)
        return out
    left, right = listing(a), listing(b)
    return sorted(name for name in left.keys() | right.keys() if left.get(name) != right.get(name))


def remove(path):
    if Path(path).is_dir():
        shutil.rmtree(path)
    else:
        Path(path).unlink(missing_ok=True)


def wrong_on_card(card, root):
    """What differs between the copy that was to be written and what the card holds."""
    with tempfile.TemporaryDirectory(dir=Path(card).parent) as folder:
        upper, foreign = copy_out(card, Path(folder)/'out')
        return [n for n in same_content(root, upper) if n != 'etc/osi-rootfs-grow.partitioned'] + foreign


LAYOUT = ('Filesystem volume name', 'Filesystem features', 'Block size', 'Inode size', 'Filesystem OS type')


def overlay_facts(card):
    """What fstools and overlayfs look at: the file system's kind, the READY mark and the two folders."""
    where = volume(card)
    values = dict(line.split(':', 1) for line in debugfs(where, 'stats -h').splitlines() if ':' in line)
    facts = {name: ' '.join(sorted(values.get(name, '').split())) for name in LAYOUT}
    for path in ('/', '/upper', '/work', '/upper/etc', '/upper/etc/config'):
        facts[path] = inode(where, path)
    mark = re.search(r'Fast link dest: "([^"]*)"', debugfs(where, 'stat /.fs_state'))
    facts['.fs_state'] = mark[1] if mark else None
    return facts


def compare_overlays(written, booted):
    a, b = overlay_facts(written), overlay_facts(booted)
    return [f'{name}: {a[name]} instead of {b[name]}' for name in a if a[name] != b[name]]


# ---------------------------------------------------------------- STAND-IN for two refusals of the host tool

class Refused(Exception):
    """A refusal of the host tool; the text is its code."""


def check_space(root, room):
    """4.6: the data has to fit the overlay, with 5 % for the file system."""
    if sum(p.lstat().st_size for p in Path(root).rglob('*')) > room * 0.95:
        raise Refused('space_insufficient')


def check_ready(card):
    """4.4: the overlay of the old card is there and marked READY."""
    with Path(card).open('rb') as f:
        f.seek(overlay_offset(card, sector0(card)) + 1024 + 56)
        ext4 = f.read(2) == b'\x53\xef'
    if not ext4 or overlay_facts(card)['.fs_state'] != '2':
        raise Refused('source_dirty')


def host_faults(image, root, scratch, blind=False):
    """(name, code, what the check answers) for the host half of row 8."""
    def answer(check, *arguments):
        try:
            check(*arguments)
        except Refused as error:
            return 'OK' if blind else str(error)
        return 'OK'
    yield 'control: the farm itself', 'OK', answer(check_space, root, 2*GIB)
    with (root/'data/large').open('wb') as f:
        f.truncate(3*GIB)
    yield 'data too large for the card', 'space_insufficient', answer(check_space, root, 2*GIB)
    (root/'data/large').unlink()
    card = write_card(image, root, Path(scratch)/'host-faults.img', word=False)
    yield 'control: a READY overlay', 'OK', answer(check_ready, card)
    card.unlink()
    write_card(image, root, card, word=False, ready='1')
    yield 'an overlay that is not READY', 'source_dirty', answer(check_ready, card)
    card.unlink()
    write_card(image, root, card, word=False, overlay=False)
    yield 'a card without an overlay', 'source_dirty', answer(check_ready, card)
    card.unlink()


def unpack_root(image, folder):
    """The root file system of an image as a folder."""
    raw, squash = folder.with_suffix('.img'), folder.with_suffix('.squashfs')
    expand_image(image, raw)
    start, sectors = partitions(sector0(raw))[1]
    run('dd', f'if={raw}', f'of={squash}', 'bs=1M', 'iflag=skip_bytes,count_bytes', f'skip={start*SECTOR}',
        f'count={sectors*SECTOR}')
    raw.unlink()
    # Device nodes need a real root; everything the gate reads is a file. unsquashfs then returns 2.
    done = subprocess.run(['unsquashfs', '-no-progress', '-no-xattrs', '-d', folder, squash], capture_output=True)
    squash.unlink()
    if done.returncode not in (0, 2) or not (folder/'usr/bin').is_dir():
        raise NotJudged(f'the image cannot be unpacked: {done.stderr[-200:]!r}')
    return folder
