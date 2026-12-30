'use strict';
// F-TZ-1 r6 S1 test rig: the real Node-RED runtime, the shipped scheduler nodes
// and the pinned cronosjs under a deterministic fake clock.
//
// The scratch flow is a projection of the shipped flows.json: the daily inject
// with the S3 shape (no crontab, one object marker), the unchanged evaluator
// node, and sinks. It is not the S3 flow change.
//
// One Node-RED runtime per process. A test file calls run(), and each test gets
// a disarmed module, a fresh database map and its own clock position.
//
// Env: OSI_X1_NODE_RED (required), OSI_X1_PROFILE, OSI_X1_SCRATCH,
// OSI_TZ1_SCHEDULER_DIR (mutation controls), OSI_TZ1_ONLY (name filter).

const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const { createRequire } = require('node:module');

const INJECT_ID = '4b7b6d3b8d1f0d31';
const EVALUATOR_ID = 'a0a61f4b7dca1c2e';
const SQLITE_ID = 'd7ad7b3d0c9e0b8a';
const TAB_ID = 'c2b43a6c6e7d2c11';
const MAIN_ID = 'tz1-main-inject';
const SIBLING_CRONS = ['0 2 * * *', '10 2 * * *', '0 8 * * *'];
const DAY = 86400000;
const TICK_KEY = 'daily_irrigation_tick';
const ZONE_KEY = 'gateway_timezone';

const RealDate = Date;
const realImmediate = setImmediate;

// ── Fake clock ───────────────────────────────────────────────────────────────

// Wall time (`now`) and uptime (`up`) move together while time passes. set()
// moves only wall time, as a clock correction does; timers run on uptime, as
// Node's do. `settle` runs after each fired timer, for callers whose timers
// start real IO.
function installClock(startIso, settle = async () => {}) {
  let now = RealDate.parse(startIso);
  let up = 0;
  let seq = 0;
  const timers = new Map();
  const escaped = [];
  const pass = (ms) => { if (ms > 0) { now += ms; up += ms; } };

  class FakeDate extends RealDate {
    constructor(...args) { if (args.length) super(...args); else super(now); }
    static now() { return now; }
    static [Symbol.hasInstance](value) { return value instanceof RealDate; }
  }

  function add(fn, ms, args, every) {
    const id = ++seq;
    const delay = Math.max(0, Number(ms) || 0);
    timers.set(id, { id, fn, args, every: every ? Math.max(1, delay) : 0, at: up + delay });
    const handle = {
      id, ref() { return handle; }, unref() { return handle; }, hasRef() { return true; },
      refresh() { const t = timers.get(id); if (t) t.at = up + delay; return handle; },
      [Symbol.toPrimitive]() { return id; },
    };
    return handle;
  }
  const drop = (h) => { if (h !== undefined && h !== null) timers.delete(typeof h === 'object' ? h.id : h); };

  global.Date = FakeDate;
  performance.now = () => up;
  global.setTimeout = (fn, ms, ...args) => add(fn, ms, args, false);
  global.setInterval = (fn, ms, ...args) => add(fn, ms, args, true);
  global.clearTimeout = drop;
  global.clearInterval = drop;

  async function drain(turns = 12) {
    for (let i = 0; i < turns; i++) await new Promise((r) => realImmediate(r));
  }

  // Run timers until `left()` ms of uptime are used up.
  async function runFor(left) {
    await drain();
    let fired = 0;
    for (;;) {
      let next = null;
      for (const t of timers.values()) {
        if (t.at - up <= left() && (!next || t.at < next.at || (t.at === next.at && t.id < next.id))) next = t;
      }
      if (!next) break;
      if (++fired > 60000) throw new Error('fake clock: runaway timer loop at ' + new RealDate(now).toISOString());
      pass(next.at - up);
      if (next.every) next.at = up + next.every; else timers.delete(next.id);
      try { next.fn(...next.args); } catch (e) { escaped.push(e); }
      await drain(4);
      await settle();
    }
    pass(left());
    await drain();
  }
  const advanceTo = (iso) => {
    const target = typeof iso === 'number' ? iso : RealDate.parse(iso);
    return runFor(() => target - now);
  };
  const advance = (ms) => {
    const end = up + ms;
    return runFor(() => end - up);
  };

  return {
    escaped,
    drain,
    advanceTo,
    advance,
    set(iso) { now = typeof iso === 'number' ? iso : RealDate.parse(iso); },
    stall: pass, // the process is held up: time passes and no timer runs
    now: () => now,
    iso: () => new RealDate(now).toISOString(),
    intervals: () => [...timers.values()].filter((t) => t.every === 60000).length,
  };
}

