"""Host tests of gate 6: recorded answers and small SQLite files, no emulator and no network."""
import contextlib
import hashlib
import io
import json
import shlex
import threading
import unittest
from datetime import datetime
from unittest import mock

import gate6_interrupted_command as gate6
from gate6_interrupted_command import CutServer, Device, SENSOR, VALVE
import gatelib
from gatelib import NotJudged
from radio_suite import QueueItem, QueueState
from test_gate5_timers import Clock, GateCase

GATEWAY = '0016C001F1000001'


def answer(result='FAILED_RETRYABLE', **changes):
    """The answer of osi-edge to a command it lost sight of (sync_bound_answer.go, uncertain)."""
    status = {'APPLIED': 'ACKED', 'REJECTED_PERMANENT': 'NACKED'}.get(result, result)
    unsure = result == 'FAILED_RETRYABLE'
    return {'commandId': 990101, 'eventUuid': 'e', 'effectKey': 'k', 'status': status, 'result': result,
            'appliedAt': '2027-01-10T00:00:00.000Z', 'duplicate': False,
            'reason': 'transport_pending' if unsure else None, 'transportPhase': 'UNKNOWN' if unsure else None,
            **changes}


CHANGE = 'a'*40         # the commit of the Go change
ONE, TWO = [(7, 2, '4101')], [(7, 2, '4101'), (8, 2, '4101')]


class Rules(GateCase):
    def judged(self, answers, frames, stored=None, owner=True, rule='before'):
        self.gate.checks, self.gate.findings, self.gate.unjudged = [], [], []
        gate6.judge_open(self.gate, 'x', answers, frames, stored, owner, rule)
        return self.red()

    def test_allowed_outcomes(self):
        self.assertEqual(self.judged([answer()]*3, ONE), [])
        self.assertEqual(self.judged([answer()], []), [])
        self.assertEqual(self.judged([answer('REJECTED_PERMANENT')], []), [])
        self.assertEqual(self.judged([answer('APPLIED')], ONE), [])
        self.assertEqual(self.judged([answer(reason=None)], ONE), [])
        self.assertEqual(self.judged([answer(transportPhase=None)], ONE), [])
        # A repeated answer may say that it is one.
        self.assertEqual(self.judged([answer('APPLIED', duplicate=True)], ONE, answer('APPLIED')), [])

    def test_control_second_open_frame(self):
        self.assertEqual(self.judged([answer()], TWO), ['x: at most one open frame'])

    def test_control_stored_answer_replaced(self):
        stored = answer('APPLIED')
        other = answer('APPLIED', appliedAt='2027-01-10T00:05:00.000Z')
        self.assertEqual(self.judged([other], ONE, stored), ['x: the answer is the stored one'])
        for other in (answer(), answer('REJECTED_PERMANENT')):
            self.assertEqual(self.judged([other], ONE, stored), ['x: the answer is the stored one', self.FRAMES])

    FRAMES = 'x: the answer agrees with the frames'

    def test_control_answer_changes_later(self):
        self.assertEqual(self.judged([answer(), answer('APPLIED')], ONE), ['x: the answer never changes'])

    def test_control_the_answer_does_not_agree_with_the_frames(self):
        """After either cut: applied without a frame, rejected with one."""
        for result, frames in (('APPLIED', []), ('REJECTED_PERMANENT', ONE)):
            self.assertEqual(self.judged([answer(result)], frames), [self.FRAMES])
            self.assertEqual(self.judged([answer(result)], frames, answer(result)), [self.FRAMES])

    def test_control_a_status_that_does_not_belong_to_the_result(self):
        for status, result, frames in (('NACKED', 'APPLIED', ONE), ('ACKED', 'REJECTED_PERMANENT', [])):
            self.assertEqual(self.judged([answer(result, status=status)], frames), [self.FRAMES])

    def test_control_uncertain_although_the_outcome_was_stored(self):
        self.assertEqual(self.judged([answer()], ONE, answer()), [self.FRAMES])

    def test_control_another_failure_is_not_uncertain(self):
        self.assertEqual(self.judged([answer(reason='expired', transportPhase='ATTEMPTED')], []), [self.FRAMES])

    def test_control_no_answer(self):
        self.assertEqual(self.judged([], ONE), ['x: the command is answered'])

    def test_no_answer_without_an_acting_user_is_a_finding_before_the_go_change(self):
        self.assertEqual(self.judged([], ONE, owner=False), [])
        self.assertEqual(len(self.gate.findings), 1)
        self.assertEqual(self.judged([], TWO, owner=False), ['x: at most one open frame'])

    def test_after_the_go_change(self):
        def judged(answers, frames):
            return self.judged(answers, frames, owner=False, rule=CHANGE)
        self.assertEqual(judged([answer()], ONE), [])
        self.assertEqual(judged([answer('REJECTED_PERMANENT', reason='transport_pending')], []), [])
        self.assertEqual(judged([], ONE), ['x: the command is answered'])
        self.assertEqual(judged([answer('APPLIED')], ONE), ['x: the answer is not "applied"'])
        self.assertEqual(judged([answer()], TWO), ['x: at most one open frame'])
        self.assertEqual(judged([answer('REJECTED_PERMANENT', reason='transport_pending')], ONE), [self.FRAMES])
        self.assertEqual(self.gate.findings, [])

    def test_without_the_setting_a_missing_answer_is_not_judged(self):
        self.assertEqual(self.judged([], ONE, owner=False, rule=None), [])
        self.assertEqual((len(self.gate.unjudged), self.gate.findings), (1, []))

    def test_the_setting(self):
        parser = gate6.rule_argument(gate6.argparse.ArgumentParser())
        for text in ('before', CHANGE):
            self.assertEqual(parser.parse_args(['--open-rule', text]).open_rule, text)
        self.assertIsNone(parser.parse_args([]).open_rule)
        for text in ('after', 'abc123', ''):
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                parser.parse_args(['--open-rule', text])


