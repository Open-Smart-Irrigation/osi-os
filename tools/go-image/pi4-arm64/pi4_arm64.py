"""Boot a 64-bit (bcm2711, aarch64) Pi 4 image in the emulator.

The guest is the 0.9 suite's Pi 4 guest with two differences: the kernel is
kernel8.img, and QEMU's own Linux loader starts it, so there is no AArch32 stub
and no raw loader. Console commands, clean poweroff, power cut, reboot and
receipts are the shared ones in tools/raspi5/suite_vm.py.
"""
from contextlib import contextmanager
from pathlib import Path
import shutil
import socket
import struct
import subprocess
import sys

TOOLS = Path(__file__).resolve().parents[2]
sys.path[:0] = [str(TOOLS/'raspi4'), str(TOOLS/'raspi5')]
from pi4 import DTB, Ethernet, Pi4, guest_identity, record_launch  # noqa: E402
from suite_vm import reap, timed  # noqa: E402
from address_map import require_fit  # noqa: E402
from upgrade_suite import checked  # noqa: E402

POWER_DOWN = rb'\[ *\d+\.\d+\] reboot: Power down\r?\n'
QEMU = Path.home()/'.cache/osi-os/raspi4/qemu-system-aarch64'


class Pi4Arm64(Pi4):
    """One disposable 64-bit Pi 4 guest.

    Hooks for other checks, all optional:
      extra_args  arguments added to the emulator's command line at every boot
      side        commands started before the emulator at every boot, in the
                  guest's work directory, and ended when that boot stops; their
                  output goes to side-<boot>-<n>.log
      dtparams    firmware dtparam= settings the image's config.txt lacks,
                  such as 'spi=on'
    """

    boot_files = ('kernel.img', DTB, 'cmdline.txt')

    def __init__(self, work, image, qemu=QEMU, ram=2, *, extra_args=(), side=(), dtparams=(), **options):
        self.extra_args = tuple(extra_args)
        self.side = tuple(side)
        self.side_processes = []
        # An instance attribute, so that a reboot applies the same settings.
        self.load_boot = lambda *a, **k: self.load_arm64(*a, dtparams=dtparams, **k)
        super().__init__(work, image, qemu, ram, **options)

    @staticmethod
    def load_arm64(volume, work, dtmerge, *, dtparams=(), quiet=False):
        """Read kernel, device tree and command line, with the image's overlays applied.

        The shared reader (boot_config.py) looks for the 32-bit kernel's name on
        a Pi 4. It gets a scratch copy of the boot partition in which
        kernel8.img also has that name; the image itself is not changed.
        """
        disk, offset = str(volume).rsplit('@@', 1)
        boot = work/'boot-partition.img'
        kernel = work/'kernel8.img'
        with open(disk, 'rb') as source, boot.open('wb') as target:
            start, sectors = struct.unpack_from('<II', source.read(512), 454)
            if start * 512 != int(offset):
                raise ValueError('the boot volume is not the first partition')
            source.seek(start * 512)
            left = sectors * 512
            while left:
                block = source.read(min(left, 1 << 20))
                if not block:
                    raise ValueError('truncated boot partition')
                target.write(block)
                left -= len(block)
        try:
            subprocess.run(['mcopy', '-i', boot, '::kernel8.img', kernel], check=True)
            subprocess.run(['mcopy', '-o', '-i', boot, kernel, '::kernel7l.img'], check=True)
            # Pi4.load_boot also writes the AArch32 stub; nothing here loads it.
            Pi4.load_boot(boot, work, dtmerge, quiet=quiet)
            # config.txt may name another kernel, so look at the one that will start.
            with (work/'kernel.img').open('rb') as image:
                if image.read(64)[56:60] != b'ARM\x64':
                    raise ValueError('the kernel the boot partition selects is not an arm64 Linux image')
        finally:
            boot.unlink(missing_ok=True)
            kernel.unlink(missing_ok=True)
        for setting in dtparams:
            subprocess.run([dtmerge, work/DTB, work/'merged.dtb', '-', setting], check=True)
            (work/'merged.dtb').replace(work/DTB)

    def qemu_args(self, wire_fd, disk, cmdline, inspection):
        if len(cmdline.encode()) >= 2048:
            raise ValueError('the command line exceeds the arm64 kernel limit')
        record_launch(self, inspection)
        # QEMU writes the memory nodes and the command line into the device tree,
        # and starts the other three cores through the spin table the tree names.
        return [self.qemu, '-M', 'raspi4b', '-m', f'{self.ram}G',
                '-global', 'cortex-a72-arm-cpu.cntfrq=54000000',
                '-no-reboot', '-display', 'none', '-monitor', 'none', '-serial', 'stdio',
                '-nic', f'socket,fd={wire_fd},mac={Ethernet.MAC}',
                '-drive', disk,
                '-device', 'nec-usb-xhci,id=xhci,bus=pcie.1,addr=0,msi=off,msix=off',
                '-kernel', 'kernel.img', '-dtb', DTB, '-append', cmdline,
                *self.extra_args]

    def launch(self, **options):
        if [name for _, name in socket.if_nameindex()] != ['lo']:
            raise RuntimeError('start the guest through run.sh: this process can see a network')
        if self.side_processes:
            raise RuntimeError('side processes of the previous boot are still there')
        # The wrong pair panics within a second, and the panic looks like a fault of the image.
        require_fit(self.qemu, self.work/DTB)
        try:
            for number, command in enumerate(self.side, 1):
                with (self.receipts/f'side-{self.boots + 1}-{number}.log').open('wb') as log:
                    self.side_processes.append(subprocess.Popen(
                        command, cwd=self.work, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT))
            super().launch(**options)
        except BaseException:
            self.end_side()
            raise

    def end_side(self):
        while self.side_processes:
            reap(self.side_processes.pop())

    def stop(self, cut=False):
        try:
            super().stop(cut)
        finally:
            self.end_side()

    def poweroff(self):
        """Shut the guest down; the emulator must end by itself with exit 0.

        The shared version wants the kernel's last line at the start of a line.
        An idle shell has just printed its prompt there.
        """
        self.buf = b''
        self.send(b'sync && poweroff\n')
        with timed(self, 'clean poweroff', 600):
            self.expect(POWER_DOWN, 600)
            self.wait_for_reboot()
            self.stop()
            self.require_qemu_exit(0)

    def power_cut(self):
        """Kill the emulator without telling the guest. start() boots the same disk again."""
        self.stop(cut=True)


