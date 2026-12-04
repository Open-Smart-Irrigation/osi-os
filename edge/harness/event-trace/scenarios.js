'use strict';

const assert = require('node:assert/strict');
const { ENV } = require('../chirpstack-standin');
const { until } = require('./inputs');
const { schedulerBoot } = require('./clock');

const VALVE = 'A840410000000001';
const SENSOR = 'A840410000000002';
const SECOND_VALVE = 'A840410000000003';
const SENSOR_TOPIC = 'application/synthetic-sensors-app/device/' + SENSOR.toLowerCase() + '/event/up';
const ONCE = 'valve-once-tick';
const OPEN = { id: 'history-open', path: '/api/valve/' + VALVE,
  body: { action: 'OPEN_FOR_DURATION', duration_minutes: 2 } };
const CANCEL = { id: 'manual-cancel', path: '/api/v1/valves/' + VALVE + '/cancel', body: {} };
const SCHEDULE = 'ca010000-0000-4000-8000-000000000001';

function seedScenario(db, name, anchor) {
  const at = new Date(anchor).toISOString();
  const device = db.prepare(`INSERT INTO devices(deveui, name, type_id, user_id, irrigation_zone_id, current_state,
    created_at, updated_at, claimed_at) VALUES (?, ?, ?, 110, 110, ?, ?, ?, ?)`);
  if (name === 'ack-history' || name === 'scheduler-tie') {
    device.run(SENSOR, 'Trace sensor', 'KIWI_SENSOR', null, at, at, at);
  }
  if (name.startsWith('two-valves')) {
    device.run(SECOND_VALVE, 'Second trace valve', 'STREGA_VALVE', 'CLOSED', at, at, at);
  }
  if (name === 'scheduler-tie') {
    db.prepare('INSERT INTO device_data(deveui, recorded_at, swt_1, swt_2, swt_3) VALUES (?, ?, 45, 45, 45)').run(SENSOR, at);
    db.exec(`INSERT INTO irrigation_schedules(irrigation_zone_id, threshold_kpa, duration_minutes, enabled, trigger_metric)
      VALUES (110, 30, 2, 1, 'SWT_AVG')`);
  }
  if (name === 'timer-cancel' || name.startsWith('restart-open') || name === 'scheduler-tie') {
    const planned = name === 'scheduler-tie' ? schedulerBoot + 45 * 60000 : anchor - 1000;
    db.prepare(`INSERT INTO valve_schedules(schedule_uuid, device_eui, kind, fire_at, duration_minutes, timezone, once_state)
      VALUES (?, ?, 'ONCE', ?, 2, 'UTC', 'PENDING')`).run(SCHEDULE, VALVE, new Date(planned).toISOString());
  }
}

function historyUplink(index, anchor) {
  return {
    deduplicationId: 'trace-history-' + index,
    time: new Date(anchor - 60000 + index * 1000).toISOString(),
    fCnt: index,
    fPort: 10,
    deviceInfo: {
      devEui: SENSOR.toLowerCase(), applicationId: 'synthetic-sensors-app',
      deviceProfileId: ENV.CHIRPSTACK_PROFILE_KIWI, deviceProfileName: 'KIWI',
    },
    object: {
      port: '10', input5_frequency: 2811 + index, input6_frequency: 667,
      light_intensity: 4259, ambient_temperature: 19 + index / 10, relative_humidity: 70,
      'Battery Status': { level: 3.37, eos_alert: 0 },
    },
  };
}

function anchorExpectation(h, role, row, receipt = row?.queue_id) {
  if (!row) return;
  h.identities[role + '/expectation'] = row.expectation_id;
  if (row.command_id && row.command_id !== row.expectation_id) {
    h.identities[role + '/command'] = row.command_id;
  }
  if (receipt) h.identities[role + '/receipt'] = receipt;
}

