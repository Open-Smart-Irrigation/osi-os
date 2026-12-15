#!/usr/bin/env node
'use strict';
// baseline-existing-db.js - the second sanctioned schema-bookkeeping tool
// alongside scripts/restamp-fingerprints.js. It stamps a pre-ledger device at
// the highest migration version N whose reference(N) the live schema
// semantically matches, tolerating forward drift and the named allowlist.
//
// Guardrails: refuses a missing DB path; on any gate failure prints classified
// diffs and stamps nothing. It never does DDL, application-data writes,
// backups, or applyPending.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { cliRunner, nodeSqliteRunner } = require('../lib/osi-migrate/runner-iface');
const { bootstrapFresh, applyPending } = require('../lib/osi-migrate');
const { syncFingerprints } = require('../lib/osi-migrate/runner');
const { ensureLedger, successInsertSql } = require('../lib/osi-migrate/ledger');
const { loadMigrationCorpus, resolveCorpus, materializeMigrations } = require('../lib/osi-migrate/migrations-loader');
const { snapshotSchema, compareSchemas, FAILING_CLASSES } = require('./semantic-schema-compare');

const REPO = path.resolve(__dirname, '..');
const DEFAULT_MIGRATIONS_DIR = path.join(REPO, 'database/migrations/ordered');
const APP_VERSION = 'baseline-existing-db';
const PERSISTENT_RUNNER_ENV = 'OSI_BASELINE_RUNNER';
const runnerFactoryIds = new WeakMap();
let nextRunnerFactoryId = 1;

function resolveRunner(options = {}) {
  if (options.runnerFactory) {
    if (!runnerFactoryIds.has(options.runnerFactory)) {
      runnerFactoryIds.set(options.runnerFactory, nextRunnerFactoryId++);
    }
    return { factory: options.runnerFactory, key: `custom-${runnerFactoryIds.get(options.runnerFactory)}` };
  }
  if (process.env[PERSISTENT_RUNNER_ENV] === 'node-sqlite') {
    return { factory: nodeSqliteRunner, key: 'node-sqlite' };
  }
  return { factory: cliRunner, key: 'cli' };
}

// --- Reference chain cache -------------------------------------------------
// The candidate scan below needs reference(N) - "a fresh DB with exactly
// migrations 1..N applied" - for potentially every N from 1..head in one
// runBaseline() call (worst case: nothing matches, or --report walks every
// N). The naive approach rebuilds reference(N) from scratch per candidate,
// which independently replays migrations 1..N through bootstrapFresh() every
// time - O(head) rebuilds, each itself O(N) migrations with the runner's own
// per-migration fingerprint recompute, i.e. an O(head^3)-ish blowup as head
// grows (measured: a single N=45 bootstrap already costs ~107s; a top-down
// scan that reaches low N redoes that cost dozens of times).
//
// Fix: build ONE reference chain per migrationsDir, incrementally - apply
// migration 1, snapshot; apply migration 2, snapshot; ... up to head - reusing
// the SAME growing database and letting applyPending's own "already applied,
// skip" ledger logic do the incremental work. This issues the exact same
// bootstrapFresh()/applyPending() calls (same fingerprint stamping, same
// postflight, same everything) the runner would make for a real bootstrap -
// it just makes each one ONCE instead of redundantly once per candidate.
// Memoized at module scope (keyed by resolved migrationsDir and runner mode)
// because the chain is a pure function of the migration files and runner
// semantics on disk: safe to reuse
// across multiple runBaseline()/buildReference() calls within one process
// run (e.g. the whole test file), and a no-op difference for the normal
// CLI path, which only ever calls runBaseline() once per process.
const referenceChains = new Map();

