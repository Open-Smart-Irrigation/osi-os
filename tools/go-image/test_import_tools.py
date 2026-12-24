"""Host tests of the tools of gate 4: the reader, the invented farm, the fault table, the card writer, the guard check."""
import contextlib
from contextlib import closing
import io
import os
from pathlib import Path
import re
import shutil
import sqlite3
import struct
import subprocess
import tempfile
import types
import unittest
from unittest import mock

import gatelib
import import_card
import import_cases as cases
import import_contract as contract
import import_farm as farm
import import_guards
import import_guest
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


class WayOut(Folder):
    """The observer of the held window counts every kind of try and is not believed before it saw one of each."""

    def setUp(self):
        super().setUp()
        self.cloud = types.SimpleNamespace(received=[], tls_failures=0)
        self.vm = types.SimpleNamespace(boots=1, net_capture=lambda boot=None: self.folder/'net', command=self.command)
        self.listed = True
        self.lines, self.route, self.works = [], 'default via 192.0.2.2', {'http', 'tls', 'tcp', 'dns', 'mqtt'}
        (self.folder/'net').write_bytes(struct.pack('<IHHiIII', 0xa1b2c3d4, 2, 4, 0, 0, 65535, 1))
        self.gate = gatelib.Gate('x', gatelib.BOARDS['pi5'], self.folder/'image', self.folder/'out')
        self.outside = import_guest.Outside(self.vm, self.cloud)

    def frame(self, protocol, target, segment):
        ip = bytes([69, 0]) + struct.pack('>H', 20 + len(segment)) + bytes(5) + bytes([protocol]) + bytes(6) + bytes(target) + segment
        frame = bytes(6) + bytes.fromhex('525400123456') + b'\x08\x00' + ip
        with (self.folder/'net').open('ab') as f:
            f.write(struct.pack('<IIII', 0, 0, len(frame), len(frame)) + frame)

    def connect(self, target, port):
        self.frame(6, target, struct.pack('>HHIIBBHHH', 40000, port, 0, 0, 80, 2, 0, 0, 0))

    def lookup(self, name):
        self.frame(17, (192, 0, 2, 3), struct.pack('>HHHH', 40000, 53, 0, 0) + bytes(12)
                   + b''.join(bytes([len(p)]) + p.encode() for p in name.split('.')) + b'\0')

    def command(self, script, timeout=90):
        label = script.partition('\n')[0].removeprefix('# gate:')
        if label == 'deliberate tries':
            if 'http' in self.works:
                self.cloud.received.append({'path': f'/{import_guest.PROBE}'})
            self.cloud.tls_failures += 'tls' in self.works
            if 'tcp' in self.works:
                self.connect((198, 51, 100, 9), 80)
            if 'dns' in self.works:
                self.lookup(re.search(r'http://([a-z0-9-]+\.example)/', script)[1])
        if label == 'forget messages':
            self.lines = []
        return 0, {'time servers': '', 'default route': self.route, 'messages': '\n'.join(['there', *self.lines] if self.listed else []),
                   'probe message': str(int('mqtt' in self.works))}.get(label, '')

    def judged(self):
        checks, unjudged = len(self.gate.checks), len(self.gate.unjudged)
        with contextlib.redirect_stdout(io.StringIO()):
            self.outside.silent(self.gate, 'window')
        return [c['ok'] for c in self.gate.checks[checks:]], len(self.gate.unjudged) - unjudged

    def test_silence_is_believed_after_one_try_of_each_kind(self):
        self.assertEqual(self.judged(), ([True], 0))
        self.assertEqual(self.judged(), ([True], 0))        # the deliberate tries do not count against the next window

    def test_every_kind_of_try_is_a_failure(self):
        for name, act in {
                'a request': lambda: self.cloud.received.append({'path': '/x'}),
                'broken TLS': lambda: setattr(self.cloud, 'tls_failures', self.cloud.tls_failures + 1),
                'another address': lambda: self.connect((198, 51, 100, 7), 8883),
                'the address of the server': lambda: self.connect((192, 0, 2, 100), 443),
                'a name lookup': lambda: self.lookup('cloud.example'),
                'a message on the own broker': lambda: self.lines.append('devices/x/heartbeat {}')}.items():
            with self.subTest(name):
                act()
                self.assertEqual(self.judged(), ([False], 0))

    def test_an_observer_that_misses_one_kind_is_not_believed(self):
        for kind in sorted(self.works):
            with self.subTest(kind):
                self.works.remove(kind)
                self.assertEqual(self.judged(), ([True], 1))
                self.works.add(kind)

    def test_without_a_route_nothing_is_judged(self):
        self.route = ''
        with self.assertRaises(gatelib.NotJudged):
            self.judged()

    def test_a_boot_in_between_counts_too(self):
        (self.folder/'net-1').write_bytes((self.folder/'net').read_bytes())
        self.vm.net_capture = lambda boot=None: self.folder/('net-1' if boot == 1 else 'net')
        self.connect((198, 51, 100, 7), 8883)
        (self.folder/'net').rename(self.folder/'net-1')
        (self.folder/'net').write_bytes((self.folder/'net-1').read_bytes()[:24])
        self.outside.keep()
        self.vm.boots = 2
        self.assertEqual(self.judged(), ([False], 0))

    def test_messages_of_a_boot_that_ended(self):
        self.lines.append('devices/x/heartbeat {}')
        self.outside.keep()
        self.vm.boots, self.lines = 2, []           # the restart took the memory with it
        self.assertEqual(self.judged(), ([False], 0))
        self.assertEqual(self.judged(), ([True], 0))

    def test_a_boot_whose_messages_nobody_read_is_not_judged(self):
        self.lines.append('devices/x/heartbeat {}')
        self.vm.boots, self.lines = 2, []
        self.assertEqual(self.judged(), ([True], 1))
        self.assertIn('boot [1]', str(self.gate.unjudged[-1]))

    def test_a_boot_without_a_way_out_or_without_the_list_is_not_silent(self):
        self.listed = False
        with self.assertRaises(gatelib.NotJudged):
            self.outside.keep()
        self.listed, self.route = True, ''
        with self.assertRaises(gatelib.NotJudged):
            self.outside.keep()
        self.vm.boots, self.route = 2, 'default via 192.0.2.2'          # the next boot is good, this one stays unread
        self.assertEqual(self.judged(), ([True], 1))

    def test_what_happened_before_the_observer_counts(self):
        self.cloud.received.append({'path': '/x'})
        self.vm.carried = 1
        self.outside = import_guest.Outside(self.vm, self.cloud)
        self.assertEqual(set(self.outside.tries()), {'request to the server', 'connection to the way to the server'})


