#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T10a — first inject lookup fails; no poll; zero starts.
//
// Scenario: startArm performs marker-identity lookup via RED.nodes.eachNode.
// If no inject node has prop.v === msg.dailyTick (reference equality), startArm
// returns early with an error BEFORE setting _owner or _poll (setInterval).
//
// This test injects the failure by sending a stale marker (a different object
// reference) to the evaluator node. The inject node exists in the registry
// with its own (real) marker, but the message carries a different object.
//
// Step 1 — stale marker → lookup fails → one error, no arm, no poll.
// Step 2 — same inject, its own marker held (not sent yet) → zero starts.
// Step 3 — real marker released (inject's own prop.v reference) → arm → one start.
//
// Negative control: "Compare IDs instead of objects at the retry, and separately at
//   the fire: each turns its own case red." Wrong code: startArm uses node ID lookup
//   (getNode(id) != null) instead of marker-identity. Then step 1 would succeed
//   (inject found by ID despite stale marker), and no error logged. If the stale marker
//   ALSO matches by ID, the wrong code arms → T10A_STALE_NO_ARM assertion fails.
//
// EXPECTED OUTCOME on the UNCHANGED BASE (f80acd54):
//   stale marker evaluates (no gate) → T10A_STALE_NO_EVAL FAILS (exit 1)
//
// EXPECTED OUTCOME after S1 implementation:
//   Step 1: 1 error, 0 evaluations, 0 arm logs → PASS
//   Step 2: still 0 evaluations → PASS
//   Step 3: 1 arm log → PASS (exit 0)

const assert = require('node:assert/strict');
const path   = require('node:path');
const fs     = require('node:fs');
const http   = require('node:http');

const NODE_RED_PKG = process.env.OSI_X1_NODE_RED;
if (!NODE_RED_PKG || !path.isAbsolute(NODE_RED_PKG)) {
  console.error('[T10A_GUARD] OSI_X1_NODE_RED must be an absolute path to the node-red package');
  process.exit(2);
}
if (process.versions.node !== '20.18.3') {
  console.error('[T10A_GUARD] requires Node 20.18.3; running ' + process.versions.node);
  process.exit(2);
}

const nrPkg = require(path.join(NODE_RED_PKG, 'package.json'));
const NR_VERSION = nrPkg.version;
if (!['3.1.15', '4.0.9'].includes(NR_VERSION)) {
  console.error('[T10A_GUARD] node-red ' + NR_VERSION + ' is not a pinned T10A runtime');
  process.exit(2);
}

const SRC          = path.resolve(__dirname, '..');
const PROFILE      = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const SCHEDULER_PATH = path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler');
const FLOWS_PATH     = path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json');

if (!fs.existsSync(SCHEDULER_PATH)) {
  console.error('[T10A_GUARD] SCHEDULER_PATH not found: ' + SCHEDULER_PATH);
  process.exit(2);
}

const INJECT_ID    = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID    = 'd7ad7b3d0c9e0b8a';
const SCHED_TAB_ID = 'c2b43a6c6e7d2c11';
const X2_SINK_TYPE = 'x2-eval-sink-t10a';

const shippedFlows = JSON.parse(fs.readFileSync(FLOWS_PATH, 'utf8'));

function findNode(id) {
  const n = shippedFlows.find(n => n.id === id);
  if (!n) throw new Error('[T10A_MISSING_NODE] ' + id);
  return structuredClone(n);
}

// Scratch projection: once=false so the inject does NOT auto-fire.
// The test manually triggers the evaluator with controlled markers.
const scratchInject = findNode(INJECT_ID);
scratchInject.crontab   = '';
scratchInject.once      = false;
scratchInject.onceDelay = 0;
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

const TMPDIR = path.join(process.env.OSI_X1_SCRATCH || require('node:os').tmpdir(), 't10a-scratch');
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
    return { ok: false, error: 't10a: module not provided: ' + name };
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

