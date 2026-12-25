"""Gate 1 and the card sheet check against small images made here.

Each defect starts from an image that passes and must turn the gate red.
"""
import contextlib
import gzip
import io
import json
import os
import re
import shutil
import struct
import subprocess
import tempfile
import tomllib
import unittest
from pathlib import Path
from unittest import mock

import check_card_sheet
import firewall_rules
import gate1_zero_node

HERE = Path(__file__).resolve().parent
FEED = HERE.parent.parent/'feeds/chirpstack-openwrt-feed/chirpstack'


def write(root, name, text='x\n', mode=0o644):
    path = root/name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(text if isinstance(text, bytes) else text.encode())
    path.chmod(mode)


def apk_list(*names):
    return ''.join(f'C:Q1x=\nP:{name}\nV:1.0-r1\nA:aarch64_cortex-a76\n\n' for name in names)


def good_rootfs(root):
    write(root, 'lib/apk/db/installed', apk_list('busybox', 'osi-edge', 'sqlite3-cli'))
    write(root, 'usr/lib/os-release', 'ID="openwrt"\nOPENWRT_BOARD="bcm27xx/bcm2712"\n')
    write(root, 'usr/bin/osi-edge', b'\x7fELF gateway', 0o755)
    write(root, 'usr/bin/sqlite3', b'\x7fELF command line', 0o755)
    write(root, 'usr/lib/node-red/gui/index.html', '<html>')
    write(root, 'usr/share/node-red/codecs/a_decoder.js')
    write(root, 'etc/nginx/conf.d/node-red.locations')
    (root/'srv/node-red').mkdir(parents=True)
    # The settings pages: the real files of this tree, and stand-ins for LuCI's own.
    menu = root/'usr/share/luci/menu.d'
    menu.mkdir(parents=True)
    shutil.copy(FEED/'luci-app-chirpstack/root/usr/share/luci/menu.d/luci-app-chirpstack.json', menu)
    app = FEED/'luci-app-chirpstack-concentratord-target-rpi'
    shutil.copy(app/'root/usr/share/luci/menu.d/luci-app-chirpstack-concentratord.json', menu)
    write(root, 'usr/share/luci/menu.d/luci-base.json', json.dumps({
        'admin/system': {'title': 'System'},
        'admin/system/admin': {'title': 'Administration'},
        'admin/system/admin/password': {'title': 'Router Password',
                                        'action': {'type': 'view', 'path': 'system/password'}}}))
    write(root, 'www/luci-static/resources/view/system/password.js')
    write(root, 'www/luci-static/resources/ui.js', "E('button', {}, [ _('Save & Apply') ])")
    write(root, check_card_sheet.RADIO[1], (app/'htdocs/luci-static/resources/view/chirpstack/concentratord.js').read_text())
    write(root, check_card_sheet.RADIO[0], page())
    theme = FEED.parent/'theme/luci-theme-argon'
    write(root, check_card_sheet.THEME, (theme/'root'/check_card_sheet.THEME).read_text())
    write(root, check_card_sheet.FOOTER, (theme/'luasrc/view/themes/argon/footer.htm').read_text())
    write(root, check_card_sheet.ID_SCRIPT, (FEED/'chirpstack-concentratord/files/gateway-id.sh').read_text())


def page():
    return (FEED/'luci-app-chirpstack-concentratord/htdocs/luci-static/resources/chirpstack-concentratord.js').read_text()


CONFIG = """# a comment, armstub=no.bin
include distroconfig.txt
[all]
dtparam=spi=on
dtparam=i2c1=on
dtparam=i2c_arm=on
dtparam=cooling_fan=okay
"""


