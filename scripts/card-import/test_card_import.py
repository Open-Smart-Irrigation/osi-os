#!/usr/bin/env python3
"""Tests of the card import tool: synthetic files and a fake host, no device, mount or root."""
import hashlib
import io
import json
import os
import shutil
import sqlite3
import stat
import struct
import sys
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).parent))
import card_data
import card_import
from card_data import Refused, Tree

EUI, UUID = '0016C001F1000001', '6f9f0f5e-0000-4000-8000-000000000001'
TENANT = '11111111-0000-4000-8000-000000000001'
IDS = {name: f'22222222-0000-4000-8000-0000000000{n:02d}' for n, name in enumerate(card_data.SAVED_IDS)}
LORA = IDS['APP_SENSORS']
SECRET = 'synthetic-wifi-key'
CARD_SIZE = 4 << 30
MIB = 1 << 20

FIREWALL = '''config defaults
	option input 'REJECT'

config zone
	option name 'lan'
	list network 'lan'
	option input 'ACCEPT'
	option output 'ACCEPT'
	option forward 'ACCEPT'

config zone
	option name 'wan'
	list network 'wan'
	option input 'REJECT'
	option output 'ACCEPT'
	option forward 'REJECT'
	option masq '1'
'''
USED_FIREWALL = FIREWALL.replace("	list network 'lan'\n", "	list network 'lan'\n	list network 'wwan'\n", 1).replace(
    "	option forward 'ACCEPT'\n", "	option forward 'ACCEPT'\n	option masq '1'\n", 1)
DHCP = "config dnsmasq\n\toption domain 'lan'\n\nconfig dhcp 'lan'\n\toption interface 'lan'\n\toption start '100'\n\toption limit '150'\n\toption leasetime '12h'\n"
NETWORK = '''config interface 'loopback'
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
	option proto 'dhcp'

config interface 'lan6'
	option device 'br-lan'
	option proto 'dhcpv6'

config interface 'wwan'
	option proto 'static'
	option ipaddr '192.168.0.1'
	option netmask '255.255.255.0'
'''
WIRELESS = f'''config wifi-device 'radio0'
	option type 'mac80211'
	option channel '6'
	option country 'CH'

config wifi-iface 'default_radio0'
	option device 'radio0'
	option network 'wwan'
	option mode 'ap'
	option ssid 'OSI-OS-00aabb'
	option encryption 'psk2'
	option key '{SECRET}'
'''
SYSTEM = "config system\n\toption hostname 'chirpstack-00aabb'\n\toption timezone 'CET-1CEST,M3.5.0,M10.5.0/3'\n\toption zonename 'Europe/Zurich'\n\n" \
    "config timeserver 'ntp'\n" + ''.join(f"\tlist server '{n}.openwrt.pool.ntp.org'\n" for n in range(4))
SHIPPED_FLOWS = [{'id': 'ec43625ea99685a6', 'clientid': 'device_${DEVICE_EUI}'},
                 {'id': 'agroscope-mqtt-broker', 'broker': '127.0.0.1', 'port': '1883'}, {'id': 'x', 'wires': [], 'name': 'é'}]

# A stand-in for osi-edge. It logs its call, needs the two release files below
# OSI_EDGE_DATA_ROOT, and checks the manifest entry of the old ChirpStack copy.
EDGE = '''#!{python}
import hashlib, json, os, sys
root, image = sys.argv[3], os.environ.get('OSI_EDGE_DATA_ROOT', '')
with open({log!r}, 'a') as log:
    log.write(json.dumps([sys.argv[1:], sorted(os.environ), image]) + '\\n')
calls = len(open({log!r}).readlines())
def refuse(code):
    print('OSI_IMPORT REFUSED ' + code)
    sys.exit(1)
{extra}
for name in ('/usr/share/db/farming.db', '/usr/share/osi-edge/CHECKSUMS.json'):
    if not os.path.isfile(image + name) or open(image + name).read() != 'release 1.0':
        refuse('internal_error')
files = {{f['path']: f for f in json.load(open(root + '/data/osi-import/manifest'))['files']}}
entry = files.get('/data/osi-import/chirpstack-0.9.sqlite')
if entry is None:
    refuse('file_mismatch')
for path, f in files.items():
    data = open(root + path, 'rb').read()
    if len(data) != f['size'] or hashlib.sha256(data).hexdigest() != f['sha256']:
        refuse('file_mismatch')
print('OSI_IMPORT CHECK_COPY OK')
'''


def write(root, path, content):
    target = Path(root) / path.lstrip('/')
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(content.encode() if isinstance(content, str) else content)
    return target


