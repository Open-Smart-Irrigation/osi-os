#!/usr/bin/env python3
"""Prove the launcher on an OSI 1.0 image: shell, exit codes, clean stop, second boot, power cut.

usage: osi-heavy wait --contain ... -- run.sh WORK_DIRECTORY python3 check_launcher.py IMAGE RUN_DIRECTORY [QEMU]
RUN_DIRECTORY must not exist. It keeps the serial log of every boot.
QEMU must fit the image, see README.md, "Which emulator".
"""
from datetime import datetime, timezone
from pathlib import Path
import select
import socket
import sys
import time

HERE = Path(__file__).resolve().parent
sys.path[:0] = [str(HERE), str(HERE.parent)]
from gatelib import first_boot  # noqa: E402
from pi4_arm64 import QEMU, checked, guest, verify, wait_booted  # noqa: E402


def say(text):
    print(f'{datetime.now(timezone.utc):%FT%TZ} {text}', flush=True)


def require(fact, text):
    if not fact:
        raise SystemExit(f'FAIL {text}')
    say(f'ok   {text}')


def boot(vm, start):
    began = time.monotonic()
    start()
    verify(vm)
    shell = time.monotonic() - began
    wait_booted(vm)
    say(f'ok   boot {vm.boots}: root shell after {shell:.0f} s, init complete after {time.monotonic() - began:.0f} s')


def reaches_the_host(vm):
    """Whether a listener on this side of the emulator, at the guest's gateway address, hears from the guest."""
    checked(vm, r"until ip -4 addr | grep -q 'inet 192\.0\.2\.'; do sleep 1; done", 120)
    with socket.create_server(('127.0.0.1', 0)) as server:
        code, _ = vm.command(f'curl -s --max-time 10 http://192.0.2.2:{server.getsockname()[1]}/')
        if code not in (7, 28):     # not connected, timed out
            raise RuntimeError(f'curl in the guest ended with {code}')
        return bool(select.select([server], [], [], 0)[0])


def main(image, run, qemu=QEMU):
    side = ['sh', '-c', 'echo side process ran; exec sleep 3600']
    with guest(Path(run), Path(image), qemu=Path(qemu), side=[side], extra_args=['-name', 'pi4-arm64']) as vm:
        boot(vm, lambda: require(first_boot(vm), 'the first start grows the storage and restarts once'))
        say('guest: ' + checked(vm, 'id -u; uname -srm; cat /sys/class/tty/console/active; readlink /proc/self/fd/0')
            .replace('\n', ' | '))
        require(vm.command('id -u') == (0, '0'), 'the shell is root')
        require(vm.command('exit 7')[0] == 7, 'a command returns its exit code')
        require(vm.command("printf 'a\\nb\\n'; false") == (1, 'a\nb'), 'output and a failing exit code come together')
        require(not reaches_the_host(vm), 'the guest has an address and reaches no host')
        checked(vm, 'echo clean >/etc/osi-launcher-check && sync')
        vm.poweroff()
        require(vm.process is None and not vm.side_processes, 'clean poweroff, emulator and side process ended')

        boot(vm, vm.start)
        require(vm.command('cat /etc/osi-launcher-check') == (0, 'clean'), 'second boot reads the first boot\'s file')
        checked(vm, 'echo cut >/etc/osi-launcher-check && sync')
        vm.send(b'while :; do dd if=/dev/zero of=/etc/osi-cut-load bs=64k count=16 2>/dev/null; done &\n')
        time.sleep(2)
        vm.power_cut()
        vm.require_qemu_exit(-9)
        say('ok   power cut during writes')

        boot(vm, vm.start)
        require(vm.command('cat /etc/osi-launcher-check') == (0, 'cut'), 'boot after the cut reads the synced file')
        boot(vm, vm.reboot)
        require(vm.boots == 5 and vm.command('cat /etc/osi-launcher-check') == (0, 'cut'),
                'guest reboot comes back on the same disk')
        vm.poweroff()
    require((Path(run)/'side-1-1.log').read_text() == 'side process ran\n', 'side process output kept')
    say('PASS')


if __name__ == '__main__':
    if len(sys.argv) not in (3, 4):
        raise SystemExit(__doc__)
    main(*sys.argv[1:])
