#!/usr/bin/env python3
"""Gate 2: a blank card, in the order a farmer meets it.

First boot without a radio and its own storage restart; dashboard and first
account before ChirpStack is provisioned; radio switched on as the settings
page does it; restarts counted until provisioning is complete; one simulated
uplink stored.
"""
import json
import re
import secrets
import sys

import gatelib
from gatelib import BOARDS, CHIRPSTACK_DB, Gate, PROVISIONED, ask, http, must, sql

USER = 'gate-admin'
SENSOR = 'A840410000000002'
EARLY_SENSOR = 'A840410000000003'
MAX_RESTARTS = 4
SEED = 'file:/rom/usr/share/db/farming.db?immutable=1'
ENV_FILE = '/srv/node-red/.chirpstack.env'
# fresh_catalog.go: three applications and ten device profiles.
APPLICATIONS, PROFILES = '3', '10'
IDS = ('app_sensors', 'app_actuators', 'app_field_tester', 'profile_kiwi', 'profile_sdi12', 'profile_strega',
       'profile_lsn50', 'profile_clover', 'profile_rak10701', 'profile_s2120')


def bootstrap_lines(vm):
    """What osi-bootstrap logged in this boot. The log is in memory and ends with the boot."""
    out = ask(vm, 'bootstrap log', "logread | grep 'osi-bootstrap: ' | sed 's/.*osi-bootstrap: //'")[1]
    return [line for line in out.splitlines() if line.strip()]


def login(vm, password, name=USER):
    status, kept = http(vm, 'login', 'POST', '/auth/login', {'username': name, 'password': password}, keep='token')
    return status == 200 and kept == 'kept'


def growth(gate, vm, grew):
    state = ask(vm, 'growth state', 'ls /etc/osi-rootfs-grow* 2>/dev/null; df -k /overlay | tail -1')[1]
    gate.fact('restarts by itself on the first boot (storage growth)', int(grew))
    gate.check('the storage growth restarts the gateway once and finishes',
               grew and '/etc/osi-rootfs-grow.partitioned' in state and 'needs-resize' not in state, state)


def dashboard(gate, vm, password):
    """Before ChirpStack is provisioned: database, page, first account."""
    if not gate.check('the dashboard server answers before a radio is configured', gatelib.wait_api(vm)):
        return False
    provisioned = ask(vm, 'provisioned', PROVISIONED)[0] == 0
    gate.check('ChirpStack is not provisioned without a radio', not provisioned)
    head = 'SELECT max(version) FROM schema_migrations'
    seed = must(vm, 'seed head', f"sqlite3 -readonly '{SEED}' '{head}'")
    gate.check('the database was created at the version of the image',
               sql(vm, 'database head', head) == seed != '', f'migration {seed}')
    gate.check('the database is intact', sql(vm, 'integrity', 'PRAGMA integrity_check') == 'ok')
    gate.check('the database starts without an account', sql(vm, 'accounts', 'SELECT count(*) FROM users') == '0')

    for label, base in (('port 1880', 'http://127.0.0.1:1880'), ('nginx', 'https://127.0.0.1')):
        status, page = http(vm, f'login page {label}', 'GET', '/gui/', base=base)
        gate.check(f'the dashboard page opens through {label}', status == 200 and '<html' in page.lower(), status)
    gate.fact('answer of port 80 for /gui/', http(vm, 'port 80', 'GET', '/gui/', base='http://127.0.0.1', show=False)[0])

    me = http(vm, 'me without login', 'GET', '/api/me', show=False)[0]
    gate.check('nginx passes the login refusal on', me == 401, me)
    account = {'username': USER, 'password': password}
    first = http(vm, 'first account', 'POST', '/auth/register', account)[0]
    gate.check('the first account can be created before provisioning', first == 201, first)
    second = http(vm, 'second account', 'POST', '/auth/register', {**account, 'username': 'gate-second'})[0]
    gate.check('a second registration is refused', second == 403, second)
    gate.check('exactly one account exists and it is an administrator',
               sql(vm, 'account rows', "SELECT count(*)||'/'||sum(role='admin') FROM users") == '1/1')
    wrong = http(vm, 'wrong password', 'POST', '/auth/login', {**account, 'password': password[::-1] + 'x'})[0]
    gate.check('a wrong password is refused', wrong == 401, wrong)
    if not gate.check('the first account can log in through nginx', login(vm, password)):
        return False
    me = http(vm, 'me', 'GET', '/api/me', auth=True, show=False)[0]
    return gate.check('the login is accepted by the API', me == 200, me)


