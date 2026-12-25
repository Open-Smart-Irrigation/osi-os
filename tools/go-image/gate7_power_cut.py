#!/usr/bin/env python3
"""Gate 7: the power goes at eleven moments, once each, on the same card; then two faults without a power cut.

  idle        nothing is being written
  uplink      a sensor reading was stored within the last two seconds
  timed open  the valve received a ten-minute open and has not closed
  sync        the server holds a batch of events and has not answered
  boot        osi-edge runs and does not answer yet
  timed action, cloud open, one-time open, daily open, partial opening,
  flushing
              the valve just received an opening that came another way than
              the one of "timed open", which is sent by hand

Weekly plans (the valve then opens by itself), timed closes (it can open again at
the end) and the other sends to ChirpStack have no cut. The table SENDS in
test_gate7_power_cut.py lists each one with its reason.

A cut is SIGKILL on the emulator: the guest's memory is lost, what it had
written to the card stays. After each cut the gateway must boot, both
databases must be intact, every marked log line and every row of the two tables
gateway_health_samples and device_data older than a minute must still be there (no
other table is compared) and a new reading must be stored. An opening that is sent twice is
red under every --open-rule, also on the first image, where it is expected: the
durable opening comes with Go batch 2. A lost record of an opening is judged by
that rule, see gate 6. The open sent by hand must end closed, and no event may be
missing on the server. At the end of the run the gate listens for another 150 s,
empties ChirpStack's queue and judges all command frames of the valve again: a
second opening can arrive after its cut was judged. The idle cut also measures how
much of the system log on the card is lost. A cut that misses its moment is not
judged, and the run is then not a pass.

The two faults must heal without help:
  five kills   osi-edge is killed five times within a minute
  late broker  the MQTT broker starts 150 s after osi-edge
After the fault the gate only reads and sends readings by radio. It starts,
restarts and reloads nothing but the broker, whose absence is the fault, and
changes no file of the image for it.
"""
import base64
import re
import secrets
import sys
import threading
import time

import gatelib
from gatelib import BOARDS, CHIRPSTACK_DB, NotJudged, ask, http, must, sql
import gate5_timers as gate5
import gate6_interrupted_command as gate6
from gate6_interrupted_command import (LSN50, SENSOR, STREGA, VALVE, WINDOW, _chirpstack_queue, tune_in)
from gate2_fresh_boot import USER, login
from radio_suite import JOIN_DRAIN_WINDOW, OPENED

MARKER = rb'OSI-CUT (?P<point>\w+) (?P<detail>[0-9. ]+)\r?\n'
UPLINK_WINDOW = 2.0     # seconds between the last reading without the row and the cut
OPEN_MINUTES = 10
SYNCED = 60             # older writes are on the card: the kernel writes back within 30 s and a margin
LOG_FILE = '/data/log/osi-system.log'
LOG_STEP = 5            # seconds between the marked log lines before the idle cut
# Rows with their own time. An id alone would not do: SQLite gives a lost one out again.
ROWS = (('gateway_health_samples', 'sampled_at'), ('device_data', 'recorded_at'))
# An open that is not sent by the click itself: the cloud is asked every 30 s, one-time opens are
# looked for every 60 s, and the daily check comes 90 s after the clock was set.
QUEUE_SECONDS = 240
DAILY_CHECK = 6*3600    # 06:00 UTC, the zone of the guest
KILLS, KILL_SECONDS = 5, 60
RETURN_SECONDS = 60     # procd starts the service again after 5 s
# Longer than the 60 s of runtime from which procd forgets earlier exits, and than the
# 30 s after which osi-edge ends without a broker (edge/go/cmd/osi-edge/main.go).
WATCH_SECONDS = 120
# From the first start of osi-edge. Three runs of 30 s and two pauses of 5 s are over after 100 s
# and three start-up times; with "respawn 60 5 2" procd has given up by then.
BROKER_DELAY = 150
BROKER_UPLINKS = 5      # readings sent, one a minute, until one is stored


