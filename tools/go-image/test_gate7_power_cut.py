"""Host tests of gate 7: damaged and healthy SQLite files, stand-in devices and server."""
import contextlib
import sqlite3
import subprocess
import threading
import time
import types
import unittest
from unittest import mock

import gate6_interrupted_command as gate6
import gate7_power_cut as gate7
import gatelib
from gate7_power_cut import SENSOR, VALVE
from gatelib import NotJudged
from test_gate5_timers import GateCase, SOURCES
from test_gate6_interrupted_command import CHANGE, request, server

EMPTY = types.SimpleNamespace(items=(), error='')
OPEN = (7, 2, '410A')


def damage(path):
    """Overwrite the middle of a page that holds rows, as a torn write leaves it."""
    db = sqlite3.connect(path)
    db.executescript("CREATE TABLE IF NOT EXISTS probe(x); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 "
                     "FROM n WHERE i<2000) INSERT INTO probe SELECT hex(randomblob(40)) FROM n;")
    page = db.execute("SELECT rootpage FROM sqlite_master WHERE name='probe'").fetchone()[0]
    size = db.execute('PRAGMA page_size').fetchone()[0]
    db.close()
    with open(path, 'r+b') as f:
        f.seek((page - 1)*size)
        f.write(b'\xa5'*size)


class CutCase(GateCase):
    def setUp(self):
        super().setUp()
        self.use_clock(gate6, gate7)
        self.vm.sql("INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) VALUES"
                    f"('{VALVE}','v','STREGA_VALVE',1,'x','x'),('{SENSOR}','s','DRAGINO_LSN50',1,'x','x')")
        with contextlib.closing(sqlite3.connect(self.vm.root/'cs.sqlite')) as db:
            db.execute('CREATE TABLE t(x)')
        self.vm.answers.update({'api up': (0, ''), 'settle': (0, ''), 'login': (200, 'kept'), 'service state': (0, 'same')})
        self.gate.facts[gate6.SERVICE] = ['same']
        self.vm.stop = mock.Mock(side_effect=lambda cut=False: self.after_cut())
        self.vm.start = mock.Mock()
        self.vm.send = mock.Mock()
        self.after_cut = lambda: None
        self.sensor, self.valve = mock.Mock(), mock.Mock(frames=[], counter=0)
        self.sensor.send.side_effect = lambda payload: self.reading()
        self.cloud = server()
        self.vm.sql("INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at) VALUES"
                    "('g','2026-01-01T00:00:00.000Z'),('g','2026-01-01T00:01:00.000Z')")
        self.bench = gate7.Bench(self.gate, self.vm, self.cloud, 'p', self.valve, self.sensor, 'before')
        for name, value in (('tune_in', mock.Mock()), ('_chirpstack_queue', lambda *a: EMPTY),
                            ('login', lambda *a: True), ('http', lambda *a, **k: (201, ''))):
            self.patch(gate7, name, value)
        self.patch(gate6, 'deliver_queue', mock.Mock())
        self.patch(gatelib, 'restarted', mock.Mock())

    def patch(self, module, name, value):
        patch = mock.patch.object(module, name, value)
        patch.start()
        self.addCleanup(patch.stop)

    def reading(self, age='0 seconds'):
        self.vm.sql("INSERT INTO device_data(deveui,recorded_at,ambient_temperature) "
                    f"VALUES('{SENSOR}',strftime('%Y-%m-%dT%H:%M:%fZ','now','{age}'),1)")

    LOSE = "DELETE FROM gateway_health_samples WHERE sampled_at LIKE '%01:00.000Z'"

    def lost_row(self, name, cut):
        """The control every cut needs: it takes a row that was on the card long before."""
        after = self.after_cut
        self.after_cut = lambda: (after(), self.vm.sql(self.LOSE))
        cut()
        self.assertEqual(self.red(), [f'{name}: rows older than a minute are still there'])

    def unjudged(self):
        return [u['name'] for u in self.gate.unjudged]