class Cuts(GateCase):
    """The cut scripts on a real database; killing and pausing are tools that only take notes."""

    def setUp(self):
        super().setUp()
        for tool in ('killall', 'kill'):
            self.vm.tool(tool, f'echo {tool} "$@" >>{self.vm.root}/signals')
        # 4712 is a helper that osi-edge has just started: pidof names it too, its parent is osi-edge.
        self.vm.tool('pidof', 'echo 4712 4711')
        for pid, over in ((4711, 1), (4712, 4711)):
            (self.vm.root/f'proc/{pid}').mkdir(parents=True)
            (self.vm.root/f'proc/{pid}/status').write_text(f'Name:\tosi-edge\nPPid:\t{over}\n')
        parent = mock.patch.object(gatelib, 'MAIN_PID', gatelib.MAIN_PID.replace('/proc/', f'{self.vm.root}/proc/'))
        parent.start()
        self.addCleanup(parent.stop)
        # kill is built into the shell, so the scripts call the tool by path.
        run = self.vm.command
        self.vm.command = lambda shell, timeout=90, **kw: run(
            shell.replace('kill -9', f'{self.vm.root}/bin/kill -9'), timeout, **kw)
        self.vm.sql(f"INSERT INTO devices(deveui,name,type_id,user_id,created_at,updated_at) "
                    f"VALUES('{VALVE}','v','STREGA_VALVE',1,'x','x')")

    def command_on_its_way(self, number, phase='ATTEMPTED', ledger='IN_PROGRESS'):
        self.vm.sql("INSERT INTO valve_actuation_expectations(expectation_id,device_eui,command_id,commanded_at,"
                    "commanded_duration_seconds,expected_close_at,volume_source,created_at,transport_json) "
                    f"VALUES('{number}','{VALVE}','{number}','x',60,'x','none','x','{{\"phase\":\"{phase}\"}}')")
        if ledger:
            self.vm.sql("INSERT INTO applied_commands(command_id,device_eui,command_type,applied_at,result) "
                        f"VALUES('{number}','{VALVE}','OPEN_FOR_DURATION','x','{ledger}')")

    def signals(self):
        return (self.vm.root/'signals').read_text().splitlines()

    def test_the_open_is_cut_on_its_way(self):
        self.command_on_its_way(5)
        self.assertEqual(gate6.cut_transport_open(self.vm, 5), 'ATTEMPTED|IN_PROGRESS|0')
        self.assertEqual(self.signals(), ['killall -STOP chirpstack', 'kill -9 4711', 'killall -CONT chirpstack'])

    def test_the_answer_is_cut_in_the_main_process(self):
        self.command_on_its_way(5, phase='ACCEPTED', ledger='APPLIED')
        self.assertEqual(gate6.cut_answer_pending(self.vm, 5), 'ACCEPTED|APPLIED|0')
        self.assertEqual(self.signals(), ['kill -9 4711'])

    def test_control_open_already_accepted_is_a_missed_cut(self):
        self.command_on_its_way(5, phase='ACCEPTED')
        # Every look at the uptime is 50 s later, so the script gives up soon.
        uptime = self.vm.root/'uptime'
        uptime.write_text('0')
        self.vm.tool('cut', f'echo $(( $(cat {uptime}) + 50 )) | tee {uptime}.new; mv {uptime}.new {uptime}')
        with self.assertRaises(NotJudged):
            gate6.cut_transport_open(self.vm, 5)
        self.assertEqual(self.signals(), ['killall -STOP chirpstack', 'killall -CONT chirpstack'])

    def flow(self, edge, frames, rule='before'):
        """judge_guest against a stand-in edge: edge(cloud, number, restarted) puts answers into the server."""
        self.use_clock(gate6)
        cloud = server()
        valve = mock.Mock(frames=[], heard=0)
        state = {'pending': '990102|', 'cuts': 0}

        def poll(test, seconds, step=1.0):
            for _ in range(3):
                if not self.states.get('silent') or state['cuts'] == 0:
                    cloud.received.append(request('/x/pending-commands'))
                    for command in cloud.commands.values():
                        edge(cloud, command, state['cuts'])
                if test():
                    return True
            return False

        def cut(shell):
            state['cuts'] += 1
            return 0, state.get('answer pending', 'ACCEPTED|APPLIED|1')

        def cut_open(shell):
            state['cuts'] += 1
            return 0, state.get('transport open') or ('ATTEMPTED|IN_PROGRESS|0' if "'1002'" in shell else 'ATTEMPTED||0')
        self.vm.answers.update({'gateway eui': (0, GATEWAY), 'actor': (0, 'u'), 'cut answer pending': cut,
                                'cut transport open': cut_open, 'settle': (0, ''), 'service state': (0, 'same'),
                                'api up': (self.states.get('api', 0), ''),
                                'frames for the radio': lambda shell: (0, str(5 + self.states.get('lost', 0)*state['cuts'])),
                                'ledger rows': (0, self.states.get('rows', '1'))})
        state.update(self.states)
        self.gate.facts[gate6.SERVICE] = ['same']
        valve.frames = frames
        with mock.patch.object(gate6.gatelib, 'poll', poll), mock.patch.object(gate6, 'deliver_queue'), \
                mock.patch.object(gate6, 'judge_expiry', return_value=[(0, 2, '4106')]) as expiry:
            gate6.judge_guest(self.gate, self.vm, cloud, valve, rule)
        expiry.assert_called_once_with(self.gate, self.vm, cloud, valve, GATEWAY, 'u')
        return self.red()

    states = {}
    FRAMES = [(0, 2, '4106'), (1, 2, '4102'), (2, 2, '4101'), (3, 2, '4103')]

    @staticmethod
    def good(cloud, command, cuts):
        number = command['commandId']
        if 'actorUserUuid' in command:
            put(cloud, answer('APPLIED' if number == 1001 else 'FAILED_RETRYABLE', commandId=number))

    def test_a_good_gateway_passes(self):
        self.assertEqual(self.flow(self.good, self.FRAMES), [])
        self.assertEqual(self.gate.unjudged, [])
        self.assertEqual(len(self.gate.findings), 1)        # the command without an acting user

    def test_control_second_frame_after_the_restart(self):
        self.assertEqual(self.flow(self.good, [*self.FRAMES, (4, 2, '4101')]), ['transport open: at most one open frame'])

    def test_control_another_command_to_the_valve(self):
        # The last two: an expired open that comes after its check, and a second frame of the one in time.
        for frame in ((4, 2, '4105'), (4, 1, '30'), (4, 2, '4002'), (4, 2, '4104'), (4, 2, '4106')):
            self.gate.checks = []
            self.assertEqual(self.flow(self.good, [*self.FRAMES, frame]), ['the valve gets no other command'])
        # A setting is not a valve command.
        self.gate.checks = []
        self.assertEqual(self.flow(self.good, [*self.FRAMES, (4, 11, '00050002')]), [])

    def test_a_frame_given_to_the_radio_and_never_heard_is_not_judged(self):
        self.states = {'lost': 1}
        self.assertEqual(self.flow(self.good, self.FRAMES), [])
        self.assertEqual(self.gate.unjudged, [{'name': 'the valve hears every frame',
                                               'reason': 'ChirpStack gave the radio 3 frame(s) and the simulated valve heard 0'}])

    def test_the_lost_frame_of_a_cut_does_not_turn_its_answer_red(self):
        frames = [f for f in self.FRAMES if f[2] != '4102']
        agrees = 'answer pending: the answer agrees with the frames'
        self.states = {'lost': 1}
        self.assertEqual(self.flow(self.good, frames), [])
        self.assertEqual([u['name'] for u in self.gate.unjudged], ['the valve hears every frame', agrees])
        self.assertEqual(self.gate.code(), gatelib.UNJUDGED)
        # Every frame was heard, so the answer is wrong.
        self.states, self.gate.checks = {}, []
        self.assertEqual(self.flow(self.good, frames), [agrees])
        # A frame that was heard stays proof, whatever else was lost.
        self.states, self.gate.checks = {'lost': 1}, []
        self.assertEqual(self.flow(lambda cloud, command, cuts: put(cloud, answer('REJECTED_PERMANENT', status='NACKED',
                                   commandId=command['commandId'])), self.FRAMES)[:1], [agrees])

    def test_control_a_lost_frame_excuses_nothing_else(self):
        def silent(cloud, command, cuts):
            if command['commandId'] != 1001 or not cuts:
                self.good(cloud, command, cuts)
        for edge, frames, red in (
                (self.good, [*self.FRAMES, (4, 2, '4101')], 'transport open: at most one open frame'),
                (self.good, [*self.FRAMES, (4, 2, '4105')], 'the valve gets no other command'),
                (silent, self.FRAMES, 'answer pending: the command is answered')):
            self.states, self.gate.checks = {'lost': 1}, []
            self.assertEqual(self.flow(edge, frames), [red])
        # "Sent, outcome unknown" fits a frame that was not heard, so this answer stays judged.
        self.states, self.gate.checks, self.gate.unjudged = {'lost': 1}, [], []
        self.assertEqual(self.flow(self.good, [f for f in self.FRAMES if f[2] != '4101']), [])
        self.assertEqual([u['name'] for u in self.gate.unjudged], ['the valve hears every frame'])

    def test_control_osi_edge_stops_asking_after_the_restart(self):
        self.states = {'silent': True}
        self.assertEqual([name for name in self.flow(self.good, self.FRAMES) if 'goes on asking' in name],
                         [f'{name}: osi-edge goes on asking the server for commands' for name in
                          ('answer pending', 'transport open', 'transport open without an acting user')])

    def test_control_two_ledger_rows(self):
        self.states = {'rows': '2'}
        self.assertEqual(self.flow(self.good, self.FRAMES), [f'{name}: one ledger row at most' for name in self.CASES])

    CASES = ('answer pending', 'transport open', 'transport open without an acting user')

    def test_control_the_service_is_not_started_again(self):
        self.states = {'api': 1}
        self.assertEqual(self.flow(self.good, self.FRAMES),
                         [f'{name}: the service manager starts osi-edge again' for name in self.CASES])

    def test_without_the_opening_rule_the_run_is_not_judged(self):
        def edge(cloud, command, cuts):         # every command is answered, so nothing else is open
            put(cloud, answer('APPLIED' if command['commandId'] == 1001 else 'FAILED_RETRYABLE',
                              commandId=command['commandId']))
        self.assertEqual(self.flow(edge, self.FRAMES, None), [])
        self.assertEqual([u['name'] for u in self.gate.unjudged], ['rule for openings'])
        self.assertEqual(self.gate.code(), gatelib.UNJUDGED)

    def test_after_the_go_change_every_command_needs_its_answer(self):
        self.assertEqual(self.flow(self.good, self.FRAMES, CHANGE),
                         ['transport open without an acting user: the command is answered'])

        def edge(cloud, command, cuts):
            put(cloud, answer('APPLIED' if command['commandId'] == 1001 else 'FAILED_RETRYABLE',
                              commandId=command['commandId']))
        self.gate.checks = []
        self.states = {'transport open': 'ATTEMPTED|IN_PROGRESS|0'}     # the change gives it a ledger row
        self.assertEqual(self.flow(edge, self.FRAMES, CHANGE), [])
        self.assertEqual(self.gate.unjudged, [])

    def test_control_a_new_answer_replaces_the_stored_one(self):
        def edge(cloud, command, cuts):
            if command['commandId'] == 1001 and cuts:
                put(cloud, answer(commandId=1001))
            else:
                self.good(cloud, command, cuts)
        self.assertEqual(self.flow(edge, self.FRAMES), ['answer pending: the answer is the stored one',
                                                         'answer pending: the answer agrees with the frames'])

    def test_missed_cuts_are_not_judged(self):
        for name, state in (('answer pending', 'ATTEMPTED|IN_PROGRESS|0'), ('answer pending', 'ACCEPTED|APPLIED|0'),
                            ('answer pending', 'UNKNOWN|UNKNOWN|1'),
                            ('transport open', 'UNKNOWN|IN_PROGRESS|0'), ('transport open', 'ATTEMPTED|IN_PROGRESS|1')):
            self.states = {name: state}
            with self.assertRaisesRegex(NotJudged, 'missed its moment'):
                self.flow(self.good, self.FRAMES)