def disk(squash, boot_text, overlay, root_size):
    """An MBR disk: partition 1 holds boot_text, partition 2 a SquashFS header and an overlay."""
    mbr = bytearray(512)
    mbr[440:444] = b'DISK'
    mbr[450], mbr[466], mbr[510:] = 0x0c, 0x83, b'\x55\xaa'
    struct.pack_into('<II', mbr, 454, 2048, 2048)
    struct.pack_into('<II', mbr, 470, 4096, root_size // 512)
    head = bytearray(96)
    head[:4], head[28:30] = b'hsqs', b'\x04\0'
    struct.pack_into('<Q', head, 40, len(squash) + 96)
    data = bytearray(4096 * 512 + root_size)
    for at, part in ((0, mbr), (2048 * 512, boot_text), (4096 * 512, head + squash), (4096 * 512 + 65536, overlay)):
        data[at:at + len(part)] = part
    return bytes(data)


class FakeHost:
    """Mounts are links to prepared folders; the devices are plain files."""

    def __init__(self, case):
        self.case, self.events, self.active, self.fail = case, [], {}, {}

    def step(self, name):
        self.events.append(name)
        if name in self.fail:
            action = self.fail[name]
            if isinstance(action, BaseException):
                raise action
            action()

    def prove_cards(self, source, target):
        self.step('prove_cards')

    def prove_filesystem(self, kind):
        self.step(f'prove_{kind}')

    def mount(self, kind, source, folder, options, code='internal_error'):
        self.step(f'mount_{folder.name}')
        self.case.assertNotIn(str(source), (str(self.case.source), str(self.case.image)))
        if folder.name == 'boot':
            backing = self.case.root / 'boot'
            write(backing, 'cmdline.txt', Path(source).read_bytes().rstrip(b'\0'))
        else:
            backing = {'replay': self.case.overlay, 'old-overlay': self.case.overlay, 'old-rom': self.case.old_rom,
                       'new-rom': self.case.new_rom, 'old-root': self.case.card, 'card': self.case.new_card}[folder.name]
        folder.rmdir()
        folder.symlink_to(backing)
        self.active[folder] = source

    def unmount(self, folder):
        source = self.active.pop(folder)
        if folder.name == 'boot':
            size, text = Path(source).stat().st_size, (folder / 'cmdline.txt').read_bytes()
            Path(source).write_bytes(text.ljust(size, b'\0'))
        folder.unlink()
        folder.mkdir()

    def check_source(self, kind, volume):
        self.step('check_source')

    def attach(self, card, offset, size, read_only=False):
        self.case.assertEqual(offset + size, CARD_SIZE)
        self.step('attach_ro' if read_only else 'attach')
        return (offset, size)

    def detach(self, volume):
        self.events.append('detach')

    def make_ext4(self, volume):
        shutil.rmtree(self.case.new_card, ignore_errors=True)
        self.case.new_card.mkdir()
        self.step('make_ext4')

    def check_ext4(self, volume):
        self.step('check_ext4')

    def mounts_below(self, folder):
        return bool(self.active)


class ReleaseTest(unittest.TestCase):
    def test_no_approved_images_before_integrated_release_gates(self):
        release = json.loads(Path(__file__).with_name('accepted-release.json').read_text())
        self.assertEqual(release['targets'], [])


class CardImportTest(unittest.TestCase):
    def setUp(self):
        self.addCleanup(os.umask, os.umask(0o022))  # the folders of a real image are 0755
        folder = tempfile.TemporaryDirectory(prefix='card-import-')
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.card, self.overlay, self.old_rom, self.new_rom, self.new_card = (
            self.root / name for name in ('card', 'overlay', 'old-rom', 'new-rom', 'new-card'))
        self.build_old_card()
        self.build_new_image()
        self.source = write(self.root, 'source.dev', disk(b'old rom', b'', b'\0' * 1024 + b'\0' * 56 + b'\x53\xef', 4 * MIB))
        self.target = self.root / 'target.dev'
        with open(self.target, 'wb') as stream:
            stream.write(b'previous content' * 64)
            stream.truncate(CARD_SIZE)
        self.before = self.head()
        self.log = self.root / 'edge.log'
        self.edge()
        self.host, self.extra, self.runs = FakeHost(self), [], 0

    def build_old_card(self):
        release = self.root / 'release.json'
        text = json.dumps(SHIPPED_FLOWS, ensure_ascii=False, indent=2) + '\n'
        release.write_text(json.dumps({
            'commit': '4dc64871b89bf213dc827e747bbc731168ed5262', 'version': '0.9.0', 'lastMigration': 86,
            'flowsSha256': hashlib.sha256(text.encode()).hexdigest(),
            'flowsStartFields': json.loads(card_data.RELEASE_FILE.read_text())['flowsStartFields']}))
        patch = mock.patch.object(card_data, 'RELEASE_FILE', release)
        patch.start()
        self.addCleanup(patch.stop)
        self.overlay.mkdir()
        os.symlink('2', self.overlay / '.fs_state')
        for root in (self.old_rom, self.card):
            write(root, '/etc/openwrt_release', "DISTRIB_TARGET='bcm27xx/bcm2712'\n")
            write(root, '/etc/config/firewall', FIREWALL if root is self.old_rom else USED_FIREWALL)
            write(root, '/etc/config/dhcp', DHCP)
            write(root, '/etc/nftables.d/10-custom.nft', '# stock\n')
        with open(self.card / 'etc/config/dhcp', 'a') as stream:
            stream.write("\nconfig dhcp 'wwan'\n\toption interface 'wwan'\n\toption start '100'\n\toption limit '150'\n\toption leasetime '12h'\n")
        ids = ''.join(f"\toption chirpstack_{name.lower()} '{value}'\n" for name, value in IDS.items())
        for name, text in {
            'network': NETWORK, 'wireless': WIRELESS, 'system': SYSTEM,
            'osi-server': f"config osi_server 'cloud'\n\toption device_eui '{EUI}'\n\toption firmware_version '0.9.0'\n\toption mqtt_password 'p'\n" + ids,
            'chirpstack': "config network\n\tlist enabled_regions 'eu868'\n",
            'chirpstack-concentratord': "config global\n\toption chipset 'sx1302'\n",
            'chirpstack-mqtt-forwarder': "config mqtt\n\toption topic_prefix 'eu868'\n",
        }.items():
            write(self.card, f'/etc/config/{name}', text)
        write(self.card, '/etc/shadow', 'root:$1$old:1:0:99999:7:::\ndaemon:*:0:0:99999:7:::\n')
        write(self.card, '/etc/dropbear/authorized_keys', 'ssh-ed25519 synthetic\n')
        write(self.card, '/etc/dropbear/dropbear_ed25519_host_key', b'\x01\x02')
        write(self.card, '/etc/osi-bootstrap.done', 'old stamp')
        write(self.card, '/data/osi-sync/state', 'old protocol')
        write(self.card, '/data/db/osi_auth_token_secret', 'login secret')
        write(self.card, '/srv/redis/dump.rdb', b'REDIS')
        write(self.card, '/srv/node-red/.chirpstack.env', 'CHIRPSTACK_API_URL=http://localhost:8080\nCHIRPSTACK_API_KEY="old"\n'
              + ''.join(f'CHIRPSTACK_{name}={value}\n' for name, value in IDS.items()))
        # As a deploy leaves it: links through payloads/active, and the client ID of this gateway.
        used = [dict(node) for node in SHIPPED_FLOWS]
        used[0]['clientid'] = f'device_{EUI}'
        write(self.card, '/srv/node-red/payloads/one/flows.json', json.dumps(used, ensure_ascii=False, indent=2) + '\n')
        write(self.card, '/srv/node-red/payloads/one/flows_cred.json', '{}')
        os.symlink('one', self.card / 'srv/node-red/payloads/active')
        for name in ('flows.json', 'flows_cred.json'):
            os.symlink(f'/srv/node-red/payloads/active/{name}', self.card / 'srv/node-red' / name)
        self.farm = self.database('/data/db/farming.db', f'''
            CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, status TEXT);
            INSERT INTO schema_migrations VALUES (85,'applied'),(86,'applied');
            CREATE TABLE installation_identity(installation_uuid TEXT);
            INSERT INTO installation_identity VALUES ('{UUID}');
            CREATE TABLE device_data(id INTEGER PRIMARY KEY AUTOINCREMENT, value);
            INSERT INTO device_data(value) VALUES (1.5),(NULL),(x'00ff'),('text');''')
        profiles = ''.join(f"INSERT INTO device_profile VALUES ('{v}',0,0,1,1);" for n, v in IDS.items() if n.startswith('PROFILE'))
        apps = ''.join(f"INSERT INTO application VALUES ('{v}','{TENANT}');" for n, v in IDS.items() if n.startswith('APP'))
        migrations = ''.join(f"INSERT INTO __diesel_schema_migrations VALUES ('{v}');" for v in card_data.CHIRPSTACK_MIGRATIONS)
        self.chirpstack = self.database('/srv/chirpstack/chirpstack.sqlite', '''
            CREATE TABLE __diesel_schema_migrations(version VARCHAR(50) PRIMARY KEY);
            CREATE TABLE application(id TEXT PRIMARY KEY, tenant_id TEXT);
            CREATE TABLE application_integration(application_id TEXT, kind TEXT, PRIMARY KEY(application_id, kind));
            CREATE TABLE device(dev_eui BLOB PRIMARY KEY, application_id TEXT, device_profile_id TEXT REFERENCES device_profile(id), enabled_class TEXT DEFAULT 'A');
            CREATE TABLE multicast_group_queue_item(id TEXT PRIMARY KEY);
            CREATE TABLE device_profile(id TEXT PRIMARY KEY, supports_class_b, supports_class_c, supports_otaa, flush_queue_on_activate);
            ''' + profiles + apps + migrations)

    def database(self, path, script):
        file = write(self.card, path, b'')
        self.sql(file, script)
        return file

    def sql(self, file, script):
        db = sqlite3.connect(file)
        db.executescript(script)
        db.close()

    def build_new_image(self):
        write(self.new_rom, '/etc/openwrt_release', "DISTRIB_TARGET='bcm27xx/bcm2712'\n")
        write(self.new_rom, '/etc/config/firewall', FIREWALL)
        write(self.new_rom, '/etc/shadow', 'root::0:0:99999:7:::\ndaemon:*:0:0:99999:7:::\nnew10:*:0:0:99999:7:::\n')
        write(self.new_rom, '/usr/share/db/farming.db', 'release 1.0')
        write(self.new_rom, '/usr/share/osi-edge/CHECKSUMS.json', 'release 1.0')
        (self.new_rom / 'etc/dropbear').mkdir(mode=0o700)
        self.image = write(self.root, 'new.img', disk(b'new rom', b'root=PARTUUID=x-02 rootwait\n', b'', 2 * MIB))

        self.guards = {}
        for path in ('/usr/libexec/osi-import-state.sh', '/etc/uci-defaults/00_osi_import_check',
                     '/etc/uci-defaults/94_osi_identityd_enable',
                     '/etc/uci-defaults/95_osi_bootstrap_enable',
                     '/etc/uci-defaults/96_osi_server_config',
                     '/etc/uci-defaults/99_config_chirpstack_ap',
                     '/etc/uci-defaults/99_set_hostname',
                     '/etc/uci-defaults/99_set_sx1301_gateway_id',
                     '/etc/uci-defaults/99_tailscale_init',
                     '/lib/functions/chirpstack-concentratord.sh',
                     '/etc/init.d/osi-bootstrap', '/etc/init.d/osi-identityd', '/etc/init.d/osi-edge',
                     '/etc/init.d/chirpstack', '/etc/init.d/chirpstack-concentratord',
                     '/etc/init.d/chirpstack-mqtt-forwarder-slot1', '/usr/bin/osi-edge'):
            file = write(self.new_rom, path, 'guarded synthetic ' + path)
            self.guards[path] = card_data.file_sha256(file)

    def pin_target(self):
        release = json.loads(card_data.RELEASE_FILE.read_text())
        release['targets'] = [{'imageSha256': card_data.file_sha256(self.image),
                               'hostSha256': card_data.file_sha256(self.binary), 'files': self.guards}]
        card_data.RELEASE_FILE.write_text(json.dumps(release))

    def edge(self, extra=''):
        self.binary = write(self.root, 'osi-edge', EDGE.format(python=sys.executable, log=str(self.log), extra=extra))
        self.pin_target()

    def head(self, size=8 * MIB):
        with open(self.target, 'rb') as stream:
            return stream.read(size)

    def run_tool(self):
        self.runs += 1
        self.work = self.root / f'work{self.runs}'
        argv = ['--source', self.source, '--source-image', self.root / 'old.img', '--target', self.target,
                '--target-image', self.image, '--target-image-sha256', card_data.file_sha256(self.image),
                '--osi-edge', self.binary, '--osi-edge-sha256', card_data.file_sha256(self.binary), '--work', self.work, *self.extra]
        out, source = io.StringIO(), self.source.read_bytes()
        self.stderr = io.StringIO()
        with redirect_stderr(self.stderr):
            status = card_import.main([str(a) for a in argv], self.host, out)
        self.assertEqual(self.source.read_bytes()[:512], source[:512])
        self.assertFalse((self.work / 'scratch').exists(), 'scratch files hold secrets')
        self.report = (self.work / 'report.txt').read_text()
        if status == 0:
            self.assertEqual(out.getvalue(), '')
            return ''
        self.assertEqual(status, 1)
        self.assertRegex(out.getvalue(), r'\AOSI_IMPORT REFUSED [a-z_]+\n\Z')
        return out.getvalue().split()[-1]

    def refused_untouched(self, code):
        self.assertEqual(self.run_tool(), code, self.report if hasattr(self, 'report') else '')
        self.assertEqual(self.head(), self.before, 'the new card was changed')
        self.assertNotIn('make_ext4', self.host.events)

    def refused_unbootable(self, code):
        self.assertEqual(self.run_tool(), code, self.report)
        self.assertEqual(self.head(512), bytes(512), 'the card could boot')

    def edge_calls(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    def manifest(self):
        return json.loads((self.new_card / 'upper/data/osi-import/manifest').read_text())

    def edit(self, path, old, new):
        file = self.card / path.lstrip('/')
        text = file.read_text()
        self.assertIn(old, text)
        file.write_text(text.replace(old, new, 1))

    # ---- the whole run

    def test_import(self):
        source = self.source.read_bytes()
        self.assertEqual(self.run_tool(), '', getattr(self, 'report', ''))
        self.assertEqual(self.source.read_bytes(), source)
        image, card, upper = self.image.read_bytes(), self.head(4 * MIB), self.new_card / 'upper'
        # Sector 0: only the size of partition 2 differs, and it reaches the end of the card.
        self.assertEqual(card[:474] + card[478:512], image[:474] + image[478:512])
        self.assertEqual(sum(struct.unpack_from('<II', card, 470)) * 512, CARD_SIZE)
        boot = 2048 * 512
        self.assertEqual(card[boot:boot + 60].rstrip(b'\0'), b'root=PARTUUID=x-02 rootwait osi.import=1\n')
        self.assertEqual(card[4096 * 512:4 * MIB], image[4096 * 512:4 * MIB])

        manifest = self.manifest()
        files = {f['path']: f for f in manifest['files']}
        self.assertEqual(list(files), sorted(files))
        on_card = {'/' + str(p.relative_to(upper)) for p in upper.rglob('*') if p.is_file()}
        self.assertEqual(on_card - set(files), {*card_data.HOLDS, card_data.MANIFEST, '/etc/osi-rootfs-grow.partitioned'})
        old = upper / 'data/osi-import/chirpstack-0.9.sqlite'
        self.assertEqual(files[card_data.OLD_CHIRPSTACK], {
            'path': card_data.OLD_CHIRPSTACK, 'sha256': hashlib.sha256(old.read_bytes()).hexdigest(), 'size': old.stat().st_size})
        self.assertEqual(old.read_bytes(), (upper / 'srv/chirpstack/chirpstack.sqlite').read_bytes())
        self.assertEqual((manifest['installationUuid'], manifest['gatewayEui']), (UUID, EUI))
        self.assertEqual(manifest['boardFact'], {'macSuffix': '00AABB', 'source': 'hostname'})
        self.assertEqual(manifest['sourceImageSha256'], hashlib.sha256(source).hexdigest())
        self.assertEqual(manifest['rowCounts']['farm'], {'schema_migrations': 2, 'installation_identity': 1, 'device_data': 4})
        self.assertIsNone(manifest['rowCounts']['radio'])
        for gone in ('etc/osi-bootstrap.done', 'data/osi-sync', 'etc/config/network', 'etc/config/wireless', 'etc/config/firewall'):
            self.assertFalse((upper / gone).exists(), gone)
        self.assertEqual((upper / 'etc/shadow').read_text().splitlines()[0::2],
                         ['root:$1$old:1:0:99999:7:::', 'new10:*:0:0:99999:7:::'])
        for path in (*card_data.HOLDS, card_data.MANIFEST, card_data.OLD_CHIRPSTACK, card_data.SETTINGS, '/data/db/farming.db',
                     '/srv/node-red/.chirpstack.env', '/srv/node-red/flows_cred.json', '/data/db/osi_auth_token_secret'):
            self.assertEqual(stat.S_IMODE((upper / path[1:]).lstat().st_mode), 0o600, path)
        for path, mode in {'srv/node-red': 0o700, 'data/osi-import': 0o700, 'etc/dropbear': 0o700, 'etc': 0o755, 'data/db': 0o755}.items():
            self.assertEqual(stat.S_IMODE((upper / path).stat().st_mode), mode, path)
        self.assertEqual(os.readlink(self.new_card / '.fs_state'), '2')
        self.assertTrue((self.new_card / 'work').is_dir())
        self.assertNotIn(SECRET, self.report)

    def seed_target(self, data):
        with self.target.open('wb') as stream:
            stream.write(data)
            stream.truncate(CARD_SIZE)
        self.before = self.head()

    def assert_protected(self):
        with mock.patch.object(card_import, 'write_back', wraps=card_import.write_back) as writes:
            self.refused_untouched('internal_error')
        self.assertFalse(any(call.args[0] == self.target for call in writes.call_args_list))
        for message in (self.report, self.stderr.getvalue()):
            self.assertIn('separate command', message)

    def test_target_09(self):
        self.seed_target(self.source.read_bytes())
        self.assert_protected()

    def test_target_10(self):
        self.seed_target(self.image.read_bytes())
        self.assert_protected()

    def test_target_swapped_before_write(self):
        def swap():
            if self.host.events.count('prove_cards') == 2:
                self.seed_target(self.source.read_bytes())
        self.host.fail['prove_cards'] = swap
        self.assert_protected()

    def test_target_shop_fat(self):
        mbr = bytearray(512)
        mbr[450], mbr[510:] = 0x0c, b'\x55\xaa'
        struct.pack_into('<II', mbr, 454, 2048, CARD_SIZE // 512 - 2048)
        self.seed_target(mbr)
        self.assertEqual(self.run_tool(), '')

    def test_target_empty(self):
        self.seed_target(b'')
        self.assertEqual(self.run_tool(), '')

    def test_check_copy_gets_the_image_root_and_never_the_source(self):
        self.assertEqual(self.run_tool(), '')
        calls = self.edge_calls()
        self.assertEqual(len(calls), 2)
        scratch = self.work / 'scratch'
        for (args, env, image), root in zip(calls, (scratch / 'stage', scratch / 'card/upper')):
            self.assertEqual(args, ['provision', 'check-copy', str(root)])
            self.assertEqual(image, str(scratch / 'new-rom'))
            self.assertLessEqual(set(env), {'OSI_EDGE_DATA_ROOT', 'PATH', 'LC_CTYPE'})
        self.assertNotIn('OSI_EDGE_DATA_ROOT', os.environ)

    # ---- check-copy refusals

    def test_missing_or_wrong_image_root_refuses_before_the_card_is_touched(self):
        for name in ('usr/share/db/farming.db', 'usr/share/osi-edge/CHECKSUMS.json'):
            for content in (None, 'release 0.8'):
                with self.subTest(name=name, content=content):
                    path = self.new_rom / name
                    path.unlink() if content is None else path.write_text(content)
                    self.refused_untouched('internal_error')
                    path.write_text('release 1.0')

    def test_manifest_without_the_old_chirpstack_copy_refuses(self):
        build = card_data.build_stage

        def spoiled(source, old, new, stage, *rest):
            build(source, old, new, stage, *rest)
            path = stage.root / card_data.MANIFEST[1:]
            manifest = json.loads(path.read_text())
            manifest['files'] = [f for f in manifest['files'] if f['path'] != card_data.OLD_CHIRPSTACK]
            path.write_text(json.dumps(manifest))
        with mock.patch.object(card_import, 'build_stage', spoiled):
            self.refused_untouched('file_mismatch')

    def test_refusal_on_the_written_card_keeps_sector_0_empty(self):
        self.edge("if calls % 2 == 0: refuse('water_pending')")
        self.refused_unbootable('water_pending')

    def test_unknown_check_copy_output_is_internal_error(self):
        for extra in ("print('OSI_IMPORT CHECK_COPY OK'); print('more'); sys.exit(0)", 'sys.exit(0)', 'sys.exit(1)',
                      "refuse('no_such_code')", "print('OSI_IMPORT REFUSED water_pending'); refuse('water_pending')",
                      "print('OSI_IMPORT CHECK_COPY OK'); sys.exit(1)"):
            with self.subTest(extra=extra):
                self.edge(extra)
                self.refused_untouched('internal_error')

    def assert_bad_release(self):
        self.refused_untouched('source_release_mismatch')
        self.assertFalse(self.log.exists(), 'ran a checker before verifying the release')

    def test_release_without_first_boot_and_radio_helper_pins(self):
        self.guards = {name: digest for name, digest in self.guards.items()
                       if not name.startswith(('/etc/uci-defaults/', '/lib/functions/'))
                       or name.endswith('/00_osi_import_check')}
        self.pin_target()
        self.assert_bad_release()

    def test_release_no_guards(self):
        for path in self.guards:
            (self.new_rom / path[1:]).unlink()
        self.assert_bad_release()

    def test_release_partial_or_old(self):
        for path in self.guards:
            with self.subTest(path):
                file = self.new_rom / path[1:]
                original = file.read_bytes()
                file.write_bytes(b'older build')
                self.assert_bad_release()
                file.unlink()
                self.assert_bad_release()
                file.write_bytes(original)

    def test_release_unlisted_radio(self):
        write(self.new_rom, '/etc/init.d/chirpstack-udp-forwarder-slot2', 'unguarded')
        self.assert_bad_release()

    def test_release_empty_or_incomplete_record(self):
        p = card_data.RELEASE_FILE
        data = json.loads(p.read_text())
        entry = data['targets'][0]
        for records in ([], [entry, entry], [{**entry, 'files': {}}]):
            p.write_text(json.dumps({**data, 'targets': records}))
            self.assert_bad_release()

    def test_release_mixed_pair_with_matching_command_line_hashes(self):
        p = card_data.RELEASE_FILE
        data = json.loads(p.read_text())
        entry = data['targets'][0]
        data['targets'] = [{**entry, 'imageSha256': 'a' * 64}, {**entry, 'hostSha256': 'b' * 64}]
        p.write_text(json.dumps(data))
        self.assert_bad_release()

    def test_malformed_target_records(self):
        p = card_data.RELEASE_FILE
        data = json.loads(p.read_text())
        entry = data['targets'][0]
        for records in (None, [None], [{}], [{**entry, 'files': list(self.guards)}],
                        [{k: v for k, v in entry.items() if k != 'files'}]):
            with self.subTest(records=records):
                p.write_text(json.dumps({**data, 'targets': records}))
                self.assert_bad_release()

    def test_release_complete(self):
        self.assertEqual(self.run_tool(), '')
        self.assertIn('boot test', self.stderr.getvalue())
        self.assertEqual(len(self.edge_calls()), 2)

    def test_interrupted_source(self):
        for name in ('osi-account-link-config.json', 'farming.db.osi-recovery',
                     'farming.db.legacy-device-fk-repair.lock', 'farming.db.legacy-device-fk-writer-hold'):
            with self.subTest(name):
                marker = write(self.card, '/data/db/' + name, '')
                self.refused_untouched('source_dirty')
                marker.unlink()
                marker.symlink_to('missing')
                self.refused_untouched('source_dirty')
                marker.unlink()

    def test_radio_pending_or_class(self):
        for value in ("'B'", "'C'", 'NULL'):
            self.sql(self.chirpstack, f"INSERT INTO device VALUES (x'01','a','{IDS['PROFILE_KIWI']}',{value})")
            self.refused_untouched('profile_unsafe')
            self.sql(self.chirpstack, 'DELETE FROM device')
        self.sql(self.chirpstack, "INSERT INTO multicast_group_queue_item VALUES ('q')")
        self.refused_untouched('water_pending')

    def test_untrusted_inputs_refuse(self):
        for option in ('--osi-edge-sha256', '--target-image-sha256'):
            with self.subTest(option=option):
                self.extra = [option, '0' * 64]
                self.refused_untouched('internal_error')
                self.assertFalse(self.log.exists(), 'an untrusted binary ran')

    # ---- host and source

    def test_host_proof_comes_before_everything(self):
        self.host.fail['prove_cards'] = Refused('filesystem_unsupported', 'writable reader')
        self.refused_untouched('filesystem_unsupported')
        self.assertFalse((self.root / 'old.img').exists())
        self.host.fail = {'prove_ext4': Refused('filesystem_unsupported', 'no e2fsck')}
        self.refused_untouched('filesystem_unsupported')
        self.assertFalse((self.root / 'old.img').exists())

    def test_other_filesystems(self):
        data = bytearray(self.source.read_bytes())
        at = 4096 * 512 + 65536 + 1024
        data[at:at + 4], data[at + 56:at + 58] = b'\x10\x20\xf5\xf2', b'\0\0'
        self.source.write_bytes(data)
        self.assertEqual(self.run_tool(), '')
        self.assertIn('prove_f2fs', self.host.events)
        data[at:at + 4] = b'\0' * 4
        self.source.write_bytes(data)
        self.seed_target(b'')
        self.host.events.clear()
        self.refused_untouched('filesystem_unsupported')

    def test_dirty_source(self):
        self.host.fail['check_source'] = Refused('source_dirty', 'damage')
        self.refused_untouched('source_dirty')
        self.host.fail = {}
        state = self.overlay / '.fs_state'
        for value in ('1', None):
            state.unlink()
            if value:
                state.symlink_to(value)
            self.refused_untouched('source_dirty')
            if not value:
                state.symlink_to('2')
        (self.card / 'data/db/farming.db').unlink()
        self.refused_untouched('source_dirty')

    def test_source_must_equal_its_image_before_and_after(self):
        change = lambda: self.source.write_bytes(self.source.read_bytes()[:-1] + b'x')  # noqa: E731
        self.host.fail['check_ext4'] = change
        self.refused_unbootable('source_changed')
        self.host.fail, self.before = {}, self.head()
        self.host.events.clear()
        self.refused_untouched('source_changed')

    # ---- the card write

    def test_target_swapped_during_final_hash(self):
        original = card_import.fresh_sha256
        def swap(path):
            if path == self.source and 'check_ext4' in self.host.events:
                self.seed_target(self.source.read_bytes())
            return original(path)
        with mock.patch.object(card_import, 'fresh_sha256', swap):
            self.assertEqual(self.run_tool(), 'internal_error')
        self.assertEqual(self.head(), self.before)

    def test_blank_target_replaced_at_readback(self):
        def swap():
            self.target.unlink()
            self.seed_target(b'')
        self.host.fail['check_ext4'] = swap
        self.refused_unbootable('internal_error')

    def test_retained_image_changed_during_readback(self):
        def change():
            with (self.root / 'old.img').open('r+b') as f:
                f.write(b'x')
        self.host.fail['check_ext4'] = change
        self.refused_unbootable('source_changed')

    def test_interrupted_write_starts_again(self):
        for step in ('attach', 'make_ext4', 'mount_card', 'attach_ro', 'check_ext4'):
            with self.subTest(step=step):
                self.host.fail = {step: KeyboardInterrupt()}
                self.refused_unbootable('internal_error')
        self.host.fail = {}
        self.assertEqual(self.run_tool(), '')
        self.assertNotEqual(self.head(512), bytes(512))

    def test_swap_at_final_readback_with_matching_sector(self):
        flush = card_import.drop_cache
        other = self.root / 'another-card'

        def swap(path):
            flush(path)
            if path == self.target and self.head(512)[510:] == b'\x55\xaa':
                other.write_bytes(self.head(512) + b'another farm')
                other.replace(path)

        with mock.patch.object(card_import, 'drop_cache', swap):
            self.assertEqual(self.run_tool(), 'internal_error')
        self.assertEqual(self.target.read_bytes()[512:], b'another farm')

    def test_damaged_final_sector_is_cleared(self):
        flush = card_import.drop_cache
        damaged = []

        def corrupt(path):
            flush(path)
            if path == self.target and self.head(512)[510:] == b'\x55\xaa':
                with path.open('r+b') as card:
                    card.write(bytes([self.head(1)[0] ^ 1]))
                damaged.append(path)

        with mock.patch.object(card_import, 'drop_cache', corrupt):
            self.refused_unbootable('write_verify_failed')
        self.assertEqual(damaged, [self.target])

    def test_read_back_difference(self):
        real, calls = card_import.write_back, []

        def broken(card, offset, chunks, expected=None):
            if card != self.target:
                return real(card, offset, chunks, expected)
            calls.append(offset)
            real(card, offset, chunks, expected)
            if len(calls) == self.bad:
                raise Refused('write_verify_failed', 'differs')
        for self.bad in (1, 2, 3):  # empty sector 0, image, final sector 0
            with self.subTest(write=self.bad), mock.patch.object(card_import, 'write_back', broken):
                calls.clear()
                self.refused_unbootable('write_verify_failed')

    def test_write_back_reads_the_card(self):
        card = write(self.root, 'small', bytes(8192))
        card_import.write_back(card, 512, [b'a' * 512, b'b' * 100])
        self.assertEqual(card.read_bytes()[512:1124], b'a' * 512 + b'b' * 100)
        damage = lambda path: path.write_bytes(bytes(8192))  # noqa: E731
        with mock.patch.object(card_import, 'drop_cache', damage), self.assertRaises(Refused) as caught:
            card_import.write_back(card, 512, [b'a' * 512])
        self.assertEqual(caught.exception.code, 'write_verify_failed')

    def test_data_must_fit(self):
        with mock.patch.object(card_import, 'FREE_SPACE', CARD_SIZE):
            self.refused_untouched('space_insufficient')
        self.host.fail['make_ext4'] = OSError(28, 'full')
        self.refused_unbootable('space_insufficient')

    def test_wrong_board(self):
        write(self.new_rom, '/etc/openwrt_release', "DISTRIB_TARGET='bcm27xx/bcm2711'\n")
        self.refused_untouched('internal_error')

    # ---- what the old card holds

    def test_wal_rows_are_in_the_copy(self):
        db = sqlite3.connect(self.farm)
        self.addCleanup(db.close)
        db.execute('PRAGMA journal_mode=WAL')
        db.execute("INSERT INTO device_data(value) VALUES ('only in the WAL')")
        db.commit()
        self.assertGreater(Path(f'{self.farm}-wal').stat().st_size, 0)
        self.assertEqual(self.run_tool(), '')
        copy = self.new_card / 'upper/data/db/farming.db'
        self.assertEqual(copy.read_bytes()[18:20], b'\x01\x01', 'not a DELETE-mode file')
        copied = sqlite3.connect(copy)
        self.addCleanup(copied.close)
        rows = copied.execute("SELECT COUNT(*) FROM device_data WHERE value='only in the WAL'").fetchone()
        self.assertEqual((rows[0], self.manifest()['rowCounts']['farm']['device_data']), (1, 5))

    def test_incomplete_copy(self):
        real = card_data.read_database

        def lossy(path, read):
            if read is card_data.table_facts:
                self.sql(path, "UPDATE device_data SET value=2 WHERE id=1") if 'farm' in str(path) else None
            return real(path, read)
        with mock.patch.object(card_data, 'read_database', lossy):
            self.refused_untouched('copy_incomplete')

    def test_source_release(self):
        self.edit('/etc/config/osi-server', "'0.9.0'", "'0.8.1'")
        self.refused_untouched('source_release_mismatch')
        self.edit('/etc/config/osi-server', "'0.8.1'", "'0.9.0'")
        flows = '/srv/node-red/payloads/one/flows.json'
        for old, new in (('"x"', '"y"'), (f'device_{EUI}', 'device_0016C001F1000002'), ('[', '{')):
            self.edit(flows, old, new)
            self.refused_untouched('source_release_mismatch')
            self.edit(flows, new, old)
        for change, back in (("DELETE FROM schema_migrations WHERE version=86", "INSERT INTO schema_migrations VALUES (86,'applied')"),
                             ("UPDATE schema_migrations SET status='repair_required' WHERE version=85", "")):
            self.sql(self.farm, change)
            self.refused_untouched('source_release_mismatch')
            self.sql(self.farm, back)

    def test_accepted_release_file(self):
        release = json.loads(Path(card_import.__file__).with_name('accepted-release.json').read_text())
        self.assertRegex(release['commit'], '^[0-9a-f]{40}$')
        self.assertRegex(release['flowsSha256'], '^[0-9a-f]{64}$')

    def test_saved_ids(self):
        self.edit('/srv/node-red/.chirpstack.env', IDS['PROFILE_KIWI'], IDS['PROFILE_LSN50'])
        self.refused_untouched('ids_missing')
        self.edit('/srv/node-red/.chirpstack.env', IDS['PROFILE_LSN50'], IDS['PROFILE_KIWI'])
        self.edit('/etc/config/osi-server', IDS['APP_SENSORS'], '')
        self.refused_untouched('ids_missing')

    def test_chirpstack_content(self):
        kiwi = IDS['PROFILE_KIWI']
        for change, back, code in (
            ("UPDATE application SET tenant_id='other' WHERE id='%s'" % LORA, f"UPDATE application SET tenant_id='{TENANT}'", 'tenant_mismatch'),
            ("UPDATE application SET tenant_id=''", f"UPDATE application SET tenant_id='{TENANT}'", 'tenant_mismatch'),
            ("INSERT INTO device_profile VALUES ('other',0,1,1,1)", "DELETE FROM device_profile WHERE id='other'", 'class_c_present'),
            ("INSERT INTO device_profile VALUES ('other',1,0,1,1)", "DELETE FROM device_profile WHERE id='other'", 'profile_unsafe'),
            (f"UPDATE device_profile SET flush_queue_on_activate=0 WHERE id='{kiwi}'", "UPDATE device_profile SET flush_queue_on_activate=1", 'profile_unsafe'),
            (f"UPDATE device_profile SET supports_otaa=0 WHERE id='{kiwi}'", "UPDATE device_profile SET supports_otaa=1", 'profile_unsafe'),
            ("INSERT INTO __diesel_schema_migrations VALUES ('20250605110620')", "DELETE FROM __diesel_schema_migrations WHERE version='20250605110620'", 'source_release_mismatch'),
            ("INSERT INTO device VALUES (x'01','a','no such profile','A')", 'DELETE FROM device', 'integrity_failed'),
        ):
            with self.subTest(change=change):
                self.sql(self.chirpstack, change)
                self.refused_untouched(code)
                self.sql(self.chirpstack, back)
        # A profile that no OSI device uses may lack OTAA.
        self.sql(self.chirpstack, "INSERT INTO device_profile VALUES ('other',0,0,0,0)")
        self.assertEqual(self.run_tool(), '')

    def test_loracloud_list_must_be_exact(self):
        self.sql(self.chirpstack, f"INSERT INTO application_integration VALUES ('{LORA}','LoraCloud'),('{LORA}','Http')")
        self.refused_untouched('loracloud_unacknowledged')
        self.extra = ['--ack-loracloud', LORA, '--ack-loracloud', IDS['APP_ACTUATORS']]
        self.refused_untouched('loracloud_unacknowledged')
        self.extra = ['--ack-loracloud', LORA]
        self.assertEqual(self.run_tool(), '')
        self.assertEqual(self.manifest()['loraCloudAcknowledged'], [LORA])

    def test_gateway_identity(self):
        for bad in ('', '0101010101010101', '001122FFFE00AABB'):
            self.edit('/etc/config/osi-server', f"device_eui '{EUI}'", f"device_eui '{bad}'")
            self.edit('/srv/node-red/payloads/one/flows.json', f'device_{EUI}', 'device_${DEVICE_EUI}')
            self.refused_untouched('eui_mismatch')
            self.edit('/etc/config/osi-server', f"device_eui '{bad}'", f"device_eui '{EUI}'")
            self.edit('/srv/node-red/payloads/one/flows.json', 'device_${DEVICE_EUI}', f'device_{EUI}')

    def test_missing_installation_row_is_null_for_check_copy(self):
        self.sql(self.farm, 'DELETE FROM installation_identity')
        self.assertEqual(self.run_tool(), '')  # the real check-copy decides whether the farm was ever linked
        self.assertIsNone(self.manifest()['installationUuid'])

    def test_board_fact(self):
        self.edit('/etc/config/system', 'chirpstack-00aabb', 'farm-gateway')
        self.assertEqual(self.run_tool(), '')
        self.assertEqual(self.manifest()['boardFact'], {'macSuffix': '00AABB', 'source': 'access_point'})
        self.edit('/etc/config/wireless', 'OSI-OS-00aabb', 'Farm')
        self.seed_target(b'')
        self.host.events.clear()
        self.refused_untouched('internal_error')
        self.extra = ['--board-mac', '00aabb']
        self.assertEqual(self.run_tool(), '')
        self.assertEqual(self.manifest()['boardFact'], {'macSuffix': '00AABB', 'source': 'operator'})

    def test_gps_is_switched_off_where_the_old_release_ignored_it(self):
        radio = ("config global\n\toption chipset 'sx1302'\n\nconfig sx1301\n\toption model '{0}'\n\toption gnss '1'\n\n"
                 "config sx1302\n\toption model '{0}'\n\toption gnss '{1}'\n\toption gateway_id 'ab'\n\tlist x '1'\n\tlist x '2'\n")
        for model, gnss, after in (
                ('dragino_pg1302', '1', '0'), ('seeed_wm1302', '1', '0'), ('waveshare_sx1302_lorawan_gateway_hat', '1', '0'),
                ('seeed_wm1302', '0', '0'), ('rak_2287', '1', '1')):      # GPS worked on a RAK2287 and goes on working
            with self.subTest(model=model, gnss=gnss):
                write(self.card, '/etc/config/chirpstack-concentratord', radio.format(model, gnss))
                self.seed_target(b'')
                self.assertEqual(self.run_tool(), '')
                new = (self.new_card / 'upper/etc/config/chirpstack-concentratord').read_text()
                self.assertEqual(card_data.parse_uci(new), card_data.parse_uci(radio.format(model, after)))
                self.assertEqual(new == radio.format(model, gnss), gnss == after)       # untouched means byte for byte
                self.assertEqual(f'GPS was set for {model}' in self.report, gnss != after)
        with self.subTest('two concentrators'):
            write(self.card, '/etc/config/chirpstack-concentratord', 2*radio.format('seeed_wm1302', '1'))
            self.seed_target(b'')
            self.assertEqual(self.run_tool(), '')
            new = (self.new_card / 'upper/etc/config/chirpstack-concentratord').read_text()
            self.assertEqual(card_data.parse_uci(new), card_data.parse_uci(2*radio.format('seeed_wm1302', '0')))
            self.assertEqual(self.report.count('GPS was set for seeed_wm1302'), 2)

    def test_all_api_secrets_removed(self):
        write(self.card, '/etc/config/chirpstack', "config api\n option secret first\nconfig api\n option secret second\n")
        self.assertEqual(self.run_tool(), '')
        self.assertNotIn('secret', (self.new_card / 'upper/etc/config/chirpstack').read_text())

    def test_duplicate_exception_key(self):
        self.extra = ['--valve-exceptions', write(self.root, 'exceptions.json', '[{"kind":"one","kind":"two"}]')]
        self.refused_untouched('internal_error')

    def test_radio_dangling(self):
        (self.card / 'data/db/radio.db').symlink_to('gone')
        self.refused_untouched('source_dirty')

    def test_missing_boot_word(self):
        unmount = self.host.unmount
        def lose(folder):
            if folder.name == 'boot':
                (folder / 'cmdline.txt').write_text('rootwait')
            unmount(folder)
        self.host.unmount = lose
        self.refused_untouched('write_verify_failed')

    def test_api_secret_is_left_out(self):
        write(self.card, '/etc/config/chirpstack', "config api\n\toption secret 'it'\\''s old'\n\toption other 'a b'\nconfig network\n\tlist enabled_regions 'eu868'\n")
        self.assertEqual(self.run_tool(), '')
        text = (self.new_card / 'upper/etc/config/chirpstack').read_text()
        self.assertNotIn('old', text)
        self.assertEqual([(s.kind, s.options, s.lists) for s in card_data.parse_uci(text)],
                         [('api', {'other': 'a b'}, {}), ('network', {}, {'enabled_regions': ['eu868']})])

    def test_optional_files(self):
        for path in ('srv/redis/dump.rdb', 'data/db/osi_auth_token_secret'):
            (self.card / path).unlink()
        write(self.card, '/data/journal-media/a/b.jpg', b'photo')
        self.database('/data/db/radio.db', 'CREATE TABLE r(a); INSERT INTO r VALUES (1);')
        self.assertEqual(self.run_tool(), '')
        paths = {f['path'] for f in self.manifest()['files']}
        self.assertLessEqual({'/data/journal-media/a/b.jpg', '/data/db/radio.db'}, paths)
        self.assertEqual(self.manifest()['rowCounts']['radio'], {'r': 1})
        self.assertIn('Everyone logs in again', self.report)
        self.assertIn('no dump.rdb', self.report)

    def test_tailscale_state(self):
        default, custom, state = '/etc/tailscale/tailscaled.state', '/srv/state/ts', self.new_card / 'upper/etc/tailscale/tailscaled.state'
        key = 'tskey-synthetic'
        config = f"config settings 'settings'\n\toption state_file '{custom}'\n\toption auth_key '{key}'\n"
        for name, files, expected in (
            ('default path', {default: 'state one'}, 'state one'),
            ('custom path', {'/etc/config/tailscale': config, custom: 'state two', default: 'stale'}, 'state two'),
            ('custom path without a state', {'/etc/config/tailscale': config, default: 'stale'}, None),
            ('empty state', {default: ''}, None),
            ('absent, with a key', {'/etc/tailscale/authkey': key}, None),
        ):
            with self.subTest(name):
                self.seed_target(b'')
                for path, content in files.items():
                    write(self.card, path, content)
                self.assertEqual(self.run_tool(), '')
                entries = {f['path']: f for f in self.manifest()['files']}
                self.assertEqual(default in entries, expected is not None)
                self.assertEqual(state.exists(), expected is not None)
                if expected:
                    self.assertEqual(state.read_text(), expected)
                    self.assertEqual(stat.S_IMODE(state.stat().st_mode), 0o600)
                    self.assertEqual(entries[default]['sha256'], hashlib.sha256(expected.encode()).hexdigest())
                    self.assertNotIn(expected, self.report)
                self.assertNotIn(key, self.report)
                for file in (self.new_card / 'upper').rglob('*'):
                    self.assertFalse(file.is_file() and key.encode() in file.read_bytes(), file)
                for path in files:
                    (self.card / path[1:]).unlink()

    def test_valve_exceptions_are_passed_on(self):
        entry = {'deviceEui': 'A840410000000001', 'kind': 'water_shut', 'recordedBy': 'A', 'approvedBy': 'B', 'recordedAt': '2026-12-23T10:00:00Z'}
        self.extra = ['--valve-exceptions', write(self.root, 'exceptions.json', json.dumps([entry]))]
        self.assertEqual(self.run_tool(), '')
        self.assertEqual(self.manifest()['valveExceptions'], [entry])

    def test_links_stay_inside_the_captured_card(self):
        outside = write(self.root, 'host-secret', 'host')
        tree = Tree(self.card)
        for target in (str(outside), '../../../../../../' + str(outside).lstrip('/')):
            link = self.card / 'data/db/osi_session_refresh_v1'
            link.symlink_to(target)
            self.assertIsNone(tree.file('/data/db/osi_session_refresh_v1'))
            link.unlink()
        write(self.card, '/etc/inside', 'inside')
        (self.card / 'data/up').symlink_to('../../../etc')
        self.assertEqual(tree.file('/data/up/inside').read_text(), 'inside')
        (self.card / 'loop').symlink_to('loop')
        with self.assertRaises(Refused):
            tree.resolve('/loop')

    # ---- settings

    def settings(self):
        pairs = card_data.network_settings(Tree(self.card), Tree(self.old_rom), Tree(self.new_rom))
        return card_data.format_settings(pairs).decode()

    def unsupported(self, path, old, new):
        with self.subTest(path=path, new=new):
            self.edit(path, old, new)
            with self.assertRaises(Refused) as caught:
                self.settings()
            self.assertEqual(caught.exception.code, 'network_unsupported')
            self.assertNotIn(SECRET, caught.exception.detail)
            self.edit(path, new, old)

    def test_settings_of_a_stock_access_point(self):
        self.assertEqual(self.settings(), f'''system.hostname=chirpstack-00aabb
system.timezone=CET-1CEST,M3.5.0,M10.5.0/3
system.zonename=Europe/Zurich
lan.proto=dhcp
wifi.role=access_point
wifi.ssid=OSI-OS-00aabb
wifi.encryption=psk2
wifi.key={SECRET}
wifi.country=CH
wifi.proto=static
wifi.address=192.168.0.1
wifi.prefix=24
wifi.dhcp_server=on
wifi.dhcp_start=100
wifi.dhcp_limit=150
wifi.dhcp_leasetime=12h
''')

    def test_settings_of_a_static_uplink_and_literal_password(self):
        self.edit('/etc/config/network', "	option proto 'dhcp'\n", "	option proto 'static'\n	list ipaddr '192.168.10.2/24'\n"
                  "	option gateway '192.168.10.1'\n	list dns '192.168.10.1'\n	list dns '192.168.10.3'\n")
        self.edit('/etc/config/dhcp', "	option interface 'lan'\n", "	option interface 'lan'\n	option ignore '1'\n")
        self.edit('/etc/config/wireless', f"'{SECRET}'", "'a=b '\\''c'\\'' $d #e'")
        text = self.settings()
        self.assertIn('lan.proto=static\nlan.address=192.168.10.2\nlan.prefix=24\nlan.gateway=192.168.10.1\n'
                      'lan.dns=192.168.10.1 192.168.10.3\nlan.dhcp_server=off\n', text)
        self.assertIn("wifi.key=a=b 'c' $d #e\n", text)

    def test_settings_without_wifi(self):
        self.edit('/etc/config/wireless', "	option channel '6'\n", "	option channel '6'\n	option disabled '1'\n")
        self.assertNotIn('wifi.', self.settings())
        (self.card / 'etc/config/wireless').unlink()
        self.assertNotIn('wifi.', self.settings())
        shutil.copy(self.old_rom / 'etc/config/firewall', self.card / 'etc/config/firewall')
        self.assertEqual(self.run_tool(), '')
        self.assertNotIn('wifi.', (self.new_card / 'upper/data/osi-import/settings').read_text())

    def client(self):
        self.edit('/etc/config/wireless', "mode 'ap'", "mode 'sta'")
        self.edit('/etc/config/network', "	option proto 'static'\n	option ipaddr '192.168.0.1'\n	option netmask '255.255.255.0'\n", "	option proto 'dhcp'\n")

    def test_wifi_client_in_the_zone_lan(self):
        self.client()
        text = self.settings()
        self.assertIn('wifi.role=client\n', text)
        self.assertTrue(text.endswith('wifi.proto=dhcp\n'), text)

    def test_wifi_client_in_another_zone(self):
        self.client()
        firewall = self.card / 'etc/config/firewall'
        wwan = "	list network 'wwan'\n"
        used = firewall.read_text()
        shipped = FIREWALL.replace("	list network 'wan'\n", "	list network 'wan'\n" + wwan)
        guest = FIREWALL + "\nconfig zone\n	option name 'guest'\n	list network 'wwan'\n	option input 'REJECT'\n"
        no_zone = FIREWALL
        both = used.replace("	list network 'wan'\n", "	list network 'wan'\n" + wwan)
        # wan first: the index of the trusted zone changes, its name does not.
        parts = used.split('config zone\n')
        reordered = parts[0] + 'config zone\n' + parts[2] + '\nconfig zone\n' + parts[1]
        renamed = used.replace("name 'lan'", "name 'home'")
        for name, text in {'wan': shipped, 'guest': guest, 'none': no_zone, 'both': both, 'reordered': reordered, 'renamed': renamed}.items():
            with self.subTest(zone=name):
                firewall.write_text(text)
                self.refused_untouched('network_unsupported')
        firewall.write_text(used)
        target = self.new_rom / 'etc/config/firewall'
        for text in (FIREWALL.replace("input 'ACCEPT'", "input 'REJECT'"), FIREWALL.replace("name 'lan'", "name 'home'")):
            with self.subTest(target=text[:0]):
                target.write_text(text)
                self.refused_untouched('network_unsupported')

    def test_network_dependencies_refuse(self):
        network, dhcp, wifi, firewall = (f'/etc/config/{n}' for n in ('network', 'dhcp', 'wireless', 'firewall'))
        stock = "config interface 'lan6'\n"
        for extra in ("config route\n\toption target '10.0.0.0/8'\n\n", "config interface 'wg0'\n\toption proto 'wireguard'\n\n",
                      "config interface 'wan'\n\toption proto 'pppoe'\n\n", "config interface 'modem'\n\toption proto 'qmi'\n\n",
                      "config bridge-vlan\n\toption vlan '5'\n\n", "config device\n\toption name 'eth0.5'\n\toption type '8021q'\n\n"):
            self.unsupported(network, stock, extra + stock)
        self.unsupported(network, "	option proto 'dhcp'\n", "	option proto 'dhcp'\n	option metric '5'\n")
        self.unsupported(network, "	option proto 'dhcp'\n", "	option proto 'dhcp'\n	list dns '192.0.2.1'\n")
        self.unsupported(network, "'255.255.255.0'", "'255.0.255.0'")
        self.unsupported(dhcp, "	option domain 'lan'\n", "	option domain 'lan'\n	list server '192.0.2.1'\n")
        self.unsupported(dhcp, "config dhcp 'lan'\n", "config host\n\toption ip '192.0.2.9'\n\nconfig dhcp 'lan'\n")
        self.unsupported(dhcp, "	option start '100'\n", "	option start '100'\n	list dhcp_option '3,192.0.2.1'\n")
        self.unsupported(wifi, "	option ssid", "	option hidden '1'\n	option ssid")
        self.unsupported(wifi, "'psk2'", "'wpa2'")
        self.unsupported(wifi, "network 'wwan'", "network 'lan'")
        self.unsupported(wifi, f"'{SECRET}'", "'short'")
        self.unsupported(wifi, f"'{SECRET}'", "'line one\nline two'")
        self.unsupported(wifi, "'OSI-OS-00aabb'", "'" + 'é' * 17 + "'")
        self.unsupported(wifi, "config wifi-iface 'default_radio0'\n", "config wifi-iface 'second'\n\toption device 'radio0'\n\nconfig wifi-iface 'default_radio0'\n")
        self.unsupported(firewall, "config defaults\n", "config rule\n\toption target 'ACCEPT'\n\nconfig defaults\n")
        self.unsupported('/etc/config/system', '0.openwrt', 'time.example')
        self.unsupported('/etc/nftables.d/10-custom.nft', '# stock', '# changed')
        write(self.card, '/etc/nftables.d/20-more.nft', 'x')
        with self.assertRaises(Refused):
            self.settings()

    def test_uci_reader(self):
        text = "package x\n# c\nconfig a\n\toption q \"x\\\"y\" # note\n\toption s 'it'\\''s'\n\toption e ''\n\tlist l un#c\n\tlist l 'b; c'\n"
        section, = card_data.parse_uci(text)
        self.assertEqual((section.options, section.lists), ({'q': 'x"y', 's': "it's", 'e': ''}, {'l': ['un', 'b; c']}))
        self.assertEqual(card_data.parse_uci(card_data.format_uci([section])), [section])
        for bad in ('option a b\n', 'config x\noption a b\noption a c\n', "config x\noption a 'b\n", 'config x\noption a\n',
                    'config x\nset a b\n', 'config\n', 'config x\noption a b\\', 'config x\noption a "b\\'):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                card_data.parse_uci(bad)

    def test_wrong_usage_prints_no_import_line(self):
        out = io.StringIO()
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as caught:
            card_import.main(['--source', 'relative'], self.host, out)
        self.assertEqual((caught.exception.code, out.getvalue()), (2, ''))


if __name__ == '__main__':
    unittest.main()
