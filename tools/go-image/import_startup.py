"""Rows about the start-up itself (BRIEF-2 of gate 4): procd, a refused start, the group kill, a radio without a
forwarder, a ChirpStack that has to stop, and the times of stage A and of the first held dashboard.

They need the image's own procd, BusyBox and concentratord. Every one of them changes the guest (a block, a private copy of
a script, a private radio configuration), so such a run never ends as passed for the shipped image.
"""
import json
import os
import re
import shlex
import time

import gate6_interrupted_command as gate6
import gatelib
from gatelib import NotJudged, ask, must
import import_cases as cases
import import_contract as contract
from import_contract import CHECK_OK, STARTED
import import_farm as farm
import import_guards
import import_guest as guest
from import_guest import refused
import import_load as load
from import_rows import exchange, held, old_root, radio_ready, radio_seen, row, signed_in, spent

EDGE = 'usr/bin/osi-edge'
STAGE_A = 'etc/init.d/osi-bootstrap'


def uptime(vm):
    return float(must(vm, 'uptime', "cut -d' ' -f1 /proc/uptime"))


def private_copy(b, path, *changes):
    """A start-up script of this image with some words replaced; refuses when the image does not have the words."""
    text = (b.image_root/path).read_text() if (b.image_root/path).is_file() else ''
    for old, new in changes:
        if text.count(old) != 1:
            raise NotJudged(f'/{path} of this image does not have {old!r} exactly once')
        text = text.replace(old, new)
    return cases.put(path, text, 0o755)


def edge_that(word, action):
    """osi-edge as shipped, but `provision WORD` does something else."""
    return cases.put(EDGE, f"""#!/bin/sh
# gate 4: osi-edge as shipped, but `provision {word}` is changed
if [ "$1 $2" = "provision {word}" ]; then
{action}
fi
exec /rom/usr/bin/osi-edge "$@"
""", 0o755)


# ---------------------------------------------------------------- A1: one link at a time

LINKS = ('S09osi-gate', 'S11osi-gate', 'S98zz-osi-gate', 'S99osi-gate')       # S99osi-gate sorts behind S99osi-edge
PROBE = """#!/bin/sh
# gate 4: says that procd reached this link
echo "${0##*/} $(cut -d' ' -f1 /proc/uptime)" >>/tmp/osi-gate-links
"""
REACHED = ('cat /tmp/osi-gate-links 2>/dev/null; echo ===; ps w | grep -o "/etc/rc.d/[SK][^ ]*" | sort -u; echo ===; '
           '[ -e /tmp/osi-gate-blocked ] && echo blocked; logread 2>/dev/null | grep -q "init complete" && echo complete; true')
BLOCK = "    : >/tmp/osi-gate-blocked\n    while :; do sleep 3600; done"


def probed(root):
    farm.write(root/'etc/init.d/osi-gate-probe', PROBE, 0o755)
    (root/'etc/rc.d').mkdir(parents=True, exist_ok=True)
    for link in LINKS:
        (root/'etc/rc.d'/link).symlink_to('../init.d/osi-gate-probe')


def reached(vm):
    links, running, words = must(vm, 'links reached', REACHED).split('===')
    return [line.split()[0] for line in links.split('\n') if line.strip()], running.split(), words.split()


@row('a1')
def one_at_a_time(b):
    """A start link that never returns stops every link behind it."""
    b.need_start_up()
    b.gate.deviation('a1: the card has four probe links, and an osi-edge of which one command never returns')
    for blocked, word, before, state in (('S10boot', 'check-copy', LINKS[:1], contract.READY),
                                         ('S99osi-bootstrap', 'import-key-only', LINKS[:3], STARTED)):
        name = f'{blocked} blocked'
        with b.guest(name, b.root(name, cases.both(probed, edge_that(word, BLOCK)))) as vm:
            if not gatelib.wait_until(vm, 'blocked', '[ -e /tmp/osi-gate-blocked ]', guest.BOOT_SECONDS, 1):
                raise NotJudged(f'{name}: `provision {word}` was not called')
            begin, seen, links, still = uptime(vm), set(), [], True
            while uptime(vm) - begin < b.BLOCK_SECONDS:
                links, running, words = reached(vm)
                seen |= set(running)
                still &= 'blocked' in words and 'complete' not in words
                time.sleep(b.STEP)
            lasted = round(uptime(vm) - begin)
            looked = guest.look(vm)
            b.gate.fact(f'{name}: links seen running, and probes reached', [sorted(seen), links])
            b.gate.check(f'{name}: the probes before it ran and none behind it, for {lasted} s',
                         links == list(before) and lasted >= b.BLOCK_SECONDS, links)
            b.gate.check(f'{name}: the start did not go on', still)
            b.gate.check(f'{name}: no other start link ran meanwhile', all(blocked[3:] in line for line in seen), sorted(seen))
            allowed = {'chirpstack'} if state == STARTED else set()
            ran = (looked.running & set(contract.FORBIDDEN[state])) - allowed
            b.gate.check(f'{name}: no service of a farm runs, the card is {state}', not ran and looked.state == state,
                         f'{looked.state} {sorted(ran)}')
    name = 'control: no block'
    with b.guest(name, b.root(name, probed)) as vm:
        held(b, vm, name)
        links = reached(vm)[0]
        b.gate.check(f'{name}: the same card reaches all four probes', links == list(LINKS), links)


