#!/usr/bin/env python3
"""The host tool of the import (scripts/card-import) on cards that are files, without root and without a device.

The tool runs unchanged but for its class Host, which it means to be replaced. FileHost below does the same steps with
fuse2fs, an overlay mount in a user namespace and mtools. What stays unproven here is what Host itself does: proving
that a device is a whole unused card, write-protecting it, loop devices, the kernel's own ext4 and F2FS.

  import_host.py TOOL-FOLDER OLD-ROOTFS NEW-ROOTFS STEP ARGUMENTS-OF-THE-TOOL...

STEP is a step of the tool and what happens there, such as `check_ext4:die`; `blind:CODE` for a tool that does not
notice what CODE stands for (a control); or `-`. The class Tool is for the gate and starts this program in a namespace.
"""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
GIB = 1 << 30
IN_NAMESPACE = ('unshare', '--map-root-user', '--map-auto', '--mount', '--fork', '--kill-child')


def file_host(card_import, roots, step):
    """An object with the interface of card_import.Host for cards that are files."""
    where, _, event = step.partition(':')

    class FileHost(card_import.Host):
        def __init__(self):
            self.kinds, self.cards = {}, ()

        def at(self, name):
            """The event of this run, when the tool reaches the step `name`."""
            if name != where:
                return
            source, target = self.cards
            if event in ('die', 'die-bootable'):        # a power cut: nothing after this instruction happens
                if event == 'die-bootable':             # a control: a tool that writes sector 0 too early
                    with open(self.image, 'rb') as image, open(target, 'r+b') as card:
                        card.write(image.read(512))
                os._exit(137)
            elif event == 'change-source':
                with open(source, 'r+b') as f:
                    f.seek(-1, os.SEEK_END)
                    f.write(b'\x01')
            elif event == 'damage-card':                # a card that lost one file after it was written
                subprocess.run(['debugfs', '-w', '-R', 'rm /upper/srv/node-red/flows.json', self.volume],
                               check=True, capture_output=True)
            else:
                raise RuntimeError(f'no event {event}')

        def prove_cards(self, source, target):
            card_import.require(source != target and all(p.is_file() for p in (source, target)), 'internal_error',
                                'this host takes two files')
            self.cards = source, target
            self.image = Path(sys.argv[sys.argv.index('--target-image') + 1])

        def prove_filesystem(self, kind):
            card_import.require(kind == 'ext4', 'filesystem_unsupported', f'this host cannot mount {kind}')

        def mount(self, kind, source, folder, options, code='internal_error'):
            self.kinds[folder] = kind, source, options
            if kind == 'vfat':
                self.run('mcopy', '-i', source, '::cmdline.txt', folder/'cmdline.txt', code=code)
            elif kind == 'squashfs':
                self.run('mount', '--bind', roots[folder.name], folder, code=code)
            elif kind == 'overlay':
                self.run('mount', '-t', 'overlay', '-o', options, 'overlay', folder, code=code)
            else:
                if folder.name == 'replay':
                    self.run('e2fsck', '-y', '-E', 'journal_only', source, code=code)
                path, _, offset = str(source).partition('?')
                self.run('fuse2fs', '-o', ','.join(filter(None, (options, 'fakeroot', offset))), path, folder, code=code)

        def unmount(self, folder):
            kind, source, options = self.kinds.pop(folder)
            if kind == 'vfat' and options == 'ro':
                (folder/'cmdline.txt').unlink()
            elif kind == 'vfat':
                self.run('mcopy', '-o', '-i', source, folder/'cmdline.txt', '::cmdline.txt')
                (folder/'cmdline.txt').unlink()
            else:
                self.run('umount', folder)
                if kind in ('ext4', 'f2fs'):            # the server writes back after the mount is gone
                    card_import.drop_cache(str(source).partition('?')[0])

        def attach(self, card, offset, size, read_only=False):
            self.size, self.volume = size, f'{card}?offset={offset}'
            self.at('attach_ro' if read_only else 'attach')
            return self.volume

        def detach(self, volume):
            pass

        def make_ext4(self, volume):
            card, offset = volume.split('?')
            self.run('mkfs.ext4', '-q', '-F', '-L', 'rootfs_data', '-O', card_import.EXT4_FEATURES, '-b', 4096, '-E',
                     f'lazy_itable_init=0,lazy_journal_init=0,{offset}', card, self.size // 4096)
            self.at('make_ext4')

        def check_ext4(self, volume):
            self.at('check_ext4')
            super().check_ext4(volume)
    return FileHost()


# ---------------------------------------------------------------- the old card

NETWORK = """config interface 'loopback'
	option device 'lo'
	option proto 'static'
	option ipaddr '127.0.0.1'
	option netmask '255.0.0.0'

config globals 'globals'
	option ula_prefix 'fd00:1::/48'

config device
	option name 'br-lan'
	option type 'bridge'
	list ports 'eth0'

config interface 'lan'
	option device 'br-lan'
	option proto 'static'
	option ipaddr '192.0.2.15'
	option netmask '255.255.255.0'

"""
SYSTEM = """config system
	option hostname 'chirpstack-{mac}'
	option timezone 'CET-1CEST,M3.5.0,M10.5.0/3'
	option zonename 'Europe/Zurich'

config timeserver 'ntp'
""" + ''.join(f"\tlist server '{n}.openwrt.pool.ntp.org'\n" for n in range(4))
ROOT_LINE = 'root:$1$gate4$invalidinvalidinvalid0:20000:0:99999:7:::'


def old_card(root, rootfs, farm, mac):
    """Make the invented farm in `root` the overlay of a running 0.9 gateway: nothing of the import, but the files of
    the first boot of 0.9 that the host tool reads."""
    eui = next(o['device_eui'] for _, name, o in farm.read_uci(root/'etc/config/osi-server') if name == 'cloud')
    for path in farm.OWN | {farm.OLD_CHIRPSTACK, farm.SETTINGS}:
        (root/path).unlink(missing_ok=True)
    (root/'data/osi-import').rmdir()
    # As node-red.init leaves the shipped flows: with the client ID of this gateway.
    flows = json.loads((rootfs/'usr/share/flows.json').read_text())
    for node in flows:
        if node.get('clientid') == 'device_${DEVICE_EUI}':
            node['clientid'] = f'device_{eui}'
    farm.write(root/'srv/node-red/flows.json', json.dumps(flows, ensure_ascii=False, indent=2) + '\n')
    farm.write(root/'etc/config/network', NETWORK)
    farm.write(root/'etc/config/system', SYSTEM.format(mac=mac))
    shadow = (rootfs/'etc/shadow').read_text().splitlines()
    farm.write(root/'etc/shadow', '\n'.join(ROOT_LINE if line.startswith('root:') else line for line in shadow) + '\n')
    farm.write(root/'etc/dropbear/authorized_keys', 'ssh-ed25519 AAAAsynthetic gate4\n')
    farm.write(root/'etc/dropbear/dropbear_ed25519_host_key', b'synthetic host key')
    farm.write(root/'etc/osi-bootstrap.done', b'')
    return root


# ---------------------------------------------------------------- calls for the gate

class Tool:
    """The host tool of one folder with one pair of images."""

    def __init__(self, folder, old_rootfs, new_rootfs, edge):
        self.shipped = self.folder = Path(folder)
        self.roots, self.edge = (Path(old_rootfs), Path(new_rootfs)), Path(edge)

    def approve(self, image, folder):
        """Approve this image and this osi-edge in a private copy of the tool, never in the tree. True when the tool asks
        for an approval at all."""
        release = json.loads((self.shipped/'accepted-release.json').read_text())
        if 'targets' not in release:
            return False
        source = (self.shipped/'card_import.py').read_text().partition('def verify_target_guards')[2].partition('\ndef ')[0]
        names = set(re.findall(r"'(/[a-z][^' ]*[^/' ])'", source)) - {'/etc/init.d'}
        root = self.roots[1]
        names |= {f'/etc/init.d/{p.name}' for p in (root/'etc/init.d').iterdir() if p.name.startswith('chirpstack-')}
        release['targets'] = [{'imageSha256': sha256(image), 'hostSha256': sha256(self.edge),
                               'files': {name: sha256(root/name[1:]) for name in sorted(names)}}]
        shutil.copytree(self.shipped, folder)
        (folder/'accepted-release.json').write_text(json.dumps(release, indent=1))
        self.folder = folder
        return True

    def as_shipped(self):
        return Tool(self.shipped, *self.roots, self.edge)

    def write(self, source, image, target, work, *arguments, step='-', size=4*GIB):
        """(exit status, standard output, private report) of one whole run onto a new file `target`."""
        if not target.exists():
            with target.open('wb') as f:
                f.write(b'previous content' * 256)
                f.truncate(size)
        done = subprocess.run(
            [*IN_NAMESPACE, sys.executable, '-B', __file__, self.folder, *self.roots, step, '--source', source,
             '--source-image', work.with_name(work.name + '-old.img'), '--target', target, '--target-image', image,
             '--target-image-sha256', sha256(image), '--osi-edge', self.edge, '--osi-edge-sha256', sha256(self.edge),
             '--work', work, *arguments], capture_output=True, text=True, timeout=1200)
        report = work/'report.txt'
        return done.returncode, done.stdout, (report.read_text() if report.exists() else '') + done.stderr

    def stage(self, root, folder, acknowledged=(), blind=''):
        """(status, output, report) of the checks and copies up to the finished stage, on a 0.9 root as a folder."""
        done = subprocess.run([*IN_NAMESPACE, sys.executable, '-B', __file__, self.folder, *self.roots, f'stage blind:{blind}', root, folder,
                               *acknowledged], capture_output=True, text=True, timeout=600)
        return done.returncode, done.stdout, done.stderr


def sha256(path):
    with open(path, 'rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def stage(card_import, card_data, roots, root, folder, acknowledged):
    """build_stage() of the tool alone. It has no command of its own, so this calls it as Import.stage() does."""
    import argparse
    folder = Path(folder)
    folder.mkdir(mode=0o700)
    merged = folder/'merged'
    merged.mkdir()
    subprocess.run(['mount', '-t', 'overlay', '-o', f'ro,lowerdir={root}:{roots["old-rom"]}', 'overlay', merged], check=True)
    options = argparse.Namespace(board_mac=None, ack_loracloud=list(acknowledged), valve_exceptions=[], source_sha256='5a'*32)
    trees = [card_data.Tree(p) for p in (merged, roots['old-rom'], roots['new-rom'])]
    try:
        card_data.build_stage(*trees, card_data.Stage(folder/'stage', trees[2]), folder, options,
                              lambda text: print(text, file=sys.stderr))
    except card_import.Refused as refusal:
        print(f'{refusal.code}: {refusal.detail}', file=sys.stderr)
        print(f'OSI_IMPORT REFUSED {refusal.code}')
        return 1
    finally:
        subprocess.run(['umount', merged], check=True)
    print('OSI_IMPORT CHECK_COPY OK')           # the word import_contract reads for "nothing to refuse"
    return 0


def make_blind(modules, code):
    """Take every check for one code out of the tool."""
    kept = modules[0].require

    def require(condition, wanted, detail):
        if wanted != code:
            kept(condition, wanted, detail)
    for module in modules:
        module.require = require


def main(argv):
    tool, old, new, step, *rest = argv
    sys.path.insert(0, tool)
    import card_data
    import card_import
    roots = {'old-rom': old, 'new-rom': new}
    step, _, blind = step.partition('blind:')
    if blind:
        make_blind((card_data, card_import), blind)
    if step == 'stage ':
        return stage(card_import, card_data, roots, *rest[:2], rest[2:])
    return card_import.main(rest, file_host(card_import, roots, step))


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
