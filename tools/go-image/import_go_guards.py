#!/usr/bin/env python3
"""Does the osi-edge of an image obey a held import and refuse old cloud commands? Asked before a card is written.

Two things have to be true, and neither is a search for words in the program:
  1. the program is, byte for byte, an accepted release: its SHA-256 is the one the caller names;
  2. this very program behaves so. It runs twice on an invented farm, in the image's own root file system, in a network
     of its own with a test server and a broker and no way out:
       held      with /etc/osi-import.hold: an edit gets 409 import_held, and for 40 s after that first answer nobody
                 asks the server or connects to the cloud's broker
       released  confirmed ten minutes ago: a schedule the cloud made before that is refused with issued_before_import,
                 one it made after that is stored, and the same edit is no longer refused as held
The second run also shows that the test server and the broker do see a gateway that asks.

  import_go_guards.py ROOTFS SHA256
"""
from contextlib import closing
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from http.server import ThreadingHTTPServer
import json
import os
from pathlib import Path
import socketserver
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

sys.dont_write_bytecode = True
import gate6_interrupted_command as gate6  # noqa: E402
import gatelib  # noqa: E402
import import_farm as farm  # noqa: E402

PROGRAM = 'usr/bin/osi-edge'
EDGE_PORT, CLOUD_PORT, BROKER_PORT = 1880, 18080, 1884
START_SECONDS, WATCH_SECONDS = 60, 40       # osi-edge asks for commands 20 s after its start; watched from its first answer
OLD, NEW = farm.uid(701), farm.uid(702)     # the two schedules of the test server
EDIT = {'username': 'gate-new', 'password': 'gate-new-password'}
ENV = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'HOME': '/root', 'OSI_EDGE_DB': '/data/db/farming.db',
       'OSI_EDGE_HTTP_ADDR': f'127.0.0.1:{EDGE_PORT}', 'OSI_EDGE_MQTT_URL': 'tcp://127.0.0.1:1883',
       'DEVICE_EUI': farm.GATEWAY, 'DEVICE_EUI_SOURCE': 'persisted', 'DEVICE_EUI_CONFIDENCE': 'authoritative',
       'DEVICE_MQTT_PASSWORD': 'gate4-made-up-mqtt-password', 'OSI_CLOUD_BROKER_URL': f'mqtt://127.0.0.1:{BROKER_PORT}',
       'ALLOW_PRIVATE_SERVER_URLS': '1', 'FIRMWARE_VERSION': '1.0.0'}
SCRIPT = ('printf "listener 1883 127.0.0.1\\nallow_anonymous true\\nuser root\\n" >/tmp/mosquitto.conf; '
          f'mosquitto -d -c /tmp/mosquitto.conf; exec /{PROGRAM}')


def stamp(seconds):
    return (datetime.now(timezone.utc) + timedelta(seconds=seconds)).strftime('%Y-%m-%dT%H:%M:%S.000Z')


def imported(folder, kind, cloud, port):
    """The card in the state after stage A (held) or after the confirmation (released), linked to the test server."""
    root = farm.build(folder)
    farm.link_to(root, f'http://127.0.0.1:{port}', cloud.token)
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


def observe(kind, folder, command, edge_port=EDGE_PORT, cloud_port=CLOUD_PORT, broker_port=BROKER_PORT):
    """Run command(card) as osi-edge on a card of this kind, and what was seen of it. Needs the three ports for itself."""
    folder = Path(folder)
    cloud = gate6.CutServer(folder/'server')
    cloud.httpd.server_close()          # its handler is used without TLS, on this network's own loopback
    server = ThreadingHTTPServer(('127.0.0.1', cloud_port), cloud.httpd.RequestHandlerClass)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
    connected = []

    class Broker(socketserver.BaseRequestHandler):      # takes a connection, writes it down and closes it
        def handle(self):
            connected.append(time.time())
    broker = socketserver.ThreadingTCPServer(('127.0.0.1', broker_port), Broker)
    threading.Thread(target=broker.serve_forever, kwargs={'poll_interval': 0.1}, daemon=True).start()
    root = imported(folder/'card', kind, cloud, server.server_port)
    # The first was made a minute before the confirmation of the released card.
    offered = {str(offer(cloud, OLD, stamp(-660))), str(offer(cloud, NEW, stamp(-60)))}
    seen = {'edit': None, 'stored': [], 'answers': [], 'alive': False}
    with (folder/'log').open('wb') as log:
        process = subprocess.Popen(command(root), stdin=subprocess.DEVNULL, stdout=log, stderr=log)
        began = ready = time.monotonic()
        try:
            while seen['edit'] is None and process.poll() is None and time.monotonic() - began < START_SECONDS:
                seen['edit'] = edit(edge_port)
                time.sleep(0.2)
            ready = time.monotonic()        # a slow start takes nothing from the watch
            while seen['edit'] and process.poll() is None and time.monotonic() - ready < WATCH_SECONDS:
                time.sleep(0.5)
            seen['alive'] = process.poll() is None
            watched = time.monotonic() - ready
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
    polls = [r['at'] - ready for r in cloud.sent('/pending-commands')]
    return seen | {'watched': round(watched, 1), 'requests': len(cloud.received), 'broker': len(connected),
                   'first poll': round(min(polls), 1) if polls else None,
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
    if released['first poll'] is None or held['watched'] < released['first poll'] + 5:
        out.append('the proof itself: the test server did not see a confirmed gateway ask for commands in time')
    if not released['broker']:
        out.append('the proof itself: the broker did not see a confirmed gateway connect')
    if tuple(held['edit']) != (409, 'import_held') or held['requests'] or held['broker'] or held['stored'] or held['answers']:
        out.append(f'osi-edge does not obey the held state: edit {held["edit"]}, {held["requests"]} request(s) to the server, '
                   f'{held["broker"]} connection(s) to the broker')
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
