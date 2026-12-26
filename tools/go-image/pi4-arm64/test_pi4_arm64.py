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
import address_map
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
        fit = mock.patch.object(pi4_arm64, 'require_fit')     # asks the emulator; class AddressMap has its tests
        self.fit = fit.start()
        self.addCleanup(fit.stop)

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

    def test_a_wrong_emulator_starts_nothing(self):
        vm = bare(self.work, side=[['true']])
        self.fit.side_effect = RuntimeError('does not fit')
        with ONLY_LO, mock.patch.object(Pi4, 'launch') as launch, self.assertRaisesRegex(RuntimeError, 'does not fit'):
            vm.launch()
        self.fit.assert_called_once_with(vm.qemu, self.work/DTB)
        launch.assert_not_called()
        self.assertEqual(list(self.work.iterdir()), [])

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


NEW, OLD = (0x600000000, 0xc0000000, 0x40000000), (0x600000000, 0x80000000, 0x80000000)     # processor, bus, size
CELLS = {'#address-cells': struct.pack('>I', 1), '#size-cells': struct.pack('>I', 1)}


def cells64(*numbers):
    return struct.pack(f'>{len(numbers)}Q', *numbers)


def device_tree(window, moved=None):
    """A flattened tree with one node of each modelled type; the one called moved sits 0x800 higher."""
    strings, body = b'', b''

    def begin(name, properties):
        nonlocal strings, body
        body += struct.pack('>I', 1) + name.encode() + bytes(4 - len(name) % 4)
        for key, value in properties.items():
            body += struct.pack('>III', 3, len(value), len(strings)) + value + bytes(-len(value) % 4)
            strings += key.encode() + b'\0'

    begin('', {'#address-cells': struct.pack('>I', 2), '#size-cells': struct.pack('>I', 1)})
    begin('soc', {**CELLS, 'ranges': struct.pack('>4I', 0x7e000000, 0, 0xfe000000, 0x1800000)})
    for number, kind in enumerate(address_map.MODELLED):
        address = 0x7e000000 + number * 0x1000 + address_map.INSIDE.get(kind, 0) + (0x800 if kind == moved else 0)
        node = {'compatible': kind.encode() + b'\0', 'reg': struct.pack('>II', address, 0x100)}
        if kind == 'brcm,bcm2711-pcie':
            processor, bus, size = window
            node['ranges'] = struct.pack('>I', 0x02000000) + cells64(bus, processor, size)
            node['dma-ranges'] = struct.pack('>I', 0x02000000) + cells64(0, 0, 0x80000000)
        begin(f'node{number}', node)
        body += struct.pack('>I', 2)
    begin('off', {'compatible': b'arm,pl011\0', 'reg': struct.pack('>II', 0x7f000000, 0x100), 'status': b'disabled\0'})
    body += struct.pack('>4I', 2, 2, 2, 9)
    return struct.pack('>10I', 0xd00dfeed, 40 + len(body + strings), 40, 40 + len(body), 40, 17, 16, 0, len(strings), len(body)) + body + strings


def info_mtree(window):
    """What the emulator answers, with the regions device_tree() names."""
    processor, bus, size = window
    lines = [f'  {0xfe000000 + n * 0x1000:016x}-{0xfe000000 + n * 0x1000 + 0xff:016x} (prio 0, i/o): {region}'
             for n, region in enumerate(address_map.MODELLED.values())]
    lines.append(f'  {processor:016x}-{processor + size - 1:016x} (prio 0, container): alias bcm2838_pcie_mmio_alias '
                 f'@bcm2838_pcie_mmio_window {bus:016x}-{bus + size - 1:016x}')
    return 'address-space: other\n\naddress-space: memory\n' + '\n'.join(lines) + '\n\naddress-space: I/O\n'


class AddressMap(unittest.TestCase):
    """The emulator has to be the one the image's device tree needs. Trees and answers are stand-ins."""

    def fit(self, tree, emulator):
        with tempfile.TemporaryDirectory() as scratch, mock.patch.object(address_map, 'ask', return_value=info_mtree(emulator)):
            (Path(scratch)/DTB).write_bytes(tree)
            return address_map.require_fit('qemu', Path(scratch)/DTB)

    def test_accepts_the_right_pairs(self):
        for window in (NEW, OLD):
            self.assertIn('fits: 20 addresses', self.fit(device_tree(window), window))

    def test_refuses_the_6_6_tree_on_the_new_emulator(self):
        with self.assertRaisesRegex(RuntimeError, r'\nPCIe window: tree 0x600000000 -> bus 0x80000000.*$'):
            self.fit(device_tree(OLD), NEW)

    def test_refuses_the_6_12_tree_on_an_old_emulator(self):
        with self.assertRaisesRegex(RuntimeError, r'\nPCIe window: tree 0x600000000 -> bus 0xc0000000.*$'):
            self.fit(device_tree(NEW), OLD)

    def test_refuses_each_moved_device(self):
        for number, (kind, region) in enumerate(address_map.MODELLED.items()):
            with self.subTest(kind=kind), self.assertRaisesRegex(
                    RuntimeError, rf':\n/soc/node{number}: the tree says .* has no {region} there$'):
                self.fit(device_tree(NEW, moved=kind), NEW)

    def test_refuses_a_tree_it_does_not_understand(self):
        with mock.patch.dict(address_map.MODELLED, {'arm,pl011': 'pl011'}, clear=True), \
                self.assertRaisesRegex(RuntimeError, 'only 1 addresses compared'):
            self.fit(device_tree(NEW), NEW)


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