# ---------------------------------------------------------------- A2: a refused start leaves no instance

def confirmed_card(root):
    """The files of a card that was confirmed long ago: no hold, the manifest under its last name."""
    for name in (farm.IMPORT_HOLD, farm.RECOVERY_HOLD):
        (root/name).unlink()
    (root/farm.MANIFEST).rename(root/f'{farm.MANIFEST}.started')
    farm.write(root/'etc/osi-bootstrap.done', b'')


# The hold of a card with no manifest is "invalid", the one state in which every class is refused by the guard itself.
SET_HOLD = f'mv /{farm.MANIFEST}.started /tmp/osi-gate-manifest && : >/{farm.IMPORT_HOLD}'
TAKE_HOLD = f'rm -f /{farm.IMPORT_HOLD}; [ -e /tmp/osi-gate-manifest ] && mv /tmp/osi-gate-manifest /{farm.MANIFEST}.started; true'


def instances(vm, services):
    """{service: [(pid, program)]} of what procd says is running, and the command lines of all processes."""
    out = must(vm, 'service list', 'ubus call service list; echo ===; ps w')
    text, _, processes = out.partition('\n===')
    listed = json.loads(text or '{}')
    return {name: [(i.get('pid'), i['command'][0]) for i in listed.get(name, {}).get('instances', {}).values() if i.get('running')]
            for name in services}, processes


def call(vm, services, verb):
    must(vm, f'{verb} all', f'for s in {" ".join(services)}; do /etc/init.d/$s {verb} </dev/null >/dev/null 2>&1; done; true', 600)


def survivors(b, vm, services, commands):
    """Instances and processes that are there at any moment of some seconds: procd restarts one after five."""
    left = set()
    # procd gives a process five seconds to end by itself.
    gatelib.poll(lambda: not any(instances(vm, services)[0].values()), 20, 1)
    # Counted from here: an instance that stays uses up the whole wait above.
    end, looks = time.monotonic() + b.RESPAWN_SECONDS, 0
    while time.monotonic() < end or looks < 3:
        looks += 1
        listed, processes = instances(vm, services)
        left |= {f'instance {name}' for name in services if listed[name]}
        left |= {f'process {name}' for name in services if any(
            line.rstrip().endswith(commands[name]) or f'{commands[name]} ' in line for line in processes.splitlines())}
        time.sleep(1)
    return sorted(left)


@row('a2')
def no_instance_left(b):
    """start, restart and reload of a refused service end an instance that was there before."""
    b.need_start_up()
    b.gate.deviation('a2: every guarded service was switched on in its configuration')
    with b.guest('refused starts', b.root('refused starts', confirmed_card, sealed=False)) as vm:
        if not gatelib.poll(lambda: guest.look(vm).values['done'] == '1', guest.BOOT_SECONDS, b.STEP):
            raise NotJudged('the card does not finish its start')
        there = must(vm, 'services', 'ls /etc/init.d').split()
        services = [name for name, _ in import_guards.CLASSES if name in there and name != 'zzz-chirpstack-device-profiles']
        must(vm, 'switch all on', f'for s in {" ".join(services)}; do uci -q get $s.@global[0] >/dev/null && '
             '{ uci set $s.@global[0].enabled=1; uci commit $s; }; done; true')
        commands = {}
        for verb in ('start', 'restart', 'reload'):
            must(vm, 'no hold', TAKE_HOLD)
            call(vm, services, 'start')
            call(vm, services, verb)
            listed = gatelib.poll(lambda: (now := instances(vm, services)[0]) and all(now.values()) and now, 60, 1) \
                or instances(vm, services)[0]
            for name, found in listed.items():
                commands[name] = found[0][1] if found else commands.get(name, '')
            missing = [name for name in services if not listed[name]]
            b.gate.check(f'control: {verb} without the hold leaves an instance of every service', len(missing) < len(services),
                         f'{len(services) - len(missing)} of {len(services)}')
            for name in missing:
                b.gate.cannot_judge(f'a2: {verb} of {name}', 'it had no instance before the hold was set')
            judged = [name for name in services if listed[name]]
            must(vm, 'set the hold', SET_HOLD)
            call(vm, services, verb)
            left = survivors(b, vm, judged, commands)
            b.gate.check(f'{verb} with the hold: no instance and no process is left of {", ".join(judged)}', not left, ', '.join(left))
        # The judge itself: one service without its guard must be seen.
        name = 'chirpstack-mqtt-forwarder'
        must(vm, 'no hold', TAKE_HOLD)
        call(vm, [name], 'start')
        must(vm, 'take the guard out', f"sed -i 's/osi_import_allows transmit || return 1/true/' /etc/init.d/{name} && "
             f"! grep -q osi_import_allows /etc/init.d/{name}")
        must(vm, 'set the hold', SET_HOLD)
        call(vm, [name], 'restart')
        left = survivors(b, vm, [name], commands)
        b.gate.check(f'control: {name} without its guard is seen as left over', len(left) == 2, ', '.join(left))


