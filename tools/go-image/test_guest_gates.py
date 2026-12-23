"""Gates 2 and 3 against a stand-in guest that answers by the name of each step.

The good answers pass; every single wrong answer has to turn the gate red or
leave it unjudged. The test server is the real one, over HTTPS.
"""
import contextlib
import hashlib
import http.client
import io
import json
import os
import re
import shlex
import socket
import ssl
import struct
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import capture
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
    'growth state': '/etc/osi-rootfs-grow.partitioned',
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


class StandInGuest:
    """Answers command() by the step's name; a restart can change the answers."""
    API_WAIT_SECONDS = 1

    def __init__(self, answers, work, after_restart=None):
        self.answers, self.work, self.after = dict(answers), Path(work), after_restart
        self.boots, self.scripts, self.radio = 1, [], None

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

    def start(self):
        self.boots += 1
        if self.after:
            self.after(self)

    def capture(self, boot=None):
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
        self.run2()
        self.assertEqual((self.result['exit'], self.red, self.open), (0, [], []))
        facts = self.result['facts']
        self.assertEqual(facts['restarts after the radio was switched on'], 1)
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
            'chirpstack ids': (GOOD2['chirpstack ids'].replace('LoRain=', 'LoRain 2='), 'thirteen ChirpStack ids'),
        }
        for label, (answer, name) in wrong.items():
            with self.subTest(label):
                self.run2(**{label: answer})
                self.assertEqual(self.result['exit'], 1)
                self.assertEqual(len(self.red), 1, self.red)
                self.assertIn(name, self.red[0])
        self.run2(grew=False)
        self.assertEqual(self.result['exit'], 1)
        self.run2(**{'first account': '500\n{}'})
        self.assertIn('the first account can be created before provisioning', self.red)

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

    def test_missing_spi_device_is_said(self):
        self.run2(**{'spi device': (1, ''), 'load spidev': '/dev/spidev0.0'})
        self.assertEqual((len(self.result['deviations']), self.result['exit']), (1, 3))

    def test_secrets_stay_out_of_the_result(self):
        with mock.patch.object(gate2.secrets, 'token_urlsafe', return_value='SECRET-PASSWORD'):
            gate = self.run2()
        self.assertIn('SECRET-PASSWORD', json.dumps(self.vm.scripts))
        for path in gate.out.rglob('*'):
            if path.is_file():
                self.assertNotIn(b'SECRET', path.read_bytes())

    # ---- the uplink

    def uplink(self, override=True, region='US915', answer='tx', rx=5000000, window='', key=None, **changes):
        """The radio's far side is a small network server: it has the key the gate gave the dashboard."""
        import lorawan  # on the path since gatelib gave the board's launcher
        import radio_suite
        case, eui = self, bytes.fromhex(gate2.SENSOR)
        case.stored = []

        class Air:
            def __init__(self, _):
                self.last_stamp, self.reply, self.expected = None, None, None

            def begin_case(self):
                pass

            def send(self, frame, channel):
                case.channel, self.last_stamp = channel, 32 * 700000000
                known = bytes.fromhex(key or case.key)
                if frame[:1] == b'\0':
                    server = lorawan.LoRaWAN10(bytes(8), eui, known, devnonce=int.from_bytes(frame[17:19], 'little'))
                    if frame == server.join_request():
                        plain = bytes([1, 2, 3, 0, 0, 0, 4, 5, 6, 7, 0, 1])
                        block = plain + lorawan._cmac(known, b'\x20' + plain)[:4]
                        self.reply = b'\x20' + subprocess.run(
                            ['openssl', 'enc', '-d', '-aes-128-ecb', '-nopad', '-K', known.hex()], input=block,
                            stdout=subprocess.PIPE, check=True).stdout
                        server.accept_join(self.reply)
                        self.expected = server.uplink(radio_suite.LSN50, 1, fport=11)
                elif frame == self.expected:
                    case.stored.append(frame)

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
        answers = GOOD2 | {'rewrite profiles': '', 'add sensor': add,
                           'stored uplink': lambda _: str(len(case.stored))} | changes
        vm = StandInGuest(answers, self.dir)
        with mock.patch.object(radio_suite, 'Radio', Air), \
                mock.patch.object(radio_suite, '_mark_attempt', lambda vm: 'marker'), \
                mock.patch.object(radio_suite, '_concentratord_frames', lambda *a: frames), \
                mock.patch.object(gatelib, 'poll', lambda test, *a: test()):
            self.gate(lambda g: gate2.uplink(g, vm, region, override))
        return self.result['exit']

    def test_uplink(self):
        gatelib.BOARDS['pi5'].guest()
        self.assertEqual(self.uplink(region='EU868', override=False), 0, self.result)
        self.assertEqual((self.result['deviations'], self.channel.frequency), ([], 868100000))
        self.assertIn('join-accept scheduled +5 s', self.result['checks'][2]['detail'])
        self.assertEqual(self.uplink(region='EU868', rx=6000000), 0)
        # With changed profiles there is an answer, but no pass.
        self.assertEqual(self.uplink(), 3)
        self.assertEqual((len(self.result['deviations']), self.channel.frequency), (1, 902300000))
        self.assertEqual(self.uplink(override=False), 2)
        self.assertIn('radio model runs US915 only', self.open[0])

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


