"""Host tests of gate 4: which result a row gets, and that no imported card boots on an image without guards."""
import argparse
from pathlib import Path
import tempfile
import types
import unittest
from unittest import mock

import gate4_card_import as gate4
import gatelib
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

    def bench(self, lacking):
        args = argparse.Namespace(image=self.folder/'image', rootfs=self.folder, breaks=[], stand_in=False, host_tool=None, old_image=None,
                                  start_up=import_guards.START_UP)
        with mock.patch.object(import_guards, 'missing', return_value=lacking) as missing, \
                mock.patch.object(import_guards, 'compare', return_value=['another commit']):
            bench = gate4.Emulator(self.gate, args)
            with mock.patch.object(gate4.import_card, 'write_card', side_effect=RuntimeError('a card is written')) as write:
                for _ in range(2):
                    with self.assertRaises((NotJudged, RuntimeError)) as caught, bench.guest('x', self.folder):
                        pass
        self.assertEqual(missing.call_count, 1)
        return write.call_count, caught.exception

    def test_nothing_boots_without_the_guards(self):
        written, error = self.bench(['the guard in /etc/init.d/osi-edge'])
        self.assertEqual(written, 0)
        self.assertIsInstance(error, NotJudged)
        self.assertIn('nothing was booted', str(error))

    def test_control_with_the_guards_the_card_is_written_and_named_host_only(self):
        written, error = self.bench([])
        self.assertEqual((written, str(error)), (2, 'a card is written'))
        self.assertIn('host only: another commit', str(self.gate.deviations))


if __name__ == '__main__':
    unittest.main()
