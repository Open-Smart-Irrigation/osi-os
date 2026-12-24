'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const {
  DAILY_SCHEDULE_INJECT_ID,
  EXPECTED_NO_EFFECT,
  injectNodeRedTimer,
  dailyObserver,
  checkDailyScheduleRecording,
} = require('../lib/daily-guard');
const { compare } = require('../lib/compare');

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

const DECIDE = '5f0d2b7e9b9b1b3a';
const INSERT = '2cb3b5c1a3d0e5f7';
const daily = (id, over = {}) => ({ kind: 'timer', id, request: { timer: 'daily-schedule-0600' }, db: {}, radio: [], mqtt: [], cloud: [], ...over });
const effect = { db: { irrigation_events: { added: [{ id: 1 }], removed: [], changed: [] } } };
const evidence = (node, message, zonesEvaluated = 1) => ({ dailyEval: { zonesQueried: 1, zonesEvaluated, zoneIds: ['1'], errors: [{ node, message }] } });
const check = (steps, errors = []) => checkDailyScheduleRecording({ steps, errors });

test('a daily step passes on its own DB, radio, MQTT or cloud effect', () => {
  for (const over of [effect, { radio: [{ fn: 'enqueue' }] }, { mqtt: [{ topic: 't' }] }, { cloud: [{ cmd: 'publish' }] }]) {
    assert.equal(check([daily('daily/tick', over)]).ok, true);
  }
  assert.equal(check([{ ...daily('x/tick'), request: { timer: 'valve-once-tick' } }]).ok, true);
  assert.equal(check([daily('daily/tick')]).ok, false);
});

test('an active daily step does not excuse a silent one', () => {
  const r = check([daily('s/active', effect), daily('s/silent'), daily('s/active-2', effect)]);
  assert.equal(r.ok, false);
  assert.match(r.reason, /s\/silent/);
  assert.doesNotMatch(r.reason, /s\/active/);
});

test('cassette.errors never excuses a silent daily step', () => {
  const errors = [{ level: 'error', id: DECIDE, msg: 'TypeError: Cannot convert object to primitive value' }];
  assert.equal(check([daily('daily/tick')], errors).ok, false);
  for (const id of EXPECTED_NO_EFFECT.keys()) assert.equal(check([daily(id)], errors).ok, false, id);
});

const NEGATIVES = {
  'daily-dendro-noncoercible-reasoning/daily-tick-with-malformed-reasoning': [DECIDE, 'TypeError: Cannot convert object to primitive value'],
  'daily-dendro-received-local-fallback/daily-tick-with-malformed-shared-received-at': [DECIDE, 'TypeError: Cannot convert object to primitive value'],
  'daily-dendro-noncoercible-dates/tick-with-computed': [DECIDE, 'TypeError: Cannot convert object to primitive value'],
  'daily-dendro-noncoercible-dates/tick-with-received': [DECIDE, 'TypeError: Cannot convert object to primitive value'],
  'daily-data-edges/non-numeric-threshold': [INSERT, 'Error: SQLITE_ERROR: no such column: NaN'],
  'prior-daily-mean-stable/non-numeric-threshold': [INSERT, 'Error: SQLITE_ERROR: no such column: NaN'],
  'daily-large-zone-id/tick': [INSERT, 'Error: SQLITE_CONSTRAINT: FOREIGN KEY constraint failed'],
  'daily-mid-zone-id/tick': [INSERT, 'Error: SQLITE_CONSTRAINT: FOREIGN KEY constraint failed'],
};

test('the no-effect list holds exactly the eight traced steps', () => {
  assert.deepEqual([...EXPECTED_NO_EFFECT.keys()].sort(), Object.keys(NEGATIVES).sort());
});

