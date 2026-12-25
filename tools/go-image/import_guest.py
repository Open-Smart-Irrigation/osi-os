"""What gate 4 asks a gateway that boots an imported card, and what the answers have to be.

look() is one reading of the whole import: holds, manifest name, processes that ran since the console answered, the
OSI_IMPORT lines of this boot and check sums of what must not change. The scripts run in the image's BusyBox.
"""
from collections import namedtuple
import json
import sys
import time

import capture
import cloud_server
import gate3_outbound_and_link as gate3
import gate6_interrupted_command as gate6
import gatelib
from gatelib import CHIRPSTACK_DB, NotJudged, ask, must, sql
import import_contract as contract
import import_farm as farm
import import_guards

sys.path.insert(0, str(gatelib.RASPI5))
from radio_suite import Radio, RF_RECEIPT_CHANNEL  # noqa: E402

SEEN = '/tmp/osi-gate-seen'
MQTT = '/tmp/osi-gate-mqtt'     # what osi-edge publishes, when its cloud broker is the gateway's own (as in gate 5)
SHELLS = {'sh', 'ash', 'busybox', 'bash', 'qemu-aarch64-static'}
IMPORTER = 'chirpstack import-device-profiles'
BOOT_SECONDS = 900          # a console that answers to "init complete", with ChirpStack's migration in it
QUIET = 20                  # how long no further import line may come

# One line per program and its first words, from the moment the console answers, which is before the init scripts.
SAMPLE = f"""[ -e {SEEN} ] && exit 0
: >{SEEN}
( while :; do ps w | awk 'NR>1 {{l=""; for (i=5; i<=NF && i<=12; i++) l=l" "$i; print l}}' >>{SEEN}
  sort -u {SEEN} >{SEEN}.new && mv {SEEN}.new {SEEN}; sleep 1; done ) >/dev/null 2>&1 </dev/null &
: >{MQTT}
( while :; do mosquitto_sub -v -t 'devices/#' >>{MQTT}; sleep 1; done ) >/dev/null 2>&1 </dev/null &"""

LOOK = f"""flag() {{ if eval "$2"; then echo "$1=1"; else echo "$1=0"; fi; }}
sum() {{ if [ -f "$2" ]; then set -- "$1" $(sha256sum <"$2"); echo "sum.$1=$2"; else echo "sum.$1="; fi; }}
flag import_hold '[ -e /{farm.IMPORT_HOLD} ]'
flag recovery_hold '[ -e /{farm.RECOVERY_HOLD} ]'
flag folder '[ -d /data/osi-import ]'
flag word 'grep -qw osi.import=1 /proc/cmdline'
flag stamp '[ -f /etc/osi-bootstrap.done ]'
flag fresh '[ -e /etc/osi-bootstrap.fresh-install ]'
flag bootstrap_link '[ -e /etc/rc.d/S99osi-bootstrap ]'
flag settings '[ -e /{farm.SETTINGS} ]'
flag old_copy '[ -e /{farm.OLD_CHIRPSTACK} ]'
flag confirmed '[ -e /data/osi-import/confirmed.json ]'
flag farm '[ -s /{farm.FARM} ]'
flag settings_script '[ -e /etc/uci-defaults/99_config_chirpstack_ap ]'
flag done 'logread | grep -q "init complete"'
for f in /{farm.MANIFEST}*; do [ -e "$f" ] && echo "manifest=${{f##*/}}"; done
echo "ids=$(grep -cE '^CHIRPSTACK_(APP|PROFILE)_[A-Z0-9_]*=[0-9a-f-]{{36}}$' /{farm.ENV} 2>/dev/null)"
flag key 'grep -qE "^CHIRPSTACK_API_KEY=.+" /{farm.ENV} 2>/dev/null'
sum env /{farm.ENV}
sum farm /{farm.FARM}
sum chirpstack /{farm.CHIRPSTACK}
sum server /etc/config/osi-server
sum concentratord /etc/config/chirpstack-concentratord
echo "sum.secret=$(uci -q get chirpstack.@api[0].secret | sha256sum | cut -d' ' -f1)"
flag secret '[ -n "$(uci -q get chirpstack.@api[0].secret)" ]'
echo "sum.idlist=$(grep -E '^CHIRPSTACK_(APP|PROFILE)_' /{farm.ENV} 2>/dev/null | sort | sha256sum | cut -d' ' -f1)"
echo ===ps
cat {SEEN} 2>/dev/null
ps w | awk 'NR>1 {{l=""; for (i=5; i<=NF && i<=12; i++) l=l" "$i; print "now"l}}'
echo ===log
logread | grep {contract.MARK} || true"""

