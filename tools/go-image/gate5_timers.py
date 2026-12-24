#!/usr/bin/env python3
"""Gate 5: with the test hooks off, every registered timer of osi-edge fires by itself.

osi-edge logs nothing on a normal tick. The gate therefore stages rows that a
tick must change, checks that no trace exists before the start, starts the
service and waits. The five daily timers need the guest clock: it is set to
shortly before the time and the service is started then, because the calendar
loop turns the wall clock into a monotonic delay when it arms
(edge/go/cmd/osi-edge/calendar_loop.go). The heartbeat, the command poll and the
health sample must come twice, which shows that they repeat. So must the short
timers that matter for water and data: once their trace is there, a second row is
staged beside the running service. The long and the daily timers are judged by one
firing, and the result says so for each; the host tests compare their intervals with 0.9.
"""
from dataclasses import dataclass, replace
from datetime import datetime, timedelta
import json
import re
import secrets
import sys
import time

import gatelib
from gatelib import BOARDS, DB, NotJudged, ask, must, sql
import gate6_interrupted_command as gate6

VALVE, SENSOR = gate6.VALVE, gate6.SENSOR
SDI12, STALE_VALVE = 'A840410000000003', 'A840410000000004'

ZONE_NAME = 'gate5-zone'
ZONE = f"(SELECT id FROM irrigation_zones WHERE name='{ZONE_NAME}')"
OWNER = '(SELECT min(id) FROM users)'
OLD_SAMPLE = 'gate5-old-sample'


@dataclass(frozen=True)
class Timer:
    """One registered timer.

    first is the seconds from the timer start to the first firing, or None for
    a daily timer, whose time is `daily`. A trace is ('sql', condition),
    ('log', regular expression) or ('request', method, path pattern) or
    ('mqtt', topic suffix); any one of the traces shows a firing. {day} is the
    staged date as 2027-01-10, {logday} as 2027/01/10. firings is how many of
    them the trace needs. again is (old, new): the stage is run once more after the
    first trace, with this change in it and in the traces, and has to be found again.
    """
    name: str
    source: str
    period: int
    first: int | None
    traces: tuple
    stage: str = ''
    daily: str = ''
    linked: bool = False
    firings: int = 1
    again: tuple = ()


