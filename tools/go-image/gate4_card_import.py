#!/usr/bin/env python3
"""Gate 4: a 0.9 card moves to a 1.0 card as the import design says, and every named fault is refused.

The rows are in import_rows.py. With --stand-in they run in a sandbox on this host, against the stand-in gateway of
import_gateway.py; that proves the checks and never the image, and such a run cannot end as passed. Without it each
row writes its own cards from the image and boots them in the emulator.

  gate4_card_import.py --image 1.0.img.gz --board pi5 --catalogue FILE --out NEW-FOLDER [--rows 4 12 'cut b']
"""
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
import dataclasses
import json
from pathlib import Path
import re
import secrets
import shutil
import sqlite3
import sys
import tarfile
import tempfile

import capture
import cloud_server
import gate3_outbound_and_link as gate3
import gate6_interrupted_command as gate6
import gatelib
from gatelib import BOARDS, Gate, NotJudged
import import_card
import import_cases as cases
import import_farm as farm
import import_gateway
import import_guards
import import_guest as guest
import import_host
import import_load
import import_rows
import import_startup  # noqa: F401  (registers its rows)
from import_rows import ADMIN, ROWS, VIEWER
from make_source_card import LAST_ROW

ORDER = ('4', '12', '11', 'catalogue', '16', '9', 'cut a', 'cut b', 'cut c', 'cut d', 'cut e', 'stopped', 'kmsg',
         'tailscale', '1', '3', '7', '8', '10', '13', '14', '15', '17', '18', '19', '20', '32', '33', '34', '35')
STARTUP = ('a1', 'a2', 'a5', 'a6', 'stop')               # BRIEF-2; these and the long ones only when asked for by name
LONG = ('duration', 'dashboard')
MAC_SUFFIX = {'pi5': '123456', 'pi4': '271104'}         # eth0 of the emulator boards
CHIP = '020000FFFE000001'                               # the EUI the emulator's SX1302 answers with
NGINX = f"""server {{
    listen 127.0.0.1:18080;
    access_log off;
    client_max_body_size 32m;
    location / {{ proxy_pass https://{cloud_server.ADDRESS}; proxy_ssl_verify off; proxy_read_timeout 120s; }}
}}
"""
# As gate3.give_network(), but before the network starts, so that the first boot is watched from its first frame.
ROUTE = f"""uci -q batch <<X
set network.osi_gate=route
set network.osi_gate.interface=lan
set network.osi_gate.target=0.0.0.0/0
set network.osi_gate.gateway=192.0.2.2
add_list network.lan.dns={capture.RESOLVER}
commit network
X
"""


def slug(name):
    return re.sub(r'[^a-z0-9]+', '-', name.lower()).strip('-')[:60]


class Source:
    """A used 0.9 card, read out: what its overlay held when the power went."""

    def __init__(self, upper, original, scratch):
        self.upper, self.original, self.scratch = upper, original, scratch

    def digest(self):
        files = [self.original] if self.original.is_file() else sorted(p for p in self.original.rglob('*') if p.is_file())
        return [(str(p), gatelib.sha256(p)) for p in files]

    def working_copy(self):
        """A copy that may be opened: SQLite changes a database it reads through its log."""
        folder = Path(tempfile.mkdtemp(dir=self.scratch))/'copy'
        shutil.copytree(self.upper, folder, symlinks=True)
        return folder


