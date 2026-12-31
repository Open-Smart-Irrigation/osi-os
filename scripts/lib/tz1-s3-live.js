'use strict';
// F-TZ-1 r6 S3: the shipped scheduler chain in a real Node-RED runtime.
//
// Verbatim from the profile's flows.json: both injects, the three scheduler
// function nodes, the split node and the SQLite nodes. Real osi-lib,
// osi-daily-scheduler, osi-db-helper and node-red-node-sqlite. Changed: the
// sqlitedb path points at a scratch copy of the seed, and the actuator link and
// debug nodes are sinks, so nothing leaves the process. The clock is fake.
//
// One runtime per process. Env: OSI_X1_NODE_RED (required), OSI_X1_SQLITE_NODE
// (default: beside node-red), OSI_X1_PROFILE, OSI_X1_SCRATCH,
// OSI_TZ1_SCHEDULER_DIR (mutation controls).

const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const { createRequire } = require('node:module');
const { execFileSync } = require('node:child_process');
const { installClock } = require('./tz1-s1-rig');

const ROOT = path.resolve(__dirname, '../..');
const ID = {
  tab: 'c2b43a6c6e7d2c11', inject: '4b7b6d3b8d1f0d31', manual: '0bf07186b7b68dad',
  zonesQuery: 'a0a61f4b7dca1c2e', zonesDb: 'd7ad7b3d0c9e0b8a', split: '7ef0e7d1a5a3d9f6',
  meanQuery: 'd0b2b1c1a937e16d', meanDb: 'f4f8af0d3a4f3e5c', decide: '5f0d2b7e9b9b1b3a',
  actuator: 'b64b9e8c1a0e2c77', eventDb: '2cb3b5c1a3d0e5f7', eventDebug: '6c0c0e8f9a1b2c3d',
  scheduleDb: '3a0d9d0f1a1b2c3d', scheduleDebug: '9c8b7a6d5e4f3a21', config: '734737e846d06893',
};
const SINKS = [ID.actuator, ID.eventDebug, ID.scheduleDebug];
const RealDate = Date;
const realSetTimeout = setTimeout;
const sleep = (ms) => new Promise((resolve) => realSetTimeout(resolve, ms));

const profile = () => process.env.OSI_X1_PROFILE || 'full_raspberrypi_bcm27xx_bcm2712';
const shareDir = (name = profile()) => path.join(ROOT, 'conf', name, 'files/usr/share');
const shippedFlows = (name) => JSON.parse(fs.readFileSync(path.join(shareDir(name), 'flows.json'), 'utf8'));

const literal = (v) => (v === null ? 'NULL' : typeof v === 'number' ? String(v) : `'${String(v).replace(/'/g, "''")}'`);

