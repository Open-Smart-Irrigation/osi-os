#!/usr/bin/env node
'use strict';
// CI driver for the F-TZ-1 scheduler tests that need a pinned Node-RED runtime.
// Tests run on both profiles; the negative controls mutate a copy of the module,
// which verify-profile-parity keeps identical, so they run on one.
//
//   OSI_X1_NODE_RED=<node-red package> node scripts/run-tz1-runtime-tests.js
//
// Set OSI_X1_SQLITE_NODE when node-red-node-sqlite is not installed beside
// node-red.

const path = require('node:path');
const { spawnSync } = require('node:child_process');

const PROFILES = ['full_raspberrypi_bcm27xx_bcm2712', 'full_raspberrypi_bcm27xx_bcm2709'];
const tests = [
  'scripts/test-tz1-s1-arm-gate.js',
  'scripts/test-tz1-s1-changeover.js',
  'scripts/test-tz1-s1-failures.js',
  'scripts/test-tz1-s1-ownership.js',
  'scripts/test-tz1-s1-t1.js',
  'scripts/test-tz1-s1-t10.js',
  'scripts/test-tz1-s1-t10a.js',
  'scripts/test-tz1-s1-t10f.js',
  'scripts/test-tz1-s1-t2-derived.js',
  'scripts/test-tz1-s1-t2-fire.js',
  'scripts/test-tz1-s1-t3.js',
  'scripts/test-tz1-s1-t8.js',
  'scripts/test-tz1-s1-t9.js',
  'scripts/test-tz1-s3-live.js',
];
const controls = [
  'scripts/test-tz1-s1-controls.js',
  'scripts/test-tz1-s3-controls.js',
];

const failed = [];
let runs = 0;
function run(file, profile) {
  runs++;
  console.log(`== ${file} ${profile}`);
  const result = spawnSync(process.execPath, [path.resolve(__dirname, '..', file)], {
    env: { ...process.env, OSI_X1_PROFILE: profile }, stdio: 'inherit', timeout: 600000,
  });
  if (result.status !== 0) failed.push(`${file} ${profile}: exit ${result.status}${result.signal ? ' ' + result.signal : ''}`);
}
for (const profile of PROFILES) for (const file of tests) run(file, profile);
for (const file of controls) run(file, PROFILES[0]);
for (const line of failed) console.log('FAILED ' + line);
console.log(`run-tz1-runtime-tests: ${runs - failed.length} of ${runs} runs passed`);
process.exitCode = failed.length ? 1 : 0;
