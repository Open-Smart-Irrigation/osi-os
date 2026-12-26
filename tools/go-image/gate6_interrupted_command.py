#!/usr/bin/env python3
"""Gate 6: osi-edge is killed between receiving a command and answering it.

The test server offers a timed valve open at every poll, as OSI Server does
until it has an answer. Allowed afterwards: at most one open frame on the air,
no other command, and one answer that never changes and agrees with the frames:
"applied" with one frame, "rejected" with none. "Uncertain" is allowed only when
the open was cut on its way.

Two moments are cut with SIGKILL, and procd starts the service again:
  answer pending  the outcome is stored, the server has not taken the answer
  transport open  the open is on its way to ChirpStack, no outcome is stored

Before the cuts, two opens of the server wait in ChirpStack while the valve is
silent. The one whose time runs out must never reach the valve; the one with
time left must reach it once.

What a command without an acting user must get depends on the image: --open-rule
says which rule is in force (see OPEN_RULE).

The first half of this file prepares and links a gateway with a simulated
valve and sensor; gates 5 and 7 use it too.
"""
import argparse
import json
import re
import secrets
import sys
import threading
import time
import uuid
from datetime import datetime, timezone

import gatelib
from gatelib import BOARDS, CHIRPSTACK_DB, DB, Gate, NotJudged, OWN_REGIONS, REWRITE_REGION, ask, http, must, sql
import cloud_server
from gate2_fresh_boot import USER, login
from gate3_outbound_and_link import capturing

sys.path.insert(0, str(gatelib.RASPI5))
from lorawan import LoRaWAN10  # noqa: E402
from radio_suite import (Channel, JOIN_DRAIN_WINDOW, LSN50, Radio, SENSOR, STREGA, VALVE,  # noqa: E402
                         _chirpstack_queue, _valve_data)

LOOPBACK_URL = 'http://127.0.0.1:18080'
WINDOW = 45          # seconds to listen after an uplink
OPEN_PORT = 2        # STREGA timed action: 41 and the minutes, closes by itself
# Every port whose frames move the valve: a bare open or close, the timed action, partial opening, flushing.
COMMAND_PORTS = (1, OPEN_PORT, 27, 28)
# The first channel of each region the radio model can run.
CHANNELS = {'EU868': Channel(868100000, 125000, 7), 'US915': Channel(902300000, 125000, 7)}
SEND_TRIES = 6
POLL_SECONDS = 150   # five polls of sync-pending-commands
EXPIRES_SOON = 120   # seconds; osi-edge polls every 30 s, so the open is in ChirpStack well before
EXPIRES_LATE = 3600
EXPIRED_MINUTES, IN_TIME_MINUTES = 4, 6      # tell the two frames apart from those of the cuts


# ---------------------------------------------------------------- the server

class CutServer(cloud_server.CloudServer):
    """The test server with what a cut needs: bodies, commands offered again after their answer, answers held back."""

    def __init__(self, folder):
        super().__init__(folder)
        self.received = []        # every request: at, method, path, body (sync routes only), done
        self.refuse_acks = False  # take note of a command answer, then fail
        self.hold = None          # path end whose requests get no reply until release()
        self.released = threading.Event()

    def answer(self, method, path, body, authorization):
        entry = {'at': time.monotonic(), 'method': method, 'path': path, 'done': False,
                 'body': body if '/sync/' in path else None}
        self.received.append(entry)
        try:
            if self.hold and path.endswith(self.hold):
                self.released.wait(600)
                return 503, {}
            if authorization == f'Bearer {self.token}' and path.endswith('/command-acks'):
                # Unlike acknowledge(), this leaves the command in place: the next poll offers it again.
                if self.refuse_acks:
                    return 503, {}
                return 200, {'results': [{'commandId': a.get('commandId'), 'status': 'ACKED'}
                                         for a in body.get('acks', [])]}
            return super().answer(method, path, body, authorization)
        finally:
            entry['done'] = True

    def link(self, body):
        status, reply = super().link(body)
        if status == 200:
            # The guest's own broker, so that heartbeats can be read there.
            reply['mqttBrokerUrl'] = 'mqtt://127.0.0.1:1883'
        return status, reply

    def release(self):
        self.hold = None
        self.released.set()
        self.released = threading.Event()

    def sent(self, end):
        return [r for r in list(self.received) if r['path'].endswith(end)]

    def command_answers(self, number):
        return [a for r in self.sent('/command-acks') for a in (r['body'] or {}).get('acks', [])
                if str(a.get('commandId')) == str(number)]


