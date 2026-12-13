#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 T10f — late arm: 06:00 passes during the boot read.
//
// Mechanism: startArm captures baseMsAtOwnership = Date.now() synchronously at
// the top of startArm (before any await). The test narrows the Date.now mock to
// only that synchronous window:
//
//   1. Set Date.now to return real_now − 26 h ("yesterday").
//   2. Call evalNode.receive({..., dailyTick: realMarker}).
//      Node-RED calls the function node's input handler synchronously; it calls
//      buildZonesQuery → startArm → baseMsAtOwnership = Date.now() = yesterday.
//      armAsync launches and suspends immediately at its first await (db.get()).
//      evalNode.receive() returns.
//   3. Restore Date.now = realDateNow IMMEDIATELY (before armAsync resumes).
//   4. armAsync resumes 20 ms later with real Date.now:
//        targetMs = next0600(null, baseMsAtOwnership)  — a past 06:00
//        task.start() uses real Date.now → task._timestamp = future 06:00 (no tight loop)
//        late-run check: targetMs <= Date.now() → TRUE → injectNode.send({payload:null})
//        → evaluations = 1
//
// Properties asserted:
//   1. evaluations === 1  (from the late run, not the boot inject which does not fire)
//   2. one arm log present ("F-TZ-1: armed, next check …")
//   3. next-check timestamp is future relative to real clock
//   4. schedulerErrors === 0
//
// Negative control: "Apply valid() to the late run: the run is lost."
//   Wrong code: `if (Number.isFinite(targetMs) && targetMs > Date.now())` — a past
//   targetMs fails this future-guard → no late run → evaluations = 0.
//
// Gap: _justFired internal state after the late run is unobservable from outside.
// Behavioural proxy: the late run's send call does not set _justFired (that is set only
// by the CronosTask 'run' callback). Cannot be asserted here without msg instrumentation.
//
// EXPECTED OUTCOME on the UNCHANGED BASE (f80acd54):
//   arm log absent → T10F_ARM_LOG FAILS (exit 1).
//   On base, dailyTick passes the original buildZonesQuery unguarded: evaluates once,
//   but no startArm → no arm log → T10F_ARM_LOG discriminates base from implemented.
//
// EXPECTED OUTCOME after S1 implementation:
//   evaluations = 1, arm log present, next check future → all assertions PASS (exit 0)
//
// Run:
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     node src/scripts/test-tz1-s1-t10f.js
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     OSI_X1_PROFILE=full_raspberrypi_bcm27xx_bcm2709 \
//     node src/scripts/test-tz1-s1-t10f.js

const assert = require('node:assert/strict');
const path   = require('node:path');
const fs     = require('node:fs');
const http   = require('node:http');

const NODE_RED_PKG = process.env.OSI_X1_NODE_RED;
if (!NODE_RED_PKG || !path.isAbsolute(NODE_RED_PKG)) {
  console.error('[T10F_GUARD] OSI_X1_NODE_RED must be an absolute path to the node-red package');
  process.exit(2);
}
if (process.versions.node !== '20.18.3') {
  console.error('[T10F_GUARD] requires Node 20.18.3; running ' + process.versions.node);
  process.exit(2);
}

const nrPkg = require(path.join(NODE_RED_PKG, 'package.json'));
const NR_VERSION = nrPkg.version;
if (!['3.1.15', '4.0.9'].includes(NR_VERSION)) {
  console.error('[T10F_GUARD] node-red ' + NR_VERSION + ' is not a pinned T10F runtime');
  process.exit(2);
}

const SRC          = path.resolve(__dirname, '..');
const PROFILE      = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const SCHEDULER_PATH = path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler');
const FLOWS_PATH     = path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json');

if (!fs.existsSync(SCHEDULER_PATH)) {
  console.error('[T10F_GUARD] SCHEDULER_PATH not found: ' + SCHEDULER_PATH);
  process.exit(2);
}
if (!fs.existsSync(FLOWS_PATH)) {
  console.error('[T10F_GUARD] FLOWS_PATH not found: ' + FLOWS_PATH);
  process.exit(2);
}

const INJECT_ID    = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID    = 'd7ad7b3d0c9e0b8a';
const SCHED_TAB_ID = 'c2b43a6c6e7d2c11';
const X2_SINK_TYPE = 'x2-eval-sink-t10f';

const shippedFlows = JSON.parse(fs.readFileSync(FLOWS_PATH, 'utf8'));

function findNode(id) {
  const n = shippedFlows.find(n => n.id === id);
  if (!n) throw new Error('[T10F_MISSING_NODE] ' + id);
  return structuredClone(n);
}

// Scratch projection: once=false so the inject does NOT auto-fire.
// The test manually triggers the evaluator with the real marker after boot.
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

const TMPDIR = path.join(process.env.OSI_X1_SCRATCH || require('node:os').tmpdir(), 't10f-scratch');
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