# ---- gate 3

def ip4(source, target, proto, data):
    return (b'\x02' * 12 + b'\x08\0' + struct.pack('>BBHHHBBH4s4s', 0x45, 0, 20 + len(data), 1, 0, 64, proto, 0,
                                                   socket.inet_aton(source), socket.inet_aton(target)) + data)


def udp(source, target, port, data=b'', source_port=5000):
    return ip4(source, target, 17, struct.pack('>HHHH', source_port, port, 8 + len(data), 0) + data)


def tcp(source, target, port, flags):
    return ip4(source, target, 6, struct.pack('>HHIIBBHHH', 5000, port, 1, 0, 0x50, flags, 100, 0, 0))


def lookup(name, target='192.0.2.3'):
    question = b''.join(bytes([len(p)]) + p.encode() for p in name.split('.')) + b'\0\0\1\0\1'
    return udp(ME, target, 53, struct.pack('>HHHHHH', 1, 256, 1, 0, 0, 0) + question)


ME = '192.0.2.15'
QUIET = [udp('0.0.0.0', '255.255.255.255', 67), lookup('0.openwrt.pool.ntp.org'), udp(ME, '203.0.113.5', 123),
         b'\xff' * 12 + b'\x08\x06' + bytes(46), udp(ME, '224.0.0.251', 5353), tcp(ME, '192.0.2.2', 50000, 0x12),
         tcp('192.0.2.2', ME, 1880, 2)]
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
        pcap(vm.capture(1), [*QUIET, *first_boot])
        pcap(vm.capture(2), [*QUIET, *traffic])
        vm.answers['outbound control'] = lambda _: pcap(vm.capture(2), control, 'ab') or ''
        self.gate(lambda g: gate3.outbound(g, vm, 1))
        return self.result['exit']

    def test_quiet_gateway_passes(self):
        self.assertEqual(self.outbound(), 0)
        self.assertEqual(self.result['facts']['scope of the outbound check'], gate3.SCOPE)
        self.assertIn('without a weather location and without a pending support request', gate3.SCOPE)

    def test_every_call_is_red(self):
        calls = {
            'name': lookup('log.example.com'), 'name elsewhere': lookup('0.openwrt.pool.ntp.org.example', '203.0.113.1'),
            'TCP': tcp(ME, '203.0.113.7', 443, 2), 'UDP': udp(ME, '203.0.113.7', 3478),
            'router': udp(ME, '192.0.2.2', 5351), 'ping': ip4(ME, '203.0.113.7', 1, b'\x08' + bytes(7)),
            'neighbour': tcp(ME, '192.0.2.100', 443, 2),
            'IPv6': b'\x02' * 12 + b'\x86\xdd' + struct.pack('>IHBB', 6 << 28, 20, 6, 64)
                    + bytes.fromhex('fe80' + '0' * 27 + '1') + bytes.fromhex('20010db8' + '0' * 23 + '1')
                    + struct.pack('>HHIIBBHHH', 1, 443, 1, 0, 0x50, 2, 1, 0, 0),
        }
        for name, frame in calls.items():
            with self.subTest(name):
                self.assertEqual(self.outbound([frame]), 1)
        self.assertEqual(self.outbound(first_boot=[calls['TCP']]), 1)
        self.assertIn('boot 1: TCP connection to 203.0.113.7:443', self.result['checks'][0]['detail'])

    def test_a_blind_capture_is_no_pass(self):
        self.assertEqual(self.outbound(control=[]), 2)
        self.assertEqual(self.outbound(control=CONTROL[:1]), 2)
        self.assertEqual(self.outbound(**{'default route': ''}), 2)
        self.assertEqual(self.outbound(**{'clean state': '0/1/0'}), 2)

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

            def call(method, path, body=None):
                plain = socket.create_connection(('127.0.0.1', cloud.port), 5)
                link = http.client.HTTPConnection('unused')
                with context.wrap_socket(plain, server_hostname=cloud_server.ADDRESS) as link.sock:
                    link.request(method, path, json.dumps(body or {}), {'Authorization': f'Bearer {cloud.token}'})
                    reply = link.getresponse()
                    return reply.status, json.loads(reply.read())
            gateway = f'/api/v1/sync/gateways/{EUI}'

            def request(_):
                try:
                    status, reply = call('POST', '/auth/local-sync', {
                        'username': cloud.username, 'password': cloud.password, 'gatewayDeviceEui': EUI,
                        'installationUuid': UUID})
                except ssl.SSLError as error:
                    return f'502\n{error.reason}'
                call('GET', gateway + '/pending-commands')
                return f'{status}\n'

            def polled(_):
                """The next poll and answer; what the command did is the zone's new name."""
                command = call('GET', gateway + '/pending-commands')[1]['commands'][0]
                for result in (client or [('ACKED', 'APPLIED')]):
                    call('POST', gateway + '/command-acks', {'acks': [
                        {'commandId': command['commandId'], 'status': result[0], 'result': result[1]}]})
                return command['payload']['values']['name']
            vm = StandInGuest({'link': request, 'link untrusted': request, 'path to test server': '404',
                               'gateway eui': EUI, 'api up': '', 'login': '200\nkept', 'zone': '201\n{}',
                               'zone ids': f'{UUID} {UUID}', 'zone name': 'Renamed by the cloud', 'after answer': '',
                               'ledger': '1/0'} | changes, self.dir)

            real = gatelib.poll

            def poll(test, seconds, step=0.1):
                if cloud.commands and not cloud.acks and client != []:
                    polled(None)
                return real(test, min(seconds, 1), 0.1)
            with mock.patch.object(gatelib, 'poll', poll):
                self.gate(lambda g: (gate3.link if trust else gate3.refused)(g, vm, cloud, *(['pw'] if trust else [])))
            cloud.write_log(self.dir/'log.json')
            log = (self.dir/'log.json').read_text()
            for secret in (cloud.password, cloud.token):
                self.assertNotIn(secret, log + json.dumps(self.result))
        return self.result['exit']

    def test_link_and_command(self):
        self.assertEqual(self.link(), 0, self.result)
        self.assertEqual(len(self.result['checks']), 6)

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

    def test_unknown_certificate(self):
        self.assertEqual(self.link(trust=False), 0, self.result)
        self.assertEqual(self.link(trust=False, **{'link untrusted': '200\n{}'}), 1)
        # Refused, but the server never saw a handshake: some other error, no proof.
        self.assertEqual(self.link(trust=False, **{'link untrusted': '502\n'}), 1)
        self.assertEqual(self.link(trust=False, **{'path to test server': '000'}), 2)


