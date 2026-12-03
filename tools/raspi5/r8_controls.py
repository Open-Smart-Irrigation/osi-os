"""Host-only controls shared by the Pi 4 and Pi 5 acceptance tests."""
from contextlib import closing
import hashlib
import json
import os
from pathlib import Path
import re
import select
import shlex
import signal
import sqlite3
import subprocess
import tempfile
from unittest.mock import Mock, call, patch

import acceptance
import boot_safety
import suite_vm


ROOT = Path(__file__).resolve().parents[2]
CURRENT = 'a3e44b7a6e3c0b72fdc7fedeb37a6b61c955ccb5'
BOOT_ID = '7e678600-8618-4f93-9ce7-8fc498ba5eb5'
PROFILE = '{"mode":"setup","verified":true,"effectiveRole":"admin","scopedAccess":false}'
GOOD = {'digest': 'a'*64, 'active': 'image', 'origin': 'b'*64, 'broker': 'device_0016C001F1000001'}
STALE = dict(GOOD, digest='c'*64, broker=boot_safety.STALE_BROKER)
COMMIT = f"node-red.init: committed flows.json digest={GOOD['digest']} stamp=image\r\n".encode()


class R8Controls:
    def guest(self):
        vm = self.guest_class.__new__(self.guest_class)
        vm.private, vm.boots, vm.command, vm.note = False, 1, Mock(), Mock()
        return vm

    def test_first_account_requires_exact_stored_role_and_gui_login(self):
        legacy = 'bc561582ce1e41cb2ca6002ee0f473ece36d6abf'
        cases = [
            (CURRENT, (), ('admin',), 0, PROFILE, None),
            (legacy, (), ('researcher',), 0, PROFILE, None),
            (CURRENT, (), ('researcher',), 0, PROFILE, 'sole new account'),
            (CURRENT, (), (), 0, PROFILE, 'sole new account'),
            (CURRENT, (), ('admin', 'admin'), 0, PROFILE, 'sole new account'),
            (CURRENT, (), ('admin',), 1, PROFILE, 'GUI setup check failed'),
            (CURRENT, (), ('admin',), 0, '', 'login and authenticated profile'),
            (CURRENT, ('admin',), ('admin',), 0, PROFILE, 'accounts already present'),
        ]
        for revision, initial, stored, status, stdout, error in cases:
            with self.subTest(revision=revision, stored=stored, status=status, stdout=stdout, error=error), \
                    closing(sqlite3.connect(':memory:')) as db:
                db.execute('CREATE TABLE users(username, role)')
                db.executemany("INSERT INTO users VALUES ('emulator-admin', ?)", ((role,) for role in initial))

                def read_sql(_vm, query, *, readonly):
                    self.assertTrue(readonly)
                    return '\n'.join('|'.join(map(str, row)) for row in db.execute(query))

                def browser(*_args, **_kwargs):
                    db.executemany("INSERT INTO users VALUES ('emulator-admin', ?)", ((role,) for role in stored))
                    return subprocess.CompletedProcess([], status, stdout)

                vm = self.guest()
                vm.url = 'http://127.0.0.1:1234'
                vm.command.return_value = (0, '')
                with (patch.object(acceptance, 'sql', side_effect=read_sql),
                      patch.object(acceptance.subprocess, 'run', side_effect=browser) as gui):
                    if error:
                        with self.assertRaisesRegex(RuntimeError, error):
                            acceptance.first_account(vm, 'test-password', revision)
                    else:
                        self.assertIn(f'stored {stored[0]}', acceptance.first_account(vm, 'test-password', revision))
                    if initial:
                        gui.assert_not_called()

    def test_browser_probe_refuses_a_missing_or_failed_login_even_with_an_admin_profile(self):
        with tempfile.TemporaryDirectory() as directory:
            module = Path(directory)/'playwright'
            module.mkdir()
            (module/'index.js').write_text("""
let current = 'about:blank';
const page = {
  route: async () => {},
  goto: async url => { current = url; },
  url: () => current,
  locator: () => ({ fill: async () => {}, click: async () => {} }),
  waitForURL: async () => {},
  waitForFunction: async () => {},
  evaluate: async (_fn, token) => token ? { role: 'admin', features: { scoped_access: false } } : 'stored-token',
  waitForResponse: async predicate => {
    const path = current.endsWith('/register') && !page.registered ? '/auth/register' : '/auth/login';
    page.registered = true;
    const login = path === '/auth/login';
    const response = {
      url: () => 'http://127.0.0.1:1234' + path,
      request: () => ({ method: () => 'POST' }),
      ok: () => !login || process.env.LOGIN_CONTROL !== 'failed',
    };
    if (!predicate(response) || (login && process.env.LOGIN_CONTROL === 'missing')) throw Error('no response');
    return response;
  },
};
exports.chromium = { launch: async () => ({ newPage: async () => page, close: async () => {} }) };
""")
            for control in ('ok', 'missing', 'failed'):
                with self.subTest(control=control):
                    result = subprocess.run(['node', ROOT/'tools/raspi5/gui-suite.cjs',
                                             'setup', 'http://127.0.0.1:1234'],
                                            env=dict(os.environ, NODE_PATH=directory, LOGIN_CONTROL=control),
                                            input='test-password\n', capture_output=True, text=True, timeout=5)
                    if control == 'ok':
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertEqual(json.loads(result.stdout), json.loads(PROFILE))
                    else:
                        self.assertNotEqual(result.returncode, 0)
                        self.assertEqual(result.stdout, '')

    def test_bootstrap_fence_requires_the_coordinated_restart_and_drained_requests(self):
        for fault in ('none', 'undrained', 'invalid sentinel', 'same pid', 'no api'):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as directory:
                run = Path(directory)
                sentinel = run/'osi-identity-restart.json'
                sentinel.write_text('pending')
                (run/'stamp').touch()
                requests = run/'osi-node-red-restart-requests'
                requests.mkdir()
                if fault == 'undrained':
                    (requests/'one.json').write_text('queued')
                fence = (boot_safety.BOOTSTRAP_RESTART_FENCE.replace('/var/run', str(run))
                         .replace('/etc/osi-bootstrap.done', str(run/'stamp'))
                         .replace('"/etc/init.d/$name" stop', 'stop_fixture "$name"'))
                setup = f"""
clock=0
pid=10
identity=9
cut() {{ printf '%s\\n' "$clock"; }}
sleep() {{
    clock=$((clock + 1))
    if [ '{fault}' != 'same pid' ]; then pid=11; fi
    rm -f {sentinel}
}}
ubus() {{ printf '%s\\n' "$*"; }}
jsonfilter() {{
    case "$*" in
        *phase*) [ -f {sentinel} ] && printf restart_pending ;;
        *reason*) [ '{fault}' != 'invalid sentinel' ] && [ -f {sentinel} ] && printf chirpstack_bootstrap ;;
        *osi-identityd*) printf '%s' "$identity" ;;
        *) printf '%s' "$pid" ;;
    esac
}}
logread() {{
    echo 'osi-bootstrap: bootstrap completed successfully'
    echo 'osi-bootstrap: Node-RED restart requested after bootstrap'
}}
curl() {{ [ '{fault}' = 'no api' ] && printf 000 || printf 401; }}
stop_fixture() {{
    if [ "$1" = osi-identityd ]; then identity=; touch {run/'stopped'}; else pid=; fi
}}
kill() {{ return 1; }}
"""
                result = subprocess.run(['sh', '-c', setup + fence, 'fence', '4'],
                                        capture_output=True, text=True, timeout=5)
                if fault == 'none':
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertTrue(result.stdout.endswith(' 10 11\n'))
                    self.assertTrue((run/'stopped').exists())
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse((run/'stopped').exists())

    def test_boot_one_serial_cannot_satisfy_the_later_boot(self):
        with tempfile.TemporaryDirectory() as directory:
            vm = self.guest()
            vm.work = vm.receipts = Path(directory)
            (vm.work/'cmdline.txt').write_text('root=/dev/mmcblk0p2')
            vm.process = vm.bridge = vm.radio = vm.upgrade = None
            vm.direct_io, vm.port, vm.buf = True, 1234, COMMIT
            vm.qemu_args = Mock(return_value=['mock-qemu'])
            with (patch.object(suite_vm.subprocess, 'Popen'), patch.object(suite_vm.select, 'select', return_value=([], [], [])),
                  self.assertRaisesRegex(TimeoutError, 'guest serial timed out')):
                try:
                    vm.start(before_console=suite_vm.FLOWS_COMMITTED)
                finally:
                    vm.radio.close()
            self.assertEqual(vm.boots, 2)

    def test_later_boot_checks_stale_disk_real_markers_cut_exit_and_recovery(self):
        for fault in ('none', 'no-op', 'boot one', 'missing stale', 'wrong digest', 'wrong stamp', 'wrong exit', 'wrong disk'):
            with self.subTest(fault=fault):
                vm = self.guest()
                vm.start, vm.stop, vm.verify_flows_receipt = Mock(), Mock(), Mock()

                def reboot(_shell, *, before_console, inspect_before_launch):
                    inspect_before_launch(vm)
                    if fault != 'boot one':
                        vm.boots = 3  # the pre-init clone used launch 2
                    marker = COMMIT
                    if fault == 'wrong digest':
                        marker = marker.replace(GOOD['digest'].encode(), b'd'*64)
                    if fault == 'wrong stamp':
                        marker = marker.replace(b'stamp=image', b'stamp=deployed')
                    return re.search(before_console, marker).groups()

                vm.upgrade_reboot = Mock(side_effect=reboot)
                vm.require_qemu_exit = Mock(side_effect=RuntimeError('expected QEMU exit -9') if fault == 'wrong exit' else None)
                vm.verify_cut_disk = Mock(side_effect=lambda _phase, _expected, *, inspect: inspect(vm))
                inspected = GOOD if fault == 'missing stale' else STALE
                recovered = STALE if fault == 'wrong disk' else GOOD
                setup = (GOOD, GOOD if fault == 'no-op' else STALE)
                with (patch.object(acceptance, 'fence_bootstrap_restart') as fence,
                      patch.object(acceptance, 'later_flows_state', side_effect=[setup, inspected, recovered, GOOD]) as state,
                      patch.object(acceptance, 'wait_for_api') as api, patch.object(acceptance, 'ready') as ready):
                    if fault == 'none':
                        acceptance.cut_on_later_boot(vm)
                        vm.verify_cut_disk.assert_called_once()
                        vm.start.assert_called_once_with()
                        api.assert_called_once_with(vm)
                        ready.assert_called_once_with(vm)
                    else:
                        with self.assertRaises(RuntimeError):
                            acceptance.cut_on_later_boot(vm)
                        vm.start.assert_not_called()
                    fence.assert_called_once_with(vm)
                    self.assertEqual(state.call_args_list[0], call(vm, stale=True))
                    if fault in ('wrong exit', 'wrong disk', 'none'):
                        vm.stop.assert_called_once_with(cut=True)
                        vm.require_qemu_exit.assert_called_once_with(-9)
                    else:
                        vm.stop.assert_not_called()

    def test_undrained_restart_prevents_the_stale_edit(self):
        vm = self.guest()
        with (patch.object(acceptance, 'fence_bootstrap_restart', side_effect=RuntimeError('undrained restart')),
              patch.object(acceptance, 'later_flows_state') as state,
              self.assertRaisesRegex(RuntimeError, 'undrained restart')):
            acceptance.cut_on_later_boot(vm)
        state.assert_not_called()

    def test_stale_edit_changes_only_the_broker_and_preserves_the_factory_origin(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            rom, live = root/'rom', root/'flows.json'
            broker = {'id': 'broker', 'type': 'mqtt-broker', 'name': 'OSI Cloud Broker',
                      'clientid': GOOD['broker']}
            original = (json.dumps([broker], indent=2) + '\n').encode()
            rom.write_bytes(b'fixture ROM flows')
            origin = hashlib.sha256(rom.read_bytes()).hexdigest()
            (root/'.image-flows-origin').write_text(origin + '\n')
            live.write_bytes(original)
            node = ['node', '-', root, rom, 'stale', GOOD['broker'].removeprefix('device_')]
            result = subprocess.run(node, input=boot_safety.LATER_FLOWS_JS, capture_output=True,
                                    text=True, check=True, timeout=4)
            expected, stale = json.loads(result.stdout)
            self.assertEqual(expected['digest'], hashlib.sha256(original).hexdigest())
            self.assertEqual(stale['digest'], hashlib.sha256(live.read_bytes()).hexdigest())
            self.assertNotEqual(expected['digest'], stale['digest'])
            self.assertEqual(json.loads(live.read_bytes()), [dict(broker, clientid=boot_safety.STALE_BROKER)])
            self.assertEqual([expected['origin'], stale['origin']], [origin, origin])
            result = subprocess.run(node, input=boot_safety.LATER_FLOWS_JS, capture_output=True, text=True, timeout=4)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('live broker differs', result.stderr)

    def test_transfer_matches_shipped_fetch_and_forwards_other_argv_unchanged(self):
        deploy = (ROOT/'deploy.sh').read_text()
        fetch = re.search(r'^fetch\(\) \{\n.*?^\}', deploy, re.MULTILINE | re.DOTALL)[0]
        launcher = (ROOT/'scripts/deploy-offline-runtime.js').read_text()
        self.assertIn(f'const cfg = {{ port: {boot_safety.OFFLINE_DEPLOY_PORT}, wait: false }};', launcher)
        prefix = ['-q', '--proxy', '', '--noproxy', '*', '-fsSLo']
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            real = root/'real-curl'
            payload = b'one complete verified asset'
            real.write_text(f"""#!/usr/bin/env python3
import json, os, pathlib, sys
if sys.argv[-2] == os.environ['OSI_TEST_HIT'] + '/asset':
    pathlib.Path(sys.argv[-2]).write_bytes({payload!r})
else:
    print(json.dumps(sys.argv[1:]))
""")
            real.chmod(0o755)
            shim = root/'curl'
            shim.write_text(boot_safety.PARTIAL_CURL.replace('/usr/bin/curl', str(real))
                            .replace('            sync\n', '').replace('/dev/console', '/dev/stdout'))
            shim.chmod(0o755)
            for target, live in boot_safety.TRANSFER_TARGETS.items():
                with self.subTest(target=target):
                    asset = boot_safety.BOOT_FILES[live][0]
                    base = f'http://127.0.0.1:{boot_safety.OFFLINE_DEPLOY_PORT}'
                    url = f'{base}/{asset}'
                    path = root/Path(live).name
                    stage = path.with_name(path.name + '.osi-stage.Abc123')
                    stage.touch()
                    env = dict(os.environ, PATH=f'{root}:{os.environ["PATH"]}', BASE=base, DEPLOY_OFFLINE_MODE='1',
                               OSI_TEST_LIVE=str(path), OSI_TEST_URL=url, OSI_TEST_TOKEN='f'*32,
                               OSI_TEST_BOOT=BOOT_ID, OSI_TEST_HIT=str(root/f'hit-{target}'),
                               OSI_TEST_BYTES='5', OSI_TEST_DIGEST=hashlib.sha256(payload).hexdigest())
                    invalid_calls = [
                        [*prefix[:2], *prefix[3:], str(stage), url],
                        [*prefix[:2], 'proxy', *prefix[3:], str(stage), url],
                        [*prefix[:4], 'expanded.txt', *prefix[5:], str(stage), url],
                        [*prefix, str(stage), url.replace('127.0.0.1', 'localhost')],
                        [*prefix, str(stage), url.replace(':9876/', ':9877/')],
                        [*prefix, str(stage), f'{base}/other/{Path(asset).name}'],
                        [*prefix, str(stage), f'{base}/rom/{Path(asset).name}'],
                        [*prefix, str(root/Path(asset).name), url],
                        [*prefix, str(root/('node-red.osi-stage.Abc123' if target == 'settings'
                                          else 'settings.js.osi-stage.Abc123')), url],
                        [*prefix, str(stage)+'/ugly', url],
                        ['--version'],
                    ]
                    for args in invalid_calls:
                        result = subprocess.run([shim, *args], env=env, capture_output=True, check=True, timeout=3)
                        self.assertEqual(json.loads(result.stdout), args)
                    self.assertEqual(stage.read_bytes(), b'')
                    with subprocess.Popen(['sh', '-c', fetch+'\nfetch "$1" "$2"', 'fetch', asset, stage],
                                          env=env, stdout=subprocess.PIPE, start_new_session=True) as proc:
                        try:
                            self.assertTrue(select.select([proc.stdout], [], [], 4)[0], 'stand-in did not report its stop')
                            self.assertEqual(proc.stdout.readline(), b'\n')
                            marker = proc.stdout.readline()
                            self.assertIsNotNone(re.fullmatch(boot_safety.PARTIAL_DOWNLOAD, marker))
                            self.assertIsNone(proc.poll())
                            self.assertEqual(stage.read_bytes(), payload[:5])
                            # The same exact invocation cannot acquire a second claim.
                            duplicate = subprocess.run([shim, *prefix, stage, url], env=env,
                                                       capture_output=True, timeout=3)
                            self.assertEqual((duplicate.returncode, duplicate.stdout), (96, b''))
                        finally:
                            os.killpg(proc.pid, signal.SIGKILL)
                            proc.wait(timeout=4)

    def test_serial_completion_preceding_the_partial_marker_is_failure(self):
        vm = self.guest()
        vm.send = Mock()
        token = 'a'*16
        completion = f'BEGIN{token}\r\n\r\nEND{token} 0\r\n'.encode()
        marker = f'flows-cut: partial download {"b"*32} {BOOT_ID} 50 /tmp/s.osi-stage.Abc123 http://127.0.0.1:9876/asset\r\n'.encode()
        del vm.command
        with patch.object(suite_vm.secrets, 'token_hex', return_value=token):
            vm.buf = completion + marker
            self.assertEqual(vm.command('true', until=boot_safety.PARTIAL_DOWNLOAD), (0, ''))
            vm.buf = marker + completion
            code, receipt = vm.command('true', until=boot_safety.PARTIAL_DOWNLOAD)
            self.assertIsNone(code)
            self.assertEqual(receipt, re.fullmatch(boot_safety.PARTIAL_DOWNLOAD, marker).groups())

    def test_installer_bypass_does_not_cut_even_if_installer_succeeds(self):
        vm = self.guest()
        vm.boots, vm.stop, vm.verify_cut_disk = 1, Mock(), Mock()
        vm.flows_receipt = Mock(return_value=(GOOD['digest'].encode(), b'image'))
        vm.command.side_effect = [(0, ''), (0, BOOT_ID), (0, '')]
        with (patch.object(boot_safety, 'boot_files_receipt', return_value={}),
              self.assertRaisesRegex(RuntimeError, 'installer exited 0 before the settings transfer cut')):
            boot_safety.check_transfer_cut(vm, ROOT, 'settings', 'fixture', {})
        vm.stop.assert_not_called()
        vm.verify_cut_disk.assert_not_called()

    def test_transfer_rejects_completion_after_marker_and_duplicate_or_replayed_receipts(self):
        token = 'b'*32
        path = boot_safety.TRANSFER_TARGETS['settings']
        asset = boot_safety.BOOT_FILES[path][0]
        url = f'http://127.0.0.1:{boot_safety.OFFLINE_DEPLOY_PORT}/{asset}'
        marker = f'flows-cut: partial download {token} {BOOT_ID} 50 {path}.osi-stage.Abc123 {url}\r\n'.encode()
        completion = f'flows-cut: installer completed {token}\r\n'.encode()
        for transcript, error in [(marker + completion, 'before installer completion'),
                                  (marker * 2, 'one blocked invocation'),
                                  (marker.replace(BOOT_ID.encode(), b'0'*36), 'wrong boot-file transfer')]:
            with self.subTest(error=error), tempfile.TemporaryDirectory() as directory:
                vm = self.guest()
                vm.receipts = Path(directory)
                (vm.receipts/'qemu-1.serial').write_bytes(transcript)
                (vm.receipts/'qemu-1.exit').write_text('-9\n')
                vm.flows_receipt = Mock(return_value=(GOOD['digest'].encode(), b'image'))
                receipt = re.search(boot_safety.PARTIAL_DOWNLOAD, transcript).groups()
                vm.command.side_effect = [(0, ''), (0, BOOT_ID), (None, receipt)]
                vm.stop, vm.verify_cut_disk = Mock(), Mock()
                with (patch.object(boot_safety, 'boot_files_receipt', return_value={}),
                      patch.object(boot_safety.secrets, 'token_hex', return_value=token),
                      self.assertRaisesRegex(RuntimeError, error)):
                    boot_safety.check_transfer_cut(vm, ROOT, 'settings', 'fixture', {})
                if error == 'wrong boot-file transfer':
                    vm.stop.assert_not_called()
                else:
                    vm.stop.assert_called_once_with(cut=True)
                vm.verify_cut_disk.assert_not_called()

    def test_disk_checks_reject_short_boot_files_wrong_modes_and_forged_seals(self):
        old = {path: ('a'*64, mode or '644') for path, (_source, mode) in boot_safety.BOOT_FILES.items()}
        new = {path: ('b'*64, state[1]) for path, state in old.items()}
        vm = self.guest()
        for target, bad in [('init', ('c'*64, '755')), ('init', ('a'*64, '644')),
                            ('bootstrap', ('b'*64, '644')), ('bootstrap', ('c'*64, '644'))]:
            live = boot_safety.TRANSFER_TARGETS[target]
            with self.subTest(target=target, bad=bad):
                state = dict(old, **{live: bad})
                if target == 'bootstrap':
                    state[live+'.atomic-sha256'] = ('d'*64, '644')
                with (patch.object(boot_safety, 'boot_files_receipt', return_value=state),
                      self.assertRaisesRegex(RuntimeError, 'complete old/new')):
                    boot_safety.verify_boot_files(vm, old, new, live)

    def test_bootstrap_selector_ignores_unsealed_or_mismatched_partial_script(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            updated, rom = root/'updated', root/'rom'
            selector = boot_safety.bootstrap_selector(ROOT)
            vm = self.guest()
            rom.write_text('valid ROM fallback')
            updated.write_text('valid previous updated script')
            receipt = root/'updated.atomic-sha256'
            receipt.write_text(hashlib.sha256(updated.read_bytes()).hexdigest())

            def run_shell(script, timeout):
                script = (script.replace('/srv/node-red/chirpstack-bootstrap.js', shlex.quote(str(updated)))
                          .replace('/usr/share/node-red/chirpstack-bootstrap.js', shlex.quote(str(rom))))
                result = subprocess.run(['sh', '-c', script], capture_output=True, text=True, timeout=timeout)
                return result.returncode, result.stdout.strip()

            vm.command.side_effect = run_shell
            self.assertTrue(boot_safety.bootstrap_selection(vm, selector).endswith(str(updated)))
            updated.write_text('partial')
            self.assertTrue(boot_safety.bootstrap_selection(vm, selector).endswith(str(rom)))
            receipt.unlink()
            self.assertTrue(boot_safety.bootstrap_selection(vm, selector).endswith(str(rom)))