# ---------------------------------------------------------------- A5: the group kill

STALLING = """#!/bin/sh
# gate 4: a gateway-id that starts a child, prints half an answer and stalls
sh -c 'sleep 4321; :' &
echo 0200
sleep 4322
"""
GROUP_KILL = """d=$(mktemp -d /tmp/osi-gate.XXXXXX); mkdir -p $d/root/usr/bin
cat >$d/root/usr/bin/gateway-id.sh <<'X'
{helper}X
sed -n '/^read_radio_id() {{/,/^}}/p' /{script} >$d/read
grep -q 'kill -9 "-$pid"' $d/read || {{ echo no-group-kill; exit 0; }}
{change}
a=$(cut -d. -f1 /proc/uptime)
(root=$d/root; . $d/read; echo "out=$(read_radio_id)")
echo "seconds=$(( $(cut -d. -f1 /proc/uptime) - a ))"
sleep 1
ps w | grep '[s]leep 432[12]' | sed 's/^/left=/'
for p in $(pgrep -f 'sleep 432[12]'); do kill -9 $p 2>/dev/null; done
rm -r "$d" """


@row('a5')
def group_kill(b):
    """The function of the image that reads the radio leaves nothing behind when its time is over."""
    b.need_start_up()
    with b.guest('group kill', b.root('group kill', confirmed_card, sealed=False)) as vm:
        b.gate.fact('BusyBox', must(vm, 'busybox version', "grep -o 'BusyBox v[0-9.]*' /bin/busybox | head -1"))
        b.gate.fact('setsid and sh are', must(vm, 'programs', 'for p in /usr/bin/setsid /bin/sh; do readlink -f $p; done').split())
        for name, change in (('as shipped', ':'), ('control: only the one process', """sed -i 's/"-$pid"/"$pid"/' $d/read""")):
            out = must(vm, name, GROUP_KILL.format(helper=STALLING, script=STAGE_A, change=change)).splitlines()
            if 'no-group-kill' in out:
                raise NotJudged('read_radio_id of this image has no kill of a process group')
            left = [line for line in out if line.startswith('left=')]
            seconds = int(next(line for line in out if line.startswith('seconds='))[8:])
            if change == ':':
                b.gate.check('the function returns at its time limit, without the half answer', 'out=' in out and 3 <= seconds <= 20,
                             f'{seconds} s')
                b.gate.check('neither the helper nor its child is left', not left, ' '.join(left))
            else:
                b.gate.check(f'{name}: the child is left', len(left) >= 1, ' '.join(left))


# ---------------------------------------------------------------- A6: a concentratord without a forwarder

