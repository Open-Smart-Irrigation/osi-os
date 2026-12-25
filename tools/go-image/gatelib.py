"""What the emulator gates of the Go-only 1.0 image share.

A gate takes an image, a board and an empty output folder. It exits 0 (pass),
1 (fail), 2 (could not judge), 3 (passed with changes) or 4 (pass with test
link, gates 5 to 7) and leaves result.json in the folder.
"""
import argparse
from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import re
import shlex
import socket
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
RASPI5 = HERE.parent/'raspi5'
PASS, FAIL, UNJUDGED, CHANGED, LINKED = 0, 1, 2, 3, 4
STATUS = {PASS: 'pass', FAIL: 'fail', UNJUDGED: 'could not judge', CHANGED: 'passed with changes',
          LINKED: 'pass with test link'}
DB = '/data/db/farming.db'
CHIRPSTACK_DB = '/srv/chirpstack/chirpstack.sqlite'
# ChirpStack 4.20 keeps its public catalogue, about 1100 profiles of all regions, in the same table, without a tenant.
OWN_PROFILES = 'device_profile WHERE tenant_id IS NOT NULL'
OWN_REGIONS = f'SELECT DISTINCT region FROM {OWN_PROFILES}'
REWRITE_REGION = "UPDATE device_profile SET region='{}' WHERE tenant_id IS NOT NULL"


class NotJudged(Exception):
    """The gate cannot say whether the image is good."""


def now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def sha256(path):
    with Path(path).open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


@dataclass(frozen=True)
class Board:
    name: str
    goarch: str
    # Regions whose image calibration the board's concentrator model accepts.
    radio_regions: tuple
    qemu: Path
    ram: int    # GiB
    target: str = ''    # OpenWrt's name for the board's image

    def guest(self):
        """The launcher class: suite_vm.Guest or a subclass of it."""
        for folder in (HERE/'pi4-arm64', RASPI5):
            if str(folder) not in sys.path:
                sys.path.insert(0, str(folder))
        if self.name == 'pi4':
            from pi4_arm64 import Pi4Arm64
            return Pi4Arm64
        from suite_vm import Guest
        return Guest


BOARDS = {
    # The regions raspi5/wm1302-spi.h can calibrate, CALIBRATE_IMAGE. An emulator built before EU868 was added there needs
    # --qemu with a newer one; check_radio_model.py tells them apart.
    'pi5': Board('pi5', 'arm64', ('EU868', 'US915'),
                 Path.home()/'.cache/osi-os/raspi5/qemu-system-aarch64', 4, 'bcm27xx/bcm2712'),
    # The launcher writes a memory map of 2 GiB into the device tree, and starts only where it sees no network:
    # run the gates of this board through pi4-arm64/run.sh or another closed network namespace.
    'pi4': Board('pi4', 'arm64', ('EU868', 'US915'),
                 Path.home()/'.cache/osi-os/raspi4/qemu-system-aarch64', 2, 'bcm27xx/bcm2711'),
}


def check_target(gate, rootfs):
    """The image names the board it was built for. Without this an offline check of the other board's image could pass."""
    path = Path(rootfs)/'usr/lib/os-release'
    # A link in the image could lead to a file of this machine.
    if path.resolve() != Path(rootfs).resolve()/'usr/lib/os-release':
        raise NotJudged('usr/lib/os-release of the image is reached through a link')
    try:
        text = path.read_text()
    except OSError as error:
        raise NotJudged(f'the image does not say which board it is for: {error}')
    found = [value for _, value in re.findall(r"""^OPENWRT_BOARD=(["']?)(.*)\1$""", text, re.M)]
    gate.check('the image is built for this board', found == [gate.board.target],
               f'{", ".join(found) or "no OPENWRT_BOARD"}, wanted {gate.board.target}')