def run_with_server(name, board, args, body):
    def run(gate):
        with CutServer(gate.out/'server') as cloud:
            vm = None
            try:
                vm = gatelib.start_guest(gate, args, capturing(board.guest()))
                vm.reach(cloud.port)
                body(gate, vm, cloud)
            finally:
                cloud.release()
                (gate.out/'server/server.key').unlink(missing_ok=True)
                gate.keep(gate.out/'server-requests.json').write_text(
                    json.dumps(cloud.received, indent=1, default=str) + '\n')
                if vm is not None:
                    try:
                        gatelib.stop_guest(vm, gate)
                    finally:
                        # The card holds the changes of the gate; only the kernel files next to it may stay.
                        cards = [p.name for p in gate.out.rglob('*.img') if not p.name.startswith(('kernel', 'initramfs'))]
                        gate.check('the changed card is deleted', not cards, ', '.join(cards))
    return Gate(name, board, args.image, args.out).run(run)


# ---------------------------------------------------------------- the gateway

NGINX_FILE = '/etc/nginx/conf.d/osi-gate-cloud.conf'
PRIVATE = 'osi-server.cloud.allow_private_target'
LINK_CHANGES = {NGINX_FILE, PRIVATE, '/etc/config/osi-server'}      # the last one holds the value
SERVICE = 'osi-edge, its init script and its respawn values before the test link'


def test_input(gate, text):
    """What the gate puts into the guest as input; no change of the image's configuration."""
    gate.facts.setdefault('test input', []).append(text)


def service_state(vm):
    """The hashes of the program and its init script, and the respawn values the service manager uses."""
    return must(vm, 'service state', """set -e
sha256sum /usr/bin/osi-edge /etc/init.d/osi-edge
ubus call service list '{"name":"osi-edge"}' | tr -d ' \\t\\n' | grep -o '"respawn":{[^}]*}'""").split('\n')


def same_service(gate, vm):
    """To be called while osi-edge runs: once procd has given up, it has no respawn values any more."""
    state = service_state(vm)
    gate.check('osi-edge, its init script and its respawn values are the ones from before the test link',
               state == gate.facts.get(SERVICE), state)


def change_link(gate, vm):
    """The two changes of the test link, and the proof that there is no third one."""
    before = ask(vm, 'untouched', f'uci -q get {PRIVATE}; [ ! -e {NGINX_FILE} ] && echo no file')[1].split('\n')
    if not gate.check('before the test link private targets are off and its nginx file does not exist',
                      before == ['0', 'no file'], before):
        raise NotJudged('the guest is not the untouched image')
    gate.fact(SERVICE, service_state(vm))
    # Names only: some values are passwords.
    out = must(vm, 'test link', f"""set -e
config() {{
    find /etc -type f -exec sha256sum {{}} + | sed 's/^\\([0-9a-f]*\\)  \\(.*\\)$/\\2=\\1/'
    find /etc -type l | while IFS= read -r l; do echo "$l=$(readlink "$l")"; done
    uci show osi-server
}}
old=$(umask 077; mktemp); new=$(umask 077; mktemp)
config >"$old"
cat >{NGINX_FILE} <<'CONF'
server {{
    listen 127.0.0.1:18080;
    access_log off;
    client_max_body_size 32m;
    location / {{ proxy_pass https://{cloud_server.ADDRESS}; proxy_ssl_verify off; proxy_read_timeout 120s; }}
}}
CONF
uci set {PRIVATE}=1
uci commit osi-server
config >"$new"
sort "$old" "$new" | uniq -u | cut -d= -f1 | sort -u
rm -f "$old" "$new"
sha256sum <{NGINX_FILE} | cut -c1-64
uci get {PRIVATE}""", 90).split('\n')
    *changed, digest, value = out
    gate.check('the test link makes its two changes and no third one', set(changed) == LINK_CHANGES, changed)
    gate.fact('test link: SHA-256 of the added nginx file', f'{NGINX_FILE} {digest}')
    gate.fact(f'test link: {PRIVATE}', f'{before[0]} before, {value} after')
    gate.allow('test link', f'{NGINX_FILE} was added and {PRIVATE} set from 0 to 1, so that the gateway links to '
               f'{LOOPBACK_URL}, which nginx in the guest passes to the test server. This run does not prove the real '
               'cloud connection; only gate 3 does. The changed card is deleted after the run and is no input for '
               'another gate')
    must(vm, 'way to the test server', f"""set -e
/etc/init.d/nginx reload; sleep 3
code=$(curl -s -m 20 -o /dev/null -w '%{{http_code}}' {LOOPBACK_URL}/)
[ "$code" = 401 ] || [ "$code" = 404 ]
/etc/init.d/osi-edge restart""", 90)