SYNC = '/api/v1/sync/'
TIMERS = (
    Timer('fan-thermal-safety', 'fan.go', 60, 5, (
        # Two rows: the first firing and one tick of the repeating ticker.
        ('sql', f"(SELECT count(*) FROM gateway_health_samples WHERE gateway_device_eui<>'{OLD_SAMPLE}')>=2"),),
        'DELETE FROM gateway_health_samples;', firings=2),
    Timer('strega-reconciliation-tick', 'valve_observe_tick.go', 60, 10, (
        ('sql', f"EXISTS(SELECT 1 FROM devices WHERE deveui='{STALE_VALVE}' AND target_state='CLOSED')"),),
        "INSERT INTO devices(deveui,name,type_id,user_id,target_state,created_at,updated_at) "
        f"VALUES('{STALE_VALVE}','gate5-target','STREGA_VALVE',{OWNER},'OPEN',datetime('now'),datetime('now'));"),
    Timer('sdi12-recipe-poll-inject', 'sdi12_deploy.go', 60, 15, (
        ('sql', "EXISTS(SELECT 1 FROM sdi12_recipe_deployments WHERE last_error_code='queueing_interrupted')"),
        ('log', r'SDI12 recipe poll failed code=')),
        "INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) "
        f"VALUES('{SDI12}','gate5-sdi12','DRAGINO_SDI12',{OWNER},datetime('now'),datetime('now'));"
        "INSERT INTO sdi12_recipe_deployments(deveui,desired_version,status,commissioning_deadline_at,updated_at) "
        f"VALUES('{SDI12}',1,'queueing','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z');"),
    Timer('valve-once-tick', 'valve_timers.go', 60, 20, (
        ('sql', "EXISTS(SELECT 1 FROM valve_schedules WHERE schedule_uuid='gate5-once' AND once_state='SKIPPED')"),),
        # Three hours late: the tick must skip it, so no frame is sent.
        "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,fire_at,duration_minutes,timezone,once_state) "
        f"VALUES('gate5-once','{VALVE}','ONCE',strftime('%Y-%m-%dT%H:%M:%fZ','now','-3 hours'),1,'UTC','PENDING');",
          again=('gate5-once', 'gate5-2nd-once')),
    Timer('weather-provider-tick', 'weather_provider_tick.go', 1800, 20, (
        ('sql', 'EXISTS(SELECT 1 FROM weather_locations WHERE last_fetch_at IS NOT NULL)'),),
        'DELETE FROM weather_locations;'),
    Timer('conditional-due-tick', 'conditional_due_tick.go', 60, 25, (
        ('sql', 'EXISTS(SELECT 1 FROM irrigation_runtime_state WHERE last_trusted_tick_at IS NOT NULL)'),),
        'DELETE FROM irrigation_runtime_state;', again=('', '')),
    Timer('valve-observe-tick', 'valve_observe_tick.go', 60, 35, (
        ('sql', "EXISTS(SELECT 1 FROM valve_actuation_expectations WHERE expectation_id='gate5-observe' "
                "AND trigger IS NOT NULL)"),),
        "INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,"
        "expected_close_at,volume_source,reconciliation_state,created_at) "
        f"VALUES('gate5-observe','{VALVE}',datetime('now'),60,datetime('now'),'none','OBSERVED_COMPLETE',datetime('now'));",
          again=('gate5-observe', 'gate5-2nd-observe')),
    Timer('sdi12-archive-retention-tick', 'sdi12_retention.go', 60, 45, (
        # The row goes when the clock is trusted; after the clock was set by hand it is not, and the tick says so.
        ('sql', "NOT EXISTS(SELECT 1 FROM sdi12_transmissions WHERE raw_ascii='gate5')"),
        ('log', r'SDI12 retention: clock_untrusted_')),
        "INSERT INTO sdi12_transmissions(deveui,received_at,raw_ascii,frames_json,context_json) "
        f"VALUES('{SDI12}','2020-01-01T00:00:00.000Z','gate5','[]','{{}}');"),
    Timer('valve-clock-tick', 'valve_timers.go', 60, 90, (
        ('sql', f"EXISTS(SELECT 1 FROM valve_settings WHERE device_eui='{VALVE}' AND scheduler_status='ACTIVE')"),),
        "INSERT INTO valve_settings(device_eui,scheduler_status,skip_today_date) "
        f"VALUES('{VALVE}','SKIP_TODAY','2020-01-01') ON CONFLICT(device_eui) DO UPDATE SET "
        "scheduler_status=excluded.scheduler_status,skip_today_date=excluded.skip_today_date;", again=('', '')),
    Timer('support-delivery-tick', 'support_delivery_tick.go', 300, 300, (
        ('sql', "EXISTS(SELECT 1 FROM improvement_requests WHERE request_uuid='gate5-support' "
                "AND local_status='REJECTED')"),),
        # A payload with a status secret is rejected on the gateway: nothing is sent.
        "INSERT INTO improvement_requests(request_uuid,user_id,type,title,description,area,severity,consent_public) "
        f"VALUES('gate5-support',{OWNER},'bug','gate5','gate5','other','idea',1);"
        "UPDATE sync_outbox SET payload_json=json_object('status_secret','x'),"
        "delivered_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE event_uuid='work-request-gate5-support';"),

    Timer('outbox-retention-tick', 'outbox_retention.go', 86400, None, (
        ('sql', "NOT EXISTS(SELECT 1 FROM sync_outbox WHERE event_uuid='gate5-old')"),),
        "INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at,delivered_at) "
        "VALUES('gate5-old','DEVICE_DATA','gate5','DEVICE_DATA_APPENDED','{}','2026-01-01T00:00:00.000Z',"
        "'2026-01-01T00:00:00.000Z');", daily='02:00'),
    Timer('history-rollups-schedule', 'history_rollup.go', 86400, None, (
        ('log', r'{logday} 02:0\d:\d\d \[history-rollups\] \{{'),), daily='02:00'),
    Timer('gateway-health-rollup-tick', 'gateway_health.go', 86400, None, (
        ('sql', f"EXISTS(SELECT 1 FROM gateway_health_hourly WHERE gateway_device_eui='{OLD_SAMPLE}' "
                "AND computed_at>='{day}T02:10:00')"),),
        "INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at,mem_percent) "
        f"VALUES('{OLD_SAMPLE}',strftime('%Y-%m-%dT%H:%M:%fZ','now','-3 hours'),1);", daily='02:10'),
    Timer('daily-schedule-0600', 'daily_schedule.go', 86400, None, (
        ('sql', f"EXISTS(SELECT 1 FROM irrigation_events WHERE irrigation_zone_id={ZONE} "
                "AND created_at>='{day} 06:00:00')"),), daily='06:00'),
    Timer('dendro-daily-inject', 'dendro_schedule.go', 86400, None, (
        # The same timer also runs once 30 s after the start; the time in the line tells them apart.
        ('log', rf'{{logday}} 08:0\d:\d\d dendro analytics: Zone {ZONE_NAME} '),), daily='08:00'),

    Timer('cloud-heartbeat', 'sync_jobs.go', 60, 5, (('mqtt', 'heartbeat'),), linked=True, firings=2),
    Timer('sync-bootstrap', 'sync_jobs.go', 21600, 8, (('request', 'POST', SYNC + 'edge/bootstrap'),), linked=True),
    Timer('sync-outbox-flush', 'sync_jobs.go', 30, 15, (('request', 'POST', SYNC + 'edge/events'),),
          "INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at,"
          "gateway_device_eui) SELECT 'gate5-event','ZONE','gate5','ZONE_UPSERTED','{}',"
          "strftime('%Y-%m-%dT%H:%M:%fZ','now'),gateway_device_eui FROM sync_link_state WHERE peer_node='cloud';",
          linked=True, again=('gate5-event', 'gate5-2nd-event')),
    Timer('sync-pending-commands', 'sync_jobs.go', 30, 20,
          (('request', 'GET', SYNC + r'gateways/[^/]+/pending-commands'),), linked=True, firings=2),
    Timer('sync-history-batch', 'sync_jobs.go', 30, 25, (('request', 'POST', SYNC + 'edge/history/batches'),),
          f"INSERT INTO device_data(deveui,recorded_at,ambient_temperature) "
          f"VALUES('{SENSOR}',strftime('%Y-%m-%dT%H:%M:%fZ','now'),20.5);", linked=True, again=('20.5', '21.5')),
    Timer('command-ack-flush', 'sync_jobs.go', 30, 30, (
        ('request', 'POST', SYNC + r'gateways/[^/]+/command-acks'),),
        "INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES('990001',"
        "json_object('commandId',990001,'status','ACKED','result','APPLIED'),strftime('%Y-%m-%dT%H:%M:%fZ','now'));",
        linked=True, again=('990001', '990002')),
    Timer('sync-history-manifest', 'sync_jobs.go', 300, 35, (
        ('request', 'POST', SYNC + 'edge/history/manifests'),),
        # Without a history segment there is nothing to compare and no request.
        "INSERT OR IGNORE INTO sync_history_segments(peer_node,table_name,segment_key,hash_version,"
        "canonical_row_count,syncable_row_count,syncable_payload_hash,computed_at) "
        "VALUES('cloud','device_data','gate5',1,0,0,'gate5',strftime('%Y-%m-%dT%H:%M:%fZ','now'));", linked=True),
    Timer('sync-token-refresh', 'sync_jobs.go', 3600, 60, (('request', 'POST', '/auth/refresh-sync'),),
          'UPDATE users SET server_sync_token_expires_at=NULL WHERE server_sync_token IS NOT NULL;', linked=True),
)

