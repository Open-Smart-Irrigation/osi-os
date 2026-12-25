#!/usr/bin/env python3
"""Gate 2: a blank card, in the order a farmer meets it.

First boot without a radio and its own storage restart; dashboard and first
account before ChirpStack is provisioned; no LuCI page that flashes or resets
the gateway; radio switched on as the settings page does it; one restart,
which completes the provisioning; the broker answers local clients alone;
Redis comes back after its process ends; the firewall refuses new IPv6
connections from public addresses alone; one simulated uplink stored.
"""
from contextlib import contextmanager
import json
import re
import secrets
import sys
import time

import gatelib
from gatelib import BOARDS, CHIRPSTACK_DB, Gate, NotJudged, OWN_PROFILES, OWN_REGIONS, PROVISIONED, REWRITE_REGION, ask, http, must, sql

USER = 'gate-admin'
SENSOR = 'A840410000000002'
EARLY_SENSOR = 'A840410000000003'
# One is right. A second one is tried to tell a slow image from one that never completes.
MAX_RESTARTS = 2
SEED = 'file:/rom/usr/share/db/farming.db?immutable=1'
ENV_FILE = '/srv/node-red/.chirpstack.env'
LUCI = 'https://127.0.0.1/cgi-bin/luci'
LUCI_COOKIES = '/tmp/osi-gate-luci'
FOOTER_TAG = '<footer class="mobile-hide">'       # the shipped one; the theme hides it up to 480 pixels only
HEARD = '/tmp/osi-gate-heard'
RADIO_PAGE = 'admin/chirpstack/concentratord/slot1'
FLASH_PAGE, OTHER_PAGE = 'admin/system/flash', 'admin/system/reboot'
CALLS_PAGE = 'admin/ubus'
LIST_CALL = '{"jsonrpc":"2.0","id":"init","method":"list"}'      # what LuCI sends on every page
NO_FLASH = '/usr/share/luci/menu.d/zz-osi-no-flash-page.json'
# The thirteen ids of edge/go/internal/provision/fresh_catalog.go:
# UCI option -> (ChirpStack table, name of its row).
IDS = {
    'app_sensors': ('application', 'OSI Sensors'),
    'app_actuators': ('application', 'OSI Actuators'),
    'app_field_tester': ('application', 'OSI Field Tester'),
    'profile_kiwi': ('device_profile', 'OSI KIWI Sensor'),
    'profile_strega': ('device_profile', 'OSI STREGA Valve'),
    'profile_strega_gen2': ('device_profile', 'OSI STREGA Valve Gen2'),
    'profile_lsn50': ('device_profile', 'OSI Dragino LSN50'),
    'profile_clover': ('device_profile', 'OSI CLOVER Sensor'),
    'profile_rak10701': ('device_profile', 'OSI RAK Field Tester'),
    'profile_s2120': ('device_profile', 'OSI SenseCAP S2120'),
    'profile_lorain': ('device_profile', 'OSI Aqua-Scope LoRain'),
    'profile_uc512': ('device_profile', 'OSI Milesight UC512'),
    'profile_sdi12': ('device_profile', 'OSI SDI-12 Soil Node'),
}


def bootstrap_lines(vm):
    """What osi-bootstrap logged in this boot, from the log in memory, which ends with the boot."""
    out = ask(vm, 'bootstrap log', "logread | grep 'osi-bootstrap: ' | sed 's/.*osi-bootstrap: //'")[1]
    return [line for line in out.splitlines() if line.strip()]


def login(vm, password, name=USER):
    status, kept = http(vm, 'login', 'POST', '/auth/login', {'username': name, 'password': password}, keep='token')
    return status == 200 and kept == 'kept'


def growth(gate, vm, grew):
    # S08osi-rootfs-resize grows the file system after the restart; the console answers before it has ended.
    start = time.monotonic()
    ended = gatelib.wait_until(vm, 'growth ended', '[ ! -e /etc/osi-rootfs-grow-needs-resize ]', 300)
    gate.fact('end of the storage growth after the console answers', f'{time.monotonic() - start:.0f} s' if ended else 'not in 300 s')
    state = ask(vm, 'growth state', 'ls /etc/osi-rootfs-grow* 2>/dev/null')[1]
    gate.fact('restarts by itself on the first boot (storage growth)', int(grew))
    gate.check('the storage growth restarts the gateway once and finishes',
               grew and '/etc/osi-rootfs-grow.partitioned' in state and 'needs-resize' not in state, state)
    storage(gate, vm)