class Bench:
    LAST_ROW = LAST_ROW

    def __init__(self, gate, args):
        self.gate, self.args, self.image, self.chip = gate, args, args.image, CHIP
        self.scratch = gate.out/'scratch'
        self.scratch.mkdir()
        self.mac_suffix = MAC_SUFFIX[gate.board.name]
        self.people = {ADMIN: (secrets.token_urlsafe(18), 'admin'), VIEWER: (secrets.token_urlsafe(18), 'viewer')}
        self.names, self.breaks, self.host = set(), set(args.breaks), None
        self.old_image = args.image if args.stand_in else args.old_image

    def host_tool(self, old_rootfs, new_rootfs):
        """The host tool of --host-tool, with --host-edge or the stand-in check-copy."""
        edge = self.args.host_edge
        if not edge:
            edge = self.scratch/'stand-in-osi-edge'
            edge.write_text(f'#!/bin/sh\nshift\nexec {sys.executable} -B {import_host.HERE}/import_standin.py "$@"\n')
            edge.chmod(0o755)
            self.gate.deviation('STAND-IN: the host tool asks import_standin.py instead of osi-edge provision check-copy')
        self.gate.deviation('the class Host of the host tool is replaced: files instead of devices (import_host.py)')
        self.host = import_host.Tool(self.args.host_tool, old_rootfs, new_rootfs, edge)
        self.approved = self.host.approve(self.raw_image(), self.scratch/'host-tool')
        if self.approved:
            self.gate.deviation('STAND-IN: the image and the checker were approved in a private copy of the host tool')

    def raw_image(self):
        raw = self.scratch/'image.raw'
        if not raw.exists():
            import_card.expand_image(Path(self.image), raw)
        return raw

    def root_09(self, name, change=None):
        """The overlay of a running 0.9 gateway with the invented farm."""
        root = import_host.old_card(self.root(name), self.host.roots[0], farm, self.mac_suffix)
        if change:
            change(root)
        return root

    def host_cases(self, table):
        """The refusals only the host makes, by the real tool, each a second time without the check it is about."""
        good = self.root_09('good 0.9')
        # The tool reads the running card itself, so a log beside a database is no fault for it.
        table = [c for c in table if cases.HOST in c.programs and (cases.CHECK not in c.programs or c.code == cases.OK)
                 and not c.name.startswith('a write-ahead log')]

        def one(job):
            number, case = job
            root = cases.apply(case._replace(sealed=False), good, self.scratch/f'host-{number}')
            applications = case.arguments[1::2]
            status, said, report = self.host.stage(root, self.scratch/f'stage-{number}', applications)
            control = None
            if case.code != cases.OK:
                again = self.host.stage(root, self.scratch/f'stage-{number}-blind', applications, case.code)
                control = cases.judge(case, cases.HOST, *again[:2])[1]
            for folder in (root, self.scratch/f'stage-{number}', self.scratch/f'stage-{number}-blind'):
                if folder.exists():
                    import_gateway.discard(folder)
            return cases.Outcome(case, cases.HOST, *cases.judge(case, cases.HOST, status, said), root.name, report, control)
        with ThreadPoolExecutor(6) as pool:
            return list(pool.map(one, enumerate(table)))

    def new(self, name):
        """A folder name for a card that no other card of this run has."""
        name, number = slug(name), 1
        while (unique := f'{name}-{number}') in self.names:
            number += 1
        self.names.add(unique)
        return unique

    def need_catalogue(self):
        """Every real 0.9 card has the profile catalogue of ChirpStack 4.12.1, so no row runs without it."""
        wrong = farm.wrong_catalogue(self.args.catalogue)
        if wrong:
            raise NotJudged(f'the 0.9 card would lack its profile catalogue: {wrong}')
        self.gate.fact('profile catalogue of the 0.9 cards: SHA-256, templates, not EU868, Class C',
                       [gatelib.sha256(self.args.catalogue), *farm.templates(self.args.catalogue)])

    def root(self, name, change=None, *, sealed=True, people=True, **options):
        """A finished copy with one change."""
        root = farm.build(self.scratch/f'root-{self.new(name)}', **{
            'gateway': self.chip, 'mac_suffix': self.mac_suffix, 'catalogue': self.args.catalogue} | options)
        if people:
            self.add_people(root, options.get('linked', True))
            farm.seal(root)
        if change:
            change(root)
            if sealed:
                farm.seal(root)
        return root

    def add_people(self, root, linked):
        """Give the admin a login that works offline, and add a person who is no admin."""
        def local(password):
            return cloud_server.bcrypt(password, '$2b$10$' + secrets.token_hex(11))
        admin, viewer = self.people[ADMIN][0], self.people[VIEWER][0]
        with closing(sqlite3.connect(root/farm.FARM)) as db, db:
            if linked:
                db.execute('UPDATE users SET server_offline_verifier=?,server_offline_verifier_version=2 WHERE username=?',
                           (cloud_server.offline_verifier(admin, farm.INSTALLATION), ADMIN))
            # Also for a linked farm: some rows unlink it later, and then the local password counts.
            db.execute('UPDATE users SET password_hash=? WHERE username=?', (local(admin), ADMIN))
            db.execute("INSERT INTO users(username,password_hash,created_at,updated_at,user_uuid,role,auth_mode) "
                       "SELECT ?,?,created_at,updated_at,?,'viewer','local' FROM users WHERE username=?",
                       (VIEWER, local(viewer), farm.uid(103), ADMIN))

    def to_cloud(self, root, cloud):
        """Let a linked farm know the test server instead of the invalid one it was linked to."""
        if farm.link_to(root, gate6.LOOPBACK_URL, cloud.token):
            farm.change_uci(root, 'osi-server', 'osi_server', 'allow_private_target', '1')
            farm.change_uci(root, 'osi-server', 'osi_server', 'mqtt_broker_url', f'mqtts://{guest.BROKER}')
        if (root/farm.MANIFEST).is_file():
            farm.seal(root)

    @contextmanager
    def cloud(self):
        with gate6.CutServer(self.scratch/self.new('server')) as server:
            try:
                yield server
            finally:
                server.release()

    def link(self, vm, cloud):
        import_rows.signed_in(self, vm)
        status, answer = gatelib.http(vm, 'link', 'POST', '/api/account-link', {
            'serverUrl': gate6.LOOPBACK_URL, 'action': 'login', 'username': cloud.username, 'password': cloud.password},
            auth=True)
        if status != 200:
            raise NotJudged(f'the gateway does not link to the test server: HTTP {status} {answer[:200]}')

    def has_file(self, name):
        """Whether the image has a file."""
        return any((Path(folder)/name).is_file() for folder in self.image_files if folder)

    def image_text(self, name):
        return next((Path(folder)/name).read_text() for folder in self.image_files if folder and (Path(folder)/name).is_file())

    def use_logger(self, root):
        name = 'etc/uci-defaults/00_osi_import_check'
        script = (self.image_root/name).read_text() if (self.image_root/name).is_file() else ''
        changed = re.sub(r'>>?\s*"?/dev/kmsg"?', '| logger -t osi-import', script)
        if changed == script:
            raise NotJudged('the image has no first check that writes to /dev/kmsg')
        farm.write(root/name, changed, 0o755)

    def settle_old(self, vm):
        if not gatelib.poll(lambda: guest.look(vm).values['done'] == '1', guest.BOOT_SECONDS, self.STEP):
            raise NotJudged('the 0.9 card does not finish its start')


