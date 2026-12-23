#!/usr/bin/env python3
"""Check which SD card sizes a built Pi 5 emulator takes. No guest code runs.

Stock QEMU takes powers of two only; tools/raspi5/build.sh changes that above
2 GiB. That says something about the emulator and nothing about real cards.
"""
import argparse
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[1]/'raspi5'))
from run import prepare

GIB, STEP = 1 << 30, 512 << 10
# (bytes, taken, what the size stands for)
SIZES = ((12_960_399_360, True, 'just large enough for the root partition of 1.0'),
         (15_499_526_144, True, 'a card sold as 16 GB'),
         (12_960_399_360 - STEP, True, 'one step too small for the root partition of 1.0'),
         (16 * GIB, True, 'power of two above 2 GiB'), (2 * GIB, True, 'power of two'), (GIB, True, 'power of two'),
         (12_960_399_360 + 512, False, 'above 2 GiB, not a multiple of 512 KiB'),
         (15_500_000_000, False, 'above 2 GiB, not a multiple of 512 KiB'),
         (3 * GIB // 2, False, 'below 2 GiB, not a power of two'))


def taken(qemu, size, work):
    """(taken, message): does the machine start with a card of this size?"""
    disk = work/'card.img'
    with disk.open('wb') as f:
        f.truncate(size)
    try:
        done = subprocess.run([qemu, '-machine', 'raspi5b,accel=qtest', '-m', '1G', '-kernel', work/'kernel_2712.img',
                               '-dtb', work/'bcm2712-rpi-5-b.dtb', '-display', 'none', '-serial', 'none',
                               '-nic', 'none', '-drive', f'if=sd,format=raw,file={disk}', '-monitor', 'stdio'],
                              input='quit\n', capture_output=True, text=True, timeout=30)
    finally:
        disk.unlink()
    refused = 'Invalid SD card size' in done.stderr
    if done.returncode == 0 and not refused:
        return True, ''
    if done.returncode and refused:
        return False, 'Invalid SD card size'
    raise RuntimeError(f'exit {done.returncode}: {done.stderr.strip()[-300:]}')


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument('--qemu', type=Path, required=True)
    p.add_argument('--image', type=Path, required=True, help='any Pi 5 factory image, for its kernel and device tree')
    a = p.parse_args(argv)
    wrong = 0
    with tempfile.TemporaryDirectory(dir=Path.cwd()) as folder:
        work = Path(folder)
        prepare(a.image, work, a.qemu.resolve().with_name('dtmerge'))
        (work/'sd.img').unlink()
        for size, want, what in SIZES:
            got, _ = taken(a.qemu.resolve(), size, work)
            wrong += got != want
            print(f'{"ok  " if got == want else "FAIL"} {size} bytes ({what}): {"taken" if got else "refused"}')
    print(f'{len(SIZES)} sizes, {wrong} wrong')
    return int(wrong > 0)


if __name__ == '__main__':
    sys.exit(main())
