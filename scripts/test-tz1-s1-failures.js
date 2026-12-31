#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1: failures after ownership. T10b, T10c, T10d, T10e.
// Real Node-RED and pinned cronosjs; see scripts/lib/tz1-s1-rig.js. Failures
// are injected at one named runtime call each.
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s1-failures.js

const assert = require('node:assert/strict');
const { run, DAY } = require('./lib/tz1-s1-rig');

const ARM_AT = '2026-07-01T05:00:30Z';
const FIRST = '2026-07-01T06:00:00.000Z';
const SECOND = '2026-07-02T06:00:00.000Z';
const HOUR = 3600000;

run(__filename, {}, (test) => {
  const iso = (ms) => new Date(ms).toISOString();

  async function arm(rig, at = ARM_AT) {
    rig.clock.set(at);
    rig.cronos.refreshSchedulerTimer();
    await rig.arm();
  }

  // A sibling on the shared cronosjs timer, registered after the module's task.
  function sibling(rig, ran) {
    return rig.cronos.scheduleTask('0 6 * * *', () => ran.push(rig.clock.iso()));
  }

  test('T10B_FAILED_ARM_IS_ARMED_ONCE_BY_THE_SECOND_POLL', async (rig, patch) => {
    const restore = patch(rig.cronos, 'CronosTask', undefined);
    await arm(rig);
    await rig.clock.advance(61000);
    assert.equal(rig.counts.starts, 0, 'first poll fails too');
    restore();
    await rig.clock.advance(60000);
    assert.equal(rig.running(), 1, 'second poll arms');
    await rig.clock.advance(3 * 60000);
    assert.equal(rig.counts.starts, 1, 'and only once');
    assert.equal(rig.armedLines().length, 1);
    assert.equal(rig.state.errors.length, 1, 'one error per failed arm, not per retry');
  });

  test('T10B_THROW_WHILE_BUILDING_THE_TASK_IS_RETRIED_WITH_ONE_ERROR', async (rig, patch) => {
    const restore = patch(rig.cronos, 'CronosTask', function () { throw new Error('synthetic construction failure'); });
    await arm(rig);
    await rig.clock.advance(3 * 60000);
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /arm error: synthetic construction failure/);
    restore();
    await rig.clock.advance(60000);
    assert.equal(rig.running(), 1);
    assert.equal(rig.armedLines().length, 1);
  });

  // start() computes the date first, then adds the task to the shared queue.
  function failBeforeRegistration(rig, patch) {
    const proto = rig.cronos.CronosTask.prototype;
    const update = proto._updateTimestamp;
    return patch(proto, '_updateTimestamp', function () {
      if (rig.isOwn(this)) throw new Error('synthetic throw before registration');
      return update.call(this);
    });
  }

  test('T10B_START_THROWS_BEFORE_REGISTRATION_IS_RETRIED', async (rig, patch) => {
    const restore = failBeforeRegistration(rig, patch);
    await arm(rig);
    assert.equal(rig.running(), 0);
    assert.equal(rig.armedLines().length, 0, 'not armed, so no armed line');
    assert.equal(rig.clock.intervals(), 1, 'poll retries');
    await rig.clock.advance(61000);
    assert.equal(rig.counts.starts, 2);
    assert.equal(rig.state.errors.length, 1, 'one error per failed arm, not per retry');
    restore();
    await rig.clock.advance(60000);
    assert.equal(rig.running(), 1);
    assert.equal(rig.armedLines().length, 1);
    await rig.clock.advanceTo('2026-07-01T06:00:05Z');
    assert.equal(rig.counts.starts, 3, 'no arm after the successful one');
    assert.deepEqual(rig.times(), [FIRST]);
  });

  test('T10B_RETRY_AFTER_A_MISSED_0600_RUNS_IT_ONCE', async (rig, patch) => {
    const restore = failBeforeRegistration(rig, patch);
    await arm(rig);
    await rig.clock.advanceTo('2026-07-01T06:10:00Z');
    assert.deepEqual(rig.times(), [], 'nothing armed, nothing run');
    restore();
    await rig.clock.advance(60000);
    assert.equal(rig.times().length, 1, 'the missed check runs from the arm');
    await rig.clock.advanceTo('2026-07-02T06:00:05Z');
    assert.equal(rig.times().length, 2);
    assert.equal(rig.times()[1], SECOND);
  });

  // Real pinned semantics, not a patch: start() runs every due task on the
  // shared timer, so a due sibling that throws makes start() throw although the
  // module's task is already queued. The pass does not re-arm the shared timer.
  test('T10B_START_THROWS_AFTER_REGISTRATION_IS_NOT_ARMED_AGAIN', async (rig) => {
    let thrower;
    rig.db.onRead = async () => {
      if (thrower) return;
      thrower = new rig.cronos.CronosTask([rig.clock.now() + 1])
        .on('run', () => { throw new Error('synthetic sibling failure'); })
        .start();
      rig.clock.set(rig.clock.now() + 5);
    };
    rig.clock.set(ARM_AT);
    await rig.arm();
    assert.equal(rig.running(), 1, 'queued despite the throw');
    assert.equal(rig.armedLines().length, 0, 'a queued task does not confirm a timer wake');
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /synthetic sibling failure/);
    await rig.clock.advance(3 * 60000);
    assert.equal(rig.counts.starts, 1, 'no second arm');
    // Pinned residual: isRunning is true but no wake is scheduled until another
    // task starts on the shared timer.
    await rig.clock.advanceTo('2026-07-01T06:00:05Z');
    assert.deepEqual(rig.times(), []);
    const other = sibling(rig, []);
    await rig.clock.drain(30);
    assert.equal(rig.times().length, 1, 'the next start() on the timer runs it');
    other.stop();
  });

  // T10c. A throw inside the shared timer pass must not take siblings with it.
  async function throwingPass(rig, install) {
    await arm(rig);
    const ran = [];
    const other = sibling(rig, ran);
    await rig.clock.advanceTo('2026-07-01T05:59:59Z');
    const undo = install();
    await rig.clock.advanceTo('2026-07-01T06:00:05Z');
    undo();
    assert.deepEqual(ran, [FIRST], 'the sibling ran');
    assert.equal(rig.running(), 1, 'the task stays armed');
    const next = rig.task().nextRun.getTime();
    assert.ok(Number.isFinite(next), 'the next check must be a valid date');
    await rig.clock.advanceTo(next + 5000);
    assert.equal(rig.times().at(-1), iso(next), 'the following check runs');
    other.stop();
    return next;
  }

  test('T10C_THROW_IN_FIRE', async (rig, patch) => {
    await throwingPass(rig, () => patch(rig.RED.nodes, 'getNode', () => { throw new Error('synthetic fire failure'); }));
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /synthetic fire failure/);
    assert.deepEqual(rig.madeUp(), ['2026-07-01T06:01:30.000Z'], 'the check was not sent, so it is made up');
  });

  test('T10C_THROW_IN_SEND', async (rig, patch) => {
    await throwingPass(rig, () => patch(rig.inject(), 'send', () => { throw new Error('synthetic send failure'); }));
    assert.match(rig.state.errors[0], /synthetic send failure/);
  });

  test('T10C_THROW_IN_ZONE_PARSE', async (rig, patch) => {
    await throwingPass(rig, () => patch(rig.cronos.CronosExpression, 'parse', () => { throw new RangeError('synthetic zone failure'); }));
  });

  test('T10C_THROW_IN_NEXT_DATE', async (rig, patch) => {
    await throwingPass(rig, () => patch(rig.cronos.CronosExpression, 'parse',
      () => ({ nextDate() { throw new Error('synthetic next date failure'); } })));
  });

  test('T10C_THROW_IN_ZONE_CHECK_OF_THE_POLL', async (rig, patch) => {
    await arm(rig);
    rig.zone('Europe/Zurich');
    const undo = patch(Intl, 'DateTimeFormat', function () { throw new RangeError('synthetic zone failure'); });
    await rig.clock.advance(61000);
    undo();
    assert.equal(rig.running(), 1);
    await rig.clock.advanceTo('2026-07-01T06:00:05Z');
    assert.deepEqual(rig.times(), [FIRST]);
  });

  // T10d. Each bad primary candidate: now + 24 h, still armed, siblings run.
  const bad = {
    NULL: () => null,
    INVALID: () => new Date(NaN),
    EQUAL_TO_NOW: (from) => new Date(from.getTime()),
    PAST: (from) => new Date(from.getTime() - 60000),
  };
  for (const [name, value] of Object.entries(bad)) {
    test(`T10D_PRIMARY_${name}`, async (rig, patch) => {
      const next = await throwingPass(rig, () => patch(rig.cronos.CronosExpression, 'parse', () => ({ nextDate: value })));
      assert.equal(next, Date.parse(FIRST) + DAY);
    });
  }

  // T10e. The primary fails and the closed-form fallback is bad too: the timer
  // wakes 3 h late so that fallback is reached, and Math.floor is skewed once to
  // make it non-finite, equal to now, or past.
  const skew = {
    NON_FINITE: () => NaN,
    EQUAL_TO_NOW: (x) => x - 1,
    PAST: () => -2,
  };
  for (const [name, value] of Object.entries(skew)) {
    test(`T10E_FALLBACK_${name}`, async (rig, patch) => {
      await arm(rig);
      const ran = [];
      const other = sibling(rig, ran);
      const floor = Math.floor;
      patch(Math, 'floor', floor);
      const undo = patch(rig.cronos.CronosExpression, 'parse', () => ({
        nextDate() {
          Math.floor = (x) => { Math.floor = floor; return value(x); };
          return null;
        },
      }));
      const late = Date.parse(FIRST) + 3 * HOUR;
      rig.clock.stall(late - rig.clock.now());
      await rig.clock.advanceTo(late);
      undo();
      Math.floor = floor;
      assert.equal(ran.length, 1, 'the sibling ran');
      assert.equal(rig.times().length, 1, 'one check: a due next date would fire again at once');
      assert.equal(rig.running(), 1);
      assert.equal(rig.task().nextRun.getTime(), late + DAY, 'the next fallback is used');
      other.stop();
    });
  }
});