class AfterACut(CutCase):
    def setUp(self):
        super().setUp()
        self.bench.remember()

    def test_only_old_rows_are_asked_for(self):
        self.reading('-59 seconds')
        self.reading('-61 seconds')
        before = len(self.bench.rows)
        self.assertEqual(len(self.bench.remember()), before + 1)

    def test_control_an_id_that_is_given_out_again_is_another_row(self):
        self.vm.sql(self.LOSE + "; UPDATE gateway_health_samples SET sampled_at='2026-01-01T00:02:00.000Z'")
        gate7.recovered(self.bench, 'x')
        self.assertEqual(self.red(), ['x: rows older than a minute are still there'])
        self.assertIn('2 of 2', next(c['detail'] for c in self.gate.checks if not c['ok']))

    def test_without_an_old_row_nothing_is_judged(self):
        self.bench.rows.clear()
        with self.assertRaisesRegex(NotJudged, 'no row was old enough'):
            gate7.recovered(self.bench, 'x')

    def test_control_a_marked_log_line_is_lost_at_a_later_cut(self):
        self.bench.lines = {10.0, 20.0}
        self.vm.answers['marked lines'] = (0, 'x osi-gate7: line 10.00\nx osi-gate7: line 20.00')
        gate7.recovered(self.bench, 'x')
        self.assertEqual(self.red(), [])
        self.vm.answers['marked lines'] = (0, 'x osi-gate7: line 20.00')
        gate7.recovered(self.bench, 'x')
        self.assertEqual(self.red(), ['x: the marked log lines from before the idle cut are still there'])
        gate7.recovered(self.bench, 'y')        # the next cut answers for its own losses
        self.assertEqual(len(self.red()), 1)

    def test_a_healthy_gateway_passes(self):
        self.assertTrue(gate7.recovered(self.bench, 'x'))
        self.assertEqual(self.red(), [])

    def test_control_broken_page(self):
        damage(self.vm.db)
        gate7.intact(self.gate, self.vm, 'x')
        self.assertIn('x: the farm database is intact', self.red())
        self.assertNotIn('x: the ChirpStack database is intact', self.red())

    def test_control_broken_page_in_the_chirpstack_database(self):
        damage(self.vm.root/'cs.sqlite')
        gate7.intact(self.gate, self.vm, 'x')
        self.assertEqual(self.red(), ['x: the ChirpStack database is intact'])

    def test_control_broken_reference(self):
        self.vm.sql("PRAGMA foreign_keys=OFF; UPDATE devices SET user_id=99 WHERE type_id='STREGA_VALVE'")
        gate7.intact(self.gate, self.vm, 'x')
        self.assertEqual(self.red(), ['x: no broken reference in the farm database'])

    def test_control_no_boot(self):
        for broken in ({'api': (1, '')}, {'start': TimeoutError('guest serial timed out')}):
            self.gate.checks = []
            self.vm.answers['api up'] = broken.get('api', (0, ''))
            self.vm.start.side_effect = broken.get('start')
            self.assertFalse(gate7.recovered(self.bench, 'x'))
            self.assertEqual(self.red(), ['x: the gateway boots and its dashboard server answers'])

    def test_control_no_reading_after_the_boot(self):
        self.sensor.send.side_effect = None
        gate7.recovered(self.bench, 'x')
        self.assertEqual(self.red(), ['x: a new sensor reading is stored after the boot'])


