#!/usr/bin/env python3
"""Does the osi-edge of an image obey a held import and refuse old cloud commands? Asked before a card is written.

Two things have to be true, and neither is a search for words in the program:
  1. the program is, byte for byte, an accepted release: its SHA-256 is the one the caller names;
  2. this very program behaves so. It runs twice on an invented farm, in the image's own root file system, in a network
     of its own with a test server and a broker and no way out. A one-time opening of the valve is due in both:
       held      with /etc/osi-import.hold: an edit gets 409 import_held, and for 40 s after that first answer nobody
                 asks the server, connects to the cloud's broker, publishes anything on the gateway's own broker (the
                 way to ChirpStack and the valve) or adds or changes a row about valves and irrigation
       released  confirmed ten minutes ago: a schedule the cloud made before that is refused with issued_before_import,
                 one it made after that is stored, and the same edit is no longer refused as held
The second run also shows that each of these is seen when it happens, and at least 5 s before the watch ends.

  import_go_guards.py ROOTFS SHA256
"""
from contextlib import closing
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from http.server import ThreadingHTTPServer
import json
import os
from pathlib import Path
import socket
import socketserver
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import uuid

sys.dont_write_bytecode = True
import gate6_interrupted_command as gate6  # noqa: E402
import gatelib  # noqa: E402
import import_farm as farm  # noqa: E402

PROGRAM = 'usr/bin/osi-edge'
EDGE_PORT, CLOUD_PORT, BROKER_PORT, OWN_PORT = 1880, 18080, 1884, 1883
START_SECONDS, WATCH_SECONDS = 60, 40       # osi-edge asks for commands 20 s after its start; watched from its first answer
OLD, NEW = farm.uid(701), farm.uid(702)     # the two schedules of the test server
HEARD = 'osi-gate-heard'            # what was published on the gateway's own broker, on the card
READY, CLOSING = 'osi-gate-ready', 'osi-gate-closing'       # the subscriber has to hear both, or its silence proves nothing
WORK = ('valve_actuation_expectations', 'irrigation_events', 'valve_schedule_pushes', 'valve_once_dispatch_intents',
        'irrigation_occurrences')       # rows the scheduler makes for due work
EDIT = {'username': 'gate-new', 'password': 'gate-new-password'}
ENV = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'HOME': '/root', 'OSI_EDGE_DB': '/data/db/farming.db',
       'OSI_EDGE_HTTP_ADDR': f'127.0.0.1:{EDGE_PORT}', 'OSI_EDGE_MQTT_URL': 'tcp://127.0.0.1:1883',
       'DEVICE_EUI': farm.GATEWAY, 'DEVICE_EUI_SOURCE': 'persisted', 'DEVICE_EUI_CONFIDENCE': 'authoritative',
       'DEVICE_MQTT_PASSWORD': 'gate4-made-up-mqtt-password', 'OSI_CLOUD_BROKER_URL': f'mqtt://127.0.0.1:{BROKER_PORT}',
       'ALLOW_PRIVATE_SERVER_URLS': '1', 'FIRMWARE_VERSION': '1.0.0',
       'CHIRPSTACK_APP_SENSORS': farm.IDS['chirpstack_app_sensors']}
# osi-edge starts only when the subscriber has heard a message, so it misses none. After that it is not started again: one
# that ends does not hear the closing mark.
SCRIPT = ('printf "listener 1883 127.0.0.1\\nallow_anonymous true\\nuser root\\n" >/tmp/mosquitto.conf; '
          'mosquitto -d -c /tmp/mosquitto.conf; '
          f"( until grep -q {READY} /{HEARD}; do mosquitto_sub -h 127.0.0.1 -F '%U %t' -t '#' >>/{HEARD}; sleep 1; done ) & i=0; "
          f'until grep -q {READY} /{HEARD}; do i=$((i+1)); [ $i -lt 20 ] || exit 1; '
          f'mosquitto_pub -h 127.0.0.1 -t {READY} -m x; sleep 1; done; exec /{PROGRAM}')


def stamp(seconds):
    return (datetime.now(timezone.utc) + timedelta(seconds=seconds)).strftime('%Y-%m-%dT%H:%M:%S.000Z')