// ── Database double (app_settings only) ──────────────────────────────────────

function makeDb() {
  const db = {
    rows: new Map(),
    writes: [],
    reads: 0,
    failRead: null,   // (key) => boolean
    failWrite: null,  // () => boolean
    onRead: null,     // async (key) => void
    onWrite: null,    // async () => void
    reset() {
      db.rows.clear();
      db.writes.length = 0;
      db.reads = 0;
      db.failRead = db.failWrite = db.onRead = db.onWrite = null;
    },
    tick() {
      const raw = db.rows.get(TICK_KEY);
      return raw === undefined ? null : JSON.parse(raw);
    },
  };
  db.Database = class {
    async get(sql) {
      const m = /key='([^']+)'/.exec(sql);
      if (!m) return undefined;
      db.reads++;
      if (db.onRead) await db.onRead(m[1]);
      if (db.failRead && db.failRead(m[1])) throw new Error('synthetic SQLITE_BUSY');
      const value = db.rows.get(m[1]);
      return value === undefined ? undefined : { value };
    }

    async run(sql, params) {
      assert.match(sql, /INSERT INTO app_settings \(key, value\) VALUES \('daily_irrigation_tick'/);
      db.writes.push(params[0]);
      if (db.onWrite) await db.onWrite();
      if (db.failWrite && db.failWrite()) throw new Error('synthetic SQLITE_BUSY');
      db.rows.set(TICK_KEY, params[0]);
    }

    async all() { return []; }
  };
  return db;
}

// ── Runtime boot ─────────────────────────────────────────────────────────────