class Calls(Folder):
    """Row 16: a call that did not reach its service is not judged."""

    def ask(self, *more):
        good = [f'{s}|{w}|seen' for s in ('chirpstack-concentratord', 'chirpstack-mqtt-forwarder') for w in ('start', 'rc')]
        nobody = [f'{import_guest.NOBODY}|{w}|missing' for w in ('start', 'rc')]
        vm = types.SimpleNamespace(command=lambda *_: (0, '\n'.join(more or (*good, *nobody))))
        gate = gatelib.Gate('x', gatelib.BOARDS['pi5'], self.folder/'image', self.folder/'out')
        with contextlib.redirect_stdout(io.StringIO()):
            import_guest.start_everything(gate, 'held', vm)
        return [u['name'] for u in gate.unjudged]

    def test_witnesses(self):
        self.assertEqual(self.ask(), [])
        lines = ['chirpstack-concentratord|start|seen', 'chirpstack-mqtt-forwarder|start|seen', 'chirpstack-mqtt-forwarder|rc|missing',
                 f'{import_guest.NOBODY}|start|missing', f'{import_guest.NOBODY}|rc|missing']
        self.assertEqual(self.ask(*lines), ['held: chirpstack-mqtt-forwarder by rc'])
        for wrong in (lines[:-1] + [f'{import_guest.NOBODY}|rc|seen'], lines[:-2], lines[1:]):
            with self.subTest(wrong), self.assertRaises(gatelib.NotJudged):
                self.ask(*wrong)

    def test_a_link_that_disable_left_is_no_witness_for_enable(self):
        service, links = self.folder/'etc/init.d/x', self.folder/'etc/rc.d'
        service.parent.mkdir(parents=True)
        links.mkdir()
        part = import_guest.START_ALL[import_guest.START_ALL.index('every_way()'):].partition('    for how in')[0]
        for works, link, said in ((True, True, 'seen'), (False, True, 'missing'), (True, False, 'missing'), (True, None, 'seen')):
            # works: disable removes the link; link: enable makes one, None: there was none before
            service.write_text(f'case $1 in disable) {"rm -f" if works else ":"} {links}/S??x ;; '
                               f'enable) {":" if link is False else "touch"} {links}/S99x ;; esac\n')
            service.chmod(0o755)
            (links/'S99x').unlink(missing_ok=True)
            if link is not None:
                (links/'S99x').touch()
            script = part.replace('/etc/', f'{self.folder}/etc/').replace(f'{self.folder}/etc/init.d/', f'sh {self.folder}/etc/init.d/')
            done = subprocess.run(['sh', '-c', script + '}\nevery_way profiles x'], capture_output=True, text=True)
            with self.subTest(works=works, link=link):
                self.assertEqual(done.stdout, f'x|enable|{said}\n', done.stderr)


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