def storage(gate, vm):
    """The card, its root partition and the file system on it have to be of one size."""
    values = must(vm, 'storage', """cat /sys/class/block/mmcblk0/size /sys/class/block/mmcblk0p2/start \\
/sys/class/block/mmcblk0p2/size; df -k /overlay | tail -1 | awk '{print $2}'""").split()
    if len(values) != 4 or not all(v.isdigit() for v in values):
        raise NotJudged(f'the storage sizes are not readable: {values}')
    disk, start, part = (int(v) * 512 for v in values[:3])
    files, card = int(values[3]) * 1024, (vm.work/'sd.img').stat().st_size
    gate.fact('storage in bytes', {'card': card, 'card in the guest': disk, 'root partition': part, 'file system': files})
    gate.check('the root partition ends where the card ends', disk == card == start + part,
               f'card {card}, partition {start} to {start + part}')
    # The SquashFS in front of it and ext4's own tables take a few percent of the partition.
    gate.check('the writable file system fills the root partition', part * 0.9 <= files <= part,
               f'{files} of {part} bytes, {files / part:.0%}')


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


def luci_page(vm, label, page):
    """(HTTP status, the view the page loads or LuCI's line that it has no such page).

    The page itself carries the session's token, so it stays out of the serial log.
    """
    out = ask(vm, label, f"""umask 077
curl -sk --max-time 90 -b {LUCI_COOKIES} -o /tmp/osi-gate-reply -w '%{{http_code}}' {LUCI}/{page}; echo
grep -oE "instantiateView\\('[^']*'\\)|No page is registered at '[^']*'" /tmp/osi-gate-reply
rm -f /tmp/osi-gate-reply""", 120)[1]
    status, _, text = out.partition('\n')
    return status, text.strip()


def luci_entries(menu, above=''):
    """{address: action} of what LuCI serves with this login.

    LuCI hands out hidden entries too, marked "satisfied": false. It answers no
    request at or below one (dispatcher.uc, resolve_page), and its own menu
    leaves them out (ui.js, getChildren).
    """
    out = {}
    for name, node in (menu.get('children') or {}).items():
        if node.get('satisfied') is not False:
            out[above + name] = json.dumps(node.get('action'))
            out |= luci_entries(node, f'{above}{name}/')
    return out


def luci_login(vm):
    """'' and a cookie file in the guest, or why there is none.

    root has no password in the image; LuCI answers a good login with a redirect and a cookie.
    """
    status, _, cookie = ask(vm, 'luci login', f"""umask 077
rm -f {LUCI_COOKIES}
code=$(curl -sk --max-time 90 -c {LUCI_COOKIES} -o /dev/null -w '%{{http_code}}' -d luci_username=root -d luci_password= {LUCI}/)
echo "$code"
if [ "$code" = 302 ] && grep -q sysauth {LUCI_COOKIES}; then echo cookie; else rm -f {LUCI_COOKIES}; fi""", 120)[1].partition('\n')
    return '' if (status, cookie.strip()) == ('302', 'cookie') else f'the login to LuCI failed: HTTP {status}'


@contextmanager
def luci_logout(gate, vm):
    """Remove the cookie file on every way out. An earlier error stays the one that is reported."""
    try:
        yield
    finally:
        try:
            code, text = ask(vm, 'luci logout', f'rm -f {LUCI_COOKIES}; [ ! -e {LUCI_COOKIES} ]')
        except Exception as error:
            code, text = 1, str(error)
        if code:
            gate.cannot_judge('the LuCI login of the gate is removed', text or f'{LUCI_COOKIES} is still there')