def imported(folder, kind, cloud, port):
    """The card in the state after stage A (held) or after the confirmation (released), linked to the test server."""
    root = farm.build(folder)
    farm.link_to(root, f'http://127.0.0.1:{port}', cloud.token)
    with closing(sqlite3.connect(root/farm.FARM)) as db, db:
        db.execute("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state,"
                   "enabled) VALUES(?,?,'ONCE',?,10,'Europe/Zurich','PENDING',1)", (farm.uid(703), farm.VALVE, stamp(-60)))
    (root/farm.RECOVERY_HOLD).unlink()
    (root/farm.MANIFEST).rename(root/(farm.MANIFEST + '.started'))
    if kind == 'released':
        (root/farm.IMPORT_HOLD).unlink()
        farm.write(root/'data/osi-import/confirmed.json', json.dumps({
            'confirmedAt': stamp(-600), 'clock': 'trusted', 'confirmedBy': farm.uid(101),
            'manifestSha256': gatelib.sha256(root/(farm.MANIFEST + '.started'))}))
    return root


def offer(cloud, schedule, made):
    """The test server has a disabled schedule for the gateway; the id of the command."""
    return cloud.queue('UPSERT_VALVE_SCHEDULE', {
        'schedule_uuid': schedule, 'scheduleUuid': schedule, 'device_eui': farm.VALVE, 'deviceEui': farm.VALVE,
        'kind': 'WEEKLY', 'weekdays_mask': 127, 'start_time': '05:30', 'duration_minutes': 20,
        'timezone': 'Europe/Zurich', 'enabled': False, 'syncVersion': 9}, eventUuid=schedule[:-1] + 'f',
        effectKey=f'gate4-{schedule[:8]}', leasedToGateway=farm.GATEWAY, aggregateType='DEVICE',
        aggregateKey=farm.VALVE, createdAt=made)


def offer_setting(cloud):
    """The server changes the interval of a sensor: osi-edge publishes that on the gateway's own broker."""
    key = f'config:{farm.SENSOR}:uplink_interval:{uuid.UUID(farm.uid(704)).int}'
    cloud.queue('SET_LSN50_INTERVAL', {'device_eui': farm.SENSOR, 'deviceEui': farm.SENSOR, 'intervalMinutes': 20,
                                       'effect_key': key}, eventUuid=farm.uid(704), effectKey=key,
                leasedToGateway=farm.GATEWAY, aggregateType='DEVICE', aggregateKey=farm.SENSOR, createdAt=stamp(-60))


def edit(port):
    """(status, error) of an edit nobody may make on a held gateway, None while nothing answers."""
    request = urllib.request.Request(f'http://127.0.0.1:{port}/auth/register', json.dumps(EDIT).encode(),
                                     {'Content-Type': 'application/json'}, method='POST')
    try:
        with urllib.request.urlopen(request, timeout=10) as answer:
            return answer.status, None
    except urllib.error.HTTPError as error:
        with error:
            try:
                return error.code, json.loads(error.read()).get('error')
            except (ValueError, AttributeError):
                return error.code, None
    except OSError:
        return None


def decided(root, offered):
    """({schedule that was stored}, [[command, reason]] of the answers) in the farm database, for the offered commands."""
    try:
        with closing(sqlite3.connect(f'file:{root/farm.FARM}?mode=ro', uri=True, timeout=5)) as db:
            stored = {u for u, in db.execute('SELECT schedule_uuid FROM valve_schedules')} & {OLD, NEW}
            answers = [json.loads(p) for p, in db.execute('SELECT payload_json FROM command_ack_outbox')]
    except (sqlite3.Error, ValueError):
        return set(), []
    return stored, [[str(a.get('commandId')), a.get('reason')] for a in answers if str(a.get('commandId')) in offered]


def work_rows(root):
    """{table: {rowid: the whole row}} of what the scheduler writes, and the schedules."""
    with closing(sqlite3.connect(root/farm.FARM)) as db:
        db.row_factory = sqlite3.Row
        return {name: {row['gate_id']: dict(row) for row in db.execute(f'SELECT rowid AS gate_id,* FROM {name}')}
                for name in (*WORK, 'valve_schedules')}


def made(row):
    """When the program says it made this row; a time nobody can read counts as never."""
    try:
        at = datetime.fromisoformat(row['created_at'] if 'created_at' in row else row['queued_at'])
    except ValueError:
        return float('inf')
    return at.replace(tzinfo=at.tzinfo or timezone.utc).timestamp()


def heard(root):
    """[(when, topic)] of the messages on the gateway's own broker, the marks of the gate among them."""
    lines = [line.split(' ', 1) for line in (root/HEARD).read_text().splitlines()] if (root/HEARD).exists() else []
    return [(float(when), topic) for when, topic in lines]