RED.init(server, {
  userDir,
  flowFile: 'flows.json',
  httpAdminRoot: false,
  httpNodeRoot: false,
  functionExternalModules: true,
  externalModules: { autoInstall: false, modules: { allowInstall: false } },
  credentialSecret: 'synthetic-t10a-preflight',
  logging: {
    console: { level: 'off' },
    x10a: {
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
      () => reject(new Error('[T10A_TIMEOUT] flows:started not received in 15 s')), 15000);
    RED.events.once('flows:started', () => { clearTimeout(startupTimeout); resolve(); });
  });

  try {
    await RED.start();
    await started;

    // Brief settle after boot (no inject fires since once=false)
    await new Promise(r => setTimeout(r, 300));
    for (let i = 0; i < 4; i++) await new Promise(r => setImmediate(r));

    // Get the live inject and evaluator nodes
    const injectNode = RED.nodes.getNode(INJECT_ID);
    assert.ok(injectNode, 'T10A_INJECT_FOUND: inject node must be accessible');
    assert.ok(Array.isArray(injectNode.props), 'T10A_INJECT_PROPS: inject node must have props array');

    const realMarker = injectNode.props.find(p => p.p === 'dailyTick')?.v;
    assert.ok(realMarker && typeof realMarker === 'object',
      'T10A_REAL_MARKER: inject.props must have a dailyTick entry with an object value');

    const evalNode = RED.nodes.getNode(EVALUATOR_ID);
    assert.ok(evalNode, 'T10A_EVAL_FOUND: evaluator node must be accessible');

    // ── Step 1: stale marker → lookup fails ──────────────────────────────────
    // The stale marker is a different object reference from realMarker. startArm's
    // eachNode scan checks prop.v === msg.dailyTick (identity, not equality).
    // The inject node's prop.v !== staleMarker → no match → error logged → return.
    const staleMarker = { job: 'scheduler_stale_t10a' };
    evalNode.receive({ payload: null, dailyTick: staleMarker });

    await new Promise(r => setTimeout(r, 300));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(
      `[T10A] node-red ${NR_VERSION} profile=${PROFILE} after stale marker | ` +
      `evaluations=${state.evaluations} logs=${state.schedulerLogs.length} errs=${state.schedulerErrors.length}`
    );

    // T10A_STALE_ONE_ERROR: stale marker lookup fails → exactly one error
    assert.strictEqual(state.schedulerErrors.length, 1,
      `T10A_STALE_ONE_ERROR: stale marker must produce exactly 1 error; got ${state.schedulerErrors.length}. ` +
      'On base, buildZonesQuery has no gate: stale marker passes through without error (errs=0) → FAIL.');
    assert.ok(state.schedulerErrors[0].includes('F-TZ-1: inject not found by marker identity'),
      `T10A_STALE_ERROR_TEXT: error must cite marker identity; got: ${state.schedulerErrors[0]}`);

    // T10A_STALE_NO_EVAL: stale marker must NOT evaluate (gate returns null, function sends nothing)
    assert.strictEqual(state.evaluations, 0,
      `T10A_STALE_NO_EVAL: stale marker must not evaluate; got ${state.evaluations}. ` +
      'On base, stale marker passes original path → evaluates → evals=1 → FAIL.');

    // T10A_STALE_NO_ARM: no arm log after stale marker (startArm returned early, no poll)
    assert.strictEqual(state.schedulerLogs.length, 0,
      `T10A_STALE_NO_ARM: no arm log expected after stale marker; got ${state.schedulerLogs.length}`);

    // ── Step 2: real marker held → zero starts ───────────────────────────────
    // The real marker is the inject node's own prop.v. We hold it (don't send it yet).
    // No action → state unchanged from Step 1.
    await new Promise(r => setTimeout(r, 200));

    assert.strictEqual(state.evaluations, 0,
      `T10A_HELD_ZERO_STARTS: holding the real marker → zero starts; got ${state.evaluations}`);
    assert.strictEqual(state.schedulerLogs.length, 0,
      `T10A_HELD_ZERO_ARM_LOGS: no arm log while real marker held; got ${state.schedulerLogs.length}`);

    // ── Step 3: real marker released → arm ───────────────────────────────────
    // Send a message with the inject's own prop.v reference. startArm's eachNode finds the
    // inject (prop.v === realMarker), arm proceeds, task starts.
    evalNode.receive({ payload: null, dailyTick: realMarker });

    await new Promise(r => setTimeout(r, 800));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(
      `[T10A] after real marker | ` +
      `evaluations=${state.evaluations} logs=${state.schedulerLogs.length} errs=${state.schedulerErrors.length}`
    );
    for (const l of state.schedulerLogs)   console.log('  [LOG] ' + l);
    for (const e of state.schedulerErrors) console.log('  [ERR] ' + e);

    // T10A_REAL_ARM: real marker triggers exactly one arm
    assert.strictEqual(state.schedulerLogs.length, 1,
      `T10A_REAL_ARM: real marker must produce exactly one arm log; got ${state.schedulerLogs.length}`);
    assert.ok(state.schedulerLogs[0].includes('F-TZ-1: armed, next check '),
      `T10A_REAL_ARM_TEXT: arm log missing prefix; got: ${state.schedulerLogs[0]}`);

    // T10A_REAL_NO_NEW_EVAL: the arm itself does not evaluate (returns null to evaluator)
    assert.strictEqual(state.evaluations, 0,
      `T10A_REAL_NO_EVAL: arm must not evaluate; got ${state.evaluations}`);

    // T10A_ERRORS_STILL_ONE: no additional errors from the successful arm
    assert.strictEqual(state.schedulerErrors.length, 1,
      `T10A_ERRORS_STILL_ONE: must still have exactly 1 error (from stale marker); got ${state.schedulerErrors.length}`);

    console.log('[T10A] PASS');
    process.exitCode = 0;
  } catch (err) {
    console.error('[T10A] ' + (err.code === 'ERR_ASSERTION' ? 'FAIL' : 'ERROR') + ': ' + (err && err.message || err));
    process.exitCode = 1;
  } finally {
    clearTimeout(startupTimeout);
    try { await RED.stop(); } catch (_e) { void _e; }
    server.close();
    fs.rmSync(userDir, { recursive: true, force: true });
  }
})();