class Expiry(GateCase):
    """judge_expiry against a stand-in osi-edge and ChirpStack that share the clock of the test."""
    BOOT = 1_800_000_000

    @staticmethod
    def handed_over(command, round_):
        """The stored answer of osi-edge to an open ChirpStack took, as its own tests expect it."""
        return {'commandType': 'OPEN_FOR_DURATION', 'status': 'ACKED', 'result': 'APPLIED', 'duplicate': False,
                'reason': 'transport_pending', 'transportPhase': 'ACCEPTED', 'error': None}

    def run_expiry(self, forward=True, takes=30, drops=(), answers=handed_over.__func__, late=(), told=True, stops=None,
                   other=False):
        """forward: osi-edge hands the expiry on. takes: seconds until ChirpStack holds an open. drops: lost opens, told:
        and ChirpStack had given them to the radio. late: opens the radio sends late. stops: answers after which osi-edge asks no more.
        other: ChirpStack holds a setting for the valve before it gets the open."""
        self.use_clock(gate6)
        self.gate.checks = []
        cloud, queue, offered = server(), [], {}
        rounds = {}
        valve = mock.Mock(frames=[], heard=0)
        lost, on_air, given = [], [], []

        def now():
            return self.BOOT + self.clock.now

        def edge():
            """One look at the machine: whatever osi-edge has done by now."""
            if stops is not None and max(rounds.values(), default=0) >= stops:
                return
            cloud.received.append(request('/x/pending-commands'))
            for number, command in cloud.commands.items():
                payload = command['payload']
                if number not in offered:
                    offered[number] = now() + takes
                if offered[number] and now() >= offered[number]:
                    offered[number] = None
                    expiry = datetime.fromisoformat(payload['expires_at']).timestamp()
                    queue.append((f"41{payload['duration_minutes']:02X}", expiry if forward else None))
                if offered[number] is None:
                    rounds[number] = rounds.get(number, 0) + 1
                    if answer := answers(command, rounds[number]):
                        put(cloud, {**answer, 'commandId': number})

        def held(vm, eui):
            edge()
            setting = (QueueItem('s', '11', '00050002', '0', '0', ''),) if other else ()
            return QueueState(setting + tuple(QueueItem('q', '2', data, '0', '0', '') for data, _ in queue))

        def send(payload):
            for data, expiry in queue:
                if expiry is None or now() < expiry:
                    (lost if data in drops else on_air).append(data)
                    if data not in drops or told:
                        given.append(data)
            queue.clear()
            listen(0)

        def listen(seconds):
            for data in list(on_air):
                if data not in late or seconds == gate6.JOIN_DRAIN_WINDOW:
                    valve.frames.append((len(valve.frames), 2, data))
                    valve.heard += 1
                    on_air.remove(data)
        valve.send.side_effect, valve.listen.side_effect = send, listen
        self.vm.answers['frames for the radio'] = lambda shell: (0, str(5 + len(given)))
        self.vm.answers['guest time'] = lambda shell: (0, str(int(now())))
        sent = cloud.sent
        cloud.sent = lambda path: (edge(), sent(path))[1]
        def deliver(vm, device):
            device.send(gate6.STREGA)
        with mock.patch.object(gate6, '_chirpstack_queue', held), \
                mock.patch.object(gate6, 'deliver_queue', deliver if other else gate6.deliver_queue):
            self.seen = gate6.judge_expiry(self.gate, self.vm, cloud, valve, GATEWAY, 'u')
        return self.red()

    def test_an_expired_open_stays_away_and_one_in_time_arrives(self):
        self.assertEqual(self.run_expiry(), [])
        self.assertEqual(len(self.gate.checks), 10)
        self.assertEqual([frame[1:] for frame in self.seen], [(2, '4106')])

    def test_control_the_expiry_is_not_handed_on(self):
        self.assertEqual(self.run_expiry(forward=False), ['open that expires in ChirpStack: 0 open frame(s)'])
        self.assertEqual([frame[1:] for frame in self.seen], [(2, '4104'), (2, '4106')])

    def test_control_the_expired_open_comes_late_on_the_air(self):
        self.assertEqual(self.run_expiry(forward=False, late=('4104',)), ['open that expires in ChirpStack: 0 open frame(s)'])

    def test_control_an_open_in_time_does_not_arrive(self):
        self.assertEqual(self.run_expiry(drops=('4106',), told=False), ['open with time left: 1 open frame(s)'])

    def test_a_frame_lost_on_its_way_is_not_judged(self):
        """Given to the radio and never heard: with an expired open that would look like the right silence."""
        for forward, data in ((False, '4104'), (True, '4106')):
            with self.subTest(data), self.assertRaisesRegex(NotJudged, r'gave the radio 1 frame\(s\) and the simulated valve heard 0'):
                self.run_expiry(forward=forward, drops=(data,))

    def test_control_an_expired_open_that_was_heard_is_red_although_another_frame_was_lost(self):
        count = iter([(5, 0), (7, 1), (7, 1), (8, 2)])
        with mock.patch.object(gate6, 'air_count', lambda vm, valve: next(count)):
            self.assertEqual(self.run_expiry(forward=False), ['open that expires in ChirpStack: 0 open frame(s)'])

    def test_the_log_of_the_card_is_read_for_the_frames_given_to_the_radio(self):
        log, line = self.root/'osi-system.log', 'x user.info chirpstack-mqtt-forwarder[4190]: '
        valve = mock.Mock(heard=3)
        with mock.patch.object(gate6, 'SYSTEM_LOG', str(log)):
            for text in (None, line + 'Received uplink frame, uplink_id: 1\n'):     # no line is no count
                if text:
                    log.write_text(text)
                with self.assertRaises(NotJudged):
                    gate6.air_count(self.vm, valve)
            log.with_suffix('.log.old').write_text(line + 'Received downlink command, downlink_id: 1\n')
            log.write_text(line + 'Received downlink command, downlink_id: 2\n')
            valve.listen.reset_mock()
            self.assertEqual(gate6.air_count(self.vm, valve), (2, 3))
            valve.listen.assert_called_once_with(1)     # what is on the air already belongs to the count
            self.assertEqual(gate6.lost_on_air(self.vm, valve, (1, 2)), '')
            self.assertIn('gave the radio 2 frame(s) and the simulated valve heard 1', gate6.lost_on_air(self.vm, valve, (0, 2)))

    def test_control_another_item_in_the_queue_is_not_the_open(self):
        with self.assertRaisesRegex(NotJudged, 'before its time runs out'):
            self.run_expiry(takes=10**6, other=True)

    def test_control_no_answer(self):
        self.assertEqual(self.run_expiry(answers=lambda c, n: None), [
            f'{name}: {what}' for name in ('open that expires in ChirpStack', 'open with time left') for what in (
                'offered again, it gets an answer again', 'one answer that never changes',
                'the answer says handed over, not opened')])

    def test_control_one_answer_is_not_answered_again(self):
        for only in (1, 4):         # at once, or some time after ChirpStack holds the open, as on the machine
            with self.subTest(only):
                self.assertEqual(self.run_expiry(answers=lambda c, n: self.handed_over(c, n) if n == only else None),
                                 [f'{name}: offered again, it gets an answer again'
                                  for name in ('open that expires in ChirpStack', 'open with time left')])

    def test_control_osi_edge_answers_once_and_stops(self):
        with self.assertRaises(NotJudged):      # the second open never gets into ChirpStack
            self.run_expiry(stops=1)
        name = 'open that expires in ChirpStack'
        self.assertEqual(self.red(), [f'{name}: osi-edge goes on asking the server for commands',
                                      f'{name}: offered again, it gets an answer again'])

    def test_control_the_answer_changes(self):
        def answers(command, round_):
            late = command['payload']['duration_minutes'] == gate6.EXPIRED_MINUTES and round_ > 1
            return {**self.handed_over(command, round_), 'transportPhase': 'UNKNOWN' if late else 'ACCEPTED'}
        name = 'open that expires in ChirpStack'
        self.assertEqual(self.run_expiry(answers=answers), [f'{name}: one answer that never changes',
                                                            f'{name}: the answer says handed over, not opened'])

    def test_control_the_answer_claims_an_opening(self):
        for claim in ({'state': 'OPEN'}, {'appliedState': 'OPEN'}, {'reason': None}, {'transportPhase': None},
                      {'valve': 'OPEN'}, {'valve': {'state': 1}}, {'detail': 'valve opened'}, {'error': 'timeout'},
                      {'commandType': 'CLOSE'},
                      {'status': 'NACKED', 'result': 'REJECTED_PERMANENT'}):
            with self.subTest(claim):
                self.assertEqual(self.run_expiry(answers=lambda c, n: {**self.handed_over(c, n), **claim}),
                                 [f'{name}: the answer says handed over, not opened'
                                  for name in ('open that expires in ChirpStack', 'open with time left')])

    def test_an_open_that_never_reaches_chirpstack_in_time_is_not_judged(self):
        for late in (0, 30):        # with 0 the last look finds it, but its time is over
            with self.subTest(late):
                gate = self.gate = gatelib.Gate('test', self.gate.board, self.gate.image, self.root/f'late-{late}')
                code = gate.run(lambda _: self.run_expiry(takes=gate6.EXPIRES_SOON + late))
                result = json.loads((gate.out/'result.json').read_text())
                self.assertEqual((code, result['status'], result['checks']), (gatelib.UNJUDGED, 'could not judge', []))
                self.assertIn('before its time runs out', result['not_judged'][0]['reason'])


