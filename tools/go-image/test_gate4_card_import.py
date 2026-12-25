"""Host tests of gate 4: which result a row gets, and that no imported card boots on an image without guards."""
from concurrent.futures import ThreadPoolExecutor
import contextlib
import io
import json
from pathlib import Path
import random
import socket
import sqlite3
import sys
import tempfile
import types
import unittest
from unittest import mock

import cloud_server
import gate4_card_import as gate4
import gatelib
import import_farm as farm
import import_gateway
import import_go_guards
import import_guards
import import_rows
import make_source_card
from gatelib import NotJudged


class Rows(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(prefix='gate4-')
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.gate = gatelib.Gate('4 card import', gatelib.BOARDS['pi5'], self.folder/'image', self.folder/'out')
        self.gate.out.mkdir(exist_ok=True)

    def run_row(self, function):
        with mock.patch.dict(import_rows.ROWS, {'x': function}):
            return gate4.run_rows(self.gate, types.SimpleNamespace(gate=self.gate), ['x'])['x']

    def test_every_row_has_a_function_and_an_order(self):
        self.assertEqual({*gate4.ORDER, *gate4.STARTUP, *gate4.LONG}, set(import_rows.ROWS))
        self.assertEqual(len(gate4.ORDER), len(set(gate4.ORDER)))

    def test_results(self):
        def raises(error):
            def row(b):
                b.gate.check('before', True)
                raise error
            return row

        def both(b):
            b.gate.check('wrong', False)
            b.gate.cannot_judge('rest', 'no reason')
        self.assertEqual(self.run_row(lambda b: b.gate.check('good', True)), 'passed')
        self.assertEqual(self.run_row(lambda b: b.gate.check('bad', False)), 'failed')
        self.assertEqual(self.run_row(both), 'failed')
        self.assertEqual(self.run_row(lambda b: None), 'not judged')
        self.assertEqual(self.run_row(raises(NotJudged('no answer'))), 'not judged')
        self.assertEqual(self.run_row(raises(KeyError('harness'))), 'not judged')


class HeldWindow(unittest.TestCase):
    """Row 17 looks at the queue from before the wait for the valve clock to the end of the window."""
    setUp = Rows.setUp

    def window(self, at=None, ready=0):
        """The checks that failed when a held program queues one frame at this moment of the window."""
        queue = [ready]

        def moment(name):
            queue[0] += name == at
        b = types.SimpleNamespace(gate=self.gate, real_service=True)
        with mock.patch.multiple(import_rows.guest, farm_counts=lambda vm: ['users=2', f'schedule=x/{len(self.gate.checks)}', f'queue={queue[0]}']), \
                mock.patch.multiple(import_rows, whole_farm=lambda vm: 'same', sql=lambda *_: str(len(self.gate.checks)),
                                    make_due=lambda *_: moment('making it due') or (lambda: moment('due'))), \
                mock.patch.object(import_rows.time, 'sleep', side_effect=lambda _: moment('wait')), \
                contextlib.redirect_stdout(io.StringIO()):
            import_rows.nothing_due(b, None, mock.Mock(), mock.Mock(listen=lambda _: [], frames=[]), 'held', ())
        return [c['name'] for c in self.gate.checks if not c['ok']]

    def test_a_frame_queued_at_any_moment_is_seen(self):
        due = 'held: due times pass without a row, a schedule change or a queued frame'
        for at in ('wait', 'making it due', 'due'):
            with self.subTest(at):
                self.setUp()
                self.assertEqual(self.window(at), [due])
        self.setUp()
        self.assertEqual(self.window(ready=1), ['held: no frame waits in the queue'])


# A small osi-edge: it holds an import and knows the age of a command, unless a word on its first line says otherwise.
EDGE = """# WITHOUT
import contextlib, datetime, http.server, json, socket, socketserver, sqlite3, sys, threading, time, urllib.request
from pathlib import Path
root, port, cloud, broker, own = Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3], int(sys.argv[4]), int(sys.argv[5])
without = open(__file__).readline()
held = (root/'etc/osi-import.hold').exists() and 'held' not in without
class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_): pass
    def do_POST(self):
        self.rfile.read(int(self.headers['Content-Length']))
        data = json.dumps({'error': 'import_held'} if held else {'message': 'closed'}).encode()
        self.send_response(409 if held else 403)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)
if 'slow' in without: time.sleep(9)
server = http.server.ThreadingHTTPServer(('127.0.0.1', port), Handler)
threading.Thread(target=server.serve_forever, daemon=True).start()
time.sleep(0.5)
def say(topic):
    if held and 'no file' in without: return
    with (root/'osi-gate-heard').open('a') as f: f.write(f'{time.time()} {topic}\\n')
class OwnBroker(socketserver.BaseRequestHandler):       # with its subscriber
    def handle(self):
        self.request.recv(99)
        self.request.sendall(b'\\x20\\x02\\x00\\x00')
        sent = self.request.recv(99)
        if not (held and 'deaf' in without): say(sent[4:4 + sent[3]].decode())
threading.Thread(target=socketserver.TCPServer(('127.0.0.1', own), OwnBroker).serve_forever, daemon=True).start()
if not (held and 'unready' in without): say('osi-gate-ready')
db = sqlite3.connect(root/'data/db/farming.db')
if held and 'says' in without or not held and 'quiet' not in without: say('application/x/device/y/command/down')
def work(statement="INSERT INTO irrigation_events(user_id,irrigation_zone_id,action) VALUES(1,1,'OPEN')"):
    with contextlib.closing(sqlite3.connect(root/'data/db/farming.db')) as db, db: db.execute(statement)
if held and 'works' in without or not held and not any(w in without for w in ('idle', 'tardy', 'drops')): work()
if held and 'changes' in without: work("UPDATE valve_actuation_expectations SET reconciliation_state='OBSERVED_OPEN'")
if held and 'fires' in without: work("UPDATE valve_schedules SET once_state='FIRED' WHERE kind='ONCE'")
if not held and 'drops' in without: work("DELETE FROM valve_schedule_pushes WHERE push_id='gate-clear-1'")
if not held and 'tardy' in without: threading.Timer(5, work).start()
def connect(): socket.create_connection(('127.0.0.1', broker)).close()
if not held and 'late' in without: threading.Timer(5, connect).start()
elif not held or 'broker' in without: connect()
if held and 'polls' not in without: time.sleep(60)
token, = db.execute("SELECT server_sync_token FROM users WHERE auth_mode='server'").fetchone()
confirmed = root/'data/osi-import/confirmed.json'
at = lambda text: datetime.datetime.fromisoformat(text.replace('Z', '+00:00')).timestamp()
since = at(json.loads(confirmed.read_text())['confirmedAt']) + 60 if confirmed.exists() else 0
request = urllib.request.Request(cloud + '/api/v1/sync/gateways/x/pending-commands', headers={'Authorization': 'Bearer ' + token})
for command in json.loads(urllib.request.urlopen(request).read())['commands']:
    if 'schedule_uuid' not in command['payload']: continue
    old = at(command['createdAt']) <= since and 'age' not in without
    if not old:
        db.execute("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled)"
                   " VALUES(?,?,'WEEKLY',127,'05:30',20,'Europe/Zurich',0)", (command['payload']['schedule_uuid'], command['payload']['device_eui']))
    db.execute("INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES(?,?,'x')", (str(command['commandId']), json.dumps(
        {'commandId': command['commandId'], 'reason': 'issued_before_import' if old else None})))
    db.commit()
time.sleep(60)
"""


PORTS = iter(random.sample(range(20000, 32000), 12000))


def free_ports(number):
    """Free ports below 32768, each given out once: two cards are watched at the same time. The kernel gives the ports above to connecting clients,
    and one of those could hold a port until its server opens it."""
    found = []
    for port in PORTS:
        with contextlib.suppress(OSError), socket.socket() as s:
            s.bind(('127.0.0.1', port))
            found.append(port)
        if len(found) == number:
            return found
    raise OSError('no free ports')


def small_catalogue(path, regions=('EU868', 'US915'), class_c=1):
    """A ChirpStack 4.12.1 database with one template for each of these regions."""
    farm.make_chirpstack(path)
    with contextlib.closing(sqlite3.connect(path)) as db, db:
        columns = [r[1] for r in db.execute('PRAGMA table_info(device_profile_template)')]
        for number, region in enumerate(regions):
            row = dict.fromkeys(columns, 0) | {'id': f'x-{number}', 'region': region, 'supports_class_c': class_c}
            db.execute(f"INSERT INTO device_profile_template VALUES({','.join('?' * len(row))})", tuple(row.values()))
    return path


class NoCardWithoutGuards(unittest.TestCase):
    """The whole gate against an image whose start-up is good and whose osi-edge is not: no card may be written."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory(prefix='gate4-')
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.program = self.folder/'root/usr/bin/osi-edge'
        self.program.parent.mkdir(parents=True)
        (self.folder/'image').write_bytes(b'image')
        self.catalogue = small_catalogue(self.folder/'catalogue.sqlite')
        self.unpacked, self.cards, self.left, self.start_up = lambda image: None, set(), None, import_guards.START_UP

    def run_gate(self, program=None, named=None, rows=('cut a', '8', '12')):
        """(exit code, cards written, guests started, why it was not judged)."""
        if program is not None:
            self.program.write_text(program)
        if named is None:
            named = gatelib.sha256(self.program)

        def observe(rootfs, kind, folder):
            port, cloud, broker, own = free_ports(4)
            return import_go_guards.observe(kind, folder, lambda root: [
                sys.executable, self.program, root, str(port), f'http://127.0.0.1:{cloud}', str(broker), str(own)],
                port, cloud, broker, own)
        def unpack(image, folder):
            self.unpacked(image)
            return self.folder/'root'

        def card(image, *_, **__):
            self.cards.add(Path(image).read_bytes())
            raise RuntimeError('a card is written')
        out = Path(tempfile.mkdtemp(dir=self.folder))
        with mock.patch.object(gate4.import_card, 'unpack_root', side_effect=unpack), \
                mock.patch.object(gate4.import_card, 'write_card', side_effect=card) as write, \
                mock.patch.object(gate4.gatelib, 'start_guest', side_effect=RuntimeError('a guest starts')) as start, \
                mock.patch.multiple(import_guards, words_missing=lambda _: [], foreign=lambda *_: [], wrong_answers=lambda _: []), \
                mock.patch.object(farm, 'TEMPLATES', 2), \
                mock.patch.multiple(import_go_guards, observe_apart=observe, START_SECONDS=15, WATCH_SECONDS=7), \
                contextlib.redirect_stdout(io.StringIO()):
            code = gate4.main(['--image', str(self.folder/'image'), '--board', 'pi5', '--out', str(out/'run'),
                               *(['--start-up', self.start_up] if self.start_up else []),
                               *(['--edge-sha256', named] if named else []),
                               *(['--catalogue', str(self.catalogue)] if self.catalogue else []), '--rows', *rows])
        result, self.left = json.loads((out/'run/result.json').read_text()), (out/'run/scratch').exists()
        return code, write.call_count, start.call_count, str(result['not_judged'])

    def refused(self, reason, *arguments):
        code, written, started, why = self.run_gate(*arguments)
        self.assertEqual((code, written, started), (2, 0, 0), why)
        self.assertIn('no card was written and nothing was booted', why)
        self.assertIn(reason, why)

    def test_an_osi_edge_without_the_held_guard(self):
        self.refused('does not obey the held state', EDGE.replace('WITHOUT', 'held'))

    def test_an_osi_edge_without_the_age_guard(self):
        self.refused('does not refuse a cloud command from before', EDGE.replace('WITHOUT', 'age'))

    def test_a_held_osi_edge_that_starts_slowly_and_then_asks_the_server(self):
        self.refused(', 1 request(s) to the server', EDGE.replace('WITHOUT', 'slow polls'))

    def test_a_held_osi_edge_that_connects_to_the_broker(self):
        self.refused(', 0 request(s) to the server, 1 connection(s) to the broker', EDGE.replace('WITHOUT', 'broker'))

    def test_a_held_osi_edge_that_publishes_on_the_own_broker(self):
        self.refused("1 message(s) on the own broker ['application/x/device/y/command/down'], rows added or changed {}", EDGE.replace('WITHOUT', 'says'))

    def test_a_held_osi_edge_whose_scheduler_works(self):
        for word, rows in (('works', {'irrigation_events': 1}), ('changes', {'valve_actuation_expectations': 0}),
                           ('fires', {'valve_schedules': 0})):
            with self.subTest(word):
                self.refused(f'0 message(s) on the own broker [], rows added or changed {rows}', EDGE.replace('WITHOUT', word))

    def test_an_own_broker_nobody_listened_to_up_to_the_end(self):
        for word in ('no file', 'unready', 'deaf'):
            with self.subTest(word):
                self.refused('nobody listened on the own broker of the held gateway', EDGE.replace('WITHOUT', word))

    def test_a_proof_that_ends_too_soon_or_sees_nothing_of_a_released_gateway(self):
        for word, what in (('late', 'the broker did not see a confirmed gateway connect in time'),
                           ('quiet', "the gateway's own broker did not see a confirmed gateway publish in time"),
                           *((word, 'a confirmed gateway wrote no row for the opening that was due in time')
                             for word in ('idle', 'tardy', 'drops'))):
            with self.subTest(word):
                self.refused('the proof itself: ' + what, EDGE.replace('WITHOUT', word))

    def test_no_commit_named(self):
        self.start_up = None
        self.refused('the commit the image was built from (--start-up)', EDGE)

    def test_a_file_that_only_has_the_two_names(self):
        self.refused('osi-edge does not run', 'import_held\nissued_before_import\n')

    def test_a_program_that_is_not_the_accepted_one_or_none_is_named(self):
        self.refused('the accepted osi-edge', EDGE, 'ab' * 32)
        self.refused('--edge-sha256', EDGE, '')

    def test_no_program(self):
        self.refused('/usr/bin/osi-edge', None, 'ab' * 32)

    def test_control_with_both_guards_cards_are_written(self):
        code, written, _, why = self.run_gate(EDGE)
        self.assertGreater(written, 0, why)
        self.assertNotIn('no card was written', why)

    def test_cards_are_written_from_the_bytes_that_were_checked(self):
        checked = []

        def swap(image):
            checked.append(Path(image).read_bytes())
            (self.folder/'image').write_bytes(b'another image')
        self.unpacked = swap
        _, written, _, why = self.run_gate(EDGE)
        self.assertGreater(written, 0, why)
        self.assertEqual((checked, self.cards, self.left), ([b'image'], {b'image'}, False))

    def test_an_image_that_changes_while_it_is_copied(self):
        def expand(image, target):
            target.write_bytes(Path(image).read_bytes())
            Path(image).write_bytes(b'another image')
        with mock.patch.object(gate4.import_card, 'expand_image', side_effect=expand):
            code, written, started, why = self.run_gate(EDGE)
        self.assertEqual((code, written, started, self.left), (2, 0, 0, False), why)
        self.assertIn('the image changed while it was copied', why)

    def test_an_image_that_cannot_be_unpacked_leaves_no_copy(self):
        def broken(image):
            raise NotJudged('the image cannot be unpacked')
        self.unpacked = broken
        code, written, started, why = self.run_gate(EDGE)
        self.assertEqual((code, written, started, self.left), (2, 0, 0, False), why)

    def test_no_card_without_the_profile_catalogue(self):
        for name, catalogue in {
                'none is named': None, 'no file': self.folder/'nobody',
                'no templates': small_catalogue(self.folder/'empty.sqlite', ()),
                'too few': small_catalogue(self.folder/'one.sqlite', ('US915',)),
                'EU868 only': small_catalogue(self.folder/'eu.sqlite', ('EU868', 'EU868')),
                'no Class C': small_catalogue(self.folder/'a.sqlite', class_c=0), 'no database': self.program}.items():
            with self.subTest(name):
                self.catalogue = catalogue
                code, written, started, why = self.run_gate(EDGE)
                self.assertEqual((code, written, started), (2, 0, 0), why)
                self.assertIn('would lack its profile catalogue', why)

    def test_a_guard_the_start_up_lacks(self):
        self.program.write_text(EDGE)
        with mock.patch.object(import_guards, 'missing', return_value=['the guard in /etc/init.d/osi-edge']):
            self.refused('/etc/init.d/osi-edge')

    def test_no_option_goes_around_the_guards(self):
        for words in (['--rootfs', '/'], ['--break', 'x']):
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                gate4.main(['--image', 'x', '--board', 'pi5', '--out', 'x', *words])



class SourceCard(unittest.TestCase):
    """A booted 0.9 guest counts as a source card only with its whole profile catalogue."""

    def wait(self, marked, found):
        gate = types.SimpleNamespace(checks=[], fact=lambda *_: None)
        gate.check = lambda name, ok, detail='': gate.checks.append(ok) or ok
        with mock.patch.multiple(make_source_card, ask=lambda *_: (0 if marked else 1, ''), sql=lambda *_: str(found),
                                 CATALOGUE_SECONDS=0):
            make_source_card.catalogue(gate, None)
        return gate.checks

    def test_the_whole_catalogue(self):
        self.assertEqual(self.wait(True, farm.TEMPLATES), [True])

    def test_an_import_that_did_not_end_or_is_not_whole(self):
        for marked, found in ((False, farm.TEMPLATES), (True, farm.TEMPLATES - 1), (True, 0)):
            with self.subTest(marked=marked, found=found), self.assertRaises(NotJudged):
                self.wait(marked, found)

    def test_a_database_that_is_read_with_its_open_log(self):
        with tempfile.TemporaryDirectory() as folder, mock.patch.object(farm, 'TEMPLATES', 2):
            good, card = small_catalogue(Path(folder)/'good'), Path(folder)/'card'
            farm.make_chirpstack(card)
            with contextlib.closing(sqlite3.connect(card)) as db:
                db.execute('PRAGMA journal_mode=WAL')
                db.execute('ATTACH ? AS source', (str(good),))
                db.execute('INSERT INTO main.device_profile_template SELECT * FROM source.device_profile_template')
                db.commit()
                copy = Path(folder)/'copy'
                for tail in ('', '-wal'):
                    Path(f'{copy}{tail}').write_bytes(Path(f'{card}{tail}').read_bytes())
            self.assertEqual(farm.wrong_catalogue(copy), '')
            Path(f'{copy}-wal').unlink()
            self.assertIn('has 0 profile templates', farm.wrong_catalogue(copy))


class WayToTheServer(unittest.TestCase):
    def test_no_request_is_lost(self):
        """The stand-in's end of the way to the test server: each of many requests at once gets its answer."""
        with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as folder, cloud_server.CloudServer(Path(folder)/'server') as cloud:
            way = types.SimpleNamespace(cloud=cloud, air=Path(folder), carried=0)
            uplink = import_gateway.Gateway.pipe(way, 'cloud', True)

            def ask(number):
                with socket.socket(socket.AF_UNIX) as one:
                    one.settimeout(20)
                    one.connect(f'{folder}/cloud')
                    one.sendall(f'GET /{number} HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n'.encode())
                    try:
                        return one.recv(100).startswith(b'HTTP/1.1 ')
                    except TimeoutError:
                        return False
            try:
                with ThreadPoolExecutor(4) as pool:
                    answers = list(pool.map(ask, range(400)))
            finally:
                uplink.shutdown()
                uplink.server_close()
            self.assertEqual(answers.count(False), 0)
            self.assertEqual({r['path'] for r in cloud.requests}, {f'/{n}' for n in range(400)})


if __name__ == '__main__':
    unittest.main()