function getChainState(migrationsDir, scratchRoot, runnerOptions = {}) {
  const corpus = resolveCorpus(migrationsDir, runnerOptions.corpus);
  const runner = resolveRunner(runnerOptions);
  const key = `${corpus.dir}\0${corpus.identity}\0${runner.key}`;
  let state = referenceChains.get(key);
  if (!state) {
    const dir = fs.mkdtempSync(path.join(scratchRoot, 'ref-chain-'));
    state = { dir, corpus, entries: corpus.migrations, workingDb: path.join(dir, 'working.db'),
      bootstrapped: false, nextIdx: 0, byVersion: new Map(), runner: null,
      runnerFactory: runner.factory, chain: Promise.resolve() };
    referenceChains.set(key, state);
  }
  return state;
}

function ensureReferenceUpTo(state, n) {
  const run = state.chain.then(async () => {
    if (!state.runner) state.runner = state.runnerFactory(state.workingDb);
    while (state.nextIdx < state.entries.length) {
      const entry = state.entries[state.nextIdx];
      if (entry.version > n) break;
      // stepRoot holds only this step's materialized 1..N migration subset.
      // The working DB, its backups and the published ref-NNNN.db files live
      // in state.dir, so the subset is removed as soon as the step's runner
      // call returns or throws (gateway /tmp is RAM).
      const stepRoot = fs.mkdtempSync(path.join(state.dir, 'subset-'));
      try {
        const subset = path.join(stepRoot, 'migrations');
        const corpus = materializeMigrations(subset, state.entries.slice(0, state.nextIdx + 1)
          .map((m) => ({ corpus: state.corpus, name: m.name })));
        const opts = { migrationsDir: subset, corpus, appVersion: 'stage0-reference', writersStopped: true };
        if (!state.bootstrapped) { await bootstrapFresh(state.runner, opts); state.bootstrapped = true; }
        else await applyPending(state.runner, opts);
      } finally {
        fs.rmSync(stepRoot, { recursive: true, force: true });
      }
      const snap = await snapshotSchema(state.runner);
      const savedPath = path.join(state.dir, `ref-${String(entry.version).padStart(4, '0')}.db`);
      fs.copyFileSync(state.workingDb, savedPath);
      state.byVersion.set(entry.version, { dbPath: savedPath, snap });
      state.nextIdx++;
    }
  });
  state.chain = run.catch(async () => {
    if (state.runner) await state.runner.close();
    state.runner = null;
    for (const suffix of ['', '-wal', '-shm', '-journal']) fs.rmSync(state.workingDb + suffix, { force: true });
    if (state.nextIdx > 0) fs.copyFileSync(state.byVersion.get(state.entries[state.nextIdx - 1].version).dbPath, state.workingDb);
    state.bootstrapped = state.nextIdx > 0;
  });
  return run;
}

async function referenceSnapshot(migrationsDir, n, scratchRoot, runnerOptions = {}) {
  const state = getChainState(migrationsDir, scratchRoot, runnerOptions);
  if (!state.entries.some((m) => m.version === n)) throw new TypeError(`reference version ${n} has no migration file`);
  await ensureReferenceUpTo(state, n);
  return state.byVersion.get(n).snap;
}

// reference(N): a DB with exactly migrations 1..n applied (same runner calls,
// same fingerprint stamping as a real bootstrap - see the chain cache above).
// Backed by the shared incremental chain, so repeat calls for a version
// already reached (by this call or an earlier one, e.g. while computing
// head) are a cache hit, not a rebuild. External contract unchanged: still
// takes (migrationsDir, n, scratchRoot) and returns a dbPath. STRICT: throws
// if n has no migration file (interior gap, or n > the last present
// version) - see the comment above referenceSnapshot() for why (the live
// runner's drift-grace path depends on this).
//
// Callers: reconcile-ledger-numbering.js's buildReferenceAt, runBaseline()
// below, and lib/osi-migrate/runner.js's isBootOwnedTriggerBodyDrift (the
// live runner's drift-grace path, reached from applyPending/verifyHead) -
// the only one of the three that can hand this a version with no file, and
// the reason this function must stay strict rather than resolve gaps
// itself.
async function buildReference(migrationsDir, n, scratchRoot, runnerOptions = {}) {
  const state = getChainState(migrationsDir, scratchRoot, runnerOptions);
  if (!state.entries.some((m) => m.version === n)) throw new TypeError(`reference version ${n} has no migration file`);
  await ensureReferenceUpTo(state, n);
  return state.byVersion.get(n).dbPath;
}

