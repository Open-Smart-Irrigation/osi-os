#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 negative controls: each mutation of a copy of the scheduler
// module must turn its named test red with an assertion failure.
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s1-controls.js

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const profile = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const moduleDir = path.join(__dirname, '../conf', profile, 'files/usr/share/node-red/osi-daily-scheduler');

// [control, test file, test name filter, [find, replace]...]
const controls = [
  ['T1 arm with a fixed zone', 'changeover', '^T1_NO_ZONE', ["_zone       = stored.zone;", "_zone = 'Africa/Kampala';"]],
  ['T2 remove the gate', 'ownership', '^T2_START_UP', ['startArm(msg, ctx);\n  return null;', 'startArm(msg, ctx);\n  return _origBuildZonesQuery(msg, ctx);']],
  ['T3 disable only inject.cronjob', 'ownership', '^T3_REMOVE', ['injectNode.cronjob = {', 'const unused = {']],
  ['T3b drop the marker identity test', 'ownership', '^T3B', ['if (prop && prop.v === msg.dailyTick)', 'if (prop)']],
  ['T3c compare IDs at the retry', 'ownership', '^T3C_.*RETRY',
    ['if (RED.nodes.getNode(injectNode.id) !== injectNode) { cancel(); return false; }', 'if (!RED.nodes.getNode(injectNode.id)) { cancel(); return false; }'],
    ['if (!RED || RED.nodes.getNode(injectNode.id) !== injectNode)', 'if (!RED || !RED.nodes.getNode(injectNode.id))']],
  ['T3c compare IDs at the fire', 'ownership', '^T3C_.*RUNS', ['RED2.nodes.getNode(injectNode.id) !== injectNode', '!RED2.nodes.getNode(injectNode.id)']],
  ['T4 drop A', 'changeover', '^T4_(KAMPALA_ZURICH|UTC_ZURICH|UTC_KAMPALA)',
    ['_wantedZone = wanted;\n    }\n\n    // Write pending', '_wantedZone = wanted;\n      if (_zone !== wanted && _task) { _zone = wanted; _task.stop(); _task.start(); }\n    }\n\n    // Write pending']],
  ['T4 pick B a day later', 'changeover', '^T4_KAMPALA_ZURICH', ['firstAt = next0600(_zone, now);', 'firstAt = next0600(_zone, new Date(nowMs + 86400000));']],
  ['T5 adopt through start() inside the pass', 'changeover', '^T5',
    ['if (_flushRow) setImmediate(_flushRow);', 'if (_flushRow) setImmediate(_flushRow);\n      if (_task) { const t = _task; t.stop(); t.start(); }']],
  ['T8 adopt the new zone at boot', 'changeover', '^T8_PENDING_EDIT_BOOT_BEFORE_A', ["_zone       = stored.zone;", "_zone = wanted;"]],
  ['T8 drop firstAt after A', 'changeover', '^T8_RESTART.*STORED', ['if (stored.firstAt) { _firstAt = stored.firstAt; _last = stored.firstAt; }', '']],
  ['T8 boot ignores the saved zone', 'changeover', '^T8_PENDING_EDIT_BOOT_SECONDS', ['const wanted = dbRef.db ? await readSavedZone(dbRef.db, stored.zone) : stored.zone;', 'const wanted = stored.zone;']],
  ['T8 no retry of an unreadable row', 'changeover', '^T8_ROW_UNREADABLE', ['ARM_READ_RETRIES = 12;', 'ARM_READ_RETRIES = 0;']],
  ['T8 late run without the flag', 'changeover', '^T8_BOOT_READ_OVER_B', ['injectNode.send(runMessage(targetMs));', 'injectNode.send({ payload: null });']],
  ['row written only by the poll', 'changeover', '^ROW_IS_WRITTEN', ['if (_flushRow) setImmediate(_flushRow);', '']],
  ['T10a keep polling after a failed lookup', 'ownership', '^T10A',
    ["node.error('F-TZ-1: inject not found by marker identity — no arm');\n    return;", "node.error('F-TZ-1: inject not found by marker identity — no arm');\n    setTimeout(() => startArm(msg, { node, osiLib }), 60000);\n    return;"]],
  ['T10b remove the retry', 'failures', '^T10B_FAILED_ARM', ['if (!_task) {\n      await armAsync', 'if (false) {\n      await armAsync']],
  ['T10b drop the stored reference', 'failures', '^T10B_START_THROWS_AFTER',
    ['_task = task;\n    if (!guardOwner()) return;\n\n    try {\n      task.start();', 'if (!guardOwner()) return;\n\n    try {\n      task.start();\n      _task = task;']],
  ['T10b count an unregistered task as armed', 'failures', '^T10B_START_THROWS_BEFORE', ['if (!task.isRunning) {', 'if (false) {']],
  ['one error per failed arm', 'failures', '^T10B_FAILED_ARM', ['if (_armFailed) return;', '']],
  ['T10c remove the fire catch', 'failures', '^T10C_THROW_IN_(FIRE|SEND)',
    ["_justFired = false;\n        node.error('F-TZ-1: fire failed: ' + (e && e.message || e));", 'throw e;']],
  ['T10c remove the next-date catch', 'failures', '^T10C_THROW_IN_(NEXT_DATE|ZONE_PARSE)',
    ['try { primary = next0600(_zone, now); } catch (_e) { void _e; }', 'primary = next0600(_zone, now);'],
    ['// Last-resort backstop — must not throw into the cronosjs pass', 'throw e;']],
  ['T10d remove the primary check', 'failures', '^T10D_PRIMARY_INVALID$', ['if (primary && validFuture(primary, nowMs)) {', 'if (true) {']],
  ['T10e remove the fallback check', 'failures', '^T10E_FALLBACK_NON_FINITE$', ['if (f1 && validFuture(f1, nowMs)) {', 'if (f1) {']],
  ['T10f apply valid() to the late run', 'changeover', '^(T1_SLOW|T8_BOOT_READ)', ['targetMs <= Date.now()', 'targetMs > Date.now()']],
  ['T10f return the late instant from nextDate', 'changeover', '^(T1_SLOW|T8_BOOT_READ)',
    ['const task = new CronosTask({ nextDate: computeNextDate });',
      'let late = targetMs <= Date.now();\n    const task = new CronosTask({ nextDate: n => { if (late) { late = false; return new Date(targetMs); } return computeNextDate(n); } });']],
];