def request(path, body=None, done=True, at=0.0, method='POST'):
    return {'at': at, 'method': method, 'path': path, 'body': body, 'done': done}


def put(cloud, *answers):
    cloud.received.append(request('/x/command-acks', {'acks': list(answers)}))


def server():
    """CutServer without its socket and certificates."""
    cloud = CutServer.__new__(CutServer)
    cloud.received, cloud.commands, cloud.acks, cloud.refuse_acks, cloud.hold = [], {}, [], False, None
    cloud.released, cloud.token, cloud.lock = threading.Event(), 't', threading.Lock()
    return cloud


class CommandLine(GateCase):
    def test_every_gate_leaves_a_result_when_it_cannot_run(self):
        import gate5_timers
        import gate7_power_cut
        for gate in (gate5_timers, gate6, gate7_power_cut):
            out = self.root/gate.__name__
            code = gate.main(['--image', str(self.vm.db), '--board', 'pi5', '--out', str(out), '--qemu', '/nonexistent'])
            result = json.loads((out/'result.json').read_text())
            self.assertEqual((code, result['exit'], result['checks']), (2, 2, []))
            self.assertEqual(result['image_sha256'], hashlib.sha256(self.vm.db.read_bytes()).hexdigest())
            self.assertIn('no emulator', result['not_judged'][0]['reason'])
            self.assertEqual([p for p in out.rglob('*.key')], [])