class Gate:
    """One run of one gate: its checks, what it did not judge, its result file."""

    def __init__(self, name, board, image, out):
        self.name, self.board, self.image, self.out = name, board, Path(image), Path(out)
        self.out.mkdir(parents=True, exist_ok=True)
        if any(self.out.iterdir()):
            raise SystemExit(f'{self.out} is not empty')
        self.started, self.digest = now(), None
        self.checks, self.unjudged, self.deviations, self.allowed, self.evidence = [], [], [], [], []
        self.facts, self.findings = {}, []

    def check(self, name, ok, detail=''):
        self.checks.append({'name': name, 'ok': bool(ok), 'detail': str(detail)})
        print(f'{"ok  " if ok else "FAIL"} {name}' + (f': {detail}' if detail else ''), flush=True)
        return bool(ok)

    def cannot_judge(self, name, reason):
        self.unjudged.append({'name': name, 'reason': str(reason)})
        print(f'?    {name}: {reason}', flush=True)

    def deviation(self, text):
        """A change to the guest or the image; the run is then no proof for the shipped image."""
        self.deviations.append(text)
        print(f'DEVIATION {text}', flush=True)

    def allow(self, kind, text):
        """A change that does not stand in the way of a pass: 'test bench' for what the
        emulator cannot offer, 'agreed' for one the owner agreed to. The result names it.
        'test link' is agreed for gates 5 to 7 only and never gives a plain pass."""
        self.allowed.append({'kind': kind, 'text': text})
        print(f'ALLOWED {kind}: {text}', flush=True)

    def fact(self, name, value):
        """A measured value or a limit of the run that is neither good nor bad."""
        self.facts[name] = value
        print(f'     {name}: {value}', flush=True)

    def finding(self, text):
        """Something the owner has to decide on; it does not change the exit status."""
        self.findings.append(text)
        print(f'FINDING {text}', flush=True)

    def keep(self, path):
        self.evidence.append(str(path))
        return path

    def code(self):
        if any(not c['ok'] for c in self.checks):
            return FAIL
        if self.unjudged or not self.checks:
            return UNJUDGED
        if self.deviations:
            return CHANGED
        return LINKED if any(a['kind'] == 'test link' for a in self.allowed) else PASS

    def run(self, body):
        try:
            self.digest = sha256(self.image)
            body(self)
        except NotJudged as error:
            self.cannot_judge('gate stopped', error)
        except Exception as error:  # a broken harness must not read as a broken image
            self.cannot_judge('gate stopped', f'{type(error).__name__}: {error}')
        code = self.code()
        (self.out/'result.json').write_text(json.dumps({
            'gate': self.name, 'board': self.board.name, 'image': self.image.name,
            'image_sha256': self.digest, 'status': STATUS[code], 'exit': code,
            'started': self.started, 'finished': now(), 'checks': self.checks,
            'not_judged': self.unjudged, 'deviations': self.deviations, 'allowed_changes': self.allowed,
            'findings': self.findings, 'facts': self.facts,
            'evidence': self.evidence}, indent=2) + '\n')
        print(f'{self.name}: {STATUS[code]}', flush=True)
        return code


def arguments(description):
    p = argparse.ArgumentParser(description=description)
    p.add_argument('--image', type=Path, required=True, help='factory image, .img or .img.gz')
    p.add_argument('--board', choices=sorted(BOARDS), required=True)
    p.add_argument('--out', type=Path, required=True, help='new or empty folder')
    return p


def guest_arguments(p):
    p.add_argument('--qemu', type=Path, help="emulator binary, default the board's")
    p.add_argument('--ram', type=int, help="guest memory in GiB, default the board's")
    return p


# ---- the guest

# Shell function for the process that procd started. pidof also names the helpers osi-edge starts, until each has become
# its own program; seen in gate 7, where it gave four numbers.
MAIN_PID = """main_pid() { for p in $(pidof osi-edge); do grep -qs '^PPid:[^0-9]*1$' /proc/$p/status && echo $p; done; }
"""


def ask(vm, label, script, timeout=90):
    """Run a shell script in the guest; (exit status, output).

    The label is a comment on the first line, so the tests' stand-in guest
    can answer by name.
    """
    return vm.command(f'# gate:{label}\n{script}', timeout)


def must(vm, label, script, timeout=90):
    code, out = ask(vm, label, script, timeout)
    if code:
        raise NotJudged(f'guest step {label!r} returned {code}: {out[-300:]}')
    return out


def sql(vm, label, query, db=DB):
    return must(vm, label, f"sqlite3 -readonly -batch -bail -cmd '.timeout 5000' {db} {shlex.quote(query)}")


