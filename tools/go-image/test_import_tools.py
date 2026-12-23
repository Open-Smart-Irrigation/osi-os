"""Host tests of the tools of gate 4: the reader, the invented farm, the fault table, the card writer, the guard check."""
from contextlib import closing
import os
from pathlib import Path
import shutil
import sqlite3
import struct
import subprocess
import tempfile
import unittest
from unittest import mock

import import_card
import import_cases as cases
import import_contract as contract
import import_farm as farm
import import_guards
import import_host


def tools(*names):
    return unittest.skipUnless(all(map(shutil.which, names)), 'needs ' + ', '.join(names))


class Folder(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory(prefix='gate4-')
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)


def logged(*texts, program='osi-bootstrap'):
    return contract.log('\n'.join(f'Wed Dec 23 15:00:00 2026 user.notice {program}: {contract.MARK} {t}' for t in texts))


class Contract(unittest.TestCase):
    INVALID = contract.REFUSED + ' hold_state_invalid'

    def test_33_codes_in_five_forms(self):
        self.assertEqual(len(contract.CODES), 33)
        for form in (contract.CHECK_OK, contract.STAGE_A_OK, contract.HELD, contract.CONFIRMED):
            self.assertEqual(contract.parse(f'{contract.MARK} {form}'), (form, None))
        for code in contract.CODES:
            self.assertEqual(contract.parse(f'{contract.MARK} {contract.REFUSED} {code}'), (contract.REFUSED, code))

    def test_other_lines_are_no_answer(self):
        for text in ('OSI_IMPORT', 'OSI_IMPORT REFUSED', 'OSI_IMPORT REFUSED no_such_code', 'OSI_IMPORT HELD now',
                     'OSI_IMPORT REFUSED uuid_mismatch because', 'OSI_IMPORT  HELD', 'OSI_IMPORT held'):
            with self.subTest(text), self.assertRaises(contract.Unreadable):
                contract.parse(text)

    def test_a_command_says_one_line_that_fits_its_status(self):
        good = 'OSI_IMPORT REFUSED uuid_mismatch\n'
        self.assertEqual(contract.command(1, good), 'uuid_mismatch')
        for status, output in ((0, good), (1, good + good), (1, ''), (2, good), (1, 'note\n' + good),
                               (1, 'OSI_IMPORT REFUSED source_dirty\n')):         # a code of the host tool only
            with self.subTest(status=status, output=output), self.assertRaises(contract.Unreadable):
                contract.command(status, output)

    def test_one_boot(self):
        three = (contract.CHECK_OK, contract.STAGE_A_OK, contract.HELD)
        self.assertIsNone(contract.boot(logged(*three), three))
        for lines in (three[:2], three + three[2:], three[::-1], (*three[:2], self.INVALID)):
            with self.subTest(lines):
                self.assertIsNotNone(contract.boot(logged(*lines), three))

    def test_only_the_invalid_state_may_repeat_its_line(self):
        for lines in (logged(self.INVALID) + logged(self.INVALID, program='osi-edge'),
                      logged(self.INVALID, self.INVALID, program='osi-import') + logged(self.INVALID)):
            self.assertIsNone(contract.boot(lines, [self.INVALID]))
        self.assertIsNotNone(contract.boot(logged(self.INVALID, self.INVALID), [self.INVALID]))
        other = f'{contract.REFUSED} uuid_mismatch'
        self.assertIsNotNone(contract.boot(logged(other, other, program='osi-import'), [other]))

    def test_states(self):
        def card(imported=True, recovery=True, names=('manifest',), folder=True, word=True, provisioned=False):
            return contract.state(contract.Card(imported, recovery, names, folder, word, provisioned))
        self.assertEqual(card(False, False, (), False, False), contract.NONE)
        self.assertEqual([card(names=(n,)) for n in ('manifest', 'manifest.checked', 'manifest.started')],
                         [contract.READY, contract.CHECKED, contract.STARTED])
        self.assertEqual(card(recovery=False, names=('manifest.started',), provisioned=True), contract.HELD_STATE)
        self.assertEqual(card(False, False, ('manifest.started',)), contract.CONFIRMED_STATE)
        for changes in (dict(names=()), dict(names=('manifest', 'manifest.checked')), dict(recovery=False), dict(imported=False),
                        dict(recovery=False, names=('manifest.started',)), dict(imported=False, recovery=False, names=(), folder=False)):
            with self.subTest(changes):
                self.assertEqual(card(**changes), contract.INVALID)