def link(gate, vm, cloud, password):
    """Link through the public route; the image's osi-edge stays as shipped.

    osi-edge trusts only its built-in certificates, but takes plain HTTP on the
    gateway's own loopback when private targets are allowed. The image's nginx
    carries that on to the test server.
    """
    change_link(gate, vm)
    if not gatelib.wait_api(vm) or not login(vm, password):
        raise NotJudged('no login before the link')
    status, answer = http(vm, 'link', 'POST', '/api/account-link', {
        'serverUrl': LOOPBACK_URL, 'action': 'login', 'username': cloud.username, 'password': cloud.password}, auth=True)
    if status != 200:
        raise NotJudged(f'the gateway does not link to the test server: HTTP {status} {answer[:300]}')
    test_input(gate, 'the account link writes server_host, mqtt_password and mqtt_broker_url of the test server into '
                     'osi-server.cloud')
    if not gatelib.poll(lambda: cloud.sent('/pending-commands'), 420):
        raise NotJudged('the linked gateway does not ask for commands')
    # From here on osi-edge checks the server's password (auth_mode 'server').
    if not gatelib.wait_api(vm) or not login(vm, cloud.password):
        raise NotJudged('no login after the link')


def commission(gate, vm, password, cloud=None):
    """A blank card up to a provisioned gateway with a first account, linked when a server is given."""
    gatelib.commission(vm, gate, gatelib.radio_region(gate.board))
    test_input(gate, 'radio settings as the ChirpStack page writes them, and a first account')
    status, _ = http(vm, 'account', 'POST', '/auth/register', {'username': USER, 'password': password})
    if status != 201 or not login(vm, password):
        raise NotJudged('no first account; see gate 2')
    if cloud is not None:
        link(gate, vm, cloud, password)