REFUSED_KEY = "    echo 'OSI_IMPORT REFUSED key_change_failed'\n    exit 1"
RADIO_ALONE = 'OSI_IMPORT_STAGE_A=1 /etc/init.d/chirpstack-concentratord {} </dev/null >/dev/null 2>&1; true'
CONFIG = '/var/etc/chirpstack-concentratord'
# A GPS receiver behind gpsd, which the concentratord can read: it wants three lines of JSON, then once a second the
# NMEA sentence with the date and the u-blox message with the GPS time. The time begins 40 s before a beacon is due, a
# multiple of 128 s. nixio is part of LuCI.
GPSD = r"""local nixio = require "nixio", require "nixio.util"
local WEEK, START = 2400, 128 * 1000 - 40
local function sum(body)
  local a, b = 0, 0
  for i = 1, #body do a = (a + body:byte(i)) % 256; b = (b + a) % 256 end
  return string.char(a, b)
end
local function le(value, bytes)
  local out = ""
  for _ = 1, bytes do out = out .. string.char(value % 256); value = math.floor(value / 256) end
  return out
end
local function up() local f = io.open("/proc/uptime"); local v = f:read("*n"); f:close(); return v end
local server = nixio.socket("inet", "stream")
server:setsockopt("socket", "reuseaddr", 1)
assert(server:bind("127.0.0.1", 2947)); assert(server:listen(4))
while true do
  local c = server:accept()
  c:writeall('{"class":"VERSION","release":"gate"}\n')
  c:writeall('{"class":"DEVICES","devices":[{"path":"/dev/gate","driver":"u-blox"}]}\n{"class":"WATCH","enable":true}\n')
  local first = math.floor(up())
  while true do
    local now = up()
    local s = START + math.floor(now) - first
    local text = string.format("GPRMC,%02d%02d%02d.00,A,0000.0000,N,00000.0000,E,0.0,0.0,040126,,,A",
      math.floor(s / 3600) % 24, math.floor(s / 60) % 60, s % 60)
    local x = 0
    for i = 1, #text do
      local a, b, r, bit = x, text:byte(i), 0, 1
      while a > 0 or b > 0 do if a % 2 ~= b % 2 then r = r + bit end; a = math.floor(a / 2); b = math.floor(b / 2); bit = bit * 2 end
      x = r
    end
    local ubx = string.char(1, 32, 16, 0) .. le(s * 1000, 4) .. le(0, 4) .. le(WEEK, 2) .. string.char(18, 7) .. le(20, 4)
    if s % 5 == 0 then local f = io.open("/tmp/osi-gate-gps-read", "w"); f:write(s, "\n"); f:close() end
    if not c:writeall(string.format("$%s*%02X\r\n", text, x) .. string.char(181, 98) .. ubx .. sum(ubx)) then break end
    nixio.nanosleep(0, math.floor((1.5 - (up() % 1)) % 1 * 1e9)); if up() % 1 < 0.45 then nixio.nanosleep(0, 100000000) end
    nixio.nanosleep(0, 600000000)
  end
  c:close()
end
"""


EXAMPLE = '/etc/chirpstack-concentratord/sx1302/examples/region_eu868.toml'


def region_file(vm):
    """(is it the EU868 example byte for byte, the beacon frequencies in it) of the region file the start script made."""
    out = must(vm, 'region file', f"[ -f {CONFIG}/region.toml ] || {{ echo none; exit; }}; cmp -s {EXAMPLE} {CONFIG}/region.toml; "
               f"echo $?; grep -v '^ *#' {CONFIG}/region.toml | tr -d ' \\n' | sed -n 's/.*frequencies=\\[\\([^]]*\\)\\].*/\\1/p'").splitlines()
    if out[0] == 'none':
        raise NotJudged('the start of the concentratord made no region file')
    return out[0] == '0', out[1] if len(out) > 1 else ''


def beacon_settings(vm):
    return must(vm, 'beacon settings', f"sed -n '/gateway.beacon/,$p' {CONFIG}/region.toml | grep -v '^ *#' | tr -s '\\n '")


def spare_bytes(settings):
    return int((re.search(r'compulsory_rfu_size\s*=\s*(\d+)', settings) or [0, 2])[1])


def beacon_on(vm):
    """Give the concentratord a GPS receiver; it takes effect with its next start."""
    must(vm, 'start the receiver', f"printf '%s' {shlex.quote(GPSD)} >/tmp/osi-gate-gpsd.lua; "
         "(lua /tmp/osi-gate-gpsd.lua >/tmp/osi-gate-gpsd.log 2>&1 </dev/null &); sleep 1; pgrep -f osi-gate-gpsd.lua")
    must(vm, 'private radio', "uci set chirpstack-concentratord.@sx1302[0].gnss=1 && uci set "
         "chirpstack-concentratord.@sx1302[0].gnss_dev_path=gpsd://localhost:2947 && uci commit chirpstack-concentratord")


def beacon(frames, spare):
    """The frames that have the form of a class B beacon: spare zero bytes, time, check sum over both (LoRaWAN 1.0.4)."""
    def check(data):
        x = 0
        for byte in data:
            x ^= byte << 8
            for _ in range(8):
                x = (x << 1 ^ 0x1021 if x & 0x8000 else x << 1) & 0xffff
        return x.to_bytes(2, 'little')
    return [f for f in frames if len(f) == spare + 6 and not any(f[:spare]) and f[-2:] == check(f[:-2])]