class Bench:
    """The guest, its simulated devices, the server and the login, which every boot needs anew."""

    def __init__(self, gate, vm, cloud, password, valve, sensor, rule=None):
        self.gate, self.vm, self.cloud, self.password = gate, vm, cloud, password
        self.valve, self.sensor, self.rule = valve, sensor, rule
        self.rows, self.lines = set(), set()    # what every later cut must leave
        self.started = []                       # the openings asked for so far
        self.daily_boot = None                  # the boot in which the daily opening was asked for
        self.daily_first = 0                    # the frames before it
        self.starts, self.checks = {}, {}       # later boots: the day of the first look, times that 06:00 passed
        self.air = None                         # gate6.air_count at the start of this boot; a cut takes the last lines of the log

    def remember(self):
        """Note the rows that are old enough to be on the card."""
        self.rows |= rows(self.vm, f"WHERE julianday({{}})<julianday('now','-{SYNCED} seconds')")
        return self.rows

    def cut(self):
        if self.vm.process.poll() is not None:
            raise RuntimeError('the emulator ended before the cut')
        self.vm.stop(cut=True)
        self.vm.require_qemu_exit(-9)

    def boot(self):
        self.vm.start()
        up = gatelib.wait_api(self.vm)
        if up:
            self.look_at_clock()
        self.tune_in(up)
        return up

    def tune_in(self, up=True):
        tune_in(self.vm, (self.valve, self.sensor))
        self.air = gate6.air_count(self.vm, self.valve) if up else None

    def lost_on_air(self):
        return self.air and gate6.lost_on_air(self.vm, self.valve, self.air)

    def look_at_clock(self):
        """Count the times that 06:00 passed in this boot since the first look, which comes when the dashboard server
        answers: osi-edge starts its timers just before. The guest starts with an old date after a cut, so the daily
        check can come again. Nothing sets the clock in between. A clock that cannot be read explains no opening.
        Not seen: an osi-edge that dies after the first look. Its 06:00 counts too, which ends as "not judged"."""
        if self.daily_boot is None:
            return
        try:
            boot, now = must(self.vm, 'clock', 'echo $(cat /proc/sys/kernel/random/boot_id) $(date +%s)').split()
            if boot != self.daily_boot:
                day = (int(now) - DAILY_CHECK)//86400
                self.checks[boot] = max(0, day - self.starts.setdefault(boot, day))
        except Exception as error:      # also a guest that is off, or half an answer
            self.gate.fact('guest clock not read', f'{type(error).__name__}: {error}')

    def daily_again(self, name, surplus):
        """True when each of these frames can be a daily opening of its own."""
        if name != 'daily open' or not surplus:
            return False
        if any(f[1:] == OPENINGS[name][:2] for f in self.valve.frames[:self.daily_first]):
            return False
        self.look_at_clock()
        return len(surplus) <= sum(self.checks.values())


# ---------------------------------------------------------------- after a cut

def rows(vm, where=''):
    return set(sql(vm, 'rows', ' UNION ALL '.join(
        f"SELECT '{table} '||id||' '||{at} FROM {table} {where.format(at)}" for table, at in ROWS)).splitlines())


def readings(vm):
    return set(sql(vm, 'sensor rows', f"SELECT id||' '||recorded_at FROM device_data WHERE deveui='{SENSOR}'").splitlines())


def intact(gate, vm, name):
    """Both databases as the running gateway sees them."""
    for label, db in (('farm', gatelib.DB), ('ChirpStack', CHIRPSTACK_DB)):
        code, out = ask(vm, f'integrity {label}', f"sqlite3 -readonly -batch -cmd '.timeout 20000' {db} "
                        "'PRAGMA integrity_check'", 300)
        gate.check(f'{name}: the {label} database is intact', code == 0 and out == 'ok', out[:300])
    code, out = ask(vm, 'foreign keys', f"sqlite3 -readonly -batch -cmd '.timeout 20000' {gatelib.DB} "
                    "'PRAGMA foreign_key_check'", 300)
    gate.check(f'{name}: no broken reference in the farm database', code == 0 and not out, out[:300])


def recovered(bench, name):
    """Boot after the cut and judge what every cut must leave; False when the gateway is not up."""
    gate, vm = bench.gate, bench.vm
    try:
        up = bench.boot()
    except (TimeoutError, RuntimeError, OSError) as error:   # no login prompt on the serial console
        up = False
        gate.fact(f'{name}: console after the cut', f'{type(error).__name__}: {error}')
    if not gate.check(f'{name}: the gateway boots and its dashboard server answers', up):
        return False
    intact(gate, vm, name)
    if not bench.rows:
        raise NotJudged('no row was old enough to look for after the cut')
    gone = bench.rows - rows(vm)
    gate.check(f'{name}: rows of {" and ".join(table for table, _ in ROWS)} older than a minute are still there', not gone,
               f'{len(gone)} of {len(bench.rows)} missing')
    bench.rows -= gone              # the next cut answers for its own losses
    if bench.lines:
        gone = bench.lines - marked_lines(vm)
        gate.check(f'{name}: the marked log lines from before the idle cut are still there', not gone,
                   f'{len(gone)} of {len(bench.lines)} missing')
        bench.lines -= gone
    before = readings(vm)
    bench.sensor.send(LSN50)
    gate.check(f'{name}: a new sensor reading is stored after the boot',
               gatelib.poll(lambda: readings(vm) > before, 120, 3))
    return True


# ---------------------------------------------------------------- the cuts

def mark_log(vm, seconds):
    """Write marked lines, each with its uptime, for some seconds; the last of them."""
    out = must(vm, 'mark log', f"""end=$(( $(cut -d. -f1 /proc/uptime) + {seconds} ))
while :; do
    now=$(cut -d' ' -f1 /proc/uptime)
    logger -t osi-gate7 "line $now"
    [ "${{now%.*}}" -lt "$end" ] || break
    sleep {LOG_STEP}
done
echo "$now\"""", seconds*2 + 60)
    return float(out)


def marked_lines(vm):
    """The uptimes in the marked lines of the log file on the card."""
    out = ask(vm, 'marked lines', f"cat {LOG_FILE}* 2>/dev/null | grep 'osi-gate7: line '")[1]
    return {float(line.split()[-1]) for line in out.splitlines()}


