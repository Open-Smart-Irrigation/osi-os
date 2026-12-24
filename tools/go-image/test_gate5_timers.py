"""Host tests of gate 5. No emulator: guest scripts run in sh on a copy of the 0.9 seed database."""
import contextlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import types
import unittest
from unittest import mock

import gatelib
from gatelib import NotJudged
import gate5_timers as gate5

SEED = Path(__file__).resolve().parents[2]/('conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db')
REPO = Path(__file__).resolve().parents[2]
SOURCES = Path(__file__).resolve().parents[2]/'edge/go/cmd/osi-edge'


class Clock:
    """time for the gates: sleeping costs nothing."""

    def __init__(self):
        self.now = 1000.0

    def monotonic(self):
        self.now += 0.01
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class Guest:
    """A guest without a machine: its scripts run in sh on small files, some steps are answered by name."""
    API_WAIT_SECONDS = 60

    def __init__(self, root):
        self.root, self.answers, self.process, self.log = Path(root), {}, 1, []
        (self.root/'bin').mkdir()
        self.db = self.root/'farming.db'
        shutil.copy(SEED, self.db)
        self.db.chmod(0o600)
        self.tool('sleep', 'exec /bin/sleep 0.01')
        self.sql("INSERT INTO users(username,password_hash,created_at) VALUES('gate-admin','x',datetime('now'))")

    def tool(self, name, body):
        path = self.root/'bin'/name
        path.write_text(f'#!/bin/sh\n{body}\n')
        path.chmod(0o755)

    def sql(self, query):
        return subprocess.run(['sqlite3', '-bail', self.db], input=query, text=True, check=True,
                              capture_output=True).stdout.strip()

    def command(self, shell, timeout=90, *, until=None):
        label = shell.partition('\n')[0].removeprefix('# gate:')
        self.log.append(label)
        if label in self.answers:
            answer = self.answers[label]
            return answer(shell) if callable(answer) else answer
        for real, stand_in in (('/data/db/farming.db', self.db), ('/srv/chirpstack/chirpstack.sqlite', self.root/'cs.sqlite'),
                               ('/dev/console', self.root/'console')):
            shell = shell.replace(real, str(stand_in))
        done = subprocess.run(['sh', '-c', shell], capture_output=True, text=True, timeout=30,
                              env={'PATH': f'{self.root}/bin:{os.environ["PATH"]}'})
        console = self.root/'console'
        if until and console.exists() and (marker := re.search(until, console.read_bytes())):
            return None, marker.groups()
        return done.returncode, done.stdout.strip()


