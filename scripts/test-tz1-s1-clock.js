#!/usr/bin/env node
'use strict';
// #890: the daily check when the gateway clock is corrected. Wall time and
// uptime move separately: rig.clock.set() corrects the clock, stall() is a
// process that was held up. Real Node-RED and pinned cronosjs, see
// scripts/lib/tz1-s1-rig.js.
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s1-clock.js

const assert = require('node:assert/strict');
const { run } = require('./lib/tz1-s1-rig');

const HOUR = 3600000;
const day = (d, hhmm = '06:00') => `2026-07-0${d}T${hhmm}:00.000Z`;

run(__filename, {}, (test) => {
  async function boot(rig, now, { tz = 'UTC', row, firstAt = null, zone = null } = {}) {
    process.env.TZ = tz;
    rig.zone(zone);
    if (row !== undefined) rig.saved(row, firstAt);
    rig.jump(now);
    await rig.arm();
  }
  const to = (rig, s) => rig.clock.advanceTo(s);
  const poll = (rig) => rig.clock.advance(60000);
  const corrections = (rig) => rig.state.logs.filter((l) => l.startsWith('F-TZ-1: gateway clock corrected'));
  const flagged = (rig) => rig.checks().filter((c) => c.flag).map((c) => c.at);
  const step = (rig, ms) => rig.clock.set(rig.clock.now() + ms);
  // Hold the nth settings read for `ms` and call `during` half way through.
  function holdRead(rig, nth, ms, during = () => {}) {
    let reads = 0;
    rig.db.onRead = () => {
      if (++reads !== nth) return undefined;
      return new Promise((resolve) => setTimeout(() => { during(); setTimeout(resolve, ms / 2); }, ms / 2));
    };
  }

  // ── Start with an old clock, corrected a little later ──────────────────────
  for (const [name, start] of [['EPOCH', '1970-01-01T00:00:00Z'], ['OLD_FILE_TIME', '2026-06-10T05:55:00Z']]) {
    for (const minutes of [1, 10]) {
      for (const [corrected, next] of [['05:30', day(1)], ['06:00', day(2)], ['09:30', day(2)]]) {
        test(`CLOCK_${name}_CORRECTED_AT_${minutes}_MIN_TO_${corrected}`, async (rig) => {
          await boot(rig, start);
          await rig.clock.advance(minutes * 60000 - 30000);
          const before = rig.times().length; // old time can pass its own 06:00
          rig.clock.set(day(1, corrected));
          await poll(rig);
          assert.equal(rig.times().length, before, 'the correction runs nothing');
          assert.equal(corrections(rig).length, 1);
          assert.equal(rig.nextRun(), next);
          assert.equal(rig.running(), 1);
          await to(rig, '2026-07-03T06:00:05Z');
          const expected = [day(1), day(2), day(3)].filter((s) => s >= next);
          assert.deepEqual(rig.times().slice(before), expected);
          assert.deepEqual(rig.madeUp(), corrected === '06:00' ? ['2026-07-01T06:30:30.000Z'] : []);
          assert.equal(corrections(rig).length, 1, 'one correction, not one per poll');
          assert.equal(rig.counts.starts, 2);
          assert.equal(rig.db.writes.length, 0);
          assert.deepEqual(rig.state.errors, []);
        });
      }
    }
  }

  // ── Tolerance ──────────────────────────────────────────────────────────────
  for (const sign of [1, -1]) {
    test(`CLOCK_TOLERANCE_IS_5000_MS_${sign > 0 ? 'FORWARD' : 'BACKWARD'}`, async (rig) => {
      await boot(rig, day(1, '01:00'));
      step(rig, sign * 5000);
      await poll(rig);
      assert.equal(corrections(rig).length, 0, '5000 ms is tolerated');
      await poll(rig);
      step(rig, sign); // measured from ownership, not from the last poll
      await poll(rig);
      assert.equal(corrections(rig).length, 1, '5001 ms is a correction');
      step(rig, sign * 5000);
      await poll(rig);
      assert.equal(corrections(rig).length, 1, 'both times were reset');
      await to(rig, '2026-07-01T06:00:05Z');
      assert.equal(rig.times().length, 1);
    });
  }

  // ── While the settings are read ────────────────────────────────────────────
  for (const nth of [1, 2]) {
    test(`CLOCK_CORRECTED_OVER_0600_DURING_READ_${nth}_HAS_NO_LATE_RUN`, async (rig) => {
      holdRead(rig, nth, 4000, () => rig.clock.set(day(1, '09:30')));
      await boot(rig, day(1, '05:50'));
      await rig.clock.advance(4 * 60000);
      assert.deepEqual(rig.times(), []);
      assert.equal(rig.nextRun(), day(2));
      assert.equal(corrections(rig).length, 1);
    });
    test(`CLOCK_CORRECTED_BACK_DURING_READ_${nth}_KEEPS_TODAY`, async (rig) => {
      holdRead(rig, nth, 4000, () => rig.clock.set(day(1, '05:30')));
      await boot(rig, day(1, '09:30'));
      await rig.clock.advance(5000);
      await to(rig, '2026-07-01T06:00:05Z');
      assert.deepEqual(rig.times(), [day(1)]);
      assert.equal(corrections(rig).length, 1);
    });
    test(`CLOCK_CORRECTED_DURING_READ_${nth}_JUST_BEFORE_0600_KEEPS_TODAY`, async (rig) => {
      holdRead(rig, nth, 4000, () => rig.clock.set('2026-07-01T05:59:40Z'));
      await boot(rig, day(1, '01:00'));
      await rig.clock.advance(30000); // 06:00 comes before the first poll
      assert.deepEqual(rig.times(), [day(1)]);
      assert.equal(corrections(rig).length, 1);
    });
    test(`CLOCK_STEADY_SLOW_READ_${nth}_OVER_0600_RUNS_ONCE`, async (rig) => {
      holdRead(rig, nth, 30000);
      await boot(rig, '2026-07-01T05:59:50Z');
      await to(rig, '2026-07-02T06:00:05Z');
      assert.deepEqual(rig.times(), ['2026-07-01T06:00:20.000Z', day(2)]);
      assert.equal(corrections(rig).length, 0);
    });
  }

  // ── At the send, between two polls. Polls run at :30 ───────────────────────
  for (const [name, ms] of [['FORWARD', 10000], ['BACKWARD', -10000]]) {
    test(`CLOCK_CORRECTED_${name}_JUST_BEFORE_THE_SEND`, async (rig) => {
      await boot(rig, '2026-07-01T05:00:30Z');
      const siblingRuns = [];
      const sibling = rig.cronos.scheduleTask('0 6 * * *', () => siblingRuns.push(rig.clock.iso()));
      await to(rig, '2026-07-01T05:59:35Z');
      step(rig, ms);
      let startsInPass = null;
      sibling.on('run', () => { startsInPass = rig.counts.starts; });
      await to(rig, '2026-07-01T06:00:12Z');
      assert.deepEqual(rig.times(), [], 'the check is refused');
      assert.equal(siblingRuns.length, 1, 'other tasks on the shared timer run');
      assert.equal(startsInPass, 1, 'no start() inside the shared timer pass');
      assert.equal(corrections(rig).length, 1, 'found by the send, before the next poll');
      assert.equal(rig.nextRun(), day(2));
      await to(rig, '2026-07-02T06:00:05Z');
      assert.deepEqual(rig.times(), [day(2)]);
      assert.deepEqual(rig.madeUp(), [ms > 0 ? '2026-07-01T06:30:40.000Z' : '2026-07-01T06:30:20.000Z']);
      sibling.stop();
    });
  }

  test('CLOCK_STALLED_PROCESS_STILL_RUNS_LATE', async (rig) => {
    await boot(rig, '2026-07-01T05:00:30Z');
    await to(rig, '2026-07-01T05:59:35Z');
    rig.clock.stall(10 * 60000);
    await rig.clock.advance(1000);
    assert.equal(rig.times().length, 1);
    assert.equal(corrections(rig).length, 0);
  });

  test('CLOCK_OLD_CALLBACK_AFTER_REARMING_DOES_NOTHING', async (rig) => {
    await boot(rig, day(1, '05:00'));
    const old = rig.task();
    step(rig, 10 * 60000);
    await poll(rig);
    const current = rig.task();
    assert.notEqual(current, old);
    assert.equal(old.isRunning, false);
    old._emit('run', Date.parse(day(1)));
    await rig.clock.drain();
    assert.deepEqual(rig.times(), []);
    assert.equal(rig.task(), current);
    await to(rig, '2026-07-01T06:00:05Z');
    assert.deepEqual(rig.times(), [day(1)]);
  });

  test('CLOCK_CORRECTION_IS_SEEN_WHILE_A_POLL_READ_HANGS', async (rig) => {
    await boot(rig, day(1, '01:00'));
    let release;
    rig.db.onRead = () => new Promise((resolve) => { release = resolve; });
    await poll(rig);
    step(rig, 8 * HOUR);
    await poll(rig);
    assert.equal(rig.nextRun(), day(2));
    assert.deepEqual(rig.times(), []);
    release(); // the poll guard outlives this test
    await rig.clock.drain();
  });

  test('CLOCK_FAILED_REARM_IS_RETRIED_BY_THE_POLL', async (rig, patch) => {
    await boot(rig, day(1, '01:00'), { row: 'Europe/Zurich', zone: 'Europe/Zurich' });
    const restore = patch(rig.cronos, 'CronosTask', undefined);
    step(rig, HOUR);
    await rig.clock.advance(3 * 60000);
    assert.equal(rig.running(), 0);
    assert.equal(rig.state.errors.length, 1, 'one error per failed arm');
    restore();
    await poll(rig);
    assert.equal(rig.running(), 1);
    assert.equal(corrections(rig).length, 1);
    assert.equal(rig.nextRun(), day(1, '04:00'));
  });

  // The clock jumps over 06:00 after start() chose its target and before the
  // pass that start() itself runs, so the check is refused inside start().
  test('CLOCK_CORRECTED_INSIDE_START_HAS_NO_LATE_RUN', async (rig, patch) => {
    rig.jump('2026-07-01T05:59:59.999Z');
    const proto = rig.cronos.CronosTask.prototype;
    const update = proto._updateTimestamp;
    let target = null;
    patch(proto, '_updateTimestamp', function () {
      update.call(this);
      if (target || !rig.isOwn(this)) return;
      target = this.nextRun.toISOString();
      step(rig, 10000);
    });
    await rig.arm();
    await rig.clock.advance(100);
    assert.equal(target, day(1), 'the clock was corrected inside start()');
    assert.deepEqual(rig.times(), []);
    assert.equal(corrections(rig).length, 1);
    assert.equal(rig.running(), 1);
    assert.equal(rig.nextRun(), day(2));
    await to(rig, '2026-07-02T06:00:05Z');
    assert.deepEqual(rig.times(), [day(2)]);
    assert.deepEqual(rig.madeUp(), ['2026-07-01T06:30:09.999Z']);
    assert.deepEqual(rig.state.errors, []);
  });

  for (const held of [false, true]) {
    test(`CLOCK_FAILED_REARM_RUNS_ON_TIME_WITH_${held ? 'A_HELD' : 'NO_HELD'}_POLL_READ`, async (rig, patch) => {
      await boot(rig, day(1, '05:55'));
      const old = rig.task();
      let release = null;
      let zoneReads = 0;
      rig.db.onRead = () => {
        zoneReads++;
        return held && !release ? new Promise((resolve) => { release = resolve; }) : undefined;
      };
      try {
        await poll(rig);
        assert.equal(Boolean(release), held);
        const proto = rig.cronos.CronosTask.prototype;
        const start = proto.start;
        let attempts = 0;
        const restore = patch(proto, 'start', function () {
          if (!rig.isOwn(this)) return start.call(this);
          attempts++;
          throw new Error('synthetic start failure before registration');
        });
        rig.clock.set('2026-07-01T05:56:10Z');
        const reads = zoneReads;
        const attemptsAfterPoll = [];
        for (let i = 0; i < 2; i++) { await poll(rig); attemptsAfterPoll.push(attempts); }
        const readsWhileFailing = zoneReads - reads;
        assert.equal(old.isRunning, false);
        assert.equal(rig.running(), 0);
        restore();
        await poll(rig); // 05:59:10
        await to(rig, '2026-07-01T06:00:05Z');
        assert.deepEqual(rig.times(), [day(1)], 'on time, once, with the read still held');
        assert.deepEqual(attemptsAfterPoll, [1, 2], 'one attempt per poll');
        assert.equal(readsWhileFailing, 0, 'a retry reads no settings');
        assert.equal(corrections(rig).length, 1);
        assert.equal(rig.state.errors.length, 1, 'one error per failed arm');
      } finally {
        if (release) release(); // the poll guard outlives this test
        await rig.clock.drain();
      }
      await rig.clock.advance(3 * 60000);
      assert.deepEqual(rig.times(), [day(1)], 'nothing is made up after the release');
      assert.equal(rig.running(), 1);
    });
  }

  test('CLOCK_FAILED_REARM_IS_NOT_RETRIED_FOR_A_REPLACED_INJECT', async (rig, patch) => {
    await boot(rig, day(1, '01:00'));
    const restore = patch(rig.cronos, 'CronosTask', undefined);
    step(rig, HOUR);
    await poll(rig);
    assert.equal(rig.running(), 0);
    restore();
    const getNode = rig.RED.nodes.getNode;
    const inject = rig.inject();
    const back = patch(rig.RED.nodes, 'getNode', (id) => (id === inject.id ? {} : getNode(id)));
    const starts = rig.counts.starts;
    await poll(rig);
    back();
    await poll(rig);
    assert.equal(rig.counts.starts, starts);
    assert.equal(rig.running(), 0);
    assert.equal(rig.clock.intervals(), 0, 'the poll has ended');
  });

  test('CLOCK_SMALL_STEPS_ADD_UP_ACROSS_POLLS', async (rig) => {
    await boot(rig, '2026-07-01T05:00:30Z');
    step(rig, 3000);
    await poll(rig);
    assert.equal(corrections(rig).length, 0);
    await to(rig, '2026-07-01T05:59:40Z');
    step(rig, 3000);
    await to(rig, '2026-07-01T06:00:12Z');
    assert.deepEqual(rig.times(), [], 'the sum passed 5 s in the last minute, so this day is skipped');
    assert.equal(corrections(rig).length, 1);
    assert.equal(rig.nextRun(), day(2));
  });

  // ── The make-up check until 08:00 ──────────────────────────────────────────
  // The next poll, up to a minute later, finds a correction; from there it is 30 minutes.
  // [name, clock at the start, clock at the correction, corrected to, made up, no opening since]
  const yesterday = '2026-06-30T09:00:00.000Z';
  for (const [name, start, wrong, right, madeUp, since] of [
    ['POWER_BACK_0540_ONE_HOUR_BEHIND_CORRECTED_0610', '04:40', '05:10', '06:10', '2026-07-01T06:41:00.000Z', yesterday],
    ['POWER_BACK_AFTER_THREE_DAYS_CORRECTED_0610', '2026-06-28T04:40:00Z', '2026-06-28T05:10:00Z', '06:10', '2026-07-01T06:41:00.000Z', '2026-06-28T05:00:00.000Z'],
    ['CORRECTED_0728', '05:40', '05:50', '07:28', '2026-07-01T07:59:00.000Z', yesterday],
    ['CORRECTED_0729_IS_TOO_LATE', '05:40', '05:50', '07:29', null],
    ['CORRECTED_0740_IS_TOO_LATE', '03:40', '05:40', '07:40', null],
    ['CORRECTED_BACK_TO_0610', '08:00', '08:10', '06:10', '2026-07-01T06:41:00.000Z', yesterday],
    ['POWER_BACK_0630', '06:30', null, null, '2026-07-01T07:00:00.000Z', yesterday],
    ['RESTART_0730_IS_TOO_LATE', '07:30', null, null, null],
  ]) {
    test(`MAKE_UP_${name}`, async (rig) => {
      const clock = (time) => (time.length > 5 ? time : day(1, time));
      await boot(rig, clock(start));
      if (wrong) {
        await to(rig, clock(wrong));
        rig.clock.set(day(1, right));
      }
      await to(rig, '2026-07-02T06:00:05Z');
      assert.deepEqual(rig.madeUp(), madeUp ? [madeUp] : []);
      assert.deepEqual(rig.state.checks.filter((c) => c.since).map((c) => c.since), madeUp ? [since] : []);
      assert.equal(rig.state.logs.filter((l) => l.includes('is made up now')).length, madeUp ? 1 : 0);
      assert.deepEqual(rig.times(), [day(2)]);
      assert.deepEqual(rig.state.errors, []);
    });
  }

  test('MAKE_UP_WAITS_FOR_30_MINUTES_WITHOUT_A_CORRECTION', async (rig) => {
    await boot(rig, day(1, '05:50'));
    rig.clock.set(day(1, '06:05'));
    await rig.clock.advance(20 * 60000);
    step(rig, 60000);
    await to(rig, day(1, '12:00'));
    assert.deepEqual(rig.madeUp(), ['2026-07-01T06:57:00.000Z']);
  });

  test('MAKE_UP_NOT_AFTER_A_CHECK_IN_THE_MINUTE_OF_A_POLL', async (rig) => {
    await boot(rig, day(1, '05:00'));
    await to(rig, '2026-07-03T12:00:00Z');
    assert.deepEqual(rig.times(), [day(1), day(2), day(3)]);
    assert.deepEqual(rig.madeUp(), []);
  });

  // ── Zone edits ─────────────────────────────────────────────────────────────
  test('CLOCK_PENDING_ZONE_EDIT_WAITS_FOR_THE_NEXT_CHECK_THAT_RUNS', async (rig) => {
    await boot(rig, day(1, '01:00'), { zone: 'Europe/Zurich' });
    rig.clock.set(day(1, '09:30'));
    await poll(rig);
    assert.equal(rig.nextRun(), day(2), 'still the old zone');
    assert.equal(rig.db.writes.length, 0);
    await to(rig, '2026-07-04T04:00:05Z');
    assert.deepEqual(rig.times(), [day(2), day(3, '04:00'), day(4, '04:00')]);
    assert.deepEqual(flagged(rig), [day(3, '04:00')]);
  });

  test('CLOCK_REFUSED_SEND_DOES_NOT_ADOPT_A_PENDING_ZONE', async (rig) => {
    await boot(rig, '2026-07-01T05:00:30Z', { zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T05:59:35Z');
    step(rig, 10000);
    await to(rig, '2026-07-01T06:00:12Z');
    assert.equal(rig.nextRun(), day(2));
    assert.equal(rig.db.writes.length, 0);
  });

  const kolkata = { row: 'Asia/Kolkata', firstAt: day(1, '00:30'), zone: 'Asia/Kolkata' };
  for (const [name, correct] of [
    ['AT_A_POLL', async (rig) => {
      await boot(rig, day(1, '00:00'), kolkata);
      rig.clock.set(day(1, '02:00'));
      await poll(rig);
    }],
    ['AT_THE_SEND', async (rig) => {
      await boot(rig, '2026-06-30T23:50:30Z', kolkata);
      await to(rig, '2026-07-01T00:29:35Z');
      step(rig, 10000);
      await to(rig, '2026-07-01T00:30:12Z');
    }],
    ['WHILE_ARMING', async (rig) => {
      holdRead(rig, 2, 4000, () => rig.clock.set(day(1, '02:00')));
      await boot(rig, day(1, '00:00'), kolkata);
      await rig.clock.advance(8000);
    }],
  ]) {
    test(`CLOCK_SKIPPED_FIRST_CHECK_PASSES_ITS_FLAG_ON_${name}`, async (rig) => {
      await correct(rig);
      assert.deepEqual(rig.times(), []);
      assert.deepEqual(rig.db.tick(), { v: 1, zone: 'Asia/Kolkata', firstAt: day(2, '00:30') });
      await to(rig, '2026-07-03T00:30:05Z');
      assert.deepEqual(rig.times(), [day(2, '00:30'), day(3, '00:30')]);
      assert.deepEqual(flagged(rig), [day(2, '00:30')]);
      assert.deepEqual(rig.madeUp(), name === 'AT_THE_SEND' ? ['2026-07-01T01:00:40.000Z'] : []);
    });
  }

  test('CLOCK_BACK_OVER_A_FIRST_CHECK_THAT_RAN_REPEATS_IT_UNFLAGGED', async (rig) => {
    await boot(rig, day(1, '00:00'), kolkata);
    await to(rig, '2026-07-01T01:00:00Z');
    rig.clock.set(day(1, '00:10'));
    await to(rig, '2026-07-01T00:30:05Z');
    // The decision's same-day guard, not the 12-hour rule, then holds the valve.
    assert.deepEqual(rig.times(), [day(1, '00:30'), day(1, '00:30')]);
    assert.deepEqual(flagged(rig), [day(1, '00:30')]);
  });

  for (const [name, zone, from, corrected, next] of [
    ['KAMPALA_KEEPS_TODAY', 'Africa/Kampala', day(1, '09:00'), day(2, '02:30'), day(2, '03:00')],
    ['KAMPALA_WAITS', 'Africa/Kampala', day(1, '02:00'), day(2, '03:00'), day(3, '03:00')],
    ['ZURICH_OVER_SPRING', 'Europe/Zurich', '2026-03-27T12:00:00Z', '2026-03-28T23:30:00Z', '2026-03-29T04:00:00.000Z'],
    ['ZURICH_OVER_AUTUMN', 'Europe/Zurich', '2026-10-23T12:00:00Z', '2026-10-24T23:30:00Z', '2026-10-25T05:00:00.000Z'],
    ['ZURICH_BACK_OVER_AUTUMN', 'Europe/Zurich', '2026-10-26T12:00:00Z', '2026-10-24T01:00:00Z', '2026-10-24T04:00:00.000Z'],
  ]) {
    test(`CLOCK_CORRECTED_IN_${name}`, async (rig) => {
      await boot(rig, from, { row: zone, zone });
      rig.clock.set(corrected);
      await poll(rig);
      assert.equal(rig.nextRun(), next);
      assert.deepEqual(rig.times(), []);
      await to(rig, Date.parse(next) + 5000);
      assert.deepEqual(rig.times(), [next]);
      assert.deepEqual(flagged(rig), []);
      assert.deepEqual(rig.madeUp(), name === 'KAMPALA_WAITS' ? ['2026-07-02T03:31:00.000Z'] : []);
    });
  }
});