class Device:
    """A simulated LoRaWAN device: session, frame counter and the command frames it accepted."""

    def __init__(self, eui, key, fport, channel=CHANNELS['US915'], refused=None):
        self.session = LoRaWAN10(bytes(8), bytes.fromhex(eui), key, devnonce=1)
        self.eui, self.fport, self.channel, self.counter, self.air = eui, fport, channel, 0, None
        self.refused = [] if refused is None else refused     # sends the concentrator did not take, one list per gate
        self.frames = []          # (FCnt, FPort, payload in hex), replays left out as a device does
        self.heard = 0            # every frame of the gateway that came by while this device listened, for any device

    def join(self):
        for _ in range(3):
            self.transmit(self.session.join_request())
            try:
                self.session.accept_join(self.air.receive(JOIN_DRAIN_WINDOW, lambda p: p[:1] == b'\x20'))
                return
            except (TimeoutError, ValueError):
                self.session.devnonce += 1
        raise NotJudged(f'the simulated device {self.eui} does not join')

    def listen(self, seconds):
        """Accept command frames for some seconds; the new ones."""
        end, first, for_me = time.monotonic() + seconds, len(self.frames), _valve_data(self.session.devaddr)

        def matches(packet):
            self.heard += 1
            return for_me(packet)
        while (left := end - time.monotonic()) > 0:
            try:
                frame = self.session.downlink(self.air.receive(left, matches))
            except TimeoutError:
                break
            if not self.frames or frame['fcnt'] > self.frames[-1][0]:
                self.frames.append((frame['fcnt'], frame['fport'], frame['payload'].hex().upper()))
        return self.frames[first:]

    def send(self, payload):
        self.counter += 1
        return self.transmit(self.session.uplink(payload, self.counter, fport=self.fport))

    def transmit(self, packet):
        """Send, and again while the concentrator does not listen: before its start after a boot, and for about 4 s some
        80 s later, when it restarts itself with the configuration ChirpStack sends after the first gateway statistics.
        A frame sent twice keeps its counter, so the network server takes it once. Every refusal is written down: one at
        another time is a restart nobody asked for."""
        for left in reversed(range(SEND_TRIES)):
            try:
                return self.air.send(packet, self.channel)
            except RuntimeError as error:
                self.refused.append(f'{datetime.now(timezone.utc):%H:%M:%SZ} {self.eui}: {error}')
                if not left:
                    raise
                time.sleep(10)


def tune_in(vm, devices):
    """Give the devices the radio of the running boot."""
    air = Radio(vm.radio)
    air.begin_case()
    for device in devices:
        device.air = air


def add_devices(gate, vm):
    """Register and join the valve and the sensor; (valve, sensor)."""
    region = gatelib.radio_region(gate.board)
    profile = sql(vm, 'profile region', OWN_REGIONS, CHIRPSTACK_DB)
    if profile != region:
        # The radio model cannot run the provisioned region, and ChirpStack refuses a join from another one.
        gate.deviation(f'the harness changed the device profiles from {profile} to {region}, the region of the '
                       'radio model')
        must(vm, 'rewrite profiles', f"""/etc/init.d/chirpstack stop; sleep 3
sqlite3 {CHIRPSTACK_DB} "{REWRITE_REGION.format(region)}" && /etc/init.d/chirpstack start
for i in $(seq 1 60); do curl -sf --max-time 3 -o /dev/null http://127.0.0.1:8080 && exit 0; sleep 2; done; exit 1""", 300)
    test_input(gate, 'a simulated valve and a simulated soil sensor, added through the dashboard')
    devices, refused = [], []
    # The devices go on adding to this list, so the result holds every refusal of the run.
    gate.fact('sends the concentrator did not take', refused)
    for eui, kind, port, extra in ((VALVE, 'STREGA_VALVE', 4, {'strega_generation': 'GEN1'}),
                                   (SENSOR, 'DRAGINO_LSN50', 11, {})):
        key = secrets.token_bytes(16)
        status, answer = http(vm, f'add {kind}', 'POST', '/api/devices',
                              {'deveui': eui, 'type_id': kind, 'name': f'Gate {kind}', 'appkey': key.hex(), **extra},
                              auth=True)
        if status not in (200, 201):
            raise NotJudged(f'{kind} could not be added: HTTP {status} {answer[:300]}')
        devices.append(Device(eui, key, port, CHANNELS[region], refused))
    tune_in(vm, devices)
    for device in devices:
        device.join()
    valve, sensor = devices
    valve.send(STREGA)
    sensor.send(LSN50)
    if not gatelib.poll(lambda: sql(vm, 'valve state', "SELECT upper(coalesce(current_state,'')) FROM devices "
                                    f"WHERE deveui='{VALVE}'") == 'CLOSED', 120, 3):
        raise NotJudged('the first report of the simulated valve is not stored')
    return valve, sensor


