#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T3 stub — inject lifecycle: arm on boot, inject owns the task
// FAIL on base: evaluations=1, no arm log.
// PASS after S1: evaluations=0, one arm log.
// Full T3 (redeploy, cronjob assertion, task.isRunning=false on close) in a later slot.
const path    = require('node:path');
const runStub = require('./lib/tz1-s1-stub-runner');
const SRC     = path.resolve(__dirname, '..');
const PROFILE = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';

runStub({
  tag: 'T3',
  profile: PROFILE,
  flowsPath:     path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json'),
  schedulerPath: path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler'),
  shimLines: `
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
    return { ok: false, error: 't3: not provided: ' + name };
  }
};`,
  assertions(state, assert) {
    assert.strictEqual(state.evaluations, 0,
      `T3_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}`);
    assert.strictEqual(state.logs.length, 1,
      `T3_ONE_ARM_LOG: must have exactly one arm log; got ${state.logs.length}`);
    assert.ok(state.logs[0].includes('F-TZ-1: armed, next check '),
      `T3_ARM_LOG_TEXT: arm log missing prefix; got: ${state.logs[0]}`);
  },
});