class Idle(CutCase):
    def setUp(self):
        super().setUp()
        self.vm.answers.update({'quiet': (0, '200.00'), 'log file': (0, gate7.LOG_FILE), 'mark log': self.mark,
                                'marked lines': lambda shell: (0, '\n'.join(self.lines))})
        self.uptime, self.lines = 100.0, []

    def mark(self, shell):
        """One long call writes lines every five seconds, each later call writes one."""
        for _ in range(1 if self.lines else 15):
            self.uptime += 5
            self.lines.append(f'Sun Jan 10 00:00:00 2027 user.notice osi-gate7: line {self.uptime:.2f}')
        return 0, f'{self.uptime:.2f}'

    def lose(self, seconds):
        """The cut at uptime 200 takes the lines of the last seconds."""
        self.lines = [line for line in self.lines if 200 - float(line.split()[-1]) > seconds]

    def test_pass(self):
        gate7.cut_idle(self.bench)
        self.assertEqual((self.red(), self.unjudged()), ([], []))
        self.vm.stop.assert_called_once_with(cut=True)
        # The youngest marked line was written just before the cut, after the long call.
        ages = self.gate.facts['system log: age in seconds of the lines before the cut that are there']
        self.assertEqual((len(ages), ages[0]), (16, 20))
        self.assertEqual(self.bench.lines, {105.0 + 5*i for i in range(8)})     # 60 s and older at the cut

    def test_control_an_old_row_is_lost(self):
        self.lost_row('idle', lambda: gate7.cut_idle(self.bench))

    def test_without_an_old_row_there_is_no_cut(self):
        self.vm.sql('DELETE FROM gateway_health_samples')
        with self.assertRaisesRegex(NotJudged, 'no row is old enough'):
            gate7.cut_idle(self.bench)
        self.vm.stop.assert_not_called()

    def test_an_open_command_or_a_waiting_frame_is_not_idle(self):
        waiting = types.SimpleNamespace(items=('frame',), error='')
        with mock.patch.object(gate7, '_chirpstack_queue', lambda *a: waiting), self.assertRaises(NotJudged):
            gate7.cut_idle(self.bench)
        self.vm.sql("INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,"
                    "commanded_duration_seconds,expected_close_at,volume_source,created_at) "
                    f"VALUES('e','{VALVE}','x',600,'x','none','x')")
        with self.assertRaises(NotJudged):
            gate7.cut_idle(self.bench)
        self.vm.stop.assert_not_called()

    def test_a_log_without_an_old_line_is_not_judged(self):
        with self.assertRaisesRegex(NotJudged, 'no marked log line was old enough'):
            gate7.judge_log(self.gate, {150.0}, {150.0}, 200.0)

    def test_quiet_means_two_equal_readings_of_the_log(self):
        del self.vm.answers['quiet']
        wal = self.vm.root/'farming.db-wal'
        for before, change, cut in ((None, 'true', False), ('x', f'echo y >>{wal}', False), ('x', 'true', True)):
            wal.write_text(before) if before else wal.unlink(missing_ok=True)
            self.vm.tool('sleep', change)
            self.vm.stop.reset_mock()
            with mock.patch.object(gate7, 'recovered', return_value=False):
                if cut:
                    gate7.cut_idle(self.bench)
                else:
                    self.assertRaises(NotJudged, gate7.cut_idle, self.bench)
            self.assertEqual(self.vm.stop.called, cut)

    def test_the_lost_seconds_of_the_log_are_measured(self):
        self.after_cut = lambda: self.lose(31)
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), [])
        facts = self.gate.facts
        self.assertEqual(facts['system log: age in seconds of the lines before the cut that are lost'][-1], 30)
        self.assertEqual(facts['system log: age in seconds of the lines before the cut that are there'][0], 35)
        self.assertIn('the last 30 s can be lost', self.gate.checks[-1]['detail'])

    def test_control_an_old_log_line_is_lost(self):
        self.after_cut = lambda: self.lose(71)
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), ['system log: every line written 60 s or more before the cut is there'])

    def test_control_the_whole_log_is_lost(self):
        self.after_cut = lambda: self.lines.clear()
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), ['system log: every line written 60 s or more before the cut is there'])

    def test_control_no_log_file(self):
        self.vm.answers['log file'] = (1, '')
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), ['system log: it is kept on the card'])
        self.vm.stop.assert_called_once_with(cut=True)      # the rest of the idle cut is judged all the same

    def test_control_the_log_service_does_not_write_the_file(self):
        self.vm.answers['marked lines'] = (1, '')
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), ['system log: new lines reach the file'])

    def test_a_busy_gateway_is_not_cut(self):
        self.vm.answers['quiet'] = (1, '200.00')
        with self.assertRaises(NotJudged):
            gate7.cut_idle(self.bench)
        self.vm.stop.assert_not_called()


class Uplink(CutCase):
    def setUp(self):
        super().setUp()
        self.reading('-5 minutes')
        self.patch(gate7.threading, 'Timer', lambda seconds, call, args: mock.Mock(start=lambda: call(*args)))

    def test_pass(self):
        gate7.cut_uplink(self.bench)
        self.assertEqual((self.red(), self.unjudged()), ([], []))

    def test_the_last_reading_may_be_lost_but_not_the_one_before(self):
        lose = "DELETE FROM device_data WHERE id=(SELECT {}(id) FROM device_data)"
        self.after_cut = lambda: self.vm.sql(lose.format('max'))
        gate7.cut_uplink(self.bench)
        self.assertEqual(self.red(), [])
        self.assertIn('no (', self.gate.facts['uplink: the reading itself survived'])

    def test_control_an_earlier_reading_is_lost_and_the_last_one_is_there(self):
        """As many readings as before, but not the same ones."""
        self.after_cut = lambda: self.vm.sql('DELETE FROM device_data WHERE id=(SELECT min(id) FROM device_data)')
        gate7.cut_uplink(self.bench)
        self.assertEqual(self.red(), ['uplink: rows older than a minute are still there',
                                      'uplink: earlier readings are still there'])
        self.assertEqual(self.gate.facts['uplink: the reading itself survived'], 'yes')

    def test_control_an_old_row_is_lost(self):
        self.lost_row('uplink', lambda: gate7.cut_uplink(self.bench))

    def test_missed_cuts(self):
        for answer in ((None, (b'uplink', b'10.00 13.50')), (None, (b'boot', b'10.00 10.10')), (1, '')):
            self.gate.unjudged = []
            with mock.patch.object(self.vm, 'command', side_effect=lambda s, *a, _c=self.vm.command, **k:
                                   answer if 'cut uplink' in s else _c(s, *a, **k)):
                gate7.cut_uplink(self.bench)
            self.assertEqual(self.unjudged(), ['cut at uplink'])
        self.assertEqual(self.red(), [])