class Farm(Folder):
    def test_a_log_is_consolidated_and_a_lost_row_is_seen(self):
        root = farm.build(self.folder/'root')
        with closing(sqlite3.connect(root/farm.FARM)) as db:
            db.execute('PRAGMA journal_mode=WAL')
            db.execute("INSERT INTO device_data(deveui,recorded_at) VALUES(?,'2026-12-20T09:59:59.000Z')", (farm.SENSOR,))
            db.commit()
            shutil.copytree(root, self.folder/'upper')
        (self.folder/'upper'/(farm.FARM + '-shm')).unlink()
        want = farm.digests(shutil.copytree(self.folder/'upper', self.folder/'read')/farm.FARM)
        copy = farm.consolidate(self.folder/'upper', self.folder/'copy')
        self.assertEqual(farm.digests(copy/farm.FARM), want)
        self.assertFalse((copy/(farm.FARM + '-wal')).exists())
        (self.folder/'upper'/(farm.FARM + '-wal')).unlink()
        self.assertNotEqual(farm.digests(farm.consolidate(self.folder/'upper', self.folder/'forgot')/farm.FARM), want)

    @tools('unshare')
    def test_every_fault_is_refused_and_unseen_without_its_check(self):
        good = farm.build(self.folder/'good', days=1)
        table = cases.table()
        if not os.environ.get('GATE4_ALL_CASES'):       # one case per row, code and check; all of them take minutes
            table = list({(c.row, c.code, c.control): c for c in table}.values())
        for outcome in cases.run(table, good, self.folder, controls=True):
            with self.subTest(outcome.case.name, program=outcome.program):
                self.assertTrue(outcome.good, f'{outcome.seen} {outcome.errors}')
                if outcome.control is not None:
                    self.assertNotEqual(outcome.control, outcome.case.code)


def image(path):
    """A small card image: a boot partition with cmdline.txt and the head of a SquashFS."""
    boot, root = 2048, 2048 + 4096
    with path.open('wb') as f:
        f.truncate((root + 2048) * 512)
        sector = bytearray(512)
        sector[440:444], sector[450], sector[466], sector[510:] = b'gate', 0x0c, 0x83, b'\x55\xaa'
        struct.pack_into('<II', sector, 454, boot, 4096)
        struct.pack_into('<II', sector, 470, root, 2048)
        f.write(sector)
        f.seek(root * 512)
        f.write(b'hsqs' + bytes(24) + b'\4\0' + bytes(10) + struct.pack('<Q', 70000))
    volume = f'{path}@@{boot * 512}'
    subprocess.run(['mformat', '-i', volume, '-T', '4096', '-h', '16', '-s', '32', '::'], check=True)
    subprocess.run(['mcopy', '-i', volume, '-', '::cmdline.txt'], input=b'root=/dev/mmcblk0p2 rootwait\n', check=True)
    return path


@tools('mformat', 'mcopy', 'mke2fs', 'debugfs', 'e2fsck', 'unshare')
class Card(Folder):
    def setUp(self):
        super().setUp()
        self.image = image(self.folder/'image')
        self.root = farm.build(self.folder/'root', days=1)

    def write(self, name='card', **options):
        return import_card.write_card(self.image, self.root, self.folder/name, size=256 << 20, **options)

    def test_a_whole_card(self):
        card = self.write()
        self.assertTrue(import_card.bootable(card))
        start, sectors = import_card.partitions(import_card.sector0(card))[1]
        self.assertEqual((start + sectors) * 512, card.stat().st_size)
        self.assertIn(import_card.WORD, import_card.run('mtype', '-i', f'{card}@@{2048 * 512}', '::cmdline.txt').decode().split())
        self.assertEqual(import_card.wrong_on_card(card, self.root), [])
        (self.root/farm.ENV).write_text('changed')
        self.assertEqual(import_card.wrong_on_card(card, self.root), [farm.ENV])

    def test_a_cut_card_does_not_start_unless_sector_0_came_first(self):
        for stop in ('overlay', 'sector 0'):
            self.assertFalse(import_card.bootable(self.write(stop=stop)))
            self.assertTrue(import_card.bootable(self.write(stop=stop, blind=True)))

    def test_overlays_differ_by_what_the_system_looks_at(self):
        card, other = self.write(), self.write('other', ready='1')
        self.assertEqual(import_card.compare_overlays(card, card), [])
        self.assertEqual([d.split(':')[0] for d in import_card.compare_overlays(other, card)], ['.fs_state'])
        import_card.check_ready(card)
        with self.assertRaises(import_card.Refused):
            import_card.check_ready(other)


GUARDED = """#!/bin/sh /etc/rc.common
start_service() {{
	. /usr/libexec/osi-import-state.sh
	osi_import_allows {0} || return 1
	procd_open_instance
	procd_set_param command /usr/bin/{1}
}}
"""


FOREIGN = import_guards.foreign


