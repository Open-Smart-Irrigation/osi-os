"""The entry script with small stand-in gates."""
import contextlib
import io
import json
import tempfile
import unittest
from pathlib import Path

import gatelib
import run_gates

SCRIPT = '''import argparse, json, pathlib, sys
p = argparse.ArgumentParser()
for name in ('--image', '--board', '--out', '--note'): p.add_argument(name)
a = p.parse_args(); out = pathlib.Path(a.out); out.mkdir()
code, image, extra = {code}, {image!r}, {extra}
import hashlib
r = dict(gate={gate!r}, board=a.board, exit=code, not_judged=[], deviations=[],
         status={status!r}, image_sha256=image or hashlib.sha256(open(a.image, 'rb').read()).hexdigest(),
         checks=[dict(name='c', ok={ok}, detail=a.note or '')])
r.update(extra)
if {write}: (out/'result.json').write_text(json.dumps(r))
sys.exit(code)
'''


class Runner(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(dir=Path.cwd())
        self.addCleanup(folder.cleanup)
        self.dir, self.runs = Path(folder.name), 0
        (self.dir/'image').write_bytes(b'image')
        for *_, script, _ in run_gates.GATES:
            self.script(script)

    def script(self, name, code=0, ok=True, image='', extra=None, write=True):
        key = next(k for k, _, script, _ in run_gates.GATES if script == name)
        (self.dir/name).write_text(SCRIPT.format(gate=f'{key} stand-in', status=gatelib.STATUS.get(code), code=code,
                                                 ok=ok, image=image, extra=extra or {}, write=write))

    def run_all(self, only=None, extra=None):
        self.runs += 1
        out = self.dir/f'out{self.runs}'
        with contextlib.redirect_stdout(io.StringIO()):
            code = run_gates.run(self.dir/'image', 'pi5', out, only, extra, self.dir)
        self.table = (out/'results.md').read_text()
        rows = json.loads((out/'results.json').read_text())['gates']
        self.rows = {r['gate'].split()[0]: r for r in rows}
        return code

    def test_all_pass(self):
        self.assertEqual(self.run_all(extra={'2': ['--note', 'heard']}), 0)
        self.assertIn(gatelib.sha256(self.dir/'image'), self.table)
        self.assertEqual({r['status'] for r in self.rows.values()}, {'pass'})
        self.assertIn('heard', (self.dir/'out1/gate-2/result.json').read_text())

    def test_first_red_gate_stops(self):
        self.script('gate3_outbound_and_link.py', 1, False)
        self.assertEqual(self.run_all(), 1)
        self.assertEqual([self.rows[k]['status'] for k in '1234567'],
                         ['pass', 'pass', 'fail', *['not run'] * 4])
        self.assertFalse((self.dir/'out1/gate-4').exists())

    def test_red_extra_check_is_red_but_does_not_stop(self):
        self.script('check_card_sheet.py', 1, False)
        self.assertEqual(self.run_all(), 1)
        self.assertEqual(self.rows['7']['status'], 'pass')

    def test_no_pass_without_all_seven(self):
        self.script('gate5_timers.py', 2)
        self.assertEqual(self.run_all(), 2)
        self.assertEqual(self.rows['7']['status'], 'pass')
        self.script('gate5_timers.py')
        (self.dir/'gate4_card_import.py').unlink()
        self.assertEqual(self.run_all(), 2)
        self.assertEqual(self.rows['4']['notes'], 'gate4_card_import.py does not exist')
        self.assertEqual(self.run_all(only={'1'}), 2)

    def test_a_result_that_does_not_fit_is_no_pass(self):
        for name, change in {'other image': {'image': '0' * 64}, 'no file': {'write': False}, 'red check': {'ok': False},
                             'crash': {'code': 7}, 'red without a red check': {'code': 1},
                             'no checks': {'extra': {'checks': []}},
                             'other board': {'extra': {'board': 'pi4'}},
                             'not judged': {'extra': {'not_judged': [{'name': 'link', 'reason': 'no answer'}]}},
                             'no list of what was not judged': {'extra': {'not_judged': None}},
                             'other status': {'extra': {'status': 'could not judge'}},
                             'other exit': {'extra': {'exit': 2}},
                             'other gate': {'extra': {'gate': '2 stand-in'}},
                             'a change under a pass': {'extra': {'deviations': ['profiles changed']}},
                             'a test link under a pass': {'extra': {'allowed_changes': [{'kind': 'test link', 'text': 'x'}]}},
                             'test link without one': {'code': 4},
                             'changed without a change': {'code': 3}}.items():
            with self.subTest(name):
                self.script('gate1_zero_node.py', **change)
                self.assertEqual(self.run_all(), 2)
                self.assertEqual(self.rows['1']['status'], 'could not judge')

    def test_changes_and_findings_are_in_the_table(self):
        self.script('gate2_fresh_boot.py', 3, extra={'deviations': ['profiles | changed'],
                                                     'findings': ['nobody says so']})
        self.assertEqual(self.run_all(), 3)
        self.assertEqual((self.rows['2']['status'], self.rows['7']['status']), ('passed with changes', 'pass'))
        self.assertIn('# Emulator gates: passed with changes', self.table)
        self.assertIn('changed: profiles \\| changed; finding: nobody says so', self.table)
        # One gate without an answer weighs more than a change, a red one most.
        self.script('gate5_timers.py', 2)
        self.assertEqual(self.run_all(), 2)
        self.script('gate5_timers.py', 1, False)
        self.assertEqual(self.run_all(), 1)

    def test_a_test_link_is_never_a_plain_pass(self):
        link = {'allowed_changes': [{'kind': 'test link', 'text': 'nginx file'}]}
        for script in ('gate5_timers.py', 'gate6_interrupted_command.py', 'gate7_power_cut.py'):
            self.script(script, 4, extra=link)
        self.assertEqual(self.run_all(), 4)
        self.assertEqual(self.rows['5']['status'], 'pass with test link')
        self.assertIn('# Emulator gates: pass with test link', self.table)
        self.assertIn('test link: nginx file', self.table)
        # An extra check with a test link is no plain pass either.
        for script in ('gate5_timers.py', 'gate6_interrupted_command.py', 'gate7_power_cut.py'):
            self.script(script)
        self.script('check_card_sheet.py', 4, extra=link)
        self.assertEqual(self.run_all(), 4)
        # A change nobody agreed to, such as rewritten profiles, weighs more.
        self.script('gate6_interrupted_command.py', 3, extra={**link, 'deviations': ['profiles rewritten']})
        self.assertEqual(self.run_all(), 3)

    def test_an_allowed_change_is_named_and_passes(self):
        self.script('gate3_outbound_and_link.py', extra={'allowed_changes': [{'kind': 'agreed', 'text': 'certificate'}]})
        self.assertEqual(self.run_all(), 0)
        self.assertIn('agreed: certificate', self.table)


if __name__ == '__main__':
    unittest.main()
