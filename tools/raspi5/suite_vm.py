"""Disposable Raspberry Pi guests with a serial shell and loopback browser access."""
from contextlib import contextmanager
import os
from pathlib import Path
import re
import secrets
import select
import socket
import struct
import subprocess
import tempfile
import time

import boot_config
from run import prepare


FLOWS_COMMITTED = rb'node-red\.init: committed flows\.json digest=(?P<digest>[0-9a-f]{64}) stamp=(?P<stamp>[A-Za-z0-9_-]+)\r?\n'
POWER_DOWN = (
    rb'(?m)^(?:\[[^\r\n]+\][ \t]*'
    rb'|root@[A-Za-z0-9_.-]+:~#[ \t]+\[[ \t]*[0-9]+\.[0-9]+\][ \t]+)?reboot: Power down\r?\n'
)


def external_path(path, *, off_tmp=False):
    resolved = path.resolve(strict=True)
    for spelling in (path.absolute(), resolved):
        if off_tmp and spelling.is_relative_to('/tmp'):
            raise ValueError('path is under /tmp')
        for directory in (spelling, *spelling.parents):
            marker = directory/'.git'
            if marker.exists() or marker.is_symlink() or all(
                (directory/name).exists() for name in ('HEAD', 'objects', 'refs')
            ):
                raise ValueError('path is inside a Git tree')
    return resolved


def reap(process, cut=False):
    if process.poll() is None:
        try:
            (process.kill if cut else process.terminate)()
        except ProcessLookupError:
            pass
    try:
        return process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        if not cut:
            try:
                process.kill()
            except ProcessLookupError:
                pass
        return process.wait(timeout=5)


# Budget for a boot that has to get far into its first start: the before_console
# marker, and acceptance.ready() on the old-release (0.8.1) boot of the upgrade
# cases. On a loaded host the 0.8.1 boot, which carries no candidate code, ran
# about 6x slower and ran out of the old 300 s marker wait and 180-poll ready()
# before the upgrade began; a passing rerun on the same image needed 348 s in
# ready() and up to 204 s to the marker.
SLOW_BOOT_SECONDS = 900


@contextmanager
def timed(vm, name, budget):
    """Time one bounded wait on a guest; its note says how long the wait took against its budget.

    The note reads "<name> ready after 512.3 s (budget 900 s)", or "<name> not
    ready after 900.0 s (budget 900 s)" when the wait raises, and the exception
    goes on. Yields the monotonic time the wait began.
    """
    began = time.monotonic()
    try:
        yield began
    except BaseException:
        note_wait(vm, f'{name} not ready after {time.monotonic() - began:.1f} s (budget {budget} s)')
        raise
    note_wait(vm, f'{name} ready after {time.monotonic() - began:.1f} s (budget {budget} s)')


def note_wait(vm, line):
    """Put a boot-wait note on the results line of the case that runs the wait, and in harness-events.log.

    A private guest keeps neither. The file is diagnostics: a note the results
    line already carries must not fail a wait that passed, so a receipt that
    cannot be written is said on the results line instead.
    """
    if vm.private:
        return
    vm.waits += (line,)
    try:
        vm.note(line)
    except OSError as error:
        vm.waits += (f'harness-events.log write failed: {error!r}',)


def log_checkpoint(output):
    """(lines, inode) of the guest's persistent syslog as the console's probe read them.

    (0, '') is a guest without one. The image's BusyBox has no stat, so the
    inode comes from ls -i and is missing when that fails.
    """
    count, _, rest = output.partition('\n')
    return (int(count) if count.strip().isdigit() else 0), (rest.split() or [''])[0]


