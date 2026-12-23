#!/usr/bin/env python3
"""Does an image obey the two holds of an imported card? Without that no imported card may boot on it (OS lead,
2026-12-23), not even in the emulator: such an image starts the radio and the cloud with a copied farm.

missing() reads the unpacked root file system of the image and then asks the image's own state library, in the image's
own shell, about a card in every state. compare() says whether the start-up files are those of a commit, because only
a result on the agreed start-up and with both guards in osi-edge is more than "host only".

  import_guards.py ROOTFS [COMMIT]
"""
from pathlib import Path
import re
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
REPO = Path(__file__).resolve().parents[2]
START_UP = 'bca0e46a72a87d70e18d0e0778e670a51ebb699d'     # the start-up part of item 14b as pinned on 2026-12-23
LIBRARY, FIRST_CHECK, BOOTSTRAP = 'usr/libexec/osi-import-state.sh', 'etc/uci-defaults/00_osi_import_check', 'etc/init.d/osi-bootstrap'
# Init script -> the class it has to ask for. The first five are on every image; the others count when they are there.
CLASSES = (('osi-edge', 'edge'), ('chirpstack', 'chirpstack'), ('chirpstack-concentratord', 'concentratord'),
           ('chirpstack-mqtt-forwarder', 'transmit'), ('osi-identityd', 'identityd'),
           ('chirpstack-concentratord-slot1', 'concentratord'), ('chirpstack-concentratord-slot2', 'concentratord'),
           ('chirpstack-mqtt-forwarder-mesh', 'transmit'), ('chirpstack-mqtt-forwarder-slot1', 'transmit'),
           ('chirpstack-mqtt-forwarder-slot2', 'transmit'), ('chirpstack-udp-forwarder', 'transmit'),
           ('chirpstack-udp-forwarder-slot1', 'transmit'), ('chirpstack-udp-forwarder-slot2', 'transmit'),
           ('chirpstack-gateway-mesh', 'transmit'), ('chirpstack-device-profiles', 'profiles'))
ALWAYS = 5
IN_EDGE = {'the held state': b'import_held', 'the age of cloud commands': b'issued_before_import'}
# State -> (holds and manifest name on the card, classes that may start). 5.1 of the design.
STATES = {
    'ready': (('etc/osi-import.hold', 'data/db/farming.db.osi-recovery', 'data/osi-import/manifest'), ()),
    'checked': (('etc/osi-import.hold', 'data/db/farming.db.osi-recovery', 'data/osi-import/manifest.checked'), ()),
    'started': (('etc/osi-import.hold', 'data/db/farming.db.osi-recovery', 'data/osi-import/manifest.started'), ()),
    'held': (('etc/osi-import.hold', 'data/osi-import/manifest.started', 'etc/osi-bootstrap.done'), ('edge', 'chirpstack')),
    'invalid': (('etc/osi-import.hold',), ()),
}
ENV = 'CHIRPSTACK_API_KEY=synthetic\n' + ''.join(
    f'CHIRPSTACK_{name}=00000001-1111-4111-8111-{number:012x}\n' for number, name in enumerate((
        'APP_SENSORS APP_ACTUATORS APP_FIELD_TESTER PROFILE_KIWI PROFILE_STREGA PROFILE_STREGA_GEN2 PROFILE_LSN50 PROFILE_CLOVER '
        'PROFILE_RAK10701 PROFILE_S2120 PROFILE_LORAIN PROFILE_UC512 PROFILE_SDI12').split()))


def code(path):
    """A shell script without its comments, '' when it is not there."""
    if not path.is_file():
        return ''
    return '\n'.join(line for line in path.read_text(errors='replace').splitlines() if not line.lstrip().startswith('#'))


def body(script, name):
    """The body of a shell function, '' when the script has none."""
    match = re.search(rf'^{name}\(\)\s*\{{\n(.*?)^\}}', script, re.M | re.S)
    return match[1] if match else ''


def asks_first(script, wanted):
    """start_service (or start) asks for its class and leaves on a refusal, before it opens an instance."""
    start = body(script, 'start_service') or body(script, 'start')
    call = re.search(rf'^\s*osi_import_allows {wanted} \|\| (return|exit)\b', start, re.M)
    opened = start.find('procd_open_instance')
    return bool(call) and LIBRARY in script and (opened < 0 or call.start() < opened)