async function boot({ now = '2026-07-01T00:00:00Z', siblings = false, main = false, once = false, markerVt = 'marker' } = {}) {
  const NODE_RED = process.env.OSI_X1_NODE_RED;
  if (!NODE_RED || !path.isAbsolute(NODE_RED)) {
    console.error('OSI_X1_NODE_RED must be the absolute path of the node-red package');
    process.exit(2);
  }
  const version = require(path.join(NODE_RED, 'package.json')).version;
  if (!['3.1.15', '4.0.9'].includes(version)) {
    console.error('node-red ' + version + ' is not a pinned runtime');
    process.exit(2);
  }

  const root = path.resolve(__dirname, '../..');
  const profile = process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
  const share = path.join(root, 'conf', profile, 'files/usr/share');
  const schedulerDir = process.env.OSI_TZ1_SCHEDULER_DIR || path.join(share, 'node-red/osi-daily-scheduler');
  const shipped = JSON.parse(fs.readFileSync(path.join(share, 'flows.json'), 'utf8'));
  const clone = (id) => {
    const node = shipped.find((n) => n.id === id);
    if (!node) throw new Error('missing shipped node ' + id);
    return structuredClone(node);
  };

  const inject = clone(INJECT_ID);
  Object.assign(inject, { crontab: '', repeat: '', once, onceDelay: 0.1 });
  inject.props = [
    ...inject.props.filter((p) => p.p !== 'dailyTick'),
    markerVt === 'marker'
      ? { p: 'dailyTick', v: { job: 'scheduler' }, vt: 'marker' }
      : { p: 'dailyTick', v: '{"job":"scheduler"}', vt: markerVt },
  ];
  const evaluator = clone(EVALUATOR_ID);
  evaluator.wires = [[SQLITE_ID]];

  const flow = [
    { id: TAB_ID, type: 'tab', label: 'Scheduler' },
    inject, evaluator,
    { id: SQLITE_ID, type: 'tz1-sink', z: TAB_ID, label: 'migrated', wires: [] },
  ];
  const sink = (id) => ({ id: 'sink-' + id, type: 'tz1-sink', z: TAB_ID, label: id, wires: [] });
  const cronInject = (id, crontab) => ({
    ...clone(INJECT_ID), id, z: TAB_ID, crontab, once: false, repeat: '',
    props: [{ p: 'payload' }], wires: [['sink-' + id]],
  });
  if (main) flow.push(cronInject(MAIN_ID, '00 06 * * *'), sink(MAIN_ID));
  if (siblings) {
    // The shipped crontab siblings, rewired to sinks.
    const found = shipped.filter((n) => n.type === 'inject' && n.id !== INJECT_ID && SIBLING_CRONS.includes(n.crontab));
    assert.equal(found.length, 4, 'expected the four shipped crontab siblings');
    for (const n of found) flow.push(cronInject(n.id, n.crontab), sink(n.id));
  }

  const scratch = process.env.OSI_X1_SCRATCH || os.tmpdir();
  fs.mkdirSync(scratch, { recursive: true });
  const userDir = fs.mkdtempSync(path.join(scratch, 'tz1-rig-'));
  const lib = path.join(userDir, 'osi-lib');
  fs.mkdirSync(lib);
  fs.writeFileSync(path.join(lib, 'package.json'), JSON.stringify({ name: 'osi-lib', version: '1.0.0', main: 'index.js' }));
  fs.writeFileSync(path.join(lib, 'index.js'), `module.exports = { require(name) {
  if (name === 'daily-scheduler') return { ok: true, value: require(${JSON.stringify(schedulerDir)}) };
  if (name === 'osi-db-helper') return { ok: true, value: global.__tz1db };
  return { ok: false, error: 'tz1 rig: not provided: ' + name };
} };
`);
  fs.mkdirSync(path.join(userDir, 'node_modules'));
  fs.symlinkSync(lib, path.join(userDir, 'node_modules/osi-lib'));
  fs.writeFileSync(path.join(userDir, 'package.json'), JSON.stringify({ private: true, dependencies: { 'osi-lib': 'file:osi-lib' } }));
  fs.writeFileSync(path.join(userDir, 'flows.json'), JSON.stringify(flow, null, 2));

  const db = makeDb();
  global.__tz1db = db;
  const clock = installClock(now);
  const state = { checks: [], logs: [], errors: [] };

  const RED = require(NODE_RED);
  const server = http.createServer();
  RED.init(server, {
    userDir, flowFile: 'flows.json', httpAdminRoot: false, httpNodeRoot: false,
    functionExternalModules: true,
    externalModules: { autoInstall: false, modules: { allowInstall: false } },
    credentialSecret: 'synthetic-tz1-rig',
    logging: {
      console: { level: 'off' },
      tz1: {
        level: 'info',
        handler: () => (event) => {
          if (event.id !== EVALUATOR_ID) return;
          const text = String((event.msg && event.msg.message) || event.msg);
          (event.level <= 20 ? state.errors : state.logs).push(text);
        },
      },
    },
  });
  RED.nodes.registerType('tz1-sink', function (config) {
    RED.nodes.createNode(this, config);
    this.on('input', (msg, _send, done) => {
      const source = config.id === SQLITE_ID ? 'migrated' : config.id.slice('sink-'.length);
      state.checks.push({ source, at: new RealDate(clock.now()).toISOString(), flag: msg._zoneChangeCheck === true, since: msg._makeUpSince });
      done();
    });
  });

  let up = false;
  RED.events.once('flows:started', () => { up = true; });
  let failure;
  RED.start().catch((e) => { failure = e; });
  // Start-up waits on timers of its own, so pump the fake clock until it is up.
  const deadline = RealDate.now() + 30000;
  while (!up) {
    if (failure) throw failure;
    if (RealDate.now() > deadline) throw new Error('flows:started not received');
    await clock.advance(5);
  }
  clock.set(now);
  await clock.drain(30);
  // A once:true projection emits its start-up message here, before any test.
  if (once) await clock.advance(200);

  const fromInject = createRequire(Object.keys(require.cache).find((k) => k.endsWith('/core/common/20-inject.js')));
  const cronos = fromInject('cronosjs');
  const flows = require(createRequire(path.join(NODE_RED, 'lib/red.js')).resolve('@node-red/runtime/lib/flows'));

  // Observe the module's own CronosTask: the only one whose sequence is not a
  // parsed cron expression.
  const tasks = [];
  const counts = { starts: 0, refreshes: 0 };
  // Its sequence is a plain object literal; cron expressions and date lists are class instances.
  const isOwn = (task) => Object.getPrototypeOf(task._sequence) === Object.prototype;
  const start = cronos.CronosTask.prototype.start;
  cronos.CronosTask.prototype.start = function () {
    if (isOwn(this)) { counts.starts++; if (!tasks.includes(this)) tasks.push(this); }
    return start.call(this);
  };

  const rig = {
    RED, cronos, flows, clock, db, state, counts, tasks, version, profile, isOwn,
    inject: () => RED.nodes.getNode(INJECT_ID),
    evaluator: () => RED.nodes.getNode(EVALUATOR_ID),
    marker: () => rig.inject().props.find((p) => p.p === 'dailyTick').v,
    task: () => tasks.filter((t) => t.isRunning).at(-1),
    running: () => tasks.filter((t) => t.isRunning).length,
    armedLines: () => state.logs.filter((l) => l.startsWith('F-TZ-1: armed, next check ')),
    checks: (source = 'migrated') => state.checks.filter((c) => c.source === source && !c.since),
    // Make-up checks are listed apart. A test in which one runs must name it.
    madeUp() { state.madeUpNamed = true; return state.checks.filter((c) => c.since).map((c) => c.at); },
    times: (source = 'migrated') => rig.checks(source).map((c) => c.at),
    nextRun: () => (rig.task() ? rig.task().nextRun.toISOString() : null),
    zone: (value) => (value === null ? db.rows.delete(ZONE_KEY) : db.rows.set(ZONE_KEY, value)),
    saved: (zone, firstAt = null) => db.rows.set(TICK_KEY, JSON.stringify({ v: 1, zone, firstAt })),
    // Emit the start-up message through the real inject, as once:true does.
    async arm() { rig.inject().receive(); await clock.drain(30); },
    async disarm() {
      const node = rig.inject();
      if (node && node.cronjob) node.cronjob.stop();
      await clock.drain();
    },
    // Move the wall clock with the gateway down or the module disarmed: nothing
    // due in between runs, and every cron task recomputes from the new time.
    jump(iso) { clock.set(iso); cronos.refreshSchedulerTimer(); },
    nextEvaluation: (after, source = 'migrated') => rig.checks(source).find((c) => c.at > after),
    async redeploy(type, change = (f) => f) {
      const next = change(structuredClone(flow));
      rig.dirty = true;
      let started = false;
      RED.events.once('flows:started', () => { started = true; });
      await flows.setFlows(next, null, type, true);
      // setFlows resolves before the new nodes are up. No clock time passes here,
      // so no once timer of a new inject can fire before the caller advances.
      const deadline = RealDate.now() + 15000;
      while (!started) {
        if (RealDate.now() > deadline) throw new Error('redeploy did not start');
        await clock.drain();
      }
      await clock.drain(30);
    },
    // Put the unchanged scratch flow back after a test that deployed another.
    async restoreFlow() {
      await rig.redeploy('full');
      await clock.advance(200);
      rig.dirty = false;
    },
    baseFlow: () => structuredClone(flow),
    async close() {
      try { await RED.stop(); } catch (_e) { void _e; }
      server.close();
      fs.rmSync(userDir, { recursive: true, force: true });
    },
  };
  return rig;
}