# The zone and devices most stages refer to. gateway_timezone is the guest's own zone on purpose: osi-edge
# runs the 06:00 check in a newly saved zone only after one check in the old one (daily_zone.go).
COMMON_STAGE = f"""
INSERT OR REPLACE INTO app_settings(key,value) VALUES('gateway_timezone','UTC');
INSERT INTO irrigation_zones(name,user_id,zone_uuid,timezone,latitude,longitude,weather_source)
VALUES('{ZONE_NAME}',{OWNER},'00000000-0000-4000-8000-000000000005','UTC',47.0,8.0,'auto');
INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,enabled,duration_minutes)
VALUES({ZONE},'SWT_1',30,1,1);
INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at)
VALUES('{VALVE}','gate5-valve','STREGA_VALVE',{OWNER},datetime('now'),datetime('now'));
INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,dendro_enabled,created_at,updated_at)
VALUES('{SENSOR}','gate5-sensor','DRAGINO_LSN50',{OWNER},{ZONE},1,datetime('now'),datetime('now'));
"""


def stage_sql(linked):
    return ('BEGIN IMMEDIATE;\n' + COMMON_STAGE +
            '\n'.join(t.stage for t in TIMERS if t.stage and (linked or not t.linked)) + '\nCOMMIT;')

