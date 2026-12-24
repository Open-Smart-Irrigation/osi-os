"""The judgements of the start-up rows of gate 4, on answers written by hand. Nothing is booted."""
from contextlib import nullcontext
import json
from pathlib import Path
import tempfile
import types
import unittest
from unittest import mock

from gatelib import NotJudged
import import_rows as rows
import import_startup as startup

BEACON = bytes.fromhex('0000000002cca27e')      # the example in the source of the concentratord


class Bench:
    STEP, STOPPED_SECONDS, STOP_GRACE = 0, 20, 12

    def __init__(self):
        self.gate = types.SimpleNamespace(fact=lambda *_: None)


class Answers:
    """A guest that answers by the label of the question."""

    def __init__(self, follow, instances=None, ports=''):
        listed = {'chirpstack': {'instances': instances or {}}}
        self.answers = {'refusal time': follow, 'uptime': '130', 'line of the script': '0',
                        'after the refusal': f'{follow}\n===\n{json.dumps(listed)}\n===\n{ports}\n===\n0'}

    def command(self, script, timeout=90):
        return 0, self.answers[script.partition('\n')[0].removeprefix('# gate:')]


def followed(*processes):
    """100 is the moment of the refusal, 125 the last look."""
    lines = [f'sample {n}' for n in range(90, 126)] + ['refused 100']
    return '\n'.join(lines + [f'process {when} {pid} {born}' for when, pid, born in processes])


class Survivors(unittest.TestCase):
    def left(self, *answers):
        clock, answers = iter(range(0, 9000, 5)), list(answers)
        def instances(*_):
            return answers.pop(0) if len(answers) > 1 else answers[0]
        with mock.patch.object(startup, 'instances', instances), mock.patch.object(startup.time, 'sleep'), \
                mock.patch.object(startup.time, 'monotonic', lambda: next(clock)):
            return startup.survivors(types.SimpleNamespace(RESPAWN_SECONDS=8), None, ['x'], {'x': '/usr/bin/x'})

    THERE, GONE = ({'x': [(7, '/usr/bin/x')]}, ' 7 root /usr/bin/x -c y\n'), ({'x': []}, '')

    def test_an_instance_that_never_ends_is_seen(self):
        # It uses up the whole time that a process gets to end by itself.
        self.assertEqual(self.left(self.THERE), ['instance x', 'process x'])

    def test_one_that_comes_back_is_seen_and_one_that_ends_is_not(self):
        self.assertEqual(self.left(self.GONE, self.GONE, self.THERE, self.GONE), ['instance x', 'process x'])
        self.assertEqual(self.left(self.THERE, self.GONE), [])


class CutConfirmation(unittest.TestCase):
    """A cut in the confirmation counts only when the guest itself showed the moment."""

    def run_cut(self, told, state=rows.HELD_STATE, frames=(), tries=()):
        gate = types.SimpleNamespace(checks={}, unjudged=[], fact=lambda *_: None)
        gate.check = lambda name, ok, detail='': gate.checks.update({name: bool(ok)})
        gate.cannot_judge = lambda name, _: gate.unjudged.append(name)
        looked = types.SimpleNamespace(card=types.SimpleNamespace(import_hold=True), state=state, running=set())
        b = types.SimpleNamespace(gate=gate, TRIES=2, POLL_SECONDS=0, root=lambda *_: None, guest=lambda *_, **__: nullcontext(),
                                  cloud=nullcontext)
        self.order = []
        outside = types.SimpleNamespace(silent=lambda g, name: g.check(name + ': the way out', not tries),
                                        keep=lambda: self.order.append('messages read'))
        guest = types.SimpleNamespace(
            synchronize=lambda _: None, confirmation=lambda _: (200, {'digest': 'x'}), look=lambda _: looked,
            settle=lambda *_: looked, sampler_works=lambda *_: None, Outside=lambda *_: outside,
            Air=lambda _: types.SimpleNamespace(frames=frames, listen=lambda _: frames))
        quiet = {name: mock.DEFAULT for name in ('held', 'signed_in', 'again', 'confirm', 'radio_seen')}
        with mock.patch.multiple(rows, guest=guest, must=lambda *_: told, **quiet) as made:
            made['again'].side_effect = lambda *_, **__: self.order.append('cut')
            rows.cut_confirmation(b, 'folder')
        return gate, made

    def test_a_missed_moment_is_not_judged(self):
        gate, made = self.run_cut('released 12\nState:\tT (stopped)')
        self.assertEqual((gate.checks, gate.unjudged), ({}, ['cut at: folder']))
        self.assertEqual((made['held'].call_count, made['again'].call_count), (2, 0))

    def test_what_comes_up_after_the_cut_is_judged(self):
        told = 'folder 12\nState:\tT (stopped)'
        self.assertTrue(all(self.run_cut(told)[0].checks.values()))
        self.assertEqual(self.order, ['messages read', 'cut'])
        # Such a card cannot be released, so nothing shows that a frame would have been seen.
        gate, _ = self.run_cut(told, state=rows.INVALID)
        self.assertTrue(all(gate.checks.values()))
        self.assertEqual(gate.unjudged, ['cut at: folder: no frame'])
        for wrong in (dict(state=rows.CONFIRMED_STATE), dict(frames=(b'x',)), dict(tries=('a name lookup',))):
            self.assertEqual(list(self.run_cut(told, **wrong)[0].checks.values()).count(False), 1)
        self.assertIn(False, self.run_cut('folder 12\nState:\tS (sleeping)')[0].checks.values())


