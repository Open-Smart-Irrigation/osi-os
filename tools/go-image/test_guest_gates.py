"""Gates 2 and 3 against a stand-in guest that answers by the name of each step.

The good answers pass; every single wrong answer has to turn the gate red or
leave it unjudged. The test server is the real one, over HTTPS.
"""
import contextlib
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import itertools
import json
import os
import re
import shlex
import socket
import ssl
import struct
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path
from unittest import mock

import cable_sender
import capture
import check_card_sizes
import cloud_server
import gate2_fresh_boot as gate2
import gate3_outbound_and_link as gate3
import gatelib

EUI = '0016C001F1000001'
UUID = '11111111-1111-4111-8111-111111111111'
ZONE = '22222222-2222-4222-8222-222222222222'
PAGE = '200\n<!doctype html><html>'
TIME = '0.openwrt.pool.ntp.org 1.openwrt.pool.ntp.org 203.0.113.5'

GOOD2 = {
    'growth ended': '', 'growth state': '/etc/osi-rootfs-grow.partitioned',
    'api up': '', 'seed head': '86', 'database head': '86', 'integrity': 'ok',
    'login page port 1880': PAGE, 'login page nginx': PAGE, 'port 80': '302',
    'me without login': '401', 'storage': f'{16 << 21} {1 << 20} {(16 << 21) - (1 << 20)} {15 << 20}',
    'bootstrap log': 'blank installation recorded\nprovision_fresh did not complete; will retry next boot, '
                     'earlier state left as it is',
    'device before provisioning': '502\n{"message":"ChirpStack provisioning failed"}',
    'spi device': '/dev/spidev0.0', 'configure radio': '', 'identity settled': '',
    'wait after radio': '',
    'provisioned': (1, ''), 'provisioned after radio': (1, ''), 'provisioned now': (1, ''),
    'provisioned at the end': '', 'reboot button': '200',
    'chirpstack rows': '1 3 10 1 ', 'gateway eui': EUI, 'chirpstack gateway': EUI,
    'profile region': 'EU868',
}
IDS = {name: f'{n:08x}-1111-4111-8111-111111111111' for n, name in enumerate(gate2.IDS, 1)}
for _name in gate2.IDS:
    GOOD2[f'uci {_name}'] = GOOD2[f'env {_name}'] = IDS[_name]
GOOD2['chirpstack ids'] = '\n'.join(f'{table}/{row}={IDS[name].replace("-", "")}'
                                    for name, (table, row) in gate2.IDS.items())
VIEW = "200\ninstantiateView('%s')"
NO_PAGE = "404\nNo page is registered at '/admin/system/flash'"


def menu_data(**entries):
    """LuCI's menu with these pages below admin/system: name -> satisfied."""
    pages = {name: {'satisfied': on, 'title': name, 'action': {'type': 'view', 'path': f'system/{name}'}}
             for name, on in entries.items()}
    return json.dumps({'children': {'admin': {'satisfied': True, 'children': {
        'system': {'satisfied': True, 'action': {'type': 'firstchild'}, 'children': pages}}}}})


GOOD2 |= {'luci login': '302\ncookie', 'no flash file': '', 'luci reboot page': VIEW % 'system/reboot',
          'luci flash page': NO_PAGE, 'luci menu': menu_data(reboot=True, flash=False),
          'luci calls': '200 1\n404 0', 'luci radio page': f'200\nGateway ID: {EUI.lower()}', 'luci logout': ''}
RULES = """chain input {
iif "lo" accept
iifname "tailscale0" accept
ct state vmap { established : accept, related : accept }
iifname "eth0" jump input_lan
}
chain input_lan {
ip6 saddr != { fc00::/7, fe80::/10 } meta l4proto tcp reject with tcp reset
jump accept_from_lan
}"""
CLIENTS = ['chirpstack', 'chirpstack', 'chirpstack-mqtt-forwarder', 'osi-edge']


GOOD2 |= {'broker addresses': '127.0.0.1 200 accepted\n192.0.2.15 200 Error: Connection refused\n'
                              'fd00::1 200 Error: Connection refused',
          'cable addresses': '02:00:00:00:00:15', 'cable addresses away': '', 'firewall check': 'Ruleset passes nftables check.',
          'firewall rules': RULES, 'broker clients': '\n'.join(CLIENTS), 'redis again': '4321 6 yes'}


def sent_body(script):
    """The JSON a gate's request carries, as the guest's shell would hand it over."""
    return json.loads(shlex.split(re.search(r"printf '%s' (.*) >/tmp/osi-gate-body$", script, re.M).group(1))[0])


def sent_sql(script):
    return shlex.split(script.partition('\n')[2])[-1]


class Accounts:
    """Registration and login as osi-edge does them: with the names and passwords the gate sends."""

    def __init__(self):
        self.passwords, self.token = {}, False
        self.answers = {'accounts': lambda _: str(len(self.passwords)), 'first account': self.register,
                        'second account': self.register, 'account rows': lambda _: f'{len(self.passwords)}/1',
                        'wrong password': self.login, 'login': self.login, 'me': lambda _: '200' if self.token else '401'}

    def register(self, script):
        body = sent_body(script)
        if self.passwords:
            return '403\n{}'
        self.passwords[body['username']] = body['password']
        return '201\n{"success":true}'

    def login(self, script):
        body = sent_body(script)
        good = self.passwords.get(body['username']) == body['password']
        self.token |= good
        return ('200\n' if good else '401\n') + ('kept' if good and '/tmp/osi-gate-token; [' in script else '')


def clock(module, *readings):
    """The host clock of one gate, read exactly as often as there are readings."""
    return mock.patch.object(module, 'time', mock.Mock(**{'monotonic.side_effect': readings}))


class StandInGuest:
    """Answers command() by the step's name; a restart can change the answers."""
    API_WAIT_SECONDS = 1

    def __init__(self, answers, work, after_restart=None):
        self.answers, self.work, self.after = dict(answers), Path(work), after_restart
        self.boots, self.scripts, self.radio = 1, [], None

    cable = {}      # sender -> answer, where it differs from the one the image has to give

    def from_the_cable(self, mac, cases):
        return {(source, port): self.cable.get(source, 'refused' if source == gate2.PUBLIC[1] else 'accepted')
                for source, _, port in cases}

    def command(self, script, timeout=90):
        label = script.partition('\n')[0].removeprefix('# gate:')
        self.scripts.append((label, script))
        answer = self.answers[label]
        if callable(answer):
            answer = answer(script)
        return answer if isinstance(answer, tuple) else (0, answer.strip())

    def send(self, data):
        pass

    def wait_for_reboot(self):
        pass

    def stop(self):
        pass

    def require_restart(self):
        pass

    def start(self):
        self.boots += 1
        if self.after:
            self.after(self)

    def net_capture(self, boot=None):
        return self.work/f'net-{boot or self.boots}.pcap'


