#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T10 stub — failure modes: basic arm succeeds with available db
// FAIL on base: evaluations=1, no arm log.
// PASS after S1: evaluations=0, one arm log (T10b retry/T10c-f path proves are in a later slot).
// T10a (failed inject lookup) is a separate sub-test needing a mock-RED.
const path    = require('node:path');
const runStub = require('./lib/tz1-s1-stub-runner');
const SRC     = path.resolve(__dirname, '..');
const PROFILE = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';

runStub({
  tag: 'T10',
  profile: PROFILE,
  flowsPath:     path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json'),
  schedulerPath: path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler'),
  shimLines: `
// T10: null-row db — proves arm succeeds; T10a-T10f failure specifics in a later slot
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
    return { ok: false, error: 't10: not provided: ' + name };
  }
};`,
  assertions(state, assert) {
    assert.strictEqual(state.evaluations, 0,
      `T10_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}`);
    assert.strictEqual(state.logs.length, 1,
      `T10_ONE_ARM_LOG: must have exactly one arm log; got ${state.logs.length}`);
    assert.ok(state.logs[0].includes('F-TZ-1: armed, next check '),
      `T10_ARM_LOG_TEXT: arm log missing prefix; got: ${state.logs[0]}`);
  },
});
