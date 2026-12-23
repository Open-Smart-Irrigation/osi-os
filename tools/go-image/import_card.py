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


def write_card(image, root, card, *, size=4*GIB, stop=None, word=True, overlay=True):
    """Write a card. stop names the point of POINTS before which the writing ends, as a power cut would."""
    image, root, card = Path(image), Path(root), Path(card)
    expand_image(image, card)
    with card.open('r+b') as f:
        sector0 = bytearray(f.read(SECTOR))
        (boot_start, _), (start, _) = partitions(sector0)
        f.seek(0)
        f.write(bytes(SECTOR))                                      # step 2: unbootable from here on
        f.truncate(size)
        os.fsync(f.fileno())
    struct.pack_into('<I', sector0, 474, size // SECTOR - start)    # partition 2 ends with the card
    if word:
        mark(card, boot_start)
    if stop == 'overlay':
        return card
    if overlay:
        write_overlay(root, card, overlay_offset(card, sector0), size)
    if stop == 'sector 0':
        return card
    with card.open('r+b') as f:
        f.write(sector0)
        os.fsync(f.fileno())
    return card


def write_overlay(root, card, offset, size):
    """Steps 4 to 8 at once: a finished ext4 file system with the holds, the data and the READY mark."""
    with tempfile.TemporaryDirectory(dir=card.parent) as stage:
        stage = Path(stage)
        run('cp', '-al', root, stage/'upper')
        for name in ('work', 'upper/etc'):
            (stage/name).mkdir(exist_ok=True)
        stage.chmod(0o755)
        (stage/'work').chmod(0o755)
        (stage/'upper/etc/osi-rootfs-grow.partitioned').write_bytes(b'')
        (stage/'.fs_state').symlink_to('2')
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