class Opening(CutCase):
    """The valve gets `frame` when it is asked for, on any path."""
    frame = OPEN

    def setUp(self):
        super().setUp()
        self.valve.listen.side_effect = self.listen
        self.valve.send.side_effect = self.report
        self.arrives = True
        self.queue = types.SimpleNamespace(items=('frame',), error='')
        self.patch(gate7, '_chirpstack_queue', lambda *a: self.queue)

    def listen(self, seconds):
        self.clock.sleep(seconds)
        if self.valve.frames or not self.arrives:
            return []
        self.valve.frames.append(self.frame)
        return [self.frame]

    def report(self, payload):
        state = 'OPEN' if payload == gate7.OPENED else 'CLOSED'
        self.vm.sql(f"UPDATE devices SET current_state='{state}' WHERE deveui='{VALVE}'")
        if state == 'CLOSED':
            self.vm.sql("UPDATE valve_actuation_expectations SET observed_close_at='x' WHERE observed_open_at IS NOT NULL")

    def expectation(self, opened="'x'", minutes=10, transport='{"attempted_at":"x"}', key='e'):
        self.vm.sql("INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,"
                    "commanded_duration_seconds,expected_close_at,volume_source,created_at,observed_open_at,transport_json) "
                    f"VALUES('{key}','{VALVE}','x',{60*minutes},'x','none','x',{opened},'{transport}')")


class TimedOpen(Opening):
    def run_cut(self, status=200):
        with mock.patch.object(gate7, 'http', lambda *a, **k: (status, '')):
            gate7.cut_timed_open(self.bench)
        return self.red()

    def test_control_an_old_row_is_lost(self):
        self.expectation()
        self.lost_row('timed open', self.run_cut)

    def test_an_open_that_is_refused_is_not_cut(self):
        with self.assertRaisesRegex(NotJudged, 'not accepted'):
            self.run_cut(409)
        self.vm.stop.assert_not_called()

    def test_control_the_open_valve_is_not_shown_after_the_boot(self):
        self.expectation()
        report = self.report
        self.valve.send.side_effect = lambda payload: payload == gate7.OPENED or report(payload)
        self.assertEqual(self.run_cut(), ['timed open: the gateway shows the open valve after the boot'])

    def test_pass(self):
        self.expectation()
        self.assertEqual((self.run_cut(), self.gate.findings), ([], []))
        self.vm.stop.assert_called_once_with(cut=True)

    def test_control_no_close(self):
        self.expectation("NULL")
        self.assertEqual(self.run_cut(), ['timed open: the record of the open holds its close'])

    def test_control_the_gateway_goes_on_showing_an_open_valve(self):
        self.expectation()
        close = self.report
        self.valve.send.side_effect = lambda p: None if self.vm.stop.called and p != gate7.OPENED else close(p)
        self.assertIn('timed open: the gateway shows the valve closed', self.run_cut())

    def test_control_second_open_after_the_boot(self):
        self.expectation()
        self.after_cut = lambda: self.valve.frames.append((8, 2, '410A'))
        self.assertEqual(self.run_cut(), ['timed open: the valve gets one timed open and no other command'])

    def test_control_open_without_an_end(self):
        self.expectation()
        self.after_cut = lambda: self.valve.frames.append((8, 2, '40'))
        self.assertEqual(self.run_cut(), ['timed open: the valve gets one timed open and no other command'])

    def test_control_a_bare_close_after_the_boot(self):
        self.expectation()
        self.after_cut = lambda: self.valve.frames.append((8, 1, '30'))
        self.assertEqual(self.run_cut(), ['timed open: the valve gets one timed open and no other command'])

    def test_a_lost_record_follows_the_opening_rule(self):
        name = 'timed open: the record of the open is still there'
        for rule, red, findings, unjudged in (('before', [], 1, []), (CHANGE, [name], 0, []), (None, [], 0, [name])):
            self.gate.checks, self.gate.findings, self.gate.unjudged = [], [], []
            self.valve.frames.clear()
            self.bench.rule = rule
            self.assertEqual((self.run_cut(), len(self.gate.findings), self.unjudged()), (red, findings, unjudged))

    def test_an_open_that_never_arrives_is_not_cut(self):
        self.arrives = False
        with self.assertRaises(NotJudged):
            self.run_cut()
        self.vm.stop.assert_not_called()


