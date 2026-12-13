#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1: the change-over and the stored row. T1, T4 (instants and the
// flag), T5, T8 (boot table and traces a-f), T9 and the T10f flag.
//
// "main" is a shipped crontab inject in the same runtime. It is main's
// behaviour in the process zone. The 12-hour decision at each instant is S2.
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s1-changeover.js

const assert = require('node:assert/strict');
const { run, MAIN_ID } = require('./lib/tz1-s1-rig');
const { rows, reverted, stale } = require('./lib/tz1-t4-rows');

const HOUR = 3600000;
const at = (s) => `2026-${s}:00.000Z`;
const hours = (a, b) => (Date.parse(b) - Date.parse(a)) / HOUR;

run(__filename, { siblings: true, main: true }, (test) => {
  // Boot the module at `now`. `row` is the stored daily_irrigation_tick zone
  // (undefined: no row); `zone` is the saved gateway_timezone (null: none).
  async function boot(rig, { now, tz = 'UTC', row, firstAt, zone = null }) {
    process.env.TZ = tz;
    rig.zone(zone);
    if (row !== undefined) rig.saved(row, firstAt || null);
    rig.jump(now);
    await rig.arm();
  }
  // Power off or restart: nothing due between `off` and `on` runs.
  async function outage(rig, off, on) {
    await rig.clock.advanceTo(off);
    await rig.disarm();
    rig.jump(on);
    await rig.arm();
  }
  const to = (rig, s) => rig.clock.advanceTo(s);
  const flagged = (rig) => rig.checks().filter((c) => c.flag).map((c) => c.at);
  const main = (rig) => rig.times(MAIN_ID);

  // ── T1: no saved zone behaves as main ──────────────────────────────────────
  test('T1_NO_ZONE_SAME_CHECKS_AS_MAIN_ACROSS_A_CLOCK_CHANGE', async (rig) => {
    await boot(rig, { now: '2026-10-23T00:00:00Z', tz: 'Europe/Zurich' });
    await to(rig, '2026-10-28T12:00:00Z');
    assert.equal(main(rig).length, 6);
    assert.deepEqual(rig.times(), main(rig));
    assert.deepEqual(flagged(rig), []);
    assert.equal(rig.db.writes.length, 0);
  });

  test('T1_NO_ZONE_SAME_CHECKS_AS_MAIN_OVER_CLOCK_STEPS', async (rig) => {
    await boot(rig, { now: '2026-07-01T00:00:00Z' });
    await to(rig, '2026-07-01T05:00:00Z');
    rig.clock.set('2026-07-01T07:00:00Z'); // forward over 06:00
    await to(rig, '2026-07-01T07:05:00Z');
    rig.clock.set('2026-07-01T05:30:00Z'); // and back over it
    await to(rig, '2026-07-03T12:00:00Z');
    assert.deepEqual(rig.times(), main(rig));
    assert.ok(main(rig).length >= 3);
  });

  test('T1_SLOW_BOOT_READ_OVER_0600_RUNS_ONCE', async (rig) => {
    let held = false;
    rig.db.onRead = () => {
      if (held) return undefined;
      held = true;
      return new Promise((resolve) => setTimeout(resolve, 30000));
    };
    await boot(rig, { now: '2026-07-01T05:59:50Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T06:00:21Z');
    assert.ok(rig.armedLines()[0].endsWith(rig.nextRun()));
    assert.equal(rig.nextRun(), at('07-02T06:00'), 'late send does not advance a pending edit');
    assert.deepEqual(rig.state.errors, []);
    await to(rig, '2026-07-02T06:00:05Z');
    assert.deepEqual(main(rig), [at('07-01T06:00'), at('07-02T06:00')]);
    assert.deepEqual(rig.times(), ['2026-07-01T06:00:20.000Z', at('07-02T06:00')]);
  });

  // Cross 06:00 after the task picks its date, either before the synchronous
  // due pass in start() or while the already queued timer awaits its turn.
  for (const [phase, method] of [['DATE_SELECTION', '_updateTimestamp'], ['START', 'start']]) {
    test('T1_ARM_CROSSES_0600_AFTER_' + phase, async (rig, patch) => {
      const proto = rig.cronos.CronosTask.prototype;
      const original = proto[method];
      const due = at('07-01T06:00');
      patch(proto, method, function () {
        const result = original.call(this);
        if (rig.isOwn(this) && this.nextRun?.toISOString() === due) rig.clock.set(due);
        return result;
      });
      await boot(rig, { now: '2026-07-01T05:59:59.999Z' });
      await rig.clock.advance(5);
      assert.deepEqual(rig.times(), [due]);
      assert.equal(rig.nextRun(), at('07-02T06:00'));
    });
  }

  test('T1_CLOCK_STEPS_OVER_B_AND_BACK', async (rig) => {
    await boot(rig, { now: '2026-07-01T05:00:00Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-02T03:00:00Z');
    rig.clock.set('2026-07-02T05:00:00Z'); // forward over B (04:00Z)
    await to(rig, '2026-07-02T05:02:00Z');
    assert.equal(rig.times().length, 2, 'B runs once, late');
    rig.clock.set('2026-07-02T03:30:00Z'); // back before B
    await to(rig, '2026-07-03T04:00:05Z');
    assert.equal(rig.times().length, 3, 'B does not repeat');
    assert.equal(rig.times()[2], at('07-03T04:00'));
    assert.deepEqual(flagged(rig), [rig.times()[1]], 'the late B keeps the flag');
  });

  // ── T4: section 3 rows ─────────────────────────────────────────────────────
  // The instants are shared with the S2 decision test.
  for (const [name, from, zone, A, B, N] of rows) {
    test(`T4_${name}`, async (rig) => {
      await boot(rig, { now: Date.parse(A) - HOUR, row: from === null ? undefined : from, zone });
      await to(rig, Date.parse(N) + 5000);
      assert.deepEqual(rig.times(), [A, B, N]);
      assert.deepEqual(flagged(rig), [B], 'only B carries the flag');
      assert.ok(hours(A, B) <= 30 && hours(B, N) <= 30);
      assert.deepEqual(rig.db.tick(), { v: 1, zone, firstAt: B });
    });
  }

  test('T4_SECOND_EDIT_BETWEEN_A_AND_B_IS_TAKEN_AT_B', async (rig) => {
    await boot(rig, { now: '2026-07-01T05:00:00Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T12:00:00Z');
    rig.zone('Africa/Kampala');
    await to(rig, '2026-07-03T03:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T04:00'), at('07-03T03:00')]);
    assert.deepEqual(flagged(rig), [at('07-02T04:00'), at('07-03T03:00')]);
  });

  test('T6_EDIT_REVERTED_BETWEEN_A_AND_B_FLAGS_B_AND_THE_CHECK_BACK', async (rig) => {
    const [A, B, C, D] = reverted;
    await boot(rig, { now: '2026-07-01T05:00:00Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T12:00:00Z');
    rig.zone(null);
    await to(rig, Date.parse(D) + 5000);
    assert.deepEqual(rig.times(), [A, B, C, D]);
    assert.deepEqual(flagged(rig), [B, C]);
  });

  test('T4_READ_ERROR_OR_REJECTED_ZONE_KEEPS_THE_ZONE_IN_USE', async (rig) => {
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Europe/Zurich', zone: 'Europe/Zurich' });
    rig.zone('Not/AZone');
    await to(rig, '2026-07-01T12:00:00Z');
    rig.db.failRead = (key) => key === 'gateway_timezone';
    await to(rig, '2026-07-03T12:00:00Z');
    assert.deepEqual(rig.times(), [at('07-01T04:00'), at('07-02T04:00'), at('07-03T04:00')]);
    assert.equal(rig.db.writes.length, 0);
  });

  // ── Stored row ─────────────────────────────────────────────────────────────
  test('ROW_IS_WRITTEN_AT_A_NOT_AT_THE_NEXT_POLL', async (rig) => {
    // Booting 30 s off the minute keeps every poll tick away from A.
    await boot(rig, { now: '2026-07-01T05:00:30Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T06:00:00Z');
    assert.deepEqual(rig.db.tick(), { v: 1, zone: 'Europe/Zurich', firstAt: at('07-02T04:00') });
  });

  test('ROW_WRITE_FAILURE_IS_RETRIED_AND_B_STILL_RUNS', async (rig) => {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-07-01T05:00:00Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T07:00:00Z');
    assert.equal(rig.db.tick(), null);
    rig.db.failWrite = null;
    await to(rig, '2026-07-01T07:02:00Z');
    assert.deepEqual(rig.db.tick(), { v: 1, zone: 'Europe/Zurich', firstAt: at('07-02T04:00') });
    await to(rig, '2026-07-02T04:00:05Z');
    assert.deepEqual(flagged(rig), [at('07-02T04:00')]);
  });

  test('ROW_HAS_ONE_WRITE_AT_A_TIME', async (rig) => {
    let release;
    rig.db.onWrite = () => new Promise((resolve) => { release = resolve; });
    await boot(rig, { now: '2026-07-01T05:00:30Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T06:10:00Z');
    assert.equal(rig.db.writes.length, 1);
    release();
    await rig.clock.drain();
  });

  // ── T5: a change-over never re-enters the pass ─────────────────────────────
  test('T5_SIBLINGS_UNMOVED_AND_NO_REENTRY', async (rig, patch) => {
    await boot(rig, { now: '2026-07-01T00:00:00Z', zone: 'Europe/Zurich' });
    let refreshes = 0;
    patch(rig.cronos, 'refreshSchedulerTimer', () => { refreshes++; });
    await to(rig, '2026-07-03T12:00:00Z');
    assert.equal(rig.counts.starts, 1, 'only the arm calls start()');
    assert.equal(refreshes, 0);
    const siblings = {};
    for (const c of rig.state.checks) {
      if (c.source === 'migrated' || c.source === MAIN_ID) continue;
      (siblings[c.source] = siblings[c.source] || []).push(c.at);
    }
    const lists = Object.values(siblings).map((l) => l.join(' ')).sort();
    const daily = (hhmm) => ['07-01', '07-02', '07-03'].map((d) => at(`${d}T${hhmm}`)).join(' ');
    assert.deepEqual(lists, [daily('02:00'), daily('02:00'), daily('02:10'), daily('08:00')]);
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T04:00'), at('07-03T04:00')]);
  });

  // ── T8: boot table ─────────────────────────────────────────────────────────
  test('T8_EVERY_ZONE_ARMS_AT_ITS_OWN_0600', async (rig) => {
    const zones = [...Intl.supportedValuesOf('timeZone'), 'Asia/Kathmandu', 'UTC', 'CET', 'Etc/GMT+12', 'Etc/GMT-14'];
    assert.ok(zones.length > 400);
    const wrong = [];
    for (const now of ['2026-07-01T00:00:00Z', '2026-10-24T12:00:00Z']) {
      for (const zone of zones) {
        await rig.disarm();
        rig.tasks.length = 0;
        await boot(rig, { now, row: zone, zone });
        const next = rig.task() && rig.task().nextRun;
        // Both today and tomorrow can be within 26 hours of the start.
        if (zone === 'Asia/Kathmandu' && now === '2026-07-01T00:00:00Z') {
          assert.equal(next?.toISOString(), at('07-01T00:15'));
        }
        const local = next && new Intl.DateTimeFormat('en-GB', { timeZone: zone, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(next);
        const ahead = next ? (next.getTime() - Date.parse(now)) / HOUR : NaN;
        if (local !== '06:00' || !(ahead > 0 && ahead <= 26)) wrong.push(`${zone} at ${now}: ${local} in ${ahead} h`);
      }
    }
    assert.deepEqual(wrong, []);
    assert.deepEqual(rig.state.errors, []);
  });

  test('T8_ZONE_REJECTED_IN_ROW_AND_SETTING_ARMS_IN_PROCESS_ZONE', async (rig) => {
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Not/AZone', zone: 'Not/AZone' });
    assert.equal(rig.armedLines().length, 1);
    await to(rig, '2026-07-02T06:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T06:00')]);
  });

  test('T8_ROW_UNREADABLE_FOR_60S_ARMS_IN_PROCESS_ZONE_AND_KEEPS_READING', async (rig) => {
    rig.db.failRead = () => true;
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Europe/Zurich', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T00:00:55Z');
    assert.equal(rig.armedLines().length, 0, 'still retrying within the arm');
    await to(rig, '2026-07-01T00:01:05Z');
    assert.equal(rig.armedLines().length, 1);
    assert.equal(rig.nextRun(), at('07-01T06:00'));
    assert.equal(rig.state.errors.length, 1);
    rig.db.failRead = null;
    await to(rig, '2026-07-02T04:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T04:00')], 'normal change-over once readable');
  });

  test('T8_ROW_READABLE_WITHIN_60S_ARMS_IN_ITS_ZONE', async (rig) => {
    const readableAt = Date.parse('2026-07-01T00:00:20Z');
    rig.db.failRead = () => Date.now() < readableAt;
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Europe/Zurich', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-01T00:00:30Z');
    assert.equal(rig.armedLines().length, 1);
    assert.equal(rig.nextRun(), at('07-01T04:00'));
    assert.equal(rig.state.errors.length, 1);
  });

  test('T8_CLOSE_DURING_THE_READ_RETRY_STARTS_NOTHING', async (rig) => {
    rig.db.failRead = () => true;
    await boot(rig, { now: '2026-07-01T00:00:00Z' });
    await to(rig, '2026-07-01T00:00:10Z');
    await rig.disarm();
    await to(rig, '2026-07-01T00:05:00Z');
    assert.equal(rig.counts.starts, 0);
    assert.equal(rig.clock.intervals(), 0);
  });

  test('T8_PENDING_EDIT_BOOT_BEFORE_A_KEEPS_THE_OLD_ZONE', async (rig) => {
    await boot(rig, { now: '2026-07-01T04:30:00Z', row: 'UTC', zone: 'Africa/Kampala' });
    await to(rig, '2026-07-02T03:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T03:00')]);
  });

  test('T8_PENDING_EDIT_BOOT_SECONDS_BEFORE_A_CHANGES_OVER_AT_A', async (rig) => {
    await boot(rig, { now: '2026-07-01T05:59:30Z', zone: 'Europe/Zurich' });
    await to(rig, '2026-07-02T04:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T06:00'), at('07-02T04:00')]);
  });

  test('T8_RESTART_BETWEEN_A_AND_B_WITH_THE_ROW_STORED_FLAGS_B', async (rig) => {
    await boot(rig, { now: '2026-06-30T22:00:00Z', row: 'Asia/Bangkok', zone: 'Asia/Kolkata' });
    await outage(rig, '2026-06-30T23:30:00Z', '2026-07-01T00:00:00Z');
    await to(rig, '2026-07-02T00:30:05Z');
    assert.deepEqual(rig.times(), [at('06-30T23:00'), at('07-01T00:30'), at('07-02T00:30')]);
    assert.deepEqual(flagged(rig), [at('07-01T00:30')]);
  });

  test('T8_RESTART_BETWEEN_A_AND_B_WITH_THE_ROW_LOST_CHANGES_OVER_A_DAY_LATER', async (rig) => {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-06-30T22:00:00Z', row: 'Asia/Bangkok', zone: 'Asia/Kolkata' });
    await outage(rig, '2026-06-30T23:30:00Z', '2026-07-01T00:00:00Z');
    await to(rig, '2026-07-02T00:30:05Z');
    assert.deepEqual(rig.times(), [at('06-30T23:00'), at('07-01T23:00'), at('07-02T00:30')]);
    assert.deepEqual(flagged(rig), [at('07-02T00:30')]);
  });

  test('T8_BOOT_READ_OVER_B_KEEPS_THE_FLAG_ON_THE_LATE_RUN', async (rig) => {
    let held = false;
    rig.db.onRead = () => {
      if (held) return undefined;
      held = true;
      return new Promise((resolve) => setTimeout(resolve, 30000));
    };
    await boot(rig, { now: '2026-07-01T00:29:50Z', row: 'Asia/Kolkata', firstAt: at('07-01T00:30'), zone: 'Asia/Kolkata' });
    await to(rig, '2026-07-02T00:30:05Z');
    assert.deepEqual(rig.times(), ['2026-07-01T00:30:20.000Z', at('07-02T00:30')]);
    assert.deepEqual(flagged(rig), ['2026-07-01T00:30:20.000Z']);
  });

  // Stale row after B: B ran, the row was never stored, restart before C.
  function assertChecks(rig, checks) {
    assert.deepEqual(rig.times(), checks.map(([when]) => when));
    assert.deepEqual(flagged(rig), checks.filter(([, flag]) => flag).map(([when]) => when));
  }
  const { sameLogicalWindow } = require(process.env.OSI_TZ1_SCHEDULER_DIR ||
    `../conf/${process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712'}/files/usr/share/node-red/osi-daily-scheduler`);

  test('T8_STALE_ROW_SAME_UTC_DATE_C_IS_DEBOUNCED', async (rig) => {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-07-01T05:00:00Z', zone: 'Europe/Zurich' });
    await outage(rig, '2026-07-02T04:30:00Z', '2026-07-02T05:00:00Z');
    await to(rig, '2026-07-03T04:00:05Z');
    assertChecks(rig, stale.SAME_UTC_DATE); // C is unflagged and changes over again
    assert.equal(sameLogicalWindow(Date.parse(at('07-02T06:00')), at('07-02T04:00')), true);
  });

  test('T8_STALE_ROW_OTHER_UTC_DATE_ONE_EXTRA_CHECK', async (rig) => {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Asia/Kolkata', zone: 'Asia/Bangkok' });
    await outage(rig, '2026-07-01T23:10:00Z', '2026-07-01T23:30:00Z');
    await to(rig, '2026-07-02T23:00:05Z');
    assertChecks(rig, stale.OTHER_UTC_DATE);
    assert.equal(sameLogicalWindow(Date.parse(at('07-02T00:30')), at('07-01T23:00')), false);
  });

  test('T8_STORED_ROW_C_DOES_NOT_RUN', async (rig) => {
    await boot(rig, { now: '2026-07-01T00:00:00Z', row: 'Asia/Kolkata', zone: 'Asia/Bangkok' });
    await outage(rig, '2026-07-01T23:10:00Z', '2026-07-01T23:30:00Z');
    await to(rig, '2026-07-02T23:00:05Z');
    assert.deepEqual(rig.times(), [at('07-01T00:30'), at('07-01T23:00'), at('07-02T23:00')]);
  });

  // ── T8: named traces ───────────────────────────────────────────────────────
  test('T8_TRACE_A_OFF_ACROSS_B_AND_C_MAIN_TOO', async (rig) => {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-10-23T03:00:00Z', tz: 'Antarctica/Troll', row: 'Antarctica/Troll', zone: 'UTC' });
    await outage(rig, '2026-10-23T04:30:00Z', '2026-10-24T04:30:00Z');
    await to(rig, '2026-10-25T06:00:05Z');
    assertChecks(rig, stale.TRACE_A);
    assert.deepEqual(main(rig), rig.times());
    assert.equal(hours(...rig.times()), 50);
  });

  async function traceB(rig, until) {
    await boot(rig, { now: '2026-10-31T10:00:00Z', tz: 'America/Panama', row: 'America/Panama', zone: 'America/Chicago' });
    await outage(rig, '2026-11-01T11:30:00Z', '2026-11-01T11:31:00Z');
    await to(rig, until);
  }
  test('T8_TRACE_B_ONLINE_AT_C_STALE_ROW', async (rig) => {
    rig.db.failWrite = () => true;
    await traceB(rig, '2026-11-02T11:00:05Z'); // D; it then changes over again
    assertChecks(rig, stale.TRACE_B);
    assert.deepEqual(main(rig), [at('10-31T11:00'), at('11-01T11:00'), at('11-02T11:00')]);
    assert.equal(hours(...rig.times()), 48);
  });
  test('T8_TRACE_B_CONTROL_STORED_ROW_RUNS_B', async (rig) => {
    await traceB(rig, '2026-11-02T12:00:05Z');
    assert.deepEqual(rig.times(), [at('10-31T11:00'), at('11-01T12:00'), at('11-02T12:00')]);
  });

  async function traceC(rig, tz) {
    rig.db.failWrite = () => true;
    await boot(rig, { now: '2026-07-02T03:00:00Z', tz, row: 'Europe/Zurich', zone: 'Africa/Kampala' });
    await outage(rig, '2026-07-03T02:30:00Z', '2026-07-03T05:00:00Z');
    await to(rig, '2026-07-04T06:00:05Z');
    assertChecks(rig, stale.TRACE_C);
  }
  test('T8_TRACE_C_PROCESS_ZONE_UTC_MAIN_FIRES_P', async (rig) => {
    await traceC(rig, 'UTC');
    assert.deepEqual(main(rig), [at('07-02T06:00'), at('07-03T06:00'), at('07-04T06:00')]);
  });
  test('T8_TRACE_C_CONTROL_PROCESS_ZONE_ZURICH_MAIN_MISSES_TOO', async (rig) => {
    await traceC(rig, 'Europe/Zurich');
    assert.deepEqual(main(rig), rig.times());
  });

  // Traces d, e and f: the row is stored and the gateway is off across B.
  // [name, old, new, boot, off, on, A, next check, B, hours from A, hours from B]
  const offAcrossB = [
    ['D_BRAZZAVILLE_TROLL_N_REACHED', 'Africa/Brazzaville', 'Antarctica/Troll', '2026-10-23T04:00:00Z',
      '2026-10-24T03:30:00Z', '2026-10-24T04:30:00Z', at('10-23T05:00'), at('10-25T06:00'), at('10-24T04:00'), 49, 26],
    ['E_ADAK_MARQUESAS_OFF_ACROSS_N', 'America/Adak', 'Pacific/Marquesas', '2026-10-31T14:00:00Z',
      '2026-10-31T15:05:00Z', '2026-11-01T15:45:00Z', at('10-31T15:00'), at('11-02T15:30'), at('10-31T15:30'), 48.5, 48],
    ['F_ZURICH_SUMMER', null, 'Europe/Zurich', '2026-07-01T05:00:00Z',
      '2026-07-02T03:30:00Z', '2026-07-02T04:30:00Z', at('07-01T06:00'), at('07-03T04:00'), at('07-02T04:00'), 46, 24],
    ['F_CET_WINTER', null, 'CET', '2026-12-01T05:00:00Z',
      '2026-12-02T04:30:00Z', '2026-12-02T05:30:00Z', at('12-01T06:00'), at('12-03T05:00'), at('12-02T05:00'), 47, 24],
    ['F_KAMPALA', null, 'Africa/Kampala', '2026-07-01T05:00:00Z',
      '2026-07-02T02:30:00Z', '2026-07-02T03:30:00Z', at('07-01T06:00'), at('07-03T03:00'), at('07-02T03:00'), 45, 24],
  ];
  for (const [name, from, zone, start, off, on, A, next, B, fromA, fromB] of offAcrossB) {
    test(`T8_TRACE_${name}`, async (rig) => {
      await boot(rig, { now: start, row: from === null ? undefined : from, zone });
      await outage(rig, off, on);
      assert.deepEqual(rig.db.tick(), { v: 1, zone, firstAt: B }, 'the row was stored');
      await to(rig, Date.parse(next) + 5000);
      assert.deepEqual(rig.times(), [A, next]);
      assert.equal(hours(A, next), fromA);
      assert.equal(hours(B, next), fromB);
    });
  }

  // ── T9: upgrade, rollback, re-upgrade ──────────────────────────────────────
  // The old build is main's crontab inject; the module is disarmed while it runs.
  async function upgradeThenRollback(rig) {
    await boot(rig, { now: '2026-07-01T08:00:00Z', zone: 'Africa/Kampala' });
    await to(rig, '2026-07-03T12:00:00Z');
    assert.deepEqual(rig.times(), [at('07-02T06:00'), at('07-03T03:00')], 'upgrade with no row');
    await rig.disarm();
    await to(rig, '2026-07-04T12:00:00Z');
    assert.equal(main(rig).at(-1), at('07-04T06:00'));
    assert.equal(hours(at('07-03T03:00'), main(rig).at(-1)), 27, 'rollback gap');
    assert.deepEqual(rig.db.tick(), { v: 1, zone: 'Africa/Kampala', firstAt: at('07-03T03:00') }, 'the row stays');
  }

  test('T9_UPGRADE_ROLLBACK_REUPGRADE_OUTSIDE_THE_WINDOW', async (rig) => {
    await upgradeThenRollback(rig);
    await rig.arm();
    assert.equal(rig.nextRun(), at('07-05T03:00'));
    assert.ok(hours(at('07-04T06:00'), rig.nextRun()) <= 24);
    await to(rig, '2026-07-05T03:00:05Z');
    assert.deepEqual(flagged(rig), [at('07-03T03:00')], 'no second change-over');
  });

  test('T9_REUPGRADE_INSIDE_THE_WINDOW_IS_45_HOURS', async (rig) => {
    await upgradeThenRollback(rig);
    await to(rig, '2026-07-05T04:30:00Z'); // old build still; its 06:00 today not yet run
    await rig.arm();
    assert.equal(rig.nextRun(), at('07-06T03:00'));
    assert.equal(hours(main(rig).at(-1), rig.nextRun()), 45);
  });
});