class HostShell:
    """Runs a guest script with this host's sh, its fixed paths moved into a folder."""
    API_WAIT_SECONDS = 1

    def __init__(self, folder, **moved):
        self.folder, self.moved = folder, {'/tmp/osi-gate': f'{folder}/osi-gate', **moved}
        (folder/'bin').mkdir()

    def tool(self, name, text):
        (self.folder/'bin'/name).write_text('#!/bin/sh\n' + text)
        (self.folder/'bin'/name).chmod(0o755)

    def command(self, script, timeout=90):
        for old, new in self.moved.items():
            script = script.replace(old, str(new))
        done = subprocess.run(['sh', '-c', script], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
                              timeout=timeout, env={**os.environ, 'PATH': f'{self.folder}/bin:{os.environ["PATH"]}'})
        return done.returncode, done.stdout.strip()


class Scripts(Case):
    def test_requests(self):
        """Quoting, status, token handling of http(), against the real test server."""
        vm = HostShell(self.dir)
        with cloud_server.CloudServer(self.dir/'server') as cloud:
            cloud.password = """it's "odd" $HOME \\ é"""
            base = f'https://127.0.0.1:{cloud.port}'
            body = {'username': cloud.username, 'password': cloud.password, 'gatewayDeviceEui': EUI}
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

    def test_radio_settings(self):
        vm = HostShell(self.dir, **{'/dev/spidev*': '/dev/null'})
        vm.tool('uci', f'echo "$@" >>{self.dir}/calls\n')
        vm.tool('ubus', f'echo "$@" >>{self.dir}/calls\n')
        self.gate(lambda g: gatelib.configure_radio(vm, g, 'EU868'))
        calls = (self.dir/'calls').read_text().splitlines()
        self.assertEqual(self.open, [])
        self.assertIn('add_list chirpstack.@network[0].enabled_regions=eu868', calls)
        self.assertEqual(calls[-3:], [f'call uci commit {{"config":"{c}"}}' for c in
                                      ('chirpstack-concentratord', 'chirpstack-mqtt-forwarder', 'chirpstack')])

    def test_certificate_exchange(self):
        """The exchanged program differs in one certificate, which verifies the test server."""
        import test_offline
        roots = (gatelib.REPO/gate3.ROOTS).read_bytes()
        program = b'\x7fELF' + os.urandom(5000) + roots + os.urandom(5000)
        root = self.dir/'rootfs'
        test_offline.write(root, 'usr/bin/osi-edge', program, 0o755)
        test_offline.make_image(root, self.dir/'image')
        vm = HostShell(self.dir, **{'/usr/bin/osi-edge': root/'usr/bin/osi-edge', '/etc/init.d/osi-edge restart': 'true',
                                    'http://127.0.0.1:1880/api/me': 'x'})
        vm.tool('curl', 'printf 401\n')
        with cloud_server.CloudServer(self.dir/'server') as cloud:
            self.gate(lambda g: gate3.trust(g, vm, cloud, gatelib.REPO))
            self.assertEqual((self.open, len(self.result['deviations'])), ([], 1))
            new = (root/'usr/bin/osi-edge').read_bytes()
            self.assertEqual(len(new), len(program))
            certificates = new[5004:5004 + len(roots)]
            self.assertEqual(certificates.count(b'-----BEGIN CERT'), roots.count(b'-----BEGIN CERT'))
            context = ssl.create_default_context(cadata=certificates.decode())
            with socket.create_connection(('127.0.0.1', cloud.port), 5) as plain, \
                    context.wrap_socket(plain, server_hostname=cloud_server.ADDRESS) as tls:
                self.assertEqual(tls.getpeercert()['subjectAltName'], (('IP Address', cloud_server.ADDRESS),))


if __name__ == '__main__':
    unittest.main()