// reference(applied set) (#759): a DB with exactly the migrations of
// <appliedVersions> applied, for a ledger that is not a contiguous prefix of
// the corpus. A foreign-numbered gateway whose ledger was renumbered has, for
// example, 1..80 and 84 applied (84 ran first, under the old line's own
// number) and then 81 once the main deploy starts filling the gap; its applied
// head is 84, yet 82 and 83 never ran. reference(84) would contain them, so it
// cannot describe that database.
//
// Built as reference(P), P being the end of the corpus's leading run whose
// versions are all applied (the shared chain's cached copy, never modified),
// plus the applied versions above P, applied by the runner on a private copy
// in version order. When the applied set is a contiguous prefix this is
// buildReference(P) itself, so an in-order ledger gets exactly the reference
// it always had. STRICT, like buildReference: an applied version with no
// migration file, or no applied prefix at all, throws.
//
// Memoized per chain (corpus and runner mode) and applied set: the result is
// a pure function of both, and a deploy reaches it at most twice (the drift
// preflight and verifyHead).
const appliedSetReferences = new Map();

function appliedReferencePlan(entries, appliedVersions) {
  const versions = [...new Set(Array.from(appliedVersions, Number))].sort((a, b) => a - b);
  const known = new Set(entries.map((m) => m.version));
  for (const v of versions) {
    if (!Number.isInteger(v) || !known.has(v)) throw new TypeError(`applied version ${v} has no migration file`);
  }
  const applied = new Set(versions);
  let prefixHead = 0;
  for (const m of entries) {
    if (!applied.has(m.version)) break;
    prefixHead = m.version;
  }
  if (prefixHead === 0) throw new TypeError('the applied set has no applied prefix to build a reference from');
  return { versions, prefixHead, extras: versions.filter((v) => v > prefixHead) };
}

// The schema objects a migration creates, drops or alters, as "<type> <name>"
// ("column <table>.<column>" for ADD/DROP/RENAME COLUMN). Comments and string
// literals are blanked first, so a trigger body that only reads a table does
// not name it.
function migrationObjectNames(sql) {
  const src = String(sql)
    .replace(/--[^\n]*/g, ' ')
    .replace(/\/\*[\s\S]*?\*\//g, ' ')
    .replace(/'(?:[^']|'')*'/g, "''");
  const id = '["`\\[]?([A-Za-z0-9_]+)["`\\]]?';
  const names = new Set();
  const created = new RegExp(`\\b(?:CREATE|DROP)\\s+(?:TEMP(?:ORARY)?\\s+)?(?:UNIQUE\\s+)?(TABLE|INDEX|TRIGGER|VIEW)\\s+(?:IF\\s+(?:NOT\\s+)?EXISTS\\s+)?${id}`, 'gi');
  for (const m of src.matchAll(created)) names.add(`${m[1].toLowerCase()} ${m[2].toLowerCase()}`);
  const altered = new RegExp(`\\bALTER\\s+TABLE\\s+${id}\\s+(ADD|DROP|RENAME)\\s+(?:COLUMN\\s+)?(TO\\s+)?${id}(?:\\s+TO\\s+${id})?`, 'gi');
  for (const m of src.matchAll(altered)) {
    const table = m[1].toLowerCase();
    if (m[2].toUpperCase() === 'RENAME' && m[3]) {
      names.add(`table ${table}`);
      names.add(`table ${m[4].toLowerCase()}`);
    } else {
      names.add(`column ${table}.${m[4].toLowerCase()}`);
      if (m[5]) names.add(`column ${table}.${m[5].toLowerCase()}`);
    }
  }
  return names;
}