@row('a6')
def radio_alone(b):
    """With GNSS on and a valid time, stage A gives the concentratord no beacon frequency and the radio sends nothing. A
    normal start has the exact EU868 example again, and one on a card that was never imported is as before."""
    b.need_start_up()
    if 'EU868' not in b.gate.board.radio_regions and not b.stand_in:
        raise NotJudged('the radio model of this emulator does not run EU868')
    b.gate.deviation('a6: the key change was made to refuse, and the concentratord was started by hand as stage A starts it')
    name = 'stage A with GNSS'
    with b.guest(name, b.root(name, edge_that('import-key-only', REFUSED_KEY))) as vm:
        looked = guest.settle(vm, (CHECK_OK, refused('key_change_failed')))
        if looked is None or looked.state != STARTED:
            raise NotJudged('the card did not stay in state started')
        air = guest.Air(vm)

        def alone():
            running = guest.look(vm).running
            return 'chirpstack-concentratord-sx1302' in running and not running & set(contract.TRANSMIT)
        beacon_on(vm)
        must(vm, 'start the radio', RADIO_ALONE.format('start'), 120)
        if not gatelib.poll(alone, 90, 2):
            raise NotJudged('the concentratord does not run alone')
        gnss_on(b, vm, name)
        same, frequencies = region_file(vm)
        b.gate.check(f'{name}: the region file names no beacon frequency', not same and not frequencies, frequencies)
        begin, always, frames = uptime(vm), True, []
        while uptime(vm) - begin < b.SILENT_SECONDS:
            guest.publish(vm, b.chip)
            frames = air.listen(min(30, b.SILENT_SECONDS / 3))
            always &= alone()
        lasted = round(uptime(vm) - begin)
        b.gate.check(f'{name}: it ran all the time, without a forwarder', always and lasted >= b.SILENT_SECONDS, f'{lasted} s')
        b.gate.check(f'{name}: the radio sent nothing, also when asked at the broker', not frames, f'{len(frames)} frame(s)')

        must(vm, 'release the card', f"rm /{farm.IMPORT_HOLD} /{farm.RECOVERY_HOLD}; touch /etc/osi-bootstrap.done; sync")
        gatelib.reboot(vm)
        guest.sample(vm)
        name = 'the normal start after it'
        air = guest.Air(vm)
        beacon_on(vm)
        must(vm, 'restart the radio', '/etc/init.d/chirpstack-concentratord restart </dev/null >/dev/null 2>&1; true', 120)
        radio_ready(b, vm)
        gnss_on(b, vm, name)
        same, frequencies = region_file(vm)
        b.gate.check(f'{name}: the region file is the EU868 example, byte for byte', same and frequencies, frequencies)
        spare = spare_bytes(beacon_settings(vm))
        found = gatelib.poll(lambda: beacon(air.listen(2), spare), b.BEACON_SECONDS, 0)
        if found:
            b.gate.check(f'control: {name} sends a beacon, so the silence before was one', True, found[0].hex())
        else:
            b.gate.cannot_judge('a6: beacons', 'the simulated radio showed none in the normal start either, so its silence in '
                                'stage A proves nothing: '
                                + must(vm, 'radio log', 'logread | grep -i -e gps -e beacon | tail -3 | cut -c1-200'))
        must(vm, 'back to the old radio', "uci delete chirpstack-concentratord.@sx1302[0].gnss_dev_path; uci set "
             "chirpstack-concentratord.@sx1302[0].gnss=0; uci commit chirpstack-concentratord; "
             "/etc/init.d/chirpstack-concentratord restart </dev/null >/dev/null 2>&1; true", 120)
        exchange(b, vm, 'control: with a forwarder a queued frame is sent')
    name = 'a card that was never imported'
    with b.guest(name, old_root(b, name), word=False) as vm:
        looked = guest.settle(vm, ())
        if looked is None or looked.state != contract.NONE:
            raise NotJudged(f'{name}: state {looked and looked.state}')
        radio_ready(b, vm)
        same, frequencies = region_file(vm)
        b.gate.check(f'{name}: the region file is the EU868 example, byte for byte', same and frequencies, frequencies)
        exchange(b, vm, name)