# PID 1 runs only the shell and the setup needed by mount_root. OpenWrt
# normally creates block nodes through procd, which must stay stopped here.
INSPECTION_INIT = (
    'export PATH=/usr/sbin:/usr/bin:/sbin:/bin; '
    'mount -t proc proc /proc; '
    'mount -t sysfs sysfs /sys; '
    'if ! test -b /dev/mmcblk0; then mount -t tmpfs tmpfs /dev; '
    'mknod /dev/null c 1 3; mknod /dev/zero c 1 5; mknod /dev/urandom c 1 9; '
    'mknod /dev/console c 5 1; mknod /dev/tty c 5 0; fi; '
    'mount -t tmpfs tmpfs /tmp; '
    '[ ! -d /etc/modules-boot.d ] || /sbin/kmodloader /etc/modules-boot.d; '
    'for entry in /sys/class/block/*; do if [ -r $entry/dev ]; then '
    'name=${entry##*/}; if ! test -b /dev/$name; then '
    'IFS=: read major minor < $entry/dev; mknod /dev/$name b $major $minor; fi; fi; done; '
    "if PREINIT=1 /sbin/mount_root start && grep -q ' / overlay ' /proc/mounts "
    "&& grep -Eq '^/dev/[^ ]+ /overlay (f2fs|ext4) ' /proc/mounts; then "
    "printf 'OSI_INSPECT_%s\\n' READY; "
    "else printf 'OSI_INSPECT_%s\\n' FAILED; fi; "
    'cd /; exec /bin/sh -i'
)