class StillThere(unittest.TestCase):
    def left(self, *arguments, **options):
        return startup.still_there(Bench(), Answers(*arguments, **options), 'case')

    def test_a_process_that_ends_after_the_refusal_is_no_fault(self):
        self.assertEqual(self.left(followed((95, 7, 500), (104, 7, 500))), [])

    def test_what_stays_or_comes_back_is_seen(self):
        for name, answer in {
                'stays': self.left(followed((95, 7, 500), (125, 7, 500))),
                'a second one, although it ends again': self.left(followed((95, 7, 500), (106, 9, 10600))),
                'an instance': self.left(followed(), {'instance1': {'running': True}}),
                'a port': self.left(followed(), ports='00000000:1F90')}.items():
            with self.subTest(name):
                self.assertEqual(len(answer), 1)

    def test_an_instance_that_does_not_run_is_no_fault(self):
        self.assertEqual(self.left(followed(), {'instance1': {'running': False}}), [])

    def test_too_few_looks_are_not_judged(self):
        with self.assertRaises(NotJudged):
            self.left('refused 100\nsample 101\nsample 125')


class Beacons(unittest.TestCase):
    def test_a_beacon_and_what_is_none(self):
        self.assertEqual(startup.beacon([b'\x60\x01\x02', BEACON, BEACON[:-1] + b'\0', b'\1' + BEACON[1:]], 2), [BEACON])
        self.assertEqual(startup.beacon([BEACON], 5), [])

    def test_the_size_of_the_spare_bytes_comes_from_the_region_file(self):
        self.assertEqual(startup.spare_bytes('[gateway.beacon] compulsory_rfu_size=5'), 5)


class PrivateCopies(unittest.TestCase):
    def test_a_script_without_the_words_is_not_judged(self):
        with tempfile.TemporaryDirectory() as folder:
            bench = types.SimpleNamespace(image_root=Path(folder))
            path = Path(folder)/startup.STAGE_A
            path.parent.mkdir(parents=True)
            path.write_text('MIGRATION_LIMIT=60\n')
            with self.assertRaises(NotJudged):
                startup.private_copy(bench, startup.STAGE_A, ('MIGRATION_LIMIT=3600', 'MIGRATION_LIMIT=1'))
            startup.private_copy(bench, startup.STAGE_A, ('MIGRATION_LIMIT=60', 'MIGRATION_LIMIT=1'))

    def test_the_probe_links_stand_where_the_row_expects_them(self):
        others = ['S10boot', 'S12log', 'S99chirpstack', 'S99osi-bootstrap', 'S99osi-edge']
        order = sorted([*startup.LINKS, *others])
        self.assertLess(order.index('S09osi-gate'), order.index('S10boot'))
        self.assertGreater(order.index('S11osi-gate'), order.index('S10boot'))
        self.assertLess(order.index('S98zz-osi-gate'), order.index('S99osi-bootstrap'))
        self.assertGreater(order.index('S99osi-gate'), order.index('S99osi-edge'))


if __name__ == '__main__':
    unittest.main()