class StandIn(Bench):
    """Every card is a folder and every gateway a sandbox on this host."""

    stand_in, STEP, clock_steps, real_service = True, 1, True, False
    POLL_SECONDS = 4        # the stand-in for osi-edge asks its server every second
    QUIET, CROSS, LEAD, AIR_SECONDS, CLOUD_SECONDS, WINDOW, JOIN_WINDOW = 2, 12, '55', 4, 20, 6, 8
    COMMIT_SECONDS, LOG_SECONDS, TRIES = 0, 0, 15
    BLOCK_SECONDS, RESPAWN_SECONDS, SILENT_SECONDS, BEACON_SECONDS, STOPPED_SECONDS = 15, 8, 15, 30, 20
    GPS_SECONDS = 0
    SHORT_LIMIT, FLAG_SECONDS, STOP_GRACE = 0, 60, 12

    def __init__(self, gate, args):
        super().__init__(gate, args)
        gate.deviation('STAND-IN: no image was booted; ' + ' '.join(import_gateway.__doc__.split('\n\n')[1].split()))
        for name in args.breaks:
            gate.deviation(f'broken on purpose: {name}')
        self.new_root = self.image_root = args.start_root or args.rootfs
        if args.start_root:
            gate.deviation(f'STAND-IN: the start-up and init scripts are those of {args.start_root.name}, under the '
                           'procd, ubusd and rpcd of the 0.9 image; the order of the boot is a stand-in')
        self.new_layer = import_gateway.parts(self.scratch/'layer', args.rootfs, args.osi_edge, args.chirpstack, args.files,
                                              mac=self.mac() if args.start_root else None, service=args.edge_service)
        if args.edge_service:
            self.POLL_SECONDS, self.CLOUD_SECONDS = Emulator.POLL_SECONDS, 150
            self.real_service, self.clock_steps = True, False        # the real program reads the clock of this host, which nobody may step
            gate.deviation('the osi-edge that runs as a service is the program ' + gatelib.sha256(args.edge_service)[:16])
        self.image_files = (args.files,)
        self.old_layer = import_gateway.parts(self.scratch/'layer-0.9', args.rootfs, args.osi_edge, None)
        if args.host_tool:
            self.host_tool(args.rootfs, args.host_rootfs or args.rootfs)

    @contextmanager
    def guest(self, name, root, *, old=False, cloud=None, uplink=True, early=False, first=False, overlay=True,
              word=True, empty=False, storage=None):
        if cloud is not None:
            self.to_cloud(root, cloud)
        folder = self.scratch/self.new(f'guest {name}')
        folder.mkdir()
        card = import_gateway.make_card(folder/'card', root, word=word and not old, overlay=overlay and not empty)
        layers = (self.args.rootfs, self.old_layer) if old else (self.new_root, self.new_layer)
        vm = import_gateway.Gateway(folder/'work', card, layers, self.args.breaks, self.chip, self.mac(), self.people, cloud, old=old, online=uplink)
        try:
            vm.start()
            if not early:
                guest.sample(vm)
            yield vm
        finally:
            vm.stop(cut=True)
            import_gateway.discard(folder)

    def mac(self):
        return '52:54:00:' + ':'.join(re.findall('..', self.mac_suffix))

    def connect(self, vm, cloud):
        vm.online = True

    def run_cases(self, table):
        good = farm.build(self.scratch/self.new('good'), catalogue=self.args.catalogue)
        out = []
        for program, command, image in ((cases.CHECK, (str(self.args.osi_edge), 'provision'), self.new_layer),
                                        (cases.HOST, cases.STAND_IN, None)):
            chosen = [c._replace(programs=(program,)) for c in table if program in c.programs]
            if program == cases.HOST and self.host:
                out += self.host_cases(table)
            elif chosen:
                out += cases.run(chosen, good, self.scratch, command, image=image)
        return out

    def need_start_up(self):
        if not self.args.start_root:
            raise NotJudged('this row is about the real start-up scripts and needs --start-root')

    def old_card(self, name, source):
        """The card a source came from: here one is made, with the open log on it."""
        return import_card.write_card(self.old_image, source.upper, self.scratch/f'old-card-{slug(name)}.img', word=False,
                                      size=import_card.GIB)

    def sources(self):
        root = farm.build(self.scratch/self.new('used'), gateway=self.chip, catalogue=self.args.catalogue)
        if self.host:
            import_host.old_card(root, self.args.rootfs, farm, self.mac_suffix)
        # A copy taken while the database is open is what a power cut leaves: the last row is in the log only.
        with closing(sqlite3.connect(root/farm.FARM)) as db:
            db.execute('PRAGMA journal_mode=WAL')
            db.execute('INSERT INTO device_data(deveui,recorded_at,bat_v) VALUES(?,?,3.21)', (farm.SENSOR, LAST_ROW))
            db.commit()
            upper = self.scratch/self.new('upper')
            shutil.copytree(root, upper)
        (upper/(farm.FARM + '-shm')).unlink()
        yield 'open log', Source(upper, upper, self.scratch)

    def overlays(self):
        return []

    def storage_limits(self):
        self.gate.fact('storage limit', 'none: the sandbox works on a folder of this host')
        return {'storage of this host': None}

    def rc_links(self):
        return sorted(p.name for p in (self.args.rootfs/'etc/rc.d').iterdir())

    @staticmethod
    def give_network(vm):
        pass

    @staticmethod
    def traffic(vm):
        log = vm.air/'traffic'
        return log.read_text().splitlines() if log.exists() else []

    def use_logger(self, root):
        if self.args.start_root:
            return super().use_logger(root)
        farm.write(root/'etc/osi-gate-logger', b'')