def deliver_queue(vm, valve):
    """Send reports until ChirpStack holds no command for the valve.

    An empty queue is no proof that a frame went out: ChirpStack drops the
    command when Concentratord takes it, and Concentratord can still discard
    it unsent. The rows judge what the simulated valve heard.
    """
    for _ in range(5):
        valve.send(STREGA)
        valve.listen(WINDOW)
        queue = _chirpstack_queue(vm, VALVE)
        if queue.error:
            raise NotJudged(queue.error)
        if not queue.items:
            return
    raise NotJudged('ChirpStack still holds commands for the valve after five reports')


SYSTEM_LOG = '/data/log/osi-system.log'


def air_count(vm, valve):
    """(frames ChirpStack gave the radio by the system log on the card, frames the valve heard); a log without any such
    line is no count. The emulator loses a frame without a word when it is too slow: concentratord then programs the
    send after its time and calls it sent, and the radio model waits for the next turn of the counter."""
    valve.listen(1)     # what is on the air already
    return (int(must(vm, 'frames for the radio', f"cat {SYSTEM_LOG}* | grep -c 'Received downlink command'")), valve.heard)


def lost_on_air(vm, valve, before):
    """What is wrong when the valve did not hear exactly the frames ChirpStack gave the radio since then, or ''."""
    given, heard = (now - then for now, then in zip(air_count(vm, valve), before))
    return '' if given == heard else f'ChirpStack gave the radio {given} frame(s) and the simulated valve heard {heard}'


def opens(valve, minutes):
    return [f for f in valve.frames if f[1:] == (OPEN_PORT, f'41{minutes:02X}')]


# ---------------------------------------------------------------- the rule for openings

OPEN_RULE = """The Go change stores an opening safely on the card before it is sent, and answers an
interrupted opening without an acting user. "before": the image does not have it, and a lost record or
a missing answer is a finding. The commit of the change: the image has it, and both are red. Without
this setting the gate cannot judge them; it never guesses."""


def open_rule(text):
    if text == 'before' or re.fullmatch('[0-9a-f]{40}', text):
        return text
    raise argparse.ArgumentTypeError('"before" or the full commit of the Go change')


def rule_argument(p):
    p.add_argument('--open-rule', type=open_rule, metavar='before|COMMIT', help=OPEN_RULE)
    return p


def state_rule(gate, rule):
    gate.fact('rule for openings', {None: 'not set', 'before': 'before the Go change'}.get(
        rule, f'after the Go change {rule}'))
    if rule is None:
        gate.cannot_judge('rule for openings', '--open-rule is not set')


def lost(gate, rule, name, detail):
    """Something about an opening is gone that only the Go change keeps."""
    if rule is None:
        gate.cannot_judge(name, f'{detail}; --open-rule is not set')
    elif rule == 'before':
        gate.finding(f'{name}: no. {detail}')
    else:
        gate.check(name, False, detail)


# ---------------------------------------------------------------- the gate

# What makes two answers to one command the same answer.
FACTS = ('commandId', 'eventUuid', 'effectKey', 'status', 'result', 'reason', 'transportPhase', 'appliedAt')


def facts(answer):
    return {name: answer.get(name) for name in FACTS}


def uncertain(answer):
    return answer.get('status') == answer.get('result') == 'FAILED_RETRYABLE' and (
        answer.get('reason') == 'transport_pending' or answer.get('transportPhase') == 'UNKNOWN')