class Guest:
    usb_storage = 'usb-storage,drive=update'
    # Extra host-loopback forwards to the guest's 192.0.2.15, as
    # (host port, guest port) pairs, for cases that reach the guest before
    # its boot reaches a shell.
    extra_hostfwd = ()
    load_boot = staticmethod(boot_config.load)
    boot_files = ('kernel_2712.img', 'bcm2712-rpi-5-b.dtb', 'cmdline.txt')
    console_args = 'console=ttyAMA10,115200 earlycon=pl011,mmio32,0x107d001000'
    # Budget of the first 401 from /api/me after a start (upgrade_suite.wait_for_api).
    # A factory first boot took 232–246 s from the console to it in QEMU. A
    # restart after a factory first-boot cut repeats first-boot work (osi-bootstrap,
    # a Node-RED restart and the ChirpStack device import), which the 32-bit Pi 4
    # model ran past 420 s on a quiet host (0.8.4 re-take, Pi 4 run 2): its guest
    # class takes SLOW_BOOT_SECONDS (raspi4/pi4.py).
    API_WAIT_SECONDS = 420
    # deploy.sh waits NODE_RED_INIT_TIMEOUT seconds (45 by default) for the
    # boot node's completion line after its restart. None keeps that default.
    NODE_RED_INIT_TIMEOUT = None
    # Boot waits noted on this guest by timed(), oldest first. The results line of
    # the case that ran them lists each once (acceptance.run_cases).
    waits = ()
    # Read when a normal boot's console answers: how many lines the guest's
    # persistent syslog (the sink node-red.init keeps on /data) held, and which
    # file it is. logd rotates that file by renaming it, so the inode tells
    # boot_timing whether the lines it reads are the file the console found.
    # logd can rename the file between the two readings, so the inode is read on
    # both sides of the count: when it changed, the count is not the new file's
    # and the guest answers 0 for it, which has the read start at the first line.
    LOG_CHECKPOINT = ('f=/data/log/osi-system.log\n'
                      'if [ -f "$f" ]; then\n'
                      '    id() { set -- $(ls -i "$1" 2>/dev/null); echo "$1"; }\n'
                      '    a=$(id "$f"); n=$(wc -l < "$f"); b=$(id "$f")\n'
                      '    if [ "$a" = "$b" ]; then echo "$n"; else echo 0; fi\n'
                      '    echo "$b"\n'
                      'fi')
    log_from = 0
    log_inode = ''

    def __init__(self, work, image, qemu, ram, upgrade=None, *, receipts=None, private=False,
                 direct_io=False):
        self.work = Path(work).resolve()
        self.work.mkdir(mode=0o700)
        self.qemu = Path(qemu).resolve()
        self.ram = ram
        self.upgrade = upgrade
        self.receipts = receipts if receipts is not None else self.work
        self.receipts.mkdir(mode=0o700, exist_ok=True)
        self.private = private
        self.direct_io = direct_io
        self.process = self.bridge = self.radio = None
        self.boots = 0
        self.extra_hostfwd = []
        prepare(image, self.work, self.qemu.with_name('dtmerge'), quiet=private,
                load_boot=self.load_boot)
        with socket.socket() as port:
            port.bind(('127.0.0.1', 0))
            self.port = port.getsockname()[1]
        self.url = f'http://127.0.0.1:{self.port}'

    def qemu_args(self, wire_fd, disk, cmdline, inspection):
        return [self.qemu, '-M', 'raspi5b', '-m', f'{self.ram}G', '-no-reboot',
                '-display', 'none', '-nic', f'socket,fd={wire_fd}', '-monitor', 'none',
                '-serial', 'stdio', '-kernel', 'kernel_2712.img', '-dtb',
                'bcm2712-rpi-5-b.dtb', '-drive', disk, '-bios',
                self.qemu.with_name('rpi5-bl31.bin'), '-append', cmdline]

    def start(self, *, before_console=None, inspection=False, flow_cut=None):
        self.launch(inspection=inspection, flow_cut=flow_cut)
        if inspection:
            with timed(self, 'inspection console', 180):
                report = self.expect(rb'\r?\nOSI_INSPECT_(READY|FAILED)\r?\n', 180)
                if report.group(1) != b'READY':
                    raise RuntimeError('inspection shell could not mount the persistent overlay')
            self.send(b'stty -echo\n')
            return
        return self.console(before_console)

    def console(self, before_console=None):
        if before_console is not None:
            with timed(self, 'console marker', SLOW_BOOT_SECONDS):
                return self.expect(before_console, SLOW_BOOT_SECONDS).groups()
        with timed(self, 'login prompt', 180):
            self.expect(b'Please press Enter to activate this console',180)
        self.shell()

    # A usable shell once the login prompt has been read.
    def shell(self):
        self.send(b'\n')
        with timed(self, 'shell prompt', 40):
            self.expect(b':~#',40)
        self.send(b'stty -echo; dmesg -n 1\n')
        self.console_ready()

    def console_ready(self):
        """Run once the console of a normal boot answers; a board may record its guest here."""
        self.log_from, self.log_inode = log_checkpoint(self.command(self.LOG_CHECKPOINT)[1])

    # Starts QEMU and the bridge for the next boot and returns at once. The
    # console must then be read without a pause: a pipe nobody reads fills,
    # and the guest blocks on its next console write.
    def launch(self, *, inspection=False, flow_cut=None, control=False):
        if self.process is not None or self.bridge is not None:
            raise RuntimeError('previous guest or bridge has not been reaped')
        if control and (inspection or flow_cut is not None or not self.direct_io):
            raise RuntimeError('invalid disposable control boot')
        self.boots += 1
        d = self.work
        self.buf = b''
        self.started = time.monotonic()
        image = 'inspect.img' if inspection else 'sd.img'
        if control:
            image = 'control.img'
        cache = ',cache=none' if self.direct_io else ''
        disk = f'if=sd,format=raw,file={image}{cache}'
        cmdline = (d/'cmdline.txt').read_text().strip() + ' ' + self.console_args
        if flow_cut is not None:
            if inspection or flow_cut not in ('committed', 'before-dir-sync'):
                raise ValueError('invalid minimal flows cut boot')
            cmdline += f' osi_flows_cut={flow_cut}'
        if inspection:
            cmdline += f' init=/bin/sh loglevel=7 -- -c "{INSPECTION_INIT}"'
        a, b = socket.socketpair()
        self.radio, air = socket.socketpair()
        user = f'user,id=local,restrict=on,net=192.0.2.0/24,hostfwd=tcp:127.0.0.1:{self.port}-192.0.2.15:1880'
        for host_port, guest_port in self.extra_hostfwd:
            user += f',hostfwd=tcp:127.0.0.1:{host_port}-192.0.2.15:{guest_port}'
        with a, b, air, self.stderr('bridge.stderr', 'ab') as err:
            args = self.qemu_args(b.fileno(), disk, cmdline, inspection)
            # A fresh connected pair ties the radio to this QEMU boot and
            # keeps the host out of the AF_UNIX pathname namespace.
            args.extend(['-chardev', f'socket,id=wm1302-air,fd={air.fileno()},server=off'])
            self.bridge = subprocess.Popen(['qemu-system-x86_64','-machine','none','-nodefaults','-display','none','-monitor','none','-serial','none',
                '-netdev',f'socket,id=wire,fd={a.fileno()}','-netdev',user,
                '-netdev','hubport,id=a,hubid=0,netdev=wire','-netdev','hubport,id=b,hubid=0,netdev=local'],pass_fds=(a.fileno(),),stdout=subprocess.DEVNULL,stderr=err)
            if self.upgrade and not inspection:
                media = str(self.upgrade).replace(',', ',,')
                args.extend(['-drive',f'if=none,id=update,format=raw,readonly=on,file={media}','-device',self.usb_storage])
            with self.stderr(f'qemu-{self.boots}.stderr', 'wb') as stderr:
                self.process=subprocess.Popen(args,cwd=d,pass_fds=(b.fileno(), air.fileno()),stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=stderr)

    def stderr(self, filename, mode):
        return open(os.devnull, mode) if self.private else (self.work/filename).open(mode)

    # Per-boot console receipt: the first SERIAL_HEAD_BYTES go to disk as they
    # arrive; past that only the last SERIAL_TAIL_BYTES are kept and written
    # after a truncation marker when the boot stops. The parser still sees
    # every byte through expect().
    SERIAL_HEAD_BYTES = 16 * 1024 * 1024
    SERIAL_TAIL_BYTES = 4 * 1024 * 1024
    # Bound on reading leftover console output in stop(), so a writer that
    # survived a failed reap cannot hold up cleanup.
    DRAIN_SECONDS = 2

    def serial_state(self):
        state = getattr(self, 'serial', None)
        if state is None or state['boot'] != self.boots:
            state = self.serial = {
                'boot': self.boots, 'written': 0, 'omitted': 0, 'tail': bytearray(),
                'eof': False, 'failed': False,
            }
        return state

    def capture(self, chunk):
        # Every console byte of every boot, for diagnosis of a boot that never
        # reached its marker. The private customer fixture keeps no console.
        # Non-private runs keep every guest command's hex-encoded output here;
        # they boot synthetic fixtures only, so the file holds no field data.
        if self.private:
            return
        state = self.serial_state()
        head = chunk[:max(0, self.SERIAL_HEAD_BYTES - state['written'])]
        if head:
            with (self.receipts/f'qemu-{self.boots}.serial').open('ab') as trace:
                trace.write(head)
            state['written'] += len(head)
        rest = chunk[len(head):]
        if rest:
            tail = state['tail']
            tail += rest
            if len(tail) > self.SERIAL_TAIL_BYTES:
                state['omitted'] += len(tail) - self.SERIAL_TAIL_BYTES
                del tail[:len(tail) - self.SERIAL_TAIL_BYTES]

    def finish_serial(self):
        if self.private:
            return
        state = self.serial_state()
        if not state['tail']:
            return
        with (self.receipts/f'qemu-{self.boots}.serial').open('ab') as trace:
            trace.write(f'\n[osi-harness: {state["omitted"]} console bytes omitted after the first '
                        f'{self.SERIAL_HEAD_BYTES}; last {len(state["tail"])} follow]\n'.encode())
            trace.write(state['tail'])
        state['tail'] = bytearray()

    def complete_serial(self):
        state = self.serial_state()
        if not state['eof'] or state['failed'] or state['omitted'] or not state['written']:
            raise RuntimeError(f'boot {self.boots}: incomplete guest serial receipt')
        serial = (self.receipts/f'qemu-{self.boots}.serial').read_bytes()
        if len(serial) != state['written']:
            raise RuntimeError(f'boot {self.boots}: incomplete guest serial receipt')
        return serial

    def note(self, line, name='harness-events.log'):
        """Append a harness note to a receipt file; private guests keep none."""
        if not self.private:
            with (self.receipts/name).open('a') as log:
                print(f'boot={self.boots} {line}', file=log)

    def send(self, data):
        self.process.stdin.write(data)
        self.process.stdin.flush()

    def expect(self, pattern, timeout):
        limit=time.monotonic()+timeout
        while True:
            match=re.search(pattern,self.buf,re.S)
            if match:
                self.buf=self.buf[match.end():]
                return match
            wait=limit-time.monotonic()
            if wait<=0 or not select.select([self.process.stdout],[],[],wait)[0]:
                raise TimeoutError('guest serial timed out')
            chunk=os.read(self.process.stdout.fileno(),65536)
            if not chunk:
                self.serial_state()['eof'] = True
                raise RuntimeError('guest serial closed')
            self.buf=(self.buf+chunk)[-2_000_000:]
            try:
                self.capture(chunk)
            except OSError as error:
                self.serial_state()['failed'] = True
                # The receipt is diagnostics; the parser keeps every byte.
                try:
                    self.note(f'console receipt write failed: {error!r}')
                except OSError:
                    pass

    def command(self, shell, timeout=90, *, until=None):
        tag=secrets.token_hex(8)
        raw = shell.encode()
        lines = []
        for i in range(0, len(raw), 96):
            octal = ''.join('\\%03o' % byte for byte in raw[i:i+96])
            lines.append("printf '%b' '" + octal + "' >>/tmp/osi-test-command")
        script = ": >/tmp/osi-test-command\n" + "\n".join(lines) + "\n"
        script += f"sh /tmp/osi-test-command >/tmp/osi-test-out 2>/dev/null; rc=$?; printf '\\nBEGIN{tag}\\n'; hexdump -v -e '1/1 \"%02x\"' /tmp/osi-test-out; printf '\\nEND{tag} %d\\n' \"$rc\"; rm -f /tmp/osi-test-command /tmp/osi-test-out\n"
        self.send(script.encode())
        complete = fr'BEGIN{tag}\r?\n(?P<output>[0-9a-f]*)\r?\nEND{tag} (?P<status>\d+)\r?\n'.encode()
        pattern = complete if until is None else b'(?P<marker>' + until + b')|' + complete
        m = self.expect(pattern, timeout)
        if until is not None and m['marker'] is not None:
            # Captures inside the marker, excluding its wrapper and command status.
            return None, m.groups()[1:-2]
        return int(m['status']), bytes.fromhex(m['output'].decode()).decode(errors='replace').strip()

    def stop(self, cut=False):
        exits = {}
        errors = []
        if self.radio is not None:
            try:
                self.radio.close()
            except OSError as exc:
                errors.append(exc)
            finally:
                self.radio = None
        for attr in ('process', 'bridge'):
            process = getattr(self, attr)
            if process is None:
                continue
            try:
                exits[attr] = reap(process, cut=cut and attr == 'process')
                setattr(self, attr, None)
            except Exception as exc:
                errors.append(exc)
            if attr == 'process':
                self.drain(process)
                try:
                    self.finish_serial()
                except OSError as exc:
                    errors.append(exc)
            for pipe in (process.stdin, process.stdout):
                if pipe is not None:
                    try:
                        pipe.close()
                    except OSError as exc:
                        errors.append(exc)
        for attr, code in exits.items():
            label = 'qemu' if attr == 'process' else 'bridge'
            try:
                (self.receipts/f'{label}-{self.boots}.exit').write_text(f'{code}\n')
            except OSError as exc:
                errors.append(exc)
        if errors:
            raise ExceptionGroup('guest cleanup or exit receipt failed', errors)

    def drain(self, process):
        # Best effort: keep the console output QEMU wrote after the last expect().
        # Diagnostics only, so no failure here may mask the cleanup result.
        deadline = time.monotonic() + self.DRAIN_SECONDS
        try:
            while process.stdout is not None:
                wait = deadline - time.monotonic()
                if wait <= 0:
                    self.note(f'console drain gave up after {self.DRAIN_SECONDS} s; QEMU output not at EOF')
                    return
                if not select.select([process.stdout], [], [], min(wait, 0.1))[0]:
                    if process.poll() is not None:
                        return
                    continue
                rest = os.read(process.stdout.fileno(), 65536)
                if not rest:
                    self.serial_state()['eof'] = True
                    return
                self.capture(rest)
        except Exception as error:
            self.serial_state()['failed'] = True
            try:
                self.note(f'console drain failed: {error!r}')
            except Exception:
                pass

    def wait_for_reboot(self):
        self.process.wait(timeout=600)

    def poweroff(self):
        self.buf = b''
        self.send(b'sync && poweroff\n')
        with timed(self, 'clean poweroff', 600):
            self.expect(POWER_DOWN, 600)
            self.wait_for_reboot()
            self.stop()
            self.require_poweroff()

    def require_poweroff(self):
        self.require_qemu_exit(0)
        serial = (self.receipts/f'qemu-{self.boots}.serial').read_bytes()
        if not re.search(POWER_DOWN, serial):
            raise RuntimeError(f'boot {self.boots}: missing guest power-down receipt')

    # launch_only returns once the next boot runs, before any console
    # marker: a boot that is held before its shell needs its console read
    # by the caller instead.
    def upgrade_reboot(self, shell, *, before_console=None, launch_only=False):
        self.send((shell+'\n').encode())
        self.wait_for_reboot()
        self.stop()
        with (self.work/'sd.img').open('rb') as disk:
            offset=struct.unpack_from('<I',disk.read(512),454)[0]*512
        with tempfile.TemporaryDirectory(dir=self.work) as tmp:
            self.load_boot(f'{self.work}/sd.img@@{offset}', Path(tmp),
                           self.qemu.with_name('dtmerge'), quiet=self.private)
            for name in self.boot_files:
                (Path(tmp)/name).replace(self.work/name)
        if launch_only:
            self.launch()
            return None
        return self.start(before_console=before_console)

    def require_qemu_exit(self, expected):
        status = (self.receipts/f'qemu-{self.boots}.exit').read_text().strip()
        if status != str(expected):
            raise RuntimeError(f'boot {self.boots}: expected QEMU exit {expected}, got {status}')

    def flows_receipt(self):
        code, output = self.command("""set -e
target=$(readlink -f /srv/node-red/flows.json)
digest=$(sha256sum "$target")
case "$target" in
    /srv/node-red/flows.json)
        test ! -L /srv/node-red/payloads/active
        stamp=image
        ;;
    /srv/node-red/payloads/*/flows.json)
        active=$(readlink -f /srv/node-red/payloads/active)
        test "$active" = "${target%/flows.json}"
        stamp=${active##*/}
        ;;
    *) exit 1 ;;
esac
printf '%s %s\n' "${digest%% *}" "$stamp"
""")
        if code or not re.fullmatch(r'[0-9a-f]{64} [A-Za-z0-9_-]+', output):
            raise RuntimeError('could not read committed flow digest and payload stamp')
        return tuple(field.encode() for field in output.split())

    def verify_flows_receipt(self, expected):
        observed = self.flows_receipt()
        with (self.receipts/'flows-cut.log').open('a') as log:
            for label, receipt in [('committed', expected), ('recovered', observed)]:
                print(label, *(field.decode() for field in receipt), file=log)
        if observed != expected:
            raise RuntimeError('recovered flows digest or active payload stamp differs from commit')

    def inspect_cut(self, inspect):
        if self.process is not None or self.bridge is not None or not self.direct_io:
            raise RuntimeError('disk inspection requires a reaped direct-I/O guest')
        clone = self.work/'inspect.img'
        try:
            subprocess.run(['cp', '--reflink=auto', '--sparse=always', self.work/'sd.img', clone],
                           check=True)
            self.start(inspection=True)
            inspect(self)
        finally:
            try:
                self.stop(cut=True)
            finally:
                clone.unlink(missing_ok=True)

    def verify_cut_disk(self, label, expected, *, inspect=None, alternatives=()):
        audit = self.receipts/'flows-cut.log'
        with audit.open('a') as log:
            print(label, 'expected', *(part.decode() for part in expected), file=log)
            for alternative in alternatives:
                print(label, 'alternative', *(part.decode() for part in alternative), file=log)

        def verify(guest):
            observed = guest.flows_receipt()
            with audit.open('a') as log:
                print(label, 'disk', *(part.decode() for part in observed), file=log)
            if observed not in (expected, *alternatives):
                raise RuntimeError('on-disk flows digest or payload stamp differs before recovery')
            if inspect is not None:
                inspect(guest)

        self.inspect_cut(verify)

    def reboot(self):
        self.upgrade_reboot('sync && reboot')