def log_on_card(gate, vm):
    """Is the system log written to the card at all? The marked lines, None when it is not."""
    configured = ask(vm, 'log file', 'uci -q get system.@system[0].log_file')[1]
    if not gate.check('system log: it is kept on the card', configured == LOG_FILE, configured or 'log_file is not set'):
        return None
    last = mark_log(vm, SYNCED + LOG_STEP)
    time.sleep(1)
    lines = marked_lines(vm)
    return lines if gate.check('system log: new lines reach the file', last in lines, f'{len(lines)} marked lines') else None


def judge_log(gate, written, kept, cut):
    """written and kept are uptimes of marked lines, cut the uptime of the cut."""
    lost, there = sorted(cut - t for t in written - kept), sorted(cut - t for t in written & kept)
    old = [age for age in there + lost if age >= SYNCED]
    if not old:
        raise NotJudged('no marked log line was old enough at the cut')
    gate.fact('system log: age in seconds of the lines before the cut that are lost', [round(a, 1) for a in lost])
    gate.fact('system log: age in seconds of the lines before the cut that are there', [round(a, 1) for a in there])
    gate.check(f'system log: every line written {SYNCED} s or more before the cut is there',
               not [age for age in lost if age >= SYNCED],
               f'the last {lost[-1]:.0f} s can be lost' if lost else f'nothing lost; the youngest line was {there[0]:.0f} s old')


def cut_idle(bench):
    gate, vm = bench.gate, bench.vm
    if not gatelib.poll(bench.remember, 180, 10):
        raise NotJudged('no row is old enough to look for after the cut')
    lines = log_on_card(gate, vm)
    for _ in range(20):
        bench.remember()
        busy = sql(vm, 'open commands', "SELECT count(*) FROM valve_actuation_expectations WHERE "
                   "reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING')")
        queue = _chirpstack_queue(vm, VALVE).items
        if lines is not None:
            lines.add(mark_log(vm, 0))
        code, uptime = ask(vm, 'quiet', f"""a=$(sha256sum <{gatelib.DB}-wal); sleep 4; b=$(sha256sum <{gatelib.DB}-wal)
cut -d' ' -f1 /proc/uptime
[ -n "$a" ] && [ "$a" = "$b" ]""")
        if code == 0 and busy == '0' and not queue:
            break
    else:
        raise NotJudged('the farm database was never quiet for four seconds')
    bench.cut()
    gate.fact('idle: moment', 'no change of the write-ahead log for four seconds, no open command')
    if recovered(bench, 'idle') and lines is not None:
        kept = marked_lines(vm)
        judge_log(gate, lines, kept, float(uptime))
        bench.lines = {line for line in lines & kept if float(uptime) - line >= SYNCED}


def cut_uplink(bench):
    gate, vm = bench.gate, bench.vm
    ask(vm, 'settle', f'sleep {SYNCED}', 180)     # the readings before this one are on the card
    before = readings(vm)
    bench.remember()
    sender = threading.Timer(3, bench.sensor.send, (LSN50,))
    sender.start()
    code, found = vm.command(f"""# gate:cut uplink
up() {{ cut -d' ' -f1 /proc/uptime; }}
rows() {{ sqlite3 -readonly {gatelib.DB} "SELECT count(*) FROM device_data WHERE deveui='{SENSOR}'"; }}
last=$(up); end=$(( ${{last%.*}} + 90 ))
while now=$(up); [ "${{now%.*}}" -lt "$end" ]; do
    n=$(rows)
    if [ -n "$n" ] && [ "$n" -gt {len(before)} ]; then
        echo "OSI-CUT uplink $last $(up)" >/dev/console; sleep 30; exit 0
    fi
    last=$now
done
exit 1""", 150, until=MARKER)
    bench.cut()
    sender.join()
    window = None if code is not None else moment(found, b'uplink')
    if window is None or window > UPLINK_WINDOW:
        missed(bench, 'uplink', f'the row was stored up to {window} s before the cut' if window else 'no reading was stored')
        return
    gate.fact('uplink: moment', f'the reading was committed at most {window:.2f} s before the cut')
    if recovered(bench, 'uplink'):
        after = readings(vm)
        gate.check('uplink: earlier readings are still there', after >= before,
                   f'{len(before - after)} of {len(before)} missing')
        # recovered() added one
        gate.fact('uplink: the reading itself survived', 'yes' if len(after - before) > 1 else
                  'no (committed in the write-ahead log, not yet on the card)')


def ask_for(bench, label, method, path, body):
    """A command of the user in the dashboard."""
    status, answer = http(bench.vm, label, method, path, body, auth=True)
    if status not in (200, 202):
        raise NotJudged(f'{label} was not accepted: HTTP {status} {answer[:300]}')


def open_by_hand(bench, minutes):
    ask_for(bench, 'open valve', 'POST', f'/api/valve/{VALVE}',
            {'action': 'OPEN_FOR_DURATION', 'duration_minutes': minutes})