class OtherOpenings(Opening):
    """The open comes by the timed action, from the cloud, from a one-time schedule or from the daily check."""

    def setUp(self):
        super().setUp()
        self.bench.rule = CHANGE
        self.patch(gate7, 'http', lambda *a, **k: (200, ''))
        self.vm.answers.update({'stop service': (0, ''), 'set clock': (0, ''), 'start service': (0, ''),
                                'gateway eui': (0, '0016c001f1000001')})

    def each(self):
        for name, (minutes, _) in gate7.OPENINGS.items():
            if name != 'timed open':
                self.gate.checks = []
                self.valve.frames.clear()
                self.frame = (7, 2, f'41{minutes:02X}')
                self.vm.sql('DELETE FROM valve_actuation_expectations')
                self.expectation(minutes=minutes)
                yield name, minutes

    def test_pass(self):
        for name, _ in self.each():
            gate7.STEPS[name](self.bench)
            self.assertEqual((self.red(), self.unjudged()), ([], []), name)
        self.assertEqual(self.vm.stop.call_count, 4)
        self.assertEqual([c['payload']['duration_minutes'] for c in self.cloud.commands.values()], [2])
        self.assertEqual(self.vm.sql("SELECT duration_minutes FROM valve_schedules WHERE kind='ONCE' AND "
                                     "once_state='PENDING' AND enabled=1"), '3')
        self.assertEqual(self.vm.sql('SELECT duration_minutes FROM irrigation_schedules'), '4')

    def test_control_second_frame_or_lost_or_second_record(self):
        for name, minutes in self.each():
            again = [lambda: self.valve.frames.append((8, 2, f'41{minutes:02X}')),
                     lambda: self.vm.sql('DELETE FROM valve_actuation_expectations'),
                     lambda: self.vm.sql("UPDATE valve_actuation_expectations SET transport_json='{}'"),
                     lambda: self.expectation(minutes=minutes, key='second')]
            for what, red in zip(again, ('the valve gets one timed open and no other command',
                                         *['the record of the open is still there']*2, 'the gateway knows of one open')):
                self.gate.checks = []
                self.valve.frames.clear()
                self.vm.sql('DELETE FROM valve_actuation_expectations')
                self.expectation(minutes=minutes)
                self.after_cut = what
                gate7.STEPS[name](self.bench)
                self.assertEqual(self.red(), [f'{name}: {red}'])
                self.vm.sql(self.UNSTAGE)
            self.after_cut = lambda: None

    UNSTAGE = ("DELETE FROM valve_schedules; DELETE FROM irrigation_schedules; "
                    "DELETE FROM device_data WHERE deveui='A840410000000005'; DELETE FROM devices WHERE "
                    "deveui='A840410000000005'; UPDATE devices SET irrigation_zone_id=NULL; DELETE FROM irrigation_zones")

    def test_control_an_old_row_is_lost(self):
        for name, _ in self.each():
            self.bench.rows.clear()
            self.vm.sql("INSERT OR REPLACE INTO gateway_health_samples(id,gateway_device_eui,sampled_at) "
                        "VALUES(2,'g','2026-01-01T00:01:00.000Z')")
            self.after_cut = lambda: None
            self.lost_row(name, lambda: gate7.STEPS[name](self.bench))

    def test_an_open_that_never_reaches_chirpstack_is_not_cut(self):
        self.queue = EMPTY
        with self.assertRaisesRegex(NotJudged, 'no open reached ChirpStack'):
            gate7.STEPS['cloud open'](self.bench)
        self.vm.stop.assert_not_called()

    def test_every_path_of_the_source_has_a_cut(self):
        calls = [line for path in SOURCES.glob('*.go') if not path.name.endswith('_test.go')
                 for line in path.read_text().splitlines() if '.dispatchValve(' in line]
        self.assertEqual(len(calls), len(gate7.OPENINGS))