def missing(rootfs):
    """What the image lacks, [] when it obeys the holds."""
    rootfs, out = Path(rootfs), []
    library = code(rootfs/LIBRARY)
    for function in ('osi_import_state', 'osi_import_allows'):
        if not body(library, function):
            out.append(f'/{LIBRARY} without {function}')
    first = code(rootfs/FIRST_CHECK)
    if LIBRARY not in first or 'provision check-copy' not in first:
        out.append(f'/{FIRST_CHECK}')
    for number, (name, wanted) in enumerate(CLASSES):
        script = code(rootfs/'etc/init.d'/name)
        if (script or number < ALWAYS) and not asks_first(script, wanted):
            out.append(f'the guard in /etc/init.d/{name}')
    bootstrap = code(rootfs/BOOTSTRAP)
    if LIBRARY not in bootstrap or 'stage_a' not in body(bootstrap, 'start'):
        out.append(f'the import branch in /{BOOTSTRAP}')
    known = {name for name, _ in CLASSES}
    for path in sorted((rootfs/'etc/init.d').iterdir()) if (rootfs/'etc/init.d').is_dir() else ():
        if path.is_file() and path.name not in known and re.search(
                r'/usr/bin/(chirpstack-(concentratord|mqtt-forwarder|udp-forwarder|gateway-mesh)|osi-edge\b)', code(path)) \
                and path.name != 'osi-bootstrap':
            out.append(f'a guard in /etc/init.d/{path.name}, which nobody listed')
    return out or wrong_answers(rootfs)


ASK = f'. /{LIBRARY}; echo "state $(osi_import_state)"; for c in transmit concentratord chirpstack profiles identityd edge; do ' \
      'osi_import_allows $c </dev/null >/dev/null 2>&1 && echo "$c"; done; exit 0'


def wrong_answers(rootfs):
    """The library of the image on a card in every state, in the shell of the image."""
    out = []
    with tempfile.TemporaryDirectory() as folder:
        folder = Path(folder)
        (folder/'cmdline').write_text('root=/dev/mmcblk0p2 osi.import=1\n')
        for state, (files, allowed) in STATES.items():
            upper, work = folder/state, folder/f'work-{state}'
            work.mkdir()
            for name in files:
                (upper/name).parent.mkdir(parents=True, exist_ok=True)
                (upper/name).write_text('')
            (upper/'srv/node-red').mkdir(parents=True)
            (upper/'srv/node-red/.chirpstack.env').write_text(ENV)
            done = subprocess.run(['bwrap', '--unshare-all', '--uid', '0', '--gid', '0', '--clearenv', '--setenv', 'PATH',
                                   '/usr/sbin:/usr/bin:/sbin:/bin', '--overlay-src', rootfs, '--overlay', upper, work, '/',
                                   '--proc', '/proc', '--ro-bind', folder/'cmdline', '/proc/cmdline', '--dev', '/dev',
                                   '--die-with-parent', '/bin/sh', '-c', ASK], capture_output=True, text=True, timeout=60)
            subprocess.run(['chmod', '-R', 'u+rwx', work], check=True)
            want = [f'state {state}', *(c for c in ('chirpstack', 'edge') if c in allowed)]
            if done.stdout.split('\n')[:-1] != want:
                out.append(f'the right answer for a card in state {state}: {done.stdout.split()} {done.stderr[-100:]}')
    return out


def compare(rootfs, commit=START_UP):
    """Why a result on this image is "host only"; [] when it has the start-up files of the commit and both guards."""
    def git(*words):
        return subprocess.run(['git', '-C', REPO, *words], capture_output=True)
    if git('merge-base', '--is-ancestor', START_UP, commit).returncode:
        return [f'{commit} does not contain {START_UP}']
    out = []
    names = git('ls-tree', '-r', '--name-only', commit, 'conf/full_raspberrypi_bcm27xx_bcm2712/files', 'edge/package/files',
                'feeds/chirpstack-openwrt-feed/chirpstack').stdout.decode().splitlines()
    places = {LIBRARY: None, FIRST_CHECK: None, BOOTSTRAP: None} | {f'etc/init.d/{name}': None for name, _ in CLASSES}
    for place in places:
        if not (Path(rootfs)/place).is_file():
            continue
        service = place.rsplit('/', 1)[1]
        found = [n for n in names if n.endswith(f'/files/{place}') or (
            n.startswith('feeds/') and n.endswith(f'/files/{service}.init'))]
        if (Path(rootfs)/place).read_bytes() not in [git('show', f'{commit}:{n}').stdout for n in found]:
            out.append(f'/{place} is not that of {commit}')
    binary = Path(rootfs)/'usr/bin/osi-edge'
    data = binary.read_bytes() if binary.is_file() else b''
    return out + [f'osi-edge has no guard for {what}' for what, mark in IN_EDGE.items() if mark not in data]


if __name__ == '__main__':
    lacking = missing(sys.argv[1])
    print('\n'.join(f'missing: {item}' for item in lacking) or 'the image has the guards')
    if not lacking:
        print('\n'.join(f'host only: {item}' for item in compare(*sys.argv[1:3])) or 'start-up and guards are the agreed ones')
    sys.exit(bool(lacking))