def open_by_timed_action(bench, minutes):
    ask_for(bench, 'timed action', 'PUT', f'/api/devices/{VALVE}/strega/timed-action',
            {'action': 'OPEN', 'unit': 'minutes', 'amount': minutes})


def by_cloud(bench, kind, effect, **payload):
    gate6.queue_command(bench.cloud, must(bench.vm, 'gateway eui', 'uci get osi-server.cloud.device_eui').upper(),
                        sql(bench.vm, 'actor', f"SELECT user_uuid FROM users WHERE username='{USER}'"),
                        kind, effect, **payload)


def open_by_cloud(bench, minutes):
    by_cloud(bench, 'OPEN_FOR_DURATION', f'irrigation:manual:{VALVE}:cloud', duration_minutes=minutes)


def open_in_part(bench, percentage):
    by_cloud(bench, 'SET_STREGA_PARTIAL_OPENING', f'action:{VALVE}:partial_opening',
             deviceEui=VALVE, action='OPEN', percentage=percentage)


def flush(bench, percentage):
    by_cloud(bench, 'SET_STREGA_FLUSHING', f'action:{VALVE}:flushing',
             deviceEui=VALVE, returnPosition='OPEN', percentage=percentage)


def open_once(bench, minutes):
    gate5.stage(bench.vm, "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,"
                f"once_state) VALUES('gate7-once','{VALVE}','ONCE',strftime('%Y-%m-%dT%H:%M:%fZ','now'),{minutes},'UTC',"
                "'PENDING');")


DAILY_ZONE = "(SELECT id FROM irrigation_zones WHERE name='gate7-zone')"
DAILY_STAGE = f"""BEGIN IMMEDIATE;
INSERT OR REPLACE INTO app_settings(key,value) VALUES('gateway_timezone','UTC');
INSERT INTO irrigation_zones(name,user_id,zone_uuid,timezone)
SELECT 'gate7-zone',user_id,'00000000-0000-4000-8000-000000000007','UTC' FROM devices WHERE deveui='{VALVE}';
INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled,duration_minutes)
VALUES({DAILY_ZONE},'SWT_1',30,1,{{minutes}});
UPDATE devices SET irrigation_zone_id={DAILY_ZONE} WHERE deveui='{VALVE}';
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
SELECT 'A840410000000005','gate7-soil','KIWI_SENSOR',user_id,irrigation_zone_id,datetime('now'),datetime('now')
FROM devices WHERE deveui='{VALVE}';
INSERT INTO device_data(deveui,recorded_at,swt_1)
VALUES('A840410000000005',strftime('%Y-%m-%dT%H:%M:%fZ','now'),60);
COMMIT;"""


def open_daily(bench, minutes):
    """A dry zone just before the check at 06:00 of the next day."""
    bench.daily_first = len(bench.valve.frames)
    bench.daily_boot = must(bench.vm, 'boot id', 'cat /proc/sys/kernel/random/boot_id').strip()
    gate5.restart_at(bench.vm, f'{gate5.next_day(bench.vm)} 05:58:30', DAILY_STAGE.format(minutes=minutes))
    must(bench.vm, 'start service', '/etc/init.d/osi-edge start')


TIMED, PARTIAL, FLUSHING = gate6.OPEN_PORT, 27, 28       # ports of the valve
# Name: port, frame and start of the opening. The second byte, minutes or per cent, tells the frames apart.
# The source test lists every send of osi-edge to ChirpStack, and why the others need no cut.
OPENINGS = {
    'timed open': (TIMED, f'41{OPEN_MINUTES:02X}', open_by_hand),
    'timed action': (TIMED, '4101', open_by_timed_action),
    'cloud open': (TIMED, '4102', open_by_cloud),
    'one-time open': (TIMED, '4103', open_once),
    # Both from the cloud. The dashboard's go through the same send function and leave the same record, and only the
    # server offers its command again.
    'partial opening': (PARTIAL, '3132', open_in_part),
    'flushing': (FLUSHING, '3133', flush),
    'daily open': (TIMED, '4104', open_daily)}      # last: it moves the clock to the next day


def cut_opening(bench, name):
    """Cut as soon as the valve has the open. (time of the open, frames before it), None when the gateway stays down."""
    gate, vm, valve = bench.gate, bench.vm, bench.valve
    port, frame, start = OPENINGS[name]
    if not login(vm, bench.password):
        raise NotJudged('no login for the open')
    bench.remember()
    first = len(valve.frames)
    bench.started.append(name)
    start(bench, int(frame[2:], 16))
    if not gatelib.poll(lambda: _chirpstack_queue(vm, VALVE).items, QUEUE_SECONDS):
        raise NotJudged('no open reached ChirpStack')
    for _ in range(3):
        valve.send(STREGA)
        if valve_got(valve, WINDOW, (port, frame)):
            break
    else:
        raise NotJudged('the simulated valve did not receive the open; ' + (bench.lost_on_air() or 'no frame was lost on the way'))
    opened = time.monotonic()
    bench.cut()
    gate.fact(f'{name}: moment', f'the valve had received the open {valve.frames[-1]}')
    return (opened, first) if recovered(bench, name) else None


