"""Host tests of the arm64 launcher; no emulator is started.

run: python3 -m unittest discover -s tools/go-image/pi4-arm64
"""
from pathlib import Path
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import pi4_arm64  # puts tools/raspi4 and tools/raspi5 on the path
import pi4
from pi4_arm64 import DTB, Ethernet, Pi4, Pi4Arm64, reap
import boot_config
from suite_vm import Guest

ONLY_LO = mock.patch.object(pi4_arm64.socket, 'if_nameindex', return_value=[(1, 'lo')])


def bare(work, **attributes):
    vm = object.__new__(Pi4Arm64)
    vm.work = vm.receipts = Path(work)
    vm.qemu, vm.ram, vm.boots, vm.private = Path('/q/qemu'), 2, 0, False
    vm.process = vm.bridge = vm.radio = None
    vm.extra_args, vm.side, vm.side_processes = (), (), []
    vars(vm).update(attributes)
    return vm


class Launcher(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.work = Path(scratch.name)

    def test_starts_the_64_bit_kernel_with_the_linux_loader(self):
        args = bare(self.work, extra_args=('-name', 'x')).qemu_args(5, 'if=sd', 'root=x', False)
        self.assertEqual(args[args.index('-kernel') + 1], 'kernel.img')
        self.assertEqual(args[args.index('-append') + 1], 'root=x')
        self.assertEqual(args[-2:], ['-name', 'x'])
        self.assertFalse([a for a in args if 'aarch64=off' in str(a) or 'loader' in str(a)])

    def test_refuses_a_process_that_sees_a_network(self):
        vm = bare(self.work, side=[['true']])
        with mock.patch.object(pi4_arm64.socket, 'if_nameindex', return_value=[(1, 'lo'), (2, 'eth0')]), \
                mock.patch.object(Pi4, 'launch') as launch:
            with self.assertRaisesRegex(RuntimeError, 'run.sh'):
                vm.launch()
        launch.assert_not_called()
        self.assertEqual(vm.side_processes, [])

    def test_side_processes_live_as_long_as_the_boot(self):
        vm = bare(self.work, side=[['sh', '-c', 'echo up; exec sleep 60']])
        with ONLY_LO, mock.patch.object(Pi4, 'launch'):
            vm.launch()
            process, = vm.side_processes
            self.assertIsNone(process.poll())
            with self.assertRaisesRegex(RuntimeError, 'previous boot'):
                vm.launch()
            self.assertIsNone(process.poll())
            vm.stop()
        self.assertIsNotNone(process.poll())

    def test_a_failed_launch_ends_side_processes(self):
        vm = bare(self.work, side=[['sleep', '60']])
        started = []
        with ONLY_LO, mock.patch.object(Pi4, 'launch', side_effect=OSError('no emulator')), \
                mock.patch.object(pi4_arm64, 'reap', side_effect=lambda p: started.append((p, reap(p)))):
            with self.assertRaisesRegex(OSError, 'no emulator'):
                vm.launch()
        self.assertEqual(len(started), 1)

    def test_poweroff_accepts_the_kernel_line_after_a_shell_prompt(self):
        vm = bare(self.work, boots=1)
        for last, exit_code, error in (
                (b'sync && poweroff\r\nroot@OpenWrt:~# [   79.430159] reboot: Power down\r\n', 0, None),
                (b'[   79.430159] reboot: Power down\r\n', 0, None),
                (b'[   79.430159] reboot: Power down\r\n', 1, 'exit 0, got 1')):
            with self.subTest(last=last, exit_code=exit_code), \
                    subprocess.Popen(['cat'], stdin=subprocess.PIPE, stdout=subprocess.PIPE) as vm.process:
                vm.process.stdin.write(last)
                vm.process.stdin.close()
                (self.work/'qemu-1.exit').write_text(f'{exit_code}\n')
                with mock.patch.object(vm, 'send'), mock.patch.object(vm, 'stop'):
                    if error:
                        with self.assertRaisesRegex(RuntimeError, error):
                            vm.poweroff()
                    else:
                        vm.poweroff()

    def image(self, kernel):
        """A disk with an MBR and one FAT partition that holds kernel8.img."""
        disk = self.work/'sd.img'
        with disk.open('wb') as f:
            f.truncate(9 << 20)
            f.seek(454)
            f.write(struct.pack('<II', 2048, 16384))
            f.seek(510)
            f.write(b'\x55\xaa')
        volume = f'{disk}@@{2048 * 512}'
        subprocess.run(['mformat', '-i', volume, '-T', '16384', '::'], check=True)
        (self.work/'k').write_bytes(kernel)
        subprocess.run(['mcopy', '-i', volume, self.work/'k', '::kernel8.img'], check=True)
        return disk, volume

    def test_gives_the_shared_reader_the_64_bit_kernel_and_leaves_the_disk_alone(self):
        kernel = bytes(56) + b'ARM\x64' + bytes(100)
        disk, volume = self.image(kernel)
        before = disk.read_bytes()
        out = self.work/'out'
        out.mkdir()

        def load(boot, work, dtmerge, *, quiet):
            (work/'kernel.img').write_bytes(subprocess.check_output(['mtype', '-i', boot, '::kernel7l.img']))

        with mock.patch.object(Pi4, 'load_boot', side_effect=load) as shared:
            Pi4Arm64.load_arm64(volume, out, Path('dtmerge'))
        shared.assert_called_once()
        self.assertEqual(disk.read_bytes(), before)
        self.assertEqual([(p.name, p.read_bytes()) for p in out.iterdir()], [('kernel.img', kernel)])

    def test_refuses_a_32_bit_kernel(self):
        """Also when a good kernel8.img lies there and config.txt names another one. The shared reader is the real one."""
        good, bad = bytes(56) + b'ARM\x64' + bytes(100), bytes(200)
        for number, (kernel, config, accepted) in enumerate((
                (good, '', True), (bad, '', False), (good, 'kernel=other.img\n', False), (bad, 'kernel=fine.img\n', True))):
            with self.subTest(number=number):
                _, volume = self.image(kernel)
                out = self.work/f'out{number}'
                out.mkdir()
                for name, data in (('config.txt', config.encode()), ('other.img', bad), ('fine.img', good),
                                   (DTB, b'tree'), ('cmdline.txt', b'root=x')):
                    (self.work/'file').write_bytes(data)
                    subprocess.run(['mcopy', '-i', volume, self.work/'file', f'::{name}'], check=True)

                def load(boot, work, dtmerge, *, quiet):
                    boot_config.load(boot, work, dtmerge, board='pi4', quiet=quiet)

                with mock.patch.object(Pi4, 'load_boot', side_effect=load):
                    if accepted:
                        Pi4Arm64.load_arm64(volume, out, Path('dtmerge'))
                        self.assertEqual((out/'kernel.img').read_bytes(), good)
                    else:
                        with self.assertRaisesRegex(ValueError, 'not an arm64'):
                            Pi4Arm64.load_arm64(volume, out, Path('dtmerge'))


class EthernetIdentity(unittest.TestCase):
    """The fixed address and the identity record, on the 64-bit guest (from tools/raspi4/test_acceptance.py)."""

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.work = Path(scratch.name)

    def test_emulator_gets_the_fixed_mac_and_each_launch_is_recorded(self):
        vm = bare(self.work, boots=4)
        for inspection in (True, False):
            args = vm.qemu_args(5, 'if=sd', 'root=x', inspection)
            self.assertEqual(args[args.index('-nic') + 1], 'socket,fd=5,mac=52:54:00:27:11:04')
        expected = ('device tree /scb/ethernet@7d580000 local-mac-address 52:54:00:27:11:04: '
                    'expected provisional EUI 525400FFFE271104')
        self.assertEqual((self.work/'gateway-identity.log').read_text().splitlines(), [
            f'boot=4 inspection launch: {expected} (not observed)',
            f'boot=4 launch: {expected} (not observed until the console answers)'])

    def test_loader_pins_the_mac_into_the_device_tree(self):
        stub = bytearray(256)
        struct.pack_into('<I', stub, 0xf0, 0x5afe570b)
        (self.work/'armstub8-32-gic.bin').write_bytes(stub)
        disk = self.work/'sd.img'
        with disk.open('wb') as f:
            f.write(bytes(454) + struct.pack('<II', 1, 1) + bytes(48) + b'\x55\xaa' + bytes(512))

        def run(args, **_options):
            if args[0] == 'mcopy' and args[-1] == self.work/'kernel.img':
                args[-1].write_bytes(bytes(56) + b'ARM\x64')
            return mock.Mock(returncode=0)

        with (mock.patch.object(pi4.subprocess, 'check_output', return_value=b'[all]\n'),
              mock.patch.object(pi4.subprocess, 'run', side_effect=run) as calls,
              mock.patch.object(pi4.shutil, 'which', return_value=None)):
            Pi4Arm64.load_arm64(f'{disk}@@512', self.work, self.work/'dtmerge', quiet=True)
        writes = [c.args[0] for c in calls.call_args_list]
        self.assertEqual(writes.count([self.work/'fdtput', '-t', 'bx', self.work/DTB, Ethernet.NODE,
                                       'local-mac-address', '52', '54', '00', '27', '11', '04']), 1)

    def test_each_boot_records_the_guest_mac_and_its_derived_eui(self):
        answer = (0, 'mac-eth0=52:54:00:27:11:04\nmac-br-lan=52:54:00:27:11:04\nrandom-mac=0\nuci-eui=\nuci-source=\n')
        vm = bare(self.work, boots=7)
        for private in (False, True):
            vm.private = private
            with mock.patch.object(Guest, 'command', side_effect=[(0, ''), answer]) as command:
                vm.console_ready()
            self.assertEqual(command.call_args_list[1].args[0], pi4.IDENTITY)
        self.assertEqual((self.work/'gateway-identity.log').read_text(), (
            'boot=7 eth0 52:54:00:27:11:04, observed provisional EUI 525400FFFE271104; '
            'random-MAC warnings 0; uci device_eui - source -\n'))

    def test_identity_script_counts_kernel_warnings_without_doubling_zero(self):
        """The guest script through sh: no warning counts 0 once; a dmesg that fails says so."""
        stubs = ('cat() { case "$1" in */eth0/address) echo 52:54:00:27:11:04;; esac; }\n'
                 'uci() { return 1; }\n')
        for dmesg, expected in (('dmesg() { :; }', 'random-mac=0'),
                                ('dmesg() { echo "bcmgenet fd580000.ethernet: using random Ethernet MAC"; }', 'random-mac=1'),
                                ('dmesg() { return 1; }', 'random-mac=unreadable')):
            with self.subTest(expected=expected):
                result = subprocess.run(['sh', '-c', stubs + dmesg + '\n' + pi4.IDENTITY],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines(), [
                    'mac-eth0=52:54:00:27:11:04', expected, 'uci-eui=', 'uci-source='])

    def test_board_check_requires_arm64_and_the_fixed_mac(self):
        for mac, warnings, fails in ((Ethernet.MAC, '0', False), (Ethernet.MAC, 'unreadable', False),
                                     ('52:54:00:aa:bb:cc', '0', True), (Ethernet.MAC, '1', True)):
            with self.subTest(mac=mac, warnings=warnings):
                vm = mock.Mock()
                vm.command.return_value = (0, f'mac-eth0={mac}\nrandom-mac={warnings}\n')
                if fails:
                    with self.assertRaisesRegex(RuntimeError, 'fixed MAC ' + Ethernet.MAC):
                        pi4_arm64.verify(vm)
                else:
                    pi4_arm64.verify(vm)
                self.assertIn('= aarch64', vm.command.call_args_list[0].args[0])

    def test_provisional_eui_follows_the_identity_helper(self):
        self.assertEqual(pi4.provisional_eui(Ethernet.MAC), '525400FFFE271104')
        self.assertEqual(pi4.provisional_eui('b8-27-eb-12-34-56'), pi4.provisional_eui('B8:27:EB:12:34:56'))
        with self.assertRaisesRegex(ValueError, 'invalid MAC'):
            pi4.provisional_eui('52:54:00:27:11')


if __name__ == '__main__':
    unittest.main()