def gnss_on(b, vm, name):
    """The generated file has the receiver and the concentratord reads from it; without that silence says nothing."""
    flags = must(vm, 'gps settings', f"grep -e model_flags -e gnss_dev_path {CONFIG}/concentratord.toml")
    if 'GNSS' not in flags or 'gpsd://' not in flags:
        raise NotJudged(f'{name}: GNSS is not on in the generated file: {flags}')
    read = gatelib.poll(lambda: must(vm, 'receiver', 'cat /tmp/osi-gate-gps-read 2>/dev/null || true'), b.GPS_SECONDS, 1)
    if not read and not b.stand_in:
        raise NotJudged(f'{name}: the concentratord does not read its receiver')
    b.gate.fact(f'{name}: GNSS', f'{" ".join(flags.split())}; ' + (
        'the concentratord reads valid times' if read else 'the stand-in for the concentratord has no receiver'))


# ---------------------------------------------------------------- does ChirpStack stop after a refusal?

STOP = """if [ "$chirpstack_started" = 1 ] && ! service_stopped "$CHIRPSTACK" '^/usr/bin/chirpstack '; then"""
SURVIVED = 'ChirpStack is still running after its stop'
# Every process with the name, once a second: uptime, pid, its start in ticks. And the moment of the refusal.
FOLLOW = r"""( while :; do
    read -r now _ </proc/uptime
    for d in /proc/[0-9]*; do
        read -r name <$d/comm 2>/dev/null || continue
        [ "$name" = chirpstack ] || continue
        # /etc/init.d/chirpstack has the same name while it runs.
        case "$(tr '\000' ' ' <$d/cmdline 2>/dev/null)" in '/usr/bin/chirpstack '*) ;; *) continue ;; esac
        s=$(cat $d/stat 2>/dev/null) || continue
        set -- ${s##*) }
        case "$1" in Z|X) continue ;; esac
        echo "process $now ${d#/proc/} ${20}"
    done
    echo "sample $now"
    [ -n "$said" ] || { logread 2>/dev/null | grep -q 'OSI_IMPORT REFUSED' && said=1 && echo "refused $now"; }
    sleep 1
done >/tmp/osi-gate-follow ) >/dev/null 2>&1 </dev/null &"""
AFTER = r"""cat /tmp/osi-gate-follow; echo ===; ubus call service list '{"name":"chirpstack"}'; echo ===
awk '$4=="0A" && $2 ~ /:1F90$/ {print $2}' /proc/net/tcp /proc/net/tcp6 2>/dev/null; echo ==="""


def still_there(b, vm, name, began=False):
    """Watch for the agreed time after the refusal: what is left of ChirpStack, [] when nothing is. began: it has to
    have been seen before the refusal, or the watcher proves nothing."""
    def refusal():
        found = re.search(r'^refused (\S+)', must(vm, 'refusal time', 'cat /tmp/osi-gate-follow'), re.M)
        return found and float(found[1])
    since = gatelib.poll(refusal, guest.BOOT_SECONDS, b.STEP)
    if not since:
        raise NotJudged(f'{name}: no refusal was logged')
    gatelib.poll(lambda: uptime(vm) - since > b.STOPPED_SECONDS, b.STOPPED_SECONDS * 3, 2)
    lines, listed, ports, _ = must(vm, 'after the refusal', AFTER + f"\nlogread | grep -c '{SURVIVED}'; true").split('===')
    said = must(vm, 'line of the script', f"logread | grep -c '{SURVIVED}'; true")
    rows = [line.split() for line in lines.split('\n') if line.strip()]
    seen = {(r[2], r[3]): [float(q[1]) for q in rows if q[0] == 'process' and q[2:] == r[2:]] for r in rows if r[0] == 'process'}
    samples = [float(r[1]) for r in rows if r[0] == 'sample' and float(r[1]) > since]
    if len(samples) < b.STOPPED_SECONDS / 4 or samples[-1] - since < b.STOPPED_SECONDS - 5:
        raise NotJudged(f'{name}: the processes were not followed long enough: {len(samples)} samples')
    if began and not any(times[0] <= since for times in seen.values()):
        raise NotJudged(f'{name}: the watcher never saw ChirpStack before the refusal')
    b.gate.fact(f'{name}: ChirpStack processes (pid, start in ticks): last seen, seconds after the refusal',
                {' '.join(key): round(times[-1] - since, 1) for key, times in seen.items()})
    b.gate.fact(f'{name}: the script says that its stop failed', said != '0')
    # The script logs the refusal first, then stops ChirpStack and gives it some seconds. A process that begins after the
    # refusal is a fault at once.
    left = [f'process {pid} {times[-1] - since:.0f} s after the refusal' for (pid, _), times in seen.items()
            if times[-1] > since + b.STOP_GRACE or times[0] > since + 2]
    entry = json.loads(listed.strip() or '{}').get('chirpstack', {}).get('instances', {})
    left += [f'running instance {key}' for key, i in entry.items() if i.get('running')]
    left += [f'listens on {port}' for port in ports.split()]
    return left