class Server(unittest.TestCase):
    ACKS, POLL = f'/api/v1/sync/gateways/{GATEWAY}/command-acks', f'/api/v1/sync/gateways/{GATEWAY}/pending-commands'

    def test_a_command_is_offered_again_after_its_answer(self):
        cloud = server()
        number = gate6.queue_open(cloud, GATEWAY, 2, 'u')
        cloud.answer('POST', self.ACKS, {'acks': [{'commandId': number}]}, 'Bearer t')
        status, reply = cloud.answer('GET', self.POLL, {}, 'Bearer t')
        self.assertEqual((status, [c['commandId'] for c in reply['commands']]), (200, [number]))
        self.assertLessEqual({'eventUuid', 'effectKey', 'leasedToGateway', 'actorUserUuid'}, set(reply['commands'][0]))
        self.assertEqual(cloud.command_answers(number), [{'commandId': number}])

    def test_refused_answers_are_noted(self):
        cloud = server()
        cloud.refuse_acks = True
        self.assertEqual(cloud.answer('POST', self.ACKS, {'acks': [{'commandId': 1}]}, 'Bearer t')[0], 503)
        self.assertEqual(len(cloud.command_answers(1)), 1)

    def test_a_held_request_waits_for_the_release(self):
        cloud = server()
        cloud.hold = '/edge/events'
        got = []
        thread = threading.Thread(target=lambda: got.append(
            cloud.answer('POST', '/api/v1/sync/edge/events', {'events': []}, 'Bearer t')))
        thread.start()
        thread.join(0.2)
        self.assertEqual((got, cloud.received[0]['done']), ([], False))
        cloud.release()
        thread.join(5)
        self.assertEqual((got[0][0], cloud.received[0]['done']), (503, True))

    def test_passwords_and_tokens_are_not_kept(self):
        cloud = server()
        with mock.patch.object(gate6.cloud_server.CloudServer, 'answer', return_value=(200, {})):
            cloud.answer('POST', '/auth/local-sync', {'password': 'geheim'}, 'Bearer t')
        self.assertNotIn('geheim', repr(cloud.received))
        self.assertNotIn('Bearer', repr(cloud.received))