class Sync(CutCase):
    def setUp(self):
        super().setUp()
        self.vm.sql('DELETE FROM sync_outbox;' + ''.join(
            "INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at) "
            f"VALUES('{i}','ZONE','z','ZONE_UPSERTED','{{}}','2026-01-01T00:00:00.000Z');" for i in 'abc'))

    def batch(self, ids, done=False):
        return request('/api/v1/sync/edge/events', {'events': [{'eventUuid': i} for i in ids]}, done, self.clock.now)

    def run_cut(self, resend, held='abc', ended=False):
        """held: the batch under way; resend: the events that come again after the boot."""
        def poll(test, seconds, step=1.0):
            if self.vm.stop.called:
                for item in resend:
                    self.cloud.received.append(self.batch(item, True))
                    self.vm.sql(f"UPDATE sync_outbox SET delivered_at='x' WHERE event_uuid='{item}'")
            elif held:
                self.cloud.received.append(self.batch(held))
            return test()
        if ended:
            self.after_cut = lambda: self.cloud.received[-1].update(done=True)
            self.vm.stop.side_effect = None
        self.patch(gatelib, 'poll', poll)
        gate7.cut_sync(self.bench)
        return self.red()

    def test_pass(self):
        self.assertEqual((self.run_cut('abc'), self.unjudged()), ([], []))
        self.assertIsNone(self.cloud.hold)

    def test_control_an_old_row_is_lost(self):
        self.lost_row('sync', lambda: self.run_cut('abc'))

    def test_an_event_of_the_last_minute_may_be_lost(self):
        self.vm.sql("UPDATE sync_outbox SET occurred_at=strftime('%Y-%m-%dT%H:%M:%fZ','now','-50 seconds') "
                    "WHERE event_uuid='c'")
        self.assertEqual(self.run_cut('ab'), [])

    def test_control_a_lost_event(self):
        self.assertEqual(self.run_cut('ab'), ['sync: every event that waited at the cut reaches the server afterwards',
                                              'sync: the gateway marks them as delivered'])

    def test_control_marked_as_delivered_but_never_sent_again(self):
        self.vm.sql("UPDATE sync_outbox SET delivered_at='x' WHERE event_uuid='c'")
        gate7.judge_sync(self.gate, self.vm, self.cloud, {'c'}, 0)
        self.assertEqual(self.red(), ['sync: every event that waited at the cut reaches the server afterwards'])

    def test_no_batch_under_way_is_not_cut(self):
        with self.assertRaises(NotJudged):
            self.run_cut('abc', held='')
        self.vm.stop.assert_not_called()

    def test_control_a_batch_that_ended_before_the_cut(self):
        self.vm.stop.side_effect = lambda cut=False: [r.update(done=True) for r in self.cloud.received]
        self.run_cut('abc')
        self.assertEqual(self.unjudged(), ['cut at sync'])


class Boot(CutCase):
    def run_cut(self, pid='echo 7', api='echo 000'):
        self.vm.tool('pidof', pid)
        self.vm.tool('curl', api)
        gate7.cut_boot(self.bench)

    def test_pass(self):
        self.run_cut()
        self.assertEqual((self.red(), self.unjudged()), ([], []))

    def test_control_an_old_row_is_lost(self):
        self.lost_row('boot', self.run_cut)

    def test_control_the_gateway_does_not_come_back(self):
        self.vm.answers['api up'] = (1, '')
        self.run_cut()
        self.assertEqual(self.red(), ['boot: the gateway boots and its dashboard server answers'])

    def test_a_server_that_answers_already_is_a_missed_cut(self):
        self.run_cut(api='printf 401')
        self.assertEqual((self.red(), self.unjudged()), ([], ['cut at boot']))


class Order(CutCase):
    def test_a_point_that_is_not_judged_does_not_stop_the_others(self):
        ran = []

        def missed(bench):
            raise NotJudged('no moment')
        gate7.judge_guest(self.bench, {'idle': missed, 'boot': lambda bench: ran.append('boot')}, {})
        self.assertEqual((ran, self.unjudged()), (['boot'], ['cut at idle']))

    def test_a_gateway_that_stays_down_ends_the_run(self):
        self.vm.answers['api up'] = (1, '')
        with self.assertRaises(NotJudged):
            gate7.judge_guest(self.bench, {'idle': lambda bench: None, 'boot': self.fail})

    def test_the_points_and_the_openings(self):
        self.assertEqual(list(gate7.STEPS), ['idle', 'uplink', 'timed open', 'sync', 'boot', 'timed action',
                                             'cloud open', 'one-time open', 'daily open'])
        self.assertLessEqual(set(gate7.OPENINGS), set(gate7.STEPS))

    def test_control_another_service_than_before_the_test_link(self):
        """Looked at before the faults: afterwards procd may have given up and has no respawn values."""
        self.vm.answers['service state'] = (0, 'other')
        ran = []
        gate7.judge_guest(self.bench, {}, {'five kills': lambda bench: ran.extend(self.red())})
        self.assertEqual(ran, ['osi-edge, its init script and its respawn values are the ones from before the test link'])

    def test_the_test_input_is_listed(self):
        gate7.judge_guest(self.bench, {}, {})
        self.assertIn('guest clock', self.gate.facts['test input'][0])

    def test_without_the_opening_rule_the_run_is_not_judged(self):
        self.bench.rule = None
        gate7.judge_guest(self.bench, {}, {})
        self.gate.check('everything else', True)
        self.assertEqual(self.gate.code(), gatelib.UNJUDGED)

    def test_a_fault_that_is_not_judged_does_not_stop_the_next(self):
        ran = []

        def missed(bench):
            raise NotJudged('too slow')
        gate7.judge_guest(self.bench, {}, {'five kills': missed, 'late broker': lambda bench: ran.append(1)})
        self.assertEqual((ran, self.unjudged(), self.gate.code()), ([1], ['five kills'], gatelib.UNJUDGED))
        self.gate.check('everything else', True)
        self.assertEqual(self.gate.code(), gatelib.UNJUDGED)