def wait_until(vm, label, test, seconds, step=3):
    """True once the shell test succeeds in the guest, False after the time."""
    code, _ = ask(vm, label, f"""end=$(( $(cut -d. -f1 /proc/uptime) + {seconds} ))
while [ "$(cut -d. -f1 /proc/uptime)" -lt "$end" ]; do
    if {test}; then exit 0; fi
    sleep {step}
done
exit 1""", seconds * 2 + 60)
    return code == 0


API_UP = "[ \"$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:1880/api/me)\" = 401 ]"


def wait_api(vm, label='api up'):
    return wait_until(vm, label, API_UP, vm.API_WAIT_SECONDS)


def http(vm, label, method, path, body=None, *, auth=False, base='https://127.0.0.1', keep=None,
         show=True, timeout=120):
    """One request from inside the guest, by default through nginx; (status, body).

    nginx answers local networks only (etc/nginx/restrict_locally), and the
    emulator's host address is not one, so the request starts in the guest.
    keep='token' stores the reply's token in the guest's memory and the reply
    is not returned: a token must not reach the serial log.
    """
    args = ['curl', '-sk', '--max-time', str(timeout - 20), '-X', method, '-o', '/tmp/osi-gate-reply',
            '-w', '%{http_code}']
    script = 'umask 077; rm -f /tmp/osi-gate-reply\n'
    if body is not None:
        args += ['-H', 'Content-Type: application/json', '--data-binary', '@/tmp/osi-gate-body']
        script += f"printf '%s' {shlex.quote(json.dumps(body))} >/tmp/osi-gate-body\n"
    command = shlex.join(args + [base + path])
    if auth:
        command += ' -H "Authorization: Bearer $(cat /tmp/osi-gate-token)"'
    script += command + '; echo; rm -f /tmp/osi-gate-body\n'
    if keep:
        script += (f"sed -n 's/.*\"{keep}\"[ ]*:[ ]*\"\\([^\"]*\\)\".*/\\1/p' /tmp/osi-gate-reply "
                   '>/tmp/osi-gate-token; [ -s /tmp/osi-gate-token ] && echo kept\n')
    elif show:
        script += 'head -c 4000 /tmp/osi-gate-reply\n'
    _, out = ask(vm, label, script + 'rm -f /tmp/osi-gate-reply', timeout)
    status, _, reply = out.partition('\n')
    return (int(status) if status.strip().isdigit() else 0), reply.strip()


REGION_CONFIG = {'EU868': ('EU868', 'eu868'), 'US915': ('US915', 'us915_0')}


RESTARTING = rb'reboot: Restarting system'
GROWTH_SECONDS = 600


def restarted(vm):
    """The guest is restarting: QEMU ends (-no-reboot); start the next boot on the same card.

    An emulator that ended for another reason raises, which the gate reports as not judged.
    """
    vm.wait_for_reboot()
    vm.stop()
    vm.require_restart()
    vm.start()


def reboot(vm):
    vm.send(b'sync && reboot\n')
    restarted(vm)


def first_boot(vm):
    """Start a blank card; True when it restarted by itself to grow its storage.

    S96osi-rootfs-grow-reboot restarts before the services at 99, so a console
    that answers before that restart is of no use.
    """
    vm.launch()
    try:
        vm.expect(RESTARTING, GROWTH_SECONDS)
    except TimeoutError:
        vm.console()
        return False
    restarted(vm)
    return True


def configure_radio(vm, gate, region):
    """What Save & Apply does on ChirpStack, Concentratord, Slot 1 for a WM1302.

    The page writes these options in three configurations
    (luci-static/resources/chirpstack-concentratord.js, channel_plan write)
    and commits them through rpcd, whose config.change event reloads the
    services. No service is restarted by hand here.
    """
    name, plan = REGION_CONFIG[region]
    # The image has to load its SPI modules itself; Concentratord has no radio without them.
    code, found = ask(vm, 'spi device', 'ls /dev/spidev0.0')
    gate.check('the boot leaves /dev/spidev0.0 for the radio board', code == 0, found)
    must(vm, 'configure radio', f"""set -e
uci set chirpstack-concentratord.@global[0].enabled=1
uci set chirpstack-concentratord.@global[0].chipset=sx1302
uci set chirpstack-concentratord.@sx1302[0].model=seeed_wm1302
uci set chirpstack-concentratord.@sx1302[0].gnss=0
uci set chirpstack-concentratord.@sx1302[0].usb=0
uci set chirpstack-concentratord.@sx1302[0].region={name}
uci set chirpstack-concentratord.@sx1302[0].channel_plan={plan}
uci set chirpstack-mqtt-forwarder.@mqtt[0].topic_prefix={plan}
uci -q delete chirpstack.@network[0].enabled_regions || true
uci add_list chirpstack.@network[0].enabled_regions={plan}
for c in chirpstack-concentratord chirpstack-mqtt-forwarder chirpstack; do
    ubus call uci commit "{{\\"config\\":\\"$c\\"}}"
done""", 180)