def git(repo, *words):
    return subprocess.run(['git', '-C', repo, '-c', 'user.name=x', '-c', 'user.email=x@example', *words], check=True,
                          capture_output=True).stdout


class StartUpFiles(Folder):
    """The start-up files of an image are those of the commit; which files that are, the commit says."""
    CONF, PACKAGE = import_guards.TREES
    WORD, SCRIPT = '. /usr/libexec/osi-import-state.sh\n', 'etc/uci-defaults/96_osi_server_config'
    IMPORTER = 'etc/init.d/zzz-chirpstack-device-profiles'
    TREE = {CONF + import_guards.LIBRARY: 'osi_import_state() { :; }\n', CONF + import_guards.FIRST_CHECK: WORD,
            CONF + import_guards.BOOTSTRAP: WORD, CONF + SCRIPT: WORD, CONF + 'etc/banner': 'nothing of an import\n',
            PACKAGE + 'etc/init.d/osi-edge': WORD,
            import_guards.FEED + 'c/Makefile': '\t$(INSTALL_DIR) $(1)/lib/functions\n\t$(INSTALL_BIN) ./files/c.sh $(1)/'
            + import_guards.CONCENTRATORD + '\n\t$(INSTALL_DIR) $(1)/etc/init.d\n\t$(INSTALL_BIN) ./files/p.init $(1)/' + IMPORTER
            + '\n\t$(INSTALL_BIN) ./files/x-slot1.init $(1)/etc/init.d/x-slot1\n',
            import_guards.FEED + 'c/files/c.sh': '# OSI_IMPORT_STAGE_A\n', import_guards.FEED + 'c/files/p.init': WORD,
            import_guards.FEED + 'c/files/x-slot1.init': WORD}

    def commit(self, changes):
        for name, text in changes.items():
            (self.repo/name).parent.mkdir(parents=True, exist_ok=True)
            (self.repo/name).write_text(text)
        git(self.repo, 'add', '-A')
        git(self.repo, 'commit', '-qm', 'x')
        return git(self.repo, 'rev-parse', 'HEAD').decode().strip()

    def setUp(self):
        super().setUp()
        self.repo, self.root = self.folder/'repo', self.folder/'root'
        subprocess.run(['git', 'init', '-q', self.repo], check=True)
        self.before = self.commit(self.TREE | {import_guards.FEED + 'c/files/c.sh': '# osi-import, without stage A\n'})
        self.pin = self.commit(self.TREE)
        for name, value in (('REPO', self.repo), ('START_UP', self.pin)):
            patch = mock.patch.object(import_guards, name, value)
            patch.start()
            self.addCleanup(patch.stop)
        self.install(self.pin)

    def install(self, commit):
        shutil.rmtree(self.root, ignore_errors=True)
        for place, names in import_guards.start_up_files(commit).items():
            if '-slot' not in place:
                (self.root/place).parent.mkdir(parents=True, exist_ok=True)
                (self.root/place).write_bytes(git(import_guards.REPO, 'show', f'{commit}:{names[0]}'))
                (self.root/place).chmod(0o755 if place.startswith('etc/init.d/') else 0o644)

    def foreign(self):
        return import_guards.foreign(self.root, self.pin)

    def test_the_commit_names_the_files_and_their_places(self):
        self.assertEqual(set(import_guards.start_up_files(self.pin)), {
            import_guards.LIBRARY, import_guards.FIRST_CHECK, import_guards.BOOTSTRAP, import_guards.CONCENTRATORD,
            self.SCRIPT, self.IMPORTER, 'etc/init.d/osi-edge', 'etc/init.d/x-slot1'})
        self.assertEqual(self.foreign(), [])

    def test_each_file_that_is_missing_other_or_a_link_is_foreign(self):
        for place in import_guards.start_up_files(self.pin):
            if '-slot' in place:
                continue
            path, text = self.root/place, (self.root/place).read_bytes()
            with self.subTest(place):
                path.write_bytes(text + b'#')
                self.assertEqual(self.foreign(), [f'/{place} as in {self.pin}'])
                path.unlink()
                self.assertEqual(self.foreign(), [f'/{place} as in {self.pin}'])
                (self.folder/'aside').write_bytes(text)
                path.symlink_to(self.folder/'aside')
                self.assertEqual(self.foreign(), [f'/{place} as in {self.pin}'])
            path.unlink()
            path.write_bytes(text)
            if place.startswith('etc/init.d/'):
                self.assertEqual(self.foreign(), [f'/{place} as a program: it is not executable'])
                path.chmod(0o755)

    def test_a_slot_file_may_be_absent_but_not_other(self):
        (self.root/'etc/init.d/x-slot1').write_text('start() { :; }\n')
        self.assertEqual(self.foreign(), [f'/etc/init.d/x-slot1 as in {self.pin}'])
        (self.root/'etc/init.d/x-slot1').unlink()
        (self.root/'etc/init.d/x-slot1').symlink_to('nowhere')
        self.assertEqual(self.foreign(), [f'/etc/init.d/x-slot1 as in {self.pin}'])

    def test_the_start_up_before_the_pin(self):
        self.install(self.before)
        self.assertEqual(self.foreign(), [f'/{import_guards.CONCENTRATORD} as in {self.pin}'])
        self.assertIn('does not', import_guards.foreign(self.root, self.before)[0])
        self.assertIn('does not', import_guards.foreign(self.root, '0' * 40)[0])

    def test_a_commit_that_guards_less_is_not_enough(self):
        for name in (import_guards.LIBRARY, import_guards.FIRST_CHECK, import_guards.BOOTSTRAP):
            with self.subTest(name):
                self.pin = self.commit(self.TREE | {self.CONF + name: 'nothing\n'})
                self.install(self.pin)
                self.assertEqual(self.foreign(), [f'/{name} in {self.pin}'])


