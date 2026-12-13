#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 derived T2: null-row arm — no saved zone → arm in process zone
//
// Extends the sealed T2 with an osi-db-helper mock (null row) and asserts the
// armed log line text and that the next-check is a valid future ISO timestamp.
//
// EXPECTED OUTCOME on the UNCHANGED BASE (f80acd54):
//   evaluations = 1 → T2D_BOOT_ZERO_EVAL FAILS (exit 1)
//
// EXPECTED OUTCOME after S1 implementation:
//   evaluations = 0, schedulerLogs = 1, log contains "F-TZ-1: armed, next check",
//   nextCheck is a valid future timestamp → all assertions PASS (exit 0)
//
// Run:
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     node src/scripts/test-tz1-s1-t2-derived.js
//   OSI_X1_NODE_RED="$PREFLIGHT/runtime-inputs.O2GCSU0W/release-smoke/node_modules/node-red" \
//     OSI_X1_PROFILE=full_raspberrypi_bcm27xx_bcm2709 \
//     node src/scripts/test-tz1-s1-t2-derived.js
//
// No osi-heavy required for one-off runs; use t2-derived-run.sh for formal osi-heavy admission.

const assert = require('node:assert/strict');
const path   = require('node:path');
const fs     = require('node:fs');
const http   = require('node:http');

const NODE_RED_PKG = process.env.OSI_X1_NODE_RED;
if (!NODE_RED_PKG || !path.isAbsolute(NODE_RED_PKG)) {
  console.error('[T2D_GUARD] OSI_X1_NODE_RED must be an absolute path to the node-red package');
  process.exit(2);
}

const REQUIRED_NODE = '20.18.3';
if (process.versions.node !== REQUIRED_NODE) {
  console.error(`[T2D_GUARD] requires Node ${REQUIRED_NODE}; running ${process.versions.node}`);
  process.exit(2);
}

const nrPkg = require(path.join(NODE_RED_PKG, 'package.json'));
const NR_VERSION = nrPkg.version;
const ALLOWED_VERSIONS = ['3.1.15', '4.0.9'];
if (!ALLOWED_VERSIONS.includes(NR_VERSION)) {
  console.error(`[T2D_GUARD] node-red ${NR_VERSION} is not a pinned T2D runtime`);
  process.exit(2);
}

