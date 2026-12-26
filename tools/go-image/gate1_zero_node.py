#!/usr/bin/env python3
"""Gate 1: the finished image holds no Node.js, npm, Node-RED or JavaScript sqlite3.

Offline. The root filesystem is unpacked from the image itself, so the check
covers what is shipped and not what the build left in its staging directory.
scripts/verify-go-image.sh judges what it covers; this adds a walk over the
whole tree and over every package name, digits included. It also reads the boot
partition, because the other gates start the kernel without the board's firmware
and with a device tree the emulator has changed.
"""
import os
from pathlib import Path
import re
import shutil
import struct
import subprocess
import sys

import boot_partition
import firewall_rules
from gatelib import BOARDS, Gate, NotJudged, REPO, arguments, check_target

sys.path.insert(0, str(REPO/'tools/raspi5'))
from run import expand_image  # noqa: E402

BANNED_PACKAGE = re.compile(r'^(lib)?node(js)?([-_.0-9].*)?$|^(npm|npx|corepack|yarn)$|^node-?red|(^|-)sqlite3?-(node|js)$')
BANNED_NAME = {'node', 'nodejs', 'npm', 'npx', 'corepack', 'yarn'}
# 1.0 keeps these directory names; the one thing allowed in each. The gateway
# itself writes the ChirpStack ids to srv/node-red, so the image has it empty.
# verify-go-image.sh compares the GUI and the codecs with their source.
KEPT_NODE_RED = {'usr/lib/node-red': 'gui', 'usr/share/node-red': 'codecs', 'srv/node-red': None}
RUNTIME_MARKS = (b'NODE_OPTIONS', b'NODE_MODULE_VERSION')
ADDON_MARKS = (b'napi_register_module_v1', b'node_module_register', b'napi_module_register')

APK_LIST, OPKG_LIST = 'lib/apk/db/installed', 'usr/lib/opkg/status'
# opkg's own places. The image installs with apk; a second list of packages
# beside apk's would leave open which one is right.
OPKG_PLACES = ('bin/opkg', 'usr/bin/opkg', 'etc/opkg.conf', 'etc/opkg', 'usr/lib/opkg')

VERIFIER_SECONDS = 60


def root_partition(image):
    """(byte offset, bytes) of the SquashFS root, the second MBR partition."""
    with image.open('rb') as f:
        mbr = f.read(512)
        if len(mbr) < 512 or mbr[510:] != b'\x55\xaa':
            raise NotJudged('the image has no MBR partition table')
        start, count = struct.unpack_from('<II', mbr, 454 + 16)
        f.seek(start * 512)
        magic = f.read(4)
    if not start or not count or magic != b'hsqs':
        raise NotJudged('the second partition is not a SquashFS')
    return start * 512


def boot_offset(image):
    """Byte offset of the first MBR partition, which the board's firmware reads."""
    with image.open('rb') as f:
        return struct.unpack_from('<I', f.read(512), 454)[0] * 512