class GateCase(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        (self.root/'guest').mkdir()
        self.vm = Guest(self.root/'guest')
        self.gate = gatelib.Gate('test', gatelib.BOARDS['pi5'], SEED, self.root/'out')
        self.clock = Clock()
        quiet = contextlib.redirect_stdout(io.StringIO())
        quiet.__enter__()
        self.addCleanup(quiet.__exit__, None, None, None)

    def use_clock(self, *modules):
        for module in (gatelib, *modules):
            patch = mock.patch.object(module, 'time', self.clock)
            patch.start()
            self.addCleanup(patch.stop)

    def red(self):
        return [c['name'] for c in self.gate.checks if not c['ok']]


# What one tick does to the staged rows, per timer.
EFFECTS = {
    'fan-thermal-safety': "INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at) VALUES('x','1'),('x','2');",
    'strega-reconciliation-tick': "UPDATE devices SET target_state='CLOSED' WHERE deveui='A840410000000004';",
    'sdi12-recipe-poll-inject': "UPDATE sdi12_recipe_deployments SET last_error_code='queueing_interrupted';",
    'valve-once-tick': "UPDATE valve_schedules SET once_state='SKIPPED' WHERE schedule_uuid LIKE 'gate5-%once';",
    'weather-provider-tick': "INSERT INTO weather_locations(location_key,provider,latitude,longitude,last_fetch_at) "
                             "VALUES('a','open_meteo',1,1,'x');",
    'conditional-due-tick': "INSERT INTO irrigation_runtime_state(singleton_id,last_trusted_tick_at) VALUES(1,'x');",
    'valve-observe-tick': "UPDATE valve_actuation_expectations SET trigger='manual';",
    'sdi12-archive-retention-tick': 'DELETE FROM sdi12_transmissions;',
    'valve-clock-tick': "UPDATE valve_settings SET scheduler_status='ACTIVE';",
    'support-delivery-tick': "UPDATE improvement_requests SET local_status='REJECTED';",
}
HOURLY = 'INSERT INTO gateway_health_hourly(gateway_device_eui,hour_start,computed_at) VALUES(\'{}\',\'x\',\'{}\');'


class Registry(unittest.TestCase):
    """The table of timers must follow the source: a new timer without a row here is a gap in the gate."""

    def registered(self):
        found = {}
        for path in SOURCES.glob('*.go'):
            text = path.read_text()
            if path.name.endswith('_test.go') or path.name == 'timers.go' or re.search(r'(?m)^//go:build .*\beventtrace\b', text) and \
                    '!eventtrace' not in text:
                continue
            for calendar, name, period, first in re.findall(
                    r'(?m)^\s*register(Calendar)?Timer\(([^,]+), ([^,]+), ([^,)]+)', text):
                if not name.startswith('"'):    # a constant of the same file
                    name = re.search(rf'\b{name}\s*=\s*("[^"]+")', text)[1]
                found[name.strip('"')] = (path.name, bool(calendar), period, first)
        return found

    def test_no_registration_escapes_the_table(self):
        """registered() needs a registration at the start of its line; count the calls wherever they stand."""
        calls = 0
        for path in SOURCES.glob('*.go'):
            if not path.name.endswith('_test.go') and path.name != 'timers.go':
                code = re.sub(r'(?m)//.*$', '', path.read_text())
                calls += len(re.findall(r'(?<!func )\bregister(?:Calendar)?Timer\(', code))
        self.assertEqual(calls, len(gate5.TIMERS))

    def seconds(self, text):
        product = 1
        for part in text.split('*'):
            part = part.strip()
            product *= {'time.Second': 1, 'time.Minute': 60, 'time.Hour': 3600}.get(part) or int(part)
        return product

    def test_every_registered_timer_has_a_row(self):
        found = self.registered()
        self.assertEqual({t.name for t in gate5.TIMERS}, set(found))
        for timer in gate5.TIMERS:
            source, calendar, period, first = found[timer.name]
            self.assertEqual((timer.source, bool(timer.daily)), (source, calendar), timer.name)
            if not calendar:
                self.assertEqual(timer.period, self.seconds(period), timer.name)
                # A first firing of 0 means after one period.
                self.assertEqual(timer.first, self.seconds(first) or timer.period, timer.name)

    def test_every_interval_is_that_of_0_9(self):
        """Name by name against the timers in the flows of 0.9; so the source has them too (test above)."""
        names = json.loads((REPO/'edge/harness/timers.json').read_text())
        flows = json.loads((REPO/'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json').read_text())
        nodes = {n['id']: n for n in flows if n['type'] == 'inject'}
        for timer in gate5.TIMERS:
            node = nodes[names.get(timer.name, {'node-red': timer.name})['node-red']]
            self.assertFalse(node.get('d'), timer.name)
            if timer.name == 'daily-schedule-0600':     # armed in the flow, in the farm's time zone, not by the inject node
                self.assertEqual((node['repeat'], node['crontab'], names[timer.name]['cadence']), ('', '', 'cron 00 06 * * *'))
            elif timer.daily:
                minute, hour, *rest = node['crontab'].split()
                self.assertEqual((f'{int(hour):02}:{int(minute):02}', rest), (timer.daily, ['*'] * 3), timer.name)
            else:
                first = float(node['onceDelay']) if node['once'] else float(node['repeat'])
                self.assertEqual((float(node['repeat']), first), (timer.period, timer.first), timer.name)

    def test_the_short_timers_for_water_and_data_must_repeat(self):
        self.assertEqual({t.name for t in gate5.TIMERS if t.again}, {
            'valve-once-tick', 'conditional-due-tick', 'valve-observe-tick', 'valve-clock-tick',
            'sync-outbox-flush', 'command-ack-flush', 'sync-history-batch'})

    def test_every_daily_time_falls_in_a_phase(self):
        for timer in gate5.TIMERS:
            self.assertEqual(sum(timer.daily in times for _, times, _ in gate5.PHASES), 1, timer.name)


class Interval(GateCase):
    PHASE = (('01:58:30', ('',), 700),)

    def setUp(self):
        super().setUp()
        self.use_clock(gate5)
        self.vm.answers.update({
            'stop service': (0, ''), 'set clock': (0, ''), 'date': (0, '2027-01-09'), 'timer log': (0, ''),
            'service environment': (0, 'OSI_EDGE_DB\nDEVICE_EUI'), 'test route': (0, '{"message":"no"}'),
            'keep log': (0, ''), 'api up': (0, '')})

    def run_gate(self, broken=(), late=(), once=(), slow=()):
        begun = []
        periods = {t.name: t.period for t in gate5.TIMERS if t.again}

        def start(_):
            begun.append(self.clock.now)
            return 0, ''

        def rows(shell):
            for name, effect in EFFECTS.items():
                due = {t.name: t.first for t in gate5.TIMERS}[name] + (400 if name in late else 0)
                due += done[name] * (periods.get(name, 0) + (400 if name in slow else 0))
                if begun and name not in broken and self.clock.now - begun[0] >= due and \
                        done[name] <= (name in periods and name not in once):
                    self.vm.sql(effect)
                    done[name] += 1
            del self.vm.answers['timer rows']
            try:
                return self.vm.command(shell)
            finally:
                self.vm.answers['timer rows'] = rows
        done = dict.fromkeys(EFFECTS, 0)
        self.vm.answers.update({'start service': start, 'timer rows': rows})
        gate5.judge_guest(self.gate, self.vm, None, self.PHASE)
        names = {t.name for t in gate5.TIMERS if t.daily == '' and not t.linked}
        return [n for n in names if f'timer {n} fires by itself' in self.red()]

    def test_the_stage_fits_the_seed_and_every_effect_is_seen(self):
        self.assertEqual(self.run_gate(), [])

    def test_clock_steps_and_rows_are_listed_as_test_input(self):
        self.run_gate()
        self.assertEqual(self.gate.facts['test input'], ['osi-edge stopped, guest clock set to 2027-01-10 01:58:30, '
                                                         'rows staged for the timers, osi-edge started'])

    def test_control_each_timer_that_never_fires_is_red(self):
        # One run with half of them broken, one with the other half: every row can fail.
        names = sorted(EFFECTS)
        self.assertCountEqual(self.run_gate(broken=names[::2]), names[::2])

    def test_control_the_other_half(self):
        names = sorted(EFFECTS)
        self.assertCountEqual(self.run_gate(broken=names[1::2]), names[1::2])

    def test_the_result_says_per_timer_what_is_proven(self):
        self.run_gate()
        details = {c['name'].split()[1]: c['detail'] for c in self.gate.checks if c['name'].startswith('timer ')}
        repeats = {name for name, detail in details.items() if 'so it repeats' in detail}
        self.assertEqual(repeats, {'fan-thermal-safety', 'valve-once-tick', 'conditional-due-tick', 'valve-observe-tick',
                                   'valve-clock-tick'})
        self.assertTrue(all('one firing, the interval is not proven' in detail
                            for name, detail in details.items() if name in EFFECTS and name not in repeats))

    def test_control_a_timer_that_fires_once_and_stops_is_red(self):
        names = ['conditional-due-tick', 'valve-clock-tick', 'valve-observe-tick', 'valve-once-tick']
        self.assertCountEqual(self.run_gate(once=names), names)
        self.assertEqual({c['detail'].rpartition('; ')[2] for c in self.gate.checks if c['name'].split()[1] in names},
                         {'it did not fire again for a second row'})

    def test_control_a_second_firing_that_comes_late_is_red(self):
        names = ['conditional-due-tick', 'valve-clock-tick', 'valve-observe-tick', 'valve-once-tick']
        self.assertCountEqual(self.run_gate(slow=names), names)
        for detail in [c['detail'] for c in self.gate.checks if c['name'].split()[1] in names]:
            self.assertRegex(detail, r'second row seen only after \d+ s, its period is 60 s$')

    def test_a_dashboard_that_does_not_answer_after_the_start_is_not_judged(self):
        self.vm.answers['api up'] = (1, '')
        with self.assertRaisesRegex(NotJudged, 'does not answer after the start'):
            self.run_gate()

    def test_a_guest_clock_outside_utc_is_not_judged(self):
        del self.vm.answers['set clock']
        for zone, good in (('+0000', True), ('+0100', False)):
            self.vm.tool('date', f'[ "$1" = -s ] || echo {zone}')
            if good:
                gate5.restart_at(self.vm, '2027-01-10 01:58:30')
            else:
                with self.assertRaisesRegex(NotJudged, 'set clock'):
                    gate5.restart_at(self.vm, '2027-01-10 01:58:30')

    def test_control_a_late_timer_is_red(self):
        self.assertEqual(self.run_gate(late=['conditional-due-tick']), ['conditional-due-tick'])

    def test_control_a_trace_before_the_start_is_not_judged(self):
        with mock.patch.object(gate5, 'stage_sql', lambda linked: EFFECTS['conditional-due-tick']):
            with self.assertRaisesRegex(NotJudged, 'conditional-due-tick'):
                self.run_gate()

    def test_without_a_link_the_cloud_timers_are_not_judged(self):
        self.run_gate()
        self.assertEqual(len(self.gate.unjudged), sum(t.linked for t in gate5.TIMERS))

    def test_control_test_hooks(self):
        for label, answer in (('service environment', (0, 'OSI_EDGE_DB\nOSI_EDGE_TEST_HOOKS')),
                              ('test route', (0, '{"ok":true,"nonce":"x"}'))):
            before = self.vm.answers[label]
            self.vm.answers[label] = answer
            gate5.hooks_off(self.gate, self.vm, label)
            self.vm.answers[label] = before
        self.assertEqual(self.red(), ['the test hooks are off (service environment)', 'the test hooks are off (test route)'])

    def test_the_environment_is_that_of_the_main_process(self):
        root = self.vm.root
        self.vm.tool('pidof', 'echo 4712 4711')        # the first is a helper that osi-edge has just started
        for pid, over, names in ((4711, 1, 'OSI_EDGE_DB=x\0OSI_EDGE_TEST_HOOKS=1\0'), (4712, 4711, 'OSI_EDGE_DB=x\0')):
            (root/f'proc/{pid}').mkdir(parents=True)
            (root/f'proc/{pid}/status').write_text(f'PPid:\t{over}\n')
            (root/f'proc/{pid}/environ').write_text(names)
        del self.vm.answers['service environment']
        run = self.vm.command
        self.vm.command = lambda shell, *a, **k: run(shell.replace('/proc/', f'{root}/proc/'), *a, **k)
        gate5.hooks_off(self.gate, self.vm, 'x')
        self.assertEqual(self.red(), ['the test hooks are off (x)'])

    def test_unreadable_environment_is_not_judged(self):
        self.vm.answers['service environment'] = (0, '')
        with self.assertRaises(NotJudged):
            gate5.hooks_off(self.gate, self.vm, 'x')


class DailyAndLinked(GateCase):
    DAY = '2027-01-10'

    def seen(self, names, **sources):
        return gate5.observe(self.vm, [t for t in gate5.TIMERS if t.name in names], self.DAY, **sources)

    def test_daily_rows(self):
        self.vm.sql(gate5.stage_sql(False))
        names = {'outbox-retention-tick', 'gateway-health-rollup-tick', 'daily-schedule-0600'}
        self.assertEqual(self.seen(names), set())
        # A roll-up or a schedule run of an earlier time is not this firing.
        self.vm.sql(HOURLY.format(gate5.OLD_SAMPLE, '2027-01-10T01:58:40.000Z'))
        self.vm.sql("INSERT INTO irrigation_events(irrigation_zone_id,user_id,action,created_at) SELECT id,1,'skip',"
                    "'2027-01-10 05:58:59' FROM irrigation_zones")
        self.assertEqual(self.seen(names), set())
        self.vm.sql("DELETE FROM sync_outbox WHERE event_uuid='gate5-old';"
                    "UPDATE gateway_health_hourly SET computed_at='2027-01-10T02:10:00.004Z';"
                    "UPDATE irrigation_events SET created_at='2027-01-10 06:00:00'")
        self.assertEqual(self.seen(names), names)

    def test_daily_log_lines(self):
        # Recorded from osi-edge at 5b0136fb9 on the host, times changed.
        line = 'Sun Jan 10 08:00:01 2027 daemon.err osi-edge[2100]: 2027/01/10 {} {}'
        names = {'dendro-daily-inject', 'history-rollups-schedule'}
        dendro = 'dendro analytics: Zone gate5-zone [2027-01-09]: unknown → maintain'
        rollups = '[history-rollups] {"generatedAt":"2027-01-10T02:00:00.002Z","zones":1}'
        self.vm.answers['timer log'] = (0, line.format('07:57:33', dendro) + '\n' + line.format('01:59:59', rollups))
        self.assertEqual(self.seen(names), set())     # the run 30 s after a start is not the daily one
        self.vm.answers['timer log'] = (0, line.format('08:00:00', dendro) + '\n' + line.format('02:00:00', rollups))
        self.assertEqual(self.seen(names), names)

    def test_requests_and_messages(self):
        linked = [t for t in gate5.TIMERS if t.linked]
        eui = '0016C001F1000001'
        paths = [('POST', '/api/v1/sync/edge/bootstrap/conditional-irrigation-v1'), ('POST', '/api/v1/sync/edge/events'),
                 ('GET', f'/api/v1/sync/gateways/{eui}/pending-commands'), ('POST', '/api/v1/sync/edge/history/batches'),
                 ('POST', f'/api/v1/sync/gateways/{eui}/command-acks'), ('POST', '/api/v1/sync/edge/history/manifests'),
                 ('POST', '/auth/refresh-sync'), ('GET', f'/api/v1/sync/gateways/{eui}/pending-commands')]
        cloud = types.SimpleNamespace(received=[{'method': m, 'path': p, 'at': 0} for m, p in paths])
        beat = f'devices/{eui}/heartbeat\n'
        self.vm.answers['timer messages'] = (0, beat + f'devices/{eui}/telemetry\n' + beat)
        self.assertEqual(gate5.observe(self.vm, linked, self.DAY, cloud=cloud, mqtt='/x'), {t.name for t in linked})
        # One heartbeat and one command poll do not show that the timer repeats.
        cloud.received.pop()
        self.vm.answers['timer messages'] = (0, beat)
        self.assertEqual({t.name for t in linked} - gate5.observe(self.vm, linked, self.DAY, cloud=cloud, mqtt='/x'),
                         {'cloud-heartbeat', 'sync-pending-commands'})
        # Requests of before the service start do not count, nor does another message.
        self.vm.answers['timer messages'] = (0, f'devices/{eui}/telemetry')
        self.assertEqual(gate5.observe(self.vm, linked, self.DAY, cloud=cloud, since=len(paths), mqtt='/x'), set())

    def test_the_linked_stage_fits_the_seed(self):
        self.vm.sql(gate5.stage_sql(True))
        for timer in gate5.TIMERS:
            if timer.again:
                self.vm.sql(gate5.second(timer).stage)
        self.assertEqual(self.vm.sql("SELECT count(*) FROM command_ack_outbox WHERE command_id IN ('990001','990002')"), '2')

    def test_a_second_request_counts_a_quarter_period_after_the_second_row(self):
        """A burst of requests in one firing is no second firing."""
        self.use_clock(gate5)
        timers = [t for t in gate5.TIMERS if t.linked and t.again]
        for gap, repeats in ((1, False), (30, True)):
            cloud = types.SimpleNamespace(received=[])

            def start(_):
                for timer in timers:
                    path = timer.traces[0][2].replace('[^/]+', 'x')
                    cloud.received += [{'method': 'POST', 'path': path, 'at': self.clock.now + at} for at in (1, 1 + gap)]
                return 0, ''
            self.vm.answers.update({'start service': start, 'stage rows': (0, '')})
            class Visible:
                received = property(lambda _: [r for r in cloud.received if r['at'] <= self.clock.now])
            seen, again = gate5.watch(self.vm, timers, self.DAY, 120, cloud=Visible())
            self.assertEqual((set(seen), set(again)), ({t.name for t in timers}, {t.name for t in timers if repeats}))


if __name__ == '__main__':
    unittest.main()