def gateway_id_on_page(gate, vm):
    """The card sheet: after Save & Apply the reloaded radio page shows the Gateway ID at the bottom."""
    name = 'the radio page shows the ID of this gateway at the bottom'
    want = f"200\nGateway ID: {must(vm, 'gateway eui', 'uci get osi-server.cloud.device_eui')}".upper()
    failed = luci_login(vm)
    if failed:
        gate.cannot_judge(name, failed)
        return

    def page():
        # The page carries the session's token, so only the line of its footer leaves the guest. A footer inside a
        # comment or with any other opening tag than the shipped one, for example a hidden one, does not count.
        return ask(vm, 'luci radio page', f"""umask 077
curl -sk --max-time 90 -b {LUCI_COOKIES} -o /tmp/osi-gate-reply -w '%{{http_code}}' {LUCI}/{RADIO_PAGE}; echo
sed -e 's/<!--.*-->//g' -e '/<!--/,/-->/d' /tmp/osi-gate-reply |
    sed -n '/^[[:space:]]*{FOOTER_TAG}[[:space:]]*$/,/<\\/footer>/s/.*\\(Gateway ID: [^/<]*\\).*/\\1/p'
rm -f /tmp/osi-gate-reply""", 120)[1].strip()
    # A person reloads the page until the radio service answers.
    seen = []
    with luci_logout(gate, vm):
        gatelib.poll(lambda: seen.append(page()) or seen[-1].upper() == want, 60, 5)
    if seen[-1].startswith('000'):
        gate.cannot_judge(name, 'LuCI does not answer')
    else:
        gate.check(name, seen[-1].upper() == want, f'{seen[-1]!r} after {len(seen)} tries')


def luci_pages(gate, vm):
    """What LuCI must not serve. Its "Backup / Flash Firmware" flashes or resets the gateway; both lose the farm data."""
    names = ('LuCI does not serve the page that flashes or resets the gateway', 'the LuCI menu does not offer that page',
             'nginx does not serve /ubus')
    failed = luci_login(vm)
    if failed:
        for name in names:
            gate.cannot_judge(name, failed)
        return
    with luci_logout(gate, vm):
        judge_flash_page(gate, vm, names)
        judge_calls(gate, vm, names[2])


def judge_calls(gate, vm, name):
    """The same request goes to LuCI's own page, which has to answer it, and to /ubus."""
    out = ask(vm, 'luci calls', f"""umask 077
for page in {LUCI}/{CALLS_PAGE} https://127.0.0.1/ubus; do
curl -sk --max-time 60 -b {LUCI_COOKIES} -H 'Content-Type: application/json' --data '{LIST_CALL}' \\
    -o /tmp/osi-gate-reply -w '%{{http_code}} ' "$page"; grep -c '"result"' /tmp/osi-gate-reply
rm -f /tmp/osi-gate-reply; done; true""", 180)[1]
    own, _, direct = out.partition('\n')
    if own != '200 1':
        gate.cannot_judge(name, f'LuCI does not answer the request on its own page either: {own!r}')
    elif direct.startswith('000'):
        gate.cannot_judge(name, 'no answer from nginx')
    else:
        gate.check(name, direct.split(' ')[0] == '404', f'HTTP status and results: {direct}')


def judge_flash_page(gate, vm, names):
    there = ask(vm, 'no flash file', f'[ -s {NO_FLASH} ]')[0] == 0
    why = '' if there else f'; the image has no {NO_FLASH}, the file that hides the page (added with da784e87e)'

    control = luci_page(vm, 'luci reboot page', OTHER_PAGE)
    status, text = luci_page(vm, 'luci flash page', FLASH_PAGE)
    if control != ('200', "instantiateView('system/reboot')"):
        gate.cannot_judge(names[0], f'the same login does not get {OTHER_PAGE} either: {control}')
    elif status == '200' or (status, text) == ('404', f"No page is registered at '/{FLASH_PAGE}'"):
        gate.check(names[0], status == '404', f'HTTP {status} {text}{why}')
    else:
        gate.cannot_judge(names[0], f'neither the page nor "no such page": HTTP {status} {text}')

    raw = ask(vm, 'luci menu', f'curl -sk --max-time 90 -b {LUCI_COOKIES} {LUCI}/admin/menu', 120)[1]
    try:
        entries = luci_entries(json.loads(raw))
    except (ValueError, AttributeError) as error:
        gate.cannot_judge(names[1], f'the menu is not readable: {error}')
        return
    if OTHER_PAGE not in entries:
        gate.cannot_judge(names[1], f'the menu of the same login does not offer {OTHER_PAGE} either')
        return
    # Under its own address or under another one that leads to it, however the path is written. LuCI names the
    # work "flash" in its view, its old controller and its permissions.
    leads = [address for address, action in entries.items() if re.search('flash|sysupgrade', address + action, re.I)]
    gate.check(names[1], not leads, ', '.join(leads) + why if leads else f'{len(entries)} other entries')