class PinnedStartUp(Folder):
    """The same with the real commit, where the clone has it."""
    BEFORE = 'bca0e46a7'

    def test_the_start_up_before_it_and_one_unguarded_script_are_refused(self):
        pin = import_guards.START_UP
        if import_guards.git('cat-file', '-e', f'{pin}^{{commit}}').returncode \
                or import_guards.git('cat-file', '-e', f'{self.BEFORE}^{{commit}}').returncode:
            self.skipTest('the clone does not have the commits')
        files = import_guards.start_up_files(pin)
        self.assertLessEqual({f'etc/uci-defaults/{name}' for name in (
            '94_osi_identityd_enable', '95_osi_bootstrap_enable', '96_osi_server_config', '99_config_chirpstack_ap',
            '99_set_hostname', '99_set_sx1301_gateway_id')}, set(files))
        for place, names in files.items():
            (self.folder/place).parent.mkdir(parents=True, exist_ok=True)
            (self.folder/place).write_bytes(git(import_guards.REPO, 'show', f'{pin}:{names[0]}'))
            (self.folder/place).chmod(0o755)
        self.assertEqual(import_guards.foreign(self.folder, pin), [])
        for place, text in ((import_guards.CONCENTRATORD, git(import_guards.REPO, 'show', f'{self.BEFORE}:{files[import_guards.CONCENTRATORD][0]}')),
                            ('etc/uci-defaults/96_osi_server_config', b'#!/bin/sh\nexit 0\n')):
            good = (self.folder/place).read_bytes()
            (self.folder/place).write_bytes(text)
            with self.subTest(place):
                self.assertEqual(import_guards.foreign(self.folder, pin), [f'/{place} as in {pin}'])
            (self.folder/place).write_bytes(good)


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
        self.assertEqual(import_guards.missing(self.folder, 'x'), [])
        for name, proof in self.proofs.items():
            with self.subTest(name):
                proof.return_value = ['the proof']
                self.assertEqual(import_guards.missing(self.folder, 'x'), ['the proof'])
                proof.return_value = []

    def test_each_missing_file_is_named(self):
        for name in (import_guards.LIBRARY, import_guards.FIRST_CHECK, import_guards.BOOTSTRAP,
                     *(f'etc/init.d/{n}' for n, _ in import_guards.CLASSES[:import_guards.ALWAYS])):
            text = (self.folder/name).read_text()
            (self.folder/name).unlink()
            with self.subTest(name):
                self.assertTrue(any(name in item for item in import_guards.missing(self.folder, 'x')))
            self.put(name, text)

    def test_a_guard_that_does_nothing_is_none(self):
        name = 'chirpstack-mqtt-forwarder'
        good = GUARDED.format('transmit', name)
        call = '\tosi_import_allows transmit || return 1\n'
        for text in (good.replace('\tosi_import', '\t# osi_import'), good.replace(' || return 1', ''),
                     good.replace('transmit', 'chirpstack', 1), good.replace(call, '').replace('}\n', call + '}\n')):
            self.put(f'etc/init.d/{name}', text)
            with self.subTest(text):
                self.assertEqual(import_guards.missing(self.folder, 'x'), [f'the guard in /etc/init.d/{name}'])

    def test_an_unguarded_script_nobody_listed(self):
        for line in ('/usr/bin/chirpstack-mqtt-forwarder &', '/usr/bin/chirpstack -c /var/etc/chirpstack &', 'chirpstack -c /x &',
                     '/usr/libexec/osi-identityd.sh start &', 'procd_set_param command /usr/bin/$NAME -c /x'):
            with self.subTest(line):
                self.put('etc/init.d/other', f'NAME=chirpstack\nstart() {{\n\t{line}\n}}\n')
                self.assertEqual(import_guards.missing(self.folder, 'x'), ['a guard in /etc/init.d/other, which nobody listed'])
        self.put('etc/init.d/other', 'start() {\n\tcat /etc/chirpstack/x; /usr/bin/chirpstack-tool\n}\n')
        self.assertEqual(import_guards.missing(self.folder, 'x'), [])

    def test_a_link_among_the_init_scripts(self):
        self.put('usr/libexec/other', '/usr/bin/chirpstack -c /x &\n')
        for target in ('/usr/libexec/other', '../../usr/libexec/other', 'nowhere'):
            (self.folder/'etc/init.d/other').symlink_to(target)
            with self.subTest(target):
                self.assertEqual(import_guards.missing(self.folder, 'x'), ['a file at /etc/init.d/other: it is a link'])
            (self.folder/'etc/init.d/other').unlink()

    def test_a_start_that_is_no_link_to_an_init_script(self):
        links = self.folder/'etc/rc.d'
        links.mkdir()
        (links/'S99osi-edge').symlink_to('../init.d/osi-edge')
        (links/'K10osi-edge').write_text('not a start')
        self.assertEqual(import_guards.missing(self.folder, 'x'), [])
        (links/'S99a').write_text('#!/bin/sh\n')
        for name, target in (('S99b', '/usr/bin/chirpstack'), ('S99c', '../init.d/../../usr/bin/x')):
            (links/name).symlink_to(target)
        self.assertEqual(import_guards.missing(self.folder, 'x'), [f'a link into ../init.d at /etc/rc.d/S99{n}' for n in 'abc'])

    def test_without_the_commit_nothing_is_proven(self):
        self.assertEqual(import_guards.missing(self.folder), ['the commit the image was built from (--start-up)'])

    def test_the_profile_importer_under_another_name(self):
        text = 'start() {\n\t/usr/bin/chirpstack -c /etc/chirpstack import-device-profiles -d /opt/x\n}\n'
        self.put('etc/init.d/zzz-chirpstack-device-profiles', text)
        self.assertEqual(import_guards.missing(self.folder, 'x'), ['the guard in /etc/init.d/zzz-chirpstack-device-profiles'])
        (self.folder/'etc/init.d/zzz-chirpstack-device-profiles').rename(self.folder/'etc/init.d/profiles')
        self.assertEqual(import_guards.missing(self.folder, 'x'), ['a guard in /etc/init.d/profiles, which nobody listed'])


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