def cut_other_open(name):
    def cut(bench):
        if (cut_at := cut_opening(bench, name)) is None:
            return
        # The first poll of the cloud and the first look for one-time opens come 20 s after a start.
        ask(bench.vm, 'settle', 'sleep 90', 240)
        judge_opening(bench, name, cut_at[1])
    return cut


def cut_timed_open(bench):
    gate, vm, valve = bench.gate, bench.vm, bench.valve
    if (cut_at := cut_opening(bench, 'timed open')) is None:
        return
    opened, first = cut_at
    left = opened + 60*OPEN_MINUTES - time.monotonic()
    gate.fact('timed open: seconds left of the open after the boot', round(left))
    if left > 60:
        valve.send(OPENED)
        gate.check('timed open: the gateway shows the open valve after the boot',
                   gatelib.poll(lambda: valve_state(vm) == 'OPEN', 120, 3))
    while (left := opened + 60*OPEN_MINUTES - time.monotonic()) > 0:
        valve.listen(left)
    valve.send(STREGA)
    records = judge_opening(bench, 'timed open', first)
    gate.check('timed open: the gateway shows the valve closed',
               gatelib.poll(lambda: valve_state(vm) == 'CLOSED', 120, 3))
    if records:
        gate.check('timed open: the record of the open holds its close', records[0].endswith(' 1'), records)


def valve_got(valve, seconds, frame):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        # Short steps, so that the cut follows the frame closely.
        if any(f[1:] == frame for f in valve.listen(1)):
            return True
    return False


def valve_state(vm):
    return sql(vm, 'valve state', f"SELECT upper(coalesce(current_state,'')) FROM devices WHERE deveui='{VALVE}'")


# osi-edge starts these by itself: the server offers a command until its answer, a schedule is looked at again.
# The others start with a request to the dashboard server, and no code sends that one again.
SELF_STARTED = {'cloud open', 'partial opening', 'flushing', 'one-time open', 'daily open'}
EXPECTED = ('expected on an image before the Go change, and still a failure: the record of an opening is not safely on '
            'the card when the frame leaves, so a cut can remove it and the opening is sent again; the durable opening '
            'comes with Go batch 2')
UNEXPECTED = ('not explained by the durable opening that comes with Go batch 2: at least one of these frames does not '
              'repeat an opening that osi-edge sends again by itself')


CHECKED_AGAIN = ('the guest clock passed 06:00 again after the cut, so a second daily opening can be the work of the next '
                 'daily check')


def explained(bench, surplus):
    """What a failure over these frames says on an image before the Go change. One foreign frame among them is enough
    for a new fault."""
    if bench.rule != 'before' or not surplus:
        return ''
    again = [OPENINGS[name][:2] for name in SELF_STARTED.intersection(bench.started)]
    return '; ' + (EXPECTED if all(f[1:] in again for f in surplus) else UNEXPECTED)


def one_opening(bench, name, first, delivered=True):
    """One frame of this opening ever and no other command since then. A second opening is red under every rule, also
    when the rest cannot be judged; without delivered a single frame says nothing yet."""
    gate, (port, frame, _) = bench.gate, OPENINGS[name]
    frames = [f for f in bench.valve.frames if f[1:] == (port, frame)]
    others = [f for f in bench.valve.frames[first:] if f[1] in gate6.COMMAND_PORTS and f not in frames]
    ok = len(frames) == 1 and not others
    if not others and bench.daily_again(name, frames[1:]):
        gate.cannot_judge(f'{name}: the valve gets the opening once', f'{frames}; {CHECKED_AGAIN}')
        return
    if delivered or not ok:
        gate.check(f'{name}: the valve gets the opening once and no other command', ok,
                   f'{frames} {others}{explained(bench, frames[1:] + others)}')


def records_of(vm, name):
    """What the farm database says about the sending of this opening."""
    port, frame, _ = OPENINGS[name]
    if port == TIMED:
        return sql(vm, 'open records', "SELECT reconciliation_state||' '||(observed_close_at IS NOT NULL OR "
                   "json_extract(transport_json,'$.untrusted_report.closed') IS NOT NULL) FROM "
                   f"valve_actuation_expectations WHERE device_eui='{VALVE}' AND "
                   f"commanded_duration_seconds={60*int(frame[2:], 16)} "
                   "AND json_extract(transport_json,'$.attempted_at') IS NOT NULL").splitlines()
    data = base64.b64encode(bytes.fromhex(frame)).decode()
    return sql(vm, 'open records', "SELECT json_extract(value,'$.phase') FROM valve_settings, "
               f"json_each(conditional_control_json,'$.opaque') WHERE device_eui='{VALVE}' AND "
               f"json_extract(value,'$.fPort')={port} AND json_extract(value,'$.data')='{data}' "
               "AND json_extract(value,'$.attempted_at') IS NOT NULL").splitlines()