def radio_and_restarts(gate, vm, password, region):
    """Switch the radio on and restart once with the dashboard's button; that has to complete the provisioning."""
    lines = {'boot after the storage restart': bootstrap_lines(vm)}
    status, answer = http(vm, 'device before provisioning', 'POST', '/api/devices',
                          {'deveui': EARLY_SENSOR, 'type_id': 'DRAGINO_LSN50', 'name': 'Too early',
                           'appkey': secrets.token_hex(16)}, auth=True)
    gate.fact('adding a sensor before provisioning', f'HTTP {status} {answer[:300]}')

    if not gatelib.identity_from_radio(vm, gate, region):
        return False
    gateway_id_on_page(gate, vm)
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
    complete = (any('provisioning complete' in line for ls in lines.values() for line in ls)
                and ask(vm, 'provisioned at the end', PROVISIONED)[0] == 0)
    # The owner's ruling: provisioning stays at boot only and the card sheet asks for this one restart.
    gate.check('exactly one restart after the radio is switched on completes the provisioning',
               complete and restarts == 1,
               f'{"complete" if complete else "not complete"} after {restarts}, {len(retries)} retry lines')
    return complete


def provisioned_content(gate, vm):
    counts = must(vm, 'chirpstack rows', f"""for t in tenant application '{OWN_PROFILES}' gateway; do
sqlite3 -readonly {CHIRPSTACK_DB} "SELECT count(*) FROM $t"; done | tr '\\n' ' '""")
    tables = [table for table, _ in IDS.values()]
    gate.check('ChirpStack holds one tenant, three applications, ten profiles and the gateway',
               counts.split() == ['1', str(tables.count('application')), str(tables.count('device_profile')), '1'], counts)
    eui = must(vm, 'gateway eui', 'uci get osi-server.cloud.device_eui').upper()
    radio = sql(vm, 'chirpstack gateway', 'SELECT hex(gateway_id) FROM gateway', CHIRPSTACK_DB).upper()
    gate.check('the gateway in ChirpStack is this gateway', re.fullmatch('[0-9A-F]{16}', eui) and eui == radio)
    # ChirpStack keeps an id as text or as a blob, depending on its version.
    rows = sql(vm, 'chirpstack ids', ' UNION ALL '.join(
        f"SELECT '{table}/'||name||'='||CASE typeof(id) WHEN 'blob' THEN lower(hex(id)) "
        f"ELSE replace(lower(id),'-','') END FROM {rows}" for table, rows in (('application', 'application'),
                                                                               ('device_profile', OWN_PROFILES))), CHIRPSTACK_DB)
    held = [row.rpartition('=')[::2] for row in rows.splitlines()]
    wrong, seen = [], []
    for name, row in IDS.items():
        uci = ask(vm, f'uci {name}', f'uci -q get osi-server.cloud.chirpstack_{name}')[1]
        env = ask(vm, f'env {name}', f"sed -n 's/^CHIRPSTACK_{name.upper()}=//p' {ENV_FILE}")[1].strip('"\'')
        seen.append(uci)
        if (not re.fullmatch('[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}', uci) or uci != env
                or [i for key, i in held if key == '/'.join(row)] != [uci.replace('-', '')]):
            wrong.append(name)
    gate.check('the thirteen ChirpStack ids are stored, differ and name their own rows',
               not wrong and len(set(seen)) == len(IDS), ', '.join(wrong) or f'{len(set(seen))} different ids')


# Program -> the connections it keeps to the broker: ChirpStack has one for its integration and one for its region.
CLIENTS = {'chirpstack': 2, 'chirpstack-mqtt-forwarder': 1, 'osi-edge': 1}