class Guards(Folder):
    def setUp(self):
        super().setUp()
        self.put(import_guards.LIBRARY, 'osi_import_state() {\n\techo none\n}\nosi_import_allows() {\n\treturn 0\n}\n')
        self.put(import_guards.FIRST_CHECK, '. /usr/libexec/osi-import-state.sh\nosi-edge provision check-copy /\n')
        self.put(import_guards.BOOTSTRAP, '. /usr/libexec/osi-import-state.sh\nstart() {\n\tstage_a\n}\n')
        for name, wanted in import_guards.CLASSES[:import_guards.ALWAYS]:
            self.put(f'etc/init.d/{name}', GUARDED.format(wanted, name))
        self.proofs = {}
        for owner, name in ((import_guards, 'wrong_answers'), (import_guards, 'foreign'), (import_guards.import_go_guards, 'missing')):
            patch = mock.patch.object(owner, name, return_value=[])
            self.proofs[name] = patch.start()
            self.addCleanup(patch.stop)

    def put(self, name, text):
        (self.folder/name).parent.mkdir(parents=True, exist_ok=True)
        (self.folder/name).write_text(text)

    def test_words_alone_are_no_guard(self):
        self.assertEqual(import_guards.missing(self.folder), [])
        for name, proof in self.proofs.items():
            with self.subTest(name):
                proof.return_value = ['the proof']
                self.assertEqual(import_guards.missing(self.folder), ['the proof'])
                proof.return_value = []

    def test_a_start_up_file_with_one_other_byte_is_foreign(self):
        name = 'etc/init.d/osi-edge'
        text = subprocess.run(['git', '-C', import_guards.REPO, 'show', f'HEAD:edge/package/files/{name}'], check=True,
                              capture_output=True, text=True).stdout
        with tempfile.TemporaryDirectory() as folder, mock.patch.object(import_guards, 'START_UP', 'HEAD'):
            script = Path(folder)/name
            script.parent.mkdir(parents=True)
            script.write_text(text)
            self.assertEqual(FOREIGN(folder, 'HEAD'), [])
            script.write_text(text + '#')
            self.assertEqual(FOREIGN(folder, 'HEAD'), [f'/{name} as in HEAD'])
            self.assertIn('does not', FOREIGN(folder, '0' * 40)[0])

    def test_each_missing_file_is_named(self):
        for name in (import_guards.LIBRARY, import_guards.FIRST_CHECK, import_guards.BOOTSTRAP,
                     *(f'etc/init.d/{n}' for n, _ in import_guards.CLASSES[:import_guards.ALWAYS])):
            text = (self.folder/name).read_text()
            (self.folder/name).unlink()
            with self.subTest(name):
                self.assertTrue(any(name in item for item in import_guards.missing(self.folder)))
            self.put(name, text)

    def test_a_guard_that_does_nothing_is_none(self):
        name = 'chirpstack-mqtt-forwarder'
        good = GUARDED.format('transmit', name)
        call = '\tosi_import_allows transmit || return 1\n'
        for text in (good.replace('\tosi_import', '\t# osi_import'), good.replace(' || return 1', ''),
                     good.replace('transmit', 'chirpstack', 1), good.replace(call, '').replace('}\n', call + '}\n')):
            self.put(f'etc/init.d/{name}', text)
            with self.subTest(text):
                self.assertEqual(import_guards.missing(self.folder), [f'the guard in /etc/init.d/{name}'])

    def test_an_unguarded_script_nobody_listed(self):
        self.put('etc/init.d/other', 'start() {\n\t/usr/bin/chirpstack-mqtt-forwarder &\n}\n')
        self.assertEqual(import_guards.missing(self.folder), ['a guard in /etc/init.d/other, which nobody listed'])


@tools('fuse2fs', 'mtype', 'unshare')
class HostTool(Folder):
    """One old card through the real tool, when it is in the repository and an unpacked 0.9 root was given."""
    TOOL, ROOTFS = import_guards.REPO/'scripts/card-import', os.environ.get('GATE4_ROOTFS_09')

    def test_the_checks_of_the_tool(self):
        if not (self.TOOL/'card_import.py').is_file() or not self.ROOTFS:
            self.skipTest('needs scripts/card-import and GATE4_ROOTFS_09')
        root = import_host.old_card(farm.build(self.folder/'root', days=1), Path(self.ROOTFS), farm, farm.MAC_SUFFIX)
        tool = import_host.Tool(self.TOOL, self.ROOTFS, self.ROOTFS, '/bin/false')
        self.assertEqual(tool.stage(root, self.folder/'good')[0], 0)
        cases.uci('osi-server', 'osi_server', 'firmware_version', '0.8.1')(root)
        self.assertEqual(tool.stage(root, self.folder/'old')[1], 'OSI_IMPORT REFUSED source_release_mismatch\n')
        self.assertEqual(tool.stage(root, self.folder/'blind', blind='source_release_mismatch')[0], 0)


if __name__ == '__main__':
    unittest.main()
