"""Host-only controls shared by the Pi 4 and Pi 5 later-boot tests."""
from contextlib import nullcontext
import gzip
import hashlib
import itertools
import json
from pathlib import Path
import shutil
import stat
import struct
import subprocess
import tempfile
from types import SimpleNamespace
from unittest.mock import Mock, patch

import acceptance
import offline_flows
import suite_vm
from boot_safety import STALE_BROKER


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


class OfflineLaterBootControls:
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.upper = root/'upper'
        self.rom = root/'shipped-flows.json'
        self.rom.write_text('factory flows\n')
        self.eui = '0016C001F1000001'
        self.live = self.upper/'srv/node-red/flows.json'
        self.live.parent.mkdir(parents=True)
        (self.live.parent/'.image-flows-origin').write_text(digest(self.rom) + '\n')
        self.broker = {'id': 'broker', 'type': 'mqtt-broker', 'name': 'OSI Cloud Broker', 'clientid': f'device_{self.eui}'}
        self.original = (json.dumps([self.broker, {'id': 'tab', 'type': 'tab'}], indent=2) + '\n').encode()
        self.live.write_bytes(self.original)
        self.live.chmod(0o640)
        origin = self.live.parent/'.image-flows-origin'
        self.good = {'digest': digest(self.live), 'eui': self.eui, 'origin': digest(self.rom),
                     'originBytes': digest(origin), 'active': 'image', 'broker': self.broker['clientid'], 'nodes': 2}

    def stage(self, **changes):
        return offline_flows.stage_offline_flows(self.upper, dict(self.good, **changes))

    def test_factory_flows_boot_retries_only_one_proven_growth_exit(self):
        work = self.upper.parent
        disk = work/'sd.img'
        serial = work/'qemu-1.serial'
        marker = (b'a'*64, b'image')
        original = bytearray(512)
        struct.pack_into('<II', original, 454, 1, 1)
        struct.pack_into('<II', original, 470, 2, 3)
        original[440:444] = b'OSID'
        original[510:] = b'\x55\xaa'
        for case in ('legacy', 'growth', 'setup-command-interrupted', 'setup-prior-commit', 'live', 'nonzero',
                     'unchanged', 'rewritten-id', 'short-growth', 'poweroff', 'prior-commit', 'incomplete-serial',
                     'second-exit'):
            with self.subTest(case=case):
                disk.write_bytes(original + bytes(7 * 512))
                serial.write_bytes(b'')
                vm = Mock(work=work, receipts=work, private=False, direct_io=True, boots=1, waits=())
                vm.complete_serial.side_effect = serial.read_bytes
                if case == 'incomplete-serial':
                    vm.complete_serial.side_effect = RuntimeError('incomplete guest serial receipt')
                vm.process.wait.return_value = 1 if case == 'nonzero' else 0
                if case == 'live':
                    vm.process.wait.side_effect = subprocess.TimeoutExpired('qemu', 5)

                def grow_disk():
                    changed = bytearray(original)
                    if case == 'growth':
                        changed[467:470] = b'\x03\xff\xff'  # Parted recomputes the ending CHS address.
                    struct.pack_into('<I', changed, 474, {'unchanged': 3, 'short-growth': 4}.get(case, 6))
                    if case == 'rewritten-id':
                        changed[440:444] = b'FAIL'
                    with disk.open('r+b') as stream:
                        stream.write(changed)

                def boot(**_kwargs):
                    if case == 'legacy' or (vm.start.call_count == 2 and case != 'second-exit'):
                        return marker
                    grow_disk()
                    if case == 'poweroff':
                        serial.write_bytes(b'root@chirpstack-test:~# [  403.700635] reboot: Power down\r\n')
                    if case == 'prior-commit':
                        serial.write_bytes(b'node-red.init: committed flows.json digest=' + marker[0] + b' stamp=image\n')
                    raise RuntimeError('guest serial closed')

                if case in ('setup-command-interrupted', 'setup-prior-commit'):
                    def command(script, _timeout):
                        if vm.start.call_count == 1:
                            grow_disk()
                            if case == 'setup-prior-commit':
                                serial.write_bytes(b'node-red.init: committed flows.json digest=' + marker[0]
                                                   + b' stamp=image\n')
                            return 1, ''
                        if script == offline_flows.GEOMETRY:
                            return 0, '2 6 65536'
                        self.assertIn(offline_flows.BOOT_ONE_READY, script)
                        return 0, ''

                    vm.command.side_effect = command
                    if case == 'setup-prior-commit':
                        with self.assertRaisesRegex(RuntimeError, 'guest command returned 1'):
                            offline_flows.start_factory(vm)
                        vm.start.assert_called_once_with()
                    else:
                        self.assertEqual(offline_flows.start_factory(vm)[0], (2, 6, 65536))
                        self.assertEqual(vm.start.call_count, 2)
                    vm.require_qemu_exit.assert_called_once_with(0)
                    continue
                vm.start.side_effect = boot
                if case in ('legacy', 'growth'):
                    self.assertEqual(offline_flows.start_factory(vm, before_console=suite_vm.FLOWS_COMMITTED)[0], marker)
                else:
                    with self.assertRaisesRegex(RuntimeError, 'guest serial closed|incomplete guest serial receipt'):
                        offline_flows.start_factory(vm, before_console=suite_vm.FLOWS_COMMITTED)
                self.assertEqual(vm.start.call_count, 2 if case in ('growth', 'second-exit') else 1)
                if case in ('growth', 'second-exit'):
                    vm.stop.assert_called_once_with()
                    vm.require_qemu_exit.assert_called_once_with(0)

    def test_cold_boot_follows_only_one_proven_growth_exit(self):
        work = self.upper.parent
        disk, serial, archive = work/'sd.img', work/'qemu-1.serial', work/'verified-candidate.img'
        original = bytearray(512)
        struct.pack_into('<II', original, 454, 1, 1)
        struct.pack_into('<II', original, 470, 2, 3)
        original[510:] = b'\x55\xaa'
        grown = bytearray(original)
        struct.pack_into('<I', grown, 474, 6)
        lost = RuntimeError('guest serial closed')
        outcomes = {'steady': [None], 'growth': [lost, None], 'second-exit': [lost, lost],
                    'crash': [lost], 'unchanged': [lost], 'no-archive': [lost]}
        for pack, (case, waits) in itertools.product((gzip.compress, bytes), outcomes.items()):
            with self.subTest(case=case, archive=pack.__name__):
                archive.write_bytes(pack(original))
                disk.write_bytes((original if case == 'unchanged' else grown) + bytes(7 * 512))
                serial.write_bytes(b'')
                vm = Mock(work=work, private=False, direct_io=True)
                vm.complete_serial.side_effect = serial.read_bytes

                def leave(timeout):
                    # Shutdown goes on for seconds after it ended the readiness command.
                    if timeout < 10:
                        raise subprocess.TimeoutExpired('qemu', timeout)
                    return 1 if case == 'crash' else 0

                vm.process.wait.side_effect = leave
                rows = {}

                def run(label, check):
                    # Only the first case is under test; the others need a real guest.
                    if label == 'Cold boot':
                        try:
                            rows[label] = check()
                        except RuntimeError as error:
                            rows[label] = error

                with (patch.object(acceptance, 'ready', side_effect=waits) as ready,
                      patch.object(acceptance, 'checked', return_value='0.9.0\nchirpstack 4.12.1'),
                      patch.object(acceptance.tailscale_boot, 'image_receipt', return_value='')):
                    acceptance.stock_cases(vm, SimpleNamespace(osi_version='0.9.0', chirpstack_version='4.12.1'),
                                           run, log=Mock(), archive=None if case == 'no-archive' else archive)
                self.assertEqual(ready.call_count, len(waits))
                self.assertEqual(vm.start.call_count, 1 if case in ('growth', 'second-exit') else 0)
                if case in ('steady', 'growth'):
                    self.assertIn('/gui/ served', rows['Cold boot'])
                else:
                    self.assertIs(rows['Cold boot'], lost)

    def test_later_cut_checks_offset_support_before_opening_fuse(self):
        help_result = subprocess.CompletedProcess(['fuse2fs', '--help'], 1, b'-o offset=<bytes>\n')
        version_result = subprocess.CompletedProcess(['fusermount3', '--version'], 0)
        with (patch.object(offline_flows.subprocess, 'run', side_effect=[help_result, version_result]) as command,
              patch.object(offline_flows.os, 'open', return_value=42) as device,
              patch.object(offline_flows.os, 'close') as close):
            offline_flows.check_host_tools()
            self.assertEqual([call.args[0][0] for call in command.call_args_list], ['fuse2fs', 'fusermount3'])
            device.assert_called_once()
            close.assert_called_once_with(42)
        help_result.stdout = b'options without offset support'
        with (patch.object(offline_flows.subprocess, 'run', return_value=help_result),
              patch.object(offline_flows.os, 'open') as device,
              self.assertRaisesRegex(RuntimeError, 'byte offset')):
            offline_flows.check_host_tools()
        device.assert_not_called()

    def test_control_requires_401_before_reporting_the_boot_and_pid(self):
        boot = '7e678600-8618-4f93-9ce7-8fc498ba5eb5'
        for code in (401, 200, 503):
            with self.subTest(code=code):
                vm = Mock()

                def command(script, timeout):
                    fixture = f"""
ubus() {{ :; }}
jsonfilter() {{ printf '202\n'; }}
curl() {{ printf '{code}'; }}
cat() {{ printf '{boot}\n'; }}
logger() {{ :; }}
"""
                    script = script.replace('/var/run', str(self.upper/'empty-run'))
                    result = subprocess.run(['sh', '-c', fixture + script], capture_output=True,
                                            text=True, timeout=timeout)
                    return result.returncode, result.stdout.strip()

                vm.command.side_effect = command
                if code == 401:
                    self.assertEqual(offline_flows.observe_control(vm), f'{boot} 202')
                else:
                    with self.assertRaisesRegex(RuntimeError, 'guest command returned'):
                        offline_flows.observe_control(vm)

    def test_first_boot_accepts_completed_restart_and_rechecks_after_api(self):
        run = self.upper/'run'
        run.mkdir()
        requests = run/'osi-node-red-restart-requests'
        requests.mkdir()
        stamp = self.upper/'done'
        env_file = self.upper/'chirpstack.env'
        stamp.touch()
        env_file.write_text('CHIRPSTACK_APP_SENSORS=12345678-abc\n')
        ready = (offline_flows.BOOT_ONE_READY.replace('/var/run', str(run))
                 .replace('/etc/osi-bootstrap.done', str(stamp))
                 .replace('/srv/node-red/.chirpstack.env', str(env_file)))
        for fault in ('none', 'no-request-log', 'no-stamp', 'api-down', 'pending-after-api'):
            with self.subTest(fault=fault):
                setup = f"""
logread() {{
    echo 'osi-bootstrap: bootstrap completed successfully'
    if [ '{fault}' != no-request-log ]; then echo 'osi-bootstrap: Node-RED restart requested after bootstrap'; fi
}}
curl() {{
    case '{fault}' in
        api-down) printf 000 ;;
        pending-after-api) touch {requests/'late.json'}; printf 401 ;;
        *) printf 401 ;;
    esac
}}
"""
                if fault == 'no-stamp':
                    stamp.unlink()
                result = subprocess.run(['sh', '-c', setup + ready], capture_output=True, timeout=4)
                self.assertEqual(result.returncode == 0, fault == 'none')
                stamp.touch(exist_ok=True)

    def test_exact_stale_bytes_match_the_reviewed_transform(self):
        initial_inode = self.live.stat().st_ino
        stale = self.stage()
        expected = self.original.replace(self.broker['clientid'].encode(), STALE_BROKER.encode())
        self.assertEqual(self.live.read_bytes(), expected)
        self.assertEqual(stale['digest'], hashlib.sha256(expected).hexdigest())
        self.assertEqual((self.good['origin'], self.good['active']), (stale['origin'], stale['active']))
        offline_flows.verify_factory_flows(self.upper, stale)
        self.live.write_bytes(expected + b' ')
        with self.assertRaisesRegex(RuntimeError, 'origin or topology differ'):
            offline_flows.verify_factory_flows(self.upper, stale)
        self.assertEqual(self.live.stat().st_ino, initial_inode)
        self.assertEqual(stat.S_IMODE(self.live.stat().st_mode), 0o640)

    def test_failed_shutdown_and_wrong_checkpoint_leave_bytes_intact(self):
        vm = Mock()
        vm.direct_io, vm.process, vm.bridge = True, None, None
        vm.require_poweroff.side_effect = RuntimeError('expected QEMU exit 0')
        with (patch.object(offline_flows.subprocess, 'Popen') as launch,
              patch.object(offline_flows, 'replay_overlay_journal') as replay,
              self.assertRaisesRegex(RuntimeError, 'expected QEMU exit 0'),
              offline_flows.mounted_overlay(vm, self.live, (1, 1, 65536), writable=True, replay_journal=True)):
            self.fail('bad exit reached writeable mount')
        launch.assert_not_called()
        replay.assert_not_called()
        guest = suite_vm.Guest.__new__(suite_vm.Guest)
        guest.private = True
        guest.send, guest.expect, guest.wait_for_reboot, guest.stop = Mock(), Mock(), Mock(), Mock()
        guest.expect.side_effect = TimeoutError('no power-down marker')
        with self.assertRaisesRegex(TimeoutError, 'power-down'):
            guest.poweroff()
        guest.send.assert_called_once_with(b'sync && poweroff\n')
        guest.expect.assert_called_once_with(suite_vm.POWER_DOWN, 600)
        guest.wait_for_reboot.assert_not_called()
        guest.stop.assert_not_called()
        guest.receipts, guest.boots = self.upper.parent, 1
        (guest.receipts/'qemu-1.exit').write_text('0\n')
        serial = guest.receipts/'qemu-1.serial'
        serial.write_bytes(b'reboot: Restarting system\r\n')
        with self.assertRaisesRegex(RuntimeError, 'missing guest power-down'):
            guest.require_poweroff()
        serial.write_bytes(b'[ 123.456] reboot: Power down\r\n')
        guest.require_poweroff()
        with self.assertRaisesRegex(RuntimeError, 'Boot 1 checkpoint'):
            self.stage(digest='f'*64)
        self.assertEqual(self.live.read_bytes(), self.original)

    def test_noop_origin_drift_and_wrong_topology_fail_closed(self):
        origin = self.live.parent/'.image-flows-origin'
        origin.write_text('f'*64 + '\n')
        with self.assertRaises(subprocess.CalledProcessError):
            self.stage()
        self.assertEqual(self.live.read_bytes(), self.original)
        origin.write_text(digest(self.rom) + '\n')
        active = self.live.parent/'payloads/active'
        active.parent.mkdir()
        active.symlink_to('absent')
        with self.assertRaises(subprocess.CalledProcessError):
            self.stage()
        self.assertEqual(self.live.read_bytes(), self.original)
        active.unlink()
        stale = self.original.replace(self.broker['clientid'].encode(), STALE_BROKER.encode())
        self.live.write_bytes(stale)
        with self.assertRaises(subprocess.CalledProcessError):
            self.stage(digest=digest(self.live))
        self.assertEqual(self.live.read_bytes(), stale)

    def test_control_clone_requires_one_serving_start_from_a_complete_log(self):
        init_call = b'user.notice node-red.init: persistent syslog sink already set (log_file=/data/log/osi-system.log)\n'
        start = b'daemon.info node[202]: 27 Nov 00:38:04 - [info] Node-RED version: v3.1.15\n'
        prior = b'Boot 1\n' + init_call + start
        log = prior + init_call + start + b'user.notice osi-r8-control: boot-id 202\n'
        stamp = (101, 0, 1000, 1000)
        expected = dict(serving_pid=202, marker="boot-id 202", stamp_before=stamp, stamp_after=stamp)
        offline_flows.verify_no_cut_boot(prior, log, **expected)
        for transcript, changes in (
            (log[len(prior):], {}),
            (log, {'stamp_after': (101, 0, 1000, 1001)}),
            (log, {'marker': 'wrong-boot 202'}),
            (log + b'user.notice osi-r8-control: boot-id 202\n', {}),
            (log, {'serving_pid': 303}),
            (log + init_call, {}),
            (log + start, {}),
            (prior + init_call, {}),
            (log + b'user.notice osi-bootstrap: Node-RED restart requested after bootstrap\n', {}),
            (log.replace(start, start + b'daemon.info node[202]: 27 Nov 00:38:04 - [info] Stopping flows\n', 2), {}),
        ):
            with self.subTest(transcript=transcript, changes=changes), self.assertRaises(RuntimeError):
                offline_flows.verify_no_cut_boot(prior, transcript, **dict(expected, **changes))

    def test_geometry_rejects_dirty_or_out_of_bounds_overlay_before_mount(self):
        disk = self.upper.parent/'geometry'
        start, sectors, relative = 256, 512, 65536
        offset = start * 512 + relative
        opaque = bytearray((start + sectors) * 512)
        opaque[510:512] = b'\x55\xaa'
        struct.pack_into('<II', opaque, 454, 1, 255)
        struct.pack_into('<II', opaque, 470, start, sectors)
        squash = start * 512
        opaque[squash:squash + 4] = b'hsqs'
        struct.pack_into('<H', opaque, squash + 28, 4)
        struct.pack_into('<Q', opaque, squash + 40, 54000)
        sb = offset + 1024
        opaque[sb + 56:sb + 58] = b'\x53\xef'
        struct.pack_into('<I', opaque, sb + 4, 128)
        struct.pack_into('<H', opaque, sb + 58, 1)
        disk.write_bytes(opaque)
        self.assertEqual(offline_flows.ext4_offset(disk, (start, sectors, relative)), offset)
        with self.assertRaisesRegex(RuntimeError, 'Boot 1 geometry'):
            offline_flows.ext4_offset(disk, (start, sectors, relative * 2))
        for field, value, error in (
            (sb + 58, b'\x00\x00', 'requires recovery'),
            (sb + 96, b'\x04\x00\x00\x00', 'requires recovery'),
            (sb + 100, b'\x00\x00\x01\x00', 'requires recovery'),  # ORPHAN_PRESENT without a journal to replay
            (sb + 56, b'\x00\x00', 'no ext4'),
            (sb + 4, struct.pack('<I', 512), 'outside its MBR partition'),
        ):
            changed = bytearray(opaque)
            changed[field:field + len(value)] = value
            disk.write_bytes(changed)
            with self.subTest(field=field), self.assertRaisesRegex(RuntimeError, error):
                offline_flows.ext4_offset(disk, (start, sectors, relative))

    def test_journal_only_replay_restores_committed_data_within_the_overlay(self):
        if not all(shutil.which(tool) for tool in ('mke2fs', 'debugfs', 'e2fsck')):
            self.skipTest('e2fsprogs fixture tools absent')
        work = self.upper.parent
        disk, volume, receipt = work/'card.img', work/'overlay.ext4', work/'replay.log'
        start, relative, size = 256, 65536, 16 * 1024**2
        sectors = (relative + size) // 512
        offset = start * 512 + relative
        geometry = (start, sectors, relative)
        prefix = bytearray(offset)
        struct.pack_into('<II', prefix, 454, 1, 255)
        struct.pack_into('<II', prefix, 470, start, sectors)
        prefix[510:512] = b'\x55\xaa'
        squash = start * 512
        prefix[squash:squash + 4] = b'hsqs'
        struct.pack_into('<H', prefix, squash + 28, 4)
        struct.pack_into('<Q', prefix, squash + 40, 54000)
        original, published = work/'original', work/'published'
        original.write_bytes(b'A' * 4096)
        published.write_bytes(b'B' * 4096)

        def tool(*args, **kwargs):
            return subprocess.run(args, capture_output=True, text=True, check=True, timeout=10, **kwargs).stdout

        with volume.open('wb') as stream:
            stream.truncate(size)
        tool('mke2fs', '-q', '-F', '-b', '4096', '-O', 'orphan_file', '-t', 'ext4', volume)
        tool('debugfs', '-w', '-R', 'mkdir /upper', volume)
        tool('debugfs', '-w', '-R', f'write {original} /upper/observation', volume)
        block = int(tool('debugfs', '-R', 'blocks /upper/observation', volume).strip())
        tool('debugfs', '-w', volume, input=(
            f'journal_open -c -v 3\njournal_write -b {block} {published}\njournal_close\n'))
        payload = volume.read_bytes()
        # An orphan flag next to a pending journal must still reach e2fsck. Only the rejected replay
        # gets it: e2fsck 1.47.0 replays the journal but leaves the flag set, 1.47.4 clears it.
        flagged = bytearray(payload)
        flagged[1024 + 102] |= 1
        tail = b'outside partition 2'
        disk.write_bytes(prefix + flagged + tail)
        with self.assertRaisesRegex(RuntimeError, 'requires recovery'):
            offline_flows.ext4_offset(disk, geometry)
        run = subprocess.run

        def reject_replay(argv, **kwargs):
            if argv[0] == 'e2fsck':
                raise subprocess.CalledProcessError(4, argv)
            return run(argv, **kwargs)

        with (patch.object(offline_flows.subprocess, 'run', side_effect=reject_replay),
              self.assertRaises(subprocess.CalledProcessError)):
            offline_flows.replay_overlay_journal(disk, geometry, receipt)
        self.assertEqual(disk.read_bytes(), prefix + flagged + tail)
        disk.write_bytes(prefix + payload + tail)
        offline_flows.replay_overlay_journal(disk, geometry, receipt)
        self.assertEqual(offline_flows.ext4_offset(disk, geometry), offset)
        after = disk.read_bytes()
        self.assertEqual((after[:offset], after[offset + size:]), (prefix, tail))
        at = offset + block * 4096
        self.assertEqual(after[at:at + 4096], published.read_bytes())
        self.assertIn('recovering journal', receipt.read_text())
        offline_flows.replay_overlay_journal(disk, geometry, receipt)
        self.assertEqual(disk.read_bytes(), after)

    def test_geometry_probe_requires_overlay_and_positive_offset(self):
        helper = '''
FIXTURE_MOUNT=$1
FIXTURE_OFFSET=$2
osi_rootfs_target() { ROOT_MOUNT=$FIXTURE_MOUNT; ROOT_OFFSET=$FIXTURE_OFFSET; }
osi_rootfs_geometry() { PART_START=256; PART_SECTORS=512; }
'''
        script = offline_flows.GEOMETRY.replace('. /usr/libexec/osi-rootfs-grow.sh', helper)
        for mount, offset, output in (('/overlay', '65536', '256 512 65536\n'),
                                      ('/', '65536', ''), ('/overlay', '0', '')):
            with self.subTest(mount=mount, offset=offset):
                result = subprocess.run(['sh', '-c', script, 'fixture', mount, offset],
                                        capture_output=True, text=True, timeout=4)
                self.assertEqual(result.returncode, 0 if output else 1)
                self.assertEqual(result.stdout, output)

    def test_mount_teardown_requires_controlled_unmount_and_successful_exit(self):
        vm = Mock()
        vm.work = vm.receipts = self.upper.parent
        vm.direct_io, vm.process, vm.bridge = True, None, None
        disk = vm.work/'disk-fixture'
        disk.touch()
        cases = (
            (False, 0, None),
            (True, 0, 'disappeared before controlled unmount'),
            (False, 1, 'did not unmount the scratch overlay cleanly'),
        )
        for vanished, status, error in cases:
            with self.subTest(vanished=vanished, status=status):
                mounted = True
                fuse = Mock()
                fuse.poll.return_value = None
                fuse.wait.return_value = status

                def unmount(*_args, **_kwargs):
                    nonlocal mounted
                    mounted = False
                    fuse.poll.return_value = status

                context = self.assertRaisesRegex(RuntimeError, error) if error else nullcontext()
                with (patch.object(offline_flows, 'ext4_offset', return_value=65536) as geometry,
                      patch.object(offline_flows.subprocess, 'Popen', return_value=fuse),
                      patch.object(offline_flows.subprocess, 'run', side_effect=unmount) as unmount_call,
                      patch.object(Path, 'is_mount', side_effect=lambda: mounted),
                      patch.object(Path, 'is_dir', return_value=True),
                      patch.object(Path, 'resolve', autospec=True, side_effect=lambda path, **_: path),
                      patch.object(offline_flows.os, 'fsync') as sync, context):
                    with offline_flows.mounted_overlay(vm, disk, (256, 512, 65536), writable=True):
                        if vanished:
                            mounted = False
                            fuse.poll.return_value = 0
                if vanished:
                    unmount_call.assert_not_called()
                    fuse.wait.assert_not_called()
                else:
                    unmount_call.assert_called_once()
                    fuse.wait.assert_called_once_with(timeout=15)
                if error:
                    sync.assert_not_called()
                    geometry.assert_called_once()
                else:
                    sync.assert_called_once()
                    self.assertEqual(geometry.call_count, 2)

    def test_control_launches_only_a_copy_and_reaps_it_after_observation(self):
        vm = Mock()
        vm.work = vm.receipts = self.upper.parent
        vm.boots = 2
        original = vm.work/'sd.img'
        original.write_bytes(b'staged fixture')
        clone = vm.work/'control.img'
        vm.launch.side_effect = lambda **_: self.assertEqual(clone.read_bytes(), original.read_bytes())
        digest = self.good['digest'].encode()
        serial = vm.receipts/'qemu-2.serial'
        serial.write_bytes(b'node-red.init: committed flows.json digest=' + digest + b' stamp=image\r\n')
        (self.upper/'data/log').mkdir(parents=True)
        (self.upper/'data/log/osi-system.log').write_bytes(b'Boot 1\nBoot 2\n')
        with (patch.object(offline_flows, 'wait_for_api'),
              patch.object(offline_flows, 'observe_control', return_value='boot-id 202'),
              patch.object(offline_flows, 'mounted_overlay', return_value=nullcontext(self.upper)) as mount,
              patch.object(offline_flows, 'stamp_receipt', return_value='stamp'),
              patch.object(offline_flows, 'verify_no_cut_boot') as verify):
            offline_flows.run_no_cut_control(vm, original, (1, 2, 3), self.good, 'stamp', b'Boot 1\n')
        vm.launch.assert_called_once_with(control=True)
        vm.poweroff.assert_called_once_with()
        vm.stop.assert_called_once_with()
        mount.assert_called_once_with(vm, clone, (1, 2, 3), replay_journal=True)
        verify.assert_called_once_with(b'Boot 1\n', b'Boot 1\nBoot 2\n', serving_pid='202', marker='boot-id 202',
                                       stamp_before='stamp', stamp_after='stamp')
        self.assertFalse(clone.exists())
        self.assertEqual(original.read_bytes(), b'staged fixture')

    def test_control_launch_attaches_the_clone_instead_of_the_original(self):
        vm = self.guest_class.__new__(self.guest_class)
        vm.work = vm.receipts = self.upper.parent
        vm.boots, vm.port = 1, 1234
        vm.private, vm.direct_io = False, True
        vm.process = vm.bridge = vm.upgrade = None
        vm.qemu_args = Mock(return_value=['fake-qemu'])
        (vm.work/'cmdline.txt').write_text('root=/dev/mmcblk0p2\n')
        with patch.object(suite_vm.subprocess, 'Popen'):
            vm.launch(control=True)
        try:
            self.assertEqual(vm.qemu_args.call_args.args[1], 'if=sd,format=raw,file=control.img,cache=none')
            self.assertEqual(vm.boots, 2)
        finally:
            vm.radio.close()
