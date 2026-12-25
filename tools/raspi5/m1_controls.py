"""Host fixtures for the release harness's first-boot and recovery boundaries."""
from contextlib import closing, nullcontext, redirect_stderr, redirect_stdout
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shlex
import signal
import sqlite3
import subprocess
import tempfile
from types import SimpleNamespace
from unittest.mock import Mock, patch

import acceptance
import boot_safety
import offline_flows
import radio_suite
import suite_vm
import upgrade_suite
from r8_controls import BOOT_ID, CURRENT, PROFILE, ROOT, read_stop_marker


def sha(data):
    return hashlib.sha256(data).hexdigest()


def write(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)


class M1Controls:
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))

    def guest(self):
        vm = self.guest_class.__new__(self.guest_class)
        vm.private, vm.boots = False, 1
        vm.work = vm.receipts = self.root
        vm.direct_io, vm.process, vm.bridge = True, None, None
        vm.log_from, vm.log_inode = 0, ''
        return vm

    def test_m1_account_rejects_wrong_username_and_each_browser_receipt_field(self):
        cases = (
            ('success', 'emulator-admin', {}, None),
            ('username', 'another-admin', {}, 'sole new account'),
            ('effectiveRole', 'emulator-admin', {'effectiveRole': 'researcher'}, 'authenticated profile'),
            ('scopedAccess', 'emulator-admin', {'scopedAccess': True}, 'authenticated profile'),
            ('verified', 'emulator-admin', {'verified': False}, 'authenticated profile'),
            ('mode', 'emulator-admin', {'mode': 'login'}, 'authenticated profile'),
        )
        for fault, username, changes, reason in cases:
            with self.subTest(fault=fault), closing(sqlite3.connect(self.root/f'{fault}.sqlite')) as db:
                db.execute('CREATE TABLE users(username, role)')
                vm = self.guest()
                vm.command = Mock(return_value=(0, ''))

                def read_sql(_vm, query, *, readonly):
                    self.assertTrue(readonly)
                    return '\n'.join('|'.join(map(str, row)) for row in db.execute(query))

                def setup(_vm, _password, mode):
                    self.assertEqual(mode, 'setup')
                    db.execute("INSERT INTO users VALUES (?, 'admin')", (username,))
                    return json.dumps(dict(json.loads(PROFILE), **changes))

                with (patch.object(acceptance, 'sql', side_effect=read_sql),
                      patch.object(acceptance, 'gui', side_effect=setup)):
                    if reason:
                        with self.assertRaisesRegex(RuntimeError, reason):
                            acceptance.first_account(vm, 'test-password', CURRENT)
                    else:
                        self.assertIn('stored admin', acceptance.first_account(vm, 'test-password', CURRENT))

    def run_restart_probe(self, fault, *, control):
        root = self.root/fault
        queued = root/'osi-node-red-restart-requests/one.json'
        queued.parent.mkdir(parents=True)
        write(root/'stamp', b'')
        write(root/'env', b'CHIRPSTACK_APP_SENSORS=12345678-abc\n')
        write(root/'pid', b'202\n')
        if fault == 'queue-before-api':
            queued.touch()
        if fault == 'sentinel':
            (root/'osi-identity-restart.json').touch()
        if fault == 'completion':
            (root/'osi-identity-restart-complete.json').touch()
        setup = f"""
curl() {{
    touch {shlex.quote(str(root/'api-called'))}
    case '{fault}' in
        queue-before-api) rm {shlex.quote(str(queued))} ;;
        queue-after-api) touch {shlex.quote(str(queued))} ;;
        pid-change) printf '303\\n' > {shlex.quote(str(root/'pid'))} ;;
    esac
    printf 401
}}
logread() {{
    if [ '{fault}' != missing-completion-log ]; then echo 'osi-bootstrap: bootstrap completed successfully'; fi
    echo 'osi-bootstrap: Node-RED restart requested after bootstrap'
}}
ubus() {{ printf '{{}}'; }}
jsonfilter() {{ cat {shlex.quote(str(root/'pid'))}; }}
logger() {{ :; }}
"""

        def shell(script, _timeout=4):
            script = (script.replace('/var/run', str(root)).replace('/etc/osi-bootstrap.done', str(root/'stamp'))
                      .replace('/srv/node-red/.chirpstack.env', str(root/'env'))
                      .replace('$(cat /proc/sys/kernel/random/boot_id)', BOOT_ID))
            result = subprocess.run(['sh', '-c', setup + script], capture_output=True, text=True, timeout=4)
            return result.returncode, result.stdout.strip()

        if not control:
            return shell(offline_flows.BOOT_ONE_READY)
        vm = self.guest()
        vm.command = shell
        return offline_flows.observe_control(vm)

    def test_m1_boot_one_requires_early_drain_each_restart_file_and_bootstrap_completion(self):
        for fault in ('success', 'queue-before-api', 'sentinel', 'completion', 'missing-completion-log'):
            with self.subTest(fault=fault):
                result = self.run_restart_probe(fault, control=False)
                self.assertEqual(result, (0 if fault == 'success' else 1, ''))
                self.assertEqual((self.root/fault/'api-called').exists(), fault == 'success')

    def test_m1_control_drain_surrounds_a_stable_serving_pid(self):
        for fault in ('success', 'queue-before-api', 'queue-after-api', 'pid-change'):
            with self.subTest(fault=fault):
                if fault == 'success':
                    self.assertEqual(self.run_restart_probe(fault, control=True), f'{BOOT_ID} 202')
                else:
                    with self.assertRaisesRegex(RuntimeError, 'guest command returned 1'):
                        self.run_restart_probe(fault, control=True)
                self.assertEqual((self.root/fault/'api-called').exists(), fault != 'queue-before-api')

    def test_m1_poweroff_checks_exit_and_retained_receipt(self):
        kernel_line = b'[  403.700635] reboot: Power down\r\n'
        prompt = b'root@chirpstack-test:~# '
        # The end of a console kept from OpenWrt 25.12.6.
        kept = (b'root@chirpstack-123456:~# sync && poweroff\r\n'
                b'root@chirpstack-123456:~# [   93.796576] reboot: Power down\r\n')
        for marker, fault in (
            (b'reboot: Power down\n', None),
            (kernel_line, None),
            (prompt + kernel_line, None),
            (prompt + kernel_line, 'expected QEMU exit 0, got -9'),
            (prompt + kernel_line, 'missing guest power-down'),
            (prompt + b'reboot: Power down\r\n', 'guest serial closed'),
            (prompt + kernel_line.replace(b'Power down', b'Restarting system'), 'guest serial closed'),
            (b'irrelevant text ' + kernel_line, 'guest serial closed'),
            (kept, None),
            (kept[:kept.index(b'[   93')], 'guest serial closed'),
        ):
            with self.subTest(marker=marker, fault=fault):
                vm = self.guest()
                vm.send = Mock()
                vm.wait_for_reboot = Mock()
                reader, writer = os.pipe()
                try:
                    os.write(writer, marker)
                finally:
                    os.close(writer)

                def stop():
                    status = b'-9\n' if fault == 'expected QEMU exit 0, got -9' else b'0\n'
                    write(vm.receipts/'qemu-1.exit', status)
                    if fault == 'missing guest power-down':
                        write(vm.receipts/'qemu-1.serial', b'only an earlier console line\n')

                vm.stop = Mock(side_effect=stop)
                (vm.receipts/'qemu-1.serial').unlink(missing_ok=True)
                with os.fdopen(reader, 'rb') as stdout:
                    vm.process = SimpleNamespace(stdout=stdout)
                    if fault is None:
                        vm.poweroff()
                    else:
                        with self.assertRaisesRegex(RuntimeError, fault):
                            vm.poweroff()
                if fault == 'guest serial closed':
                    vm.wait_for_reboot.assert_not_called()
                    vm.stop.assert_not_called()
                else:
                    vm.wait_for_reboot.assert_called_once_with()
                    vm.stop.assert_called_once_with()

    def test_m1_mount_refuses_live_or_buffered_guest_before_invoking_fuse(self):
        vm = self.guest()
        vm.require_poweroff = Mock()
        disk = self.root/'disk'
        disk.write_bytes(b'synthetic geometry stand-in')
        for fault in ('success', 'running-qemu', 'running-bridge', 'buffered'):
            with self.subTest(fault=fault):
                vm.process = Mock() if fault == 'running-qemu' else None
                vm.bridge = Mock() if fault == 'running-bridge' else None
                vm.direct_io = fault != 'buffered'
                mounted = False
                fuse = Mock()
                fuse.wait.return_value = 0

                def open_mount(_argv, **_options):
                    nonlocal mounted
                    mounted = True
                    fuse.poll.return_value = None
                    return fuse

                def close_mount(_argv, **_options):
                    nonlocal mounted
                    mounted = False
                    fuse.poll.return_value = 0

                with (patch.object(offline_flows, 'ext4_offset', return_value=65536),
                      patch.object(offline_flows.subprocess, 'Popen', side_effect=open_mount) as opening,
                      patch.object(offline_flows.subprocess, 'run', side_effect=close_mount),
                      patch.object(Path, 'is_mount', side_effect=lambda: mounted),
                      patch.object(Path, 'is_dir', return_value=True),
                      patch.object(Path, 'resolve', autospec=True, side_effect=lambda path, **_: path)):
                    if fault == 'success':
                        with offline_flows.mounted_overlay(vm, disk, (256, 512, 65536)) as upper:
                            self.assertEqual(upper.name, 'upper')
                        opening.assert_called_once()
                    else:
                        with self.assertRaisesRegex(RuntimeError, 'requires a reaped direct-I/O guest'):
                            with offline_flows.mounted_overlay(vm, disk, (256, 512, 65536)):
                                pass
                        opening.assert_not_called()

    def factory_flows(self, upper):
        eui = '0016C001F1000001'
        nodes = [{'id': 'broker', 'type': 'mqtt-broker', 'name': 'OSI Cloud Broker', 'clientid': 'device_' + eui}]
        data = (json.dumps(nodes, indent=2) + '\n').encode()
        rom = self.root/'rom-flows'
        write(rom, b'shipped flows')
        origin = (sha(rom.read_bytes()) + '\n').encode()
        write(upper/offline_flows.LIVE, data)
        write(upper/offline_flows.LIVE.parent/'.image-flows-origin', origin)
        write(upper/offline_flows.STAMP, b'')
        return dict(digest=sha(data), origin=sha(rom.read_bytes()), originBytes=sha(origin),
                    active='image', broker='device_' + eui, eui=eui, nodes=1), rom

    def test_m1_no_cut_control_validates_its_log_marker_and_corrected_clone_bytes(self):
        vm = self.guest()
        original = self.root/'sd.img'
        original.write_bytes(b'fixture to be cloned')
        marker = f'{BOOT_ID} 202'
        unit = b'user.notice node-red.init: persistent syslog sink already set (log_file=fixture)\n'
        start = b'daemon.info node[202]: 12:00 - [info] Node-RED version: v3.1.15\n'
        fresh_log = unit + start + f'user.notice osi-r8-control: {marker}\n'.encode()
        cases = {
            'success': None,
            'prefix-newline': 'lost early boot log coverage',
            'duplicate-marker': 'did not publish the expected flows exactly once',
            'unfixed-flows': 'offline flows, factory origin or topology differ',
        }
        for fault, reason in cases.items():
            with self.subTest(fault=fault):
                upper = self.root/fault
                good, _ = self.factory_flows(upper)
                stamp = offline_flows.stamp_receipt(upper)
                log_before = b'boot one' + (b'' if fault == 'prefix-newline' else b'\n')
                write(upper/offline_flows.LOG, log_before + fresh_log)
                if fault == 'unfixed-flows':
                    offline_flows.stage_offline_flows(upper, good)
                serial = f"node-red.init: committed flows.json digest={good['digest']} stamp=image\n".encode()
                (self.root/'qemu-1.serial').write_bytes(serial * (2 if fault == 'duplicate-marker' else 1))
                vm.launch, vm.console, vm.poweroff, vm.stop = Mock(), Mock(), Mock(), Mock()
                with (patch.object(offline_flows, 'wait_for_api'),
                      patch.object(offline_flows, 'observe_control', return_value=marker),
                      patch.object(offline_flows, 'mounted_overlay', return_value=nullcontext(upper))):
                    if reason:
                        with self.assertRaisesRegex(RuntimeError, reason):
                            offline_flows.run_no_cut_control(vm, original, (1, 2, 3), good, stamp, log_before)
                    else:
                        offline_flows.run_no_cut_control(vm, original, (1, 2, 3), good, stamp, log_before)
                        self.assertEqual((self.root/'later-boot-control.syslog').read_bytes(), fresh_log)
                self.assertEqual(original.read_bytes(), b'fixture to be cloned')

    def test_m1_later_cut_rechecks_original_stamp_and_both_recovery_receipts(self):
        cases = {
            'success': None,
            'original-stamp': 'staged disk bootstrap stamp differs',
            'recovered-receipt': 'recovered flows digest or active payload stamp differs',
            'recovered-disk': 'after normal recovery: flows digest, broker, origin or topology differs',
        }
        for fault, reason in cases.items():
            with self.subTest(fault=fault):
                vm = self.guest()
                upper, cut, recovery = (self.root/fault/phase for phase in ('setup', 'cut', 'recovery'))
                good, rom = self.factory_flows(upper)
                self.factory_flows(cut)
                self.factory_flows(recovery)
                write(upper/offline_flows.LOG, b'first boot\n')
                if fault == 'recovered-disk':
                    origin = recovery/offline_flows.LIVE.parent/'.image-flows-origin'
                    origin.write_bytes(origin.read_bytes() + b' ')
                phase = 'setup'
                vm.poweroff = Mock()
                marker = (good['digest'].encode(), b'image')

                def start(*, before_console=None):
                    nonlocal phase
                    vm.boots += 1
                    if before_console is not None:
                        self.assertEqual(before_console, suite_vm.FLOWS_COMMITTED)
                        phase = 'cut'
                        return marker
                    phase = 'recovery'

                def stop(*, cut=False):
                    self.assertTrue(cut)
                    write(vm.receipts/f'qemu-{vm.boots}.exit', b'-9\n')

                def control(*_args):
                    if fault == 'original-stamp':
                        (upper/offline_flows.STAMP).write_bytes(b'rewritten stamp')

                def state(_vm):
                    tree = {'setup': upper, 'cut': cut, 'recovery': recovery}[phase]
                    result = subprocess.run(['node', '-', tree/offline_flows.LIVE.parent, rom, 'inspect', good['eui']],
                                            input=boot_safety.LATER_FLOWS_JS, capture_output=True,
                                            text=True, timeout=5, check=True)
                    return json.loads(result.stdout)

                vm.start, vm.stop = start, stop
                vm.inspect_cut = lambda inspect: inspect(vm)
                vm.flows_receipt = lambda: (marker[0], b'wrong-stamp') if (
                    phase == 'recovery' and fault == 'recovered-receipt') else marker
                with (patch.object(offline_flows, 'finish_first_boot', return_value=(1, 2, 3)),
                      patch.object(offline_flows, 'mounted_overlay', side_effect=lambda *_a, **_kw: nullcontext(upper)),
                      patch.object(offline_flows, 'run_no_cut_control', side_effect=control),
                      patch.object(acceptance, 'later_flows_state', side_effect=state),
                      patch.object(acceptance, 'wait_for_api'), patch.object(acceptance, 'ready')):
                    if reason:
                        with self.assertRaisesRegex(RuntimeError, reason):
                            acceptance.cut_on_later_boot(vm)
                    else:
                        self.assertIn('recovered digest', acceptance.cut_on_later_boot(vm))

    def test_m1_host_preflight_aborts_main_for_unsupported_offset_tool(self):
        init = self.root/acceptance.INIT
        write(init, b'function persistFlowHold(stamp, reason) {')
        write(self.root/'SERVED-FROM.txt', CURRENT.encode())
        argv = ['--candidate', str(self.root/'candidate.img'), '--candidate-sha256', 'a'*64,
                '--osi-version', '0.8.3', '--chirpstack-version', '4.12.1', '--release', str(self.root),
                '--release-revision', CURRENT, '--fixtures', str(self.root), '--run-root', str(self.root)]
        write(self.root/'candidate.img', b'host fixture only')
        for supported in (True, False):
            with self.subTest(supported=supported):
                help_text = b'-o offset=<bytes>' if supported else b'options without an offset'
                out, err = io.StringIO(), io.StringIO()
                fake_os = SimpleNamespace(O_RDWR=os.O_RDWR, open=Mock(return_value=40), close=Mock())
                with (redirect_stdout(out), redirect_stderr(err),
                      patch.dict(os.environ), patch.object(acceptance.os, 'umask'),
                      patch.object(acceptance, 'tools_checkout_revision', return_value=CURRENT),
                      patch.object(acceptance, 'run_cases', return_value=0) as cases,
                      patch.object(offline_flows.subprocess, 'run', side_effect=[
                          subprocess.CompletedProcess([], 0, help_text), subprocess.CompletedProcess([], 0)]),
                      patch.object(offline_flows, 'os', fake_os)):
                    os.environ.pop('OSI_RASPI5_CUSTOMER_IMAGE', None)
                    os.environ.pop('OSI_RASPI5_CUSTOMER_FIXTURE_DIR', None)
                    if supported:
                        self.assertEqual(acceptance.main(argv), 0)
                        cases.assert_called_once()
                        fake_os.open.assert_called_once_with('/dev/fuse', os.O_RDWR)
                        fake_os.close.assert_called_once_with(40)
                    else:
                        with self.assertRaises(SystemExit) as result:
                            acceptance.main(argv)
                        self.assertEqual(result.exception.code, 2)
                        self.assertIn('later-boot flows cut prerequisites: fuse2fs must support mounting at a byte offset',
                                      err.getvalue())
                        cases.assert_not_called()
                        fake_os.open.assert_not_called()

    def test_m1_transfer_checks_the_clone_and_recovered_login_and_rows(self):
        faults = {
            'success': None,
            'stage-path': 'wrong boot-file transfer',
            'exit-status': 'expected QEMU exit -9, got 0',
            'persisted-prefix': 'expected nonempty partial stage',
            'boot-file': 'outside the complete old/new versions',
            'bootstrap-selection': 'changed the eligible script',
            'login': 'fixture login failed after transfer cut',
            'fixture': 'retained payload or fixture changed',
        }
        for fault, reason in faults.items():
            with self.subTest(fault=fault):
                if reason:
                    with self.assertRaisesRegex(RuntimeError, reason):
                        self.run_transfer(fault)
                else:
                    self.run_transfer(fault)

    def run_transfer(self, fault):
        vm = self.guest()
        vm.receipts = self.root/fault
        initial, clone = (vm.receipts/phase for phase in ('initial', 'clone'))
        vm.url = 'http://127.0.0.1:1880'
        live = boot_safety.TRANSFER_TARGETS['bootstrap']
        seal = live + '.atomic-sha256'
        stage_target = '/srv/node-red/other-bootstrap.js' if fault == 'stage-path' else live
        stage = stage_target + '.osi-stage.Abc123'
        asset = boot_safety.BOOT_FILES[live][0]
        url = f'http://127.0.0.1:{boot_safety.OFFLINE_DEPLOY_PORT}/{asset}'
        token = 'a'*32
        marker = f'flows-cut: partial download {token} {BOOT_ID} 50 {stage} {url}\r\n'.encode()
        marker_groups = re.fullmatch(boot_safety.PARTIAL_DOWNLOAD, marker).groups()
        for tree in (initial, clone):
            for name, (_source, mode) in boot_safety.BOOT_FILES.items():
                path = tree/name.lstrip('/')
                data = f'old fixture content for {name}\n'.encode()
                if name == seal:
                    data = sha((tree/live.lstrip('/')).read_bytes()).encode() + b'\n'
                write(path, data)
                path.chmod(int(mode or '644', 8))
        if fault == 'boot-file':
            (clone/live.lstrip('/')).chmod(0o600)
        prefix = (ROOT/asset).read_bytes()[:64]
        if fault == 'persisted-prefix':
            prefix = bytes([prefix[0] ^ 1]) + prefix[1:]
        write(clone/stage.lstrip('/'), prefix)
        database = initial/'data/db/farming.db'
        database.parent.mkdir(parents=True)
        with closing(sqlite3.connect(database)) as db:
            db.executescript("""
CREATE TABLE users(username, password_hash, created_at);
INSERT INTO users VALUES ('upgrade-fixture','synthetic-hash','2026-01-02');
CREATE TABLE devices(deveui, name, type_id, created_at, updated_at);
CREATE TABLE device_data(deveui, ambient_temperature, recorded_at);
CREATE TABLE app_settings(key, value);
""" + upgrade_suite.SEED)
        phase = 'initial'
        flow = (b'9'*64, b'image')

        def command(script, timeout=4, *, until=None):
            if until is not None:
                self.assertEqual(until, boot_safety.PARTIAL_DOWNLOAD)
                self.assertIn(boot_safety.CANDIDATE_INSTALL, script)
                return None, marker_groups
            if script == 'cat /proc/sys/kernel/random/boot_id':
                return 0, BOOT_ID
            if script == 'sync' or script.startswith('ip addr add ') or '/auth/login)' in script:
                return 0, ''
            tree = clone if phase == 'clone' else initial
            if script.startswith('sqlite3 '):
                header, delimiter, query = script.partition("<<'SQL'\n")
                self.assertIn(upgrade_suite.DB, shlex.split(header))
                self.assertTrue(delimiter and query.endswith('\nSQL'), 'expected a guest SQL heredoc')
                fixture = tree/upgrade_suite.DB.lstrip('/')
                with closing(sqlite3.connect(fixture.as_uri() + '?mode=ro', uri=True)) as db:
                    rows = [row for statement in query.removesuffix('\nSQL').strip().splitlines()
                            for row in db.execute(statement)]
                return 0, '\n'.join('|'.join('' if value is None else str(value) for value in row) for row in rows)
            if 'if updated_bootstrap_verified' in script and phase == 'clone' and fault == 'bootstrap-selection':
                # Present a different attestation at the selector boundary,
                # after inventory validated the previously visible boot files.
                (tree/seal.lstrip('/')).write_bytes(b'nonmatching digest\n')
            script = re.sub(r'/(?:srv/node-red|etc/init.d|usr/share/node-red|data/db)/',
                            lambda match: str(tree) + match[0], script)
            result = subprocess.run(['sh', '-c', script], capture_output=True, text=True, timeout=min(5, timeout))
            self.assertEqual(result.returncode, 0, result.stderr)
            return 0, result.stdout.strip().replace(str(tree), '')

        def stop(*, cut=False):
            self.assertTrue(cut)
            write(vm.receipts/'qemu-1.exit', b'0\n' if fault == 'exit-status' else b'-9\n')
            write(vm.receipts/'qemu-1.serial', marker)

        def inspect_disk(inspect):
            nonlocal phase
            phase = 'clone'
            try:
                inspect(vm)
            finally:
                phase = 'initial'

        def start():
            if fault == 'fixture':
                with closing(sqlite3.connect(database)) as db, db:
                    db.execute("UPDATE app_settings SET value='changed' WHERE key='upgrade_fixture'")

        credentials = {'username': 'upgrade-fixture', 'password': 'test-password'}

        def login(request, *, timeout):
            self.assertEqual((request.method, request.full_url, json.loads(request.data)),
                             ('POST', vm.url + '/auth/login', credentials))
            return io.BytesIO(b'{}' if fault == 'login' else b'{"token":"fixture-token"}')

        vm.command, vm.stop, vm.inspect_cut, vm.start = command, stop, inspect_disk, start
        vm.flows_receipt = lambda: flow
        before = upgrade_suite.sql(vm, upgrade_suite.READ)
        self.assertEqual(len(before.splitlines()), 4)
        with (patch.object(boot_safety.secrets, 'token_hex', return_value=token),
              patch.object(radio_suite.urllib.request, 'build_opener', return_value=Mock(open=login))):
            boot_safety.check_transfer_cut(vm, ROOT, 'bootstrap', before, credentials)
        if fault == 'success':
            self.assertTrue((vm.receipts/'boot-file-receipts.jsonl').is_file())
            self.assertIn('persisted partial stage', (vm.receipts/'transfer-cut.log').read_text())

    def test_m1_curl_rejects_an_asset_with_the_wrong_digest_before_writing_stage(self):
        data = b'bytes from the private server'
        downloader = self.root/'real-curl'
        downloader.write_text('#!/bin/sh\nprintf %s "$FIXTURE_ASSET" > "$7"\n')
        downloader.chmod(0o700)
        shim = self.root/'curl'
        shim.write_text(boot_safety.PARTIAL_CURL.replace('/usr/bin/curl', str(downloader))
                        .replace('            sync\n', '').replace('/dev/console', '/dev/stdout'))
        shim.chmod(0o700)
        live = self.root/'settings.js'
        url = 'http://127.0.0.1:9876/settings.js'
        for corrupt in (False, True):
            with self.subTest(corrupt=corrupt):
                stage = live.with_name(f'settings.js.osi-stage.{int(corrupt):06}')
                stage.touch()
                env = dict(os.environ, OSI_TEST_LIVE=str(live), OSI_TEST_URL=url, OSI_TEST_TOKEN='a'*32,
                           OSI_TEST_BOOT=BOOT_ID, OSI_TEST_HIT=str(self.root/f'hit-{corrupt}'), OSI_TEST_BYTES='5',
                           OSI_TEST_DIGEST=sha(data), FIXTURE_ASSET=(data + (b'wrong' if corrupt else b'')).decode())
                argv = [shim, '-q', '--proxy', '', '--noproxy', '*', '-fsSLo', stage, url]
                with subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, start_new_session=True) as proc:
                    try:
                        if corrupt:
                            with self.assertRaises(EOFError):
                                read_stop_marker(proc.stdout)
                            self.assertEqual(proc.wait(timeout=3), 96)
                            self.assertEqual(stage.read_bytes(), b'')
                        else:
                            self.assertIsNotNone(re.fullmatch(boot_safety.PARTIAL_DOWNLOAD, read_stop_marker(proc.stdout)))
                            self.assertEqual(stage.read_bytes(), data[:5])
                    finally:
                        if proc.poll() is None:
                            os.killpg(proc.pid, signal.SIGKILL)
                        proc.wait(timeout=4)
