#!/usr/bin/env python3
"""Extra check beside gate 2: the first boot on three sizes of card.

On a card that holds the root partition the storage has to fill the card after
one restart. A smaller card is not judged: the result says what happens on it
and what a user can see. It is not one of the seven gates.
"""
import struct
import sys

import gatelib
from gatelib import BOARDS, Gate, NotJudged, ask, http
from gate1_zero_node import expand_image
from gate2_fresh_boot import growth, storage

STEP = 512 << 10  # the emulator's card reports its size in these steps
SOLD_AS_16 = 15_499_526_144
SOLD_AS_8 = 7_999_586_304


def needed(image, work):
    """Bytes a card needs for the partitions of the image."""
    disk = work/'image.img'
    try:
        expand_image(image, disk)
        with disk.open('rb') as f:
            mbr = f.read(512)
    finally:
        disk.unlink(missing_ok=True)
    if len(mbr) < 512 or mbr[510:] != b'\x55\xaa':
        raise NotJudged('the image has no MBR partition table')
    return max(sum(struct.unpack_from('<II', mbr, 454 + 16 * i)) for i in range(4)) * 512


class Card:
    """The gate, with the card's name in front of every check and fact."""

    def __init__(self, gate, name):
        self.gate, self.name = gate, name

    def check(self, name, ok, detail=''):
        return self.gate.check(f'{self.name}: {name}', ok, detail)

    def fact(self, name, value):
        self.gate.fact(f'{self.name}: {name}', value)


def large_enough(card, vm, first_boot):
    growth(card, vm, first_boot(vm))
    if not card.check('the dashboard server answers', gatelib.wait_api(vm)):
        return
    gatelib.reboot(vm)
    if card.check('the dashboard server answers after a second, normal boot', gatelib.wait_api(vm)):
        storage(card, vm)
        card.check('no further restart by itself', vm.boots == 3, f'{vm.boots} boots')


def too_small(card, vm, first_boot):
    """Only facts. Every step may fail; how it fails is the answer."""
    gate, stage = card.gate, 'the first boot'
    try:
        grew = first_boot(vm)
        card.fact('restarts by itself on the first boot', int(grew))
        stage = 'the dashboard server'
        up = gatelib.wait_api(vm)
        stage = 'the state of the storage'
        card.fact('storage', ask(vm, 'small storage', "grep mmcblk0 /proc/partitions; df -k /overlay | tail -1; "
                                                      'ls /etc/osi-rootfs-grow* 2>/dev/null')[1])
        card.fact('kernel and growth messages', ask(vm, 'small messages', "dmesg | grep -iE 'mmcblk0|beyond|truncat|"
                  "ext4-fs error'; logread | grep osi-rootfs-grow")[1].splitlines()[-20:])
        card.fact('dashboard page', http(vm, 'small page', 'GET', '/gui/', show=False)[0] if up else 'no answer')
        stage = 'a second boot'
        gatelib.reboot(vm)
        again = gatelib.wait_api(vm)
        card.fact('dashboard server after a second boot', 'answers' if again else 'no answer')
    except (TimeoutError, RuntimeError) as error:
        errors = '\n'.join(p.read_text(errors='replace') for p in vm.work.glob('qemu-*.stderr'))
        if 'Invalid SD card size' in errors:
            raise NotJudged('the emulator does not take this card size; it needs the card size line of build.sh')
        card.fact('stopped at', f'{stage}: {error}')
        card.fact('last lines on the console', console(vm))
        gate.finding(f'{card.name}: the gateway does not get through {stage}; the dashboard stays away and only the '
                     'console says why')
        return
    if up and again:
        gate.finding(f'{card.name}: the gateway starts and the dashboard opens; nothing the user sees says that the card '
                     'is too small')
    else:
        gate.finding(f'{card.name}: the dashboard does not open; only the console and the log say why')


def console(vm):
    logs = sorted(vm.work.glob('qemu-*.serial'), key=lambda p: p.stat().st_mtime)
    return logs[-1].read_text(errors='replace').splitlines()[-15:] if logs else []


def judge(gate, start, end, first_boot=gatelib.first_boot):
    """start(folder, bytes) returns a guest with a card of that size."""
    gate.fact('bytes the partitions of the image need', end)
    gate.allow('test bench', "the emulator's check of the card size was changed to take these sizes; a pass here is no "
                             'proof for real cards')
    if not end + STEP <= SOLD_AS_16 or not SOLD_AS_8 < end or end % STEP:
        raise NotJudged(f'the three card sizes do not fit an image that needs {end} bytes')
    for name, size, run in ((f'just large enough ({end + STEP} bytes)', end + STEP, large_enough),
                            (f'sold as 16 GB ({SOLD_AS_16} bytes)', SOLD_AS_16, large_enough),
                            (f'too small, sold as 8 GB ({SOLD_AS_8} bytes)', SOLD_AS_8, too_small)):
        vm = start(f'guest-{size}', size)
        try:
            run(Card(gate, name), vm, first_boot)
        finally:
            gatelib.stop_guest(vm)


def main(argv=None):
    a = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0])).parse_args(argv)
    return Gate('cards sizes', BOARDS[a.board], a.image, a.out).run(lambda gate: judge(
        gate, lambda work, size: gatelib.start_guest(gate, a, work=work, card_bytes=size), needed(a.image, a.out)))


if __name__ == '__main__':
    sys.exit(main())