def device_tree(nodes):
    """A flattened device tree of {path: {property: text}}, parents before their children."""
    names, body, depth = b'', b'', []

    def name(text):
        nonlocal names
        names += text.encode() + b'\0'
        return len(names) - len(text) - 1

    def padded(data):
        return data.ljust(len(data) + 3 & ~3, b'\0')
    for path, properties in nodes.items():
        parts = [''] + [p for p in path.split('/') if p]
        while depth != parts[:len(depth)] or len(depth) >= len(parts):
            depth.pop()
            body += struct.pack('>I', 2)
        for part in parts[len(depth):]:
            depth.append(part)
            body += struct.pack('>I', 1) + padded(part.encode() + b'\0')
        for key, value in properties.items():
            value = value.encode() + b'\0'
            body += struct.pack('>III', 3, len(value), name(key)) + padded(value)
    body += struct.pack('>I', 2) * len(depth) + struct.pack('>I', 9)
    return struct.pack('>10I', 0xd00dfeed, 40 + len(body) + len(names), 40, 40 + len(body), 40, 17, 16, 0,
                       len(names), len(body)) + body + names


def board_tree():
    """The part of the Pi 5's tree that the gate reads."""
    bus = '/axi/pcie@1000120000/rp1'
    return {'/': {}, '/aliases': {'gpiochip0': f'{bus}/gpio@d0000', 'ethernet0': f'{bus}/ethernet@100000',
                                  'mmc0': '/soc/mmc@fff000', 'spi0': f'{bus}/spi@50000', 'i2c1': f'{bus}/i2c@74000'},
            '/axi': {}, '/axi/pcie@1000120000': {'status': 'okay'}, bus: {},
            f'{bus}/gpio@d0000': {'compatible': 'raspberrypi,rp1-gpio', 'status': 'okay'},
            f'{bus}/ethernet@100000': {'compatible': 'raspberrypi,rp1-gem', 'status': 'okay'},
            f'{bus}/spi@50000': {'compatible': 'snps,dw-apb-ssi', 'status': 'disabled'},
            f'{bus}/spi@50000/spidev@0': {'compatible': 'spidev'},
            f'{bus}/i2c@74000': {'compatible': 'snps,designware-i2c', 'status': 'disabled'},
            '/soc': {}, '/soc/mmc@fff000': {'compatible': 'brcm,bcm2712-sdhci'},
            '/cooling_fan': {'compatible': 'pwm-fan', 'status': 'disabled'},
            '/__overrides__': dict.fromkeys(('spi', 'i2c_arm', 'cooling_fan'), 'x')}


def boot_files(board='pi5'):
    if board == 'pi4':
        tree = device_tree({
            '/': {}, '/aliases': {'gpio': '/soc/gpio', 'ethernet0': '/ethernet', 'mmc0': '/mmc', 'spi0': '/soc/spi', 'i2c1': '/soc/i2c'},
            '/soc': {}, '/soc/gpio': {'compatible': 'brcm,bcm2711-gpio'}, '/soc/spi': {'compatible': 'brcm,bcm2835-spi'},
            '/soc/spi/spidev@0': {'compatible': 'spidev'}, '/soc/i2c': {'compatible': 'brcm,bcm2711-i2c'},
            '/ethernet': {'compatible': 'brcm,bcm2711-genet-v5'}, '/mmc': {'compatible': 'brcm,bcm2711-emmc2'},
            '/__overrides__': {'spi': 'x', 'i2c_arm': 'x'}})
        return {'config.txt': CONFIG, 'distroconfig.txt': '[pi4]\ndtoverlay=disable-bt\n', 'bcm2711-rpi-4-b.dtb': tree,
                'start4.elf': 'x', 'fixup4.dat': 'x'}
    tree = device_tree(board_tree())
    return {'config.txt': CONFIG, 'distroconfig.txt': '[pi4]\ndtoverlay=disable-bt\n',
            'bcm2712-rpi-5-b.dtb': tree, 'bcm2712d0-rpi-5-b.dtb': tree}