const SRC      = path.resolve(__dirname, '..');
const PROFILE  = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const SCHEDULER_PATH = path.join(SRC, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler');
const FLOWS_PATH     = path.join(SRC, 'conf', PROFILE, 'files/usr/share/flows.json');

if (!fs.existsSync(SCHEDULER_PATH)) {
  console.error('[T2D_GUARD] SCHEDULER_PATH not found: ' + SCHEDULER_PATH);
  process.exit(2);
}
if (!fs.existsSync(FLOWS_PATH)) {
  console.error('[T2D_GUARD] FLOWS_PATH not found: ' + FLOWS_PATH);
  process.exit(2);
}

const INJECT_ID    = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID    = 'd7ad7b3d0c9e0b8a';
const SCHED_TAB_ID = 'c2b43a6c6e7d2c11';
const X2_SINK_TYPE = 'x2-eval-sink-t2d';

const shippedFlows = JSON.parse(fs.readFileSync(FLOWS_PATH, 'utf8'));

function findNode(id) {
  const n = shippedFlows.find(n => n.id === id);
  if (!n) throw new Error('[T2D_MISSING_NODE] ' + id);
  return structuredClone(n);
}

// Scratch projection: add dailyTick prop to inject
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

const TMPDIR = path.join(process.env.OSI_X1_SCRATCH || require('node:os').tmpdir(), 't2d-scratch');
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

// osi-lib shim: provides daily-scheduler + null-row osi-db-helper mock.
// Shape matches real osi-lib: { ok: true, value: <module> } where module.Database is the class.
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
    return { ok: false, error: 't2d: module not provided: ' + name };
  }
};
`);

fs.writeFileSync(path.join(userDir, 'package.json'),
  JSON.stringify({ private: true, dependencies: { 'osi-lib': 'file:osi-lib' } }));
fs.writeFileSync(path.join(userDir, 'flows.json'),
  JSON.stringify(scratchFlow, null, 2));

const RED    = require(NODE_RED_PKG);
const server = http.createServer();

const state = { evaluations: 0, schedulerLogs: [] };
const TEST_START = Date.now();

RED.init(server, {
  userDir,
  flowFile: 'flows.json',
  httpAdminRoot: false,
  httpNodeRoot: false,
  functionExternalModules: true,
  externalModules: { autoInstall: false, modules: { allowInstall: false } },
  credentialSecret: 'synthetic-t2d-preflight',
  logging: {
    console: { level: 'off' },
    x2d: {
      level: 'trace',
      handler() {
        return event => {
          if (event.id === EVALUATOR_ID) {
            state.schedulerLogs.push({
              level: event.level,
              msg: typeof event.msg === 'object'
                ? (event.msg.message || JSON.stringify(event.msg))
                : String(event.msg),
            });
          }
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
      () => reject(new Error('[T2D_TIMEOUT] flows:started not received in 15 s')), 15000);
    RED.events.once('flows:started', () => { clearTimeout(startupTimeout); resolve(); });
  });

  try {
    await RED.start();
    await started;

    // Wait for inject once-delay (0.1 s) + settle for async arm (db mock = no I/O)
    await new Promise(r => setTimeout(r, 1200));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(
      `[T2D] node-red ${NR_VERSION} profile=${PROFILE} | ` +
      `evaluations=${state.evaluations} schedulerLogs=${state.schedulerLogs.length}`
    );
    for (const l of state.schedulerLogs) {
      console.log(`  [LOG level=${l.level}] ${l.msg}`);
    }

    // T2D_BOOT_ZERO_EVAL: startup must not evaluate (gate intercepts)
    assert.strictEqual(state.evaluations, 0,
      `T2D_BOOT_ZERO_EVAL: startup must not evaluate; got ${state.evaluations}. ` +
      'On the base, buildZonesQuery has no gate and returns SQL.');

    // T2D_BOOT_ONE_ARM_LOG: exactly one arm log
    assert.strictEqual(state.schedulerLogs.length, 1,
      `T2D_BOOT_ONE_ARM_LOG: must have exactly one arm log; got ${state.schedulerLogs.length}. ` +
      'On the base, no arm code exists so schedulerLogs = 0.');

    // T2D_ARM_LOG_TEXT: arm log must contain the standard prefix
    const logMsg    = state.schedulerLogs[0].msg;
    const ARM_PREFIX = 'F-TZ-1: armed, next check ';
    assert.ok(logMsg.includes(ARM_PREFIX),
      `T2D_ARM_LOG_TEXT: arm log must contain "${ARM_PREFIX}"; got: ${logMsg}`);

    // T2D_NEXT_CHECK_FUTURE: next-check timestamp must be finite and future
    const tsStr = logMsg.slice(logMsg.indexOf(ARM_PREFIX) + ARM_PREFIX.length).trim();
    const tsMs  = Date.parse(tsStr);
    assert.ok(Number.isFinite(tsMs),
      `T2D_NEXT_CHECK_FINITE: next check must be a parseable timestamp; got: ${tsStr}`);
    assert.ok(tsMs > TEST_START,
      `T2D_NEXT_CHECK_FUTURE: next check must be future; got: ${tsStr}`);

    console.log('[T2D] PASS');
    process.exitCode = 0;
  } catch (err) {
    if (err.code === 'ERR_ASSERTION') {
      console.error('[T2D] FAIL: ' + err.message);
    } else {
      console.error('[T2D] ERROR: ' + (err && err.message || err));
    }
    process.exitCode = 1;
  } finally {
    clearTimeout(startupTimeout);
    try { await RED.stop(); } catch (_e) { void _e; }
    server.close();
    fs.rmSync(userDir, { recursive: true, force: true });
  }
})();