@row('stop')
def chirpstack_stops(b):
    """After a refusal of stage A that comes once ChirpStack was started, nothing of it is left."""
    b.need_start_up()
    b.gate.deviation('stop: the refusals are made with a changed osi-edge and private copies of osi-bootstrap')
    # Three seconds more before the first look at the clock: the watcher looks once a second and has to see ChirpStack.
    limit = private_copy(b, STAGE_A, ('MIGRATION_LIMIT=3600', f'MIGRATION_LIMIT={b.SHORT_LIMIT}'),
                         ('\t\tready=0\n', '\t\tsleep 3; ready=0\n'))
    unresponsive = "    kill -STOP $(pgrep -f '^/usr/bin/chirpstack ')\n" + REFUSED_KEY
    key = refused('key_change_failed')
    for name, change, line in (
            ('refused key change', edge_that('import-key-only', REFUSED_KEY), key),
            (f'migration limit of {b.SHORT_LIMIT} s', limit, refused('migration_failed')),
            ('ChirpStack ignores the stop signal', edge_that('import-key-only', unresponsive), key)):
        with b.guest(name, b.root(name, change), early=True) as vm:
            air = guest.Air(vm)
            must(vm, 'follow ChirpStack', FOLLOW)
            guest.sample(vm)
            left = still_there(b, vm, name, began=True)
            looked = guest.settle(vm, (CHECK_OK, line))
            b.gate.check(f'{name}: the refusal is {line}', looked is not None and guest.lines_of(looked) == [CHECK_OK, line],
                         looked and guest.lines_of(looked))
            b.gate.check(f'{name}: nothing of ChirpStack is left for {b.STOPPED_SECONDS} s', not left, ', '.join(left))
            if left:
                b.gate.finding(f'OS lead: ChirpStack survives a refusal of stage A ({name}): {", ".join(left)}')
            b.gate.check(f'{name}: both holds stand, the card is spent', looked.state == STARTED, looked.state)
            frames = air.listen(1)
            b.gate.check(f'{name}: the radio sent nothing', not frames, f'{len(frames)} frame(s)')
            vm.stop(cut=True)
            vm.start()
            air = guest.Air(vm)
            must(vm, 'follow ChirpStack', FOLLOW)
            guest.sample(vm)
            left = still_there(b, vm, f'{name}, after a hard stop')
            b.gate.check(f'{name}, after a hard stop: no ChirpStack at all', not left, ', '.join(left))
            spent(b, vm, f'{name}, after a hard stop')
            frames = air.listen(1)
            b.gate.check(f'{name}, after a hard stop: the radio sent nothing', not frames, f'{len(frames)} frame(s)')
    name = 'control: the stop taken out'
    both = cases.both(edge_that('import-key-only', REFUSED_KEY), private_copy(b, STAGE_A, (STOP, 'if false; then')))
    with b.guest(name, b.root(name, both), early=True) as vm:
        must(vm, 'follow ChirpStack', FOLLOW)
        left = still_there(b, vm, name)
        b.gate.check(f'{name}: process, instance and port are seen', all(any(word in item for item in left) for word in (
            'process', 'instance', 'listens')), ', '.join(left))
        must(vm, 'release the card', f"rm /{farm.IMPORT_HOLD} /{farm.RECOVERY_HOLD}; touch /etc/osi-bootstrap.done; sync")
        gatelib.reboot(vm)
        guest.sample(vm)
        radio_seen(b, vm, 'control: the same card released')


# ---------------------------------------------------------------- times

# The image logs neither the start of stage A nor the lines of ChirpStack below "warn". A watcher notes, once a second and
# in seconds since the kernel started, the moment the manifest gets its last name (the card is spent from here), the line of
# osi-bootstrap that it waits for the migration, the first answer of ChirpStack, and the line that ends stage A.
WATCH = r"""( f=/tmp/osi-gate-times; : >$f; note() { read -r u _ </proc/uptime; echo "$1=$u" >>$f; }; n=0
while [ $n -lt 4 ]; do
    case $n in
        0) [ -e /data/osi-import/manifest.started ] && note begin && n=1 ;;
        1) logread | grep -q 'waiting for ChirpStack to migrate' && note migrating && n=2 ;;
        2) curl -sf --max-time 3 -o /dev/null http://localhost:8080 && note migrated && n=3 ;;
        3) logread | grep -q 'OSI_IMPORT STAGE_A OK' && note end && n=4 ;;
    esac
    [ $n -gt 0 ] && logread | grep -q 'OSI_IMPORT REFUSED' && note refused && exit
    [ "$n" = "$m" ] && sleep 1; m=$n
done ) >/dev/null 2>&1 </dev/null &"""
STAGE_A_LIMIT = 3600                    # of the migration alone, in osi-bootstrap