async function boot({ now, zones = [1], row, zone, flow: change = (f) => f, hold = false, holdReads = false } = {}) {
  const NODE_RED = process.env.OSI_X1_NODE_RED;
  if (!NODE_RED || !path.isAbsolute(NODE_RED)) throw new Error('OSI_X1_NODE_RED must be the absolute path of the node-red package');
  const version = require(path.join(NODE_RED, 'package.json')).version;
  if (!['3.1.15', '4.0.9'].includes(version)) throw new Error('node-red ' + version + ' is not a pinned runtime');
  const sqliteNode = process.env.OSI_X1_SQLITE_NODE || path.join(NODE_RED, '..', 'node-red-node-sqlite');
  if (!fs.existsSync(path.join(sqliteNode, 'sqlite.js'))) throw new Error('node-red-node-sqlite not found: ' + sqliteNode);
  process.env.TZ = 'UTC';

  const scratch = process.env.OSI_X1_SCRATCH || os.tmpdir();
  fs.mkdirSync(scratch, { recursive: true });
  const userDir = fs.mkdtempSync(path.join(scratch, 'tz1-s3-'));
  const dbFile = path.join(userDir, 'farming.db');

  // ── Database ───────────────────────────────────────────────────────────────
  const sql = (text) => execFileSync('sqlite3', ['-cmd', '.timeout 5000', dbFile], { input: text, encoding: 'utf8' });
  const rows = (query) => {
    const out = execFileSync('sqlite3', ['-cmd', '.timeout 5000', '-json', dbFile, query], { encoding: 'utf8' }).trim();
    return out ? JSON.parse(out) : [];
  };
  sql(fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8'));
  sql(`INSERT INTO users(id,username,password_hash,user_uuid,created_at,role) VALUES(1,'u','h','synthetic-actor','2026-01-01','researcher');`);
  for (const id of zones) {
    sql(`INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(${id},'Zone ${id}',1,'synthetic-zone-${id}','0016C001F1000001');
      INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
        VALUES(${id},'SWT_1',30,20,1,'fixed',1,'2026-01-01T00:00:00.000Z');
      INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
        ('A8404100000000${id}1','Valve ${id}','STREGA_VALVE',1,${id},'2026-01-01','2026-01-01'),
        ('A8404100000000${id}2','Probe ${id}','KIWI_SENSOR',1,${id},'2026-01-01','2026-01-01');`);
  }
  const setting = (key, value) => sql(value === null
    ? `DELETE FROM app_settings WHERE key=${literal(key)};`
    : `INSERT INTO app_settings(key,value) VALUES(${literal(key)},${literal(value)}) ON CONFLICT(key) DO UPDATE SET value=excluded.value;`);
  if (row !== undefined) setting('daily_irrigation_tick', JSON.stringify({ v: 1, zone: row, firstAt: null }));
  if (zone !== undefined) setting('gateway_timezone', zone);

  // ── Module loading: the real osi-lib over the shipped modules ──────────────
  const modules = path.join(shareDir(), 'node-red');
  const base = path.join(userDir, 'lib-base');
  fs.mkdirSync(path.join(base, 'osi-db-helper'), { recursive: true });
  fs.symlinkSync(process.env.OSI_TZ1_SCHEDULER_DIR || path.join(modules, 'osi-daily-scheduler'), path.join(base, 'osi-daily-scheduler'));
  for (const name of ['osi-scheduler-mean-query', 'osi-irrigation-policy']) fs.symlinkSync(path.join(modules, name), path.join(base, name));
  // The shipped helper, bound to the scratch database. Reads can be held, and
  // pending operations are counted so the fake clock can wait for them.
  fs.writeFileSync(path.join(base, 'osi-db-helper/index.js'), `'use strict';
const real = require(${JSON.stringify(path.join(modules, 'osi-db-helper'))});
const io = global.__tz1live;
module.exports = { ...real,
isolatedFarmingTransaction: (executor) => (io.failSaves-- > 0 ? Promise.reject(new Error('synthetic SQLITE_FULL'))
  : io.track(new real.Database(io.dbFile).transaction(executor))), // else on the real farm database
Database: class {
  constructor() { this.db = new real.Database(io.dbFile); }
  async get(...args) { if (io.gate) await io.gate; return io.track(this.db.get(...args)); }
  async run(...args) { return io.track(this.db.run(...args)); }
} };
`);
  process.env.OSI_LIB_BASE = base;
  fs.mkdirSync(path.join(userDir, 'node_modules'));
  const dependencies = {};
  for (const [name, target] of [['osi-lib', path.join(modules, 'osi-lib')], ['node-red-node-sqlite', sqliteNode]]) {
    fs.symlinkSync(target, path.join(userDir, 'node_modules', name));
    dependencies[name] = 'file:' + target;
  }
  fs.writeFileSync(path.join(userDir, 'package.json'), JSON.stringify({ private: true, dependencies }));

  const io = {
    dbFile, pending: 0, activity: 0, gate: null, release: null, failSaves: 0,
    async track(promise) { io.pending++; try { return await promise; } finally { io.pending--; } },
  };
  if (holdReads) io.gate = new Promise((resolve) => { io.release = () => { io.gate = null; resolve(); }; });
  global.__tz1live = io;

  // ── Flow: the shipped nodes ────────────────────────────────────────────────
  const shipped = shippedFlows();
  const flow = change(Object.values(ID).map((id) => {
    const node = shipped.find((n) => n.id === id);
    if (!node) throw new Error('missing shipped node ' + id);
    if (SINKS.includes(id)) return { id, type: 'tz1-sink', z: ID.tab, wires: [] };
    if (id === ID.config) return { ...node, db: dbFile };
    return structuredClone(node);
  }));
  fs.writeFileSync(path.join(userDir, 'flows.json'), JSON.stringify(flow, null, 2));

  // Real quiescence: wait for database operations, and after flow messages
  // until no node has sent or received for a moment.
  // Each native SQLite node has one outgoing wire. Its callback sends one
  // result, even for an empty query. Do not advance time while it is pending.
  const sqlNodes = new Set([ID.zonesDb, ID.meanDb, ID.eventDb, ID.scheduleDb]);
  let settled = 0;
  async function settle() {
    const limit = RealDate.now() + 15000;
    for (;;) {
      if (RealDate.now() > limit) throw new Error('flow did not settle, pending SQL: ' + io.pending);
      await sleep(0);
      if (io.pending) { await sleep(1); continue; }
      if (io.activity === settled) return;
      settled = io.activity;
      await sleep(30);
    }
  }

  const clock = installClock(now, settle);
  const state = { evaluations: [], decisions: [], commands: [], logs: [], warnings: [], errors: [], markers: [], held: [], hold };
  const stamp = () => new RealDate(clock.now()).toISOString();

  const RED = require(NODE_RED);
  const server = http.createServer();
  RED.init(server, {
    userDir, flowFile: 'flows.json', httpAdminRoot: false, httpNodeRoot: false,
    functionExternalModules: true,
    externalModules: { autoInstall: false, modules: { allowInstall: false } },
    credentialSecret: 'synthetic-tz1-s3',
    logging: {
      console: { level: 'off' },
      tz1: {
        level: 'info',
        handler: () => (event) => {
          if (!event.id) return;
          const text = String((event.msg && event.msg.message) || event.msg);
          if (event.level <= 20) state.errors.push(text);
          else if (event.level <= 30) state.warnings.push(text);
          else state.logs.push(text);
        },
      },
    },
  });
  RED.nodes.registerType('tz1-sink', function (config) {
    RED.nodes.createNode(this, config);
    this.on('input', (msg, _send, done) => {
      if (config.id === ID.actuator) state.commands.push({ at: stamp(), msg });
      done();
    });
  });
  RED.hooks.add('preRoute.tz1', (event) => {
    io.activity++;
    if (sqlNodes.has(event.source.node.id)) io.pending--;
    if (event.source.node.id !== ID.inject) return undefined;
    state.markers.push(event.msg);
    if (!state.hold) return undefined;
    state.held.push(event.msg);
    return false;
  });
  RED.hooks.add('onReceive.tz1', (event) => {
    io.activity++;
    if (sqlNodes.has(event.destination.id)) io.pending++;
    const msg = event.msg;
    if (event.destination.id === ID.zonesDb) state.evaluations.push(stamp());
    if (event.destination.id === ID.decide) {
      state.decisions.push({ at: stamp(), zone: msg.zone.zone_id, flag: msg._zoneChangeCheck === true });
    }
  });

  let up = false;
  RED.events.once('flows:started', () => { up = true; });
  let failure;
  RED.start().catch((e) => { failure = e; });
  // Start-up waits on timers of its own, so pump the fake clock until it is up.
  // The clock is not wound back afterwards: that would leave the inject's once
  // timer beyond reach, so boot at a time well away from a check.
  const deadline = RealDate.now() + 30000;
  while (!up) {
    if (failure) throw failure;
    if (RealDate.now() > deadline) throw new Error('flows:started not received');
    await clock.advance(5);
    await sleep(5);
  }

  const fromInject = createRequire(Object.keys(require.cache).find((k) => k.endsWith('/core/common/20-inject.js')));
  const cronos = fromInject('cronosjs');
  const flows = require(createRequire(path.join(NODE_RED, 'lib/red.js')).resolve('@node-red/runtime/lib/flows'));
  // The module's own CronosTask: the only one whose sequence is a plain object.
  const tasks = [];
  const counts = { starts: 0 };
  const start = cronos.CronosTask.prototype.start;
  cronos.CronosTask.prototype.start = function () {
    if (Object.getPrototypeOf(this._sequence) === Object.prototype) {
      counts.starts++;
      if (!tasks.includes(this)) tasks.push(this);
    }
    return start.call(this);
  };
  // The inject's once timer (0.1 s) emits the start-up message.
  await clock.advance(200);

  const live = {
    RED, ID, clock, flows, io, state, counts, tasks, version, rows, setting,
    inject: () => RED.nodes.getNode(ID.inject),
    receiver: () => RED.nodes.getNode(ID.zonesQuery),
    manual: () => RED.nodes.getNode(ID.manual),
    running: () => tasks.filter((t) => t.isRunning),
    armedLines: () => state.logs.filter((l) => l.startsWith('F-TZ-1: armed, next check ')),
    async settle() { await clock.drain(); await settle(); },
    // Give this boot a valid time marker, written now. The real clock check
    // reads it, so a later correction makes it invalid again.
    confirmClock() {
      const files = {
        '/proc/sys/kernel/random/boot_id': () => 'synthetic-boot\n',
        '/proc/uptime': () => (performance.now() / 1000).toFixed(3) + ' 0.00\n',
        '/var/run/osi-irrigation-clock.json': ((marker) => () => marker)(JSON.stringify({
          boot_id: 'synthetic-boot', epoch_ms: clock.now(), uptime_ms: Math.floor(performance.now()), stratum: 3,
        })),
      };
      const read = live.realRead || (live.realRead = fs.readFileSync);
      fs.readFileSync = (file, ...args) => (files[file] ? files[file]() : read(file, ...args));
    },
    // A sensor reading ten minutes old at `at`, for every zone, then run past it.
    async check(at, kpa = 50) {
      await clock.advanceTo(RealDate.parse(at) - 60000);
      live.reading(new RealDate(RealDate.parse(at) - 600000).toISOString(), kpa);
      await clock.advanceTo(RealDate.parse(at) + 5000);
    },
    // One check writes one row per zone, in whatever order the split messages
    // finish, so order by zone within each check. (created_at is SQLite's own
    // clock, not the fake one.)
    events() {
      const all = rows('SELECT irrigation_zone_id AS zone, action, reason FROM irrigation_events ORDER BY id');
      const out = [];
      for (let i = 0; i < all.length; i += zones.length) out.push(...all.slice(i, i + zones.length).sort((a, b) => a.zone - b.zone));
      return out;
    },
    reading(at, kpa = 50, ids = zones) {
      for (const id of ids) sql(`INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES('A8404100000000${id}2','${at}',${kpa});`);
    },
    triggered: (id) => rows(`SELECT last_triggered_at AS at FROM irrigation_schedules WHERE irrigation_zone_id=${id}`)[0].at,
    // An opening of the valve of one zone; the defaults are those of one that no command explains.
    opened: (id, at, seconds = -1, until = '') => sql(`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at)
      VALUES('synthetic-${id}-${at}','A8404100000000${id}1','${at}',${seconds},'${until}','unknown','${at}');`),
    lastTriggered: (id, value) => sql(`UPDATE irrigation_schedules SET last_triggered_at=${literal(value)} WHERE irrigation_zone_id=${id};`),
    async redeploy(type, change2 = (f) => f) {
      const next = change2(structuredClone(flow));
      let started = false;
      RED.events.once('flows:started', () => { started = true; });
      await flows.setFlows(next, null, type, true);
      const limit = RealDate.now() + 15000;
      while (!started) {
        if (RealDate.now() > limit) throw new Error('redeploy did not start');
        await live.settle();
      }
      await live.settle();
    },
    async close() {
      try { await RED.stop(); } catch (_e) { void _e; }
      server.close();
      fs.rmSync(userDir, { recursive: true, force: true });
    },
  };
  await live.settle();
  return live;
}

module.exports = { boot, ROOT, ID, shareDir, shippedFlows, profile };