// The reference applies the out-of-order versions after the prefix, in
// version order; the gateway may have run them before versions below them
// (#762). The two orders give the same schema unless two of those migrations
// touch the same object. The ledger keeps no reliable history of the order,
// so every out-of-order version is checked against every lower version of
// the corpus, and a shared object refuses: the reference cannot then be
// proven to be what the gateway ran.
function assertOrderIndependent(entries, extras) {
  const names = new Map(entries.map((m) => [m.version, migrationObjectNames(m.sql)]));
  for (const extra of extras) {
    const own = names.get(extra);
    for (const m of entries) {
      if (m.version >= extra) break;
      const shared = [...own].filter((n) => names.get(m.version).has(n));
      if (shared.length) {
        const e = new Error(`applied migration ${extra} ran out of version order and touches ${shared.join(', ')}, as migration ${m.version} does; the reference cannot follow the order the gateway ran them in`);
        e.code = 'ERR_REFERENCE_ORDER';
        throw e;
      }
    }
  }
}

async function buildReferenceForApplied(migrationsDir, appliedVersions, scratchRoot, runnerOptions = {}) {
  const state = getChainState(migrationsDir, scratchRoot, runnerOptions);
  const plan = appliedReferencePlan(state.entries, appliedVersions);
  if (plan.extras.length === 0) return buildReference(migrationsDir, plan.prefixHead, scratchRoot, runnerOptions);
  assertOrderIndependent(state.entries, plan.extras);
  const key = `${state.dir}\0${plan.versions.join(',')}`;
  let pending = appliedSetReferences.get(key);
  if (!pending) {
    pending = (async () => {
      await ensureReferenceUpTo(state, plan.prefixHead);
      const dir = fs.mkdtempSync(path.join(state.dir, 'applied-'));
      const dbPath = path.join(dir, 'reference.db');
      fs.copyFileSync(state.byVersion.get(plan.prefixHead).dbPath, dbPath);
      const subset = path.join(dir, 'migrations');
      const applied = new Set(plan.versions);
      const runner = state.runnerFactory(dbPath);
      try {
        const corpus = materializeMigrations(subset, state.entries.filter((m) => applied.has(m.version))
          .map((m) => ({ corpus: state.corpus, name: m.name })));
        await applyPending(runner, { migrationsDir: subset, corpus, appVersion: 'stage0-reference', writersStopped: true });
      } finally {
        await runner.close();
        fs.rmSync(subset, { recursive: true, force: true });
      }
      return dbPath;
    })();
    appliedSetReferences.set(key, pending);
    pending.catch(() => appliedSetReferences.delete(key));
  }
  return pending;
}

// The triggers a migration drops and recreates, by name: "DROP TRIGGER [IF
// EXISTS] x" followed by "CREATE TRIGGER x". Comments and string literals are
// blanked first, as in migrationObjectNames.
function recreatedTriggerNames(sql) {
  const src = String(sql)
    .replace(/--[^\n]*/g, ' ')
    .replace(/\/\*[\s\S]*?\*\//g, ' ')
    .replace(/'(?:[^']|'')*'/g, "''");
  const id = '["`\\[]?([A-Za-z0-9_]+)["`\\]]?';
  const drops = new Map();
  for (const m of src.matchAll(new RegExp(`\\bDROP\\s+TRIGGER\\s+(?:IF\\s+EXISTS\\s+)?${id}`, 'gi'))) {
    const name = m[1].toLowerCase();
    if (!drops.has(name)) drops.set(name, m.index);
  }
  const recreated = new Set();
  for (const m of src.matchAll(new RegExp(`\\bCREATE\\s+(?:TEMP(?:ORARY)?\\s+)?TRIGGER\\s+${id}`, 'gi'))) {
    const name = m[1].toLowerCase();
    if (drops.has(name) && drops.get(name) < m.index) recreated.add(name);
  }
  return recreated;
}