Look = namedtuple('Look', 'card state values seen running lines')


def programs(lines):
    """The program names in lines of `ps`: the file name, or the script's when a shell runs it."""
    names = set()
    for line in lines:
        words = [w for w in line.split() if w[0] not in '-{']
        # An init script has the name of its service, and asking a service to start does not mean that it runs.
        words = [f'script:{w}' if w.startswith(('/etc/init.d/', '/etc/rc.d/')) else w.rsplit('/', 1)[-1] for w in words]
        while words and words[0] in SHELLS:
            words.pop(0)
        if words[:2] == ['osi-edge', 'provision']:
            names.add('osi-edge provision')         # a command of the start-up, not the service
        elif words:
            names.add(words[0].removesuffix('.sh'))      # osi-identityd runs as a script
            if words[0] == 'chirpstack' and 'import-device-profiles' in line:
                names.add(IMPORTER)
    return names


def read_look(text):
    head, _, rest = text.partition('\n===ps')
    processes, _, log = rest.partition('\n===log')
    pairs = [line.partition('=')[::2] for line in head.splitlines()]
    values = dict(pairs)
    if 'done' not in values or 'word' not in values:
        raise NotJudged(f'the state of the import is not readable: {text[:200]!r}')
    on = {name: values.get(name) == '1' for name in values}
    card = contract.Card(on['import_hold'], on['recovery_hold'], [v for k, v in pairs if k == 'manifest'], on['folder'],
                         on['word'], on['stamp'] and on['key'] and values['ids'] == '13')
    now = [line[3:] for line in processes.splitlines() if line.startswith('now')]
    seen = [line for line in processes.splitlines() if not line.startswith('now')]
    if not now:
        raise NotJudged('the list of running processes is empty')
    return Look(card, contract.state(card), values, programs(seen), programs(now), contract.log(log))


def sample(vm):
    must(vm, 'sample processes', SAMPLE)


# A script that lives for four seconds, as a service that starts and is refused again does.
STRANGER = f"""printf '#!/bin/sh\\nsleep 4\\n' >/tmp/osi-gate-stranger; chmod 755 /tmp/osi-gate-stranger
/tmp/osi-gate-stranger </dev/null >/dev/null 2>&1 &
i=0; while [ $i -lt 15 ]; do grep -q osi-gate-stranger {SEEN} && {{ echo seen; exit; }}; i=$((i+1)); sleep 1; done; echo missed"""


def sampler_works(gate, vm, name):
    """After a judgement that something never ran: the list of processes still grows, and a short one gets into it."""
    if must(vm, 'a deliberate process', STRANGER) != 'seen':
        gate.cannot_judge(f'{name}: processes', 'the list of processes misses one that was started on purpose')


def look(vm):
    return read_look(must(vm, 'look', LOOK, 180))


def lines_of(looked):
    return [f'{contract.REFUSED} {line.code}' if line.code else line.form for line in looked.lines]


def settle(vm, expected, seconds=BOOT_SECONDS):
    """The reading once the init scripts are done and the expected lines are there, or the last one.

    After that the gate waits QUIET seconds and reads again: a line too many counts as well."""
    end = time.monotonic() + seconds
    while True:
        try:
            now = look(vm)
            said = lines_of(now)
            # Ready, or already past what was expected: waiting longer cannot make it right.
            if now.values['done'] == '1' and (contract.boot(now.lines, expected) is None or said != list(expected)[:len(said)]):
                time.sleep(getattr(vm, 'QUIET', QUIET))
                return look(vm)
        except contract.Unreadable:
            return None
        if time.monotonic() > end:
            return now
        time.sleep(getattr(vm, 'STEP', 3))


# ---------------------------------------------------------------- judging one boot

def refused(code):
    return f'{contract.REFUSED} {code}'


