#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T1 stub — no saved zone: arm in process zone, same wake as main
// FAIL on base (no arm gate): evaluations=1 → T1_ZERO_EVAL fails.
// PASS after S1: evaluations=0, one arm log.
const path     = require('node:path');
const runStub  = require('./lib/tz1-s1-stub-runner');
const SRC      = path.resolve(__dirname, '..');
const PROFILE  = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';

runStub({
  tag: 'T1',
  profile: PROFILE,
  flowsPath:     path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json'),
  schedulerPath: path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler'),
  shimLines: `
// T1: null-row osi-db-helper (no saved zone → arm in process zone, matches main)
const MockDatabase = class {
  async get() { return null; }
  async run() {}
  async all() { return []; }
};
module.exports = {
  require(name) {
    if (name === 'daily-scheduler') return { ok: true, value: require(schedulerPath) };
    const mockDbHelper = { Database: MockDatabase };
    if (name === 'osi-db-helper')   return { ok: true, value: mockDbHelper };
    return { ok: false, error: 't1: not provided: ' + name };
  }
};`,
  assertions(state, assert, startMs) {
    // T1_ZERO_EVAL: startup must not evaluate
    assert.strictEqual(state.evaluations, 0,
      `T1_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}`);
    // T1_ONE_ARM_LOG: exactly one arm log
    assert.strictEqual(state.logs.length, 1,
      `T1_ONE_ARM_LOG: must have exactly one arm log; got ${state.logs.length}`);
    // T1_ARM_LOG_TEXT: arm log has correct prefix
    const ARM_PREFIX = 'F-TZ-1: armed, next check ';
    assert.ok(state.logs[0].includes(ARM_PREFIX),
      `T1_ARM_LOG_TEXT: arm log must contain "${ARM_PREFIX}"; got: ${state.logs[0]}`);
  },
});