def judge_open(gate, name, answers, frames, stored=None, owner=True, rule=None, unheard=''):
    """The rules of the gate for one interrupted open.

    stored is the answer that was stored before the cut, None when the open was
    still on its way. owner is False for a command without an acting user.
    unheard says which frames of the run were lost on the air: then no frame here proves nothing against the answer.
    """
    gate.check(f'{name}: at most one open frame', len(frames) <= 1, f'{len(frames)} frame(s) {frames}')
    if not answers and not owner:
        lost(gate, rule, f'{name}: the command is answered', 'osi-edge never answers a command without actor_user_uuid '
             'that was cut on its way to ChirpStack (edge/go/cmd/osi-edge/sync_bound_answer.go:137); OSI Server sends '
             'such commands')
        return
    if not gate.check(f'{name}: the command is answered', answers, f'{len(answers)} answer(s)'):
        return
    first, different = facts(answers[0]), [facts(a) for a in answers if facts(a) != facts(answers[0])]
    gate.check(f'{name}: the answer never changes', not different, f'{first} then {different[0]}' if different else '')
    if stored is not None:
        gate.check(f'{name}: the answer is the stored one', first == facts(stored), f'stored {facts(stored)}, sent {first}')
    # What the server is told must be what the valve got.
    fits = {('ACKED', 'APPLIED'): len(frames) == 1, ('NACKED', 'REJECTED_PERMANENT'): not frames}.get(
        (first['status'], first['result']), stored is None and uncertain(answers[0]))
    if unheard and not frames and not fits:
        gate.cannot_judge(f'{name}: the answer agrees with the frames', f'{first}, 0 frame(s), but {unheard}')
    else:
        gate.check(f'{name}: the answer agrees with the frames', fits, f'{first}, {len(frames)} frame(s)')
    if not owner and rule not in (None, 'before'):
        gate.check(f'{name}: the answer is not "applied"', first['result'] != 'APPLIED', first)


def queue_command(cloud, gateway, actor, kind, effect, **payload):
    """Offer a command for the valve at every poll from now on; its id."""
    event = str(uuid.uuid4())
    key = f'{effect}:{event}'
    payload = {'device_eui': VALVE, 'effect_key': key, **payload}
    outer = {'eventUuid': event, 'effectKey': key, 'leasedToGateway': gateway, 'aggregateType': 'DEVICE',
             'aggregateKey': VALVE}
    if actor:
        outer['actorUserUuid'] = payload['actor_user_uuid'] = actor
    return cloud.queue(kind, payload, **outer)


def queue_open(cloud, gateway, minutes, actor, **payload):
    return queue_command(cloud, gateway, actor, 'OPEN_FOR_DURATION', f'irrigation:manual:{VALVE}:cloud',
                         duration_minutes=minutes, **payload)


def guest_time(vm):
    return int(must(vm, 'guest time', 'date +%s'))


def waiting_open(vm, cloud, gateway, actor, name, minutes, seconds):
    """Offer an open that expires in some seconds and wait until ChirpStack holds it; (id, expiry)."""
    expiry = guest_time(vm) + seconds
    number = queue_open(cloud, gateway, minutes, actor,
                        expires_at=f'{datetime.fromtimestamp(expiry, timezone.utc):%Y-%m-%dT%H:%M:%S.000Z}')

    def held():
        queue = _chirpstack_queue(vm, VALVE)
        if queue.error:
            raise NotJudged(queue.error)
        return any((i.f_port, i.data) == (str(OPEN_PORT), f'41{minutes:02X}') for i in queue.items)
    # An open that osi-edge refuses itself says nothing about the expiry ChirpStack gets.
    if not gatelib.poll(held, min(seconds, POLL_SECONDS), 3) or guest_time(vm) >= expiry:
        raise NotJudged(f'{name}: the open is not in ChirpStack before its time runs out')
    return number, expiry


# What osi-edge may say about an open ChirpStack took: handed over, the movement of the valve not confirmed
# (sync_cloud_valve_expiry_test.go, "APPLIED transport_pending"). It never learns that ChirpStack drops an expired one.
HANDED_OVER = {'commandType': 'OPEN_FOR_DURATION', 'status': 'ACKED', 'result': 'APPLIED', 'reason': 'transport_pending',
               'transportPhase': 'ACCEPTED'}


def claims_more(answer):
    """The answer says something else than HANDED_OVER, reports an error, or names a state of the valve anywhere."""
    rest = json.dumps({k: v for k, v in answer.items() if k != 'commandType'})
    return ({k: answer.get(k) for k in HANDED_OVER} != HANDED_OVER or bool(answer.get('error'))
            or bool(re.search('state|open', rest, re.IGNORECASE)))


