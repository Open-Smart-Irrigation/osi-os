#!/usr/bin/env python3
"""Prove the launcher on one image: shell, exit codes, clean stop, second boot, power cut.

usage: run.sh NAME WORK_DIRECTORY check_launcher.py IMAGE RUN_DIRECTORY
RUN_DIRECTORY must not exist. It keeps the serial log of every boot.
"""
from datetime import datetime, timezone
from pathlib import Path
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from pi4_arm64 import checked, guest, verify  # noqa: E402


def say(text):
    print(f'{datetime.now(timezone.utc):%FT%TZ} {text}', flush=True)


def require(fact, text):
    if not fact:
        raise SystemExit(f'FAIL {text}')
    say(f'ok   {text}')


def boot(vm):
    began = time.monotonic()
    vm.start()
    verify(vm)
    # A squashfs image keeps /etc in memory until its first boot has made the overlay.
    checked(vm, "while grep -q '^overlayfs:/tmp/root ' /proc/mounts; do sleep 1; done", 600)
    say(f'ok   boot {vm.boots}: root shell after {time.monotonic() - began:.0f} s')


def main(image, run):
    side = ['sh', '-c', 'echo side process ran; exec sleep 3600']
    with guest(Path(run), Path(image), side=[side], extra_args=['-name', 'pi4-arm64']) as vm:
        boot(vm)
        say('guest: ' + checked(vm, 'id -u; uname -srm; cat /sys/class/tty/console/active; tty </dev/console')
            .replace('\n', ' | '))
        require(vm.command('id -u') == (0, '0'), 'the shell is root')
        require(vm.command('exit 7')[0] == 7, 'a command returns its exit code')
        require(vm.command("printf 'a\\nb\\n'; false") == (1, 'a\nb'), 'output and a failing exit code come together')
        require(vm.command('ping -c1 -W2 192.0.2.2')[0] != 0, 'the guest reaches no host')
        checked(vm, 'echo clean >/etc/osi-launcher-check && sync')
        vm.poweroff()
        require(vm.process is None and not vm.side_processes, 'clean poweroff, emulator and side process ended')

        boot(vm)
        require(vm.command('cat /etc/osi-launcher-check') == (0, 'clean'), 'second boot reads the first boot\'s file')
        checked(vm, 'echo cut >/etc/osi-launcher-check && sync')
        vm.send(b'while :; do dd if=/dev/zero of=/etc/osi-cut-load bs=64k count=16 2>/dev/null; done &\n')
        time.sleep(2)
        vm.power_cut()
        vm.require_qemu_exit(-9)
        say('ok   power cut during writes')

        boot(vm)
        require(vm.command('cat /etc/osi-launcher-check') == (0, 'cut'), 'boot after the cut reads the synced file')
        vm.reboot()
        verify(vm)
        require(vm.boots == 4, 'guest reboot comes back on the same disk')
        vm.poweroff()
    require((Path(run)/'side-1-1.log').read_text() == 'side process ran\n', 'side process output kept')
    say('PASS')


if __name__ == '__main__':
    if len(sys.argv) != 3:
        raise SystemExit(__doc__)
    main(*sys.argv[1:])