def judge_boot(gate, name, looked, expected, state, allowed=()):
    """The lines, the state and the processes of one boot. allowed: programs that stage A itself may have started."""
    if looked is None:
        gate.check(f'{name}: every import line has an agreed form', False, 'an unknown or malformed line')
        return False
    good = gate.check(f'{name}: the start-up scripts finish', looked.values['done'] == '1')
    wrong = contract.boot(looked.lines, expected)
    good &= gate.check(f'{name}: the log has exactly the agreed lines', wrong is None, wrong or ', '.join(expected) or 'none')
    good &= gate.check(f'{name}: the card is in state {state}', looked.state == state, looked.state)
    bad = (looked.seen | looked.running) & (set(contract.FORBIDDEN[state]) | (
        {IMPORTER, 'osi-identityd'} if state not in (contract.NONE, contract.CONFIRMED_STATE) else set()))
    good &= gate.check(f'{name}: nothing ran that this state forbids', not bad - set(allowed), ', '.join(sorted(bad - set(allowed))))
    # What stage A may start has to be stopped again when it refuses.
    if state in (contract.CHECKED, contract.STARTED):
        left = looked.running & set(contract.FORBIDDEN[state])
        good &= gate.check(f'{name}: stage A left nothing running', not left, ', '.join(sorted(left)))
    if not looked.seen:
        gate.cannot_judge(f'{name}: processes', 'the list of processes since the start is empty')
    return good


def judge_untouched(gate, name, looked, folder):
    """The copy on the card is byte for byte the one that was written."""
    want = {'farm': farm.FARM, 'chirpstack': farm.CHIRPSTACK, 'env': farm.ENV}
    wrong = [key for key, path in want.items()
             if looked.values.get(f'sum.{key}') != (gatelib.sha256(folder/path) if (folder/path).is_file() else '')]
    gate.check(f'{name}: the databases and the key file are as they were written', not wrong, ', '.join(wrong))


# ---------------------------------------------------------------- the radio

class Air:
    """Every frame the simulated radio is asked to send, from the start of a boot."""

    def __init__(self, vm):
        self.radio, self.frames = Radio(vm.radio), []

    def listen(self, seconds=0.0):
        """Collect for some seconds; all frames so far."""
        end = time.monotonic() + max(seconds, 0.2)
        while time.monotonic() < end:
            try:
                channel, _, payload = self.radio._packet(end)
            except (TimeoutError, BlockingIOError):
                break
            if channel != RF_RECEIPT_CHANNEL:
                self.frames.append(payload)
        return self.frames


def direct_frame(gateway, payload, frequency=868100000):
    """A gw.DownlinkFrame that asks a gateway to send payload at once (ChirpStack api/proto/gw/gw.proto)."""
    f = farm.field
    lora = f(3, f(1, 125000) + f(2, 7) + f(4, 1) + f(5, 1))
    tx = f(1, frequency) + f(2, 14) + f(3, lora) + f(6, f(1, b''))
    return f(3, 4242) + f(5, f(1, payload) + f(3, tx)) + f(7, gateway.lower().encode())


# ---------------------------------------------------------------- the way out

# The broker a linked farm of this gate is configured with: nobody is there, so every try is a frame in the capture.
BROKER = '198.51.100.7:8883'
PROBE = 'osi-gate-probe'
# The image's dnsmasq answers names under .invalid, .test and .local itself, and may remember an answer: so another name
# under .example at each try, which has to leave the gateway.
PROBES = f"""curl -s -m 8 -o /dev/null {gate6.LOOPBACK_URL}/{PROBE}
curl -s -m 5 -o /dev/null http://{cloud_server.ADDRESS}:443/
curl -s -m 4 -o /dev/null http://{gate3.CONTROL_ADDRESS}/
curl -s -m 8 -o /dev/null http://NAME/
mosquitto_pub -h 127.0.0.1 -t devices/{PROBE} -m x
sleep 2"""


