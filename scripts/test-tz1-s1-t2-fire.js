#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T2 (Part B + C) — scheduled fire evaluates once; unmarked message unchanged.
//
// T2 Part A (boot arms, never evaluates) is covered by the sealed T2 and t2-derived.
// This script covers the remaining T2 clauses from §6:
//   Part B: a CronosTask fire (simulated via injectNode.send) evaluates exactly once.
//   Part C: an unmarked message (no dailyTick) evaluates exactly once.
//
// Negative control: "Remove the gate: a zone waters at start" — on base, buildZonesQuery
// has no gate, so the startup inject (once=true) already evaluates at boot (evaluations=1).
// After the two manual sends, evaluations = 3 on base vs. 2 on implemented.
//
// EXPECTED OUTCOME on the UNCHANGED BASE (f80acd54):
//   evaluations = 3 → T2F_FINAL_COUNT FAILS (exit 1)
//
// EXPECTED OUTCOME after S1 implementation:
//   evaluations = 2, schedulerLogs = 1, arm log present → all assertions PASS (exit 0)
//
// Run:
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     node src/scripts/test-tz1-s1-t2-fire.js
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     OSI_X1_PROFILE=full_raspberrypi_bcm27xx_bcm2709 \
//     node src/scripts/test-tz1-s1-t2-fire.js

const assert = require('node:assert/strict');
const path   = require('node:path');
const fs     = require('node:fs');
const http   = require('node:http');

const NODE_RED_PKG = process.env.OSI_X1_NODE_RED;
if (!NODE_RED_PKG || !path.isAbsolute(NODE_RED_PKG)) {
  console.error('[T2F_GUARD] OSI_X1_NODE_RED must be an absolute path to the node-red package');
  process.exit(2);
}
if (process.versions.node !== '20.18.3') {
  console.error('[T2F_GUARD] requires Node 20.18.3; running ' + process.versions.node);
  process.exit(2);
}

const nrPkg = require(path.join(NODE_RED_PKG, 'package.json'));
const NR_VERSION = nrPkg.version;
if (!['3.1.15', '4.0.9'].includes(NR_VERSION)) {
  console.error('[T2F_GUARD] node-red ' + NR_VERSION + ' is not a pinned T2F runtime');
  process.exit(2);
}

const SRC          = path.resolve(__dirname, '..');
const PROFILE      = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const SCHEDULER_PATH = path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler');
const FLOWS_PATH     = path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json');

if (!fs.existsSync(SCHEDULER_PATH)) {
  console.error('[T2F_GUARD] SCHEDULER_PATH not found: ' + SCHEDULER_PATH);
  process.exit(2);
}
if (!fs.existsSync(FLOWS_PATH)) {
  console.error('[T2F_GUARD] FLOWS_PATH not found: ' + FLOWS_PATH);
  process.exit(2);
}

const INJECT_ID    = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID    = 'd7ad7b3d0c9e0b8a';
const SCHED_TAB_ID = 'c2b43a6c6e7d2c11';
const X2_SINK_TYPE = 'x2-eval-sink-t2f';

const shippedFlows = JSON.parse(fs.readFileSync(FLOWS_PATH, 'utf8'));

function findNode(id) {
  const n = shippedFlows.find(n => n.id === id);
  if (!n) throw new Error('[T2F_MISSING_NODE] ' + id);
  return structuredClone(n);
}

// Scratch projection: once=true inject (auto-fires, triggering arm at boot)
const scratchInject = findNode(INJECT_ID);
scratchInject.crontab   = '';
scratchInject.once      = true;
scratchInject.onceDelay = 0.1;
scratchInject.props = [
  ...(scratchInject.props || []).filter(p => p.p !== 'dailyTick'),
  { p: 'dailyTick', v: { job: 'scheduler' }, vt: 'marker' },
];

const evaluatorNode = findNode(EVALUATOR_ID);
evaluatorNode.wires = [[SQLITE_ID]];

const scratchFlow = [
  { id: SCHED_TAB_ID, type: 'tab', label: 'Scheduler', disabled: false, info: '' },
  scratchInject,
  evaluatorNode,
  { id: SQLITE_ID, type: X2_SINK_TYPE, z: SCHED_TAB_ID, x: 900, y: 120, wires: [] },
];

const TMPDIR = path.join(process.env.OSI_X1_SCRATCH || require('node:os').tmpdir(), 't2f-scratch');
fs.mkdirSync(TMPDIR, { recursive: true });
const userDir = fs.mkdtempSync(path.join(TMPDIR, 'nrd-'));

function writeShim(dir, name, code) {
  const pkg = path.join(dir, name);
  fs.mkdirSync(pkg, { recursive: true });
  fs.writeFileSync(path.join(pkg, 'package.json'),
    JSON.stringify({ name, version: '1.0.0', main: 'index.js' }));
  fs.writeFileSync(path.join(pkg, 'index.js'), code);
  const target = path.join(dir, 'node_modules', name);
  fs.mkdirSync(path.join(dir, 'node_modules'), { recursive: true });
  if (!fs.existsSync(target)) fs.symlinkSync(pkg, target);
}