class Procd:
    """Keeps one real process running and counts its exits as procd does (service/instance.c, instance_exit).

    life(run) is the seconds after which a run ends by itself, None for never.
    """

    def __init__(self, root, threshold=3600, pause=0.05, retry=-1, life=lambda run: None):
        self.file, self.threshold, self.pause, self.retry, self.life = root/'pid-osi-edge', threshold, pause, retry, life
        self.runs, self.over, self.process = 0, False, None
        self.thread = threading.Thread(target=self.keep, daemon=True)
        self.thread.start()
        while not self.runs:
            time.sleep(0.01)

    def keep(self):
        crashes = 0
        while not self.over:
            began, self.process = time.monotonic(), subprocess.Popen(['/bin/sleep', '100'])
            self.file.write_text(str(self.process.pid))
            self.runs += 1
            with contextlib.suppress(subprocess.TimeoutExpired):
                self.process.wait(self.life(self.runs))
            self.process.kill()
            self.process.wait()
            self.file.write_text('')
            crashes = crashes + 1 if time.monotonic() - began < self.threshold else 0
            if crashes > self.retry > 0:
                return
            time.sleep(self.pause)

    def stop(self):
        self.over = True
        self.process.kill()
        self.thread.join()


class FaultCase(CutCase):
    def setUp(self):
        super().setUp()
        root = self.vm.root
        self.vm.tool('pidof', f'cat {root}/pid-$1 2>/dev/null | grep .')
        self.vm.tool('sleep', 'exec /bin/sleep 0.03')
        self.vm.tool('curl', 'printf 401')
        self.vm.answers['keep log'] = (0, 'a line')
        real = self.vm.command
        self.vm.command = lambda shell, *a, **k: real(shell.replace('/etc/init.d/', f'{root}/bin/init-'), *a, **k)
        # The guest counts whole seconds, so a bound can be up to one second shorter.
        for name, value in (('RETURN_SECONDS', 4), ('WATCH_SECONDS', 4), ('BROKER_DELAY', 3)):
            self.patch(gate7, name, value)

    def procd(self, **rules):
        keeper = Procd(self.vm.root, **rules)
        self.addCleanup(keeper.stop)
        return keeper


class FiveKills(FaultCase):
    BACK = 'five kills: osi-edge comes back after every kill'
    STAYS = 'five kills: the last process stays up and answers for 4 s'

    def test_pass(self):
        keeper = self.procd()
        gate7.five_kills(self.bench)
        self.assertEqual((self.red(), keeper.runs), ([], 6))
        kills = self.gate.facts['five kills: uptime of the kill, killed process, new process, uptime of its appearance']
        self.assertEqual(len({killed for _, killed, _, _ in kills}), 5)

    def test_control_the_respawn_rule_of_the_image_today(self):
        """respawn 60 5 2: the third short run is the last."""
        self.procd(threshold=60, retry=2)
        gate7.five_kills(self.bench)
        self.assertEqual(self.red(), [self.BACK])
        self.assertIn('2 time(s) after 3 kill(s)', self.gate.checks[0]['detail'])

    def test_control_comes_back_four_times_but_not_the_fifth(self):
        self.procd(retry=4)
        gate7.five_kills(self.bench)
        self.assertEqual(self.red(), [self.BACK])
        self.assertIn('4 time(s) after 5 kill(s)', self.gate.checks[0]['detail'])

    def test_control_dies_again_while_watched(self):
        self.procd(life=lambda run: 1 if run == 6 else None)
        gate7.five_kills(self.bench)
        self.assertEqual(self.red(), [self.STAYS])

    def test_control_the_dashboard_stops_answering(self):
        self.procd()
        self.vm.tool('curl', f'n=$(cat {self.vm.root}/n 2>/dev/null || echo 0); echo $((n + 1)) >{self.vm.root}/n; '
                             '[ $n -lt 5 ] && printf 401 || printf 000')
        gate7.five_kills(self.bench)
        self.assertEqual(self.red(), [self.STAYS])
        self.assertIn('HTTP 000 after 5 good readings', self.gate.checks[-1]['detail'])

    def test_control_a_watch_without_a_reading(self):
        self.patch(gate7, 'WATCH_SECONDS', 0)
        gate7.stays_up(self.gate, self.vm, 'x', '1')
        self.assertEqual(self.red(), ['x: the last process stays up and answers for 0 s'])

    def test_control_the_dashboard_never_answers(self):
        self.procd()
        self.vm.answers['api up'] = (1, '')
        gate7.five_kills(self.bench)
        self.assertEqual(self.red(), ['five kills: the dashboard server answers again'])

    def test_too_slow_or_not_running_is_not_judged(self):
        with self.assertRaises(NotJudged):
            gate7.five_kills(self.bench)
        self.procd()
        self.patch(gate7, 'KILL_SECONDS', 0)
        with self.assertRaises(NotJudged):
            gate7.five_kills(self.bench)