def judge_opening(bench, name, first):
    """One opening on the air, nothing else since then, and one record that it was sent; the records."""
    gate = bench.gate
    try:
        gate6.deliver_queue(bench.vm, bench.valve)
    except NotJudged:
        one_opening(bench, name, first, delivered=False)
        raise
    if lost := bench.lost_on_air():
        gate.cannot_judge(f'{name}: the valve gets the opening once', lost)
    one_opening(bench, name, first, delivered=not lost)
    records = records_of(bench.vm, name)
    if records:
        gate.check(f'{name}: the gateway knows of one open', len(records) == 1, records)
    else:
        gate6.lost(gate, bench.rule, f'{name}: the record of the open is still there', 'the cut removed the record of '
                   'an open that was sent, or of its sending, from the farm database (WAL with synchronous=NORMAL, '
                   'edge/go/internal/store/store.go:39)')
    return records


def judge_run(bench):
    """All command frames of the run together: one can arrive after its cut was judged, or between two cuts."""
    gate, valve, delivered = bench.gate, bench.valve, False
    try:
        valve.listen(JOIN_DRAIN_WINDOW)     # the radio can send a frame this late
        gate6.deliver_queue(bench.vm, valve)
        if lost := bench.lost_on_air():
            raise NotJudged(lost)
        delivered = True
    finally:        # what was seen is red, also when more could not be heard
        others = [f for f in valve.frames if f[1] in gate6.COMMAND_PORTS]
        gate.fact('command frames the valve accepted in the whole run', others)
        for name in bench.started:
            frames = [f for f in others if f[1:] == OPENINGS[name][:2]]
            others = [f for f in others if f not in frames]
            if bench.daily_again(name, frames[1:]):
                gate.cannot_judge(f'whole run: no second {name}', f'{frames}; {CHECKED_AGAIN}')
            elif delivered and frames or frames[1:]:
                gate.check(f'whole run: no second {name}', not frames[1:], f'{frames}{explained(bench, frames[1:])}')
        if delivered or others:
            gate.check('whole run: no command but the openings', not others, f'{others}{explained(bench, others)}')


def cut_sync(bench):
    gate, vm, cloud = bench.gate, bench.vm, bench.cloud
    cloud.hold = '/edge/events'
    if not login(vm, bench.password):
        raise NotJudged('no login for the change')
    status, _ = http(vm, 'zone', 'POST', '/api/irrigation-zones', {'name': 'Cut zone'}, auth=True)
    if status not in (200, 201):
        raise NotJudged(f'no zone was created: HTTP {status}')
    time.sleep(SYNCED + 15)
    bench.remember()
    # A periodic job may have written an event a moment ago; that one may be lost.
    pending = set(sql(vm, 'pending events', 'SELECT event_uuid FROM sync_outbox WHERE delivered_at IS NULL AND '
                      f"rejected_at IS NULL AND julianday(occurred_at)<julianday('now','-{SYNCED} seconds')").split())
    start = len(cloud.received)

    def held():
        return [r for r in cloud.received[start:] if r['path'].endswith('/edge/events') and not r['done']
                and time.monotonic() - r['at'] < 10 and event_ids(r) & pending]
    if not pending or not gatelib.poll(held, 180, 0.5):
        cloud.release()
        raise NotJudged('no batch of older events was under way')
    batch = held()
    bench.cut()
    in_flight = event_ids(batch[-1]) if batch and not batch[-1]['done'] else set()
    after = len(cloud.received)
    cloud.release()
    if not in_flight & pending:
        missed(bench, 'sync', 'the batch had ended before the cut')
        return
    gate.fact('sync: moment', f'{len(in_flight)} event(s) sent and unanswered, {len(pending)} waiting')
    if recovered(bench, 'sync'):
        judge_sync(gate, vm, cloud, pending, after)


def event_ids(request):
    return {e.get('eventUuid') or e.get('event_uuid') for e in (request['body'] or {}).get('events', [])}


def judge_sync(gate, vm, cloud, pending, after, seconds=300):
    def missing():
        return pending - {i for r in cloud.received[after:] if r['path'].endswith('/edge/events') and r['done']
                          for i in event_ids(r)}
    gatelib.poll(lambda: not missing(), seconds, 3)
    gate.check('sync: every event that waited at the cut reaches the server afterwards', not missing(),
               f'{len(missing())} of {len(pending)} missing')
    left = "SELECT count(*) FROM sync_outbox WHERE delivered_at IS NULL AND event_uuid IN ({})".format(
        ','.join(f"'{i}'" for i in sorted(pending)))
    gate.check('sync: the gateway marks them as delivered',
               gatelib.poll(lambda: sql(vm, 'undelivered events', left) == '0', 60, 3))


