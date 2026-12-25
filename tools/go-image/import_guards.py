#!/usr/bin/env python3
"""Does an image obey the two holds of an imported card? Without that no imported card may boot on it (OS lead,
2026-12-23), not even in the emulator: such an image starts the radio and the cloud with a copied farm.

missing() is every reason why this is not proven, and any reason means that no card is written:
  the start-up files of the image are, byte for byte, those of the commit the caller names;
  the image's own state library gives the right answer about a card in every state, in the image's own shell;
  osi-edge is an accepted release and holds a held card and an old command when it runs (import_go_guards.py).
A name in a file proves nothing. The words are still read, because they say best what an image without guards lacks.

  import_guards.py ROOTFS COMMIT SHA256-OF-OSI-EDGE
"""
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
import import_go_guards  # noqa: E402

REPO = Path(__file__).resolve().parents[2]
START_UP = 'e17b9682a66a2867b95e3a16038a066ac50248d8'     # the start-up part of item 14b as pinned on 2026-12-23
LIBRARY, FIRST_CHECK, BOOTSTRAP = 'usr/libexec/osi-import-state.sh', 'etc/uci-defaults/00_osi_import_check', 'etc/init.d/osi-bootstrap'
CONCENTRATORD = 'lib/functions/chirpstack-concentratord.sh'      # what START_UP changed: no beacons in stage A
TREES = ('conf/full_raspberrypi_bcm27xx_bcm2712/files/', 'edge/package/files/')
FEED = 'feeds/chirpstack-openwrt-feed/chirpstack/'
# Init script -> the class it has to ask for. The first five are on every image; the others count when they are there.
CLASSES = (('osi-edge', 'edge'), ('chirpstack', 'chirpstack'), ('chirpstack-concentratord', 'concentratord'),
           ('chirpstack-mqtt-forwarder', 'transmit'), ('osi-identityd', 'identityd'),
           ('chirpstack-concentratord-slot1', 'concentratord'), ('chirpstack-concentratord-slot2', 'concentratord'),
           ('chirpstack-mqtt-forwarder-mesh', 'transmit'), ('chirpstack-mqtt-forwarder-slot1', 'transmit'),
           ('chirpstack-mqtt-forwarder-slot2', 'transmit'), ('chirpstack-udp-forwarder', 'transmit'),
           ('chirpstack-udp-forwarder-slot1', 'transmit'), ('chirpstack-udp-forwarder-slot2', 'transmit'),
           ('chirpstack-gateway-mesh', 'transmit'), ('zzz-chirpstack-device-profiles', 'profiles'))
ALWAYS = 5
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


def named(script):
    """The script with its plain variables filled in: the packages start /usr/bin/$PACKAGE_NAME."""
    for name, value in re.findall(r'''^\s*(\w+)=["']?([\w./-]+)["']?\s*$''', script, re.M):
        script = re.sub(rf'\$({name}\b|\{{{name}\}})', value, script)
    return script


def asks_first(script, wanted):
    """start_service (or start) asks for its class and leaves on a refusal, before it opens an instance."""
    start = body(script, 'start_service') or body(script, 'start')
    call = re.search(rf'^\s*osi_import_allows {wanted} \|\| (return|exit)\b', start, re.M)
    opened = start.find('procd_open_instance')
    return bool(call) and LIBRARY in script and (opened < 0 or call.start() < opened)


def missing(rootfs, commit=None, edge=None):
    """What the image lacks or does not prove, [] when it obeys the holds. The slowest proof comes last."""
    if not commit:
        return ['the commit the image was built from (--start-up)']
    return (words_missing(rootfs) or foreign(rootfs, commit) or wrong_answers(rootfs)
            or import_go_guards.missing(rootfs, edge))


def words_missing(rootfs):
    """The guards that are not even written down. Finding them proves nothing."""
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
        if path.is_symlink():       # it would be followed on this host and not in the image
            out.append(f'a file at /etc/init.d/{path.name}: it is a link')
        elif path.is_file() and path.name not in known and re.search(
                r'/usr/bin/(chirpstack-(concentratord|mqtt-forwarder|udp-forwarder|gateway-mesh)|(osi-edge|chirpstack)(?![\w-]))'
                r'|(^|[\s;&|])chirpstack\s+-c|/osi-identityd\.sh|import-device-profiles', named(code(path)), re.M) \
                and path.name != 'osi-bootstrap':
            out.append(f'a guard in /etc/init.d/{path.name}, which nobody listed')
    for link in sorted((rootfs/'etc/rc.d').glob('S*')):
        if not link.is_symlink() or not re.fullmatch(r'\.\./init\.d/[^/]+', os.readlink(link)):
            out.append(f'a link into ../init.d at /etc/rc.d/{link.name}')
    return out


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


def git(*words):
    return subprocess.run(['git', '-C', REPO, *words], capture_output=True)


def start_up_files(commit):
    """{place in the image: its versions in the commit} of every file that the image installs and that knows an import.

    The list comes from the commit, so nobody has to keep it: whatever asks for the state or for stage A has the name in it."""
    found, names = {}, git('grep', '-l', '-i', '-E', 'osi[-_]import', commit, '--', *TREES, FEED).stdout.decode().splitlines()
    for name in (n.split(':', 1)[1] for n in names):
        places = [name.removeprefix(tree) for tree in TREES if name.startswith(tree)]
        if name.startswith(FEED) and '/files/' in name:         # the Makefile of a package says where its file goes
            package, file = name.split('/files/', 1)
            rules = git('show', f'{commit}:{package}/Makefile').stdout.decode()
            folders = re.findall(r'\$\(INSTALL_DIR\)\s+\$\(1\)/(\S+)', rules)
            places = [f'{to}/{file}' if to in folders else to for what, to in re.findall(
                r'\$\(INSTALL_\w+\)\s+\./files/(\S+)\s+\$\(1\)/(\S+)', rules) if what == file]
        for place in places:
            found.setdefault(place, []).append(name)
    return found


def foreign(rootfs, commit):
    """The start-up files that are not, byte for byte, those of the commit; the commit has to contain START_UP."""
    if git('merge-base', '--is-ancestor', START_UP, commit).returncode:
        return [f'a start-up that contains {START_UP}: {commit} does not']
    files = start_up_files(commit)
    out = [f'/{place} in {commit}' for place in (LIBRARY, FIRST_CHECK, BOOTSTRAP, CONCENTRATORD) if place not in files]
    for place, names in sorted(files.items()):
        path = Path(rootfs)/place
        if '-slot' in place and not path.exists() and not path.is_symlink():
            continue            # for boards with two radio cards; no Raspberry Pi image has it
        if path.is_symlink() or not path.is_file() or path.read_bytes() not in [git('show', f'{commit}:{n}').stdout for n in names]:
            out.append(f'/{place} as in {commit}')
        elif place.startswith('etc/init.d/') and not path.stat().st_mode & 0o100:
            out.append(f'/{place} as a program: it is not executable')
    return out


if __name__ == '__main__':
    lacking = missing(*sys.argv[1:4])
    print('\n'.join(f'missing: {item}' for item in lacking) or 'the image has the guards')
    sys.exit(bool(lacking))