writeShim(userDir, 'osi-lib', `'use strict';
const MockDatabase = class {
  async get() { return null; }
  async run() { return undefined; }
  async all() { return []; }
};
const mockDbHelper = { Database: MockDatabase };
module.exports = {
  require(name) {
    if (name === 'daily-scheduler') {
      return { ok: true, value: require(${JSON.stringify(SCHEDULER_PATH)}) };
    }
    if (name === 'osi-db-helper') {
      return { ok: true, value: mockDbHelper };
    }
    return { ok: false, error: 't2f: module not provided: ' + name };
  }
};
`);

fs.writeFileSync(path.join(userDir, 'package.json'),
  JSON.stringify({ private: true, dependencies: { 'osi-lib': 'file:osi-lib' } }));
fs.writeFileSync(path.join(userDir, 'flows.json'),
  JSON.stringify(scratchFlow, null, 2));

const RED    = require(NODE_RED_PKG);
const server = http.createServer();

const state = { evaluations: 0, schedulerLogs: [], schedulerErrors: [] };
const TEST_START = Date.now();

RED.init(server, {
  userDir,
  flowFile: 'flows.json',
  httpAdminRoot: false,
  httpNodeRoot: false,
  functionExternalModules: true,
  externalModules: { autoInstall: false, modules: { allowInstall: false } },
  credentialSecret: 'synthetic-t2f-preflight',
  logging: {
    console: { level: 'off' },
    x2f: {
      level: 'trace',
      handler() {
        return event => {
          if (event.id !== EVALUATOR_ID) return;
          const msg = typeof event.msg === 'object'
            ? (event.msg.message || JSON.stringify(event.msg))
            : String(event.msg);
          if (event.level <= 20) state.schedulerErrors.push(msg);
          else state.schedulerLogs.push(msg);
        };
      },
    },
  },
});

RED.nodes.registerType(X2_SINK_TYPE, function(config) {
  RED.nodes.createNode(this, config);
  this.on('input', (_msg, _send, complete) => {
    state.evaluations++;
    if (typeof complete === 'function') complete();
  });
});

(async () => {
  let startupTimeout;
  const started = new Promise((resolve, reject) => {
    startupTimeout = setTimeout(
      () => reject(new Error('[T2F_TIMEOUT] flows:started not received in 15 s')), 15000);
    RED.events.once('flows:started', () => { clearTimeout(startupTimeout); resolve(); });
  });

  try {
    await RED.start();
    await started;

    // Wait for arm (once inject fires at 0.1 s, then async arm completes)
    await new Promise(r => setTimeout(r, 1200));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(
      `[T2F] node-red ${NR_VERSION} profile=${PROFILE} after boot | ` +
      `evaluations=${state.evaluations} logs=${state.schedulerLogs.length} errs=${state.schedulerErrors.length}`
    );

    // T2F_BOOT_ZERO_EVAL: startup inject must not evaluate (gate intercepts dailyTick marker)
    assert.strictEqual(state.evaluations, 0,
      `T2F_BOOT_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}. ` +
      'On base, buildZonesQuery has no gate so the startup inject evaluates (evals=1).');

    // --- Part B: simulated CronosTask fire ---
    // CronosTask fires via injectNode.send({payload:null}) (no dailyTick field).
    // The gate sees no dailyTick → original path → evaluator sends SQL to sink.
    const injectNode = RED.nodes.getNode(INJECT_ID);
    assert.ok(injectNode, 'T2F_INJECT_FOUND: inject node must be accessible via RED.nodes.getNode');

    injectNode.send({ payload: null });
    await new Promise(r => setTimeout(r, 300));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(`[T2F] after simulated fire | evaluations=${state.evaluations}`);

    // T2F_FIRE_EVALUATES: simulated CronosTask fire (no dailyTick) must evaluate once
    assert.strictEqual(state.evaluations, 1,
      `T2F_FIRE_EVALUATES: fire must produce exactly 1 evaluation; got ${state.evaluations}. ` +
      'On base, startup already evaluates so total is 2 after the manual send.');

    // --- Part C: unmarked message ---
    // An unmarked message (no dailyTick) must pass through unchanged (evaluate once more).
    injectNode.send({ payload: null, topic: 'explicit-unmarked-t2f' });
    await new Promise(r => setTimeout(r, 300));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(`[T2F] after unmarked message | evaluations=${state.evaluations}`);

    // T2F_UNMARKED_EVALUATES: unmarked message must produce a second evaluation
    assert.strictEqual(state.evaluations, 2,
      `T2F_FINAL_COUNT: must have exactly 2 evaluations (fire + unmarked); got ${state.evaluations}.`);

    // T2F_ARM_LOG: arm log must be present (from Part A confirmation)
    assert.strictEqual(state.schedulerLogs.length, 1,
      `T2F_ARM_LOG: must have exactly one arm log; got ${state.schedulerLogs.length}`);
    assert.ok(state.schedulerLogs[0].includes('F-TZ-1: armed, next check '),
      `T2F_ARM_LOG_TEXT: arm log missing prefix; got: ${state.schedulerLogs[0]}`);

    console.log('[T2F] PASS');
    process.exitCode = 0;
  } catch (err) {
    console.error('[T2F] ' + (err.code === 'ERR_ASSERTION' ? 'FAIL' : 'ERROR') + ': ' + (err && err.message || err));
    process.exitCode = 1;
  } finally {
    clearTimeout(startupTimeout);
    try { await RED.stop(); } catch (_e) { void _e; }
    server.close();
    fs.rmSync(userDir, { recursive: true, force: true });
  }
})();
