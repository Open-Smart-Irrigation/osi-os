"""Host tests of gate 7: damaged and healthy SQLite files, stand-in devices and server."""
import contextlib
import sqlite3
import types
import unittest
from unittest import mock

import gate6_interrupted_command as gate6
import gate7_power_cut as gate7
import gatelib
from gate7_power_cut import SENSOR, VALVE
from gatelib import NotJudged
from test_gate5_timers import GateCase
from test_gate6_interrupted_command import request, server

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
        self.vm.answers.update({'api up': (0, ''), 'settle': (0, ''), 'login': (200, 'kept')})
        self.vm.stop = mock.Mock(side_effect=lambda cut=False: self.after_cut())
        self.vm.start = mock.Mock()
        self.vm.send = mock.Mock()
        self.after_cut = lambda: None
        self.sensor, self.valve = mock.Mock(), mock.Mock(frames=[], counter=0)
        self.sensor.send.side_effect = lambda payload: self.reading()
        self.cloud = server()
        self.bench = gate7.Bench(self.gate, self.vm, self.cloud, 'p', self.valve, self.sensor)
        for name, value in (('tune_in', mock.Mock()), ('_chirpstack_queue', lambda *a: EMPTY),
                            ('login', lambda *a: True), ('http', lambda *a, **k: (201, ''))):
            self.patch(gate7, name, value)
        self.patch(gate6, 'deliver_queue', mock.Mock())
        self.patch(gatelib, 'restarted', mock.Mock())

    def patch(self, module, name, value):
        patch = mock.patch.object(module, name, value)
        patch.start()
        self.addCleanup(patch.stop)

    def reading(self):
        self.vm.sql(f"INSERT INTO device_data(deveui,recorded_at,ambient_temperature) VALUES('{SENSOR}','x',1)")

    def unjudged(self):
        return [u['name'] for u in self.gate.unjudged]


class AfterACut(CutCase):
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
        self.vm.sql("INSERT INTO gateway_health_samples(gateway_device_eui,sampled_at) VALUES('g','2026-01-01T00:00:00.000Z'),"
                    "('g','2026-01-01T00:01:00.000Z')")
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

    def test_control_an_old_row_is_lost(self):
        self.after_cut = lambda: self.vm.sql("DELETE FROM gateway_health_samples WHERE sampled_at LIKE '%01:00.000Z'")
        gate7.cut_idle(self.bench)
        self.assertEqual(self.red(), ['idle: rows older than a minute are still there'])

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
        self.reading()
        self.patch(gate7.threading, 'Timer', lambda seconds, call, args: mock.Mock(start=lambda: call(*args)))

    def test_pass(self):
        gate7.cut_uplink(self.bench)
        self.assertEqual((self.red(), self.unjudged()), ([], []))

    def test_the_last_reading_may_be_lost_but_not_the_one_before(self):
        lose = "DELETE FROM device_data WHERE rowid>(SELECT max(rowid)-{} FROM device_data)"
        self.after_cut = lambda: self.vm.sql(lose.format(1))
        gate7.cut_uplink(self.bench)
        self.assertEqual(self.red(), [])
        self.after_cut = lambda: self.vm.sql(lose.format(3))
        gate7.cut_uplink(self.bench)
        self.assertEqual(self.red(), ['uplink: earlier readings are still there'])

    def test_missed_cuts(self):
        for answer in ((None, (b'uplink', b'10.00 13.50')), (None, (b'boot', b'10.00 10.10')), (1, '')):
            self.gate.unjudged = []
            with mock.patch.object(self.vm, 'command', side_effect=lambda s, *a, _c=self.vm.command, **k:
                                   answer if 'cut uplink' in s else _c(s, *a, **k)):
                gate7.cut_uplink(self.bench)
            self.assertEqual(self.unjudged(), ['cut at uplink'])
        self.assertEqual(self.red(), [])


class TimedOpen(CutCase):
    def setUp(self):
        super().setUp()
        self.vm.answers['open valve'] = (0, '')
        self.valve.listen.side_effect = self.listen
        self.valve.send.side_effect = self.report
        self.record = True

    def listen(self, seconds):
        self.clock.sleep(seconds)
        if self.valve.frames or not self.record:
            return []
        self.valve.frames.append(OPEN)
        return [OPEN]

    def report(self, payload):
        state = 'OPEN' if payload == gate7.OPENED else 'CLOSED'
        self.vm.sql(f"UPDATE devices SET current_state='{state}' WHERE deveui='{VALVE}'")
        if state == 'CLOSED':
            self.vm.sql("UPDATE valve_actuation_expectations SET observed_close_at='x' WHERE observed_open_at IS NOT NULL")

    def expectation(self, opened="'x'"):
        self.vm.sql("INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,"
                    "commanded_duration_seconds,expected_close_at,volume_source,created_at,observed_open_at) "
                    f"VALUES('e','{VALVE}','x',600,'x','none','x',{opened})")

    def run_cut(self):
        with mock.patch.object(gate7, 'http', lambda *a, **k: (200, '')):
            gate7.cut_timed_open(self.bench)
        return self.red()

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

    def test_a_lost_record_is_a_finding(self):
        self.assertEqual(self.run_cut(), [])
        self.assertEqual(len(self.gate.findings), 1)

    def test_an_open_that_never_arrives_is_not_cut(self):
        self.record = False
        with self.assertRaises(NotJudged):
            self.run_cut()
        self.vm.stop.assert_not_called()


class Sync(CutCase):
    def setUp(self):
        super().setUp()
        self.vm.sql('DELETE FROM sync_outbox;' + ''.join(
            "INSERT INTO sync_outbox(event_uuid,aggregate_type,aggregate_key,op,payload_json,occurred_at) "
            f"VALUES('{i}','ZONE','z','ZONE_UPSERTED','{{}}','x');" for i in 'abc'))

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

    def test_a_server_that_answers_already_is_a_missed_cut(self):
        self.run_cut(api='printf 401')
        self.assertEqual((self.red(), self.unjudged()), ([], ['cut at boot']))


class Order(CutCase):
    def test_a_point_that_is_not_judged_does_not_stop_the_others(self):
        ran = []

        def missed(bench):
            raise NotJudged('no moment')
        gate7.judge_guest(self.bench, {'idle': missed, 'boot': lambda bench: ran.append('boot')})
        self.assertEqual((ran, self.unjudged()), (['boot'], ['cut at idle']))

    def test_a_gateway_that_stays_down_ends_the_run(self):
        self.vm.answers['api up'] = (1, '')
        with self.assertRaises(NotJudged):
            gate7.judge_guest(self.bench, {'idle': lambda bench: None, 'boot': self.fail})

    def test_the_five_points(self):
        self.assertEqual(tuple(gate7.STEPS), gate7.CUTS)


if __name__ == '__main__':
    unittest.main()