class Emulator(Bench):
    """Every card is written from the image and booted in the emulator."""

    stand_in, STEP, clock_steps, real_service = False, 5, True, True
    POLL_SECONDS = 75       # osi-edge polls every 30 s and sends its heartbeat every 60 s (sync_jobs.go)
    QUIET, CROSS, LEAD, AIR_SECONDS, CLOUD_SECONDS, WINDOW, JOIN_WINDOW = 20, 90, '30', 30, 420, 45, 40
    COMMIT_SECONDS, LOG_SECONDS, TRIES = 10, 60, 5      # ext4 commits every 5 s; the kernel writes back within 30 s
    BLOCK_SECONDS, RESPAWN_SECONDS, SILENT_SECONDS, BEACON_SECONDS, STOPPED_SECONDS = 300, 15, 600, 420, 60
    GPS_SECONDS = 60
    SHORT_LIMIT, FLAG_SECONDS, STOP_GRACE = 1, 480, 30  # "near ten minutes" is a question for the CTO

    def __init__(self, gate, args):
        super().__init__(gate, args)
        gate.deviation('STAND-IN: the cards are written by import_card.py, not by scripts/card-import')
        self.lacking = None         # import_guards.missing(), asked once
        # One private copy of the image: what is checked here is what every card is written from.
        self.image = self.raw_image()
        if gatelib.sha256(args.image) != gate.digest:
            raise NotJudged('the image changed while it was copied')
        self.rootfs = import_card.unpack_root(self.image, self.scratch/'rootfs')
        self.image_files, self.image_root = (self.rootfs,), self.rootfs
        if args.host_tool and args.old_image:
            self.host_tool(import_card.unpack_root(args.old_image, self.scratch/'rootfs-0.9'), self.rootfs)
        if 'EU868' not in gate.board.radio_regions:
            gate.fact('radio model', 'runs ' + ', '.join(gate.board.radio_regions) + ' only; rows with an EU868 radio are not judged')

    @contextmanager
    def guest(self, name, root, *, old=False, cloud=None, uplink=True, early=False, first=False, overlay=True,
              word=True, empty=False, written=None, storage=None):
        if not old:
            self.need_guards()
        image = self.args.old_image if old else self.image
        if image is None:
            raise NotJudged('this row needs --old-image, the 0.9 factory image')
        if cloud is not None:
            self.to_cloud(root, cloud)
            farm.write(root/'etc/nginx/conf.d/osi-gate-cloud.conf', NGINX, 0o644)
            farm.write(root/'etc/uci-defaults/99_zz_osi_gate_net', ROUTE, 0o755)
            farm.change_uci(root, 'osi-server', 'osi_server', 'allow_private_target', '1')
            self.gate.allow('test bench', 'a first-boot script sets a default route and a resolver, which the emulator does not offer')
            if (root/farm.MANIFEST).is_file():
                farm.seal(root)
        card = written or self.scratch/f'{self.new("card " + name)}.img'
        if written is None:
            if empty:
                root = self.scratch/self.new('empty')
                root.mkdir()
            import_card.write_card(image, root, card, word=word and not old, overlay=overlay)
        vm = None
        try:
            kind = gate6.capturing(self.gate.board.guest())
            vm = gatelib.start_guest(_WithImage(self.gate, card), self.args,
                                     import_load.slow_guest(kind, storage) if storage else kind, work=self.new(f'guest {name}'))
            if cloud is not None and uplink:
                vm.reach(cloud.port)
            if first:
                gatelib.first_boot(vm)
            else:
                vm.start()
            if not early:
                guest.sample(vm)
            yield vm
        finally:
            if vm is not None:
                vm.stop(cut=True)
                gatelib.stop_guest(vm)
            if written is None:
                card.unlink(missing_ok=True)

    def need_guards(self):
        """No imported card is written or booted for an image that is not proven to obey the two holds: such a card
        would start the radio and the cloud with a copied farm. main() asks before the first row, guest() again. No
        option goes around it."""
        if self.lacking is None:
            self.lacking = import_guards.missing(self.rootfs, self.args.start_up, self.args.edge_sha256)
            self.gate.fact('guards the image lacks or does not prove', self.lacking)
        if self.lacking:
            raise NotJudged('no card was written and nothing was booted; missing: ' + '; '.join(self.lacking))

    need_start_up = need_guards

    def connect(self, vm, cloud):
        vm.send(b'sync && reboot\n')
        vm.wait_for_reboot()
        vm.stop()
        vm.require_restart()
        vm.reach(cloud.port)
        vm.start()
        guest.sample(vm)

    def run_cases(self, table):
        good = farm.build(self.scratch/self.new('good'), catalogue=self.args.catalogue)
        chosen = [c._replace(programs=(cases.CHECK,)) for c in table if cases.CHECK in c.programs]
        host = self.host_cases(table) if self.host else []
        command = ('qemu-aarch64-static', '-L', str(self.rootfs), str(self.rootfs/'usr/bin/osi-edge'), 'provision')
        return cases.run(chosen, good, self.scratch, command, image=self.rootfs) + host

    def old_card(self, name, source):
        return source.original if name == 'ext4' else None

    def sources(self):
        if not self.args.source:
            raise NotJudged('no used 0.9 card was given (--source, made by make_source_card.py)')
        for folder in self.args.source:
            card = json.loads((folder/'card.json').read_text())
            if gatelib.sha256(folder/'card.img') != card['card_sha256']:
                raise NotJudged(f'{folder}: the card is not the one that was made')
            upper = self.scratch/self.new('upper')
            with tarfile.open(folder/'upper.tar') as tar:
                tar.extractall(upper, [m for m in tar if m.isfile() or m.isdir() or m.issym()], filter='tar')
            yield card['filesystem'], Source(upper, folder/'card.img', self.scratch)

    def overlays(self):
        """The overlay after the first and second boot: written by us, and made by the gateway on a blank card."""
        kept = {}
        for kind, options in (('written', {}), ('own', dict(overlay=False, word=False, first=True))):
            with self.guest(f'overlay {kind}', self.root('overlay'), **options) as vm:
                for number in (1, 2):
                    self.settle_old(vm)
                    vm.poweroff()
                    kept[kind, number] = self.scratch/f'overlay-{kind}-{number}.img'
                    import_card.run('cp', '--sparse=always', vm.work/'sd.img', kept[kind, number])
                    if number == 1:
                        vm.start()
        return [(f'boot {n}', kept['written', n], kept['own', n]) for n in (1, 2)]

    def storage_limits(self):
        """Without a limit and as a slow card; the limits are measured with this emulator first."""
        qemu = self.args.qemu or self.gate.board.qemu
        found = {name: import_load.measured(qemu, limits) for name, limits in (('none', {}), ('slow', import_load.SLOW_CARD))}
        self.gate.fact('storage of the emulator, measured per second', found)
        for name, limit in import_load.SLOW_CARD.items():
            self.gate.check(f'the slow card keeps {name} = {limit}', 0.8 * limit < found['slow'][name] < 1.2 * limit,
                            round(found['slow'][name]))
        return {'storage without a limit': {}, 'slow card': import_load.SLOW_CARD}

    def rc_links(self):
        return sorted(p.name for p in (self.rootfs/'etc/rc.d').iterdir())

    def give_network(self, vm):
        gate3.give_network(self.gate, vm)

    def traffic(self, vm):
        """What the guest tried to send in this boot that belongs to Tailscale: its names and its port mapping."""
        seen = capture.sent(vm.net_capture(), set())
        return sorted(text for kind in seen.values() for text in kind if re.search(r'tailscale|\b5351\b|\b1900\b', text))