// #758: the boot node rewrites every boot-managed trigger on each start, so on a
// gateway that has booted the body of such a trigger records what its own
// version's boot node wrote, not which migrations ran. A stock 0.7.0 gateway's
// boot node writes twelve bodies that differ from reference(17), and migration
// 0058 drops and recreates all twelve unconditionally. A changed body is
// therefore excused only when (a) the trigger is boot-managed (not in
// MIGRATION_OWNED_TRIGGERS, the set the runner's own drift grace uses) and (b) a
// migration above the candidate N that the deploy will go on to apply drops and
// recreates it, so whatever body the live database holds is replaced before it
// matters. A missing trigger, any other object, a migration-owned trigger, or a
// boot-managed trigger no later migration recreates still fails.
function excuseRecreatedBootTriggers(res, refSnap, migrations, n) {
  const changedTriggers = res.diffs.filter((d) => d.kind === 'trigger' && d.class === 'changed');
  if (changedTriggers.length === 0) return res;
  const { MIGRATION_OWNED_TRIGGERS } = require('./verify-runtime-schema-parity');
  const recreatedLater = new Set();
  for (const m of migrations) {
    if (m.version > n) for (const name of recreatedTriggerNames(m.sql)) recreatedLater.add(name);
  }
  const diffs = res.diffs.map((d) => {
    if (d.kind !== 'trigger' || d.class !== 'changed') return d;
    const name = d.name.toLowerCase();
    if (!(d.name in refSnap.triggers) || MIGRATION_OWNED_TRIGGERS.has(d.name) || !recreatedLater.has(name)) return d;
    return { ...d, class: 'tolerated_boot_trigger', detail: `boot-managed trigger body differs from reference(${n}); a later migration recreates it` };
  });
  const failingCount = diffs.filter((d) => FAILING_CLASSES.has(d.class)).length;
  return { ok: failingCount === 0, diffs, failingCount };
}

function summarize(diffs) {
  return diffs.map((d) => `${d.class}:${d.kind}:${d.name}`).join(', ') || 'none';
}

function printDiffs(log, label, diffs) {
  log(`[baseline] ${label}:`);
  for (const d of diffs) log(`  [${d.class}] ${d.kind} ${d.name} - ${d.detail}`);
}

async function stamp(dbPath, migrations, n) {
  const runner = cliRunner(dbPath);
  await ensureLedger(runner);
  const inserts = migrations
    .filter((m) => m.version <= n)
    .map((m) => successInsertSql({
      version: m.version,
      name: m.name,
      checksum: m.checksum,
      appVersion: APP_VERSION,
      backupPath: '',
    }));
  await runner.exec(`BEGIN IMMEDIATE;\n${inserts.join('\n')}\nCOMMIT;`);
  await syncFingerprints(runner);
}

// runBaseline's scratch root: one per process, removed at exit (#448; on a
// gateway os.tmpdir() is RAM), as the ledger reconciler does. It must outlive
// each call, because referenceChains keeps paths inside it. A signal or a kill
// skips 'exit' and leaves the directory behind.
let baselineScratchRoot = null;
function getBaselineScratchRoot() {
  if (baselineScratchRoot) return baselineScratchRoot;
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-baseline-'));
  process.once('exit', () => {
    try { fs.rmSync(dir, { recursive: true, force: true }); } catch (e) { console.error(`[baseline] could not remove ${dir}: ${e && e.message ? e.message : e}`); }
  });
  baselineScratchRoot = dir;
  return dir;
}