def radio_and_restarts(gate, vm, password, region):
    """Switch the radio on and restart like the dashboard's button until provisioning is complete."""
    lines = {'boot after the storage restart': bootstrap_lines(vm)}
    status, answer = http(vm, 'device before provisioning', 'POST', '/api/devices',
                          {'deveui': EARLY_SENSOR, 'type_id': 'DRAGINO_LSN50', 'name': 'Too early',
                           'appkey': secrets.token_hex(16)}, auth=True)
    gate.fact('adding a sensor before provisioning', f'HTTP {status} {answer[:300]}')

    if not gatelib.identity_from_radio(vm, gate, region):
        return False
    status, stats = http(vm, 'stats after radio', 'GET', '/api/system/stats', auth=True)
    # The attempt belongs to the boot (S99osi-bootstrap has no trigger on the identity).
    ask(vm, 'wait after radio', 'sleep 45', 120)
    waiting = ask(vm, 'provisioned after radio', PROVISIONED)[0] != 0
    gate.fact('provisioning starts by itself once the radio answers', 'no' if waiting else 'yes')

    restarts = 0
    while ask(vm, 'provisioned now', PROVISIONED)[0] and restarts < MAX_RESTARTS:
        if not login(vm, password):
            gate.check('login before the restart', False)
            return False
        status, _ = http(vm, 'reboot button', 'POST', '/api/system/reboot', {}, auth=True, show=False)
        if not gate.check('the dashboard restarts the gateway', status == 200, status):
            return False
        gatelib.restarted(vm)
        restarts += 1
        if not gate.check(f'the dashboard server answers after restart {restarts}', gatelib.wait_api(vm)):
            return False
        lines[f'boot after restart {restarts}'] = bootstrap_lines(vm)
    (gate.out/'osi-bootstrap.log').write_text(''.join(f'{boot}: {line}\n' for boot, ls in lines.items() for line in ls))
    gate.keep(gate.out/'osi-bootstrap.log')
    retries = [f'{boot}: {line}' for boot, ls in lines.items() for line in ls if 'will retry next boot' in line]
    gate.fact('restarts after the radio was switched on', restarts)
    gate.fact('"will retry next boot" lines', retries)
    complete = any('provisioning complete' in line for ls in lines.values() for line in ls)
    if not gate.check(f'provisioning completes within {MAX_RESTARTS} restarts',
                      complete and ask(vm, 'provisioned at the end', PROVISIONED)[0] == 0,
                      f'{restarts} restarts, {len(retries)} retry lines'):
        return False
    restart_hint(gate, vm, restarts, answer, stats)
    return True


def restart_hint(gate, vm, restarts, answer, stats):
    """Does anything the user sees after switching the radio on ask for a restart?"""
    page = ask(vm, 'settings page words', "grep -hioE '.{0,60}(restart|reboot).{0,60}' "
               '/www/luci-static/resources/chirpstack-concentratord.js '
               '/www/luci-static/resources/view/chirpstack/concentratord.js')[1]
    texts = ask(vm, 'dashboard words', "grep -hiE 'restart|reboot' /usr/lib/node-red/gui/locales/en/*.json")[1]
    try:
        banner = json.loads(stats).get('restartPending')
    except (ValueError, AttributeError):
        banner = 'unreadable'
    asks = re.compile('restart|reboot', re.I)
    told = [name for name, text in (('the radio settings page', page), ('the answer to adding a sensor', answer))
            if asks.search(text)]
    gate.fact('restart texts in the dashboard', [t.strip()[:160] for t in texts.splitlines()])
    gate.fact('pending-restart banner after the radio was switched on', banner)
    gate.fact('the user interface asks for a restart after switching the radio on', ', '.join(told) or 'no')
    if restarts and not told:
        gate.finding(f'the gateway needs {restarts} restart(s) after the radio is switched on and neither the radio '
                     'settings page nor the answer to adding a sensor says so')