def judge_expiry(gate, vm, cloud, valve, gateway, actor):
    """The valve is silent past the expiry of an open that ChirpStack already holds; the frames of both opens."""
    seen = []
    test_input(gate, f'two timed opens with an expiry, {EXPIRES_SOON} s and {EXPIRES_LATE} s ahead')
    for name, minutes, seconds, frames in (('open that expires in ChirpStack', EXPIRED_MINUTES, EXPIRES_SOON, 0),
                                           ('open with time left', IN_TIME_MINUTES, EXPIRES_LATE, 1)):
        number, expiry = waiting_open(vm, cloud, gateway, actor, name, minutes, seconds)
        if not frames and not gatelib.poll(lambda: guest_time(vm) > expiry + 5, 2*seconds, 5):
            raise NotJudged(f'{name}: the clock of the guest does not reach the expiry')
        # The first answer comes about ten seconds after ChirpStack has the open; without it, it would pass for a second one.
        gatelib.poll(lambda: cloud.command_answers(number), 35)
        before, early = air_count(vm, valve), len(cloud.command_answers(number))
        deliver_queue(vm, valve)
        valve.listen(JOIN_DRAIN_WINDOW)
        got = opens(valve, minutes)
        if not got and (lost := lost_on_air(vm, valve, before)):
            raise NotJudged(f'{name}: {lost}, so the silence of the valve says nothing about ChirpStack')
        answers = collect(gate, name, cloud, number)
        gate.fact(f'{name}: answers', answers)
        gate.check(f'{name}: {frames} open frame(s)', len(got) == frames, got)
        gate.check(f'{name}: offered again, it gets an answer again', answers[early:], f'{early} answer(s), then '
                   f'{len(answers) - early} more')
        other = [a for a in answers if facts(a) != facts(answers[0])]
        gate.check(f'{name}: one answer that never changes', answers and not other, other[:1] or '')
        more = [a for a in answers if claims_more(a)]
        gate.check(f'{name}: the answer says handed over, not opened', answers and not more, more[:1] or '')
        seen += got
    return seen


# phase of the open | stored result | answers waiting
def cut_state(number):
    return (f"SELECT coalesce((SELECT json_extract(transport_json,'$.phase') FROM valve_actuation_expectations "
            f"WHERE command_id='{number}'),'')||'|'||coalesce((SELECT result FROM applied_commands "
            f"WHERE command_id='{number}'),'')||'|'||(SELECT count(*) FROM command_ack_outbox "
            f"WHERE command_id='{number}' AND delivered_at IS NULL)")


READ = f"q() {{ sqlite3 -readonly -batch -cmd '.timeout 5000' {DB} \"$1\"; }}\n"


def cut_answer_pending(vm, number):
    return must(vm, 'cut answer pending', gatelib.MAIN_PID + READ + f'kill -9 $(main_pid) || exit 4\nq "{cut_state(number)}"')


def cut_transport_open(vm, number):
    """ChirpStack is stopped, so the open stays on its way for up to 20 s; kill osi-edge in that time."""
    state = must(vm, 'cut transport open', gatelib.MAIN_PID + READ + f"""killall -STOP chirpstack || exit 4
end=$(( $(cut -d. -f1 /proc/uptime) + 120 ))
rc=5
while [ "$(cut -d. -f1 /proc/uptime)" -lt "$end" ]; do
    if [ "$(q "SELECT count(*) FROM valve_actuation_expectations WHERE command_id='{number}' AND json_extract(transport_json,'$.phase')='ATTEMPTED'")" = 1 ]; then
        kill -9 $(main_pid); rc=$?
        q "{cut_state(number)}"
        break
    fi
    sleep 1
done
killall -CONT chirpstack
exit $rc""", 240)
    return state


def restarted(gate, vm, name):
    gate.check(f'{name}: the service manager starts osi-edge again', gatelib.wait_api(vm))
    # procd gives up after three exits within 60 s each.
    ask(vm, 'settle', 'sleep 65', 180)