def boot_partition(folder, files):
    volume = folder/'boot.fat'
    volume.unlink(missing_ok=True)
    subprocess.run(['mformat', '-C', '-i', volume, '-f', '1440', '::'], check=True)
    for name, content in files.items():
        (folder/'boot.file').write_bytes(content if isinstance(content, bytes) else content.encode())
        subprocess.run(['mcopy', '-i', volume, folder/'boot.file', f'::{name}'], check=True)
    return volume.read_bytes()


def make_image(root, path, compressed=False, boot=None):
    squash = path.with_suffix('.squashfs')
    subprocess.run(['mksquashfs', root, squash, '-all-root', '-noappend', '-no-progress', '-quiet'], check=True,
                   stdout=subprocess.DEVNULL)
    data = squash.read_bytes()
    squash.unlink()
    mbr = bytearray(512)
    fat = boot_partition(path.parent, boot_files() if boot is None else boot)
    start = 8 + len(fat) // 512
    struct.pack_into('<II', mbr, 454, 8, len(fat) // 512)
    struct.pack_into('<II', mbr, 470, start, (len(data) + 511) // 512)
    mbr[510:] = b'\x55\xaa'
    image = bytes(mbr).ljust(8 * 512, b'\0') + fat + data
    path.write_bytes(gzip.compress(image) if compressed else image)


class Forwarder(unittest.TestCase):
    def test_reconnect_interval(self):
        """One second as in 0.9 when nothing is set; a set interval stays."""
        script = (FEED/'chirpstack-mqtt-forwarder/files/chirpstack-mqtt-forwarder.sh').read_text()
        with tempfile.TemporaryDirectory(prefix='forwarder-') as folder:
            script = script.replace('. /lib/functions.sh', '').replace('/var/etc/', f'{folder}/')
            for interval, expected in (('', '1s'), ('5s', '5s')):
                shell = script + f"""
                    config_load() {{ :; }}; config_foreach() {{ "$1" cfg "$3"; }}; config_list_foreach() {{ :; }}
                    config_get() {{ eval "$1="; case "$3" in reconnect_interval) reconnect_interval='{interval}' ;; qos) qos=0 ;; esac; }}
                    config_get_bool() {{ eval "$1=0"; }}
                    configure forwarder"""
                subprocess.run(['sh', '-ec', shell], check=True, capture_output=True)
                written = tomllib.loads(Path(folder, 'forwarder/chirpstack-mqtt-forwarder.toml').read_text())
                self.assertEqual(written['mqtt']['reconnect_interval'], expected)


class Firewall(unittest.TestCase):
    """The logic around fw4 and nft, with a program in place of each; gate 1 runs the real ones on every image."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory(dir=Path.cwd())
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name).resolve()
        for name in firewall_rules.OURS:
            write(self.root, f'{firewall_rules.FOLDER}/{name}', 'accept\n')
        self.jump, self.hears, self.start = ' iifname "eth0" jump input_lan\n', True, ''

    def run_tool(self, args, **options):
        done = lambda code, out, err='': subprocess.CompletedProcess(args, code, out, err)
        if args[0] == 'bwrap':
            folder = Path(args[args.index(f'/{firewall_rules.FOLDER}') - 1])
            files = sorted(f.relative_to(folder) for f in folder.rglob('*.nft'))
            os.lseek(options['pass_fds'][0], 0, os.SEEK_SET)
            cable = json.loads(os.read(options['pass_fds'][0], 65536))['networks']
            return done(0, self.start or 'chain input {\n' + (self.jump if cable else '')
                        + ''.join(f'include "/{firewall_rules.FOLDER}/{f}"\n' for f in files))
        for path in re.findall(r'include "(.*)"', options['input']):
            if self.hears and 'no rule' in Path(path).read_text():
                return done(1, '', f'{path}:1:1-4: Error: syntax error')
        return done(0, '')

    def problems(self):
        with mock.patch.object(firewall_rules.subprocess, 'run', self.run_tool), \
                mock.patch.object(firewall_rules.shutil, 'which', return_value='/bin/true'):
            return firewall_rules.problems(self.root)

    def test_good(self):
        self.assertEqual(self.problems(), [])

    def test_a_file_nft_refuses(self):
        write(self.root, f'{firewall_rules.FOLDER}/chain-pre/input/30-new.nft', 'this is no rule\n')
        found = self.problems()
        self.assertEqual(len(found), 2)
        self.assertTrue(all('30-new.nft' in text for text in found), found)

    def test_rules_that_are_not_used(self):
        (self.root/firewall_rules.FOLDER/firewall_rules.OURS[1]).unlink()
        self.assertEqual(len(self.problems()), 2)
        self.setUp()
        self.jump = ''
        self.assertEqual(self.problems(), ['with the cable: nothing leads to the rules of the zone lan'])

    def test_no_answer_is_no_pass(self):
        self.hears = False                          # nft that accepts everything
        self.assertRaisesRegex(firewall_rules.NoAnswer, 'was not refused', self.problems)
        self.hears, self.start = True, 'nothing'    # fw4 that renders nothing
        self.assertRaisesRegex(firewall_rules.NoAnswer, 'did not render', self.problems)
        with mock.patch.object(firewall_rules.shutil, 'which', return_value=None):
            self.assertRaisesRegex(firewall_rules.NoAnswer, 'needs bwrap, unshare, nft', firewall_rules.problems, self.root)


class Offline(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(dir=Path.cwd())
        self.addCleanup(folder.cleanup)
        self.dir = Path(folder.name)
        self.root = self.dir/'rootfs'
        good_rootfs(self.root)
        # Stands in for scripts/verify-go-image.sh, which has its own controls.
        self.verifier(0)
        # The stand-in image has no firewall; Firewall below has the controls.
        firewall = mock.patch.object(firewall_rules, 'problems', return_value=[])
        self.firewall = firewall.start()
        self.addCleanup(firewall.stop)
        self.boot = boot_files()

    def verifier(self, code):
        write(self.dir, 'source/scripts/verify-go-image.sh',
              f'[ -e "$4/usr/bin/osi-edge" ] && [ "$6" = arm64 ] || exit 9\n'
              f'[ {code} = 0 ] || echo "FAIL rootfs: stand-in"\necho "verify: done"\nexit {code}\n')

    def run_gate(self, main, *extra, compressed=False, board='pi5'):
        image, out = self.dir/'image.img', self.dir/f'out{len(list(self.dir.glob("out*")))}'
        make_image(self.root, image, compressed, self.boot)
        with contextlib.redirect_stdout(io.StringIO()):
            code = main(['--image', str(image), '--board', board, '--out', str(out), *extra])
        result = json.loads((out/'result.json').read_text())
        self.assertEqual(result['exit'], code)
        self.assertFalse((out/'work').exists())
        return code, result

    def gate1(self, *extra, go='true', compressed=False):
        return self.run_gate(gate1_zero_node.main, '--source', str(self.dir/'source'), '--go', go, *extra,
                             compressed=compressed)

    def red(self, result):
        return [c['name'] for c in result['checks'] if not c['ok']]

    def test_good_image_passes(self):
        for compressed in (False, True):
            code, result = self.gate1(compressed=compressed)
            self.assertEqual((code, self.red(result), len(result['checks'])), (0, [], 6))

    def test_image_of_the_other_board(self):
        """Both offline checks look at files that the two boards' images share, so the image itself has to name the board."""
        name = 'the image is built for this board'
        source = '--source', str(self.dir/'source'), '--go', 'true'
        for main, extra in ((gate1_zero_node.main, source), (check_card_sheet.main, ())):
            for found, board, red in (('bcm2712', 'pi4', [name]), ('bcm2711', 'pi4', []), ('bcm2711', 'pi5', [name])):
                with self.subTest(main=main.__module__, found=found, board=board):
                    write(self.root, 'usr/lib/os-release', f'OPENWRT_BOARD="bcm27xx/{found}"\n')
                    self.boot = boot_files(board)       # which has a check of its own
                    code, result = self.run_gate(main, *extra, board=board)
                    self.assertEqual((code, self.red(result)), (1 if red else 0, red))
            write(self.root, 'usr/lib/os-release', 'ID="openwrt"\n')
            self.assertEqual(self.red(self.run_gate(main, *extra)[1]), [name])
            for line, red in (("OPENWRT_BOARD='bcm27xx/bcm2712'", []), ('OPENWRT_BOARD="bcm27xx/bcm2712', [name])):
                write(self.root, 'usr/lib/os-release', line + '\n')
                self.assertEqual(self.red(self.run_gate(main, *extra)[1]), red)
            release, outside = self.root/'usr/lib/os-release', self.dir/'outside'
            write(self.dir, 'outside/os-release', 'OPENWRT_BOARD="bcm27xx/bcm2712"\n')
            release.unlink()
            self.assertEqual(self.run_gate(main, *extra)[0], 2)
            release.symlink_to(outside/'os-release')
            self.assertEqual(self.run_gate(main, *extra)[0], 2)
            release.unlink()

    def test_node_in_the_tree_is_red(self):
        def link(root):
            (root/'usr/bin/js').symlink_to('/opt/bin/node')
        defects = {
            'node binary': lambda r: write(r, 'usr/bin/node', b'\x7fELF', 0o755),
            'node binary elsewhere': lambda r: write(r, 'opt/tools/node', b'\x7fELF', 0o755),
            'npm': lambda r: write(r, 'usr/bin/npm', '#!/bin/sh\n', 0o755),
            'renamed runtime': lambda r: write(r, 'usr/libexec/helper', b'\x7fELF NODE_OPTIONS NODE_MODULE_VERSION'),
            'link to node': link,
            'node-red program': lambda r: write(r, 'usr/lib/node_modules/node-red/red.js'),
            'node-red folder': lambda r: write(r, 'opt/node-red/red.js'),
            'sqlite3 module': lambda r: write(r, 'srv/node-red/node_modules/sqlite3/lib/sqlite3.js'),
            'sqlite3 addon': lambda r: write(r, 'usr/lib/x/node_sqlite3.node', b'\x7fELF'),
            'renamed addon': lambda r: write(r, 'usr/lib/x/db.so', b'\x7fELF napi_register_module_v1'),
            'Node-RED start file in the GUI folder': lambda r: write(r, 'usr/lib/node-red/red.js'),
            'second folder beside the codecs': lambda r: write(r, 'usr/share/node-red/nodes/core.html'),
            'settings of Node-RED': lambda r: write(r, 'srv/node-red/settings.js'),
            'kept folder as a file': lambda r: ((r/'srv/node-red').rmdir(), write(r, 'srv/node-red')),
            'package.json': lambda r: write(r, 'usr/share/x/package.json', '{"name":"sqlite3"}'),
        }
        for name, change in defects.items():
            with self.subTest(name):
                shutil.rmtree(self.root)
                good_rootfs(self.root)
                change(self.root)
                code, result = self.gate1()
                self.assertEqual((code, self.red(result)),
                                 (1, ['no path of the root filesystem belongs to Node.js']))

    def test_node_package_is_red(self):
        for name in ('node', 'node-npm', 'node-red', 'node-sqlite3', 'nodejs20', 'npm', 'libnode115'):
            with self.subTest(name):
                write(self.root, 'lib/apk/db/installed', apk_list('busybox', name))
                code, result = self.gate1()
                self.assertEqual((code, self.red(result)), (1, ['no Node.js package is installed']))

    def test_opkg_is_red(self):
        places = {
            'usr/lib/opkg/status': 'Package: busybox\n\nPackage: node\n',
            'etc/opkg/keys/0123456789abcdef': 'untrusted comment: x\n',
            'etc/opkg.conf': 'dest root /\n',
            'bin/opkg': b'\x7fELF',
        }
        for name, content in places.items():
            with self.subTest(name):
                shutil.rmtree(self.root)
                good_rootfs(self.root)
                write(self.root, name, content)
                code, result = self.gate1()
                wanted = ['apk is the only package manager']
                if 'node' in str(content):
                    wanted.append('no Node.js package is installed')
                self.assertEqual((code, self.red(result)), (1, wanted))

    def test_manifest(self):
        manifest = self.dir/'image.manifest'
        manifest.write_text('busybox - 1.36\nosi-edge - 1.0.0\nsqlite3-cli - 3.46\n')
        self.assertEqual(self.gate1('--manifest', str(manifest))[0], 0)
        manifest.write_text(manifest.read_text() + 'node - 20.18.3\n')
        code, result = self.gate1('--manifest', str(manifest))
        self.assertEqual((code, len(self.red(result))), (1, 2))

    def test_boot_partition(self):
        """The emulator changes the device tree and brings its own first program, so only this check sees these."""
        bus, tree = '/axi/pcie@1000120000/rp1', 'bcm2712-rpi-5-b.dtb'

        def changed(path, **values):
            nodes = board_tree()
            nodes[path] = {k: v for k, v in (nodes.get(path, {}) | values).items() if v}
            return {tree: device_tree(nodes)}
        for name, change, word in (
                ('network off', changed(f'{bus}/ethernet@100000', status='disabled'), 'ethernet0 is switched off'),
                ('the bus above it off', changed('/axi/pcie@1000120000', status='disabled'), 'spi0 is switched off'),
                ('no GPIO name', changed('/aliases', gpiochip0=''), 'gpiochip0 is no device'),
                ('another GPIO chip', changed('/aliases', gpiochip0='/soc/mmc@fff000'), 'gpiochip0 is brcm,bcm2712-sdhci'),
                ('no device for the radio', changed(f'{bus}/spi@50000/spidev@0', compatible='other'), 'no spidev@0'),
                ('the device for the radio is off', changed(f'{bus}/spi@50000/spidev@0', compatible='spidev', status='disabled'),
                 'no spidev@0'),
                ('fan of another kind', changed('/cooling_fan', compatible='gpio-fan'), '/cooling_fan is no pwm-fan'),
                ('SPI cannot be switched on', changed('/__overrides__', spi=''), 'cannot set spi'),
                ('tree cut short', {tree: self.boot[tree][:300]}, f'{tree} is no device tree'),
                ('no tree', {tree: ''}, f'{tree} is missing or empty'),
                ('the later chip has none', {'bcm2712d0-rpi-5-b.dtb': ''}, 'bcm2712d0-rpi-5-b.dtb is missing'),
                ('another start program', {'config.txt': CONFIG + 'armstub=broken.bin\n'}, 'replaces a file: armstub=broken.bin'),
                ('for one board alone', {'distroconfig.txt': '[pi5]\nkernel=old.img\n'}, 'distroconfig.txt replaces a file'),
                ('no SPI', {'config.txt': CONFIG.replace('dtparam=spi', '#dtparam=spi')}, 'does not set dtparam=spi=on'),
                ('SPI for another board', {'config.txt': CONFIG.replace('[all]', '[pi4]')}, 'does not set dtparam=spi=on'),
                ('no settings', {'config.txt': ''}, 'config.txt is missing or empty'),
                ('include without a file', {'distroconfig.txt': ''}, 'distroconfig.txt is missing or empty')):
            with self.subTest(name):
                good, self.boot = self.boot, self.boot | change
                code, result = self.gate1()
                self.boot = good
                self.assertEqual((code, self.red(result)),
                                 (1, ['the boot partition has the settings and the device tree of the board']))
                self.assertIn(word, next(c['detail'] for c in result['checks'] if not c['ok']))

    def test_boot_partition_of_the_pi4(self):
        write(self.root, 'usr/lib/os-release', 'OPENWRT_BOARD="bcm27xx/bcm2711"\n')
        for change, word in (({}, ''), ({'start4.elf': ''}, 'start4.elf is missing'),
                             ({'config.txt': CONFIG + 'armstub=x.bin\n'}, 'armstub=x.bin')):
            with self.subTest(word):
                self.boot = boot_files('pi4') | change
                code, result = self.run_gate(gate1_zero_node.main, '--source', str(self.dir/'source'), '--go', 'true', board='pi4')
                self.assertEqual((code, len(self.red(result))), (int(bool(word)),) * 2)
                self.assertIn(word, json.dumps(result))

    def test_firewall_is_heard(self):
        self.firewall.return_value = ['nft refuses the rules']
        code, result = self.gate1()
        self.assertEqual((code, self.red(result)), (1, ['nft takes the whole firewall of the image']))
        self.firewall.side_effect = firewall_rules.NoAnswer('needs nft')
        code, result = self.gate1()
        self.assertEqual((code, self.red(result), result['not_judged'][0]['reason']), (2, [], 'needs nft'))

    def test_verifier_is_heard(self):
        self.verifier(1)
        code, result = self.gate1()
        self.assertEqual((code, self.red(result)), (1, ['verify-go-image.sh accepts source and root filesystem']))

    def test_what_cannot_be_judged(self):
        code, result = self.gate1(go='no-such-go-command')
        self.assertEqual((code, self.red(result)), (2, []))
        write(self.dir, 'source/scripts/verify-go-image.sh', 'exec sleep 5\n')
        with mock.patch.object(gate1_zero_node, 'VERIFIER_SECONDS', 0.2):
            self.assertEqual(self.gate1()[0], 2)
        self.verifier(0)
        for text in ('', 'V:1.0-r1\n'):
            write(self.root, 'lib/apk/db/installed', text)
            code, result = self.gate1()
            self.assertEqual((code, self.red(result)), (2, []))
        (self.root/'lib/apk/db/installed').unlink()
        self.assertEqual(self.gate1()[0], 2)
        # opkg's list is no substitute for apk's.
        write(self.root, 'usr/lib/opkg/status', 'Package: busybox\n')
        code, result = self.gate1()
        self.assertEqual((code, [n['name'] for n in result['not_judged']]), (1, ['package list']))
        image = self.dir/'broken.img'
        image.write_bytes(b'\0' * 4096)
        with contextlib.redirect_stdout(io.StringIO()):
            code = gate1_zero_node.main(['--image', str(image), '--board', 'pi5', '--out', str(self.dir/'broken')])
        self.assertEqual(code, 2)

    def test_card_size(self):
        """The launcher rounds up to a power of two unless one exact size is asked for."""
        from run import prepare
        image, step = self.dir/'image.img', 512 << 10
        make_image(self.root, image)
        for wanted, size in ((None, 1 << (image.stat().st_size - 1).bit_length()), (27 * step, 27 * step)):
            work = self.dir/f'card{wanted}'
            work.mkdir()
            prepare(image, work, None, load_boot=lambda *a, **k: None, card_bytes=wanted)
            self.assertEqual((work/'sd.img').stat().st_size, size)
        with self.assertRaises(ValueError):
            prepare(image, work, None, load_boot=lambda *a, **k: None, card_bytes=4096)

    # ---- the card sheet's names

    def sheet(self):
        code, self.result = self.run_gate(check_card_sheet.main)
        return code, [c['detail'] for c in self.result['checks']][0]

    def test_sheet_names(self):
        self.assertEqual(self.sheet(), (0, ''))

    def test_changed_names_are_listed(self):
        menu = 'usr/share/luci/menu.d/'

        def replace(name, old, new):
            def change(root):
                text = (root/name).read_text()
                self.assertIn(old, text)
                write(root, name, text.replace(old, new))
            return change
        radio, view = check_card_sheet.RADIO
        defects = {
            'System': replace(menu + 'luci-base.json', '"System"', '"Device"'),
            'Administration': replace(menu + 'luci-base.json', '"Administration"', '"Admin"'),
            'a password page': replace(menu + 'luci-base.json', 'system/password', 'system/other'),
            'ChirpStack': replace(menu + 'luci-app-chirpstack.json', '"ChirpStack"', '"LoRa"'),
            'Concentratord': replace(menu + 'luci-app-chirpstack-concentratord.json', '"Concentratord"', '"Radio"'),
            'Slot 1': replace(menu + 'luci-app-chirpstack-concentratord.json', '"Slot 1"', '"Slot A"'),
            'the radio page': lambda r: (r/view).unlink(),
            'Enabled': replace(radio, "_('Enabled')", "_('On')"),
            'a tab for each chipset': replace(radio, 'm.tabbed = true', 'm.tabbed = false'),
            'Save & Apply': replace('www/luci-static/resources/ui.js', 'Save & Apply', 'Store'),
            'argon/footer.htm is not the file': replace(check_card_sheet.FOOTER, 'Gateway ID: <%=gateway_id%> /', ''),
            'argon/footer.htm is not': replace(check_card_sheet.FOOTER, 'sh /usr/bin/gateway-id.sh', 'cat /etc/hostname'),
            'argon/footer.htm is': replace(check_card_sheet.FOOTER, 'class="mobile-hide"', 'class="mobile-hide" style="display:none"'),
            'Gateway ID: the theme': replace(check_card_sheet.THEME, 'mediaurlbase=/luci-static/argon',
                                             'mediaurlbase=/luci-static/bootstrap'),
            'Gateway ID: /usr/bin/gateway-id.sh is not the file': lambda r: (r/check_card_sheet.ID_SCRIPT).unlink(),
            'Gateway ID: /usr/bin/gateway-id.sh is not': replace(check_card_sheet.ID_SCRIPT, '/usr/bin/gateway-id -c', '/bin/false -c'),
        }
        for name, change in defects.items():
            with self.subTest(name):
                shutil.rmtree(self.root)
                good_rootfs(self.root)
                change(self.root)
                code, detail = self.sheet()
                self.assertEqual(code, 1)
                self.assertIn(name, detail)

    def test_channel_plans(self):
        """A second region on a radio tab is red, also in code without the original spelling."""
        form, view = check_card_sheet.RADIO
        kept = '(chipset.id === "2g4" ? "ISM2400" : "EU868")'
        text = (self.root/form).read_text()
        self.assertIn('region.id === ' + kept, text)
        for change in (text.replace('region.id === ' + kept, 'chipset.id !== "2g4" || region.id === "ISM2400"'),
                       text.replace('region.id === ' + kept, f'["US915", {kept}].includes(region.id)'),
                       text.replace(kept, '(chipset.id === "sx1301" ? "US915" : "EU868")')):
            write(self.root, form, change)
            code, detail = self.sheet()
            self.assertEqual((code, detail), (1, ''))
            self.assertEqual(self.red(self.result), ['the SX1301 and SX1302 tabs offer the channel plan eu868 alone'])
        # A second plan inside the region, in the other file.
        write(self.root, form, text)
        text_view = (self.root/view).read_text()
        second = re.sub(r'(channelPlans: \[)(\s*\{\s*id: "eu868")', r'\1{ id: "eu868_b" },\2', text_view)
        self.assertNotEqual(second, text_view)
        write(self.root, view, second)
        self.assertEqual(self.sheet()[0], 1)
        write(self.root, form, 'no script (')
        self.assertEqual(self.sheet()[0], 1)  # the names are missing too, and red weighs more
        self.assertIn('does not run', self.result['not_judged'][0]['reason'])


if __name__ == '__main__':
    unittest.main()