class Outside:
    """Every try of a guest to reach somebody, over all boots since it was made, and the proof that each kind is seen.

    Counted are: every frame out of the network card that is no neighbour discovery or time sync with a server the image
    names (TCP to any address, name lookups, anything else), requests that reached the test server, connections to it whose
    TLS failed, connections to the gateway's own way to it, and messages under devices/# on the gateway's own broker.
    Those messages are in the memory of the guest: keep() reads them before a boot ends, and a boot that ended without it
    is not judged. The server and the way to it belong to this guest alone, so they count from its first start."""

    def __init__(self, vm, cloud):
        self.vm, self.cloud, self.boot, self.frame = vm, cloud, 1, 0
        self.base = dict.fromkeys(self.counters(), 0)
        self.asked = 0
        self.kept = {}          # boot -> its messages, read just before it ended

    def counters(self):
        return {'request to the server': len(self.cloud.received), 'connection to the server with broken TLS':
                self.cloud.tls_failures, 'connection to the way to the server': getattr(self.vm, 'carried', 0)}

    def keep(self):
        """Right before a restart or a cut, which ends the boot as suddenly as without it. A boot without a way out or
        without the list of messages is not judged."""
        self.ready()
        self.kept[self.vm.boots] = self.messages()

    def messages(self):
        """The messages of this boot since the last mark."""
        said = must(self.vm, 'messages', f"[ -f {MQTT} ] && echo there; grep -v '^devices/{PROBE} ' {MQTT} || true").splitlines()
        if said[:1] != ['there']:
            raise NotJudged('the messages on the own broker were not written down in this boot')
        return said[1:]

    def tries(self):
        """{what: how often} since the last mark; every boot since then counts from its first frame."""
        names = set(must(self.vm, 'time servers', 'uci -q get system.ntp.server || true').split())
        out = {name: n - self.base[name] for name, n in self.counters().items() if n > self.base[name]}
        for boot in range(self.boot, self.vm.boots + 1):
            kinds = capture.sent(self.vm.net_capture(boot), names, first=self.frame if boot == self.boot else 0)
            for text, n in kinds['outbound'].items():
                out[text] = out.get(text, 0) + n
        for line in [line for lines in self.kept.values() for line in lines] + self.messages():
            text = 'message ' + line.split(' ')[0]
            out[text] = out.get(text, 0) + 1
        return out

    def mark(self):
        """From here on. The messages on the broker so far are forgotten."""
        self.boot, self.frame = self.vm.boots, len(capture.frames(self.vm.net_capture()))
        self.base, self.kept = self.counters(), {}
        must(self.vm, 'forget messages', f': >{MQTT}')

    def ready(self):
        """Without a route and a resolver a program gives up before it sends a frame, and the capture shows nothing."""
        if not must(self.vm, 'default route', "ip route | grep '^default' || true"):
            raise NotJudged('the guest has no default route, so it cannot try to reach anybody')

    def blind(self):
        """Make one try of each kind and mark; the kinds the observer did not see."""
        self.mark()
        self.asked += 1
        name = f'{PROBE}-{self.asked}.example'
        ask(self.vm, 'deliberate tries', PROBES.replace('NAME', name), 60)
        seen = self.tries()
        requests = [r['path'] for r in self.cloud.received]
        told = must(self.vm, 'probe message', f"grep -c '^devices/{PROBE} ' {MQTT} || true")
        want = {'an HTTP request': f'/{PROBE}' in requests[self.base['request to the server']:],
                'a connection with broken TLS': 'connection to the server with broken TLS' in seen,
                'a TCP connection to another address': gate3.CONTROL_CALLS[0] in seen,
                'a name lookup': f'name lookup {name} at {capture.RESOLVER}' in seen, 'an MQTT message': told != '0'}
        self.mark()
        return [what for what, there in want.items() if not there]

    def silent(self, gate, name):
        """Nothing tried to get out since the last mark; judged only when the observer then sees one try of each kind."""
        self.ready()
        tries, boots, ended = self.tries(), self.vm.boots - self.boot + 1, range(self.boot, self.vm.boots)
        unread = [boot for boot in ended if boot not in self.kept]
        good = gate.check(f'{name}: no try to reach anybody', not tries,
                          '; '.join(f'{text} ({n}x)' for text, n in sorted(tries.items())[:8]))
        if ended and not unread:
            gate.fact(f'{name}: limit', 'messages on the own broker between the last reading and the end of a boot are not seen')
        blind = self.blind()
        if unread:
            gate.cannot_judge(f'{name}: the way out', f'the messages of boot {unread} were not read before it ended')
        elif blind:
            gate.cannot_judge(f'{name}: the way out', 'the observer does not see ' + ', '.join(blind))
        else:
            gate.fact(f'{name}: the observer of the way out', f'{boots} boot(s) watched, then it saw a deliberate HTTP request, '
                      'a broken TLS connection, a connection to another address, a name lookup and an MQTT message')
        return good and not blind and not unread


# What makes osi-edge talk to the gateway's own broker instead of BROKER, where its messages can be read.
OWN_BROKER = 'uci set osi-server.cloud.mqtt_broker_url=mqtt://127.0.0.1:1883 && uci commit osi-server && ' \
             '/etc/init.d/osi-edge restart </dev/null >/dev/null 2>&1'