async function captureAttempt(h, timeout) {
  await until('held enqueue acknowledgement', h.radio.held, timeout);
  const expectation = h.sql.state().find(e => e.device_eui === VALVE);
  const queue = h.radio.queue(VALVE);
  assert.equal(expectation?.phase, 'ATTEMPTED');
  assert.equal(queue.length, 1);
  anchorExpectation(h, 'open', expectation, queue[0]);
  h.checkpoint('open-held');
  return queue[0];
}

async function timerCancel(h) {
  h.radio.arm('timer-open/enqueue-reply', 'enqueue', VALVE);
  const receipt = await captureAttempt(h, 35000);
  assert(h.runtime(h.side === 'go' ? 'timer-wake' : 'timer-send', ONCE), 'live ONCE wake missing');
  const cancel = h.send(CANCEL);
  await h.waitRuntime('http-entry', CANCEL.id);
  await h.waitRuntime('valve-writer-wait', CANCEL.id);
  assert(h.radio.held() && !cancel.responded && !cancel.error, 'cancel must enter during held enqueue');
  h.checkpoint('product-ingress-overlap');
  h.radio.release();
  await h.finish(cancel);
  await h.settle();
  h.checkpoint('settled');
  h.check('manual cancel settled the actuation', h.sql.state()[0]?.reconciliation_state === 'CANCELLED');
  h.check('manual cancel removed the open receipt', !h.radio.queue(VALVE).includes(receipt));
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
}