# (guest clock, daily times that fall in the phase, seconds). '' stands for the interval timers.
# The third phase starts earlier: dendro-daily-inject also runs 30 s after a start, which must not fall after 08:00.
PHASES = (('01:58:30', ('', '02:00', '02:10'), 840), ('05:58:30', ('06:00',), 240), ('07:57:00', ('08:00',), 330))
LATE_SECONDS = 180
MQTT = '/tmp/gate5-mqtt'


def second(timer):
    """The timer with the row and the traces of its second firing."""
    def change(text):
        return text.replace(*timer.again) if timer.again[0] else text
    return replace(timer, stage=change(timer.stage),
                   traces=tuple(tuple(map(change, t)) if t[0] == 'sql' else t for t in timer.traces))


def observe(vm, timers, day, cloud=None, since=0, mqtt='', after=None):
    """One reading: the names among timers whose trace is there now. after: from when on a request counts, by name."""
    fill = {'day': day, 'logday': day.replace('-', '/')}
    traces = [(timer.name, *trace) for timer in timers for trace in timer.traces]
    needed = {timer.name: timer.firings for timer in timers}
    seen = set()
    queries = [f"SELECT '{name}' WHERE {rest[0].format(**fill)};" for name, kind, *rest in traces if kind == 'sql']
    if queries:
        seen.update(sql(vm, 'timer rows', '\n'.join(queries)).split())
    lines = [(name, rest[0].format(**fill)) for name, kind, *rest in traces if kind == 'log']
    if lines:
        log = ask(vm, 'timer log', "logread | grep -E 'osi-edge.*(rollups|analytics|SDI12)' | tail -n 200")[1]
        seen.update(name for name, pattern in lines if re.search(pattern, log))
    if cloud is not None:
        paths = [(r['method'], r['path'], r['at']) for r in cloud.received[since:]]
        seen.update(name for name, kind, *rest in traces if kind == 'request' and sum(
            method == rest[0] and re.fullmatch(rest[1] + '(/conditional-irrigation-v1)?', path) is not None
            and at >= (after or {}).get(name, at) for method, path, at in paths) >= needed[name])
    if mqtt:
        topics = ask(vm, 'timer messages', f"cut -d' ' -f1 {mqtt}")[1].split()
        seen.update(name for name, kind, *rest in traces if kind == 'mqtt' and sum(
            re.fullmatch(f'devices/[0-9A-F]{{16}}/{rest[0]}', topic) is not None for topic in topics) >= needed[name])
    return seen


def judge(gate, timers, first_seen, linked, again=()):
    """One check per timer. first_seen maps a name to seconds after the service start, again those of the second row."""
    for timer in timers:
        due = f'daily at {timer.daily}' if timer.daily else f'first firing due after {timer.first} s'
        name = f'timer {timer.name} fires by itself'
        after = first_seen.get(timer.name)
        if timer.linked and not linked:
            gate.cannot_judge(name, 'it does nothing on an unlinked gateway and the gateway is not linked')
        elif after is None:
            gate.check(name, False, f'{due}; no trace seen')
        else:
            # Readings are 10 s apart and a loaded emulator is slow; a missed period is still seen.
            late = not timer.daily and after > timer.first + LATE_SECONDS
            once = bool(timer.again) and timer.name not in again
            slow = timer.name in again and again[timer.name] - after > timer.period + LATE_SECONDS
            gate.check(name, not late and not once and not slow, f'{due}; trace seen {after:.0f} s after the start; ' + (
                'it did not fire again for a second row' if once else
                f'second row seen only after {again[timer.name]:.0f} s, its period is {timer.period} s' if slow else
                f'second row seen after {again[timer.name]:.0f} s, so it repeats' if timer.again else
                'two firings, so it repeats' if timer.firings == 2 else 'one firing, the interval is not proven'))


def hooks_off(gate, vm, when):
    names = must(vm, 'service environment', gatelib.MAIN_PID + "tr '\\0' '\\n' </proc/$(main_pid)/environ | cut -d= -f1").split()
    if 'OSI_EDGE_DB' not in names:
        raise NotJudged('the environment of osi-edge could not be read')
    found = [n for n in names if re.match('OSI_EDGE_(TEST|DATA_ROOT|EVENT_TRACE)|OSI_TRACE', n)]
    answer = ask(vm, 'test route', 'curl -s -m 5 http://127.0.0.1:1880/__test/ready')[1]
    ready = re.search(r'"nonce"', answer) is not None
    gate.check(f'the test hooks are off ({when})', not found and not ready,
               ', '.join(found) or ('/__test/ready answers' if ready else ''))