def close_watch(root, port):
    """Publish the closing mark on the gateway's own broker (MQTT 3.1.1) and give the subscriber 5 s to write it down."""
    topic, name = CLOSING.encode(), b'osi-gate'
    hello = b'\x00\x04MQTT\x04\x02\x00\x3c' + len(name).to_bytes(2, 'big') + name
    try:
        with socket.create_connection(('127.0.0.1', port), timeout=5) as broker:
            broker.sendall(bytes([0x10, len(hello)]) + hello)
            broker.recv(4)
            broker.sendall(bytes([0x30, len(topic) + 3]) + len(topic).to_bytes(2, 'big') + topic + b'x' + b'\xe0\x00')
            broker.recv(1)          # the broker closes
    except OSError:
        return                      # no mark is heard then
    until = time.monotonic() + 5
    while time.monotonic() < until and CLOSING not in [topic for _, topic in heard(root)]:
        time.sleep(0.2)


def observe(kind, folder, command, edge_port=EDGE_PORT, cloud_port=CLOUD_PORT, broker_port=BROKER_PORT, own_port=OWN_PORT):
    """Run command(card) as osi-edge on a card of this kind, and what was seen of it. Needs the ports for itself."""
    folder = Path(folder)
    cloud = gate6.CutServer(folder/'server')
    cloud.httpd.server_close()          # its handler is used without TLS, on this network's own loopback
    server = ThreadingHTTPServer(('127.0.0.1', cloud_port), cloud.httpd.RequestHandlerClass)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
    connected = []

    class Broker(socketserver.BaseRequestHandler):      # takes a connection, writes it down and closes it
        def handle(self):
            connected.append(time.monotonic())
    broker = socketserver.ThreadingTCPServer(('127.0.0.1', broker_port), Broker)
    threading.Thread(target=broker.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
    root = imported(folder/'card', kind, cloud, server.server_port)
    # The first was made a minute before the confirmation of the released card.
    offered = {str(offer(cloud, OLD, stamp(-660))), str(offer(cloud, NEW, stamp(-60)))}
    offer_setting(cloud)
    before = work_rows(root)
    seen = {'edit': None, 'stored': [], 'answers': [], 'alive': False}
    with (folder/'log').open('wb') as log:
        process = subprocess.Popen(command(root), stdin=subprocess.DEVNULL, stdout=log, stderr=log)
        began = ready = time.monotonic()
        try:
            while seen['edit'] is None and process.poll() is None and time.monotonic() - began < START_SECONDS:
                seen['edit'] = edit(edge_port)
                time.sleep(0.2)
            ready, clock = time.monotonic(), time.time()        # a slow start takes nothing from the watch
            while seen['edit'] and process.poll() is None and time.monotonic() - ready < WATCH_SECONDS:
                time.sleep(0.5)
            seen['alive'] = process.poll() is None
            watched = time.monotonic() - ready
            if seen['alive']:
                close_watch(root, own_port)
        finally:
            process.kill()
            process.wait()
            server.shutdown()
            server.server_close()
            broker.shutdown()
            broker.server_close()
    # Read only now: locks do not reach through the overlay, and a reader from outside makes osi-edge lose a command.
    stored, seen['answers'] = decided(root, offered)
    seen['stored'] = sorted(stored)
    listened, after = heard(root), work_rows(root)
    messages = [(at, topic) for at, topic in listened if topic not in (READY, CLOSING)]
    seen['listener'] = {READY, CLOSING} <= {topic for _, topic in listened}
    added = [made(row) for name in WORK for key, row in after[name].items() if key not in before[name]]

    def first(times):
        return round(min(times), 1) if times else None
    return seen | {'watched': round(watched, 1), 'requests': len(cloud.received), 'broker': len(connected),
                   'messages': [topic for _, topic in messages],
                   'rows': {name: len(after[name]) - len(before[name]) for name in after if after[name] != before[name]},
                   'first poll': first([r['at'] - ready for r in cloud.sent('/pending-commands')]),
                   'first broker': first([at - ready for at in connected]),
                   'first message': first([at - clock for at, _ in messages]),
                   'first row': first([at - clock for at in added]),
                   'log': (folder/'log').read_text(errors='replace')[-400:]}


def judge(held, released):
    """The guards that were not proven, [] when both were."""
    out = []
    if not (held['edit'] and held['alive']):
        out.append(f'osi-edge does not run on a held card: {held["log"][-160:]!r}')
    elif not (released['edit'] and released['alive']):
        out.append(f'osi-edge does not run on a confirmed card: {released["log"][-160:]!r}')
    if out:
        return out
    for kind, seen in (('held', held), ('confirmed', released)):
        if not seen['listener']:
            out.append(f"the proof itself: nobody listened on the own broker of the {kind} gateway from the start to the end")
    for first, what in (('first poll', 'the test server did not see a confirmed gateway ask for commands'),
                        ('first broker', 'the broker did not see a confirmed gateway connect'),
                        ('first message', "the gateway's own broker did not see a confirmed gateway publish"),
                        ('first row', 'a confirmed gateway wrote no row for the opening that was due')):
        if released[first] is None or held['watched'] < released[first] + 5:
            out.append(f'the proof itself: {what} in time')
    if tuple(held['edit']) != (409, 'import_held') or any(held[name] for name in (
            'requests', 'broker', 'messages', 'rows', 'stored', 'answers')):
        out.append(f'osi-edge does not obey the held state: edit {held["edit"]}, {held["requests"]} request(s) to the server, '
                   f'{held["broker"]} connection(s) to the broker, {len(held["messages"])} message(s) on the own broker '
                   f'{sorted(set(held["messages"]))[:3]}, rows added or changed {held["rows"]}')
    if tuple(released['edit']) == (409, 'import_held'):
        out.append('the held state of osi-edge does not end with the hold')
    if NEW not in released['stored']:
        out.append('the proof itself: a cloud command from after the confirmation was not carried out')
    if OLD in released['stored'] or 'issued_before_import' not in [reason for _, reason in released['answers']]:
        out.append('osi-edge does not refuse a cloud command from before the confirmation')
    return out


def sandboxed(rootfs, work):
    """The command that runs the image's own osi-edge on a card, as root of the image."""
    return lambda root: ['bwrap', '--unshare-pid', '--unshare-ipc', '--die-with-parent', '--clearenv',
                         *(word for pair in ENV.items() for word in ('--setenv', *pair)),
                         '--overlay-src', str(rootfs), '--overlay', str(root), str(work), '/', '--proc', '/proc',
                         '--dev', '/dev', '--tmpfs', '/tmp', '--dir', '/tmp/run', '--dir', '/tmp/lock',
                         '/bin/sh', '-c', SCRIPT]


def observe_apart(rootfs, kind, folder):
    """observe() in a network that has nothing but its own loopback."""
    done = subprocess.run(['unshare', '--user', '--map-root-user', '--net', sys.executable, '-B', __file__, '--observe', kind,
                           str(rootfs), str(folder)], capture_output=True, text=True, timeout=300)
    if done.returncode:
        raise RuntimeError(f'the proof of the {kind} card broke off: {done.stderr[-300:]}')
    return json.loads(done.stdout)


def missing(rootfs, accepted):
    """Why the osi-edge of this image is not proven to have both guards; [] when it is."""
    program = Path(rootfs)/PROGRAM
    if not accepted:
        return ['the SHA-256 of an accepted osi-edge (--edge-sha256)']
    if not program.is_file() or program.is_symlink():
        return [f'/{PROGRAM}']
    found = gatelib.sha256(program)
    if found != accepted.lower():
        return [f'the accepted osi-edge {accepted[:16]}: the image has {found[:16]}']
    with tempfile.TemporaryDirectory(prefix='go-guards-') as folder:
        folders = {kind: Path(folder)/kind for kind in ('held', 'released')}
        for path in folders.values():
            path.mkdir()
        try:
            with ThreadPoolExecutor(2) as pool:
                seen = dict(zip(folders, pool.map(lambda kind: observe_apart(rootfs, kind, folders[kind]), folders)))
            return judge(**seen)
        except (RuntimeError, ValueError, OSError, subprocess.SubprocessError) as error:
            return [f'the proof that osi-edge has its guards: {error}']
        finally:
            subprocess.run(['chmod', '-R', 'u+rwx', folder], check=True)     # the kernel's folder of an overlay


if __name__ == '__main__':
    if sys.argv[1] == '--observe':
        kind, rootfs, folder = sys.argv[2:]
        subprocess.run(['ip', 'link', 'set', 'lo', 'up'], check=True)
        (Path(folder)/'work').mkdir()
        print(json.dumps(observe(kind, folder, sandboxed(rootfs, Path(folder)/'work'))))
        sys.stdout.flush()
        os._exit(0)
    lacking = missing(*sys.argv[1:3])
    print('\n'.join(f'missing: {item}' for item in lacking) or 'osi-edge is the accepted one and has both guards')
    sys.exit(bool(lacking))
