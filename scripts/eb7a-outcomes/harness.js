'use strict';
// EB7a slice 1 test harness: profile loader, deterministic runtime clock, queue/RPC
// doubles, SQLite reopen and durable readback. Test-only: nothing here ships to a
// gateway, and nothing here reads fixture IDs or expected values.
const path = require('node:path');
const { DatabaseSync } = require('node:sqlite');
const Module = require('node:module');
const fs = require('node:fs');

const ROOT = path.resolve(__dirname, '../..');
const PROFILES = { bcm2712: 'full_raspberrypi_bcm27xx_bcm2712', bcm2709: 'full_raspberrypi_bcm27xx_bcm2709' };
const VALVE_RELATIVE = 'files/usr/share/node-red/osi-valve-control';

function valveDir(profile) {
  if (!PROFILES[profile]) throw new Error('unknown profile ' + profile);
  return path.join(ROOT, 'conf', PROFILES[profile], VALVE_RELATIVE);
}

// Load a module of the profile's osi-valve-control package. `mutate` is an in-memory
// text edit of that one file (used by the mutation gate); nothing is written to disk.
let activeMutations = {};
function setMutations(map) { activeMutations = map || {}; }

function loadValve(profile, file, mutate) {
  mutate = mutate || activeMutations[file];
  const dir = valveDir(profile);
  const full = path.join(dir, file);
  if (!mutate) return require(full);
  const source = fs.readFileSync(full, 'utf8');
  const edited = mutate(source);
  if (edited === source) throw new Error('mutation changed nothing in ' + file);
  const mod = new Module(full, module);
  mod.filename = full;
  mod.paths = Module._nodeModulePaths(dir);
  mod._compile(edited, full);
  return mod.exports;
}

const FIXTURE_EUI = '0016C001F1000001';
const FRAME_TIMED = (minutes) => ({ fPort: 2, data: Buffer.from([0x41, minutes]).toString('base64'), confirmed: false, encrypted: false,
  provenance: { source: 'local_encoder', encoder: 'strega-v1' } });
// Permanent CLOSE: the only frame executeValveAttempt accepts besides a timed OPEN.
const FRAME_CLOSE = { fPort: 1, data: 'MA==', confirmed: false, encrypted: false, provenance: { source: 'local_encoder' } };

// A runtime clock the producers accept as trusted: boot id, uptime and marker agree
// with the instant the harness sets. Same shape as the workers.test.js double.
function runtimeClock(startMs, bootId) {
  let active = startMs;
  const marker = '/tmp/eb7a-clock.json';
  const files = {
    readFileSync(file) {
      if (file === '/proc/sys/kernel/random/boot_id') return bootId + '\n';
      if (file === '/proc/uptime') return `${(active - startMs) / 1000} 0\n`;
      if (file === marker) return JSON.stringify({ boot_id: bootId, epoch_ms: startMs, uptime_ms: 0, stratum: 1 });
      throw Object.assign(new Error('missing runtime fixture path'), { code: 'ENOENT' });
    },
  };
  const clockOptions = { fs: files, bootPath: '/proc/sys/kernel/random/boot_id', uptimePath: '/proc/uptime',
    markerPath: marker, rejectionPath: '/tmp/eb7a-rejection.json', fallbackPath: '/tmp/eb7a-rejection-fallback.json' };
  return {
    at(ms) { return { clockOptions, runtimeNow() { active = ms; return ms; } }; },
    set(ms) { active = ms; },
  };
}

async function openFixture(profile) {
  const { tempDb } = loadValve(profile, 'test-helpers.js');
  const f = await tempDb();
  return f;
}

// Close the SQLite handle and open the same file again, as a restarted process would.
function reopen(f, profile) {
  const { facade } = loadValve(profile, 'test-helpers.js');
  try { f.raw.close(); } catch (_) { /* already closed */ }
  f.raw = new DatabaseSync(f.path);
  f.db = facade(f.raw);
  return f;
}

// ChirpStack transport double with direct counters. `behavior` decides each enqueue.
function transportDouble({ queue = [], enqueue, readable = true } = {}) {
  const counters = { enqueues: 0, reads: 0, flushes: 0 };
  const items = queue.map((q) => ({ ...q }));
  let n = 0;
  return {
    counters, items,
    async getDeviceQueue() {
      counters.reads += 1;
      if (!readable) throw Object.assign(new Error('queue unreadable'), { code: 'queue_unreadable' });
      return items.map((q) => ({ ...q }));
    },
    async flushDeviceQueue() { counters.flushes += 1; items.length = 0; return { statusCode: 200 }; },
    async enqueueDownlink(item) {
      counters.enqueues += 1;
      if (enqueue) return enqueue(item, counters.enqueues, items);
      n += 1;
      const id = 'queue-' + n;
      items.push({ id, fPort: item.fPort, data: item.data, isPending: false });
      return { id };
    },
  };
}