class Radio(unittest.TestCase):
    """The simulated valve, with a radio and a session that hand out recorded frames."""

    def device(self, frames):
        device = Device(SENSOR, bytes(16), 11)
        queue = list(frames)

        class Air:
            def receive(self, seconds, matches):
                if not queue:
                    raise TimeoutError
                return queue.pop(0)
        device.air, device.session = Air(), mock.Mock(devaddr=1)
        device.session.downlink = lambda packet: dict(zip(('fcnt', 'fport', 'payload'), packet))
        return device

    def test_a_replayed_frame_counts_once(self):
        device = self.device([(3, 2, b'\x41\x01'), (3, 2, b'\x41\x01'), (4, 2, b'\x41\x02')])
        device.listen(5)
        self.assertEqual((len(gate6.opens(device, 1)), len(gate6.opens(device, 2))), (1, 1))

    def test_every_frame_that_comes_by_is_counted(self):
        """Also a replay, one for the sensor and one without a command: ChirpStack gave the radio each of them."""
        device = Device(SENSOR, bytes(16), 11)
        for_valve, for_sensor = (b'\x60' + address + b'\x00\x01\x00' + rest for address, rest in (
            (b'\x01\0\0\0', b'\x02\x41\x01mic!'), (b'\x02\0\0\0', b'mic!')))
        device.air = gate6.Radio(mock.Mock())
        device.air.downlinks.extend([for_sensor, for_valve, for_valve, b'\x20' + bytes(16)])
        device.session = mock.Mock(devaddr=1)
        device.session.downlink = lambda packet: {'fcnt': 1, 'fport': 2, 'payload': b'\x41\x01'}
        with mock.patch.object(device.air, '_packet', side_effect=TimeoutError):
            device.listen(5)
        self.assertEqual((device.heard, len(device.frames)), (4, 1))

    def test_a_second_frame_with_a_new_counter_counts(self):
        device = self.device([(3, 2, b'\x41\x01'), (4, 2, b'\x41\x01')])
        device.listen(5)
        self.assertEqual(len(gate6.opens(device, 1)), 2)

    def test_the_first_send_after_a_boot_is_tried_again(self):
        clock = Clock()
        with mock.patch.object(gate6, 'time', clock):
            device = self.device([])
            device.air.send = mock.Mock(side_effect=[RuntimeError('no receipt'), RuntimeError('no receipt'), 1])
            device.send(b'x')
            self.assertEqual((device.air.send.call_count, device.counter), (3, 1))
            device.air.send = mock.Mock(side_effect=RuntimeError('no receipt'))
            with self.assertRaises(RuntimeError):
                device.send(b'x')
            self.assertEqual(device.air.send.call_count, gate6.SEND_TRIES)

    def test_the_join_waits_for_the_concentrator_too(self):
        clock = Clock()
        with mock.patch.object(gate6, 'time', clock):
            device = self.device([])
            device.session.join_request.return_value = b'join'
            zero = RuntimeError('WM1302 model delivered zero frames (uplink rejected by RX FIFO)')
            device.air.send = mock.Mock(side_effect=[zero, zero, 1])
            device.air.receive = mock.Mock(return_value=b'\x20')
            device.join()
            self.assertEqual([c.args[0] for c in device.air.send.call_args_list], [b'join']*3)
            self.assertEqual([text.partition(' ')[2] for text in device.refused], [f'{SENSOR}: {zero}']*2)
            # Control: a concentrator that never listens still stops the gate.
            device.air.send = mock.Mock(side_effect=zero)
            with self.assertRaises(RuntimeError):
                device.join()
            self.assertEqual(device.air.send.call_count, gate6.SEND_TRIES)

    def test_devices_send_on_the_channel_of_the_region(self):
        for region, frequency in (('EU868', 868100000), ('US915', 902300000)):
            device = Device(SENSOR, bytes(16), 11, gate6.CHANNELS[region])
            device.air, device.session = mock.Mock(), mock.Mock()
            device.send(b'x')
            self.assertEqual(device.air.send.call_args.args[1].frequency, frequency)


