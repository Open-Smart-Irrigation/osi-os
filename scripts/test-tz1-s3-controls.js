#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S3 negative controls: each mutation must turn its live case red with
// an assertion failure. Module mutations use a copy of the scheduler module, flow
// mutations the scratch flow of the test; no shipped file is written.
//
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s3-controls.js

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const { shareDir, profile } = require('./lib/tz1-s3-live');

const moduleDir = path.join(shareDir(), 'node-red/osi-daily-scheduler');

// [control, live case, { module: [find, replace] } or { flow: name }]
const controls = [
  ['T2 remove the gate', 'T2_START_ARMS_AND_FIRE_EVALUATES_ONCE',
    { module: ['startArm(msg, ctx);\n  return null;', 'startArm(msg, ctx);\n  return _origBuildZonesQuery(msg, ctx);'] }],
  ['T3 disable only inject.cronjob', 'T3_REMOVE_ONLY_THE_INJECT_THEN_RESTORE',
    { module: ['injectNode.cronjob = {', 'const unused = {'] }],
  ['T3b drop the marker identity test', 'T3B_QUEUED_STALE_MARKER_IS_IGNORED',
    { module: ['if (prop && prop.v === msg.dailyTick)', 'if (prop)'] }],
  ['T7 strip the flag on one split branch', 'T7_FLAG_REACHES_DECIDE_ON_EVERY_SPLIT_ZONE', { flow: 'strip-flag-zone-2' }],
  ['T7 flag every fire', 'T7_ORDINARY_DAY_IS_UNFLAGGED',
    { module: [': { payload: null, _checkZone: _zone };\n}', ': { payload: null, _checkZone: _zone, _zoneChangeCheck: true };\n}'] }],
  ['the check takes the zone in use when it decides', 'CHANGE_DAY_SAME_DATE_IN_THE_OLD_ZONE_IS_SKIPPED',
    { module: ['msg._checkZone === undefined ? _zone : msg._checkZone', '_zone'] }],
  ['forget an opening from before the correction and a restart', 'MAKE_UP_LEAVES_OUT_A_VALVE_OPENED_AT_0605_BEFORE_A_RESTART',
    { module: ['MAKE_UP_OPENED_MS = 21 * 3600000;', 'MAKE_UP_OPENED_MS = 0;'] }],
  ['keep a correction from before the last check', 'MAKE_UP_AFTER_A_FAILED_SAVE',
    { module: ['  _clockGainMs  = 0;\n  const first', '  const first'] }],
];

const scratch = process.env.OSI_X1_SCRATCH || os.tmpdir();
fs.mkdirSync(scratch, { recursive: true });
let failed = 0;
for (const [name, testCase, mutation] of controls) {
  const env = { ...process.env };
  delete env.OSI_TZ1_SCHEDULER_DIR;
  delete env.OSI_TZ1_FLOW_CONTROL;
  const root = fs.mkdtempSync(path.join(scratch, 'tz1-s3-control-'));
  const dir = path.join(root, 'osi-daily-scheduler');
  let applied = true;
  if (mutation.module) {
    fs.cpSync(moduleDir, dir, { recursive: true });
    for (const name of ['osi-irrigation-policy', 'osi-valve-control']) fs.symlinkSync(path.join(moduleDir, '..', name), path.join(root, name)); // neighbours it loads
    const index = path.join(dir, 'index.js');
    const [find, replace] = mutation.module;
    const source = fs.readFileSync(index, 'utf8');
    applied = source.split(find).length === 2;
    if (applied) fs.writeFileSync(index, source.replace(find, () => replace));
    env.OSI_TZ1_SCHEDULER_DIR = dir;
  } else {
    env.OSI_TZ1_FLOW_CONTROL = mutation.flow;
  }
  let verdict = 'mutation no longer applies exactly once';
  if (applied) {
    const result = spawnSync(process.execPath, [path.join(__dirname, 'test-tz1-s3-live.js'), testCase], { env, encoding: 'utf8', timeout: 180000 });
    const red = (result.stdout || '').split('\n').find((l) => l.startsWith(`[FAIL] ${testCase}`));
    verdict = result.status === 1 && red ? null : `stayed green or broke the rig (exit ${result.status})`;
    if (!verdict) console.log(`[RED as required] ${name}: ${red.slice(7)}`);
  }
  if (verdict) { console.log(`[CONTROL FAILED] ${name}: ${verdict}`); failed++; }
  fs.rmSync(root, { recursive: true, force: true });
}
console.log(`${controls.length - failed}/${controls.length} S3 controls turned their test red (${profile()})`);
process.exit(failed ? 1 : 0);