def timed(b, name, root, limits):
    """Boot a fresh copy of a card and measure from power-on to the first held dashboard; None when it does not get there."""
    before = os.getloadavg()[0]
    with b.guest(name, root, storage=limits, early=True) as vm:
        must(vm, 'watch the times', WATCH)
        said = gatelib.poll(lambda: ask(vm, 'end of stage A', 'grep -e ^end -e ^refused /tmp/osi-gate-times', 300)[1],
                            STAGE_A_LIMIT + 1200, b.STEP)
        if not b.gate.check(f'{name}: stage A ends well', said.startswith('end'), said or 'no end'):
            return None
        marks = {k: float(v) for k, v in (line.split('=') for line in must(vm, 'times', 'cat /tmp/osi-gate-times').split())}
        signed_in(b, vm)
        shown = gatelib.poll(lambda: guest.confirmation(vm)[1].get('held') is True, 120, 1)
        total = time.monotonic() - vm.started
        zero = total - uptime(vm)       # from power-on to the start of the kernel's clock
        if not b.gate.check(f'{name}: the dashboard shows the held state', shown):
            return None
        parts = {'power-on to stage A': zero + marks['begin'], 'stage A before the migration': marks['migrating'] - marks['begin'],
                 'migration': marks['migrated'] - marks['migrating'], 'stage A after the migration': marks['end'] - marks['migrated'],
                 'stage A to the held dashboard': total - zero - marks['end']}
        out = {k: round(v, 1) for k, v in parts.items()} | {
            'stage A': round(marks['end'] - marks['begin'], 1), 'power-on to the held dashboard': round(total, 1),
            'load of the host before and after': [round(before, 1), round(os.getloadavg()[0], 1)]}
        b.gate.fact(name, out)
        b.gate.check(f'{name}: the parts follow one another', min(parts.values()) >= -1, out)
        b.gate.check(f'{name}: stage A stays clearly below ten minutes', out['stage A'] < b.FLAG_SECONDS, f"{out['stage A']} s")
        if out['stage A'] >= b.FLAG_SECONDS:
            b.gate.finding(f'FOR THE CTO AT ONCE: stage A took {out["stage A"]} s ({name})')
        return out


def sized_cards(b):
    """The two cards, with the unmigrated copy that stage A deletes beside the database."""
    b.gate.fact('sizes', load.SIZES)
    if not b.stand_in:
        b.gate.allow('test bench', 'times of an emulator: its processor is not that of a Raspberry Pi; the real board is not measured')
    for size, numbers in load.SIZES.items():
        def fill(root, size=size, numbers=numbers):
            b.gate.fact(f'{size} ChirpStack database', load.load(root/farm.CHIRPSTACK, **numbers))
            farm.write(root/farm.OLD_CHIRPSTACK, (root/farm.CHIRPSTACK).read_bytes())
        root = b.root(f'{size} database', fill, days=numbers['days'])
        b.gate.fact(f'{size} farm database', f'{(root/farm.FARM).stat().st_size} bytes')
        yield size, root


@row('duration')
def stage_a_time(b):
    """The migration and stage A with a normal and a large database, on a slow card and without a limit."""
    b.need_start_up()
    limits = b.storage_limits()
    b.gate.fact('storage', limits)
    for size, root in sized_cards(b):
        for storage in limits:
            timed(b, f'{size} database, {storage}', root, limits[storage])


@row('dashboard')
def held_dashboard_time(b):
    """Three runs per card on the slowest storage, from power-on to the first held dashboard."""
    b.need_start_up()
    limits = b.storage_limits()
    slowest = list(limits)[-1]
    b.gate.fact('storage', {slowest: limits[slowest]})
    rest = []
    for size, root in sized_cards(b):
        for number in (1, 2, 3):
            found = timed(b, f'{size} database, {slowest}, run {number}', root, limits[slowest])
            if found:
                rest.append(found['power-on to the held dashboard'] - found['migration'])
    if len(rest) == 6:
        b.gate.fact('for the card sheet: longer than the limit of the migration plus the longest rest measured here, in seconds',
                    [STAGE_A_LIMIT, round(max(rest)), round(STAGE_A_LIMIT + max(rest))])