def unpack(image, offset, rootfs, log):
    """Unpack without root; device nodes are the only entries allowed to be missing."""
    listing = subprocess.run(['unsquashfs', '-lls', '-o', str(offset), image], check=True,
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout.decode(errors='replace')
    (log/'rootfs-listing.txt').write_text(listing)
    done = subprocess.run(['unsquashfs', '-no-progress', '-no-xattrs', '-ignore-errors', '-processors', '2',
                           '-o', str(offset), '-d', rootfs, image],
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    (log/'unsquashfs.log').write_bytes(done.stdout)
    expected = set()
    for line in listing.splitlines():
        if line[:1] in 'd-l' and ' squashfs-root' in line:
            path = line.split(' squashfs-root', 1)[1].lstrip('/')
            expected.add(path.split(' -> ', 1)[0] if line[0] == 'l' else path)
    missing = [p for p in sorted(expected) if p and not os.path.lexists(rootfs/p)]
    if len(expected) < 2 or missing:
        raise NotJudged(f'unpacking is incomplete: {len(missing)} of {len(expected)} paths missing, {missing[:3]}')
    return len(expected)


def packages(rootfs):
    names = {}
    for database, prefix in ((OPKG_LIST, 'Package: '), (APK_LIST, 'P:')):
        path = rootfs/database
        if path.is_file():
            names[database] = [line[len(prefix):].strip() for line in path.read_text(errors='replace').splitlines()
                               if line.startswith(prefix)]
    return names


def manifest_packages(path):
    """OpenWrt's image manifest: 'name - version' or 'name version' per line."""
    return [line.split()[0] for line in path.read_text().splitlines() if line.strip()]


def elf_marks(path):
    data = path.read_bytes()
    if data[:4] != b'\x7fELF':
        return ''
    if all(mark in data for mark in RUNTIME_MARKS):
        return 'a Node.js runtime under another name'
    if any(mark in data for mark in ADDON_MARKS):
        return 'a Node.js native module'
    return ''


def node_paths(rootfs):
    """Every path of the tree that belongs to Node.js, with the reason."""
    found = []
    for top, dirs, files in os.walk(rootfs):
        base = Path(top)
        for name in dirs + files:
            path = base/name
            rel = str(path.relative_to(rootfs))
            link = path.is_symlink()
            directory = path.is_dir() and not link
            low = name.lower()
            reason = ''
            if low == 'node_modules':
                reason = 'a Node.js module folder'
            elif low == 'node-red' and not (rel in KEPT_NODE_RED and directory):
                reason = 'Node-RED outside the kept folders'
            elif (str(base.relative_to(rootfs)) in KEPT_NODE_RED
                  and not (directory and name == KEPT_NODE_RED[str(base.relative_to(rootfs))])):
                reason = 'not part of what 1.0 keeps in this folder'
            elif directory:
                continue
            elif low in BANNED_NAME:
                reason = 'a Node.js command'
            elif link and Path(os.readlink(path)).name.lower() in BANNED_NAME:
                reason = 'a link to a Node.js command'
            elif low.endswith('.node'):
                reason = 'a Node.js native module'
            elif low == 'package.json':
                reason = 'a Node.js package'
            elif not link and path.is_file() and os.access(path, os.R_OK):
                reason = elf_marks(path)
            if reason:
                found.append(f'{rel} ({reason})')
    return sorted(found)


def body(gate, source, go, manifest):
    work = gate.out/'work'
    work.mkdir()
    try:
        disk, rootfs = work/'image.img', work/'rootfs'
        expand_image(gate.image, disk)
        count = unpack(disk, root_partition(disk), rootfs, gate.out)
        odd = boot_partition.problems(disk, boot_offset(disk), gate.board.name)
        disk.unlink()
        gate.keep(gate.out/'rootfs-listing.txt')
        check_target(gate, rootfs)
        gate.check('the boot partition has the settings and the device tree of the board', not odd, '; '.join(odd)[:600])

        names = packages(rootfs)
        if manifest:
            names['manifest'] = manifest_packages(manifest)
        (gate.out/'packages.txt').write_text(''.join(f'{db}\t{n}\n' for db, ns in names.items() for n in ns))
        gate.keep(gate.out/'packages.txt')
        opkg = [place for place in OPKG_PLACES if os.path.lexists(rootfs/place)]
        gate.check('apk is the only package manager', not opkg, ', '.join(opkg))
        if not names.get(APK_LIST):
            gate.cannot_judge('package list', f'{APK_LIST} lists no package')
        else:
            bad = sorted({f'{db}: {n}' for db, ns in names.items() for n in ns if BANNED_PACKAGE.search(n)})
            gate.check('no Node.js package is installed', not bad,
                       ', '.join(bad) or f'{len(set().union(*names.values()))} package names read')
        if manifest and any(k != 'manifest' for k in names):
            installed = set().union(*(set(v) for k, v in names.items() if k != 'manifest'))
            odd = sorted(installed ^ set(names['manifest']))
            gate.check('the manifest lists the installed packages', not odd, ', '.join(odd[:5]))

        found = node_paths(rootfs)
        gate.check('no path of the root filesystem belongs to Node.js', not found,
                   '; '.join(found[:8]) or f'{count} paths read')

        name = 'nft takes the whole firewall of the image'
        try:
            wrong = firewall_rules.problems(rootfs)
            gate.check(name, not wrong, '; '.join(wrong) or 'and refuses it with one bad line')
        except (firewall_rules.NoAnswer, OSError, subprocess.TimeoutExpired) as error:
            gate.cannot_judge(name, str(error))

        verifier = source/'scripts/verify-go-image.sh'
        if not shutil.which(go):
            gate.cannot_judge('verify-go-image.sh', f'needs a Go command to read the osi-edge binary: {go!r} not found')
            return
        log = gate.keep(gate.out/'verify-go-image.log')
        try:
            with log.open('w') as f:
                done = subprocess.run(['sh', verifier, '--source', source, '--rootfs', rootfs, '--goarch',
                                       gate.board.goarch], env={**os.environ, 'GO': go}, stdout=f,
                                      stderr=subprocess.STDOUT, timeout=VERIFIER_SECONDS)
        except subprocess.TimeoutExpired:
            # It takes seconds; a longer run means that its scan of script lines is stuck.
            gate.cannot_judge('verify-go-image.sh', f'not finished after {VERIFIER_SECONDS} s')
            return
        output = log.read_text()
        failed = [line for line in output.splitlines() if line.startswith('FAIL')]
        gate.check('verify-go-image.sh accepts source and root filesystem', done.returncode == 0,
                   '; '.join(failed)[:600] or output.strip().splitlines()[-1])
    finally:
        # Directories without write permission would stop the removal.
        for top, _, _ in os.walk(work):
            os.chmod(top, 0o700)
        shutil.rmtree(work)


def main(argv=None):
    p = arguments(__doc__.splitlines()[0])
    p.add_argument('--source', type=Path, default=REPO, help='the tree the image was built from')
    p.add_argument('--go', default=os.environ.get('GO', 'go'), help='Go command, default $GO or go')
    p.add_argument('--manifest', type=Path, help="the build's .manifest file, compared when given")
    a = p.parse_args(argv)
    gate = Gate('1 zero-Node', BOARDS[a.board], a.image, a.out)
    return gate.run(lambda g: body(g, a.source.resolve(), a.go, a.manifest))


if __name__ == '__main__':
    sys.exit(main())