async function runBaseline({ dbPath, version = null, report = false, migrationsDir = DEFAULT_MIGRATIONS_DIR, log = console.error, runnerFactory = null }) {
  if (!dbPath) throw new Error('usage: baseline-existing-db.js <path-to-farming.db> [--version N] [--report]');
  if (!fs.existsSync(dbPath)) {
    throw new Error(`refusing: database file does not exist: ${dbPath}`);
  }
  const corpus = loadMigrationCorpus(migrationsDir);
  const migrations = corpus.migrations;
  const head = migrations[migrations.length - 1].version;
  if (version !== null && (!Number.isInteger(version) || version < 1 || version > head)) {
    throw new Error(`--version must be an integer in 1..${head}`);
  }
  // buildReference/referenceSnapshot are strict (see their comments): every
  // version reaching them must be a real migration file. head, above, always
  // is (it's a migration's own .version). An explicit --version must be
  // checked too - the range check alone accepts a gap number (e.g. this
  // branch's own missing 0059) that has no file behind it.
  if (version !== null && !migrations.some((m) => m.version === version)) {
    throw new Error(`--version ${version} has no migration file at that version (gap in ${migrationsDir})`);
  }

  const scratchRoot = getBaselineScratchRoot();
  const liveSnap = await snapshotSchema(cliRunner(dbPath));
  const runnerOptions = { runnerFactory, corpus };
  const headSnap = await referenceSnapshot(migrationsDir, head, scratchRoot, runnerOptions);

  // Only scan versions that actually have a migration file. Walking every
  // bare integer down from head (the old behaviour) hit referenceSnapshot()
  // with version numbers that fall in a gap (e.g. this branch's own missing
  // 0059) and, before the resolvePresentVersion() fix above existed, threw;
  // scanning real versions only also avoids reporting a "matched" version
  // number that isn't backed by any file, and avoids redundant duplicate
  // comparisons against the same resolved snapshot. On a contiguous tree
  // (main) this is exactly [head, head-1, ..., 1] - identical to before.
  const candidates = version !== null ? [version] : migrations.map((m) => m.version).slice().reverse();
  const tried = [];
  let matched = null;
  for (const n of candidates) {
    const refSnap = n === head
      ? headSnap
      : await referenceSnapshot(migrationsDir, n, scratchRoot, runnerOptions);
    const res = excuseRecreatedBootTriggers(compareSchemas(liveSnap, refSnap, headSnap), refSnap, migrations, n);
    tried.push({ n, res });
    const failing = res.diffs.filter((d) => FAILING_CLASSES.has(d.class));
    const tolerated = res.diffs.filter((d) => !FAILING_CLASSES.has(d.class));
    log(res.ok
      ? `[baseline] N=${n}: PASS${tolerated.length ? ` (tolerated: ${summarize(tolerated)})` : ''}`
      : `[baseline] N=${n}: FAIL (${failing.length} failing: ${summarize(failing)})`);
    if (res.ok && matched === null) {
      matched = n;
      if (!report) break;
    }
  }
  if (matched === null) {
    const best = tried.slice().sort((a, b) => a.res.failingCount - b.res.failingCount)[0];
    log('[baseline] NO VERSION MATCHES - refusing to stamp.');
    printDiffs(log, `diff at N=${tried[0].n}`, tried[0].res.diffs);
    if (best.n !== tried[0].n) {
      printDiffs(log, `best-scoring candidate N=${best.n} (${best.res.failingCount} failing)`, best.res.diffs);
    }
    return { matched: null, tried };
  }
  if (report) {
    log(`[baseline] report mode: best match N=${matched}; nothing stamped`);
    return { matched, tried };
  }
  await stamp(dbPath, migrations, matched);
  log(`[baseline] stamped versions 1..${matched} (checksums from CHECKSUMS.json, app_version='${APP_VERSION}') and synced fingerprints.`);
  log('[baseline] next: Stage 1 applyPending (writers stopped) carries the device to head.');
  return { matched, tried };
}

function parseArgs(argv) {
  const opts = { dbPath: null, version: null, report: false, migrationsDir: DEFAULT_MIGRATIONS_DIR };
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === '--version') opts.version = Number(argv[++i]);
    else if (a === '--report') opts.report = true;
    else if (a === '--migrations-dir') opts.migrationsDir = path.resolve(argv[++i] || '');
    else if (!opts.dbPath) opts.dbPath = a;
    else throw new Error(`unknown argument: ${a}`);
  }
  return opts;
}

if (require.main === module) {
  (async () => {
    const { matched } = await runBaseline(parseArgs(process.argv.slice(2)));
    process.exit(matched === null ? 1 : 0);
  })().catch((e) => { console.error(`[baseline] FAILED: ${e.message}`); process.exit(2); });
}

module.exports = { runBaseline, recreatedTriggerNames, buildReference, buildReferenceForApplied, appliedReferencePlan, migrationObjectNames, assertOrderIndependent, referenceSnapshot, parseArgs, APP_VERSION };