@contextmanager
def guest(work, image, **options):
    """A guest that is always reaped, whatever the check does."""
    vm = Pi4Arm64(work, image, **options)
    try:
        yield vm
    finally:
        vm.stop(cut=True)


def wait_booted(vm, timeout=600):
    """Wait for the init scripts. procd offers the shell before it runs them.

    On a squashfs image also wait for the overlay: until the first boot has
    made it, /etc is in memory.
    """
    checked(vm, """until logread 2>/dev/null | grep -q 'procd: - init complete -'; do sleep 1; done
while grep -q '^overlayfs:/tmp/root ' /proc/mounts; do sleep 1; done""", timeout)


def verify(vm):
    """The board the checks rely on: arm64 kernel, Pi 4 device tree, four cores, eth0 with the fixed address."""
    checked(vm, """test "$(uname -m)" = aarch64 &&
grep -q 'Raspberry Pi 4 Model B' /proc/device-tree/model &&
test "$(grep -c '^processor' /proc/cpuinfo)" = 4 &&
test "$(basename "$(readlink -f /sys/class/net/eth0/device/driver)")" = bcmgenet""")
    identity = guest_identity(vm)
    if identity.get('mac-eth0') != Ethernet.MAC or identity.get('random-mac') not in ('0', 'unreadable'):
        raise RuntimeError(f'eth0 does not carry the fixed MAC {Ethernet.MAC}: {identity}')
