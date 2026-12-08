#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T8 stub — boot table: saved zone row present (Europe/Zurich)
// FAIL on base: evaluations=1, no arm log.
// PASS after S1: evaluations=0, arm log with Zurich 06:00 as next check.
// Full T8 (all traces, unreadable row, cuts before A/between A and B) in a later slot.
const path    = require('node:path');
const runStub = require('./lib/tz1-s1-stub-runner');
const SRC     = path.resolve(__dirname, '..');
const PROFILE = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';

const SAVED_ZONE = 'Europe/Zurich';

runStub({
  tag: 'T8',
  profile: PROFILE,
  flowsPath:     path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json'),
  schedulerPath: path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler'),
  shimLines: `
// T8: saved zone row (Europe/Zurich)
const savedRow = JSON.stringify({ v: 1, zone: 'Europe/Zurich', firstAt: null });
const MockDatabase = class {
  async get(sql) {
    if (sql && sql.includes('app_settings')) return { value: savedRow };
    return null;
  }
  async run() {}
  async all() { return []; }
};
module.exports = {
  require(name) {
    if (name === 'daily-scheduler') return { ok: true, value: require(schedulerPath) };
    const mockDbHelper = { Database: MockDatabase };
    if (name === 'osi-db-helper')   return { ok: true, value: mockDbHelper };
    return { ok: false, error: 't8: not provided: ' + name };
  }
};`,
  assertions(state, assert, startMs) {
    assert.strictEqual(state.evaluations, 0,
      `T8_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}`);
    assert.strictEqual(state.logs.length, 1,
      `T8_ONE_ARM_LOG: must have exactly one arm log; got ${state.logs.length}`);
    assert.ok(state.logs[0].includes('F-TZ-1: armed, next check '),
      `T8_ARM_LOG_TEXT: arm log missing prefix; got: ${state.logs[0]}`);
    // T8_NEXT_CHECK_FUTURE: next check must be future
    const ARM_PREFIX = 'F-TZ-1: armed, next check ';
    const tsStr = state.logs[0].slice(state.logs[0].indexOf(ARM_PREFIX) + ARM_PREFIX.length).trim();
    const tsMs  = Date.parse(tsStr);
    assert.ok(Number.isFinite(tsMs) && tsMs > startMs,
      `T8_NEXT_CHECK_FUTURE: next check must be finite and future; got: ${tsStr}`);
    // T8_ZONE_AWARE: Europe/Zurich = UTC+1 in December → next 06:00 = 05:00Z, not 06:00Z.
    // This fails if the gate ignores the saved zone and arms in the process zone (UTC).
    // Run with TZ=UTC (or on a UTC host) to make this conclusive.
    assert.ok(tsStr.match(/T05:00:00\.000Z$/),
      `T8_ZONE_AWARE: Europe/Zurich zone should give T05:00:00.000Z but got: ${tsStr}. ` +
      'If arm uses process zone (UTC), it would give T06:00:00.000Z — proves gate not reading saved zone.');
  },
});
