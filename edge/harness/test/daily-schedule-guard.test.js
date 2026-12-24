'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const {
  DAILY_SCHEDULE_INJECT_ID,
  injectNodeRedTimer,
  checkDailyScheduleRecording,
} = require('../lib/daily-guard');

test('injectNodeRedTimer sends payload:null without dailyTick for daily-schedule-0600 only', () => {
  const sent = [];
  const injected = [];
  const h = {
    RED: {
      nodes: {
        getNode(id) {
          if (id === DAILY_SCHEDULE_INJECT_ID) {
            return { send: (msg) => sent.push(msg) };
          }
          return null;
        },
      },
    },
    inject(id, msg) {
      injected.push({ id, msg });
    },
  };

  injectNodeRedTimer(h, DAILY_SCHEDULE_INJECT_ID, { payload: 123, dailyTick: { job: 'scheduler' } });
  assert.deepEqual(sent, [{ payload: null }]);
  assert.equal(Object.prototype.hasOwnProperty.call(sent[0], 'dailyTick'), false);
  assert.deepEqual(injected, []);

  injectNodeRedTimer(h, 'valve-once-tick', { payload: 456 });
  assert.deepEqual(injected, [{ id: 'valve-once-tick', msg: { payload: 456 } }]);

  injectNodeRedTimer(h, 'valve-clock-tick');
  assert.equal(injected.length, 2);
  assert.equal(injected[1].id, 'valve-clock-tick');
  assert.equal(typeof injected[1].msg.payload, 'number');
});

test('injectNodeRedTimer throws when daily-schedule-0600 inject node is missing', () => {
  const h = { RED: { nodes: { getNode: () => null } }, inject() { throw new Error('should not call inject'); } };
  assert.throws(() => injectNodeRedTimer(h, DAILY_SCHEDULE_INJECT_ID), /missing node 4b7b6d3b8d1f0d31/);
});

test('checkDailyScheduleRecording refuses silent daily-schedule-0600 cassettes and accepts active or error ones', () => {
  assert.equal(checkDailyScheduleRecording({ steps: [{ kind: 'timer', request: { timer: 'valve-once-tick' }, db: {}, radio: [], mqtt: [], cloud: [] }], errors: [] }).ok, true);

  const silent = {
    steps: [{ kind: 'timer', id: 'daily/tick', request: { timer: 'daily-schedule-0600' }, db: {}, radio: [], mqtt: [], cloud: [] }],
    errors: [],
  };
  const silentRes = checkDailyScheduleRecording(silent);
  assert.equal(silentRes.ok, false);
  assert.match(silentRes.reason, /daily-schedule-0600/);

  const withDb = {
    steps: [{ kind: 'timer', id: 'daily/tick', request: { timer: 'daily-schedule-0600' }, db: { irrigation_events: { added: [{ id: 1 }] } }, radio: [], mqtt: [], cloud: [] }],
    errors: [],
  };
  assert.equal(checkDailyScheduleRecording(withDb).ok, true);

  const withRadio = {
    steps: [{ kind: 'timer', id: 'daily/tick', request: { timer: 'daily-schedule-0600' }, db: {}, radio: [{ fn: 'enqueue' }], mqtt: [], cloud: [] }],
    errors: [],
  };
  assert.equal(checkDailyScheduleRecording(withRadio).ok, true);

  const withError = {
    steps: [{ kind: 'timer', id: 'daily/tick', request: { timer: 'daily-schedule-0600' }, db: {}, radio: [], mqtt: [], cloud: [] }],
    errors: [{ level: 'error', msg: 'TypeError: Cannot convert object to primitive value' }],
  };
  assert.equal(checkDailyScheduleRecording(withError).ok, true);
});

test('real 0.9 osi-daily-scheduler buildZonesQuery passes on payload:null and suppresses on dailyTick', () => {
  const root = path.resolve(__dirname, '../../..');
  const scheduler = require(path.join(root, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/osi-daily-scheduler/index.js'));
  const evaluated = scheduler.buildZonesQuery({ payload: null }, { env: { get: () => '0' }, node: { warn() {}, error() {} } });
  assert.ok(evaluated && typeof evaluated.topic === 'string' && evaluated.topic.includes('irrigation_schedules'));

  const suppressed = scheduler.buildZonesQuery(
    { payload: Date.now(), dailyTick: { job: 'scheduler' } },
    { env: { get: () => '0' }, node: { warn() {}, error() {} } },
  );
  assert.equal(suppressed, null);
});
