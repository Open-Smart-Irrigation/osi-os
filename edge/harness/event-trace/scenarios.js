'use strict';

const assert = require('node:assert/strict');
const { ENV } = require('../chirpstack-standin');
const { until } = require('./inputs');

const VALVE = 'A840410000000001';
const SENSOR = 'A840410000000002';
const SENSOR_TOPIC = 'application/synthetic-sensors-app/device/' + SENSOR.toLowerCase() + '/event/up';
const ONCE = 'valve-once-tick';
const OPEN = { id: 'history-open', path: '/api/valve/' + VALVE,
  body: { action: 'OPEN_FOR_DURATION', duration_minutes: 2 } };
const CANCEL = { id: 'manual-cancel', path: '/api/v1/valves/' + VALVE + '/cancel', body: {} };
const SCHEDULE = 'ca010000-0000-4000-8000-000000000001';

function seedScenario(db, name, anchor) {
  if (name === 'ack-history') {
    const at = new Date(anchor).toISOString();
    db.prepare(`INSERT INTO devices(deveui, name, type_id, user_id, irrigation_zone_id, created_at, updated_at, claimed_at)
      VALUES (?, 'Trace sensor', 'KIWI_SENSOR', 110, 110, ?, ?, ?)`).run(SENSOR, at, at, at);
    return;
  }
  db.prepare(`INSERT INTO valve_schedules(schedule_uuid, device_eui, kind, fire_at, duration_minutes, timezone, once_state)
    VALUES (?, ?, 'ONCE', ?, 2, 'UTC', 'PENDING')`).run(SCHEDULE, VALVE, new Date(anchor - 1000).toISOString());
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

async function captureAttempt(h, timeout) {
  await until('held enqueue acknowledgement', h.radio.held, timeout);
  const [expectation] = h.sql.state();
  const queue = h.radio.queue(VALVE);
  assert.equal(expectation?.phase, 'ATTEMPTED');
  assert.equal(queue.length, 1);
  const attempt = h.sql.attempt();
  if (attempt) h.identities['open/command'] = attempt.command_id;
  h.identities['open/expectation'] = expectation.expectation_id;
  h.identities['open/receipt'] = queue[0];
  h.checkpoint('open-held');
  return queue[0];
}

async function timerCancel(h) {
  h.radio.arm('timer-open/enqueue-reply', 'enqueue', VALVE);
  const receipt = await captureAttempt(h, 35000);
  assert(h.runtime(h.side === 'go' ? 'timer-wake' : 'timer-send', ONCE), 'live ONCE wake missing');
  const cancel = h.send(CANCEL);
  await h.waitRuntime('http-entry', CANCEL.id);
  if (h.side === 'go') await h.waitRuntime('valve-writer-wait', 'cancel');
  else await h.waitRuntime('flow-receive', 'cancel-strega-actuation-fn');
  assert(h.radio.held() && !cancel.responded && !cancel.error, 'cancel must enter during held enqueue');
  h.checkpoint('product-ingress-overlap');
  h.radio.release();
  await h.finish(cancel);
  await h.settle();
  h.checkpoint('settled');
  h.check('manual cancel settled the actuation', h.sql.state()[0]?.reconciliation_state === 'CANCELLED');
  h.check('manual cancel removed the open receipt', !h.radio.queue(VALVE).includes(receipt));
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
}

async function restartOpen(h) {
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
  h.checkpoint('open-survived-cut');
  await h.start();
  const recovery = await h.tick(ONCE);
  assert.ifError(recovery.error);
  await h.settle();
  h.checkpoint('restart-recovery', { integrity: h.sql.integrity() });
  h.check('SQLite integrity after process cut', h.sql.integrity().join(',') === 'ok');
  h.check('recovery used the original queued receipt', h.sql.state()[0]?.queue_id === receipt);
  h.check('recovery settled the ONCE schedule',
    h.sql.schedule()?.once_state === 'FIRED' && h.sql.attempt()?.state === 'SENT');
}

module.exports = {
  cases: { 'timer-cancel': timerCancel, 'ack-history': ackHistory, 'restart-open': restartOpen },
  seedScenario, historyUplink, SENSOR, SENSOR_TOPIC, VALVE,
};