// DB mock: simple null-row (no saved zone). The 26h offset is applied to Date.now
// in the test body, NOT inside the DB mock, to keep the mock side-effect-free.
writeShim(userDir, 'osi-lib', `'use strict';
const MockDatabase = class {
  async get() {
    // 20ms simulates DB read latency. By the time this resolves, the test
    // has already restored Date.now to real, so armAsync proceeds with real time.
    await new Promise(r => setTimeout(r, 20));
    return null;
  }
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
    return { ok: false, error: 't10f: module not provided: ' + name };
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
  credentialSecret: 'synthetic-t10f-preflight',
  logging: {
    console: { level: 'off' },
    x10f: {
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
  const realDateNow = Date.now.bind(Date);
  let startupTimeout;
  const started = new Promise((resolve, reject) => {
    startupTimeout = setTimeout(
      () => reject(new Error('[T10F_TIMEOUT] flows:started not received in 15 s')), 15000);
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
    assert.ok(injectNode, 'T10F_INJECT_FOUND: inject node must be accessible');
    assert.ok(Array.isArray(injectNode.props), 'T10F_INJECT_PROPS: inject node must have props array');

    const realMarker = injectNode.props.find(p => p.p === 'dailyTick')?.v;
    assert.ok(realMarker && typeof realMarker === 'object',
      'T10F_REAL_MARKER: inject.props must have a dailyTick entry with an object value');

    const evalNode = RED.nodes.getNode(EVALUATOR_ID);
    assert.ok(evalNode, 'T10F_EVAL_FOUND: evaluator node must be accessible');

    // ── Narrow Date.now mock ──────────────────────────────────────────────────
    // Apply a −26h offset so baseMsAtOwnership captures a "yesterday" timestamp.
    // startArm runs synchronously inside evalNode.receive(); we restore Date.now
    // immediately after receive() returns, before armAsync's first await resumes.
    // This ensures task.start() (called after await db.get()) uses real Date.now,
    // so task._timestamp is a future 06:00, avoiding any tight loop in CronosJS.
    const PAST_OFFSET_MS = 26 * 3600 * 1000;
    Date.now = () => realDateNow() - PAST_OFFSET_MS;

    evalNode.receive({ payload: null, dailyTick: realMarker });

    // Restore immediately: startArm's sync phase is done (baseMsAtOwnership captured).
    // armAsync is suspended at its first await (db.get()), which resumes with real time.
    Date.now = realDateNow;

    // Wait for arm + late run (db.get() takes ~20ms, then task.start() + late-run send)
    await new Promise(r => setTimeout(r, 1500));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(
      `[T10F] node-red ${NR_VERSION} profile=${PROFILE} | ` +
      `evaluations=${state.evaluations} logs=${state.schedulerLogs.length} errs=${state.schedulerErrors.length}`
    );
    for (const l of state.schedulerLogs)   console.log('  [LOG] ' + l);
    for (const e of state.schedulerErrors) console.log('  [ERR] ' + e);

    // T10F_ONE_EVAL: late run must produce exactly one evaluation.
    // The startup inject does not auto-fire (once=false). The late run sends
    // {payload:null} with no dailyTick → gate passes through → evaluator fires → 1.
    assert.strictEqual(state.evaluations, 1,
      `T10F_ONE_EVAL: must have exactly 1 evaluation (late run); got ${state.evaluations}. ` +
      'On base, dailyTick passes unguarded through original buildZonesQuery → evaluates; ' +
      'arm log absent distinguishes base from implemented (T10F_ARM_LOG).');

    // T10F_ARM_LOG: arm log must be present (proves startArm ran, not just the original path)
    assert.ok(state.schedulerLogs.length >= 1,
      `T10F_ARM_LOG: must have at least one arm log; got ${state.schedulerLogs.length}. ` +
      'On base, no startArm → 0 logs → this assertion fails, distinguishing base from implemented.');
    assert.ok(state.schedulerLogs[0].includes('F-TZ-1: armed, next check '),
      `T10F_ARM_LOG_TEXT: arm log missing prefix; got: ${state.schedulerLogs[0]}`);

    // T10F_NO_ERRORS: no errors from the late-run send path
    assert.strictEqual(state.schedulerErrors.length, 0,
      `T10F_NO_ERRORS: must have no errors; got ${state.schedulerErrors.length}: ` +
      state.schedulerErrors.join('; '));

    // T10F_NEXT_CHECK_FUTURE: task.start() used real Date.now → next check is future.
    // task._timestamp = next0600(null, real_now) = tomorrow's Zurich 06:00.
    // This proves every cronosjs date is future even after the late run.
    const ARM_PREFIX = 'F-TZ-1: armed, next check ';
    const logMsg = state.schedulerLogs[0];
    const tsStr = logMsg.slice(logMsg.indexOf(ARM_PREFIX) + ARM_PREFIX.length).trim();
    const tsMs  = Date.parse(tsStr);
    const nowMs = realDateNow();
    assert.ok(Number.isFinite(tsMs) && tsMs > nowMs,
      `T10F_NEXT_CHECK_FUTURE: cronosjs next check must be future; ` +
      `got: ${tsStr} (now=${new Date(nowMs).toISOString()}). ` +
      'Proves task.start() used real Date.now, not the past-offset mock.');

    // Gap: _justFired internal state after the late run is unobservable from outside the
    // module (would need evaluator msg instrumentation to see _zoneChangeCheck absence).
    console.log('[T10F] PASS (gap: _justFired internal assertion pending — requires msg instrumentation)');
    process.exitCode = 0;
  } catch (err) {
    console.error('[T10F] ' + (err.code === 'ERR_ASSERTION' ? 'FAIL' : 'ERROR') + ': ' + (err && err.message || err));
    process.exitCode = 1;
  } finally {
    Date.now = realDateNow;
    clearTimeout(startupTimeout);
    try { await RED.stop(); } catch (_e) { void _e; }
    server.close();
    fs.rmSync(userDir, { recursive: true, force: true });
  }
})();