class LateBroker(FaultCase):
    UPLINK = 'late broker: a reading sent after the start of the broker is stored'
    DASHBOARD = 'late broker: the dashboard server answers by itself'

    def setUp(self):
        super().setUp()
        broker = self.vm.root/'pid-mosquitto'
        broker.write_text('7')
        self.vm.tool('init-mosquitto', f'case $1 in stop) : >{broker} ;; start) echo 8 >{broker} ;; esac')
        self.broker = broker

    def boot(self, delay=0.5, **rules):
        """osi-edge starts a moment after the broker, as S99 after S80."""
        timer = threading.Timer(delay, lambda: self.procd(**rules))
        timer.start()
        self.addCleanup(timer.join)

    def test_pass(self):
        self.boot()
        gate7.late_broker(self.bench)
        self.assertEqual((self.red(), self.gate.deviations), ([], []))
        self.assertEqual(self.broker.read_text(), '8\n')

    def test_the_gate_starts_and_restarts_only_the_broker(self):
        scripts, real = [], self.vm.command
        self.vm.command = lambda shell, *a, **k: scripts.append(shell) or real(shell, *a, **k)
        self.boot()
        gate7.late_broker(self.bench)
        text = '\n'.join(scripts)
        self.assertEqual(set(gate7.re.findall(r'/etc/init\.d/\S+ \w+', text)),
                         {'/etc/init.d/mosquitto stop', '/etc/init.d/mosquitto start'})
        self.assertNotRegex(text, r'\b(ubus|uci set|service|kill|killall|reload_config|mount)\b')
        self.vm.send.assert_called_once_with(b'sync && reboot\n')     # before the fault

    def test_control_osi_edge_gives_up_before_the_broker_is_there(self):
        """Runs that end by themselves, and the rule of the image today; the answers follow the process."""
        self.boot(threshold=60, retry=2, life=lambda run: 0.2)
        alive = f'[ -s {self.vm.root}/pid-osi-edge ]'
        self.vm.answers['api up'] = lambda shell: (subprocess.run(alive, shell=True).returncode, '')
        self.sensor.send.side_effect = lambda payload: subprocess.run(alive, shell=True).returncode or self.reading()
        gate7.late_broker(self.bench)
        self.assertEqual(self.red(), [self.DASHBOARD, self.UPLINK])
        self.assertEqual(self.sensor.send.call_count, gate7.BROKER_UPLINKS)

    def test_control_the_dashboard_answers_but_no_uplink_arrives(self):
        self.boot()
        self.sensor.send.side_effect = None
        gate7.late_broker(self.bench)
        self.assertEqual(self.red(), [self.UPLINK])

    def test_a_reading_from_before_the_broker_does_not_count(self):
        self.reading()
        self.test_control_the_dashboard_answers_but_no_uplink_arrives()

    def test_a_broker_that_was_not_late_is_not_judged(self):
        self.procd()            # osi-edge runs already
        with self.assertRaisesRegex(NotJudged, 'before the broker was stopped'):
            gate7.late_broker(self.bench)

    def test_a_broker_that_somebody_else_starts_is_not_judged(self):
        self.boot()
        timer = threading.Timer(1.2, self.broker.write_text, ('9',))
        timer.start()
        self.addCleanup(timer.join)
        with self.assertRaisesRegex(NotJudged, 'something else started it'):
            gate7.late_broker(self.bench)


if __name__ == '__main__':
    unittest.main()