def broker(gate, vm):
    """Port 1883 on each address of the gateway. The dashboard's port on the same address shows that it is reachable."""
    names = ('the broker accepts local clients', 'the broker refuses every other address',
             'every client of the broker is connected')
    out = ask(vm, 'broker addresses', """for a in 127.0.0.1 $(ip addr show scope global | sed -n 's/^ *inet6\\{0,1\\} \\([^/ ]*\\).*/\\1/p'); do
case $a in *:*) url="[$a]" ;; *) url=$a ;; esac
page=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://$url:1880/gui/")
said=$(mosquitto_pub -h "$a" -t osi-gate/reach -m x 2>&1 </dev/null) && said=accepted
echo "$a $page $said"; done; true""", 180)[1]
    rows = [line.split(' ', 2) for line in out.splitlines() if line.count(' ') >= 2]
    said = {address: text for address, page, text in rows if page == '200'}
    local = said.pop('127.0.0.1', None)
    gate.check(names[0], local == 'accepted', f'127.0.0.1: {local}')
    refused = {address for address, text in said.items() if 'refused' in text}
    if 'accepted' in said.values() or (said and refused == set(said)):
        gate.check(names[1], refused == set(said), '; '.join(f'{a}: {text}' for a, text in said.items()))
    else:
        gate.cannot_judge(names[1], f'no address with a clear answer: {out!r}')

    def missing():
        # netstat cuts the names short, so each program is named by its process.
        seen[:] = ask(vm, 'broker clients', '''netstat -tnp 2>/dev/null |
awk '$5 == "127.0.0.1:1883" && $6 == "ESTABLISHED" { print $7 + 0 }' |
while read -r pid; do path=$(readlink "/proc/$pid/exe"); echo "${path##*/}"; done; true''')[1].split()
        return [name for name, count in CLIENTS.items() if seen.count(name) < count]
    seen = []
    gatelib.poll(lambda: not missing(), 60, 3)
    gate.check(names[2], not missing(), ', '.join(sorted(seen)) or 'none')


def redis(gate, vm):
    """Before the uplink on purpose: ChirpStack then has to receive it with the Redis that was started again."""
    name = 'Redis is started again after its process ends'
    out = ask(vm, 'redis again', """old=$(pidof redis-server); chirpstack=$(pidof chirpstack)
[ "$(redis-cli ping 2>&1)" = PONG ] && kill -9 $old || { echo 'no Redis to stop'; exit 0; }
for second in $(seq 1 40); do sleep 1; new=$(pidof redis-server)
[ -n "$new" ] && [ "$new" != "$old" ] && [ "$(redis-cli ping 2>&1)" = PONG ] && break; new=none; done
[ "$(pidof chirpstack)" = "$chirpstack" ] && same=yes || same=no
echo $new $second $same""", 120)[1]
    if not re.fullmatch(r'(\d+|none) \d+ (yes|no)', out):
        gate.cannot_judge(name, out or 'no answer')
        return
    new, seconds, same = out.split(' ')
    gate.check(name, new != 'none', f'after {seconds} s' if new != 'none' else f'not within {seconds} s')
    gate.fact('ChirpStack kept running while Redis was away', same)


# Addresses only this row uses: (the guest's, another machine's). 2001:db8::/32 is kept for examples and counts as public here.
PUBLIC, PRIVATE = ('2001:db8:5::15', '2001:db8:5::9'), ('fd05::15', 'fd05::9')
IPV4 = ('192.0.2.15', '192.0.2.9')
PORTS = (22, 1880)