class Link(GateCase):
    """The link, with its scripts on a small /etc and a stand-in for uci and ubus."""

    def setUp(self):
        super().setUp()
        etc = self.vm.root/'etc'
        for path, text in (('nginx/conf.d/osi.conf', 'server {}'), ('config/osi-server', '0'), ('init.d/osi-edge', 'v1'),
                           ('passwd', 'root')):
            (etc/path).parent.mkdir(parents=True, exist_ok=True)
            (etc/path).write_text(text)
        (etc/'localtime').symlink_to('/tmp/localtime')
        self.program = self.vm.root/'program'
        self.program.write_text('v1')
        self.vm.tool('uci', f"""case "$1 $2" in
'-q get') [ -s {etc}/config/osi-server ] && echo "$(cat {etc}/config/osi-server)" ;;
get*) echo "$(cat {etc}/config/osi-server)" ;;
set*) printf %s "${{2#*=}}" >{etc}/config/osi-server ;;
show*) echo "osi-server.cloud.mqtt_password='geheim'"; echo "osi-server.cloud.allow_private_target='$(cat {etc}/config/osi-server)'" ;;
esac""")
        self.respawn('60')
        real = self.vm.command
        self.vm.command = lambda shell, *a, **k: real(
            shell if shell.startswith(tuple(f'# gate:{name}\n' for name in self.vm.answers)) else
            shell.replace('/etc', str(etc)).replace('/usr/bin/osi-edge', str(self.program)), *a, **k)
        self.etc = etc

    def respawn(self, threshold):
        self.vm.tool('ubus', f"""echo '{{ "osi-edge": {{ "instances": {{ "i": {{ "respawn": {{
\t"threshold": {threshold}, "timeout": 5, "retry": 2 }} }} }} }} }}'""")

    def change(self):
        self.gate.checks, self.gate.facts, self.gate.allowed, self.gate.deviations = [], {}, [], []
        self.vm.answers['way to the test server'] = (0, '')
        with mock.patch.object(gate6, 'LINK_CHANGES', {name.replace('/etc', str(self.etc))
                                                       for name in gate6.LINK_CHANGES}):
            gate6.change_link(self.gate, self.vm)
        return self.red()

    UNTOUCHED = 'before the test link private targets are off and its nginx file does not exist'
    TWO_CHANGES = 'the test link makes its two changes and no third one'

    def test_the_two_changes_are_named_with_hash_and_values(self):
        self.assertEqual(self.change(), [])
        file = self.etc/'nginx/conf.d/osi-gate-cloud.conf'
        self.assertIn(hashlib.sha256(file.read_bytes()).hexdigest(),
                      self.gate.facts['test link: SHA-256 of the added nginx file'])
        self.assertEqual(self.gate.facts['test link: osi-server.cloud.allow_private_target'], '0 before, 1 after')
        self.assertNotIn('geheim', repr((self.gate.checks, self.gate.facts)))

    def test_the_result_is_a_pass_with_test_link_and_says_what_it_does_not_prove(self):
        self.change()
        self.assertEqual(gatelib.STATUS[self.gate.code()], 'pass with test link')
        text = self.gate.allowed[0]['text']
        for part in ('osi-gate-cloud.conf', 'allow_private_target', 'does not prove the real cloud connection',
                     'only gate 3', 'no input for another gate'):
            self.assertIn(part, text)

    def test_control_rewritten_profiles_cannot_pass(self):
        """The board's radio model decides: with US915 alone the profiles are rewritten."""
        # Only the statements that leave the public catalogue alone get an answer.
        self.vm.answers.update({
            'profile region': lambda s: (0, 'EU868') if shlex.split(s.partition('\n')[2])[-1] == gatelib.OWN_REGIONS else (1, 'other rows'),
            'rewrite profiles': lambda s: (0 if gatelib.REWRITE_REGION.format('US915') in s else 1, ''),
            'valve state': (0, 'CLOSED')})
        for regions, code in ((('US915',), gatelib.CHANGED), (('EU868', 'US915'), gatelib.LINKED)):
            (self.etc/'config/osi-server').write_text('0')
            (self.etc/'nginx/conf.d/osi-gate-cloud.conf').unlink(missing_ok=True)
            self.change()
            self.gate.board = gatelib.Board('pi5', 'arm64', regions, None, 4)
            with mock.patch.object(gate6, 'http', lambda *a, **k: (201, '')), mock.patch.object(gate6, 'Device'), \
                    mock.patch.object(gate6, 'tune_in'):
                gate6.add_devices(self.gate, self.vm)
            self.assertEqual((self.red(), self.gate.code()), ([], code))

    def test_the_result_holds_every_refusal_of_the_run(self):
        self.vm.answers.update({'profile region': (0, 'EU868'), 'valve state': (0, 'CLOSED')})
        self.gate.board = gatelib.Board('pi5', 'arm64', ('EU868', 'US915'), None, 4)
        refuse = lambda device, *_: device.refused.append(device.eui)
        with mock.patch.object(gate6, 'http', lambda *a, **k: (201, '')), mock.patch.object(gate6, 'tune_in'), \
                mock.patch.object(gate6.Device, 'join', refuse), mock.patch.object(gate6.Device, 'send', refuse):
            valve, _ = gate6.add_devices(self.gate, self.vm)
            valve.send(b'later')
        self.assertEqual(self.gate.facts['sends the concentrator did not take'], [VALVE, SENSOR, VALVE, SENSOR, VALVE])

    def test_control_a_guest_that_is_not_untouched(self):
        value, file = self.etc/'config/osi-server', self.etc/'nginx/conf.d/osi-gate-cloud.conf'
        for prepare in (lambda: value.write_text('1'), lambda: value.write_text(''),
                        lambda: (value.write_text('0'), file.write_text('x'))):
            prepare()
            with self.assertRaisesRegex(NotJudged, 'untouched'):
                self.change()
            self.assertEqual((self.red(), self.gate.code()), ([self.UNTOUCHED], gatelib.FAIL))

    def test_control_a_third_change(self):
        """Another file, link or value that changes together with the two."""
        for number, change in enumerate((f'echo x >{self.etc}/passwd', f'echo x >{self.etc}/new',
                                         f'ln -sfn /elsewhere {self.etc}/localtime', f'rm {self.etc}/init.d/osi-edge')):
            uci = self.vm.root/'bin/uci'
            kept = uci.read_text()
            uci.write_text(kept.replace('#!/bin/sh', f'#!/bin/sh\n[ "$1" = commit ] && {change}'))
            self.assertEqual(self.change(), [self.TWO_CHANGES], number)
            uci.write_text(kept)
            (self.etc/'config/osi-server').write_text('0')
            (self.etc/'nginx/conf.d/osi-gate-cloud.conf').unlink()
            (self.etc/'init.d/osi-edge').write_text('v1')

    def test_control_a_change_that_is_missing(self):
        with mock.patch.object(gate6, 'PRIVATE', 'x.y'):
            self.assertEqual(self.change(), [])     # the value is the only one the stand-in has
        (self.etc/'config/osi-server').write_text('0')
        (self.etc/'nginx/conf.d/osi-gate-cloud.conf').unlink()
        uci = self.vm.root/'bin/uci'
        uci.write_text(uci.read_text().replace('set*)', 'never)'))
        self.assertEqual(self.change(), [self.TWO_CHANGES])

    def test_control_the_service_is_not_the_one_from_before(self):
        name = 'osi-edge, its init script and its respawn values are the ones from before the test link'
        self.change()
        gate6.same_service(self.gate, self.vm)
        self.assertEqual(self.red(), [])
        for change, undo in ((lambda: self.program.write_text('v2'),
                              lambda: self.program.write_text('v1')),
                             (lambda: (self.etc/'init.d/osi-edge').write_text('v2'),
                              lambda: (self.etc/'init.d/osi-edge').write_text('v1')),
                             (lambda: self.respawn('3600'), lambda: self.respawn('60'))):
            self.gate.checks = []
            change()
            gate6.same_service(self.gate, self.vm)
            self.assertEqual(self.red(), [name])
            undo()

    def test_control_the_changed_card_must_go(self):
        """The real run around a stand-in guest whose stop leaves the card or takes it away."""
        for stop, red in ((lambda vm, gate: None, ['the changed card is deleted']),
                          (lambda vm, gate: (self.out/'guest/sd.img').unlink(), [])):
            self.out = self.root/f'run{len(red)}'

            def start(gate, args, cls):
                (gate.out/'guest').mkdir()
                for name in ('sd.img', 'kernel_2712.img'):
                    (gate.out/'guest'/name).write_text('x')
                return mock.Mock()
            args = mock.Mock(image=self.vm.db, out=self.out)
            with mock.patch.object(gate6.gatelib, 'start_guest', start), \
                    mock.patch.object(gate6.gatelib, 'stop_guest', stop):
                gate6.run_with_server('6 x', gatelib.BOARDS['pi5'], args, lambda gate, vm, cloud: gate.check('x', True))
            result = json.loads((self.out/'result.json').read_text())
            self.assertEqual([c['name'] for c in result['checks'] if not c['ok']], red)

    def run_link(self, accepted, polls=True):
        """accepted: the password osi-edge takes after the link."""
        self.use_clock(gate6)
        cloud, linked = server(), []
        cloud.password = 'cloud'
        self.vm.answers.update({'api up': (0, '')})
        self.patch_link()

        def http(vm, label, *a, **k):
            linked.append(1)
            if polls:
                cloud.received.append(request('/api/v1/sync/gateways/x/pending-commands', method='GET'))
            return 200, ''
        with mock.patch.object(gate6, 'http', http), mock.patch.object(
                gate6, 'login', lambda vm, password: password == (accepted(cloud) if linked else 'local')):
            gate6.link(self.gate, self.vm, cloud, 'local')

    def patch_link(self):
        patch = mock.patch.object(gate6, 'change_link')
        patch.start()
        self.addCleanup(patch.stop)

    def test_the_login_after_the_link_uses_the_password_of_the_server(self):
        # Seen with osi-edge at 5b0136fb9 on the host: the local password is refused once auth_mode is 'server'.
        self.run_link(lambda cloud: cloud.password)
        self.assertIn('server_host, mqtt_password and mqtt_broker_url', self.gate.facts['test input'][0])
        with self.assertRaisesRegex(NotJudged, 'no login after the link'):
            self.run_link(lambda cloud: 'local')

    def test_control_a_linked_gateway_that_never_asks_for_commands(self):
        with self.assertRaisesRegex(NotJudged, 'does not ask for commands'):
            self.run_link(lambda cloud: cloud.password, polls=False)


if __name__ == '__main__':
    unittest.main()