// Wrap the facade so a test can kill the process at a chosen boundary: after kill(),
// every database call throws, as the process no longer exists.
function killableDb(db) {
  let dead = false;
  const wrapper = {
    kill() { dead = true; },
    get: (...a) => { if (dead) throw new Error('process killed'); return db.get(...a); },
    all: (...a) => { if (dead) throw new Error('process killed'); return db.all(...a); },
    run: (...a) => { if (dead) throw new Error('process killed'); return db.run(...a); },
    transaction: (cb) => { if (dead) throw new Error('process killed'); return db.transaction(cb); },
  };
  return wrapper;
}

// Fail every transaction that tries to persist the given transport phase, to model local
// bookkeeping failure after a positive enqueue receipt.
function failingPhaseDb(db, phase) {
  const wrapper = {
    failures: 0,
    get: (...a) => db.get(...a), all: (...a) => db.all(...a), run: (...a) => db.run(...a),
    transaction(cb) {
      return db.transaction((tx) => cb({ ...tx, run(sql, params) {
        if (String(sql).startsWith('UPDATE valve_actuation_expectations SET transport_json=')
            && JSON.parse(params[0]).phase === phase && JSON.parse(params[0]).queue_id) {
          wrapper.failures += 1;
          throw Object.assign(new Error('disk I/O error'), { code: 'SQLITE_IOERR' });
        }
        return tx.run(sql, params);
      } }));
    },
  };
  return wrapper;
}

async function readOwnerRow(db, commandId) {
  const row = await db.get('SELECT * FROM valve_actuation_expectations WHERE command_id=?', [commandId]);
  return row || null;
}

async function ownerRows(db) {
  return db.all('SELECT * FROM valve_actuation_expectations ORDER BY rowid');
}

module.exports = { setMutations, ROOT, PROFILES, valveDir, loadValve, FIXTURE_EUI, FRAME_TIMED, FRAME_CLOSE, runtimeClock,
  openFixture, reopen, transportDouble, killableDb, failingPhaseDb, readOwnerRow, ownerRows };

// ---- evidence builders: raw durable readback only, no interpretation ----------------
const iso = (ms) => new Date(ms).toISOString();

function parseTransport(row) {
  if (!row || row.transport_json == null) return {};
  return JSON.parse(row.transport_json);
}

function identityOf(row, extra) {
  return { device_eui: row.device_eui, command_id: row.command_id, expectation_id: row.expectation_id, ...(extra || {}) };
}

// Evidence for one owner read from the database. `live` is the producer's own returned
// result (for example executeValveAttempt's), `queueRead` a same-device queue read.
function ownerEvidence(row, { live, queueRead, admission } = {}) {
  const owner = { type: 'expectation', id: row.expectation_id };
  const evidence = {
    identity: identityOf(row),
    admission: admission || { layer: 'edge', owner: { ...owner, command_id: row.command_id } },
    transport: { owner, persisted: parseTransport(row), row: { cancel_reason: row.cancel_reason == null ? null : row.cancel_reason } },
    observation: { raw_reconciliation_state: row.reconciliation_state, observed_open_at: row.observed_open_at, observed_close_at: row.observed_close_at },
    // The caller states whether a cancel result exists for this owner: null means none.
    cancellation: null,
  };
  if (live) evidence.transport.live = live;
  if (queueRead) evidence.transport.queue_read = queueRead;
  return evidence;
}

// Normalise volatile identifiers so baselines are byte-stable across runs.
function stableRow(row, idMap) {
  if (!row) return null;
  const out = {};
  for (const key of ['command_id', 'device_eui', 'commanded_at', 'commanded_duration_seconds', 'expected_close_at',
    'observed_open_at', 'observed_close_at', 'reconciliation_state', 'cancel_reason', 'trigger']) out[key] = row[key];
  out.expectation_id = idMap.get(row.expectation_id) || (idMap.set(row.expectation_id, 'owner-' + (idMap.size + 1)), idMap.get(row.expectation_id));
  const transport = parseTransport(row);
  const snapshot = transport.effect_snapshot;
  out.transport = { ...transport };
  if (snapshot) out.transport.effect_snapshot = { effect_class: snapshot.effect_class, anchor_at: snapshot.anchor_at,
    future_effect_end: snapshot.future_effect_end, queue_expires_at: snapshot.queue_expires_at, timing_contract: snapshot.timing_contract || null };
  return out;
}

Object.assign(module.exports, { iso, parseTransport, identityOf, ownerEvidence, stableRow });