async function ackHistory(h) {
  h.radio.arm('history-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  const receipt = await captureAttempt(h);
  const releaseWriter = h.sql.lockWriter();
  try {
    await h.publishHistory(1, 8);
    await h.waitRuntime('mqtt-receipt', SENSOR_TOPIC, 8);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    assert(h.radio.held() && !open.responded, 'open reply must be held during initial history intake');
    h.checkpoint('history-backlog', { inputUplinks: 8, committedHistory: 0 });
    h.radio.release();
    await h.waitRuntime('enqueue-continuation', VALVE);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    h.checkpoint('enqueue-ack-during-history');
    await h.publishHistory(9, 16);
    await h.waitRuntime('mqtt-receipt', SENSOR_TOPIC, 16);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    h.checkpoint('history-writer-release');
  } finally {
    releaseWriter();
  }
  await h.finish(open);
  await until('all history writes', () => h.sql.historyCount(SENSOR) === 16);
  await h.settle();
  h.checkpoint('settled', { committedHistory: h.sql.historyCount(SENSOR) });
  h.check('the open persisted the acknowledged receipt',
    h.sql.state()[0]?.phase === 'ACCEPTED' && h.sql.state()[0]?.queue_id === receipt);
  h.check('exactly 16 history writes committed', h.sql.historyCount(SENSOR) === 16);
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
}

async function restartOpen(h, ageMs) {
  h.radio.arm('restart-open/enqueue-reply', 'enqueue', VALVE);
  const dispatch = h.tick(ONCE);
  const receipt = await captureAttempt(h);
  await h.cut();
  const originalDispatch = await dispatch;
  assert(originalDispatch.error, 'cut must prevent the pre-restart tick response');
  await until('dead backend disconnects from held RPC', h.radio.cancelled);
  h.radio.abandon();
  assert.equal(h.sql.state()[0]?.phase, 'ATTEMPTED');
  assert.deepEqual(h.radio.queue(VALVE), [receipt]);
  const attemptedAt = Date.parse(h.sql.attempt().attempted_at);
  assert(Number.isFinite(attemptedAt));
  h.checkpoint('open-survived-cut');
  await h.start();
  const recoveryAt = attemptedAt + ageMs;
  h.setClock(recoveryAt);
  h.checkpoint('recovery-age', { attemptedAt, recoveryAt, ageMs });
  const recovery = await h.tick(ONCE);
  assert.ifError(recovery.error);
  await h.settle();
  h.checkpoint('restart-recovery', { integrity: h.sql.integrity() });
  h.check('SQLite integrity after process cut', h.sql.integrity().join(',') === 'ok');
  h.check('recovery used the original queued receipt', h.sql.state()[0]?.queue_id === receipt);
  h.check('recovery settled the ONCE schedule',
    h.sql.schedule()?.once_state === 'FIRED' && h.sql.attempt()?.state === 'SENT');
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
  const recoveryWrites = h.eventsAfter('recovery-age').filter(e => e.table === 'valve_once_dispatch_intents');
  assert(recoveryWrites.length > 0, 'missing product SQLite clock sample for recovery');
  assert(recoveryWrites.every(e => e.sqliteMs === recoveryAt), 'recovery SQLite did not use the controlled clock');
  h.check('UNKNOWN branch matches the one-second age threshold',
    recoveryWrites.some(e => e.row.state === 'UNKNOWN') === (ageMs > 1000));
}

async function snapshotAbort(h) {
  const open = h.send(OPEN);
  await h.finish(open);
  await h.settle();
  const faultOp = h.side === 'node-red' ? 'UPDATE' : 'INSERT';
  assert(h.side === 'node-red' ? h.runtime('snapshot-abort', faultOp) :
    h.logIncludes('trace snapshot abort INSERT'), 'missing actual product SQLite abort');
  const result = { faultOp, expectations: h.sql.state().length, status: open.status,
    journalWrites: h.eventsAfter('backend-ready').filter(e => e.table === 'valve_actuation_expectations').length,
    radioArrivals: h.eventsAfter('backend-ready').filter(e => e.type === 'radio-arrival').length };
  assert.equal(result.expectations, 0);
  assert.equal(result.journalWrites, 0);
  assert.equal(result.radioArrivals, 0);
  assert(open.status >= 400);
  h.finding('snapshotRollback', result);
  h.checkpoint('snapshot-rolled-back', { expectations: result.expectations, status: result.status });
}

async function auditHold(h) {
  h.radio.arm('audit-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  const receipt = await captureAttempt(h);
  h.radio.release();
  await h.waitRuntime('audit-wait', 'manual');
  if (h.side === 'node-red') {
    await h.finish(open);
    assert.equal(open.status, 202);
  }
  assert.equal(h.sql.auditCount(), 0);
  assert.equal(h.sql.state()[0]?.queue_id, receipt);
  assert.equal(h.sql.state()[0]?.phase, 'ACCEPTED');
  assert.equal(h.sql.target(VALVE), 'OPEN');
  const before = { replyReceived: open.responded, accepted: true, target: h.sql.target(VALVE), audits: h.sql.auditCount() };
  h.checkpoint('audit-held', before);
  h.releaseGate('audit');
  await h.finish(open);
  await h.settle();
  assert.equal(open.status, 202);
  assert.equal(h.sql.auditCount(), 1);
  const after = { replyReceived: open.responded, status: open.status, audits: h.sql.auditCount() };
  h.finding('auditChronology', { before, after });
  h.checkpoint('audit-released', after);
}

const cancelFor = (device, id) => ({ ...CANCEL, id, path: '/api/v1/valves/' + device + '/cancel' });
const openFor = (device, id, minutes) => ({ ...OPEN, id, path: '/api/valve/' + device,
  body: { ...OPEN.body, duration_minutes: minutes } });

async function twoValves(h, order) {
  const openB = h.send(openFor(SECOND_VALVE, 'open-b', 3));
  await h.finish(openB);
  assert.equal(openB.status, 202);
  await h.settle();
  const existing = h.sql.state().find(e => e.device_eui === SECOND_VALVE);
  assert(existing?.queue_id, 'second valve needs its own receipt');
  anchorExpectation(h, 'b', existing);

  h.radio.arm('a/enqueue-reply', 'enqueue', VALVE);
  const openA = h.send(openFor(VALVE, 'hold-a', 2));
  await captureAttempt(h);
  const cancelB = h.send(cancelFor(SECOND_VALVE, 'cancel-b'));
  await h.waitRuntime('valve-writer-wait', 'cancel-b');
  if (h.side === 'node-red') await h.finish(cancelB);
  h.checkpoint('b-during-held-a', { bResponded: cancelB.responded, bQueueLength: h.radio.queue(SECOND_VALVE).length });
  h.finding('secondValveProgress', { bResponded: cancelB.responded, bQueueLength: h.radio.queue(SECOND_VALVE).length });
  const requests = { cancel: cancelFor(VALVE, 'cancel-a'), open: openFor(VALVE, 'second-open-a', 4) };
  const calls = [];
  for (const kind of order) {
    calls.push(h.send(requests[kind]));
    await h.waitRuntime('valve-writer-wait', requests[kind].id);
    assert(h.radio.held() && !calls.at(-1).responded);
  }
  h.checkpoint('two-a-waiters', { arrivalOrder: order });
  h.radio.release();
  await Promise.all([openA, cancelB, ...calls].map(h.finish));
  await h.settle();
  const ids = order.map(kind => requests[kind].id);
  const admitted = h.runtimeEvents().filter(e => e.kind === 'valve-writer-enter' && ids.includes(e.key)).map(e => e.key);
  assert.equal(admitted.length, 2, 'missing same-valve admissions');
  h.finding('sameValveAdmission', { requested: ids, admitted });
  const second = h.sql.state().find(e => e.device_eui === VALVE && e.expectation_id !== h.identities['open/expectation']);
  anchorExpectation(h, 'a2', second);
  h.checkpoint('settled');
}

async function preReservation(h) {
  const open = h.send(OPEN);
  await h.waitRuntime('reservation-wait', VALVE);
  assert.equal(h.sql.state().length, 0);
  const cancel = h.send(CANCEL);
  await h.waitRuntime('http-entry', CANCEL.id);
  assert.equal(h.enqueues(VALVE).length, 0);
  h.checkpoint('cancel-before-reservation-commit');
  h.releaseGate('reservation');
  await Promise.all([h.finish(open), h.finish(cancel)]);
  await h.settle();
  const rows = h.sql.state();
  if (rows.length === 1) anchorExpectation(h, 'open', rows[0]);
  h.checkpoint('settled');
}

async function postAckCancel(h) {
  h.radio.arm('post-ack-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  await captureAttempt(h);
  const unlock = h.sql.lockWriter();
  let cancel;
  try {
    h.radio.release();
    await h.waitRuntime('enqueue-continuation', VALVE);
    cancel = h.send(CANCEL);
    await h.waitRuntime('http-entry', CANCEL.id);
    assert.equal(h.sql.state()[0]?.phase, 'ATTEMPTED');
    h.checkpoint('cancel-after-ack-before-acceptance');
  } finally {
    unlock();
  }
  await Promise.all([h.finish(open), h.finish(cancel)]);
  await h.settle();
  h.checkpoint('settled');
}

async function schedulerTie(h) {
  const deadline = schedulerBoot + 90000;
  const daily = h.side === 'go' ? 'daily-schedule-0600' : '4b7b6d3b8d1f0d31';
  const names = ['valve-clock-tick', daily];
  const sources = h.side === 'go' ? ['timer-wake', 'calendar-wake'] : ['timer-send', 'timer-send'];
  if (h.side === 'go') {
    await h.waitRuntime('timer-registration', 'valve-clock-tick=2026-11-25T06:00:00Z');
    await h.waitRuntime('timer-registration', 'daily-schedule-0600=2026-11-25T06:00:00Z');
  }
  const onceSource = h.side === 'go' ? 'timer-wake' : 'timer-send';
  await h.advanceScheduler(20000);
  await h.waitRuntime(onceSource, ONCE);
  await h.settle();
  await h.advanceScheduler(30000);
  if (h.side === 'node-red') await h.waitRuntime('timer-send', 'dendro-daily-inject');
  else await h.waitRuntime('timer-registration', 'dendro-daily-inject=2026-11-25T08:00:00Z');
  await h.settle();
  await h.advanceScheduler(80000);
  await h.waitRuntime(onceSource, ONCE, 2);
  await h.settle();
  await h.advanceScheduler(89999);
  assert(names.every((name, i) => !h.runtime(sources[i], name)), 'timer woke before the shared deadline');
  h.checkpoint('immediately-before-tie', { utc: new Date(deadline - 1).toISOString() });
  await h.advanceScheduler(90000);
  await until('production 06:00 wakes', () => names.every((name, i) => h.runtime(sources[i], name)));
  await until('clock and daily open frames for the same valve', () => {
    const ports = h.enqueues(VALVE).map(e => e.effect.port);
    return ports.includes(12) && ports.includes(2);
  });
  await h.settle();
  const events = h.runtimeEvents();
  const boot = events.find(e => e.kind === 'scheduler-boot');
  assert.equal(Date.parse(boot?.key), schedulerBoot);
  const registrations = events.filter(e => e.kind === 'timer-registration' &&
    ['valve-clock-tick', 'daily-schedule-0600'].includes(e.key.split('=')[0]));
  for (const name of ['valve-clock-tick', 'daily-schedule-0600']) {
    assert(registrations.some(e => e.key === name ? e.dueMs === deadline :
      e.key.startsWith(name + '=') && Date.parse(e.key.split('=')[1]) === deadline), 'missing equal deadline: ' + name);
  }
  const wakes = events.filter(e => names.some((name, i) => e.key === name && e.kind === sources[i]));
  assert(wakes.length === 2 && wakes.every(e => e.wallMs === deadline), 'native wakes must land in the 06:00 tie second');
  const sqliteMs = h.eventsAfter('backend-ready').filter(e =>
    e.table === 'valve_actuation_expectations' || e.table === 'valve_schedule_pushes').map(e => e.sqliteMs);
  assert(sqliteMs.length && sqliteMs.every(ms => ms === deadline), 'product SQL writes outside the controlled tie second');
  const frames = h.enqueues(VALVE);
  const clockFrames = frames.filter(e => e.effect.port === 12);
  if (clockFrames.length === 1) h.identities['clock/receipt'] = clockFrames[0].effect.id;
  const rows = h.sql.state();
  if (rows.length === 1) anchorExpectation(h, 'daily', rows[0]);
  const nextCalendar = events.filter(e => h.side === 'go'
    ? e.kind === 'timer-registration' && e.key.startsWith('daily-schedule-0600=')
    : e.kind === 'calendar-next-due' && e.key === 'daily-schedule-0600')
    .map(e => h.side === 'go' ? Date.parse(e.key.split('=')[1]) : e.dueMs);
  const nextDaily = nextCalendar.findLast(at => at > deadline);
  assert(Number.isFinite(nextDaily), 'actual calendar rearm after tie is missing');
  const listed = await h.inspect('/api/valves');
  const valve = (Array.isArray(listed) ? listed : listed.valves)?.find(row => row.device_eui === VALVE);
  assert(valve && Object.hasOwn(valve, 'next_run'), 'valve API did not report next_run');
  const durable = h.sql.schedulerState(VALVE);
  const radio = frames.map(e => e.effect);
  h.finding('schedulerTie', { boot, registrations, wakes, sqliteMs, ports: radio.map(e => e.port),
    outcome: { radio, queue: h.radio.queue(VALVE), nextDaily, nextValve: valve.next_run, durable } });
  h.checkpoint('settled');
}

module.exports = {
  cases: {
    'timer-cancel': timerCancel, 'ack-history': ackHistory,
    'restart-open-young': h => restartOpen(h, 250), 'restart-open-old': h => restartOpen(h, 1750),
    'audit-hold': auditHold, 'pre-reservation': preReservation, 'post-ack-cancel': postAckCancel,
    'two-valves-cancel-first': h => twoValves(h, ['cancel', 'open']),
    'two-valves-open-first': h => twoValves(h, ['open', 'cancel']),
    'scheduler-tie': schedulerTie, 'snapshot-abort': snapshotAbort,
  },
  seedScenario, historyUplink, SENSOR, SENSOR_TOPIC, VALVE,
};
