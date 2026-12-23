#!/usr/bin/env python3
"""Check the concentrator model of a built Pi 5 emulator, register by register.

QEMU's qtest mode drives the machine's SPI registers; no guest code runs.
Each region is set up as the SX1302 HAL does it. The model has to accept the
region's image calibration, take a frame on each of its channels and refuse
frames outside them.
"""
import argparse
from pathlib import Path
import secrets
import socket
import struct
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[1]/'raspi5'))
from run import prepare
from radio_suite import Channel, Radio

PCIE, RP1 = 0x1000120000, 0x1f00000000
SPI = RP1 + 0x50000
# Calibration: sx1250_calibrate() in libloragw-sx1302 2.1.0-9, src/loragw_sx1250.c:109-114.
# Channels: chirpstack-concentratord 4.4.8, chirpstack-concentratord-sx1302/config/channels_*.toml.
# region: (calibration pair, two radio centres, eight channels)
REGIONS = {
    'EU868': ((0xd7, 0xdb), (867500000, 868500000),
              (868100000, 868300000, 868500000, 867100000, 867300000, 867500000, 867700000, 867900000)),
    'US915': ((0xe1, 0xe9), (902700000, 903400000),
              (902300000, 902500000, 902700000, 902900000, 903100000, 903300000, 903500000, 903700000)),
}
# Off the channel plan: the other region, and inside the band but on no channel.
OUTSIDE = {'EU868': (902300000, 903700000, 869525000), 'US915': (868100000, 867100000, 902400000)}


class Machine:
    def __init__(self, qemu, work):
        self.radio, air = socket.socketpair()
        with air:
            self.process = subprocess.Popen(
                [qemu, '-machine', 'raspi5b,accel=qtest', '-m', '1G', '-kernel', work/'kernel_2712.img',
                 '-dtb', work/'bcm2712-rpi-5-b.dtb', '-display', 'none', '-serial', 'none', '-monitor', 'none',
                 '-nic', 'none', '-chardev', f'socket,id=wm1302-air,fd={air.fileno()},server=off',
                 '-qtest', 'stdio', '-qtest-log', '/dev/null'],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, pass_fds=[air.fileno()])
        # Open the RP1 behind its PCIe bridge: BAR 1 at offset 0, memory access on.
        self.write(PCIE + 0x9000, 1 << 20)
        self.write(PCIE + 0x8014, 0)
        self.write(PCIE + 0x8004, 2)
        self.write(SPI + 0x08, 1)

    def request(self, line):
        self.process.stdin.write(line + '\n')
        self.process.stdin.flush()
        words = self.process.stdout.readline().split()
        if words[:1] != ['OK']:
            raise RuntimeError(f'{line}: {words}')
        return int(words[1], 0) if len(words) > 1 else None

    def write(self, address, value):
        self.request(f'writel {address:#x} {value:#x}')

    def spi(self, *data):
        """One chip-select period; the bytes that came back."""
        self.write(SPI + 0x10, 1)
        back = []
        for byte in data:
            self.write(SPI + 0x60, byte)
            back.append(self.request(f'readl {SPI + 0x60:#x}'))
        self.write(SPI + 0x10, 0)
        return back

    def register(self, address, *data):
        self.spi(0, 0x80 | address >> 8, address & 255, *data)

    def calibration_error(self, chain, pair):
        self.spi(chain + 1, 0x98, *pair)
        return self.spi(chain + 1, 0x17, 0, 0, 0)[4] >> 4 & 1

    def tune(self, centres, channels):
        for chain, hz in enumerate(centres):
            self.spi(chain + 1, 0x86, *struct.pack('>I', (hz << 25) // 32000000))
            self.spi(chain + 1, 0x82, 0, 0, 0)
        select = 0
        for n, hz in enumerate(channels):
            chain = min((0, 1), key=lambda c: abs(hz - centres[c]))
            select |= chain << n
            self.register(0x5800 + 2 * n, *struct.pack('>H', round((hz - centres[chain]) * 32 / 15625) & 0x1fff))
        self.register(0x5810, select)
        self.register(0x5821, 0xff)     # all eight channels
        self.register(0x5822, 0xff)     # SF5 to SF12
        self.register(0x5605, 2)        # receiver on

    def takes(self, hz):
        """Does a frame at this frequency reach the receive buffer?"""
        try:
            return Radio(self.radio).send(secrets.token_bytes(20), Channel(hz, 125000, 7)) == 1
        except RuntimeError as error:
            if 'zero frames' not in str(error):
                raise
            return False

    def stop(self):
        self.radio.close()
        self.process.terminate()
        self.process.wait(10)


def check(machine_for):
    """[(what, ok)] for every region, each on a machine of its own."""
    results = []
    for region, (pair, centres, channels) in REGIONS.items():
        machine = machine_for()
        try:
            for chain in (0, 1):
                results.append((f'{region}: radio {chain} accepts the calibration {pair[0]:#x} {pair[1]:#x}',
                                not machine.calibration_error(chain, pair)))
            for wrong in ((0xd7, 0xe9), (0xe1, 0xdb), (0xc1, 0xc5)):
                results.append((f'{region}: the pair {wrong[0]:#x} {wrong[1]:#x} is refused',
                                bool(machine.calibration_error(0, wrong))))
            results.append((f'{region}: no frame is taken before the receiver is set up', not machine.takes(channels[0])))
            machine.tune(centres, channels)
            for hz in channels:
                results.append((f'{region}: a frame at {hz} Hz is taken', machine.takes(hz)))
            for hz in OUTSIDE[region]:
                results.append((f'{region}: a frame at {hz} Hz, outside the plan, is refused', not machine.takes(hz)))
        finally:
            machine.stop()
    return results


def main():
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument('--qemu', type=Path, required=True)
    p.add_argument('--image', type=Path, required=True, help='any Pi 5 factory image; only kernel and device tree are used')
    a = p.parse_args()
    with tempfile.TemporaryDirectory(dir=Path.cwd()) as folder:
        work = Path(folder)
        prepare(a.image, work, a.qemu.resolve().with_name('dtmerge'))
        (work/'sd.img').unlink()
        results = check(lambda: Machine(a.qemu.resolve(), work))
    for text, ok in results:
        print('ok  ' if ok else 'FAIL', text)
    bad = sum(not ok for _, ok in results)
    print(f'{len(results)} checks, {bad} failed')
    return bool(bad)


if __name__ == '__main__':
    sys.exit(main())