def collect(gate, name, cloud, number):
    """Answers over several polls: until the first one, and three polls more."""
    gatelib.poll(lambda: cloud.command_answers(number), POLL_SECONDS)
    seen = len(cloud.sent('/pending-commands'))
    gate.check(f'{name}: osi-edge goes on asking the server for commands',
               gatelib.poll(lambda: len(cloud.sent('/pending-commands')) >= seen + 3, POLL_SECONDS))
    time.sleep(35)               # one round of command-ack-flush
    return cloud.command_answers(number)


def judge_guest(gate, vm, cloud, valve, rule=None):
    state_rule(gate, rule)
    test_input(gate, 'three timed opens offered by the test server; osi-edge killed during each')
    gateway = must(vm, 'gateway eui', 'uci get osi-server.cloud.device_eui').upper()
    actor = sql(vm, 'actor', f"SELECT user_uuid FROM users WHERE username='{USER}'")
    results, start = [], air_count(vm, valve)
    with_expiry = judge_expiry(gate, vm, cloud, valve, gateway, actor)

    name = 'answer pending'
    cloud.refuse_acks = True
    number = queue_open(cloud, gateway, 2, actor)
    if not gatelib.poll(lambda: cloud.command_answers(number), POLL_SECONDS):
        raise NotJudged(f'{name}: osi-edge does not answer the command before the cut')
    stored = cloud.command_answers(number)[0]
    state = cut_answer_pending(vm, number)
    phase, result, waiting = state.split('|')
    if result in ('', 'IN_PROGRESS', 'UNKNOWN') or waiting == '0':
        raise NotJudged(f'{name}: the cut missed its moment: {state}')
    gate.fact(f'{name}: open, stored result and waiting answers at the cut', state)
    first = len(cloud.command_answers(number))
    cloud.refuse_acks = False
    restarted(gate, vm, name)
    collect(gate, name, cloud, number)
    results.append((name, number, 2, stored, True, first))
    deliver_queue(vm, valve)

    for name, minutes, who in (('transport open', 1, actor), ('transport open without an acting user', 3, None)):
        number = queue_open(cloud, gateway, minutes, who)
        state = cut_transport_open(vm, number)
        # A command without an acting user has no ledger row before the Go change.
        if state != 'ATTEMPTED|IN_PROGRESS|0' and (who or state != 'ATTEMPTED||0'):
            raise NotJudged(f'{name}: the cut missed its moment: {state}')
        gate.fact(f'{name}: open, stored result and waiting answers at the cut', state)
        restarted(gate, vm, name)
        collect(gate, name, cloud, number)
        results.append((name, number, minutes, None, who is not None, 0))
        deliver_queue(vm, valve)

    valve.listen(JOIN_DRAIN_WINDOW)     # the radio can send a frame this late
    deliver_queue(vm, valve)
    gate.fact('command frames the valve accepted', valve.frames)
    if unheard := lost_on_air(vm, valve, start):
        gate.cannot_judge('the valve hears every frame', unheard)
    # The server offers the two opens with an expiry to the end. A frame of theirs after their check is one too many.
    expected = with_expiry + [f for _, _, minutes, *_ in results for f in opens(valve, minutes)]
    others = [f for f in valve.frames if f[1] in COMMAND_PORTS and f not in expected]
    gate.check('the valve gets no other command', not others, others or '')
    for name, number, minutes, stored, owner, before in results:
        judge_open(gate, name, cloud.command_answers(number)[before:], opens(valve, minutes), stored, owner, rule, unheard)
        rows = sql(vm, 'ledger rows', f"SELECT count(*) FROM applied_commands WHERE command_id='{number}'")
        gate.check(f'{name}: one ledger row at most', rows in ('0', '1'), rows)
    same_service(gate, vm)


def main(argv=None):
    p = rule_argument(gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0])))
    a = p.parse_args(argv)

    def body(gate, vm, cloud):
        password = secrets.token_urlsafe(18)
        commission(gate, vm, password)
        valve, _ = add_devices(gate, vm)
        link(gate, vm, cloud, password)
        judge_guest(gate, vm, cloud, valve, a.open_rule)
    return run_with_server('6 interrupted command', BOARDS[a.board], a, body)


if __name__ == '__main__':
    sys.exit(main())