def senders(gate, vm):
    """New connections over the cable from a public and a private IPv6 address and from IPv4, and the rules as they run."""
    names = ('new IPv6 connections from public addresses are refused', 'private IPv6 and IPv4 senders are accepted')
    code, out = ask(vm, 'cable addresses', f"""set -e
dev=$(ubus call network.interface.lan status | jsonfilter -e '@.l3_device')
for a in {PUBLIC[0]} {PRIVATE[0]}; do ip -6 addr add $a/64 dev $dev nodad; done
cat /sys/class/net/$dev/address""")
    if code or not re.fullmatch(r'([0-9a-f]{2}:){5}[0-9a-f]{2}', out):
        for name in names:
            gate.cannot_judge(name, f'the guest did not take the two addresses: {out!r}')
    else:
        gate.allow('test bench', 'the harness gave the guest one more public and private IPv6 address for this row')
        said = vm.from_the_cable(out, [(theirs, ours, port) for ours, theirs in (PUBLIC, PRIVATE, IPV4) for port in PORTS])
        text = '; '.join(f'{source} to {port}: {answer or "no answer"}' for (source, port), answer in said.items())
        for name, wanted, chosen in ((names[0], 'refused', (PUBLIC,)), (names[1], 'accepted', (PRIVATE, IPV4))):
            answers = [said[theirs, port] for _, theirs in chosen for port in PORTS]
            if None in answers and set(answers) <= {None, wanted}:
                gate.cannot_judge(name, text)
            else:
                gate.check(name, set(answers) == {wanted}, text)
    ask(vm, 'cable addresses away', f"""dev=$(ubus call network.interface.lan status | jsonfilter -e '@.l3_device')
for a in {PUBLIC[0]} {PRIVATE[0]}; do ip -6 addr del $a/64 dev $dev; done; true""")
    rules = ask(vm, 'firewall rules', 'nft list chain inet fw4 input; nft list chain inet fw4 input_lan')[1]
    order = [rules.find(text) for text in ('iifname "tailscale0" accept', 'jump input_lan', 'fc00::/7', 'jump accept_from_lan')]
    gate.check('Tailscale is accepted before the rules of the zone lan', -1 not in order and order == sorted(order), f'{order}')
    out = ask(vm, 'firewall check', 'fw4 check 2>&1 | tail -n 1')[1]
    gate.check("the image's own nft takes the rules of the running gateway", out == 'Ruleset passes nftables check.', out)


def lost_uplink(gate, vm, received):
    """Keep where a frame that was not stored was last seen: the card is gone after the run."""
    parts = [('Concentratord', received)]
    for label, script in (
            ('events ChirpStack published', f"cut -c1-1500 {HEARD} | sed 's/\"payloadCodecScript.*//' | tail -n 20"),
            ('device in ChirpStack', f"sqlite3 -readonly -header {CHIRPSTACK_DB} \"SELECT hex(dev_eui) dev_eui, last_seen_at, dr, "
                                     "is_disabled, skip_fcnt_check, hex(dev_addr) dev_addr FROM device\""),
            ('rows of the farm database', f"sqlite3 -readonly -header {gatelib.DB} \"SELECT deveui, recorded_at, frame_status, "
                                          'reject_reason, payload_hex, soil_temp_c FROM watermark_readings LIMIT 20\"'),
            ('processes', "date -u; ps w | grep -E 'chirpstack|osi-edge|mosquitto' | grep -v grep | cut -c1-200"),
            ('log', "logread | grep -E 'chirpstack|osi-edge|mosquitto' | tail -n 80 | cut -c1-400")):
        parts.append((label, ask(vm, f'lost uplink: {label}', f'{{ {script}; }} 2>&1; true')[1]))
    path = gate.out/'lost-uplink.txt'
    path.write_text(''.join(f'== {label}\n{text.strip() or "(nothing)"}\n' for label, text in parts))
    gate.keep(path)