class Case(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(dir=Path.cwd())
        self.addCleanup(folder.cleanup)
        self.dir, self.runs = Path(folder.name), 0
        (self.dir/'image').write_bytes(b'image')
        with (self.dir/'sd.img').open('wb') as card:
            card.truncate(16 << 30)

    def gate(self, body):
        self.runs += 1
        gate = gatelib.Gate('test', gatelib.BOARDS['pi5'], self.dir/'image', self.dir/f'out{self.runs}')
        with contextlib.redirect_stdout(io.StringIO()):
            gate.run(body)
        self.result = json.loads((gate.out/'result.json').read_text())
        self.red = [c['name'] for c in self.result['checks'] if not c['ok']]
        self.open = [u['name'] + ': ' + u['reason'] for u in self.result['not_judged']]
        return gate


class Cable(unittest.TestCase):
    """The frames of the sender on the cable, and what it reads from the guest's."""
    GUEST = bytes.fromhex('020000000015')

    def test_frames(self):
        for ours, theirs in (gate2.PUBLIC, gate2.PRIVATE, gate2.IPV4):
            me, guest = cable_sender.ipaddress.ip_address(theirs), cable_sender.ipaddress.ip_address(ours)
            start = 54 if me.version == 6 else 34
            with self.subTest(theirs):
                sent = cable_sender.connect(self.GUEST, me, guest, 22, 50000)
                self.assertEqual((sent[:6], sent[6:12]), (self.GUEST, cable_sender.MAC))
                # A sum over data with its own checksum in it is zero.
                self.assertEqual(cable_sender.checksum(me, guest, 6, sent[start:start + 20]), 0)
                if me.version == 4:
                    self.assertEqual(cable_sender.header_sum(sent[14:34]), 0)
                else:
                    asked = cable_sender.hello(self.GUEST, me, guest)
                    group = cable_sender.ipaddress.ip_address(asked[38:54])
                    self.assertEqual((asked[:6].hex(), str(group)), ('3333ff000015', 'ff02::1:ff00:15'))
                    self.assertEqual((asked[21], cable_sender.checksum(me, group, 58, asked[54:86])), (255, 0))
                for flags, said in ((0x12, 'accepted'), (0x14, 'refused'), (0x04, 'refused'), (0x10, None), (0x02, None)):
                    back = cable_sender.connect(cable_sender.MAC, guest, me, 50000, 22, flags)
                    self.assertEqual(cable_sender.answer(back, me, guest, 22, 50000), said)
                back = cable_sender.connect(cable_sender.MAC, guest, me, 50000, 22, 0x12)
                self.assertIsNone(cable_sender.answer(back, me, guest, 1880, 50000))
                self.assertIsNone(cable_sender.answer(sent, me, guest, 22, 50000))
                self.assertIsNone(cable_sender.answer(back[:40], me, guest, 22, 50000))


class Restart(Case):
    """What ends a boot, with the launcher's own class and a program in place of QEMU."""

    def end(self, script, judge, cut=False, board='pi5'):
        guest = gatelib.BOARDS[board].guest()
        vm = guest.__new__(guest)
        vm.receipts = vm.work = Path(tempfile.mkdtemp(dir=self.dir))
        vm.private, vm.boots, vm.radio, vm.bridge, vm.buf = False, 1, None, None, b''
        vm.side_processes = []      # of the Pi 4 launcher
        vm.start = mock.Mock()
        vm.process = subprocess.Popen(['sh', '-c', script], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        if cut == 'late':
            vm.process.wait(10)
        judge(vm)
        return vm

    def test_only_a_restart_of_the_guest_starts_the_next_boot(self):
        for board in gatelib.BOARDS:
            # The line comes while the launcher waits, as from a guest that has been told to restart.
            self.end('sleep 0.3; echo "[ 9.1] reboot: Restarting system"; sleep 0.3', gatelib.restarted,
                     board=board).start.assert_called_once_with()
        for board, (name, script) in itertools.product(gatelib.BOARDS, (('the emulator crashed', 'echo "[ 9.1] reboot: Restarting system"; kill -SEGV $$'),
                             ('the emulator gave up', 'exit 1'), ('no line of the kernel', 'exit 0'),
                             ('the guest switched itself off', 'echo "[ 9.1] reboot: Power down"'))):
            with self.subTest(name, board=board), self.assertRaisesRegex(
                    RuntimeError, 'expected QEMU exit 0|missing guest restart|QEMU exited with status'):
                self.end(script, gatelib.restarted, board=board)

    def test_a_cut_needs_a_running_emulator(self):
        import gate7_power_cut
        cut = lambda vm: gate7_power_cut.Bench.cut(mock.Mock(vm=vm))    # noqa: E731
        self.end('exec sleep 30', cut, cut=True)
        for script in ('exit 0', 'kill -SEGV $$', 'kill -KILL $$'):     # the last one is what the host does when memory runs out
            with self.subTest(script), self.assertRaisesRegex(RuntimeError, 'ended before the cut'):
                self.end(script, cut, cut='late')


class SystemLog(Case):
    def stop(self, logs, squashfs=b'hsqs', with_gate=True):
        """Stop a guest whose card has these logs; the names kept, the card must be gone."""
        self.runs += 1
        work = self.dir/f'guest{self.runs}'
        work.mkdir()
        root, used = 1 << 20, 100_000
        card = bytearray(4 << 20)
        card[446 + 16 + 8:446 + 16 + 12] = (root // 512).to_bytes(4, 'little')
        card[root:root + 48] = squashfs.ljust(40, b'\0') + used.to_bytes(8, 'little')
        (work/'sd.img').write_bytes(card)
        overlay = root + 131072  # 100,000 bytes end in the second 64 KiB
        subprocess.run(['mke2fs', '-q', '-F', '-t', 'ext4', '-E', f'offset={overlay}', work/'sd.img', '2M'], check=True)
        commands = ['mkdir /upper', 'mkdir /upper/data', 'mkdir /upper/data/log']
        for name, text in logs.items():
            (work/'source').write_text(text)
            subprocess.run(['debugfs', '-w', '-f', '-', f'{work}/sd.img?offset={overlay}'], check=True, capture_output=True,
                           input='\n'.join(commands + [f'write {work}/source /upper/data/log/{name}']).encode())
            commands = []
            (work/'source').unlink()
        vm = mock.Mock(work=work)
        self.gate(lambda gate: (gate.check('x', True), gatelib.stop_guest(vm, gate if with_gate else None)))
        vm.stop.assert_called_once_with()
        self.assertFalse((work/'sd.img').exists())
        return {p.name: p.read_text() for p in work.iterdir()}

    def test_both_files_are_kept(self):
        logs = {'osi-system.log.old': 'older\n', 'osi-system.log': 'frame received\n' * 9000}
        self.assertEqual(self.stop(logs), logs)
        self.assertEqual((self.result['exit'], self.open), (0, []))

    def test_control_a_run_without_its_log_is_not_judged(self):
        for logs, squashfs, why in (({}, b'hsqs', 'not on the card'), ({'osi-system.log': ''}, b'hsqs', 'not on the card'),
                                    ({'osi-system.log.old': 'older\n'}, b'hsqs', 'not on the card'),
                                    ({'osi-system.log': 'x\n'}, b'none', 'no squashfs')):
            with self.subTest(logs=logs, squashfs=squashfs):
                self.stop(logs, squashfs)
                self.assertEqual(self.result['exit'], 2)
                self.assertIn(why, self.open[0])

    def test_other_guests_may_have_none(self):
        self.stop({}, with_gate=False)
        self.assertEqual((self.result['exit'], self.open), (0, []))


class Gate2(Case):
    def run2(self, grew=True, restarts_needed=1, send=None, **changes):
        def booted(vm):
            if vm.boots > restarts_needed:
                vm.answers['provisioned now'] = ''
                vm.answers['bootstrap log'] = 'provisioning complete'
            vm.answers.update({k[6:]: v for k, v in changes.items() if k.startswith('after:')})
        answers = GOOD2 | Accounts().answers | {k: v for k, v in changes.items() if not k.startswith('after:')}
        self.vm = StandInGuest(answers, self.dir, booted)
        self.vm.boots = 1
        return self.gate(lambda g: gate2.judge(g, self.vm, first_boot=lambda vm: grew,
                                               send=send or (lambda g, *_: g.check('uplink', True))))

    def test_good_guest_passes(self):
        with clock(gate2, 100, 123.4):
            self.run2()
        self.assertEqual((self.result['exit'], self.red, self.open), (0, [], []))
        facts = self.result['facts']
        self.assertEqual(facts['restarts after the radio was switched on'], 1)
        self.assertEqual(facts['end of the storage growth after the console answers'], '23 s')
        self.assertEqual(len(facts['"will retry next boot" lines']), 1)
        self.assertEqual(facts['storage in bytes']['card'], 16 << 30)
        self.assertEqual(self.result['findings'], [])

    def test_every_wrong_answer_is_red(self):
        wrong = {
            'growth state': ('/etc/osi-rootfs-grow-needs-resize', 'storage growth'),
            'api up': ((1, ''), 'dashboard server answers'),
            'provisioned': ('', 'not provisioned without a radio'),
            'database head': ('85', 'version of the image'),
            'integrity': ('row 1 missing', 'intact'),
            'accounts': ('1', 'without an account'),
            'login page port 1880': ('404\n', 'opens through port 1880'),
            'login page nginx': ('403\n<html>forbidden', 'opens through nginx'),
            'me without login': ('502', 'login refusal'),
            'second account': ('201\n{}', 'second registration'),
            'account rows': ('2/2', 'exactly one account'),
            'wrong password': ('200\n{}', 'wrong password'),
            'login': ('200\n', 'log in through nginx'),
            'me': ('401', 'accepted by the API'),
            'identity settled': ((1, ''), 'its identity'),
            'reboot button': ('403', 'restarts the gateway'),
            'provisioned at the end': ((1, ''), 'exactly one restart'),
            'chirpstack rows': ('1 3 9 1', 'ten profiles'),
            'chirpstack gateway': ('0016C001F1000002', 'this gateway'),
            'uci profile_kiwi': ('', 'thirteen ChirpStack ids'),
            'uci profile_strega_gen2': ('', 'thirteen ChirpStack ids'),
            'env profile_uc512': ('', 'thirteen ChirpStack ids'),
            'env app_sensors': (UUID, 'thirteen ChirpStack ids'),
            'luci flash page': (VIEW % 'system/flash', 'does not serve the page'),
            'luci menu': (menu_data(reboot=True, flash=True), 'does not offer that page'),
            'luci calls': ('200 1\n200 1', 'does not serve /ubus'),
            'broker addresses': ('127.0.0.1 200 accepted\n192.0.2.15 200 accepted\nfd00::1 200 Error: Connection refused',
                                 'refuses every other address'),
            'firewall rules': (RULES.replace('iifname "tailscale0" accept\n', ''), 'Tailscale is accepted before'),
            'firewall check': ('The rendered ruleset contains errors', "the image's own nft takes the rules"),
            'redis again': ('none 40 yes', 'Redis is started again'),
            'chirpstack ids': (GOOD2['chirpstack ids'].replace('LoRain=', 'LoRain 2='), 'thirteen ChirpStack ids'),
        }
        for label, (answer, name) in wrong.items():
            with self.subTest(label):
                self.run2(**{label: answer})
                self.assertEqual(self.result['exit'], 1)
                self.assertEqual(len(self.red), 1, self.red)
                self.assertIn(name, self.red[0])
        checks = len(self.result['checks'])
        self.run2(**{'luci flash page': VIEW % 'system/flash'})
        self.assertEqual(len(self.result['checks']), checks)  # the page does not stop the gate
        self.run2(grew=False)
        self.assertEqual(self.result['exit'], 1)
        self.run2(**{'first account': '500\n{}'})
        self.assertIn('the first account can be created before provisioning', self.red)

    def test_the_broker_on_each_address(self):
        red, refused = 'the broker refuses every other address', 'Error: Connection refused'
        for answer, reds, opened in (
                (f'127.0.0.1 200 {refused}\n192.0.2.15 200 {refused}', ['the broker accepts local clients'], 0),
                (f'127.0.0.1 200 accepted\n192.0.2.15 200 {refused}\nfd00::1 200 accepted', [red], 0),
                ('127.0.0.1 200 accepted', [], 1),                                    # no other address to ask
                (f'127.0.0.1 200 accepted\n192.0.2.15 000 {refused}', [], 1),         # nobody answers there at all
                ('127.0.0.1 200 accepted\n192.0.2.15 200 Error: Lookup error.', [], 1)):
            with self.subTest(answer):
                self.run2(**{'broker addresses': answer})
                self.assertEqual((self.red, len(self.open)), (reds, opened), self.open)
                self.assertNotEqual(self.result['exit'], 0)

    def test_each_sender_on_the_cable(self):
        refused, accepted = ('new IPv6 connections from public addresses are refused',
                             'private IPv6 and IPv4 senders are accepted')
        public, private, ipv4 = gate2.PUBLIC[1], gate2.PRIVATE[1], gate2.IPV4[1]
        for cable, reds, opened in (({public: 'accepted'}, [refused], 0), ({private: 'refused'}, [accepted], 0),
                                    ({ipv4: 'refused'}, [accepted], 0), ({public: None}, [], 1), ({private: None}, [], 1),
                                    ({private: None, ipv4: 'refused'}, [accepted], 0)):
            with self.subTest(cable), mock.patch.object(StandInGuest, 'cable', cable):
                self.run2()
                self.assertEqual((self.red, len(self.open)), (reds, opened), self.open)
                self.assertNotEqual(self.result['exit'], 0)
        for answer in ((1, 'RTNETLINK answers: Permission denied'), ''):
            self.run2(**{'cable addresses': answer})
            self.assertEqual((self.result['exit'], self.red, len(self.open)), (2, [], 2))

    def test_rules_in_another_order(self):
        lines = RULES.split('\n')
        lines.insert(5, lines.pop(2))
        self.run2(**{'firewall rules': '\n'.join(lines)})
        self.assertEqual(self.red, ['Tailscale is accepted before the rules of the zone lan'])

    def test_every_client_has_to_be_connected(self):
        for name in sorted(set(CLIENTS)):
            rest = list(CLIENTS)
            rest.remove(name)
            for answer in ('\n'.join(rest), ''):
                with self.subTest(name, answer=answer), mock.patch.object(gate2.gatelib, 'poll', lambda test, *_: test()):
                    self.run2(**{'broker clients': answer})
                    self.assertEqual(self.red, ['every client of the broker is connected'])

    def test_redis_that_was_not_there_is_not_judged(self):
        for answer in ('no Redis to stop', ''):
            self.run2(**{'redis again': answer})
            self.assertEqual((self.result['exit'], self.red, len(self.open)), (2, [], 1))

    def test_the_growth_is_judged_when_it_has_ended(self):
        early = {'growth state': '/etc/osi-rootfs-grow-needs-resize'}
        self.run2(**early, **{'growth ended': lambda _: self.vm.answers.update({'growth state': GOOD2['growth state']}) or ''})
        self.assertEqual(self.result['exit'], 0, self.result)
        self.run2(**early, **{'growth ended': (1, '')})     # it never ends
        self.assertEqual(self.red, ['the storage growth restarts the gateway once and finishes'])

    def test_the_ids_have_to_be_the_right_ones(self):
        self.assertEqual(len(gate2.IDS), 13)
        # All alike, and two exchanged: every single one looks like an id and equals its copy.
        alike = {f'{where} {name}': UUID for name in gate2.IDS for where in ('uci', 'env')}
        swapped = {f'{where} {a}': IDS[b] for a, b in (('profile_kiwi', 'profile_lorain'), ('profile_lorain', 'profile_kiwi'))
                   for where in ('uci', 'env')}
        for change in (alike, swapped):
            self.run2(**change)
            self.assertEqual((self.result['exit'], len(self.red)), (1, 1))
            self.assertIn('thirteen ChirpStack ids', self.red[0])

    def test_the_ids_are_those_of_the_program(self):
        source = (gatelib.REPO/'edge/go/internal/provision/fresh_catalog.go').read_text()
        keys = re.findall(r'freshUCIPrefix \+ "chirpstack_(\w+)"', source)
        rows = re.findall(r'^\t\{"\w+", "(OSI [^"]+)", ', source, re.M)
        self.assertEqual([(k, row) for k, (_, row) in gate2.IDS.items()], list(zip(keys, rows, strict=True)))

    def test_storage_has_to_fill_the_card(self):
        disk, start = 16 << 21, 1 << 20
        for name, values, wrong in (
                ('only a marker', (disk, start, disk - start, 16000), 'writable file system'),
                ('not grown to the end of the partition', (disk, start, disk - start, 12 << 20), 'writable file system'),
                ('partition not grown', (disk, start, 12 << 21, 11 << 20), 'root partition ends'),
                ('guest sees a smaller card', (disk // 2, start, disk // 2 - start, 7 << 20), 'root partition ends')):
            with self.subTest(name):
                self.run2(storage=' '.join(map(str, values)))
                self.assertEqual((self.result['exit'], len(self.red)), (1, 1), self.red)
                self.assertIn(wrong, self.red[0])
        self.run2(storage='0')
        self.assertEqual(self.result['exit'], 2)

    def test_one_restart_and_no_other_number(self):
        name = 'exactly one restart after the radio is switched on completes the provisioning'
        for needed, restarts in ((2, 2), (99, gate2.MAX_RESTARTS)):
            self.run2(restarts_needed=needed)
            self.assertEqual((self.result['exit'], self.red, self.vm.boots), (1, [name], 1 + restarts))
        # Provisioned without a restart: the card sheet's restart would be wrong.
        self.run2(**{'provisioned now': '', 'bootstrap log': 'provisioning complete'})
        self.assertEqual((self.result['exit'], self.red), (1, [name]))

    def test_missing_spi_device_is_red_and_no_module_is_loaded(self):
        self.run2(**{'spi device': (1, '')})
        self.assertEqual((self.result['exit'], self.red),
                         (1, ['the boot leaves /dev/spidev0.0 for the radio board']))
        self.assertEqual(self.result['deviations'], [])
        self.assertNotIn('modprobe', json.dumps(self.vm.scripts))

    def test_secrets_stay_out_of_the_result(self):
        with mock.patch.object(gate2.secrets, 'token_urlsafe', return_value='SECRET-PASSWORD'):
            gate = self.run2()
        self.assertIn('SECRET-PASSWORD', json.dumps(self.vm.scripts))
        for path in gate.out.rglob('*'):
            if path.is_file():
                self.assertNotIn(b'SECRET', path.read_bytes())

    # ---- the page that flashes or resets the gateway

    def luci(self, **options):
        with Luci(self.dir, **options) as luci:
            self.gate(lambda g: gate2.luci_pages(g, luci.shell))
            self.assertEqual([p.name for p in luci.folder.glob('osi-gate*')], [])
        self.assertNotIn('SESSION', json.dumps(self.result) + ''.join(luci.shell.outputs))
        return self.result['exit'], len(self.red), len(self.open)

    def test_the_flash_page_is_gone(self):
        self.assertEqual(self.luci(), (0, 0, 0), self.result)
        self.assertEqual(len(self.result['checks']), 3)

    def test_an_open_ubus_address_is_red(self):
        self.assertEqual(self.luci(calls=('admin/ubus', 'ubus')), (1, 1, 0))
        self.assertEqual(self.red, ['nginx does not serve /ubus'])
        # A gateway that answers no such request anywhere has not shown that the address is closed.
        self.assertEqual(self.luci(calls=()), (2, 0, 1))
        self.run2(**{'luci calls': '200 1\n000 0'})
        self.assertEqual((self.result['exit'], self.red), (2, []))

    def test_without_the_new_file_the_flash_page_is_red(self):
        self.assertEqual(self.luci(hidden=False), (1, 2, 0))
        for check in self.result['checks'][:2]:
            self.assertIn(f'the image has no {gate2.NO_FLASH}', check['detail'])
        # The file is there, but a later one shows the page again, or another entry leads to it.
        again = {'admin/system/flash': {'depends': {}}}
        self.assertEqual(self.luci(extra=again), (1, 2, 0))
        self.assertNotIn('the image has no', json.dumps(self.result))
        other = {'admin/system/firmware': {'title': 'F', 'action': {'type': 'view', 'path': 'system/flash'}, 'depends': {}}}
        self.assertEqual(self.luci(extra=other), (1, 1, 0))
        self.assertIn('admin/system/firmware', self.result['checks'][1]['detail'])

    def test_the_gateway_id_at_the_bottom(self):
        name = 'the radio page shows the ID of this gateway at the bottom'
        late = iter(['200\nGateway ID: Could not read Gateway ID', GOOD2['luci radio page']])
        with mock.patch.object(gatelib.time, 'sleep'):
            self.run2(**{'luci radio page': lambda _: next(late)})
            self.assertEqual(self.result['exit'], 0, self.result)
        with mock.patch.object(gatelib, 'poll', lambda test, *_: test()):
            # No answer of the radio service, another gateway's ID, a page without the line, no page.
            for answer in ('200\nGateway ID: Could not read Gateway ID', '200\nGateway ID: 0016c001f1000002',
                           '200\n', '404\n', '403\n'):
                with self.subTest(answer):
                    self.run2(**{'luci radio page': answer})
                    self.assertEqual((self.result['exit'], self.red), (1, [name]))
            self.run2(**{'luci radio page': '000\n'})
            self.assertEqual((self.result['exit'], self.red), (2, []))

    def test_the_line_comes_from_the_footer_alone(self):
        footer = (gatelib.REPO/'feeds/chirpstack-openwrt-feed/theme/luci-theme-argon/luasrc/view/themes/argon/footer.htm').read_text()
        footer = footer[footer.index('<footer'):].replace('<%=gateway_id%>', EUI.lower() + '\n')
        for text, code in ((footer, 0), (footer.replace('Gateway ID', 'ID'), 1),
                           (f'<label>Gateway ID: {EUI.lower()}</label>\n' + footer.replace('Gateway ID', 'ID'), 1),
                           (footer.replace(gate2.FOOTER_TAG, '<footer class="mobile-hide" style="display:none">'), 1),
                           (f'<!--\n{footer}\n-->', 1), (footer.replace('Gateway ID', '<!-- Gateway ID').replace(' /\n', ' -->\n', 1), 1),
                           (f'<!-- a comment -->\n{footer}', 0)):
            shipped = {'admin/chirpstack/concentratord/slot1': {
                'action': {'type': 'view', 'path': 'chirpstack/concentratord'}, 'depends': {}}}
            with self.subTest(code=code), Luci(self.dir, extra=shipped, footer=text) as luci, \
                    mock.patch.object(gatelib, 'poll', lambda test, *_: test()), \
                    mock.patch.object(gate2, 'must', return_value=EUI):
                self.gate(lambda g: gate2.gateway_id_on_page(g, luci.shell))
                self.assertEqual([p.name for p in luci.folder.glob('osi-gate*')], [])
                self.assertNotIn('SESSION', json.dumps(self.result) + ''.join(luci.shell.outputs))
                self.assertEqual(self.result['exit'], code, self.result)

    def test_the_login_to_luci_never_stays(self):
        """Not after an error, and a removal that fails is no pass."""
        name = 'the LuCI login of the gate is removed'
        for look in (gate2.gateway_id_on_page, gate2.luci_pages):
            with self.subTest(look.__name__), Luci(self.dir) as luci, mock.patch.object(gate2, 'must', return_value=EUI):
                real = gate2.ask

                def broken(vm, label, *a):
                    if label in ('luci radio page', 'no flash file'):
                        raise gatelib.NotJudged('the console broke')
                    return real(vm, label, *a)
                with mock.patch.object(gate2, 'ask', broken):
                    self.gate(lambda g: look(g, luci.shell))
                self.assertEqual([p.name for p in luci.folder.glob('osi-gate*')], [])
                self.assertEqual(self.result['exit'], 2)
                self.assertIn('the console broke', json.dumps(self.result))

                def dead(vm, label, *a):
                    if label == 'luci logout':
                        raise RuntimeError('no console for the logout')
                    return broken(vm, label, *a)
                with mock.patch.object(gate2, 'ask', dead):     # a removal that raises does not hide the first error
                    self.gate(lambda g: look(g, luci.shell))
                self.assertEqual([o for o in self.open if 'gate stopped' in o], ['gate stopped: the console broke'])
                self.assertIn(f'{name}: no console for the logout', self.open)
        self.run2(**{'luci logout': (1, '')})
        self.assertEqual((self.result['exit'], self.red), (2, []))
        self.assertEqual({o.partition(':')[0] for o in self.open}, {name})

    def test_a_menu_entry_without_satisfied_is_present(self):
        menu = json.loads(menu_data(reboot=True, flash=True))
        pages = menu['children']['admin']['children']['system']['children']
        del pages['flash']['satisfied']
        self.run2(**{'luci menu': json.dumps(menu)})
        self.assertEqual((self.result['exit'], len(self.red)), (1, 1), self.result)
        self.assertIn('does not offer that page', self.red[0])

    def test_a_failed_login_is_no_hidden_page(self):
        for hidden in (True, False):
            # Another password, a login that keeps no session, and one whose session ends at once.
            for change in ({'password': 'set'}, {'cookie': False}, {'expired': True}):
                with self.subTest(change, hidden=hidden):
                    self.assertEqual(self.luci(hidden=hidden, **change), (2, 0, 3), self.result)
        # A login that may not see the reboot page may not see the flash page either.
        self.assertEqual(self.luci(groups=['luci-base']), (2, 0, 2))

    def test_unclear_answers_of_luci_are_not_judged(self):
        for label, answer in (('luci flash page', '403\n'), ('luci flash page', '500\n'), ('luci flash page', '000\n'),
                              ('luci flash page', '404\n'), ('luci reboot page', '404\n'), ('luci login', '000\n'),
                              ('luci login', '403\ncookie'), ('luci menu', ''), ('luci menu', '[]'),
                              ('luci menu', menu_data(flash=False))):
            with self.subTest(label, answer=answer):
                self.run2(**{label: answer})
                self.assertEqual((self.result['exit'], self.red), (2, []))
        # 200 without a view that is known is a page all the same.
        self.run2(**{'luci flash page': '200\n'})
        self.assertEqual(self.result['exit'], 1)

    # ---- the uplink

    def uplink(self, override=True, region='US915', answer='tx', rx=5000000, window='', key=None, **changes):
        """The radio's far side is a small network server: it has the key the gate gave the dashboard."""
        import lorawan  # on the path since gatelib gave the board's launcher
        import radio_suite
        case, eui = self, bytes.fromhex(gate2.SENSOR)
        case.stored, case.steps = [], []        # counters of the frames that arrived; what the gate did, in order

        class Air:
            def __init__(self, _):
                self.last_stamp, self.reply, self.expected = None, None, {}

            def begin_case(self):
                pass

            def send(self, frame, channel):
                case.channel, self.last_stamp = channel, 32 * 700000000
                known = bytes.fromhex(key or case.key)
                if frame[:1] == b'\0':
                    server = lorawan.LoRaWAN10(bytes(8), eui, known, devnonce=int.from_bytes(frame[17:19], 'little'))
                    case.steps.append('join')
                    if frame == server.join_request():
                        plain = bytes([1, 2, 3, 0, 0, 0, 4, 5, 6, 7, 0, 1])
                        block = plain + lorawan._cmac(known, b'\x20' + plain)[:4]
                        self.reply = b'\x20' + subprocess.run(
                            ['openssl', 'enc', '-d', '-aes-128-ecb', '-nopad', '-K', known.hex()], input=block,
                            stdout=subprocess.PIPE, check=True).stdout
                        server.accept_join(self.reply)
                        self.expected = {server.uplink(radio_suite.LSN50, n, fport=11): n for n in (1, 2)}
                else:
                    case.stored.append(self.expected[frame])
                    case.steps.append(f'frame {self.expected[frame]}')

            def receive(self, seconds, matches):
                if not self.reply or not matches(self.reply):
                    raise TimeoutError('nothing')
                return self.reply

        def add(script):
            body = sent_body(script)
            case.key = body['appkey']
            return '201\n{}' if (body['deveui'], body['type_id']) == (gate2.SENSOR, 'DRAGINO_LSN50') else '400\n{}'
        downlinks = [radio_suite.Downlink(answer, '7', 700000000 + rx, None)] if answer else []
        frames = radio_suite.Frames(matched=[('5', 700000000)], downlinks=downlinks, marked=True, error=window)
        # Only the statements that leave the public catalogue alone get an answer.
        answers = GOOD2 | {'profile region': lambda s: 'EU868' if sent_sql(s) == gatelib.OWN_REGIONS else (1, 'other rows'),
                           'rewrite profiles': lambda s: '' if gatelib.REWRITE_REGION.format(region) in s else (1, 'other rows'),
                           'add sensor': add,
                           'stored uplink': lambda _: str(len(case.stored)), 'listen': lambda _: case.steps.append('listen') or '',
                           'second uplink': lambda s: str(case.stored.count(2)) if sent_sql(s).endswith('f_cnt=2') else '0',
                           # The event holds the decoder of the profile, several kB; the script has to cut it off.
                           'lost uplink: events ChirpStack published': lambda s: 'application/1/device/2/event/up' + (
                               '' if 'payloadCodecScript.*//' in s else ' payloadCodecScript'),
                           'lost uplink: device in ChirpStack': 'A840410000000002', 'lost uplink: rows of the farm database': '',
                           'lost uplink: processes': 'osi-edge', 'lost uplink: log': 'one line'} | changes
        vm = StandInGuest(answers, self.dir)
        with mock.patch.object(radio_suite, 'Radio', Air), \
                mock.patch.object(radio_suite, '_mark_attempt', lambda vm: case.steps.append('mark') or 'marker'), \
                mock.patch.object(radio_suite, '_concentratord_frames', lambda *a: frames), \
                mock.patch.object(gatelib, 'poll', lambda test, *a: test()):
            self.gate(lambda g: gate2.uplink(g, vm, region, override))
        return self.result['exit']

    def test_uplink(self):
        gatelib.BOARDS['pi5'].guest()
        with clock(gate2, 50, 52.54):
            self.assertEqual(self.uplink(region='EU868', override=False), 0, self.result)
        self.assertEqual((self.result['deviations'], self.channel.frequency), ([], 868100000))
        self.assertIn('join-accept scheduled +5 s', self.result['checks'][2]['detail'])
        # One frame, and nothing but the marker between the answer to the join and it.
        self.assertEqual(self.steps, ['listen', 'mark', 'join', 'mark', 'frame 1'])
        self.assertEqual(self.result['facts']['seconds from the join answer to the first frame'], 2.5)
        self.assertEqual(self.uplink(region='EU868', rx=6000000), 0)
        # With changed profiles there is an answer, but no pass.
        self.assertEqual(self.uplink(), 3)
        self.assertEqual((len(self.result['deviations']), self.channel.frequency), (1, 902300000))
        self.assertEqual(self.uplink(override=False), 2)
        self.assertIn('the simulated radio of this run uses US915', self.open[0])

    def test_uplink_faults_are_red(self):
        gatelib.BOARDS['pi5'].guest()
        for name, change, red in (
                ('sensor refused', {'add sensor': '502\n{}'}, 'can be added'),
                ('other key at the server', {'key': '11' * 16}, 'sensor joins'),
                ('answer outside the windows', {'rx': 7000000}, 'receive window'),
                ('answer dropped as too late', {'answer': 'too-late'}, 'receive window'),
                ('no answer logged', {'answer': None}, 'receive window'),
                ('not stored', {'stored uplink': '0'}, 'uplink is stored')):
            with self.subTest(name):
                self.assertEqual(self.uplink(region='EU868', **change), 1)
                self.assertEqual(len(self.red), 1, self.red)
                self.assertIn(red, self.red[0])
        self.assertEqual(self.uplink(region='EU868', window='persistent log unreadable'), 2)

    def test_a_lost_uplink_leaves_its_trace(self):
        gatelib.BOARDS['pi5'].guest()
        self.assertEqual(self.uplink(region='EU868'), 0)
        self.assertEqual(self.result['evidence'], [])
        self.assertEqual(self.uplink(region='EU868', **{'stored uplink': '0'}), 1)
        self.assertEqual(self.result['facts']['a second frame of the same sensor is stored'], 'yes')
        self.assertEqual(self.steps[-2:], ['frame 1', 'frame 2'])
        (path,) = self.result['evidence']
        text = Path(path).read_text()
        self.assertIn('== Concentratord\nConcentratord uplink_id 5 ', text)
        self.assertIn('== events ChirpStack published\napplication/1/device/2/event/up\n', text)
        self.assertIn('== rows of the farm database\n(nothing)\n', text)


class Luci:
    """LuCI on this host, as far as the gate asks it: dispatcher.uc of the image in short.

    The menu comes from files in name order, a later one changes an entry of an
    earlier one, and the page that hides the flash page is the image's own file.
    """
    FILES = {'luci-base.json': {'admin': {'action': {'type': 'firstchild'}},
                                'admin/system': {'title': 'System', 'action': {'type': 'firstchild'}}},
             'luci-mod-system.json': {f'admin/system/{name}': {
                 'title': name, 'action': {'type': 'view', 'path': f'system/{name}'},
                 'depends': {'acl': [f'luci-mod-system-{name}']}} for name in ('flash', 'reboot')}}

    def __init__(self, folder, hidden=True, extra=None, password='', cookie=True, expired=False,
                 groups=('luci-mod-system-flash', 'luci-mod-system-reboot'), footer='', calls=('admin/ubus',)):
        self.footer, self.calls = footer, calls
        self.folder = Path(tempfile.mkdtemp(dir=folder))
        self.password, self.cookie, self.expired, self.groups = password, cookie, expired, groups
        menu = self.folder/'menu.d'
        menu.mkdir()
        for name, text in {**self.FILES, **({'zzz.json': extra} if extra else {})}.items():
            (menu/name).write_text(json.dumps(text))
        if hidden:
            shipped = gatelib.REPO/f'conf/full_raspberrypi_bcm27xx_bcm2712/files{gate2.NO_FLASH}'
            (menu/shipped.name).write_bytes(shipped.read_bytes())
        self.menu = menu

    def tree(self, groups=None):
        """The menu; with groups, what a session with these rights gets of it."""
        root = {'children': {}}
        for file in sorted(self.menu.iterdir()):
            for address, spec in json.loads(file.read_text()).items():
                node = root
                for part in address.split('/'):
                    node = node.setdefault('children', {}).setdefault(part, {'satisfied': True})
                node.update(spec)
                absent = [p for p, kind in spec.get('depends', {}).get('fs', {}).items() if kind == 'absent']
                node['satisfied'] = not any(os.path.exists(p) for p in absent)

        def rights(node):
            if set(node.get('depends', {}).get('acl', [])) - set(groups):
                node['satisfied'] = False
            for child in node.get('children', {}).values():
                rights(child)
        if groups is not None:
            rights(root)
        return root

    def answer(self, method, path, body, cookie):
        """(status, headers, text) for one request below /cgi-bin/luci."""
        session = 'sysauth_https=SESSION' in cookie and not self.expired
        if path.strip('/') in self.calls and method == 'POST' and (session or path == '/ubus'):
            return 200, {}, json.dumps({'jsonrpc': '2.0', 'id': json.loads(body)['id'], 'result': {}})
        if path == '/ubus':
            return 404, {}, '<html>404 Not Found'
        if path == '/admin/menu':
            return 200, {}, json.dumps(self.tree(self.groups if session else ()))
        if not session:
            if method == 'POST' and body == f'luci_username=root&luci_password={self.password}':
                return 302, {'Set-Cookie': 'sysauth_https=SESSION; path=/cgi-bin/luci; HttpOnly'} if self.cookie else {}, ''
            return 403, {'X-LuCI-Login-Required': 'yes'}, '<html>Authorization Required'
        node = self.tree()
        for part in path.strip('/').split('/'):
            node = node.get('children', {}).get(part, {})
            node = node if node.get('satisfied') else {}
        if set(node.get('depends', {}).get('acl', [])) - set(self.groups):
            return 403, {}, ''
        if node.get('action', {}).get('type') == 'view':
            return 200, {}, f"<html>token: 'SESSION'\nui.instantiateView('{node['action']['path']}');\n{self.footer}"
        return 404, {}, f"<html>SESSION<p>No page is registered at '{path}'.\n"

    def __enter__(self):
        luci = self

        class Handler(BaseHTTPRequestHandler):
            def reply(self):
                body = self.rfile.read(int(self.headers.get('Content-Length') or 0)).decode()
                status, headers, text = luci.answer(self.command, self.path.removeprefix('/cgi-bin/luci'), body,
                                                    self.headers.get('Cookie', ''))
                self.send_response(status)
                for name, value in {**headers, 'Content-Length': str(len(text))}.items():
                    self.send_header(name, value)
                self.end_headers()
                self.wfile.write(text.encode())
            do_GET = do_POST = reply

            def log_message(self, *_):
                pass
        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': 0.05}, daemon=True).start()
        self.shell = HostShell(self.folder, **{
            'https://127.0.0.1/': f'http://127.0.0.1:{self.server.server_port}/',
            str(Path(gate2.NO_FLASH).parent): self.menu})
        return self

    def __exit__(self, *_):
        self.server.shutdown()
        self.server.server_close()


class CardSizes(Case):
    """Each guest gets a real sparse card file of its size; the guest's own numbers follow from it."""
    END, START = 12_960_399_360, 1 << 29

    def cards(self, end=END, break_card=None, small=None):
        self.sizes, self.guests = [], []

        def start(folder, size):
            work = self.dir/f'{self.runs}-{folder}'
            work.mkdir()
            with (work/'sd.img').open('wb') as card:
                card.truncate(size)
            part = size - self.START
            answers = {'growth ended': '', 'growth state': '/etc/osi-rootfs-grow.partitioned', 'api up': '',
                       'storage': f'{size // 512} {self.START // 512} {part // 512} {part * 95 // 102400}',
                       'small storage': 'mmcblk0', 'small messages': 'mmcblk0: p2 size beyond EOD, truncated',
                       'small page': '200'}
            answers |= (break_card if size == check_card_sizes.SOLD_AS_16 else small if size < end else None) or {}
            self.sizes.append(size)
            self.guests.append(StandInGuest(answers, work))
            return self.guests[-1]

        def first_boot(vm):
            if 'dies' in vm.answers:
                raise vm.answers['dies']
            vm.boots += 1
            return True
        self.gate(lambda g: check_card_sizes.judge(g, start, end, first_boot))
        return self.result['exit']

    def test_good_cards_pass(self):
        self.assertEqual(self.cards(), 0, self.result)
        self.assertEqual(self.sizes, [12_960_923_648, 15_499_526_144, 7_999_586_304])
        self.assertTrue(all(size % check_card_sizes.STEP == 0 for size in self.sizes))
        self.assertIn('no proof for real cards', self.result['allowed_changes'][0]['text'])
        self.assertIn('nothing the user sees says', self.result['findings'][0])
        self.assertEqual([p for p in self.dir.glob('*guest-*/sd.img')], [])

    def test_faults_on_a_good_card_are_red(self):
        size = check_card_sizes.SOLD_AS_16 // 512
        for name, change in {
                'card not used up': {'storage': f'{size} 1048576 {(12 << 21)} {11 << 20}'},
                'marker missing': {'growth state': '/etc/osi-rootfs-grow-needs-resize'},
                'no dashboard': {'api up': (1, '')}}.items():
            with self.subTest(name):
                self.assertEqual(self.cards(break_card=change), 1)
                self.assertTrue(all(r.startswith('sold as 16 GB') for r in self.red), self.red)

    def test_a_small_card_is_described_and_not_judged(self):
        self.assertEqual(self.cards(small={'dies': TimeoutError('guest serial timed out')}), 0)
        self.assertIn('does not get through the first boot', self.result['findings'][0])
        self.assertEqual(self.cards(small={'api up': (1, '')}), 0)
        self.assertIn('the dashboard does not open', self.result['findings'][0])
        self.assertEqual(len(self.red), 0)

    def test_sizes_that_do_not_fit_the_image(self):
        for end in (16 << 30, 7 << 30, self.END + 512):
            self.assertEqual(self.cards(end=end), 2)
            self.assertEqual(self.sizes, [])

    def test_the_need_is_read_from_the_image(self):
        import test_offline
        root = self.dir/'rootfs'
        test_offline.write(root, 'etc/x')
        test_offline.make_image(root, self.dir/'image')
        blocks = (self.dir/'image').stat().st_size
        self.assertEqual(check_card_sizes.needed(self.dir/'image', self.dir), -(-blocks // 512) * 512)


# ---- gate 3

GUEST_MAC, SLIRP_MAC = b'\x02\0\0\0\0\1', bytes.fromhex('5255c0000202')


def ether(kind, data, source=GUEST_MAC, to=None):
    return (to or (GUEST_MAC if source == SLIRP_MAC else SLIRP_MAC)) + source + struct.pack('>H', kind) + data


def ip4(source, target, proto, data, mac=GUEST_MAC):
    return ether(0x800, struct.pack('>BBHHHBBH4s4s', 0x45, 0, 20 + len(data), 1, 0, 64, proto, 0,
                                    socket.inet_aton(source), socket.inet_aton(target)) + data, mac)


def ip6(target, proto, data, options=b''):
    return ether(0x86dd, struct.pack('>IHBB', 6 << 28, len(options + data), 0 if options else proto, 1)
                 + socket.inet_pton(socket.AF_INET6, 'fe80::1') + socket.inet_pton(socket.AF_INET6, target)
                 + options + data)


def udp(source, target, port, data=b'', source_port=5000):
    return ip4(source, target, 17, struct.pack('>HHHH', source_port, port, 8 + len(data), 0) + data)


def tcp(source, target, port, flags, mac=GUEST_MAC):
    return ip4(source, target, 6, struct.pack('>HHIIBBHHH', 5000, port, 1, 0, 0x50, flags, 100, 0, 0), mac)


def arp(target):
    return ether(0x806, bytes(24) + socket.inet_aton(target) + bytes(18))


def lookup(name, target='192.0.2.3'):
    question = b''.join(bytes([len(p)]) + p.encode() for p in name.split('.')) + b'\0\0\1\0\1'
    return udp(ME, target, 53, struct.pack('>HHHHHH', 1, 256, 1, 0, 0, 0) + question)


ME = '192.0.2.15'
NTP = b'\x23' + bytes(47)
QUIET = [udp('0.0.0.0', '255.255.255.255', 67, source_port=68), lookup('0.openwrt.pool.ntp.org'), arp('192.0.2.2'),
         tcp(ME, '192.0.2.2', 50000, 0x12), tcp('192.0.2.2', ME, 1880, 2, SLIRP_MAC), ip4(ME, '224.0.0.22', 2, bytes(16)),
         ip6('ff02::16', 58, b'\x8f' + bytes(27), b'\x3a\0' + bytes(6)), ip6('ff02::2', 58, b'\x85' + bytes(7)),
         ip6('ff02::1:2', 17, struct.pack('>HHHH', 546, 547, 8, 0)), udp(ME, '203.0.113.5', 123, NTP)]
CONTROL = [tcp(ME, gate3.CONTROL_ADDRESS, 80, 2), lookup(gate3.CONTROL_NAME)]


def pcap(path, frames, mode='wb'):
    with path.open(mode) as f:
        if mode == 'wb':
            f.write(struct.pack('<IHHiIII', 0xa1b2c3d4, 2, 4, 0, 0, 65535, 1))
        for frame in frames:
            f.write(struct.pack('<IIII', 1, 0, len(frame), len(frame)) + frame)


class Gate3(Case):
    def outbound(self, traffic=(), first_boot=(), control=CONTROL, **changes):
        vm = StandInGuest({'clean state': '0/0/0', 'time servers': TIME, 'watch': '',
                           'default route': 'default via 192.0.2.2'} | changes, self.dir)
        vm.boots = 2
        pcap(vm.net_capture(1), [*QUIET, *first_boot])
        pcap(vm.net_capture(2), [*QUIET, *traffic])
        vm.answers['outbound control'] = lambda _: pcap(vm.net_capture(2), control, 'ab') or ''
        self.gate(lambda g: gate3.outbound(g, vm, 1))
        return self.result['exit']

    def test_the_network_starts_after_the_growth(self):
        """The settings go in at once; the reload is asked for again until the network of the guest runs."""
        vm = HostShell(self.dir)
        calls = self.dir/'calls'
        vm.tool('uci', f'echo "uci $*" >>{calls}\n')
        vm.tool('ubus', f'echo "ubus $*" >>{calls}\n[ "$(grep -c ^ubus {calls})" -ge 3 ]\n')
        vm.tool('sleep', 'exit 0\n')
        with clock(gate3, 100, 161.6):
            gate = self.gate(lambda g: gate3.give_network(g, vm))
        done = calls.read_text().splitlines()
        self.assertEqual((done[-4:], self.open), (['uci commit network'] + ['ubus call network reload'] * 3, []))
        self.assertEqual(len(gate.allowed), 1)
        self.assertEqual(gate.facts['seconds until the network of the guest runs'], 62)
        vm.tool('ubus', 'exit 1\n')
        with mock.patch.object(gate3, 'NETWORK_SECONDS', 1):
            self.gate(lambda g: gate3.give_network(g, vm))
        self.assertEqual((self.result['exit'], self.open), (2, ['gate stopped: the network of the guest does not run after 1 s']))

    def test_the_deliberate_lookup_leaves_the_gateway(self):
        """dnsmasq of the image answers some names itself; such a lookup never reaches the capture."""
        kept = re.findall(r'^server=/(.+)/$', (gatelib.REPO/'openwrt/package/network/services/dnsmasq/files/rfc6761.conf').read_text(), re.M)
        self.assertIn('invalid', kept)
        self.assertNotIn(gate3.CONTROL_NAME.rsplit('.')[-1], kept)

    def test_a_missing_deliberate_call_is_named(self):
        self.assertEqual(self.outbound(control=CONTROL[:1]), 2)
        self.assertEqual(self.open, [f'gate stopped: the capture missed deliberate calls: {gate3.CONTROL_CALLS[1]}'])

    def test_quiet_gateway_passes(self):
        with clock(gate3, 100, 1001.7):
            self.assertEqual(self.outbound(), 0)
        self.assertEqual(self.result['facts']['seconds this watch took, by the clock of the host'], 902)
        self.assertEqual(self.result['facts']['scope of the outbound check'], gate3.SCOPE)
        self.assertIn('without a weather location and without a pending support request', gate3.SCOPE)

    def test_every_call_is_red(self):
        syn = tcp(ME, '203.0.113.7', 443, 2)
        calls = {
            'name': lookup('log.example.com'), 'name elsewhere': lookup('0.openwrt.pool.ntp.org.example', '203.0.113.1'),
            'Tailscale log server': lookup('log.tailscale.com'),
            'cloud broker by name': lookup('broker.example.com'), 'cloud broker': tcp(ME, '203.0.113.7', 8883, 2),
            'time server name at another resolver': lookup('0.openwrt.pool.ntp.org', '203.0.113.1'),
            'TCP': syn, 'UDP': udp(ME, '203.0.113.7', 3478), 'TCP without a start': tcp(ME, '203.0.113.7', 443, 0x18),
            'NTP to a server nobody named': udp(ME, '203.0.113.7', 123, NTP),
            'no NTP to a time server': udp(ME, '203.0.113.5', 123, b'not an NTP packet'),
            'router': udp(ME, '192.0.2.2', 5351), 'ping': ip4(ME, '203.0.113.7', 1, b'\x08' + bytes(7)),
            'neighbour': tcp(ME, '192.0.2.100', 443, 2), 'announcement': udp(ME, '239.255.255.250', 1900),
            'ARP': arp('203.0.113.7'), 'VLAN': ether(0x8100, b'\0\1' + syn[12:]), 'half a frame': syn[:30],
            'address of the emulator': tcp('192.0.2.2', '203.0.113.7', 443, 2),
            'hardware address of the emulator': SLIRP_MAC + SLIRP_MAC + syn[12:],
            'IPv6': ip6('2001:db8::1', 6, struct.pack('>HHIIBBHHH', 1, 443, 1, 0, 0x50, 2, 1, 0, 0)),
            'IPv6 ping': ip6('2001:db8::1', 58, b'\x80' + bytes(7)),
        }
        for name, frame in calls.items():
            with self.subTest(name):
                self.assertEqual(self.outbound([frame]), 1)
            with self.subTest(name, when='during the control'):
                self.assertEqual(self.outbound(control=[*CONTROL, frame]), 1)
                self.assertIn('boot 2, during the control: ', self.result['checks'][0]['detail'])
        self.assertEqual(self.outbound(first_boot=[syn]), 1)
        self.assertIn('boot 1: TCP connection to 203.0.113.7:443', self.result['checks'][0]['detail'])
        # The deliberate calls are excused during the control alone, and only exactly as they are.
        self.assertEqual(self.outbound(CONTROL[:1]), 1)
        self.assertEqual(self.outbound(control=[*CONTROL, tcp(ME, gate3.CONTROL_ADDRESS, 443, 2)]), 1)

    def test_a_blind_capture_is_no_pass(self):
        self.assertEqual(self.outbound(control=[]), 2)
        self.assertEqual(self.outbound(control=CONTROL[:1]), 2)
        self.assertEqual(self.outbound(**{'default route': ''}), 2)
        self.assertEqual(self.outbound(**{'clean state': '0/1/0'}), 2)
        # A watch that was cut short: 143 is the exit of a killed sleep.
        self.assertEqual(self.outbound(watch=(143, '')), 2)
        self.assertIn("guest step 'watch' returned 143", self.open[0])

    RELAY = '104.248.8.210'
    # The answer of the kernel as the third run of 24 December captured it.
    PROBE = bytes.fromhex('0b000e63000000004500005600000000000629126464646464646464000000000000000100000001'
                          '50100bb891d90000') + b'tailscale-probe-tun-gro' * 2
    THEIRS = [tcp(ME, RELAY, 443, 2), udp(ME, '192.0.2.2', 5351),
              ip4(ME, '100.100.100.100', 1, PROBE)]

    def tailscale(self, state='NeedsLogin', runs=False, calls=THEIRS, before=(), **changes):
        vm = StandInGuest({'clean state': '0/0/0', 'time servers': TIME, 'watch': '', 'default route': 'default',
                           'tailscaled runs': '7' if runs else (1, ''), 'relay servers': self.RELAY,
                           'tailscale state': f'<{state}>', 'stop tailscaled': ''} | changes, self.dir)
        pcap(vm.net_capture(), QUIET)

        def late(frames, answer=''):
            return lambda _: pcap(vm.net_capture(), frames, 'ab') or answer
        vm.answers['outbound control'] = late(CONTROL)
        vm.answers['tailscaled runs'] = lambda _, a=vm.answers['tailscaled runs']: late(before)(_) or a
        vm.answers.setdefault('start tailscaled', late([*calls, QUIET[1]]))
        self.gate(lambda g: gate3.tailscale(g, vm, *gate3.outbound(g, vm, 1)))
        self.steps = [label for label, _ in vm.scripts]
        return self.result['exit']

    def test_tailscale_without_a_login(self):
        self.assertEqual(self.tailscale(), 0, self.result)
        self.assertEqual(self.result['facts']['calls of the tailscaled the harness started'],
                         {'TCP connection to 104.248.8.210:443': 1,
                          'UDP 5000 to 192.0.2.2:5351': 1, capture.TUNNEL_ANSWER: 1})
        self.assertEqual([a['kind'] for a in self.result['allowed_changes']], ['agreed'])
        self.assertLess(self.steps.index('outbound control'), self.steps.index('start tailscaled'))

    def test_any_other_state_is_red(self):
        for state in ('"NeedsLogin"', "'NeedsLogin'", '', 'NoState', 'Running', 'Stopped', 'needslogin', 'NeedsLogin\nx'):
            for runs in (False, True):
                with self.subTest(state, runs=runs):
                    self.assertEqual(self.tailscale(state=state, runs=runs, calls=()), 1)
                    self.assertEqual(len(self.red), 1)
                    self.assertIn('bare word NeedsLogin', self.red[0])

    def test_tailscale_excuses_nobody_else(self):
        name = 'nothing else tries to reach anybody during the Tailscale check'
        for text, frame in {
                'its login server': lookup('controlplane.tailscale.com'),
                'the log server': lookup('log.tailscale.com'),
                'another address': tcp(ME, '203.0.113.7', 443, 2), 'a relay at another port': tcp(ME, self.RELAY, 80, 2),
                'another port of the router': udp(ME, '192.0.2.2', 1900), 'port mapping elsewhere': udp(ME, '203.0.113.7', 5351),
                'the farm cloud': lookup('cloud.example.com'), 'a ping': ip4(ME, '100.100.100.100', 1, b'\x08' + self.PROBE[1:]),
                'the probe itself': ip4(ME, '100.100.100.100', 6, self.PROBE[28:]),
                'its answer to another address': ip4(ME, '203.0.113.7', 1, self.PROBE),
                'an answer with another content': ip4(ME, '100.100.100.100', 1, self.PROBE[:-1] + b'x'),
                'an answer with more content': ip4(ME, '100.100.100.100', 1, self.PROBE + b'x'),
                'an answer about another address': ip4(ME, '100.100.100.100', 1, self.PROBE.replace(b'dddd', b'dddx', 1)),
                }.items():
            with self.subTest(text):    # in the place of the real answer, so that its content decides, not the count
                self.assertEqual((self.tailscale(calls=[*self.THEIRS[:2], frame]), self.red), (1, [name]))
        self.assertEqual((self.tailscale(calls=[*self.THEIRS, self.THEIRS[2]]), self.red), (1, [name]))
        # Its own calls before it was started by the harness, or in an image that runs it anyway.
        for frame in self.THEIRS:
            self.assertEqual((self.tailscale(before=[frame]), self.red), (1, [name]))
            self.assertIn('before the start: ', self.result['checks'][-1]['detail'])
            self.assertEqual((self.tailscale(before=[frame], runs=True), self.red), (1, [name]))

    def test_tailscale_not_judged(self):
        for change in ({'relay servers': ''}, {'relay servers': 'no.address 1.2.3'}, {'start tailscaled': (1, '')},
                       {'stop tailscaled': (1, '')}):
            with self.subTest(change):
                self.assertEqual((self.tailscale(**change), self.red), (2, []), self.result)
        # A word that only looks like an address is left out.
        self.assertEqual(self.tailscale(**{'relay servers': f'1.2.3\n{self.RELAY}'}), 0, self.result)
        self.assertEqual(self.result['facts']['relay servers compiled into tailscaled'], 1)

    def test_tailscale_that_runs_from_the_start(self):
        self.assertEqual(self.tailscale(runs=True), 0)
        self.assertNotIn('start tailscaled', self.steps)
        self.assertEqual(self.result['allowed_changes'], [])

    def test_a_short_watch_is_a_rehearsal(self):
        for seconds, code in ((gate3.WATCH_SECONDS - 1, 2), (gate3.WATCH_SECONDS, 0)):
            def prepared(vm):
                raise StopIteration
            with mock.patch.object(gatelib, 'first_boot', prepared):
                def body(g):
                    g.check('everything else is good', True)
                    with contextlib.suppress(StopIteration):
                        gate3.judge(g, None, None, seconds)
                self.gate(body)
            self.assertEqual((self.result['exit'], self.open),
                             (code, [f'{gate3.REHEARSAL}: the unlinked gateway is watched for {seconds} s instead of 900 s'] if code else []))

    def test_certificate_patch(self):
        roots = (gatelib.REPO/gate3.ROOTS).read_bytes()
        offset, patch = gate3.certificate_patch(b'program' + roots + b'rest', roots, b'NEW\n')
        old = roots[offset - 7:offset - 7 + len(patch)]
        self.assertTrue(old.startswith(b'-----BEGIN') and old.endswith(b'END CERTIFICATE-----\n'))
        self.assertEqual(patch.strip(), b'NEW')
        for binary in (b'program', roots + roots):
            with self.assertRaises(gatelib.NotJudged):
                gate3.certificate_patch(binary, roots, b'NEW\n')

    def link(self, client=None, trust=True, **changes):
        """The stand-in guest links and answers as osi-edge does, to the real server over TLS."""
        with cloud_server.CloudServer(self.dir/f'server{self.runs}') as cloud:
            context = ssl.create_default_context(cadata=cloud.ca_pem.decode()) if trust else ssl.create_default_context()

            def call(method, path, body=None, context=context, token=True):
                plain = socket.create_connection(('127.0.0.1', cloud.port), 5)
                link = http.client.HTTPConnection('unused')
                with context.wrap_socket(plain, server_hostname=cloud_server.ADDRESS) as link.sock:
                    link.request(method, path, json.dumps(body or {}), {'Authorization': f'Bearer {cloud.token}'} if token else {})
                    reply = link.getresponse()
                    return reply.status, json.loads(reply.read())

            def reached(script):
                """curl -k: the server's own answer, not one this test makes up."""
                url = script.split()[-1]
                self.assertTrue(url.startswith(cloud_server.URL + '/'))
                return str(call('GET', url[len(cloud_server.URL):], context=ssl._create_unverified_context(), token=False)[0])
            gateway = f'/api/v1/sync/gateways/{EUI}'

            linked = {}

            def request(script):
                """osi-edge's link: the server name and password come from the gate's own request."""
                body = sent_body(script)
                if body['serverUrl'] != cloud_server.URL:
                    return '400\n{}'
                try:
                    status, reply = call('POST', '/auth/local-sync', {
                        'username': body['username'], 'password': body['password'], 'gatewayDeviceEui': EUI,
                        'installationUuid': UUID})
                except ssl.SSLError as error:
                    return f'502\n{error.reason}'
                linked.update(reply)
                call('GET', gateway + '/pending-commands')
                return f'{status}\n'

            def server_login(script):
                """login.go, linkedPasswordMatches: the password against the verifier the server sent."""
                body, verifier = sent_body(script), linked.get('offlineVerifier', '')
                good = (body['username'] == gate2.USER and linked.get('offlineVerifierVersion') == 2 and
                        cloud_server.bcrypt(cloud_server.verifier_subject(body['password'], UUID), verifier) == verifier)
                return '200\nkept' if good else '401\n'

            zone, done = {}, []

            def add_zone(script):
                zone['name'] = sent_body(script)['name']
                return '201\n{}'

            def polled(_):
                """The next poll and answer: rename the zone the command names."""
                command = call('GET', gateway + '/pending-commands')[1]['commands'][0]
                payload = command['payload']
                if (payload['zone_uuid'], payload['gateway_device_eui']) == (ZONE, EUI):
                    zone['name'] = payload['values']['name']
                done.append(command['commandId'])
                for result in (client or [('ACKED', 'APPLIED')]):
                    call('POST', gateway + '/command-acks', {'acks': [
                        {'commandId': command['commandId'], 'status': result[0], 'result': result[1]}]})
            vm = StandInGuest({'link': request, 'link untrusted': request, 'path to test server': reached,
                               'gateway eui': EUI, 'api up': '', 'login': server_login, 'zone': add_zone,
                               'zone ids': lambda s: f'{ZONE} {UUID}' if sent_sql(s).endswith(f"z.name='{zone['name']}'") else '',
                               'zone name': lambda s: zone['name'] if ZONE in s else '', 'after answer': '',
                               'ledger': lambda s: f'{sum(str(n) in s for n in done)}/0'} | changes, self.dir)

            real = gatelib.poll

            def poll(test, seconds, step=0.1):
                if cloud.commands and not cloud.acks and client != []:
                    polled(None)
                return real(test, min(seconds, 1), 0.1)
            with mock.patch.object(gatelib, 'poll', poll):
                self.gate(lambda g: (gate3.link if trust else gate3.refused)(g, vm, cloud))
            cloud.write_log(self.dir/'log.json')
            log = (self.dir/'log.json').read_text()
            for secret in (cloud.password, cloud.token):
                self.assertNotIn(secret, log + json.dumps(self.result))
        return self.result['exit']

    def test_link_and_command(self):
        self.assertEqual(self.link(), 0, self.result)
        self.assertEqual(len(self.result['checks']), 7)

    def test_link_failures_are_red(self):
        for name, run in {
                'no link': lambda: self.link(**{'link': '502\n{}'}),
                'other gateway': lambda: self.link(**{'gateway eui': '0016C001F1000002'}),
                'no answer': lambda: self.link(client=[]),
                'refused': lambda: self.link(client=[('NACKED', 'REJECTED_PERMANENT')]),
                'answered twice': lambda: self.link(client=[('ACKED', 'APPLIED')] * 2),
                'no effect': lambda: self.link(**{'zone name': 'Gate zone'}),
                'done twice': lambda: self.link(**{'ledger': '2/0'}),
                'answer not settled': lambda: self.link(**{'ledger': '1/1'})}.items():
            with self.subTest(name):
                self.assertEqual(run(), 1, self.result)

    def test_login_after_the_link_needs_a_real_verifier(self):
        name = 'the account logs in with its server password after the link'
        with mock.patch.object(cloud_server, 'offline_verifier', lambda *a: '$2b$10$' + 'x' * 53):
            self.assertEqual((self.link(), self.red), (1, [name]))
        # The verifier of another installation, and one without the installation.
        for subject in (lambda p, i: f'{p}::{ZONE}', lambda p, i: p):
            with mock.patch.object(cloud_server, 'offline_verifier',
                                   lambda p, i, s=subject: cloud_server.bcrypt(s(p, i), '$2b$10$' + 'a' * 21 + 'u')):
                self.assertEqual((self.link(), self.red), (1, [name]))

    def test_control_a_failed_certificate_leaves_no_key(self):
        real = subprocess.run
        for works in range(4):
            left = iter([True]*works)

            def run(command, **k):
                return real(command if next(left, False) else ['false'], **k)
            folder = self.dir/f'certificates{works}'
            with mock.patch.object(cloud_server.subprocess, 'run', run), self.assertRaises(subprocess.CalledProcessError):
                cloud_server.make_certificates(folder)
            self.assertLessEqual({p.name for p in folder.iterdir()}, {'ca.pem'})
        folder = self.dir/'folder that stays'
        with mock.patch.object(cloud_server.shutil, 'rmtree', side_effect=OSError), self.assertRaises(OSError):
            cloud_server.make_certificates(folder)
        self.assertFalse([p.name for p in folder.iterdir() if p.suffix == '.key'])
        # A key that cannot be removed: the rest goes all the same, and an error before it stays the one that is raised.
        real_unlink = Path.unlink

        def unlink(path, **k):
            if path.name == 'ca.key':
                raise OSError('ca.key stays')
            return real_unlink(path, **k)
        for number, (works, error) in enumerate(((4, OSError), (3, subprocess.CalledProcessError))):
            left, folder = iter([True]*works), self.dir/f'key that stays {number}'
            with mock.patch.object(cloud_server.subprocess, 'run', run), mock.patch.object(Path, 'unlink', unlink), \
                    self.assertRaises(error) as raised:
                cloud_server.make_certificates(folder)
            self.assertIn('ca.key stays', f'{raised.exception} {getattr(raised.exception, "__notes__", "")}')
            self.assertLessEqual({p.name for p in folder.iterdir()}, {'ca.key', 'ca.pem', 'server.pem'})
        folder = self.dir/'with a space'
        cloud_server.make_certificates(folder)
        self.assertEqual({p.name for p in folder.iterdir()}, {'ca.pem', 'server.pem', 'server.key'})

    def test_verifier_against_the_reference_values(self):
        """The values edge/go/internal/auth is tested with, made by bcryptjs."""
        reference = json.loads((gatelib.REPO/'edge/vectors/bcrypt.vectors.json').read_text())
        hashes = [v for v in reference['hash'] if v['expect']['ok'] and isinstance(v['password'], str) and '\0' not in v['password']
                  and v['salt'].startswith(('$2a$', '$2b$'))]
        subjects = [v for v in reference['verifierSubject'] if v['version'] == 2 and v['expect']['ok']
                    and isinstance(v['password'], str)]
        self.assertGreater(min(len(hashes), len(subjects) + 1), 1)
        for v in hashes:
            self.assertEqual(cloud_server.bcrypt(v['password'], v['salt']), v['expect']['hash'])
        for v in subjects:
            self.assertEqual(cloud_server.verifier_subject(v['password'], v['installationUuid']), v['expect']['subject'])
        made = cloud_server.offline_verifier('pw', UUID.upper())
        self.assertEqual((len(made), cloud_server.bcrypt(f'pw::{UUID}', made)), (60, made))

    def test_unknown_certificate(self):
        self.assertEqual(self.link(trust=False), 0, self.result)
        self.assertEqual(self.link(trust=False, **{'link untrusted': '200\n{}'}), 1)
        # Refused, but the server never saw a handshake: some other error, no proof.
        self.assertEqual(self.link(trust=False, **{'link untrusted': '502\n'}), 1)
        for code in ('000', '404', '502'):
            self.assertEqual(self.link(trust=False, **{'path to test server': code}), 2)
            self.assertEqual(self.open, [f'gate stopped: the guest does not reach the test server: HTTP {code}'])


class HostShell:
    """Runs a guest script with this host's sh, its fixed paths moved into a folder."""
    API_WAIT_SECONDS = 1

    def __init__(self, folder, **moved):
        self.folder, self.moved, self.outputs = folder, {'/tmp/osi-gate': f'{folder}/osi-gate', **moved}, []
        (folder/'bin').mkdir()

    def tool(self, name, text):
        (self.folder/'bin'/name).write_text('#!/bin/sh\n' + text)
        (self.folder/'bin'/name).chmod(0o755)

    def command(self, script, timeout=90):
        for old, new in self.moved.items():
            script = script.replace(old, str(new))
        done = subprocess.run(['sh', '-c', script], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
                              timeout=timeout, env={**os.environ, 'PATH': f'{self.folder}/bin:{os.environ["PATH"]}'})
        self.outputs.append(done.stdout)
        return done.returncode, done.stdout.strip()


class Scripts(Case):
    def test_the_public_catalogue_does_not_count(self):
        """The gates' own queries on tables as ChirpStack 4.20.2 fills them."""
        db = self.dir/'chirpstack.sqlite'
        own = "'t'"
        for tenant, region, counts, regions in ((own, 'EU868', '1 3 10 1', 'EU868'), ('NULL', 'EU868', '1 3 9 1', 'EU868'),
                                                (own, 'US915', '1 3 10 1', 'EU868\nUS915')):
            with self.subTest(tenant=tenant, region=region):
                db.unlink(missing_ok=True)
                subprocess.run(['sqlite3', db], check=True, text=True, input=f"""
CREATE TABLE tenant(id); CREATE TABLE application(id, name); CREATE TABLE gateway(gateway_id);
CREATE TABLE device_profile(id, tenant_id, name, region);
INSERT INTO tenant VALUES('t'); INSERT INTO gateway VALUES(1); INSERT INTO application VALUES(1,'a'),(2,'b'),(3,'c');
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<9) INSERT INTO device_profile SELECT i,'t','own','EU868' FROM n;
INSERT INTO device_profile VALUES(10,{tenant},'own','{region}'),(11,NULL,'catalogue','EU868'),(12,NULL,'catalogue','AS923');""")
                vm = HostShell(Path(tempfile.mkdtemp(dir=self.dir)), **{gatelib.CHIRPSTACK_DB: db})
                script = next(s for label, s in self.asked if label == 'chirpstack rows')
                self.assertEqual(vm.command(script), (0, counts))
                ids = next(s for label, s in self.asked if label == 'chirpstack ids')
                self.assertEqual(len(vm.command(ids)[1].splitlines()), sum(map(int, counts.split()[1:3])))
                self.assertEqual(sorted(gatelib.sql(vm, 'r', gatelib.OWN_REGIONS, gatelib.CHIRPSTACK_DB).splitlines()), regions.split())
                subprocess.run(['sqlite3', db, gatelib.REWRITE_REGION.format('XX9')], check=True)
                self.assertEqual(gatelib.sql(vm, 'r', 'SELECT DISTINCT region FROM device_profile WHERE tenant_id IS NULL AND id > 10 ORDER BY 1',
                                             gatelib.CHIRPSTACK_DB).split(), ['AS923', 'EU868'])
                self.assertEqual(gatelib.sql(vm, 'r', gatelib.OWN_REGIONS, gatelib.CHIRPSTACK_DB), 'XX9')

    @property
    def asked(self):
        vm = StandInGuest(GOOD2, self.dir)
        self.gate(lambda g: gate2.provisioned_content(g, vm))
        return vm.scripts

    def test_requests(self):
        """Quoting, status, token handling of http(), against the real test server."""
        vm = HostShell(self.dir)
        with cloud_server.CloudServer(self.dir/'server') as cloud:
            cloud.password = """it's "odd" $HOME \\ é"""
            base = f'https://127.0.0.1:{cloud.port}'
            body = {'username': cloud.username, 'password': cloud.password, 'gatewayDeviceEui': EUI,
                    'installationUuid': UUID}
            self.assertEqual(gatelib.http(vm, 'a', 'POST', '/auth/local-sync', body, base=base, keep='token'),
                             (200, 'kept'))
            path = f'/api/v1/sync/gateways/{EUI}/pending-commands'
            self.assertEqual(gatelib.http(vm, 'b', 'GET', path, base=base, auth=True), (200, '{"commands": []}'))
            number = cloud.queue('CLOSE', {'reason': 'test'}, effectKey='key', status='LEASED')
            self.assertEqual(json.loads(gatelib.http(vm, 'b2', 'GET', path, base=base, auth=True)[1])['commands'],
                             [{'commandId': number, 'commandType': 'CLOSE', 'payload': {'reason': 'test'},
                               'effectKey': 'key', 'status': 'LEASED'}])
            self.assertEqual(gatelib.http(vm, 'c', 'GET', path, base=base)[0], 401)
            self.assertEqual(gatelib.http(vm, 'd', 'POST', '/auth/local-sync', {}, base=base, keep='token'), (401, ''))
            self.assertEqual(len(cloud.links), 1)
        self.assertEqual(gatelib.http(vm, 'e', 'GET', '/', base='http://127.0.0.1:1')[0], 0)
        self.assertEqual([p.name for p in self.dir.glob('osi-gate-[br]*')], [])

    def test_waiting(self):
        vm = HostShell(self.dir)
        self.assertTrue(gatelib.wait_until(vm, 'a', f'[ -d {self.dir} ]', 2))
        self.assertFalse(gatelib.wait_until(vm, 'b', 'false', 1, 1))
        vm.tool('uci', 'echo provisional\n')
        self.assertFalse(gatelib.wait_until(vm, 'c', gatelib.IDENTITY_SETTLED, 1, 1))
        vm.tool('uci', 'echo authoritative\n')
        self.assertTrue(gatelib.wait_until(vm, 'd', gatelib.IDENTITY_SETTLED, 1, 1))

    def test_tailscale_state(self):
        """The gate's own loop, with stand-ins for tailscale and jsonfilter as the image has them."""
        login = gatelib.REPO/'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-tailscale-login.sh'
        self.assertIn(f'$({gate3.TAILSCALE_STATE})', login.read_text())
        binary = self.dir/'tailscaled'
        binary.write_bytes(b'\x7fELF\0\0"IPv4": "203.0.113.9",\n\0{\n"IPv4":  "104.248.8.210",\n"IPv6": "2604:A880:0::1"\n}\0'
                           b'"IPv4": "1.2.3"')
        stored, runs = self.dir/'tailscaled.state', self.dir/'runs'
        vm = HostShell(self.dir, **{gate3.TAILSCALED: binary, gate3.TAILSCALED_STATE: stored,
                                    '/etc/init.d/tailscale': f'{self.dir}/bin/init-tailscale'})
        # The program ends two looks after the stop, as under procd.
        vm.tool('init-tailscale', f"""case "$1" in
enabled) exit 1 ;;
start) touch {stored}; echo 9 >{runs}; echo cleaned up ;;
stop) echo 2 >{runs} ;;
esac
""")
        vm.tool('pidof', f"""[ -s {runs} ] || exit 1
n=$(cat {runs})
if [ $n = 0 ]; then rm {runs}; exit 1; fi
[ $n = 9 ] || echo $((n - 1)) >{runs}
""")
        vm.boots, vm.net_capture = 1, lambda boot=None: self.dir/'net.pcap'
        vm.tool('sleep', f'echo "$@" >>{self.dir}/slept\n')
        vm.tool('tailscale', f"""[ "$*" = 'status --json' ] || exit 9
n=$(wc -l <{self.dir}/slept)
if [ $n = 0 ]; then exit 1; fi
if [ $n = 1 ]; then echo '{{"BackendState":"NoState"}}'; else cat {self.dir}/state; fi
""")
        vm.tool('jsonfilter', """[ "$*" = '-e @.BackendState' ] && sed -n 's/.*"BackendState":"\\(.*\\)".*/\\1/p'\n""")
        calls = [tcp(ME, '203.0.113.9', 443, 2), tcp(ME, '104.248.8.210', 443, 2)]
        for state, end in (('NeedsLogin', 0), ('\\"NeedsLogin\\"', 1), ('NeedsLogin ', 1), ('Running', 1), ('', 1)):
            with self.subTest(state):
                (self.dir/'slept').write_text('')
                (self.dir/'state').write_text(f'{{"BackendState":"{state}"}}\n')
                pcap(self.dir/'net.pcap', calls)
                self.gate(lambda g: gate3.tailscale(g, vm, set(), len(calls)))
                self.assertEqual((self.result['exit'], self.open), (end, []), self.result)
                self.assertEqual(self.result['facts']['relay servers compiled into tailscaled'], 3)
                # Two looks for the state, or all of them, and two more until the program has ended.
                self.assertEqual(len((self.dir/'slept').read_text().split()), 149 + 2 if state == '' else 2 + 2)
                self.assertFalse(runs.exists() or stored.exists())

    def test_radio_settings(self):
        vm = HostShell(self.dir, **{'/dev/spidev0.0': '/dev/null'})
        vm.tool('uci', f'echo "$@" >>{self.dir}/calls\n')
        vm.tool('ubus', f'echo "$@" >>{self.dir}/calls\n')
        self.gate(lambda g: gatelib.configure_radio(vm, g, 'EU868'))
        calls = (self.dir/'calls').read_text().splitlines()
        self.assertEqual(self.open, [])
        self.assertIn('add_list chirpstack.@network[0].enabled_regions=eu868', calls)
        self.assertEqual(calls[-3:], [f'call uci commit {{"config":"{c}"}}' for c in
                                      ('chirpstack-concentratord', 'chirpstack-mqtt-forwarder', 'chirpstack')])

    def test_certificate_exchange(self):
        """The copy differs in one certificate, which verifies the test server; the shipped file is untouched."""
        import test_offline
        roots = (gatelib.REPO/gate3.ROOTS).read_bytes()
        filler = bytes(range(1, 251))*20        # fixed: the faults below set one byte to 'X' and one to zero
        program = b'\x7fELF' + filler + roots + filler
        root = self.dir/'rootfs'
        test_offline.write(root, 'usr/bin/osi-edge', program, 0o755)
        test_offline.make_image(root, self.dir/'image')
        copy = self.dir/'osi-edge.GATE-TEST-CERTIFICATE'
        vm = HostShell(self.dir, **{gate3.TEST_BINARY: copy, '/usr/bin/osi-edge': root/'usr/bin/osi-edge',
                                    '/etc/init.d/osi-edge restart': 'true', 'http://127.0.0.1:1880/api/me': 'x'})
        vm.tool('curl', 'printf 401\n')
        vm.API_WAIT_SECONDS = 60    # answers at once; with one second a busy host ends the wait before the first look
        vm.tool('mount', f'echo "$@" >>{self.dir}/mounts\n')
        with cloud_server.CloudServer(self.dir/'server') as cloud:
            self.gate(lambda g: (g.check('refusal', True), gate3.trust(g, vm, cloud, gatelib.REPO)))
            self.assertEqual((self.open, self.result['exit'], self.result['deviations']), ([], 0, []))
            self.assertEqual([a['kind'] for a in self.result['allowed_changes']], ['agreed'])
            self.assertEqual((self.dir/'mounts').read_text(), f'--bind {copy} {root}/usr/bin/osi-edge\n')
            new = copy.read_bytes()
            self.assertEqual((root/'usr/bin/osi-edge').read_bytes(), program)
            facts = self.result['facts']
            self.assertEqual([facts['osi-edge as shipped, SHA-256'], facts['osi-edge with the test certificate, SHA-256']],
                             [hashlib.sha256(p).hexdigest() for p in (program, new)])
            self.assertEqual(len(new), len(program))
            certificates = new[5004:5004 + len(roots)]
            self.assertEqual(certificates.count(b'-----BEGIN CERT'), roots.count(b'-----BEGIN CERT'))
            context = ssl.create_default_context(cadata=certificates.decode())
            with socket.create_connection(('127.0.0.1', cloud.port), 5) as plain, \
                    context.wrap_socket(plain, server_hostname=cloud_server.ADDRESS) as tls:
                self.assertEqual(tls.getpeercert()['subjectAltName'], (('IP Address', cloud_server.ADDRESS),))

            # A byte that changes elsewhere, a program other than the image's, a certificate at another place.
            vm.tool('dd', f'/usr/bin/dd "$@"; printf X | /usr/bin/dd of={copy} bs=1 seek=9 conv=notrunc\n')
            self.gate(lambda g: gate3.trust(g, vm, cloud, gatelib.REPO))
            self.assertIn('not the one intended', self.open[0])
            (vm.folder/'bin/dd').unlink()
            (root/'usr/bin/osi-edge').write_bytes(program[:-1] + b'\0')
            self.gate(lambda g: gate3.trust(g, vm, cloud, gatelib.REPO))
            self.assertIn('not the one intended', self.open[0])
            (root/'usr/bin/osi-edge').write_bytes(program)
            vm.tool('cmp', 'echo 9 1 2; echo 5100 1 2\n')
            self.gate(lambda g: gate3.trust(g, vm, cloud, gatelib.REPO))
            self.assertIn('outside the certificate', self.open[0])


if __name__ == '__main__':
    unittest.main()
