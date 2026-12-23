"""What gate 4 asks a gateway that boots an imported card, and what the answers have to be.

look() is one reading of the whole import: holds, manifest name, processes that ran since the console answered, the
OSI_IMPORT lines of this boot and check sums of what must not change. The scripts run in the image's BusyBox.
"""
from collections import namedtuple
import json
import sys
import time

import gatelib
from gatelib import CHIRPSTACK_DB, NotJudged, must, sql
import import_contract as contract
import import_farm as farm

sys.path.insert(0, str(gatelib.RASPI5))
from radio_suite import Radio, RF_RECEIPT_CHANNEL  # noqa: E402

SEEN = '/tmp/osi-gate-seen'
SHELLS = {'sh', 'ash', 'busybox', 'bash', 'qemu-aarch64-static'}
IMPORTER = 'chirpstack import-device-profiles'
BOOT_SECONDS = 900          # a console that answers to "init complete", with ChirpStack's migration in it
QUIET = 20                  # how long no further import line may come

# One line per program and its first words, from the moment the console answers, which is before the init scripts.
SAMPLE = f"""[ -e {SEEN} ] && exit 0
: >{SEEN}
( while :; do ps w | awk 'NR>1 {{l=""; for (i=5; i<=NF && i<=12; i++) l=l" "$i; print l}}' >>{SEEN}
  sort -u {SEEN} >{SEEN}.new && mv {SEEN}.new {SEEN}; sleep 1; done ) >/dev/null 2>&1 </dev/null &"""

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
    return Look(card, contract.state(card), values, programs(seen), programs(now), contract.log(log))


def sample(vm):
    must(vm, 'sample processes', SAMPLE)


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


PROBE_FRAME = b'\x60\x01\x00\x00\x01OSI gate 4 probe'


def publish(vm, gateway, prefix='eu868'):
    """Another program on the gateway asks for a transmission past ChirpStack: straight to the command topic."""
    data = ''.join(f'\\{byte:03o}' for byte in direct_frame(gateway, PROBE_FRAME))
    must(vm, 'publish frame', f"printf '%b' '{data}' >/tmp/osi-gate-frame && mosquitto_pub -h 127.0.0.1 "
         f"-t '{prefix}/gateway/{gateway.lower()}/command/down' -f /tmp/osi-gate-frame", 60)


# Every way a person or the system starts a service, for each service that could send.
TRANSMITTERS = ('chirpstack-mqtt-forwarder', 'chirpstack-mqtt-forwarder-mesh', 'chirpstack-mqtt-forwarder-single',
                'chirpstack-udp-forwarder', 'chirpstack-udp-forwarder-single', 'chirpstack-gateway-mesh',
                'chirpstack-concentratord', 'chirpstack-device-profiles')
START_ALL = f"""for s in {' '.join(TRANSMITTERS)}; do
    [ -x /etc/init.d/$s ] || continue
    for how in enable start restart reload; do /etc/init.d/$s $how </dev/null >/dev/null 2>&1; done
    ubus call luci setInitAction "{{\\"name\\":\\"$s\\",\\"action\\":\\"start\\"}}" >/dev/null 2>&1
    ubus call rc init "{{\\"name\\":\\"$s\\",\\"action\\":\\"start\\"}}" >/dev/null 2>&1
    echo "$s"
done
for c in chirpstack-concentratord chirpstack-mqtt-forwarder chirpstack; do
    uci set $c.osi_gate=probe; uci commit $c; ubus call uci commit "{{\\"config\\":\\"$c\\"}}" >/dev/null 2>&1
    sleep 2; uci delete $c.osi_gate; uci commit $c; ubus call uci commit "{{\\"config\\":\\"$c\\"}}" >/dev/null 2>&1
done
sleep 3"""


def start_everything(vm):
    """Ask every service that could send to start, in every way; the services that exist."""
    found = must(vm, 'start every transmitter', START_ALL, 600).split()
    if 'chirpstack-mqtt-forwarder' not in found or 'chirpstack-concentratord' not in found:
        raise NotJudged(f'the image lacks the services this row is about: {found}')
    return found


# ---------------------------------------------------------------- what has to stay the same

def lasting(vm, looked):
    """What a second boot and the confirmation must not change (row 12), as check sums and counts."""
    sessions = sql(vm, 'sessions', "SELECT hex(dev_eui),hex(dev_addr),hex(device_session) FROM device ORDER BY 1; "
                   "SELECT hex(dev_eui),hex(nwk_key),hex(app_key),dev_nonces,join_nonce FROM device_keys ORDER BY 1",
                   CHIRPSTACK_DB)
    keys = sql(vm, 'api keys', "SELECT group_concat(id) FROM (SELECT id FROM api_key ORDER BY id)", CHIRPSTACK_DB)
    return {'API secret': looked.values['sum.secret'], 'key file': looked.values['sum.env'],
            'the 13 ids': looked.values['sum.idlist'], 'device sessions and keys': sessions, 'API keys': keys}


def judge_same(gate, name, before, after):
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