class _WithImage:
    """What gatelib.start_guest() reads from a gate, with a written card in place of the image."""

    def __init__(self, gate, card):
        self.gate, self.image = gate, card

    def __getattr__(self, name):
        return getattr(self.gate, name)


def run_rows(gate, bench, rows):
    """Each row by itself: one that cannot be judged does not end the others. {row: result}"""
    results = {}
    for name in rows:
        checks, unjudged = len(gate.checks), len(gate.unjudged)
        print(f'--- row {name}', flush=True)
        try:
            ROWS[name](bench)
        except NotJudged as error:
            gate.cannot_judge(f'row {name}', error)
        except Exception as error:      # a broken harness must not read as a broken image
            gate.cannot_judge(f'row {name}', f'{type(error).__name__}: {error}')
        mine = gate.checks[checks:]
        for item in mine + gate.unjudged[unjudged:]:
            item['name'] = f'row {name}: ' + item['name'].removeprefix(f'row {name}').removeprefix(': ')
        results[name] = ('failed' if any(not c['ok'] for c in mine) else
                         'not judged' if len(gate.unjudged) > unjudged or not mine else 'passed')
        gate.facts['rows'] = results
        (gate.out/'rows.json').write_text(json.dumps(results, indent=1) + '\n')
    return results


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--rows', nargs='+', choices=ORDER + STARTUP + LONG, default=ORDER, metavar='ROW',
                   help='default: all but ' + ', '.join(STARTUP + LONG))
    p.add_argument('--region', choices=('EU868', 'US915'), help='what the radio model of --qemu can run')
    p.add_argument('--source', type=Path, nargs='+', help='folders of make_source_card.py, for row 1')
    p.add_argument('--catalogue', type=Path, help='a ChirpStack 4.12.1 database with the profile catalogue every real 0.9 card '
                   'has (make_catalogue.py); without it nothing is judged')
    p.add_argument('--old-image', type=Path, help='the 0.9 factory image, for rows 33 to 35')
    p.add_argument('--rootfs', type=Path, help='with --stand-in: the unpacked root of 0.9')
    p.add_argument('--start-up', metavar='COMMIT',
                   help='the commit the image was built from: the image has to carry its start-up files, byte for byte')
    p.add_argument('--edge-sha256', metavar='SHA256',
                   help='the accepted osi-edge release that has to be in the image; without it nothing is written or booted')
    p.add_argument('--stand-in', action='store_true', help='test the checks in a sandbox; boots nothing')
    p.add_argument('--osi-edge', type=Path, help='with --stand-in: an osi-edge for this host')
    p.add_argument('--chirpstack', type=Path, help='with --stand-in: ChirpStack 4.20.2 for this host')
    p.add_argument('--host-tool', type=Path, help='folder of the real scripts/card-import, for rows 1, 7, 8 and cut a')
    p.add_argument('--host-rootfs', type=Path, help='with --stand-in: a root with the start-up guards, for the host tool')
    p.add_argument('--start-root', type=Path, help='with --stand-in: a root whose real start-up scripts run instead of stand-ins')
    p.add_argument('--host-edge', type=Path, help='an osi-edge for this host that knows OSI_EDGE_DATA_ROOT; else a stand-in')
    p.add_argument('--edge-service', type=Path, help='with --start-root: an osi-edge that knows the held state, run as the service')
    p.add_argument('--files', type=Path, help='with --stand-in: scripts of the image to run as they are (99_tailscale_init)')
    p.add_argument('--break', dest='breaks', nargs='+', default=[], help='with --stand-in: behaviours to switch wrong')
    p.add_argument('--keep', action='store_true', help='keep the scratch folder')
    a = p.parse_args(argv)
    if a.stand_in and not (a.rootfs and a.osi_edge and a.chirpstack):
        p.error('--stand-in needs --rootfs, --osi-edge and --chirpstack')
    if (a.breaks or a.rootfs) and not a.stand_in:
        p.error('--break and --rootfs need --stand-in')
    board = BOARDS[a.board]
    if a.region:
        board = dataclasses.replace(board, radio_regions=(a.region,))

    def body(gate):
        scratch = gate.out/'scratch'
        try:
            bench = (StandIn if a.stand_in else Emulator)(gate, a)
            bench.need_catalogue()
            if not a.stand_in:
                bench.need_guards()         # before any row: some write cards without booting them
            run_rows(gate, bench, a.rows)
        finally:
            (scratch/'image.raw').unlink(missing_ok=True)
            if not a.keep:
                import_gateway.discard(scratch)
    return Gate('4 card import', board, a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
