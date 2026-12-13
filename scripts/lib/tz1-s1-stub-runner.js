'use strict';
// Minimal Node-RED fixture runner for F-TZ-1 S1 stubs.
// Boots NR, fires inject (once), collects logs, runs assertions, exits.

const path = require('node:path');
const fs   = require('node:fs');
const http = require('node:http');

const INJECT_ID    = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID    = 'd7ad7b3d0c9e0b8a';
const SCHED_TAB_ID = 'c2b43a6c6e7d2c11';

module.exports = async function runStub({ tag, profile, flowsPath, schedulerPath, shimLines, assertions }) {
  const NODE_RED_PKG = process.env.OSI_X1_NODE_RED;
  if (!NODE_RED_PKG || !path.isAbsolute(NODE_RED_PKG)) {
    console.error(`[${tag}_GUARD] OSI_X1_NODE_RED must be absolute`);
    process.exit(2);
  }
  if (process.versions.node !== '20.18.3') {
    console.error(`[${tag}_GUARD] requires Node 20.18.3`);
    process.exit(2);
  }
  const nrPkg      = require(path.join(NODE_RED_PKG, 'package.json'));
  const NR_VERSION = nrPkg.version;
  if (!['3.1.15', '4.0.9'].includes(NR_VERSION)) {
    console.error(`[${tag}_GUARD] node-red ${NR_VERSION} not pinned`);
    process.exit(2);
  }

  const shippedFlows = JSON.parse(fs.readFileSync(flowsPath, 'utf8'));
  function findNode(id) {
    const n = shippedFlows.find(n => n.id === id);
    if (!n) throw new Error('[MISSING_NODE] ' + id);
    return structuredClone(n);
  }
  const scratchInject = findNode(INJECT_ID);
  scratchInject.crontab   = '';
  scratchInject.once      = true;
  scratchInject.onceDelay = 0.1;
  scratchInject.props = [
    ...(scratchInject.props || []).filter(p => p.p !== 'dailyTick'),
    { p: 'dailyTick', v: { job: 'scheduler' }, vt: 'marker' },
  ];
  const SINK_TYPE   = `x2-${tag.toLowerCase()}`;
  const evaluatorN  = findNode(EVALUATOR_ID);
  evaluatorN.wires  = [[SQLITE_ID]];
  const scratchFlow = [
    { id: SCHED_TAB_ID, type: 'tab', label: 'Scheduler', disabled: false, info: '' },
    scratchInject, evaluatorN,
    { id: SQLITE_ID, type: SINK_TYPE, z: SCHED_TAB_ID, x: 900, y: 120, wires: [] },
  ];

  const SCRATCH = path.join(process.env.OSI_X1_SCRATCH || require('node:os').tmpdir(), 't1t3-scratch');
  fs.mkdirSync(SCRATCH, { recursive: true });
  const userDir = fs.mkdtempSync(path.join(SCRATCH, `nrd-${tag.toLowerCase()}-`));

  const pkgDir = path.join(userDir, 'osi-lib');
  fs.mkdirSync(pkgDir, { recursive: true });
  fs.writeFileSync(path.join(pkgDir, 'package.json'),
    JSON.stringify({ name: 'osi-lib', version: '1.0.0', main: 'index.js' }));
  const shimCode = `'use strict';
const schedulerPath = ${JSON.stringify(schedulerPath)};
${shimLines}
`;
  fs.writeFileSync(path.join(pkgDir, 'index.js'), shimCode);
  const nmDir = path.join(userDir, 'node_modules');
  fs.mkdirSync(nmDir, { recursive: true });
  if (!fs.existsSync(path.join(nmDir, 'osi-lib')))
    fs.symlinkSync(pkgDir, path.join(nmDir, 'osi-lib'));
  fs.writeFileSync(path.join(userDir, 'package.json'),
    JSON.stringify({ private: true, dependencies: { 'osi-lib': 'file:osi-lib' } }));
  fs.writeFileSync(path.join(userDir, 'flows.json'),
    JSON.stringify(scratchFlow, null, 2));

  const RED    = require(NODE_RED_PKG);
  const server = http.createServer();
  const state  = { evaluations: 0, logs: [], errors: [] };

  RED.init(server, {
    userDir, flowFile: 'flows.json',
    httpAdminRoot: false, httpNodeRoot: false,
    functionExternalModules: true,
    externalModules: { autoInstall: false, modules: { allowInstall: false } },
    credentialSecret: `synthetic-${tag.toLowerCase()}`,
    logging: {
      console: { level: 'off' },
      x2stub: {
        level: 'trace',
        handler() {
          return event => {
            if (event.id !== EVALUATOR_ID) return;
            const msg = typeof event.msg === 'object'
              ? (event.msg.message || JSON.stringify(event.msg)) : String(event.msg);
            if (event.level <= 20) state.errors.push(msg);
            else state.logs.push(msg);
          };
        },
      },
    },
  });

  RED.nodes.registerType(SINK_TYPE, function(config) {
    RED.nodes.createNode(this, config);
    this.on('input', (_m, _s, done) => { state.evaluations++; if (done) done(); });
  });

  let tmOut;
  const started = new Promise((res, rej) => {
    tmOut = setTimeout(() => rej(new Error('[TIMEOUT] flows:started')), 15000);
    RED.events.once('flows:started', () => { clearTimeout(tmOut); res(); });
  });

  const startMs = Date.now();

  try {
    await RED.start();
    await started;
    await new Promise(r => setTimeout(r, 1200));
    for (let i = 0; i < 8; i++) await new Promise(r => setImmediate(r));

    console.log(`[${tag}] node-red ${NR_VERSION} profile=${profile} | eval=${state.evaluations} logs=${state.logs.length} errs=${state.errors.length}`);
    state.logs.forEach(l => console.log(`  [LOG] ${l}`));
    state.errors.forEach(e => console.log(`  [ERR] ${e}`));

    const assert = require('node:assert/strict');
    assertions(state, assert, startMs);
    console.log(`[${tag}] PASS`);
    process.exitCode = 0;
  } catch (err) {
    console.error(`[${tag}] ${err.code === 'ERR_ASSERTION' ? 'FAIL' : 'ERROR'}: ` + (err && err.message || err));
    process.exitCode = 1;
  } finally {
    clearTimeout(tmOut);
    try { await RED.stop(); } catch (_e) { void _e; }
    server.close();
    fs.rmSync(userDir, { recursive: true, force: true });
  }
};