def cut_boot(bench):
    gate, vm = bench.gate, bench.vm
    bench.remember()
    vm.send(b'sync && reboot\n')
    gatelib.restarted(vm)
    code, found = vm.command("""# gate:cut boot
up() { cut -d' ' -f1 /proc/uptime; }
now=$(up); end=$(( ${now%.*} + 600 ))
while now=$(up); [ "${now%.*}" -lt "$end" ]; do
    if pid=$(pidof osi-edge); then
        [ "$(curl -s -m 1 -o /dev/null -w '%{http_code}' http://127.0.0.1:1880/api/me)" = 401 ] && exit 3
        echo "OSI-CUT boot $now $(up)" >/dev/console; sleep 30; exit 0
    fi
done
exit 1""", 900, until=MARKER)
    bench.cut()
    if code is not None or moment(found, b'boot') is None:
        missed(bench, 'boot', 'the dashboard server answered already' if code == 3 else 'osi-edge did not start')
        return
    gate.fact('boot: moment', f'osi-edge ran and did not answer yet, {found[1].decode().split()[0]} s after the start '
                              'of the kernel')
    recovered(bench, 'boot')


# ---------------------------------------------------------------- the two faults

UP = "up() { cut -d' ' -f1 /proc/uptime; }\nsecs() { cut -d. -f1 /proc/uptime; }\n"


def keep_log(gate, vm, name):
    path = gate.keep(gate.out/f'{name.replace(" ", "-")}.log')
    path.write_text(ask(vm, 'keep log', "logread | grep -E 'osi-edge|procd|mosquitto' | tail -n 300")[1] + '\n')


def five_kills(bench):
    gate, vm, name = bench.gate, bench.vm, 'five kills'
    gate.fact(f'{name}: limit', f'{KILLS} kills must fall within {KILL_SECONDS} s; an image that waits about 13 s or '
                                'more before it starts the service again cannot be judged')
    # Each line: uptime of the kill, killed process, new process or -, uptime of its appearance.
    code, out = ask(vm, 'five kills', gatelib.MAIN_PID + UP + f"""old=$(main_pid)
for i in $(seq 1 {KILLS}); do
    case "$old" in ''|*[!0-9]*) exit 4 ;; esac
    at=$(up); kill -9 "$old" || exit 5
    end=$(( $(secs) + {RETURN_SECONDS} ))
    while new=$(main_pid); [ -z "$new" ] || [ "$new" = "$old" ]; do
        [ "$(secs)" -lt "$end" ] || {{ echo "$at $old - $(up)"; exit 0; }}
        sleep 1
    done
    echo "$at $old $new $(up)"
    old=$new
done""", 2*KILLS*RETURN_SECONDS + 100)
    kills = [line.split() for line in out.splitlines()]
    gate.fact(f'{name}: uptime of the kill, killed process, new process, uptime of its appearance', kills)
    try:
        if odd := [k for k in kills if len(k) != 4]:
            raise NotJudged(f'more than one process counts as osi-edge: {" ".join(odd[0])}')
        if code or not kills:
            raise NotJudged(f'osi-edge could not be killed {KILLS} times: exit {code} after {len(kills)} kill(s)')
        back = sum(new != '-' for _, _, new, _ in kills)
        if not gate.check(f'{name}: osi-edge comes back after every kill', back == KILLS,
                          f'{back} time(s) after {len(kills)} kill(s)'):
            return
        span = float(kills[-1][0]) - float(kills[0][0])
        if span > KILL_SECONDS:
            raise NotJudged(f'the {KILLS} kills took {span:.0f} s, more than {KILL_SECONDS} s')
        gate.check(f'{name}: the dashboard server answers again', gatelib.wait_api(vm))
        stays_up(gate, vm, name, kills[-1][2])
    finally:
        keep_log(gate, vm, name)


def stays_up(gate, vm, name, pid):
    """The process that came back last is still the same one, and answers, over the whole time."""
    code, out = ask(vm, 'stays up', gatelib.MAIN_PID + f"""end=$(( $(cut -d. -f1 /proc/uptime) + {WATCH_SECONDS} )); n=0
while [ "$(cut -d. -f1 /proc/uptime)" -lt "$end" ]; do
    now=$(main_pid)
    [ "$now" = {pid} ] || {{ echo "process ${{now:-none}} instead of {pid} after $n readings"; exit 1; }}
    http=$(curl -s --max-time 10 -o /dev/null -w '%{{http_code}}' http://127.0.0.1:1880/api/me)
    [ "$http" = 401 ] || {{ echo "HTTP $http after $n good readings"; exit 1; }}
    n=$((n + 1)); sleep 2
done
echo "$n readings"
[ "$n" -gt 0 ]""", WATCH_SECONDS*2 + 120)
    gate.check(f'{name}: the last process stays up and answers for {WATCH_SECONDS} s', code == 0, out)