# Authoritative twice, five seconds apart, with no service restart pending.
IDENTITY_SETTLED = ('settled() { [ "$(uci -q get osi-server.cloud.device_eui_confidence)" = authoritative ] '
                    '&& [ ! -e /var/run/osi-identity-restart.json ]; }; settled && sleep 5 && settled')
PROVISIONED = '[ -f /etc/osi-bootstrap.done ]'


def identity_from_radio(vm, gate, region):
    configure_radio(vm, gate, region)
    return gate.check('the radio board gives the gateway its identity',
                      wait_until(vm, 'identity settled', IDENTITY_SETTLED, 300))


def commission(vm, gate, region):
    """A blank card up to a provisioned gateway, for the gates that start there.

    Gate 2 judges this sequence step by step; here only its end counts.
    """
    first_boot(vm)
    if not wait_api(vm) or not identity_from_radio(vm, gate, region):
        raise NotJudged('the gateway could not be prepared; see gate 2')
    reboot(vm)
    if not wait_api(vm) or ask(vm, 'provisioned', PROVISIONED)[0]:
        raise NotJudged('ChirpStack is not provisioned after one restart; see gate 2')


def radio_region(board, profile_region='EU868'):
    """The region the board's radio model can run, the image's own when it can."""
    return profile_region if profile_region in board.radio_regions else board.radio_regions[0]


def start_guest(gate, args, cls=None, work='guest', **options):
    work = gate.out/work
    qemu = args.qemu or gate.board.qemu
    if not qemu.is_file():
        raise NotJudged(f'no emulator at {qemu}')
    vm = (cls or gate.board.guest())(work, gate.image, qemu, args.ram or gate.board.ram, **options)
    gate.keep(work)
    return vm


def keep_system_log(card, folder):
    """Copy /data/log/osi-system.log* off a stopped card into the folder; the names copied.

    The card is about to be deleted, so its journal is replayed in place. What the guest wrote in
    its last half minute may not have reached the card.
    """
    with card.open('rb') as f:
        f.seek(446 + 16 + 8)
        root = int.from_bytes(f.read(4), 'little') * 512
        f.seek(root)
        squashfs = f.read(48)
        if squashfs[:4] != b'hsqs':
            raise ValueError('no squashfs in the second partition')
    # OpenWrt puts the overlay behind the squashfs, at the next 64 KiB.
    overlay = f'{card}?offset={root + -(-int.from_bytes(squashfs[40:48], "little") // 65536) * 65536}'
    subprocess.run(['e2fsck', '-fy', overlay], capture_output=True, timeout=300)  # exits 1 after a repair
    kept = []
    for name in ('osi-system.log.old', 'osi-system.log'):
        out = folder/name
        subprocess.run(['debugfs', '-R', f'dump /upper/data/log/{name} "{out}"', overlay], capture_output=True, timeout=300)
        if out.is_file() and out.stat().st_size:
            kept.append(name)
        else:
            out.unlink(missing_ok=True)
    return kept


def stop_guest(vm, gate=None):
    """End the run and drop the card copies; the logs stay. With a gate, a run without its system log is not judged."""
    vm.stop()
    try:
        kept, why = keep_system_log(vm.work/'sd.img', vm.work), 'not on the card'
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        kept, why = [], f'{type(error).__name__}: {error}'
    if gate and 'osi-system.log' not in kept:
        gate.cannot_judge('the system log of the run is kept', why)
    for name in ('sd.img', 'inspect.img'):
        (vm.work/name).unlink(missing_ok=True)


def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def poll(test, seconds, step=1.0):
    """The first true answer of a host-side test, or the last false one."""
    end = time.monotonic() + seconds
    while not (answer := test()) and time.monotonic() < end:
        time.sleep(step)
    return answer