// Run named tests against one runtime. Exit 1 on an assertion, 2 on rig trouble.
async function run(file, options, define) {
  const only = process.env.OSI_TZ1_ONLY ? new RegExp(process.env.OSI_TZ1_ONLY) : null;
  const tz = process.env.TZ || 'UTC';
  process.env.TZ = tz;
  const rig = await boot(options);
  const tests = [];
  define((name, fn) => tests.push({ name, fn }), rig);
  let passed = 0;
  let failed = 0;
  let rigFailed = false;
  for (const { name, fn } of tests) {
    if (only && !only.test(name)) continue;
    const restore = [];
    const patch = (object, key, value) => {
      const had = Object.prototype.hasOwnProperty.call(object, key);
      const old = object[key];
      object[key] = value;
      const undo = () => { if (had) object[key] = old; else delete object[key]; };
      restore.push(undo);
      return undo;
    };
    try {
      process.env.TZ = 'UTC';
      rig.db.reset();
      if (rig.dirty) await rig.restoreFlow();
      await rig.disarm();
      rig.state.checks.length = rig.state.logs.length = rig.state.errors.length = 0;
      rig.tasks.length = 0;
      rig.counts.starts = rig.counts.refreshes = 0;
      rig.clock.escaped.length = 0;
      rig.state.madeUpNamed = false;
      await fn(rig, patch);
      if (!rig.state.madeUpNamed) assert.deepEqual(rig.madeUp(), [], 'a make-up check the test does not name');
      assert.deepEqual(rig.clock.escaped.map(String), [], 'an error escaped into a timer callback');
      console.log('[PASS] ' + name);
      passed++;
    } catch (error) {
      if (error?.code !== 'ERR_ASSERTION') {
        console.error('[RIG ERROR] ' + name, error);
        rigFailed = true;
        break;
      }
      console.log('[FAIL] ' + name + ': ' + error.message);
      failed++;
    } finally {
      while (restore.length) restore.pop()();
      process.env.TZ = 'UTC';
    }
  }
  await rig.disarm();
  await rig.close();
  console.log(`${path.basename(file)} node-red ${rig.version} ${rig.profile}: ${passed} passed, ${failed} failed`);
  process.exit(rigFailed ? 2 : failed ? 1 : passed ? 0 : 2);
}

module.exports = { run, boot, installClock, INJECT_ID, EVALUATOR_ID, MAIN_ID, DAY, TICK_KEY, ZONE_KEY };
