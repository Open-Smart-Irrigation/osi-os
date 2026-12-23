"""Host tests of gate 4: which result a row gets, and that no imported card boots on an image without guards."""
import contextlib
import io
import json
from pathlib import Path
import socket
import sys
import tempfile
import types
import unittest
from unittest import mock

import gate4_card_import as gate4
import gatelib
import import_go_guards
import import_guards
import import_rows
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


# A small osi-edge: it holds an import and knows the age of a command, unless a word on its first line says otherwise.
EDGE = """# WITHOUT
import datetime, http.server, json, sqlite3, sys, threading, time, urllib.request
from pathlib import Path
root, port, cloud = Path(sys.argv[1]), int(sys.argv[2]), sys.argv[3]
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
server = http.server.ThreadingHTTPServer(('127.0.0.1', port), Handler)
threading.Thread(target=server.serve_forever, daemon=True).start()
time.sleep(0.5)
if held: time.sleep(60)
db = sqlite3.connect(root/'data/db/farming.db')
token, = db.execute("SELECT server_sync_token FROM users WHERE auth_mode='server'").fetchone()
confirmed = root/'data/osi-import/confirmed.json'
at = lambda text: datetime.datetime.fromisoformat(text.replace('Z', '+00:00')).timestamp()
since = at(json.loads(confirmed.read_text())['confirmedAt']) + 60 if confirmed.exists() else 0
request = urllib.request.Request(cloud + '/api/v1/sync/gateways/x/pending-commands', headers={'Authorization': 'Bearer ' + token})
for command in json.loads(urllib.request.urlopen(request).read())['commands']:
    old = at(command['createdAt']) <= since and 'age' not in without
    if not old:
        db.execute("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled)"
                   " VALUES(?,?,'WEEKLY',127,'05:30',20,'Europe/Zurich',0)", (command['payload']['schedule_uuid'], command['payload']['device_eui']))
    db.execute("INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES(?,?,'x')", (str(command['commandId']), json.dumps(
        {'commandId': command['commandId'], 'reason': 'issued_before_import' if old else None})))
    db.commit()
time.sleep(60)
"""


def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


class NoCardWithoutGuards(unittest.TestCase):
    """The whole gate against an image whose start-up is good and whose osi-edge is not: no card may be written."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory(prefix='gate4-')
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.program = self.folder/'root/usr/bin/osi-edge'
        self.program.parent.mkdir(parents=True)
        (self.folder/'image').write_bytes(b'image')

    def run_gate(self, program=None, named=None, rows=('cut a', '8', '12')):
        """(exit code, cards written, guests started, why it was not judged)."""
        if program is not None:
            self.program.write_text(program)
        if named is None:
            named = gatelib.sha256(self.program)

        def observe(rootfs, kind, folder):
            port, cloud = free_port(), free_port()
            return import_go_guards.observe(kind, folder, lambda root: [
                sys.executable, self.program, root, str(port), f'http://127.0.0.1:{cloud}'], port, cloud)
        out = Path(tempfile.mkdtemp(dir=self.folder))
        with mock.patch.object(gate4.import_card, 'unpack_root', return_value=self.folder/'root'), \
                mock.patch.object(gate4.import_card, 'write_card', side_effect=RuntimeError('a card is written')) as write, \
                mock.patch.object(gate4.gatelib, 'start_guest', side_effect=RuntimeError('a guest starts')) as start, \
                mock.patch.multiple(import_guards, words_missing=lambda _: [], foreign=lambda *_: [], wrong_answers=lambda _: []), \
                mock.patch.multiple(import_go_guards, observe_apart=observe, START_SECONDS=15, WATCH_SECONDS=7), \
                contextlib.redirect_stdout(io.StringIO()):
            code = gate4.main(['--image', str(self.folder/'image'), '--board', 'pi5', '--out', str(out/'run'),
                               *(['--edge-sha256', named] if named else []), '--rows', *rows])
        result = json.loads((out/'run/result.json').read_text())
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

    def test_a_guard_the_start_up_lacks(self):
        self.program.write_text(EDGE)
        with mock.patch.object(import_guards, 'missing', return_value=['the guard in /etc/init.d/osi-edge']):
            self.refused('/etc/init.d/osi-edge')

    def test_no_option_goes_around_the_guards(self):
        for words in (['--rootfs', '/'], ['--break', 'x']):
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                gate4.main(['--image', 'x', '--board', 'pi5', '--out', 'x', *words])


if __name__ == '__main__':
    unittest.main()
