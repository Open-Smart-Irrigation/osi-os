"""Host tests of gate 7: damaged and healthy SQLite files, stand-in devices and server."""
import base64
import collections
import contextlib
import os
import re
import shutil
import sqlite3
import subprocess
import tempfile
import threading
import time
import types
import unittest
from pathlib import Path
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
        self.vm.answers.update({'api up': (0, ''), 'settle': (0, ''), 'login': (200, 'kept'), 'service state': (0, 'same'),
                                'clock': (0, 'b1 1782907200'),   # 1 July 2026, 12:00 UTC
                                'boot id': (0, 'b0'), 'frames for the radio': (0, '5')})
        self.gate.facts[gate6.SERVICE] = ['same']
        self.vm.stop = mock.Mock(side_effect=lambda cut=False: self.after_cut())
        self.vm.start = mock.Mock()
        self.vm.require_qemu_exit = mock.Mock()
        self.vm.process = mock.Mock(**{'poll.return_value': None})
        self.vm.send = mock.Mock()
        self.after_cut = lambda: None
        self.sensor, self.valve = mock.Mock(), mock.Mock(frames=[], counter=0, heard=0)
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
        self.assertEqual(self.red(), [f'{name}: rows of gateway_health_samples and device_data older than a minute are still there'])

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
        self.assertEqual(self.red(), ['x: rows of gateway_health_samples and device_data older than a minute are still there'])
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
        self.assertEqual(self.red(), ['uplink: rows of gateway_health_samples and device_data older than a minute are still there',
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
        self.assertEqual(self.run_cut(), ['timed open: the valve gets the opening once and no other command'])

    def test_control_open_without_an_end(self):
        self.expectation()
        self.after_cut = lambda: self.valve.frames.append((8, 2, '40'))
        self.assertEqual(self.run_cut(), ['timed open: the valve gets the opening once and no other command'])

    def test_control_a_bare_close_after_the_boot(self):
        self.expectation()
        self.after_cut = lambda: self.valve.frames.append((8, 1, '30'))
        self.assertEqual(self.run_cut(), ['timed open: the valve gets the opening once and no other command'])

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
    """Every opening but the one by hand."""

    def setUp(self):
        super().setUp()
        self.bench.rule = CHANGE
        self.patch(gate7, 'http', lambda *a, **k: (200, ''))
        self.vm.answers.update({'stop service': (0, ''), 'set clock': (0, ''), 'start service': (0, ''),
                                'gateway eui': (0, '0016c001f1000001')})

    def record(self, key='e', attempted='"attempted_at":"x"'):
        """What osi-edge stores about the opening of self.frame: an expectation, or an entry of the valve's settings."""
        _, port, frame = self.frame
        if port == 2:
            return self.expectation(minutes=int(frame[2:], 16), transport=f'{{{attempted}}}', key=key)
        data = base64.b64encode(bytes.fromhex(frame)).decode()
        entry = f'{{"owner_id":"{key}","fPort":{port},"data":"{data}","phase":"ACCEPTED"{attempted and "," + attempted}}}'
        self.vm.sql(f"INSERT OR IGNORE INTO valve_settings(device_eui,conditional_control_json) VALUES('{VALVE}','{{}}'); "
                    "UPDATE valve_settings SET conditional_control_json=json_set(conditional_control_json,'$.opaque',"
                    f"json_insert(coalesce(conditional_control_json->'$.opaque','[]'),'$[#]',json('{entry}')))")

    def prepare(self):
        self.gate.checks, self.gate.findings, self.gate.unjudged = [], [], []
        self.valve.frames.clear()
        self.vm.sql('DELETE FROM valve_actuation_expectations; DELETE FROM valve_settings; ' + self.UNSTAGE)
        self.record()

    def each(self):
        for name, (port, frame, _) in gate7.OPENINGS.items():
            if name != 'timed open':
                self.frame = (7, port, frame)
                self.prepare()
                yield name

    def test_pass(self):
        asked, self.bench.daily_first = [], 9
        self.patch(gate7, 'http', lambda vm, label, method, path, body, **k: asked.append((path, body)) or (200, ''))
        staged = {}
        for name in self.each():
            gate7.STEPS[name](self.bench)
            self.assertEqual((self.red(), self.unjudged()), ([], []), name)
            staged[name] = self.vm.sql("SELECT (SELECT duration_minutes FROM valve_schedules WHERE kind='ONCE' AND "
                                       "once_state='PENDING' AND enabled=1)||'|'||coalesce((SELECT duration_minutes FROM "
                                       "irrigation_schedules),'')") if name == 'one-time open' else \
                self.vm.sql('SELECT duration_minutes FROM irrigation_schedules')
        self.assertEqual(self.vm.stop.call_count, 6)
        self.assertEqual((staged['one-time open'], staged['daily open']), ('3|', '4'))
        self.assertEqual((self.bench.daily_boot, self.bench.daily_first, self.bench.checks), ('b0', 0, {'b1': 0}))
        self.assertEqual(asked, [(f'/api/devices/{VALVE}/strega/timed-action',
                                  {'action': 'OPEN', 'unit': 'minutes', 'amount': 1})])
        commands = list(self.cloud.commands.values())
        self.assertEqual([(c['commandType'], c['payload'].get('duration_minutes') or c['payload'].get('percentage'))
                          for c in commands],
                         [('OPEN_FOR_DURATION', 2), ('SET_STREGA_PARTIAL_OPENING', 50), ('SET_STREGA_FLUSHING', 51)])
        self.assertEqual([c['effectKey'].rsplit(':', 1)[0] for c in commands],
                         [f'irrigation:manual:{VALVE}:cloud', f'action:{VALVE}:partial_opening', f'action:{VALVE}:flushing'])
        # osi-edge reads only this name of the valve in a settings command (routedTarget).
        self.assertEqual([c['payload'].get('deviceEui') for c in commands[1:]], [VALVE, VALVE])

    def test_a_frame_lost_on_its_way_is_not_judged(self):
        given = iter(range(5, 999))         # one more frame for the radio at every look, and the valve hears none
        self.vm.answers['frames for the radio'] = lambda shell: (0, str(next(given)))
        why = 'ChirpStack gave the radio 1 frame(s) and the simulated valve heard 0'
        for name in self.each():
            gate7.STEPS[name](self.bench)
            self.assertEqual((self.red(), self.gate.unjudged),
                             ([], [{'name': f'{name}: the valve gets the opening once', 'reason': why}]))
            self.assertNotIn(f'{name}: the valve gets the opening once and no other command',
                             [c['name'] for c in self.gate.checks])
        self.arrives = False                # the opening itself: the bench stands in the boot after the last cut
        self.valve.frames.clear()
        with self.assertRaisesRegex(NotJudged, r'did not receive the open; ChirpStack gave the radio \d+ frame'):
            gate7.STEPS['cloud open'](self.bench)

    def test_control_second_frame_or_lost_or_second_record(self):
        lose = 'DELETE FROM valve_actuation_expectations; DELETE FROM valve_settings'

        def never_sent():
            self.vm.sql(lose)
            self.record(attempted='')
        for name in self.each():
            for what, red in ((lambda: self.valve.frames.append((8, *self.frame[1:])),
                               'the valve gets the opening once and no other command'),
                              (lambda: self.vm.sql(lose), 'the record of the open is still there'),
                              (never_sent, 'the record of the open is still there'),
                              (lambda: self.record('second'), 'the gateway knows of one open')):
                self.prepare()
                self.after_cut = what
                gate7.STEPS[name](self.bench)
                self.assertEqual(self.red(), [f'{name}: {red}'])
            self.after_cut = lambda: None

    def test_a_second_opening_is_red_under_every_rule_and_before_the_change_with_its_reason(self):
        for rule in ('before', CHANGE, None):
            self.bench.rule = rule
            for name in self.each():
                self.after_cut = lambda: self.valve.frames.append((8, *self.frame[1:]))
                gate7.STEPS[name](self.bench)
                self.assertEqual((self.red(), self.unjudged(), self.gate.code()), (
                    [f'{name}: the valve gets the opening once and no other command'], [], gatelib.FAIL), (name, rule))
                detail = next(c['detail'] for c in self.gate.checks if not c['ok'])
                by_itself = name != 'timed action'
                self.assertEqual((gate7.EXPECTED in detail, gate7.UNEXPECTED in detail),
                                 (rule == 'before' and by_itself, rule == 'before' and not by_itself), (name, rule))
                self.after_cut = lambda: None

    def test_a_second_opening_stays_red_when_the_queue_cannot_be_judged(self):
        self.patch(gate6, 'deliver_queue', mock.Mock(side_effect=NotJudged('still holds commands')))
        self.bench.rule = 'before'
        for name in self.each():
            for again, red in ((False, []), (True, [f'{name}: the valve gets the opening once and no other command'])):
                self.prepare()
                self.after_cut = lambda: again and self.valve.frames.append((8, *self.frame[1:]))
                with self.assertRaisesRegex(NotJudged, 'still holds'):
                    gate7.STEPS[name](self.bench)
                self.assertEqual(self.red(), red)
                self.assertNotIn(True, [c['ok'] for c in self.gate.checks if 'gets the opening once' in c['name']])
            self.after_cut = lambda: None

    def test_control_an_earlier_opening_comes_again(self):
        self.bench.rule = 'before'
        for name in self.each():
            earlier, reason = ((2, '4102'), gate7.EXPECTED) if name != 'cloud open' else ((2, '4101'), gate7.UNEXPECTED)
            self.bench.started = ['timed action', 'cloud open']
            self.after_cut = lambda: self.valve.frames.append((8, *earlier))
            gate7.STEPS[name](self.bench)
            self.assertEqual(self.red(), [f'{name}: the valve gets the opening once and no other command'])
            self.assertIn(reason, next(c['detail'] for c in self.gate.checks if not c['ok']))
            self.after_cut = lambda: None

    def test_another_command_is_never_expected(self):
        self.bench.rule = 'before'
        for name, again in ((name, again) for name in self.each() for again in (0, 1)):
            if name not in ('timed action', 'flushing'):
                continue
            for other in ((1, '30'), (1, '31'), (2, '4105'), (27, '3164'), (28, '3064')):
                self.prepare()
                self.after_cut = lambda: self.valve.frames.extend(
                    [(8, *other)] + again*[(9, *self.frame[1:])])
                gate7.STEPS[name](self.bench)
                self.assertEqual(self.red(), [f'{name}: the valve gets the opening once and no other command'])
                detail = next(c['detail'] for c in self.gate.checks if not c['ok'])
                self.assertEqual((gate7.EXPECTED in detail, gate7.UNEXPECTED in detail), (False, True))
            self.after_cut = lambda: None

    UNSTAGE = ("DELETE FROM valve_schedules; DELETE FROM irrigation_schedules; "
               "DELETE FROM device_data WHERE deveui='A840410000000005'; DELETE FROM devices WHERE "
               "deveui='A840410000000005'; UPDATE devices SET irrigation_zone_id=NULL; DELETE FROM irrigation_zones")

    def test_control_an_old_row_is_lost(self):
        for name in self.each():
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

    def test_a_refused_opening_is_not_cut(self):
        self.patch(gate7, 'http', lambda *a, **k: (409, 'busy'))
        with self.assertRaisesRegex(NotJudged, 'timed action was not accepted: HTTP 409 busy'):
            gate7.STEPS['timed action'](self.bench)
        self.vm.stop.assert_not_called()

    def test_control_the_record_of_another_opening(self):
        def only(other):
            self.vm.sql('DELETE FROM valve_actuation_expectations; DELETE FROM valve_settings')
            mine, self.frame = self.frame, other
            self.record()
            self.frame = mine
        for name in self.each():
            others = [(7, self.frame[1], '3163' if self.frame[1] != 2 else '4163')]
            if self.frame[1] != 2:
                others.append((7, 55 - self.frame[1], self.frame[2]))       # 27 and 28, the same frame
            for other in others:
                self.prepare()
                self.after_cut = lambda: only(other)
                gate7.STEPS[name](self.bench)
                self.assertEqual(self.red(), [f'{name}: the record of the open is still there'])
            self.after_cut = lambda: None


SAME_SENDER = ('from the dashboard. It has the send function and the record of the one from the cloud, which has the '
               'cut; no code sends it again')
PASSED_ON = 'passes the frame on; its callers are listed'
SAME_PLAN = ('a weekly plan with weekdays and clock times (valve_plan.go weekdayFrames). Sent twice, it writes the same '
             'plan again; the frame itself opens nothing')
# Every send to ChirpStack's queue and every caller above it, up to the place that decides what is sent:
# "file function called" -> the openings of gate 7 that go through it, or why there is no cut.
SENDS = {
    'valve_transport.go enqueueValveFrame Enqueue': PASSED_ON,
    'valve_transport.go dispatchValve enqueueValveFrame': PASSED_ON,
    'valve_transport.go dispatchValve dispatchValveOpaque': PASSED_ON,      # timed close by hand
    'valve_opaque.go dispatchValveOpaque enqueueValveFrame': PASSED_ON,
    'strega_routes.go sendStregaSetting dispatchValveOpaque': PASSED_ON,
    'strega_routes.go sendStregaOpaqueRoute sendStregaSetting': PASSED_ON,
    'valve_commands.go sendValveCommand dispatchValve': ('timed open',),    # also a close and a timed close
    'strega_routes.go sendStregaTimedRoute dispatchValve': ('timed action',),
    'sync_cloud_valve.go sendCloudValve dispatchValve': ('cloud open',),       # each command for a timed open, and a close
    'valve_once.go processValveOnce dispatchValve': ('one-time open',),
    'daily_schedule.go evaluateDailyZone dispatchValve': ('daily open',),
    # Also the reporting interval, on port 11 only, and the magnet mode, on port 22 only (stregaSettingPortAllowed).
    'sync_settings_dispatch.go sendCloudStregaSetting sendStregaSetting': ('partial opening', 'flushing'),
    'strega_routes.go putStregaPartialOpening sendStregaOpaqueRoute': SAME_SENDER,
    'strega_routes.go putStregaFlushing sendStregaOpaqueRoute': SAME_SENDER,
    'strega_routes.go sendStregaTimedRoute sendStregaSetting':
        'a timed close. The valve can open again at its end (docs/contracts/valve-command/v1.md), but it starts with a '
        'request to the dashboard server and no code sends it again, so a lost record cannot repeat it',
    'strega_routes.go putStregaInterval sendStregaOpaqueRoute': 'the reporting interval on port 11',
    'strega_routes.go putStregaMagnet sendStregaOpaqueRoute': 'the magnet mode on port 22',
    'valve_plan_push.go enqueuePlanPushAttempt enqueueValveFrame': SAME_PLAN,
    'valve_timers.go syncValveClock enqueueValveFrame': 'the time of day on port 12 or 13',
    'valve_cancel.go cancelSelectedValve Enqueue':
        'puts back what a cancel flushed and ChirpStack had not marked as pending, but no frame that can open the valve: '
        'no timed open, no opening without an end and no timed close, which can open the valve at its end '
        '(valveIsQueuedOpen, valveIsUnboundedQueueItem, valveQueuedEffect)',
    'conditional_due_eventtrace.go sendDueOwner Enqueue':
        'the conditional opening. Its file is built only with the tag eventtrace, and edge/package/verify-binary.sh '
        'refuses such a program for an image',
    'sdi12_deploy.go sdi12EnqueueRecipe Enqueue': 'commands to an SDI-12 sensor',
    'radio_fieldtester.go enqueue Enqueue': 'the reply to a field tester',
}
FROM_BATCH_1 = 'radio_fieldtester.go enqueue Enqueue'       # missing in a source before Go batch 1


def listed(found):
    """What the source must have: every row once."""
    return {site: 1 for site in SENDS if site != FROM_BATCH_1 or site in found}


def sends(folder):
    """Every place that names a sending function: "file function called" -> how often. A name without a call counts too.

    A search in the text, also over a line break, so it can be deceived. TestEveryValveEnqueueSiteClassified
    reads the syntax tree instead, and test_the_tables_of_the_go_test_name_the_same_sends compares the two."""
    names = {'Enqueue', 'Invoke'} | {site.split()[1] for site, what in SENDS.items() if what == PASSED_ON}
    named, found = re.compile(rf'^func (?:\([^)]*\) )?(\w+)|^(}})$|\.\s*({"|".join(sorted(names))})\b', re.M), collections.Counter()
    for path in folder.rglob('*.go'):
        if path.name.endswith('_test.go'):
            continue
        function = 'outside'
        for start, end, name in named.findall(re.sub(r'(^|[ \t])//.*', '', path.read_text(), flags=re.M)):
            if name:
                found[f'{path.name} {function} {name}'] += 1
            else:
                function = start or 'outside'
    return found


# The other way to a device's queue: a message to the local broker. Go names the check that keeps a valve out of each.
SENSOR_TOPICS = ('sensor_downlinks.go buildSensorDownlink command/down', 'sdi12_identify.go sdi12SendIdentify command/down',
                 'lorain.go planLoRainConfigQuery command/down')


def go_table(name, text=None):
    """The rows of one table of the Go test, without the type a method belongs to."""
    text = text or (SOURCES/'valve_durable_sync_test.go').read_text()
    body = re.search(rf'^var {name} = map\[string\]string{{\n(.*?)^}}', text, re.M | re.S)[1]
    return [re.sub(r' \w+\.', ' ', row) for row in re.findall(r'^\t"([^"]+)":', body, re.M)]


class Sends(unittest.TestCase):
    """The openings of the gate must follow the source: a new send without a row here is a gap in the gate."""
    SOURCE = SOURCES.parents[1]     # all of edge/go

    def test_every_send_is_an_opening_or_an_exception(self):
        found = sends(self.SOURCE)
        self.assertEqual(found, listed(found))
        cuts = [name for what in SENDS.values() if isinstance(what, tuple) for name in what]
        self.assertEqual(sorted(cuts), sorted(gate7.OPENINGS))

    def test_the_tables_of_the_go_test_name_the_same_sends(self):
        """TestEveryValveEnqueueSiteClassified reads the syntax tree. A send that only it can see must get a row here."""
        opening, other, sensor = (go_table(name) for name in ('durableOpeningSites', 'nonOpeningSites', 'sensorDownlinkSites'))
        self.assertEqual(sorted(opening + other), sorted(s for s in SENDS if s.split()[2] in ('Enqueue', 'enqueueValveFrame')))
        self.assertEqual(sorted(sensor), sorted(SENSOR_TOPICS))
        # What Go calls an opening has a cut, through its callers, or one of the two known reasons.
        self.assertEqual({s: SENDS[s] for s in opening if SENDS[s] != PASSED_ON},
                         {s: SENDS[s] for s in ('valve_plan_push.go enqueuePlanPushAttempt enqueueValveFrame',
                                                'conditional_due_eventtrace.go sendDueOwner Enqueue')})

    def test_the_conditional_opening_is_in_no_image(self):
        self.assertEqual((SOURCES/'conditional_due_eventtrace.go').read_text().splitlines()[0], '//go:build eventtrace')
        self.assertIn('refusing an osi-edge binary built with the eventtrace tag',
                      (self.SOURCE.parent/'package/verify-binary.sh').read_text())

    def test_a_settings_command_cannot_send_a_permanent_open(self):
        """The refusal stands before the only send of the settings from the cloud; the dashboard's have fixed ports."""
        text = (SOURCES/'sync_settings_dispatch.go').read_text()
        guard = text.index('if class, _ := actuatingValveEffect(port, frame); class != "" {')
        self.assertLess(guard, text.index('b.sendStregaSetting('))
        self.assertIn('return fail(errValveCommandMutated', text[guard:guard + 500])
        self.assertIn('case port == 1 && len(frame) == 1 && frame[0] == 0x31:\n\t\treturn "MAY_END_OPEN", 0',
                      (SOURCES/'valve_effects.go').read_text())
        self.assertEqual([p.name for p in SOURCES.glob('*.go') if not p.name.endswith('_test.go')
                          and re.search(r'stregaCommand\{[^}]*fPort', p.read_text())], [])

    def test_the_cloud_cannot_choose_the_port_of_a_setting(self):
        """The frame of a setting can open the valve on another port. The refusal stands before the only send."""
        text = (SOURCES/'sync_settings_dispatch.go').read_text()
        self.assertLess(text.index('if !stregaSettingPortAllowed(kind, port) {'), text.index('b.sendStregaSetting('))
        self.assertIn('case stregaIntervalKind:\n\t\treturn port == 11\n\tcase stregaMagnetKind:\n\t\treturn port == 22\n', text)

    def test_a_cancel_puts_no_opening_back(self):
        text = (SOURCES/'valve_cancel.go').read_text()
        guard = text.index('if class := valveQueuedEffect(item); class == "MAY_END_OPEN" || class == "SELF_CLOSING_OPEN" {\n'
                           '\t\t\t\tcontinue\n')
        shapes = text.index('if i == index || item.GetIsPending() || item.GetIsEncrypted() || valveIsQueuedOpen(item) || '
                            'valveIsUnboundedQueueItem(item) {\n\t\t\t\tcontinue\n')
        self.assertLess(shapes, guard)
        self.assertLess(guard, text.index('radio.Enqueue('))
        self.assertEqual(text.count('Enqueue('), 1)

    def test_control_a_new_row_in_the_go_table(self):
        text = (SOURCES/'valve_durable_sync_test.go').read_text()
        rows = go_table('nonOpeningSites', text.replace('var nonOpeningSites = map[string]string{\n', 'var nonOpeningSites = '
                                                        'map[string]string{\n\t"new.go backend.sendNew Enqueue": "x",\n'))
        self.assertEqual(set(rows) - set(SENDS), {'new.go sendNew Enqueue'})

    def test_control_a_new_send(self):
        for call, site in (('radio.Enqueue(ctx, item)', 'new.go sendNew Enqueue'),
                           ('radio.enqueueValveFrame(ctx, eui, 2, frame, nil)', 'new.go sendNew enqueueValveFrame'),
                           ('b.dispatchValve(ctx, valve, id, valveOpen, 5, options)', 'new.go sendNew dispatchValve'),
                           ('b.dispatchValveOpaque(ctx, radio, eui, id, 27, frame, nil)', 'new.go sendNew dispatchValveOpaque'),
                           ('b.sendStregaSetting(ctx, eui, id, 28, frame, nil)', 'new.go sendNew sendStregaSetting'),
                           ('b.sendStregaOpaqueRoute(w, r, req, cmd, nil)', 'new.go sendNew sendStregaOpaqueRoute'),
                           ('go later(radio.Enqueue)', 'new.go sendNew Enqueue'),
                           ('radio.\n\t\tEnqueue(ctx, item)', 'new.go sendNew Enqueue'),
                           ('conn.Invoke(ctx, "/api.DeviceService/Enqueue", item, reply)', 'new.go sendNew Invoke')):
            with self.subTest(call), tempfile.TemporaryDirectory() as folder:
                shutil.copytree(SOURCES, folder, dirs_exist_ok=True, ignore=lambda d, names: [
                    n for n in names if not n.endswith('.go') or n.endswith('_test.go')])
                self.assertEqual(set(sends(Path(folder))) - set(SENDS), set())
                (Path(folder)/'new.go').write_text(f'package main\n\nfunc (b *backend) sendNew() {{\n\t{call}\n}}\n')
                found = sends(Path(folder))
                self.assertEqual(set(found) - set(listed(found)), {site})

    def test_control_a_second_send_beside_a_listed_one(self):
        with tempfile.TemporaryDirectory() as folder:
            text = (SOURCES/'valve_once.go').read_text()
            line = next(line for line in text.splitlines() if '.dispatchValve(' in line)
            (Path(folder)/'valve_once.go').write_text(text.replace(line, line + '\n' + line))
            self.assertEqual(sends(Path(folder)), {'valve_once.go processValveOnce dispatchValve': 2})

    def test_a_comment_is_no_send(self):
        with tempfile.TemporaryDirectory() as folder:
            (Path(folder)/'a.go').write_text('// radio.Enqueue(x)\nvar f = radio.Enqueue // b.dispatchValve(x)\n')
            self.assertEqual(sends(Path(folder)), {'a.go outside Enqueue': 1})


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


class WholeRun(CutCase):
    """What arrives after the judgement of its cut, or between two cuts."""
    SECOND = 'whole run: no second '
    OTHER = 'whole run: no command but the openings'

    def setUp(self):
        super().setUp()
        self.late = []      # frames that the valve gets while the gate listens at the end
        self.valve.listen.side_effect = lambda seconds: self.valve.frames.extend(self.late)

    def opening(self, name):
        def step(bench):
            bench.started.append(name)
            self.valve.frames.append((len(self.valve.frames), *gate7.OPENINGS[name][:2]))
        return step

    def judge(self, *steps, rule='before'):
        self.bench.rule = rule
        gate7.judge_guest(self.bench, {str(n): step if callable(step) else self.opening(step)
                                       for n, step in enumerate(steps)}, {})
        return self.red()

    def detail(self, name):
        return next(c['detail'] for c in self.gate.checks if c['name'] == name)

    def test_pass(self):
        self.valve.frames.append((0, 12, '00'))     # the time of the day is no opening
        self.assertEqual((self.judge(*gate7.OPENINGS), self.unjudged(), self.gate.code()), ([], [], gatelib.PASS))
        self.valve.listen.assert_called_once_with(150)
        gate6.deliver_queue.assert_called_once_with(self.vm, self.valve)
        self.assertEqual([c['name'] for c in self.gate.checks if 'whole run' in c['name']],
                         [self.SECOND + name for name in gate7.OPENINGS] + [self.OTHER])

    def test_nothing_is_green_when_a_frame_was_lost_or_none_came(self):
        self.bench.air = (4, 0)
        self.assertEqual((self.judge('cloud open'), self.gate.unjudged), ([], [{'name': 'openings of the whole run',
                         'reason': 'NotJudged: ChirpStack gave the radio 1 frame(s) and the simulated valve heard 0'}]))
        self.assertFalse([c for c in self.gate.checks if 'whole run' in c['name']])
        self.bench.air = None
        self.judge(lambda bench: bench.started.append('one-time open'))
        self.assertNotIn(self.SECOND + 'one-time open', [c['name'] for c in self.gate.checks])

    def test_control_the_last_opening_comes_again_late(self):
        for rule in ('before', CHANGE, None):
            self.gate.checks, self.bench.started, self.valve.frames[:] = [], [], []
            self.late = [(9, 2, '4102')]
            self.assertEqual(self.judge('timed action', 'cloud open', rule=rule), [self.SECOND + 'cloud open'])
            self.assertEqual((self.gate.code(), gate7.EXPECTED in self.detail(self.SECOND + 'cloud open')),
                             (gatelib.FAIL, rule == 'before'))

    def test_control_a_repeat_that_only_the_last_report_fetches(self):
        gate6.deliver_queue.side_effect = lambda vm, valve: valve.frames.append((9, 2, '4102'))
        self.assertEqual(self.judge('cloud open'), [self.SECOND + 'cloud open'])

    def test_control_a_repeat_between_two_openings(self):
        between = lambda bench: self.valve.frames.append((9, 2, '4101'))
        self.assertEqual(self.judge('timed action', between, 'cloud open'), [self.SECOND + 'timed action'])
        self.assertIn(gate7.UNEXPECTED, self.detail(self.SECOND + 'timed action'))

    def test_control_a_late_foreign_frame(self):
        for frame in ((1, '31'), (1, '30'), (2, '4105'), (2, '4103'), (27, '3164'), (28, '3064')):
            self.gate.checks, self.bench.started, self.valve.frames[:] = [], [], []
            self.late = [(9, *frame)]
            self.assertEqual(self.judge('cloud open'), [self.OTHER])
            self.assertIn(gate7.UNEXPECTED, self.detail(self.OTHER))

    def daily(self, *clocks, late=1, before=lambda bench: None):
        """A daily opening in boot b0, late more of them, and the guest clock as each later look finds it."""
        self.gate.checks, self.gate.unjudged, self.bench.started, self.valve.frames[:] = [], [], [], []
        self.bench.daily_boot, self.bench.starts, self.bench.checks = 'b0', {}, {}
        self.late = [(9 + n, 2, '4104') for n in range(late)]
        answers = iter(clocks)
        self.vm.answers['clock'] = lambda shell: next(answers)
        red = self.judge('daily open', before, rule=CHANGE)
        return red, self.unjudged(), self.gate.code()

    NIGHT = 1782885600      # 1 July 2026, 06:00 UTC

    def at(self, boot, after):
        """The answer some seconds after 06:00."""
        return 0, f'{boot} {self.NIGHT + after}'

    def look(self, bench):
        bench.look_at_clock()

    def test_a_second_daily_opening_after_another_0600_is_not_judged(self):
        name = [self.SECOND + 'daily open']
        first = self.at('b1', -600)
        self.assertEqual(self.daily(first, self.at('b1', 5), before=self.look), ([], name, gatelib.UNJUDGED))
        self.assertIn('passed 06:00 again', self.gate.unjudged[0]['reason'])
        # In the last second before 06:00; and before the restart for the late broker.
        self.assertEqual(self.daily(self.at('b1', -1), self.at('b1', 0), before=self.look), ([], name, gatelib.UNJUDGED))
        again = lambda bench: [self.look(bench) for _ in range(3)]
        self.assertEqual(self.daily(first, self.at('b1', 5), self.at('b2', -90), self.at('b2', -9), before=again),
                         ([], name, gatelib.UNJUDGED))

    def test_control_a_second_daily_opening_without_another_0600_is_red(self):
        name, first = [self.SECOND + 'daily open'], self.at('b1', -600)
        for clocks in ((first, self.at('b1', -1)), (self.at('b1', 0), self.at('b1', 900)),
                       (self.at('b0', -600), self.at('b0', 5)),
                       # 06:00 between two boots, and a clock that goes back in a later boot
                       (first, self.at('b2', 5)), (self.at('b1', 5), first)):
            self.assertEqual(self.daily(*clocks, before=self.look), (name, [], gatelib.FAIL), clocks)
        self.assertEqual(self.daily(self.at('b1', 5)), (name, [], gatelib.FAIL))    # nobody looked before
        passed = (first, self.at('b1', 5))
        self.assertEqual(self.daily(*passed, late=2, before=self.look), (name, [], gatelib.FAIL))
        twice = lambda bench: [self.look(bench) for _ in range(2)]      # one boot read twice is one 06:00
        self.assertEqual(self.daily(*passed, self.at('b1', 9), late=2, before=twice), (name, [], gatelib.FAIL))

    def test_a_clock_that_goes_back_does_not_undo_another_boot(self):
        again = lambda bench: [self.look(bench) for _ in range(3)]
        self.assertEqual(self.daily(self.at('b1', -600), self.at('b1', 5), self.at('b2', 5), self.at('b2', -5), before=again),
                         ([], [self.SECOND + 'daily open'], gatelib.UNJUDGED))

    def test_the_guest_command_reads_this_machine(self):
        del self.vm.answers['clock']
        self.bench.daily_boot = 'b0'
        self.look(self.bench)
        boot = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
        self.assertEqual((self.bench.checks, self.gate.facts.get('guest clock not read')), ({boot: 0}, None))
        self.assertLessEqual(abs(self.bench.starts[boot] - (time.time() - 21600)//86400), 1)

    def test_a_boot_is_looked_at_only_when_the_dashboard_answers(self):
        for up, looks in ((True, 1), (False, 0)):
            self.patch(gate7.gatelib, 'wait_api', lambda vm: up)
            self.bench.look_at_clock = mock.Mock()
            self.assertEqual((self.bench.boot(), self.bench.look_at_clock.call_count), (up, looks))

    def test_control_an_unknown_clock_hides_nothing(self):
        def off(shell):
            raise AttributeError("'NoneType' object has no attribute 'stdin'")
        for answer in ((1, 'no clock'), (0, ''), (0, 'b1'), (0, 'b1 1782885605 600'), (0, 'b1 x'), off):
            self.daily()
            self.gate.checks, self.gate.unjudged, self.bench.started, self.valve.frames[:] = [], [], [], []
            self.late = [(9, 2, '4104'), (9, 1, '31')]
            self.vm.answers['clock'] = answer
            self.assertEqual((self.judge('daily open'), self.unjudged()), ([self.SECOND + 'daily open', self.OTHER], []))

    def test_control_the_frame_of_the_daily_opening_before_it_began_is_red(self):
        self.bench.daily_boot, self.bench.daily_first, self.bench.starts = 'b0', 1, {'b1': 0}
        self.vm.answers['clock'] = self.at('b1', 5)
        self.valve.frames.append((1, 2, '4104'))
        self.assertEqual((self.judge('daily open'), self.unjudged()), ([self.SECOND + 'daily open'], []))

    def test_control_another_second_opening_is_red_whatever_the_clock_says(self):
        self.late = [(9, 2, '4102')]
        self.bench.daily_boot, self.bench.starts, self.vm.answers['clock'] = 'b0', {'b1': 0}, self.at('b1', 5)
        self.assertEqual((self.judge('cloud open', 'daily open'), self.unjudged()), ([self.SECOND + 'cloud open'], []))

    def test_after_the_cut_a_second_daily_opening_is_judged_the_same_way(self):
        text = 'daily open: the valve gets the opening once'
        for after, foreign, red, unjudged in ((5, [], [], [text]), (-1, [], [text + ' and no other command'], []),
                                              (5, [(9, 1, '31')], [text + ' and no other command'], [])):
            self.gate.checks, self.gate.unjudged = [], []
            self.bench.daily_boot, self.bench.starts, self.bench.checks = 'b0', {}, {}
            self.vm.answers['clock'] = self.at('b1', -600)
            self.look(self.bench)
            self.vm.answers['clock'] = self.at('b1', after)
            self.valve.frames[:] = [(7, 2, '4104'), (8, 2, '4104'), *foreign]
            gate7.one_opening(self.bench, 'daily open', 0)
            self.assertEqual((self.red(), self.unjudged()), (red, unjudged))

    def test_what_was_seen_stays_red_when_the_end_cannot_be_judged(self):
        gate6.deliver_queue.side_effect = NotJudged('still holds commands')
        for late, red in (([], []), ([(9, 2, '4102')], [self.SECOND + 'cloud open']), ([(9, 1, '31')], [self.OTHER])):
            self.gate.checks, self.gate.unjudged, self.bench.started, self.valve.frames[:] = [], [], [], []
            self.late = late
            self.assertEqual((self.judge('cloud open'), self.unjudged()), (red, ['openings of the whole run']))
            self.assertEqual(self.gate.code(), gatelib.FAIL if red else gatelib.UNJUDGED)
            self.assertFalse([c for c in self.gate.checks if 'whole run' in c['name'] and c['ok']])

    def test_a_second_opening_is_red_when_the_radio_is_gone(self):
        self.valve.listen.side_effect = ConnectionError('radio disconnected')
        self.valve.frames.append((9, 2, '4102'))
        self.assertEqual((self.judge('cloud open'), self.unjudged()),
                         ([self.SECOND + 'cloud open'], ['openings of the whole run']))

    def test_the_end_is_judged_after_the_faults_and_when_the_gateway_is_down(self):
        self.late = [(9, 2, '4102')]
        gate7.judge_guest(self.bench, {'cloud open': self.opening('cloud open')},
                          {'late broker': lambda bench: self.valve.listen.assert_not_called()})
        self.assertEqual((self.red(), self.unjudged()), ([self.SECOND + 'cloud open'], []))
        self.gate.checks, self.bench.started, self.valve.frames[:] = [], [], []
        self.vm.answers['api up'] = (1, '')
        self.valve.listen.side_effect = lambda seconds: self.valve.frames.extend(self.late) or self.fail('the radio is gone')
        with self.assertRaisesRegex(NotJudged, 'down after the cut'):
            self.judge('cloud open')
        self.assertEqual(self.red(), [self.SECOND + 'cloud open'])


class Order(CutCase):
    def test_a_point_that_is_not_judged_does_not_stop_the_others(self):
        ran = []

        def missed(bench):
            raise NotJudged('no moment')
        gate7.judge_guest(self.bench, {'idle': missed, 'boot': lambda bench: ran.append('boot')}, {})
        self.assertEqual((ran, self.unjudged()), (['boot'], ['cut at idle']))

    def test_a_fault_of_the_script_does_not_stop_the_others(self):
        ran = []

        def broken(bench):
            raise KeyError('x')
        gate7.judge_guest(self.bench, {'idle': broken, 'boot': lambda bench: ran.append('boot')},
                          {'five kills': broken, 'late broker': lambda bench: ran.append('broker')})
        self.assertEqual((ran, self.unjudged()), (['boot', 'broker'], ['cut at idle', 'five kills']))
        self.assertEqual(self.gate.unjudged[0]['reason'], "KeyError: 'x'")
        self.gate.check('everything else', True)
        self.assertEqual(self.gate.code(), gatelib.UNJUDGED)

    def test_a_gateway_that_stays_down_ends_the_run(self):
        self.vm.answers['api up'] = (1, '')
        with self.assertRaises(NotJudged):
            gate7.judge_guest(self.bench, {'idle': lambda bench: None, 'boot': self.fail})

    def test_the_points_and_the_openings(self):
        self.assertEqual(list(gate7.STEPS), ['idle', 'uplink', 'timed open', 'sync', 'boot', 'timed action',
                                             'cloud open', 'one-time open', 'partial opening', 'flushing',
                                             'daily open'])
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
        # Process 1 stands for a helper that osi-edge has just started: pidof names it too, its parent is another one.
        self.vm.tool('pidof', f'cat {root}/pid-$1 2>/dev/null | grep . && echo 1')
        # Here the parent of the service is this test.
        self.patch(gatelib, 'MAIN_PID', gatelib.MAIN_PID.replace('*1$', f'*{os.getpid()}$'))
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
        self.patch(gate7, 'KILL_SECONDS', 0.01)
        with self.assertRaisesRegex(NotJudged, 'more than 0.01 s'):
            gate7.five_kills(self.bench)

    def test_two_main_processes_are_not_judged_and_the_kills_are_kept(self):
        self.vm.answers['five kills'] = (0, '10.0 41 42 11.0\n12.0 42 43 44 13.0')
        with self.assertRaisesRegex(NotJudged, 'more than one process counts as osi-edge: 12.0 42 43 44 13.0'):
            gate7.five_kills(self.bench)
        self.assertEqual(len(next(v for k, v in self.gate.facts.items() if k.startswith('five kills: uptime'))), 2)
        self.assertTrue((self.gate.out/'five-kills.log').is_file())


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

    def test_the_clock_is_read_before_the_restart_and_when_the_dashboard_answers(self):
        self.bench.daily_boot, order = 'b0', []
        self.vm.answers['clock'] = lambda shell: order.append('clock') or (0, 'b1 1782885605')
        self.vm.answers['api up'] = lambda shell: order.append('api') or (0, '')
        self.vm.send.side_effect = lambda data: order.append('restart')
        self.boot()
        gate7.late_broker(self.bench)
        self.assertEqual(order, ['clock', 'restart', 'api', 'clock'])

    def test_control_0600_without_a_broker_explains_nothing(self):
        """The guest date is 05:59 until the dashboard answers, which needs the broker, and then 06:01."""
        self.bench.daily_boot, answered = 'b0', []
        self.vm.answers['api up'] = lambda shell: answered.append(1) or (0, '')
        self.vm.answers['clock'] = lambda shell: (0, f"b{1 + self.vm.send.called} {1782885540 + 120*bool(answered)}")
        self.boot()
        gate7.late_broker(self.bench)
        self.bench.look_at_clock()
        self.assertEqual(self.bench.checks, {'b1': 0, 'b2': 0})
        self.vm.answers['clock'] = (0, 'b2 1782972000')     # the next 06:00
        self.bench.look_at_clock()
        self.assertEqual(self.bench.checks, {'b1': 0, 'b2': 1})

    def test_control_without_a_dashboard_the_clock_is_not_read_again(self):
        """No timers then, so the day would start too early."""
        self.bench.daily_boot, looks = 'b0', []
        self.vm.answers['clock'] = lambda shell: looks.append(self.vm.send.called) or (0, 'b1 1782885605')
        self.vm.answers['api up'] = (1, '')
        self.boot()
        gate7.late_broker(self.bench)
        self.assertEqual((looks, self.DASHBOARD in self.red()), ([False], True))

    def test_control_a_clock_that_cannot_be_read_does_not_stop_the_fault(self):
        self.bench.daily_boot, self.vm.answers['clock'] = 'b0', (1, 'no clock')
        self.boot()
        gate7.late_broker(self.bench)
        self.assertEqual((self.red(), self.unjudged(), self.vm.send.called), ([], [], True))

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