const scratch = process.env.OSI_X1_SCRATCH || os.tmpdir();
fs.mkdirSync(scratch, { recursive: true });
let failed = 0;
for (const [name, file, only, ...edits] of controls) {
  const dir = fs.mkdtempSync(path.join(scratch, 'tz1-control-'));
  fs.cpSync(moduleDir, dir, { recursive: true });
  const index = path.join(dir, 'index.js');
  let source = fs.readFileSync(index, 'utf8');
  let applied = true;
  for (const [find, replace] of edits) {
    if (source.split(find).length !== 2) { applied = false; break; }
    source = source.replace(find, () => replace);
  }
  let verdict = 'mutation no longer applies exactly once';
  if (applied) {
    fs.writeFileSync(index, source);
    const result = spawnSync(process.execPath, [path.join(__dirname, `test-tz1-s1-${file}.js`)], {
      env: { ...process.env, OSI_TZ1_SCHEDULER_DIR: dir, OSI_TZ1_ONLY: only }, encoding: 'utf8', timeout: 300000,
    });
    const reds = (result.stdout || '').split('\n').filter((l) => l.startsWith('[FAIL]'));
    verdict = result.status === 1 && reds.length ? null : `stayed green or broke the rig (exit ${result.status})`;
    if (!verdict) console.log(`[RED as required] ${name}: ${reds.length} failing, first ${reds[0].slice(7).split(':')[0]}`);
  }
  if (verdict) { console.log(`[CONTROL FAILED] ${name}: ${verdict}`); failed++; }
  fs.rmSync(dir, { recursive: true, force: true });
}
console.log(`${controls.length - failed}/${controls.length} controls turned their test red (${profile})`);
process.exit(failed ? 1 : 0);