def provisioned_content(gate, vm):
    counts = must(vm, 'chirpstack rows', f"""for t in tenant application device_profile gateway; do
sqlite3 -readonly {CHIRPSTACK_DB} "SELECT count(*) FROM $t"; done | tr '\\n' ' '""")
    gate.check('ChirpStack holds one tenant, three applications, ten profiles and the gateway',
               counts.split() == ['1', APPLICATIONS, PROFILES, '1'], counts)
    eui = must(vm, 'gateway eui', 'uci get osi-server.cloud.device_eui').upper()
    radio = sql(vm, 'chirpstack gateway', 'SELECT hex(gateway_id) FROM gateway', CHIRPSTACK_DB).upper()
    gate.check('the gateway in ChirpStack is this gateway', re.fullmatch('[0-9A-F]{16}', eui) and eui == radio)
    ids = {}
    for name in IDS:
        uci = ask(vm, f'uci {name}', f'uci -q get osi-server.cloud.chirpstack_{name}')[1]
        env = ask(vm, f'env {name}', f"sed -n 's/^CHIRPSTACK_{name.upper()}=//p' {ENV_FILE}")[1].strip('"\'')
        ids[name] = (uci, env)
    wrong = [n for n, (uci, env) in ids.items() if not re.fullmatch('[0-9a-f-]{36}', uci) or uci != env]
    gate.check('the ten ChirpStack ids are stored and agree', not wrong, ', '.join(wrong))


def uplink(gate, vm, region, override):
    """Add a sensor, join it by radio and find its reading in the farm database."""
    profile = sql(vm, 'profile region', 'SELECT DISTINCT region FROM device_profile', CHIRPSTACK_DB)
    gate.fact('region of the provisioned device profiles', profile)
    if profile != region:
        # chirpstack/src/uplink/join.rs:229 refuses a join from another region.
        if not override:
            gate.cannot_judge('one simulated uplink is stored',
                              f"the image provisions {profile} and the {gate.board.name} radio model runs {region} only; "
                              '--rewrite-profile-region lets the harness change the profiles')
            return
        gate.deviation(f'the harness changed the device profiles from {profile} to {region}; '
                       'the uplink is not evidence for the region the image provisions')
        must(vm, 'rewrite profiles', f"""/etc/init.d/chirpstack stop; sleep 3
sqlite3 {CHIRPSTACK_DB} "UPDATE device_profile SET region='{region}'" && /etc/init.d/chirpstack start
for i in $(seq 1 60); do curl -sf --max-time 3 -o /dev/null http://127.0.0.1:8080 && exit 0; sleep 2; done; exit 1""", 300)
    from lorawan import LoRaWAN10
    from radio_suite import LSN50, Channel, Radio
    channel = Channel({'EU868': 868100000, 'US915': 902300000}[region], 125000, 7)
    key = secrets.token_bytes(16)
    status, answer = http(vm, 'add sensor', 'POST', '/api/devices',
                          {'deveui': SENSOR, 'type_id': 'DRAGINO_LSN50', 'name': 'Gate sensor', 'appkey': key.hex()},
                          auth=True)
    if not gate.check('a sensor can be added', status in (200, 201), status if status in (200, 201) else
                      f'{status} {answer[:300]}'):
        return
    air = Radio(vm.radio)
    air.begin_case()
    joined = False
    for nonce in (1, 2, 3):
        session = LoRaWAN10(bytes(8), bytes.fromhex(SENSOR), key, devnonce=nonce)
        air.send(session.join_request(), channel)
        try:
            session.accept_join(air.receive(150, lambda p: p[:1] == b'\x20'))
        except (TimeoutError, ValueError) as error:
            print(f'     join attempt {nonce}: {error}')
            continue
        joined = True
        break
    if not gate.check('the simulated sensor joins', joined):
        return
    air.send(session.uplink(LSN50, 1, fport=11), channel)
    stored = gatelib.poll(lambda: sql(vm, 'stored uplink', 'SELECT count(*) FROM watermark_readings '
                                      f"WHERE upper(deveui)='{SENSOR}' AND soil_temp_c=12.5") == '1', 90, 3)
    gate.check('one simulated uplink is stored', stored, 'soil temperature 12.5 in watermark_readings')


def judge(gate, vm, override=False, first_boot=gatelib.first_boot, send=uplink):
    password = secrets.token_urlsafe(18)
    region = gatelib.radio_region(gate.board)
    growth(gate, vm, first_boot(vm))
    if not dashboard(gate, vm, password) or not radio_and_restarts(gate, vm, password, region):
        return
    provisioned_content(gate, vm)
    if gate.check('the first account can log in after provisioning', login(vm, password)):
        send(gate, vm, region, override)


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--rewrite-profile-region', action='store_true',
                   help='when the radio model cannot run the region the image provisions, change the profiles '
                        'in the guest; recorded as a deviation')
    a = p.parse_args(argv)

    def body(gate):
        vm = gatelib.start_guest(gate, a)
        try:
            judge(gate, vm, a.rewrite_profile_region)
        finally:
            gatelib.stop_guest(vm)
    return Gate('2 fresh boot', BOARDS[a.board], a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