def uplink(gate, vm, region, override):
    """Add a sensor, join it by radio and find its reading in the farm database."""
    profile = sql(vm, 'profile region', OWN_REGIONS, CHIRPSTACK_DB)
    gate.fact('region of the provisioned device profiles', profile)
    if profile != region:
        # chirpstack/src/uplink/join.rs:229 refuses a join from another region.
        if not override:
            gate.cannot_judge('one simulated uplink is stored',
                              f"the image provisions {profile} and the simulated radio of this run uses {region}; "
                              '--rewrite-profile-region lets the harness change the profiles')
            return
        gate.deviation(f'the harness changed the device profiles from {profile} to {region}; '
                       'the uplink is not evidence for the region the image provisions')
        must(vm, 'rewrite profiles', f"""/etc/init.d/chirpstack stop; sleep 3
sqlite3 {CHIRPSTACK_DB} "{REWRITE_REGION.format(region)}" && /etc/init.d/chirpstack start
for i in $(seq 1 60); do curl -sf --max-time 3 -o /dev/null http://127.0.0.1:8080 && exit 0; sleep 2; done; exit 1""", 300)
    from lorawan import LoRaWAN10
    import radio_suite
    channel = radio_suite.Channel({'EU868': 868100000, 'US915': 902300000}[region], 125000, 7)
    key = secrets.token_bytes(16)
    status, answer = http(vm, 'add sensor', 'POST', '/api/devices',
                          {'deveui': SENSOR, 'type_id': 'DRAGINO_LSN50', 'name': 'Gate sensor', 'appkey': key.hex()},
                          auth=True)
    if not gate.check('a sensor can be added', status in (200, 201), status if status in (200, 201) else
                      f'{status} {answer[:300]}'):
        return
    # Before the join, so that nothing but one step lies between its answer and the first frame.
    must(vm, 'listen', f"(mosquitto_sub -v -t 'application/#' >{HEARD} 2>&1 </dev/null &); sleep 2")
    air = radio_suite.Radio(vm.radio)
    air.begin_case()
    joined = None
    for nonce in (1, 2, 3):
        session = LoRaWAN10(bytes(8), bytes.fromhex(SENSOR), key, devnonce=nonce)
        marker = radio_suite._mark_attempt(vm)
        air.send(session.join_request(), channel)
        try:
            session.accept_join(air.receive(150, lambda p: p[:1] == b'\x20'))
        except (TimeoutError, ValueError) as error:
            print(f'     join attempt {nonce}: {error}')
            continue
        joined = time.monotonic()
        break
    if not gate.check('the simulated sensor joins', joined is not None, channel):
        return
    # Concentratord logs the counter value it sent the answer at; the frame's own counter ties the two.
    frames = radio_suite._concentratord_frames(vm, marker, channel)
    text, missing, at = radio_suite._join_frame(frames, air.last_stamp, channel)
    if missing:
        gate.cannot_judge('the join answer goes out in a receive window', missing)
    else:
        gate.check('the join answer goes out in a receive window',
                   any(d.kind == 'tx' and d.count == at for d in frames.downlinks), text)
    marker = radio_suite._mark_attempt(vm)
    gate.fact('seconds from the join answer to the first frame', round(time.monotonic() - joined, 1))
    air.send(session.uplink(radio_suite.LSN50, 1, fport=11), channel)
    stored = gatelib.poll(lambda: sql(vm, 'stored uplink', 'SELECT count(*) FROM watermark_readings '
                                      f"WHERE upper(deveui)='{SENSOR}' AND soil_temp_c=12.5") == '1', 90, 3)
    if not gate.check('one simulated uplink is stored', stored, 'soil temperature 12.5 in watermark_readings'):
        text, missing, _ = radio_suite._uplink_frame(radio_suite._concentratord_frames(vm, marker, channel),
                                                     air.last_stamp, channel)
        # Only to tell a lost frame from a gateway that stores none; the check above stays red.
        air.send(session.uplink(radio_suite.LSN50, 2, fport=11), channel)
        again = gatelib.poll(lambda: sql(vm, 'second uplink', 'SELECT count(*) FROM watermark_readings '
                                         f"WHERE upper(deveui)='{SENSOR}' AND f_cnt=2") == '1', 45, 3)
        gate.fact('a second frame of the same sensor is stored', 'yes' if again else 'no')
        lost_uplink(gate, vm, text or f'not received: {missing}')


def judge(gate, vm, override=False, first_boot=gatelib.first_boot, send=uplink):
    password = secrets.token_urlsafe(18)
    region = gatelib.radio_region(gate.board)
    growth(gate, vm, first_boot(vm))
    usable = dashboard(gate, vm, password)
    luci_pages(gate, vm)
    if not usable or not radio_and_restarts(gate, vm, password, region):
        return
    provisioned_content(gate, vm)
    broker(gate, vm)
    redis(gate, vm)
    senders(gate, vm)
    if gate.check('the first account can log in after provisioning', login(vm, password)):
        send(gate, vm, region, override)


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    p.add_argument('--rewrite-profile-region', action='store_true',
                   help='when the radio model cannot run the region the image provisions, change the profiles '
                        'in the guest; recorded as a deviation')
    a = p.parse_args(argv)

    def body(gate):
        from cable_sender import sending    # here, because it needs gate 3, and gate 3 needs this file
        vm = gatelib.start_guest(gate, a, sending(BOARDS[a.board].guest()))
        try:
            judge(gate, vm, a.rewrite_profile_region)
        finally:
            gatelib.stop_guest(vm, gate)
    return Gate('2 fresh boot', BOARDS[a.board], a.image, a.out).run(body)


if __name__ == '__main__':
    sys.exit(main())