test('an expected no-effect step needs a zone and its own error from its own node', () => {
  for (const [id, [node, message]] of Object.entries(NEGATIVES)) {
    const reason = (over) => { const r = check([daily(id, over)]); return r.ok ? null : r.reason; };
    assert.equal(reason(evidence(node, message)), null, id);
    assert.match(reason({}), /no dailyEval evidence/, id);
    assert.match(reason(evidence(node, message, 0)), /evaluated no zone/, id);
    assert.match(reason({ dailyEval: { errors: [{ node, message }] } }), /evaluated no zone/, id);
    assert.match(reason(evidence(node, 'SQLITE_BUSY: database is locked')), /did not fail with/, id);
    assert.match(reason(evidence('a0a61f4b7dca1c2e', message)), /did not fail with/, id);
    assert.match(reason({ dailyEval: { zonesEvaluated: 1, errors: [] } }), /did not fail with/, id);
  }
});

test('an expected error must match in full', () => {
  for (const [id, node, message] of [
    ['daily-dendro-noncoercible-dates/tick-with-computed', DECIDE, 'RangeError: Cannot convert object to primitive value'],
    ['daily-data-edges/non-numeric-threshold', INSERT, 'Error: SQLITE_ERROR: no such column: NaN2'],
    ['daily-large-zone-id/tick', INSERT, 'Error: SQLITE_CONSTRAINT: FOREIGN KEY constraint failed (extra)'],
  ]) assert.match(check([daily(id, evidence(node, message))]).reason, /did not fail with/, message);
  for (const [id, [node, message]] of Object.entries(NEGATIVES)) {
    for (const near of [message + ' ', 'x' + message, message.replace(/^\w+: /, '')]) {
      assert.equal(check([daily(id, evidence(node, near))]).ok, false, id + ': ' + near);
    }
  }
});

test('evidence does not carry over to another step or to an unlisted one', () => {
  const [id, [node, message]] = Object.entries(NEGATIVES)[0];
  assert.equal(check([daily('other/tick', evidence(node, message))]).ok, false);
  assert.equal(check([daily(id, evidence(node, message)), daily('daily-large-zone-id/tick')]).ok, false);
});

function fakeOracle() {
  const h = { state: { caught: [] }, RED: { hooks: { add: (name, cb) => { assert.equal(name, 'onReceive.dailyGuard'); h.receive = (id, msg) => cb({ destination: { node: { id } }, msg }); } } } };
  return h;
}

test('dailyObserver records only the zones and scheduler errors of its own step', async () => {
  const h = fakeOracle();
  const observe = dailyObserver(h);
  const zone = { zone_id: 7 };
  h.state.caught.push({ sourceId: DECIDE, message: 'before' });
  h.receive(DECIDE, { zone });
  const msg = Object.freeze({ zone: Object.freeze(zone), payload: Object.freeze([]) });
  const first = await observe(async () => {
    h.receive('a0a61f4b7dca1c2e', { payload: null });
    assert.equal(h.receive('d0b2b1c1a937e16d', { payload: zone }), undefined);
    assert.equal(h.receive(DECIDE, msg), undefined);
    h.state.caught.push({ sourceId: DECIDE, message: 'boom' }, { sourceId: DECIDE, message: 'boom' }, { sourceId: 'valve-clock-fn', message: 'other' });
  });
  h.receive(DECIDE, { zone });
  h.state.caught.push({ sourceId: DECIDE, message: 'after' });
  assert.deepEqual(first, { zonesQueried: 1, zonesEvaluated: 1, zoneIds: ['7'], errors: [{ node: DECIDE, message: 'boom' }] });
  // A suppressed tick reaches the first node and stops there.
  const suppressed = await observe(async () => h.receive('a0a61f4b7dca1c2e', { payload: 1, dailyTick: {} }));
  assert.deepEqual(suppressed, { zonesQueried: 0, zonesEvaluated: 0, zoneIds: [], errors: [] });
});

test('compare ignores dailyEval', () => {
  const [id, [node, message]] = Object.entries(NEGATIVES)[0];
  const r = compare({ steps: [daily(id, evidence(node, message))] }, { steps: [daily(id)] });
  assert.equal(r.pass, true);
  assert.deepEqual(r.results[0].warnings, []);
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
