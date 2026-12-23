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
import pi4_arm64
from pi4_arm64 import Pi4, Pi4Arm64, reap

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
            self.assertEqual(subprocess.check_output(['mtype', '-i', boot, '::kernel7l.img']), kernel)

        with mock.patch.object(Pi4, 'load_boot', side_effect=load) as shared:
            Pi4Arm64.load_arm64(volume, out, Path('dtmerge'))
        shared.assert_called_once()
        self.assertEqual(disk.read_bytes(), before)
        self.assertEqual(list(out.iterdir()), [])

    def test_refuses_a_32_bit_kernel(self):
        _, volume = self.image(bytes(200))
        out = self.work/'out'
        out.mkdir()
        with mock.patch.object(Pi4, 'load_boot') as shared, self.assertRaisesRegex(ValueError, 'arm64'):
            Pi4Arm64.load_arm64(volume, out, Path('dtmerge'))
        shared.assert_not_called()


if __name__ == '__main__':
    unittest.main()