def contact(gate, name, outside, seconds):
    """After the confirmation the same observer sees osi-edge itself: an HTTP request, and MQTT to its broker."""
    vm, cloud = outside.vm, outside.cloud
    first = len(cloud.received)
    gate.check(f'{name}: it asks the server for commands', gatelib.poll(
        lambda: any('pending-commands' in r['path'] for r in cloud.received[first:]), seconds))
    gate.check(f'{name}: it tries to reach its broker', gatelib.poll(
        lambda: f'TCP connection to {BROKER}' in outside.tries(), seconds))
    must(vm, "the gateway's own broker", OWN_BROKER, 120)
    gate.check(f'{name}: its heartbeat reaches a broker', gatelib.poll(
        lambda: any('/heartbeat ' in line for line in outside.messages()), seconds))


PROBE_FRAME = b'\x60\x01\x00\x00\x01OSI gate 4 probe'


def publish(vm, gateway, prefix='eu868'):
    """Another program on the gateway asks for a transmission past ChirpStack: straight to the command topic."""
    data = ''.join(f'\\{byte:03o}' for byte in direct_frame(gateway, PROBE_FRAME))
    must(vm, 'publish frame', f"printf '%b' '{data}' >/tmp/osi-gate-frame && mosquitto_pub -h 127.0.0.1 "
         f"-t '{prefix}/gateway/{gateway.lower()}/command/down' -f /tmp/osi-gate-frame", 60)


# Every way a person or the system starts a service, for each service that could send. The state library writes one line
# for each start it refuses; that line, behind a mark of this very call, is the witness that the call reached the service.
CLASSES = dict(import_guards.CLASSES)
TRANSMITTERS = tuple(name for name, wanted in import_guards.CLASSES if wanted in ('transmit', 'concentratord', 'profiles'))
NOBODY = 'osi-gate-nobody'      # a service that is not there: its calls must have no witness
START_ALL = f"""n=0 run=$(date +%s)
witness() {{ # class: is there its refusal behind the mark?
    logread | awk -v m="$mark" -v c="$1 not started: imported card" \
        'f && (index($0, c) || index($0, "REFUSED hold_state_invalid")) {{found=1}} index($0, m) {{f=1}} END {{exit !found}}'
}}
ask() {{ # class, service, way, command...
    class=$1 service=$2 way=$3; shift 3; n=$((n+1)); mark="osi-gate-call-$run-$n."; logger -t osi-gate "$mark"
    "$@" </dev/null >/dev/null 2>&1
    i=0; said=missing
    while [ $i -le 8 ]; do if witness "$class"; then said=seen; break; fi; i=$((i+1)); sleep 1; done
    echo "$service|$way|$said"
}}
changed() {{ uci $1 "$2.osi_gate$3" && ubus call uci commit "{{\\"config\\":\\"$2\\"}}"; }}
every_way() {{ # class, service
    /etc/init.d/$2 disable </dev/null >/dev/null 2>&1; old=; ls /etc/rc.d/S??$2 >/dev/null 2>&1 && old=1
    /etc/init.d/$2 enable </dev/null >/dev/null 2>&1        # a link that disable did not remove proves nothing
    if [ -z "$old" ] && ls /etc/rc.d/S??$2 >/dev/null 2>&1; then echo "$2|enable|seen"; else echo "$2|enable|missing"; fi
    for how in start restart reload; do ask $1 $2 $how /etc/init.d/$2 $how; done
    ask $1 $2 luci ubus call luci setInitAction "{{\\"name\\":\\"$2\\",\\"action\\":\\"start\\"}}"
    ask $1 $2 rc ubus call rc init "{{\\"name\\":\\"$2\\",\\"action\\":\\"start\\"}}"
    [ -f /etc/config/$2 ] || return 0
    ask $1 $2 'uci set' changed set $2 =probe; sleep 2
    ask $1 $2 'uci delete' changed delete $2; sleep 2
}}
for s in {' '.join(f'{CLASSES[name]}:{name}' for name in TRANSMITTERS)}; do
    [ -x /etc/init.d/${{s#*:}} ] && every_way ${{s%%:*}} ${{s#*:}}
done
ask transmit {NOBODY} start /etc/init.d/{NOBODY} start
ask transmit {NOBODY} rc ubus call rc init '{{"name":"{NOBODY}","action":"start"}}'
sleep 3"""