def late_broker(bench):
    gate, vm, name = bench.gate, bench.vm, 'late broker'
    bench.look_at_clock()       # the restart ends this boot
    vm.send(b'sync && reboot\n')
    gatelib.restarted(vm)
    # The console answers before the init scripts run (procd, state.c: askconsole before sysinit). mosquitto starts
    # at S80 and osi-edge at S99: the broker is stopped in between, so osi-edge never sees it.
    code, out = ask(vm, 'late broker', gatelib.MAIN_PID + UP + f"""end=$(( $(secs) + 300 ))
until pidof mosquitto >/dev/null; do [ "$(secs)" -lt "$end" ] || exit 4; sleep 1; done
/etc/init.d/mosquitto stop
while pidof mosquitto >/dev/null; do [ "$(secs)" -lt "$end" ] || exit 5; sleep 1; done
pidof osi-edge >/dev/null && exit 3
end=$(( $(secs) + 120 ))
until pidof osi-edge >/dev/null || [ "$(secs)" -ge "$end" ]; do sleep 1; done
first=$(up); end=$(( ${{first%.*}} + {BROKER_DELAY} )); seen=; last=
while [ "$(secs)" -lt "$end" ]; do
    pidof mosquitto >/dev/null && exit 6
    now=$(main_pid); [ "$now" = "$last" ] || seen="$seen ${{now:-none}}"
    last=$now; sleep 1
done
/etc/init.d/mosquitto start
end=$(( $(secs) + 30 ))
until pidof mosquitto >/dev/null; do [ "$(secs)" -lt "$end" ] || exit 7; sleep 1; done
echo "$first $(up)$seen\"""", 1500)
    if code:
        raise NotJudged('the broker was not late: ' + {
            3: 'osi-edge ran before the broker was stopped', 4: 'it never started by itself',
            5: 'it did not stop', 6: 'something else started it', 7: 'it did not start again'}.get(code, f'exit {code}'))
    first, there, *seen = out.split()
    gate.fact(f'{name}: seconds from the first start of osi-edge to the broker', round(float(there) - float(first)))
    gate.fact(f'{name}: osi-edge processes seen in that time', seen)
    bench.tune_in()
    before = readings(vm)
    try:
        # Not before: without the broker osi-edge starts no timer, so a 06:00 in that time explains no opening.
        if gate.check(f'{name}: the dashboard server answers by itself', gatelib.wait_api(vm)):
            bench.look_at_clock()
        for sent in range(1, BROKER_UPLINKS + 1):
            bench.sensor.send(LSN50)
            if stored := gatelib.poll(lambda: readings(vm) > before, 60, 3):
                break
        gate.check(f'{name}: a reading sent after the start of the broker is stored', stored, f'{sent} sent')
    finally:
        keep_log(gate, vm, name)


def moment(found, point):
    """Seconds between the two uptimes of the marker, None when it is not this point's."""
    if found[0] != point or not re.fullmatch(rb'\d+\.\d+ \d+\.\d+', found[1]):
        return None
    first, last = map(float, found[1].split())
    return last - first


def missed(bench, name, reason):
    """The cut happened at another moment: say so and bring the gateway back for the next one."""
    bench.gate.cannot_judge(f'cut at {name}', f'the cut missed its moment: {reason}')
    if not bench.boot():
        raise NotJudged('the gateway does not come back after a missed cut')


STEPS = {'idle': cut_idle, 'uplink': cut_uplink, 'timed open': cut_timed_open, 'sync': cut_sync, 'boot': cut_boot,
         **{name: cut_other_open(name) for name in OPENINGS if name != 'timed open'}}
# The kills need a running gateway; the late broker begins with a restart and needs none.
FAULTS = {'five kills': five_kills, 'late broker': late_broker}


def judge_guest(bench, steps=STEPS, faults=FAULTS):
    """Every cut once, then the faults, and at the end all openings again, whatever happened before. A point that is
    not judged does not stop the others; a gateway that stays down after a cut does."""
    try:
        make_cuts(bench, steps, faults)
    finally:
        try:
            judge_run(bench)
        except Exception as error:  # must not replace the reason why the cuts ended
            bench.gate.cannot_judge('openings of the whole run', f'{type(error).__name__}: {error}')


def reason(error):
    return error if isinstance(error, NotJudged) else f'{type(error).__name__}: {error}'


def make_cuts(bench, steps, faults):
    """A fault of this script at one point does not hide those at the later ones: the run takes hours."""
    gate6.state_rule(bench.gate, bench.rule)
    gate6.test_input(bench.gate, 'marked log lines, a zone, the openings, for the daily one also a zone with a dry '
                                 'reading and the guest clock at 05:58:30 of the next day')
    for name, step in steps.items():
        try:
            step(bench)
        except Exception as error:
            bench.gate.cannot_judge(f'cut at {name}', reason(error))
        if bench.vm.process is None or not gatelib.wait_api(bench.vm):
            raise NotJudged(f'the gateway is down after the cut at {name}; later cuts were not made')
    gate6.same_service(bench.gate, bench.vm)
    for name, fault in faults.items():
        try:
            fault(bench)
        except Exception as error:
            bench.gate.cannot_judge(name, reason(error))


def main(argv=None):
    p = gate6.rule_argument(gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0])))
    a = p.parse_args(argv)

    def body(gate, vm, cloud):
        password = secrets.token_urlsafe(18)
        gate6.commission(gate, vm, password)
        devices = gate6.add_devices(gate, vm)
        gate6.link(gate, vm, cloud, password)
        judge_guest(Bench(gate, vm, cloud, cloud.password, *devices, a.open_rule))
    return gate6.run_with_server('7 power cut', BOARDS[a.board], a, body)


if __name__ == '__main__':
    sys.exit(main())