def restart_at(vm, clock, rows=''):
    """Stop the service, set the guest clock and stage rows; the service stays stopped."""
    must(vm, 'stop service', """/etc/init.d/osi-edge stop
for i in $(seq 1 60); do pidof osi-edge >/dev/null || exit 0; sleep 1; done
exit 1""", 150)
    must(vm, 'set clock', f"date -s '{clock}' && [ \"$(date +%z)\" = +0000 ]")
    if rows:
        stage(vm, rows)


def stage(vm, rows):
    must(vm, 'stage rows', f"sqlite3 -batch -bail -cmd '.timeout 30000' {DB} <<'SQL'\n{rows}\nSQL")


def next_day(vm):
    """A day ahead, so that every step moves the clock forward."""
    return (datetime.strptime(must(vm, 'date', 'date +%Y-%m-%d'), '%Y-%m-%d') + timedelta(days=1)).strftime('%Y-%m-%d')


def watch(vm, timers, day, seconds, **sources):
    """Start the service and read until every timer has its traces or the time is over: seconds to the first, to the second."""
    early = observe(vm, timers, day, **sources)
    if early:
        raise NotJudged(f'traces are there before the service starts: {", ".join(sorted(early))}')
    must(vm, 'start service', '/etc/init.d/osi-edge start')
    began, seen, again, waiting, after = time.monotonic(), {}, {}, [], {}
    while time.monotonic() - began < seconds and (len(seen) < len(timers) or waiting):
        time.sleep(10)
        for name in observe(vm, [t for t in timers if t.name not in seen], day, **sources):
            seen[name] = time.monotonic() - began
            timer = next(t for t in timers if t.name == name)
            if timer.again:
                waiting.append(second(timer))
                stage(vm, waiting[-1].stage)
                # One firing may send several requests; the next one is a period away.
                after[name] = time.monotonic() + timer.period / 4
        for name in observe(vm, waiting, day, after=after, **sources) if waiting else ():
            again[name] = time.monotonic() - began
            waiting = [t for t in waiting if t.name != name]
    return seen, again


def judge_guest(gate, vm, cloud, phases=PHASES):
    sources = {'cloud': cloud, 'mqtt': MQTT} if cloud is not None else {}
    if cloud is not None:
        must(vm, 'listen', f"mosquitto_sub -v -t 'devices/#' >{MQTT} 2>/dev/null & sleep 2; pidof mosquitto_sub")
    day = next_day(vm)
    judged = [t for t in TIMERS if cloud is not None or not t.linked]
    seen, again = {}, {}
    for clock, times, seconds in phases:
        restart_at(vm, f'{day} {clock}', stage_sql(cloud is not None) if '' in times else '')
        gate6.test_input(gate, f'osi-edge stopped, guest clock set to {day} {clock}'
                               + (', rows staged for the timers' if '' in times else '') + ', osi-edge started')
        if cloud is not None:
            must(vm, 'empty messages', f': >{MQTT}')
            sources['since'] = len(cloud.received)
        for total, new in zip((seen, again), watch(vm, [t for t in judged if t.daily in times], day, seconds, **sources)):
            total.update(new)
        if not gatelib.wait_api(vm):
            raise NotJudged(f'osi-edge does not answer after the start at {clock}')
        hooks_off(gate, vm, f'start at {clock}')
        log = gate.keep(gate.out/f'osi-edge-{clock.replace(":", "")}.log')
        log.write_text(ask(vm, 'keep log', 'logread | grep osi-edge | tail -n 400')[1] + '\n')
    judge(gate, TIMERS, seen, cloud is not None, again)
    if cloud is not None:
        gate6.same_service(gate, vm)
    gate.fact('seconds from the service start to the first trace', {k: round(v) for k, v in seen.items()})


def main(argv=None):
    p = gatelib.guest_arguments(gatelib.arguments(__doc__.splitlines()[0]))
    a = p.parse_args(argv)

    def body(gate, vm, cloud):
        gate6.commission(gate, vm, secrets.token_urlsafe(18), cloud)
        judge_guest(gate, vm, cloud)
    return gate6.run_with_server('5 real timers', BOARDS[a.board], a, body)


if __name__ == '__main__':
    sys.exit(main())