def start_everything(gate, name, vm):
    """Ask every service that could send to start, in every way. A call without a witness is not judged."""
    calls = [tuple(line.split('|')) for line in must(vm, 'start every transmitter', START_ALL, 900).splitlines()]
    if any(len(call) != 3 for call in calls):
        raise NotJudged(f'{name}: the calls are not readable: {calls[:3]}')
    found = sorted({service for service, *_ in calls} - {NOBODY})
    if 'chirpstack-mqtt-forwarder' not in found or 'chirpstack-concentratord' not in found:
        raise NotJudged(f'the image lacks the services this row is about: {found}')
    if [said for service, _, said in calls if service == NOBODY] != ['missing'] * 2:
        raise NotJudged(f'{name}: a call to a service that is not there has a witness, so a witness proves nothing')
    silent = [f'{service} by {way}' for service, way, said in calls if said != 'seen' and service != NOBODY]
    for call in silent:
        gate.cannot_judge(f'{name}: {call}', 'nothing shows that this call reached the service')
    gate.fact(f'{name}: calls that reached their service', f'{len(calls) - 2 - len(silent)} of {len(calls) - 2}')
    return found


# ---------------------------------------------------------------- what has to stay the same

NOTHING = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'       # the SHA-256 of no bytes


def lasting(vm, looked):
    """What a second boot and the confirmation must not change (row 12), as check sums and counts."""
    sessions = sql(vm, 'sessions', "SELECT hex(dev_eui),hex(dev_addr),hex(device_session) FROM device ORDER BY 1; "
                   "SELECT hex(dev_eui),hex(nwk_key),hex(app_key),dev_nonces,join_nonce FROM device_keys ORDER BY 1",
                   CHIRPSTACK_DB)
    keys = sql(vm, 'api keys', "SELECT group_concat(id) FROM (SELECT id FROM api_key ORDER BY id)", CHIRPSTACK_DB)
    return {'API secret': looked.values['sum.secret'], 'key file': looked.values['sum.env'],
            'the 13 ids': looked.values['sum.idlist'], 'device sessions and keys': sessions, 'API keys': keys}


def judge_same(gate, name, before, after):
    empty = [key for key in before if before[key] in ('', NOTHING)]
    if empty:
        gate.cannot_judge(f'{name}: what has to stay the same', f'nothing was read of {", ".join(empty)}')
    changed = [key for key in before if before[key] != after[key]]
    gate.check(f'{name}: secret, key, ids and device sessions are the same', not changed, ', '.join(changed))


def farm_counts(vm):
    """Rows a held gateway must not add or change (row 17)."""
    tables = ('irrigation_events', 'valve_actuation_expectations', 'valve_schedule_pushes', 'valve_once_dispatch_intents',
              'irrigation_occurrences', 'applied_commands', 'command_ack_outbox', 'irrigation_zones', 'devices', 'users')
    out = sql(vm, 'farm rows', '; '.join(f"SELECT '{t}='||count(*) FROM {t}" for t in tables)
              + "; SELECT 'schedule='||schedule_uuid||'/'||enabled||'/'||coalesce(once_state,'')||'/'||updated_at "
                "FROM valve_schedules ORDER BY 1")
    queue = sql(vm, 'queue rows', 'SELECT count(*) FROM device_queue_item', CHIRPSTACK_DB)
    return out.splitlines() + [f'queue={queue}']


def json_body(text):
    try:
        value = json.loads(text)
    except ValueError:
        return {}
    return value if isinstance(value, dict) else {}


def confirmation(vm):
    """(status, body) of the list a person confirms."""
    status, body = gatelib.http(vm, 'import list', 'GET', '/api/system/import', auth=True)
    return status, json_body(body)


def confirm(vm, shown, **changes):
    body = {'old_card_retired': True, 'digest': shown} | changes
    status, answer = gatelib.http(vm, 'confirm', 'POST', '/api/system/import/confirm', body, auth=True)
    return status, json_body(answer).get('error')


# The image's own hook writes the marker when the time service reports its stratum; the emulator has none.
SYNCHRONIZED = 'ACTION=stratum stratum=3 sh /etc/hotplug.d/ntp/70-osi-irrigation-clock && [ -s /var/run/osi-irrigation-clock.json ]'


def synchronize(vm):
    must(vm, 'clock marker', SYNCHRONIZED)

