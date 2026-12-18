'use strict';
const { fixtureWrite, fixtureCopy } = require('../lib/osi-migrate/__tests__/helpers/migration-fixture');
// Gate-pass, gate-fail-stamps-nothing, checksum-source, idempotency, and the
// end-to-end kaba100-shaped scenario. Uses the real repo migrations.
const test = require('node:test');
const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');
const { cliRunner } = require('../lib/osi-migrate/runner-iface');
const { createTestScratch } = require('./helpers/test-owned-scratch');
const { applyPending, verifyHead } = require('../lib/osi-migrate');
const { loadMigrations } = require('../lib/osi-migrate/migrations-loader');
const { runBaseline, buildReference, referenceSnapshot, recreatedTriggerNames, chooseBaselineN } = require('./baseline-existing-db');

const REPO = path.resolve(__dirname, '..');
const MIGRATIONS_DIR = path.join(REPO, 'database/migrations/ordered');

// One suite-level removal: the memoized reference chains below outlive single tests.
const scratch = createTestScratch('baseline-test-');

function migrationVersionsAfter(version) {
  return loadMigrations(MIGRATIONS_DIR)
    .map((m) => m.version)
    .filter((v) => v > version);
}

// deploy.sh ensure_analysis_views_schema shape - live early-arrived content
// deliberately indented differently from migration 0007 to prove semantic,
// not textual, matching.
const LIVE_ANALYSIS_VIEWS = `CREATE TABLE IF NOT EXISTS analysis_views (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    owner_user_uuid TEXT,
    name TEXT NOT NULL,
    view_json TEXT NOT NULL,
    is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0,1)),
    created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
  );`;

// Several test cases below need a pre-ledger device "at N" for the SAME N
// (most need N=3; one needs N=head). buildReference() bootstraps a fresh DB
// by replaying migrations 1..N through the real runner (same fingerprint
// stamping a live bootstrap would do), which is the expensive part at N=head
// - so build each distinct N once per test-process run and snapshot-copy the
// resulting file per test case, rather than re-bootstrapping from scratch
// for every test that happens to want the same N. (baseline-existing-db.js
// also memoizes buildReference() internally, so this is defense-in-depth,
// not the only thing making this fast - but it keeps the test's own
// performance legible without depending on that internal detail.)
const referenceDbCache = new Map(); // n -> Promise<string dbPath>
function referenceDbAt(n) {
  if (!referenceDbCache.has(n)) referenceDbCache.set(n, buildReference(MIGRATIONS_DIR, n, scratch()));
  return referenceDbCache.get(n);
}

async function makePreLedgerDeviceAt(n, extraSql = '') {
  const refDb = await referenceDbAt(n);
  const db = path.join(scratch(), 'device.db');
  fixtureCopy(refDb, db);
  const r = cliRunner(db);
  await r.exec('DROP TABLE IF EXISTS schema_migrations;\nDROP TABLE IF EXISTS schema_object_fingerprints;');
  if (extraSql) await r.exec(extraSql);
  return db;
}

test('kaba100-shaped device (reference(3) + early analysis_views) baselines at N=3; applyPending then carries it to head', async () => {
  const db = await makePreLedgerDeviceAt(3, LIVE_ANALYSIS_VIEWS);
  const logs = [];
  const { matched } = await runBaseline({ dbPath: db, log: (l) => logs.push(l) });
  assert.equal(matched, 3, logs.join('\n'));
  assert.match(logs.join('\n'), /extra_forward:table:analysis_views/);
  const res = await applyPending(cliRunner(db), {
    migrationsDir: MIGRATIONS_DIR, appVersion: 'test', writersStopped: true,
  });
  assert.deepEqual(res.applied, migrationVersionsAfter(3));
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

test('gate failure stamps NOTHING (no ledger tables created)', async () => {
  const db = await makePreLedgerDeviceAt(3, 'CREATE TABLE rogue (x TEXT);');
  const { matched } = await runBaseline({ dbPath: db, log: () => {} });
  assert.equal(matched, null);
  const tables = await cliRunner(db).all(
    "SELECT name FROM sqlite_master WHERE name IN ('schema_migrations','schema_object_fingerprints')");
  assert.deepEqual(tables, []);
});

test('clean head-shaped device baselines at head, idempotently, distinguishably tagged', async () => {
  const allMigrations = loadMigrations(MIGRATIONS_DIR);
  const head = allMigrations.at(-1).version;
  const db = await makePreLedgerDeviceAt(head);
  assert.equal((await runBaseline({ dbPath: db, log: () => {} })).matched, head);
  assert.equal((await runBaseline({ dbPath: db, log: () => {} })).matched, head);
  const rows = await cliRunner(db).all('SELECT version, status, app_version FROM schema_migrations ORDER BY version');
  // One ledger row per migration FILE, not per version number up to head -
  // on a tree with a version gap (this branch's own missing 0059,
  // renumbered to 0060 because main owns 0059, #351) those differ: head=60
  // but only 59 migration files exist. On a contiguous tree this is the
  // same value as `head`.
  assert.equal(rows.length, allMigrations.length);
  assert.ok(rows.every((r) => r.status === 'applied' && r.app_version === 'baseline-existing-db'));
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

test('report mode walks all N and stamps nothing', async () => {
  const db = await makePreLedgerDeviceAt(3, LIVE_ANALYSIS_VIEWS);
  const logs = [];
  const { matched } = await runBaseline({ dbPath: db, report: true, log: (l) => logs.push(l) });
  assert.equal(matched, 3);
  assert.match(logs.join('\n'), /report mode: best match N=3; nothing stamped/);
  const tables = await cliRunner(db).all("SELECT name FROM sqlite_master WHERE name = 'schema_migrations'");
  assert.deepEqual(tables, []);
});

test('checksum manifest divergence from disk refuses before comparing', async () => {
  const dir = scratch();
  fixtureWrite(path.join(dir, '0001__x.sql'), '-- risk: additive\nCREATE TABLE a (x TEXT);\n');
  fixtureWrite(path.join(dir, 'CHECKSUMS.json'), JSON.stringify({ '0001__x.sql': 'f'.repeat(64) }, null, 2));
  const db = path.join(scratch(), 'd.db');
  await cliRunner(db).exec('CREATE TABLE a (x TEXT);');
  await assert.rejects(
    () => runBaseline({ dbPath: db, migrationsDir: dir, log: () => {} }),
    /migration corpus: checksum mismatch for 0001__x\.sql/
  );
});

test('refuses a missing db path (anti-typo)', async () => {
  await assert.rejects(() => runBaseline({ dbPath: '/nonexistent/nope.db', log: () => {} }), /does not exist/);
});

// Every subset-* step directory below root (the chain's scratch directory
// and the ref-chain-* directory inside it).
function subsetDirsUnder(root) {
  const found = [];
  for (const entry of fs.readdirSync(root, { recursive: true, withFileTypes: true })) {
    if (entry.isDirectory() && entry.name.startsWith('subset-')) found.push(path.join(entry.parentPath, entry.name));
  }
  return found;
}

test('reference chain removes each step subset directory once the step is done', async () => {
  const dir = path.join(scratch(), 'migrations');
  fs.mkdirSync(dir);
  for (const [i, t] of ['a', 'b', 'c'].entries()) {
    fixtureWrite(path.join(dir, `000${i + 1}__${t}.sql`), `-- risk: additive\nCREATE TABLE ${t} (id INTEGER PRIMARY KEY);\n`);
  }
  const chainScratch = scratch();
  const ref2 = await buildReference(dir, 2, chainScratch);
  assert.deepEqual(subsetDirsUnder(chainScratch), [], 'no subset directory may remain after reference(2)');
  const ref3 = await buildReference(dir, 3, chainScratch);
  assert.equal(path.dirname(ref3), path.dirname(ref2), 'reference(3) extends the same cached chain');
  assert.deepEqual(subsetDirsUnder(chainScratch), [], 'no subset directory may remain after the full chain');
  // The published per-version snapshots stay usable after the cleanup.
  assert.deepEqual(fs.readdirSync(path.dirname(ref3)).filter((n) => n.startsWith('ref-')).sort(),
    ['ref-0001.db', 'ref-0002.db', 'ref-0003.db']);
  assert.deepEqual((await cliRunner(ref2).all("SELECT name FROM sqlite_master WHERE type='table' AND name IN ('a','b','c') ORDER BY name"))
    .map((r) => r.name), ['a', 'b']);
});

test('reference chain retry rebuilds from the last published snapshot after a migration failure', async () => {
  const dir = path.join(scratch(), 'migrations');
  fs.mkdirSync(dir);
  fixtureWrite(path.join(dir, '0001__a.sql'), '-- risk: additive\nCREATE TABLE a (id INTEGER PRIMARY KEY);\n');
  fixtureWrite(path.join(dir, '0002__bad.sql'), '-- risk: additive\nCREATE TABLE b (id INTEGER PRIMARY KEY);\nNOT VALID SQL;\n');
  const failedScratch = scratch();
  await assert.rejects(() => buildReference(dir, 2, failedScratch), /syntax error|SQLITE_ERROR/);
  assert.deepEqual(subsetDirsUnder(failedScratch), [], 'a failed step must remove its subset directory');
  fixtureWrite(path.join(dir, '0002__bad.sql'), '-- risk: additive\nCREATE TABLE b (id INTEGER PRIMARY KEY);\n');
  const db = await buildReference(dir, 2, scratch());
  assert.deepEqual(subsetDirsUnder(path.dirname(db)), [], 'a retried chain must not leave subset directories');
  assert.deepEqual(await cliRunner(db).all("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name"), [
    { name: 'a' }, { name: 'b' }, { name: 'schema_migrations' },
    { name: 'schema_object_fingerprints' },
  ]);
});

test('reference chain uses the persistent adapter without spawning sqlite3', () => {
  const dir = path.join(scratch(), 'migrations');
  fs.mkdirSync(dir);
  for (const version of [1, 2, 3]) {
    fixtureWrite(path.join(dir, `000${version}__a${version}.sql`),
      `-- risk: additive\nCREATE TABLE a${version} (id INTEGER PRIMARY KEY);\n`);
  }
  const script = `
    const cp = require('node:child_process');
    let sqlite3Calls = 0;
    const execFileSync = cp.execFileSync;
    cp.execFileSync = (...args) => { if (args[0] === 'sqlite3') sqlite3Calls++; return execFileSync(...args); };
    const { buildReference } = require(${JSON.stringify(path.join(REPO, 'scripts/baseline-existing-db.js'))});
    buildReference(process.env.MIGRATIONS_DIR, 3, process.env.SCRATCH_ROOT)
      .then(() => process.stdout.write(String(sqlite3Calls)))
      .catch((err) => { console.error(err); process.exitCode = 1; });
  `;
  const out = execFileSync(process.execPath, ['-e', script], {
    encoding: 'utf8',
    env: { ...process.env, OSI_BASELINE_RUNNER: 'node-sqlite', MIGRATIONS_DIR: dir, SCRATCH_ROOT: scratch() },
  });
  assert.equal(out, '0');
});

test('reference chain defaults to cliRunner when no persistent runner opt-in is set', () => {
  const dir = path.join(scratch(), 'migrations');
  fs.mkdirSync(dir);
  fixtureWrite(path.join(dir, '0001__a.sql'), '-- risk: additive\nCREATE TABLE a (id INTEGER PRIMARY KEY);\n');
  const script = `
    const cp = require('node:child_process');
    let sqlite3Calls = 0;
    const execFileSync = cp.execFileSync;
    cp.execFileSync = (...args) => { if (args[0] === 'sqlite3') sqlite3Calls++; return execFileSync(...args); };
    const { buildReference } = require(${JSON.stringify(path.join(REPO, 'scripts/baseline-existing-db.js'))});
    buildReference(process.env.MIGRATIONS_DIR, 1, process.env.SCRATCH_ROOT)
      .then(() => process.stdout.write(String(sqlite3Calls)))
      .catch((err) => { console.error(err); process.exitCode = 1; });
  `;
  const env = { ...process.env, MIGRATIONS_DIR: dir, SCRATCH_ROOT: scratch() };
  delete env.OSI_BASELINE_RUNNER;
  const out = execFileSync(process.execPath, ['-e', script], { encoding: 'utf8', env });
  assert.notEqual(out, '0');
});

// --- regression: candidate scan across a migrations-dir version gap, and --
// --- strict reference resolution -------------------------------------------
// Mirrors this branch's own real gap (renumbered field-tester migration
// 0059 -> 0060 because main owns 0059, #351): database/migrations/ordered/
// goes ...0057, 0058, 0060 with no 0059 file. Before the fix, runBaseline's
// default candidate scan walked every bare integer down from head
// (Array.from({length: head}, ...)), so it called referenceSnapshot(dir, 59,
// ...) directly - and byVersion, keyed only by versions that exist as
// files, had no entry for 59, so `.snap` on undefined threw a TypeError and
// the whole scan crashed before ever reaching a real, lower matching
// version. A synthetic tiny gap (no 0003, only 0001/0002/0004) reproduces
// the same crash cheaply without needing this repo's real ~60-migration
// chain.
//
// The fix keeps the candidate SCAN safe by only ever walking versions that
// exist as migration files (runBaseline never asks referenceSnapshot/
// buildReference for a gap version, including for an explicit --version -
// see the "--version has no migration file" checks in runBaseline).
// referenceSnapshot()/buildReference() themselves stay STRICT and throw for
// any n with no migration file, whether an interior gap or n > the last
// present version: the third caller of buildReference,
// lib/osi-migrate/runner.js's isBootOwnedTriggerBodyDrift (the live
// runner's drift-grace path, reached from applyPending/verifyHead), calls
// it with the DEVICE's highest *applied* version - which this tree's files
// may not cover at all - and relies on that throw to fail closed instead of
// silently comparing against a reference missing a migration the device
// actually ran.
test('candidate scan across a migrations-dir version gap matches at the highest present version below the gap, without crashing; buildReference/referenceSnapshot stay strict for a gap version and for n > head', async () => {
  const dir = path.join(scratch(), 'gapped-migrations');
  fs.mkdirSync(dir);
  fixtureWrite(path.join(dir, '0001__base.sql'), '-- risk: additive\nCREATE TABLE t (id INTEGER PRIMARY KEY);\n');
  fixtureWrite(path.join(dir, '0002__widget.sql'), '-- risk: additive\nCREATE TABLE widget (id INTEGER PRIMARY KEY, name TEXT);\n');
  // Deliberate gap: no 0003 file on disk. Head is 0004.
  fixtureWrite(path.join(dir, '0004__gadget.sql'), '-- risk: additive\nCREATE TABLE gadget (id INTEGER PRIMARY KEY, kind TEXT);\n');
  const manifest = {};
  for (const m of loadMigrations(dir)) manifest[m.name] = m.checksum;
  fixtureWrite(path.join(dir, 'CHECKSUMS.json'), JSON.stringify(manifest));

  // Pre-ledger device DB shaped exactly like reference(2): only migrations
  // 1-2 applied, nothing at or past the gap.
  const refDb2 = await buildReference(dir, 2, scratch());
  const db = path.join(scratch(), 'device.db');
  fixtureCopy(refDb2, db);
  await cliRunner(db).exec('DROP TABLE IF EXISTS schema_migrations;\nDROP TABLE IF EXISTS schema_object_fingerprints;');

  const logs = [];
  const { matched } = await runBaseline({ dbPath: db, migrationsDir: dir, log: (l) => logs.push(l) });
  assert.equal(matched, 2, logs.join('\n'));
  // The reported match is a real migration version - not a phantom "3".
  assert.ok(loadMigrations(dir).some((m) => m.version === matched));

  // buildReference/referenceSnapshot must THROW for a version with no
  // migration file - both the interior gap (3) and past head (5, head=4) -
  // not silently resolve down to reference(2)/reference(4). This is the
  // exact behaviour lib/osi-migrate/runner.js's isBootOwnedTriggerBodyDrift
  // depends on to fail closed on a device-applied version this tree cannot
  // account for.
  await assert.rejects(() => buildReference(dir, 3, scratch()));
  await assert.rejects(() => buildReference(dir, 5, scratch()));
  await assert.rejects(() => referenceSnapshot(dir, 3, scratch()));
  await assert.rejects(() => referenceSnapshot(dir, 5, scratch()));

  // An explicit --version request for a gap version must also refuse, up
  // front, rather than reaching referenceSnapshot at all.
  await assert.rejects(
    () => runBaseline({ dbPath: db, migrationsDir: dir, version: 3, log: () => {} }),
    /--version 3 has no migration file/,
  );
});

// --- scratch root (#448) ---------------------------------------------------
// runBaseline keeps one scratch root per process and removes it at exit. Each
// child gets a private TMPDIR holding a foreign directory with the same prefix,
// which must survive. A preload records every root the child creates, so a run
// that created none fails.

const { spawnSync } = require('node:child_process');
const SCRATCH_PREFIX = 'osi-baseline-';
const FOREIGN_ROOT = `${SCRATCH_PREFIX}foreign`;
const TABLES = {
  '0001__a.sql': 'CREATE TABLE a (id INTEGER PRIMARY KEY);\n',
  '0002__b.sql': 'CREATE TABLE b (id INTEGER PRIMARY KEY);\n',
};

const SCRATCH_SPY = `
'use strict';
const fs = require('node:fs');
const path = require('node:path');
let owned;
const mkdtemp = fs.mkdtempSync;
fs.mkdtempSync = function (prefix, ...rest) {
  const dir = mkdtemp.call(this, prefix, ...rest);
  if (path.basename(String(prefix)) === '${SCRATCH_PREFIX}') {
    owned = dir;
    fs.appendFileSync(process.env.SCRATCH_LOG, dir + '\\n');
  }
  return dir;
};
if (process.env.SCRATCH_FAULT === 'fail-remove') {
  const remove = fs.rmSync;
  fs.rmSync = function (target, ...rest) {
    if (owned && target === owned) throw new Error('SCRATCH_REMOVE_FAILED');
    return remove.call(this, target, ...rest);
  };
}
`;

const REPEAT_CHILD = `
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { runBaseline } = require(${JSON.stringify(path.join(REPO, 'scripts/baseline-existing-db.js'))});
const [dbPath, migrationsDir] = process.argv.slice(2);
(async () => {
  for (let call = 1; call <= 2; call += 1) {
    assert.equal((await runBaseline({ dbPath, migrationsDir, log: () => {} })).matched, 2);
    const roots = fs.readFileSync(process.env.SCRATCH_LOG, 'utf8').trim().split('\\n');
    assert.equal(roots.length, 1, 'one scratch root per process, got ' + roots.length + ' after call ' + call);
    const chains = fs.readdirSync(roots[0]).filter((n) => n.startsWith('ref-chain-'));
    assert.equal(chains.length, 1, 'the root holds the reference chain');
    assert.ok(fs.existsSync(path.join(roots[0], chains[0], 'ref-0002.db')), 'reference(2) must outlive call ' + call);
  }
  process.stdout.write('BOTH_CALLS_OK\\n');
})().catch((e) => { console.error(e); process.exitCode = 9; });
`;

async function scratchFixture(liveSql = Object.values(TABLES).join('')) {
  const root = scratch();
  const fx = {
    tmp: path.join(root, 'tmp'),
    db: path.join(root, 'live.db'),
    migrations: path.join(root, 'migrations'),
    spy: path.join(root, 'spy.cjs'),
    log: path.join(root, 'scratch.log'),
    caller: path.join(root, 'caller.cjs'),
  };
  fs.mkdirSync(path.join(fx.tmp, FOREIGN_ROOT), { recursive: true });
  fs.writeFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'keep');
  fs.mkdirSync(fx.migrations);
  for (const [name, sql] of Object.entries(TABLES)) {
    fixtureWrite(path.join(fx.migrations, name), `-- risk: additive\n${sql}`);
  }
  fs.writeFileSync(fx.spy, SCRATCH_SPY);
  fs.writeFileSync(fx.caller, REPEAT_CHILD);
  await cliRunner(fx.db).exec(liveSql);
  return fx;
}

function runScratchChild(fx, args, { native = false, fault = '' } = {}) {
  const env = { ...process.env, TMPDIR: fx.tmp, SCRATCH_LOG: fx.log, SCRATCH_FAULT: fault };
  delete env.NODE_TEST_CONTEXT;
  delete env.OSI_BASELINE_RUNNER; // the gateway's default CLI runner
  if (native) env.OSI_BASELINE_RUNNER = 'node-sqlite';
  const child = spawnSync(process.execPath, ['--require', fx.spy, ...args], {
    cwd: REPO, encoding: 'utf8', env, timeout: 60_000,
  });
  assert.equal(child.error, undefined, `child launch/timeout: ${child.error || ''}`);
  assert.equal(child.signal, null, `child ended by signal ${child.signal}`);
  return child;
}

const baselineCli = (fx) => [path.join(REPO, 'scripts/baseline-existing-db.js'), fx.db, '--migrations-dir', fx.migrations];

function assertOnlyForeignRootLeft(fx) {
  const roots = fs.readFileSync(fx.log, 'utf8').trim().split('\n');
  assert.equal(roots.length, 1, `expected one scratch root, got ${roots.join(', ')}`);
  assert.equal(path.dirname(roots[0]), fx.tmp);
  assert.equal(fs.existsSync(roots[0]), false, 'scratch left behind');
  assert.deepEqual(fs.readdirSync(fx.tmp), [FOREIGN_ROOT]);
  assert.equal(fs.readFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'utf8'), 'keep');
}

for (const runner of ['cli', 'node-sqlite']) {
  test(`two runBaseline calls share one scratch root, removed on exit (${runner})`, async () => {
    const fx = await scratchFixture();
    const child = runScratchChild(fx, [fx.caller, fx.db, fx.migrations], { native: runner === 'node-sqlite' });
    assert.equal(child.status, 0, child.stderr);
    assert.match(child.stdout, /BOTH_CALLS_OK/);
    assertOnlyForeignRootLeft(fx);
  });
}

for (const outcome of [
  { name: 'match', status: 0, stderr: /stamped versions 1\.\.2/ },
  { name: 'no match', status: 1, stderr: /NO VERSION MATCHES/, liveSql: 'CREATE TABLE rogue (x TEXT);' },
  { name: 'error', status: 2, stderr: /\[baseline\] FAILED:/, corrupt: true },
]) {
  test(`baseline CLI ${outcome.name} removes its scratch root and exits ${outcome.status}`, async () => {
    const fx = await scratchFixture(outcome.liveSql);
    if (outcome.corrupt) fs.writeFileSync(fx.db, 'not a database\n'.repeat(100));
    const child = runScratchChild(fx, baselineCli(fx));
    assert.equal(child.status, outcome.status, child.stderr);
    assert.match(child.stderr, outcome.stderr);
    assertOnlyForeignRootLeft(fx);
  });
}

test('baseline warns on failed scratch removal and preserves exit 0', async () => {
  const fx = await scratchFixture();
  const child = runScratchChild(fx, baselineCli(fx), { fault: 'fail-remove' });
  assert.equal(child.status, 0, child.stderr);
  assert.match(child.stderr, /\[baseline\] could not remove .*SCRATCH_REMOVE_FAILED/);
  const owned = fs.readFileSync(fx.log, 'utf8').trim();
  assert.equal(path.dirname(owned), fx.tmp);
  assert.ok(fs.existsSync(owned));
  assert.equal(fs.readFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'utf8'), 'keep');
  assert.throws(() => assertOnlyForeignRootLeft(fx), /scratch left behind/);
});

// #758: a stock 0.7.0 gateway has run its own boot node, which rewrites every
// boot-managed trigger with the 0.7.0 bodies. Twelve of them differ from
// reference(17): ten only by the gateway-EUI literal, two (the Chameleon and
// device_data outbox emitters) by a missing gateway-attribution guard. All
// twelve are dropped and recreated unconditionally by migration 0058.
const STOCK_070_BOOT_TRIGGERS = [
  'trg_dp_chameleon_readings_outbox_ai', 'trg_dp_dendro_daily_outbox_ai', 'trg_dp_dendro_daily_outbox_au',
  'trg_dp_device_data_outbox_ai', 'trg_dp_zone_env_outbox_ai', 'trg_dp_zone_env_outbox_au',
  'trg_dp_zone_recs_outbox_ai', 'trg_dp_zone_recs_outbox_au', 'trg_sync_devices_defaults_ai',
  'trg_sync_devices_outbox_au', 'trg_sync_zones_defaults_ai', 'trg_sync_zones_outbox_au',
];
const SEED_EUI = '0016C001F11715E2';
const BOOT_EUI = '0016C001F1000001';
const BOOT_TRIGGER_FIXTURE = JSON.parse(fs.readFileSync(path.join(__dirname, 'fixtures/boot-triggers-0.7.0.json'), 'utf8')).triggers;

async function bootRewrite(db, rewrite) {
  const r = cliRunner(db);
  const statements = [];
  for (const name of Object.keys(rewrite)) {
    statements.push(`DROP TRIGGER ${name};`, `${rewrite[name]};`);
  }
  await r.exec(statements.join('\n'));
}

async function stock070BootRewrites(db) {
  const rows = await cliRunner(db).all("SELECT name, sql FROM sqlite_master WHERE type='trigger'");
  const rewrite = {};
  for (const name of STOCK_070_BOOT_TRIGGERS) {
    rewrite[name] = BOOT_TRIGGER_FIXTURE[name] || rows.find((row) => row.name === name).sql.split(SEED_EUI).join(BOOT_EUI);
  }
  return rewrite;
}

test('#758: a stock 0.7.0 database that ran its own boot node baselines at 17 and reaches head', async () => {
  const db = await makePreLedgerDeviceAt(17);
  await bootRewrite(db, await stock070BootRewrites(db));
  const logs = [];
  const { matched } = await runBaseline({ dbPath: db, log: (l) => logs.push(l) });
  assert.equal(matched, 17, logs.join('\n'));
  assert.match(logs.join('\n'), /tolerated_boot_trigger:trigger:trg_dp_device_data_outbox_ai/);
  const res = await applyPending(cliRunner(db), { migrationsDir: MIGRATIONS_DIR, appVersion: 'test', writersStopped: true });
  assert.deepEqual(res.applied, migrationVersionsAfter(17));
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

// Refusals run without --version, as deploy.sh does: the whole scan must find nothing.
async function bootedWith(mutate) {
  const db = await makePreLedgerDeviceAt(17);
  const rewrite = await stock070BootRewrites(db);
  const sqlOf = async (name) => (await cliRunner(db).all(`SELECT sql FROM sqlite_master WHERE name='${name}'`))[0].sql;
  await mutate(rewrite, sqlOf, db);
  await bootRewrite(db, rewrite);
  return db;
}
async function assertRefused(db, message) {
  const { matched } = await runBaseline({ dbPath: db, log: () => {} });
  assert.equal(matched, null, message);
}

test('#758: a boot-managed trigger no later migration recreates still refuses a changed body', async () => {
  const db = await bootedWith(async (rewrite, sqlOf) => {
    const sql = await sqlOf('trg_gateway_locations_outbox_ai');
    rewrite.trg_gateway_locations_outbox_ai = sql.replace("'gateway_device_eui'", "'gateway_device_eui_x'");
    assert.notEqual(rewrite.trg_gateway_locations_outbox_ai, sql);
  });
  await assertRefused(db);
});

test('#758: a missing boot-managed trigger still refuses', async () => {
  const db = await bootedWith(async () => {});
  await cliRunner(db).exec('DROP TRIGGER trg_dp_device_data_outbox_ai;');
  await assertRefused(db);
});

test('#758: arbitrary SQL under a recreated boot-managed trigger name refuses', async () => {
  const db = await bootedWith(async (rewrite) => {
    rewrite.trg_sync_zones_defaults_ai = 'CREATE TRIGGER trg_sync_zones_defaults_ai AFTER INSERT ON irrigation_zones BEGIN DELETE FROM users; END';
  });
  await assertRefused(db);
});

test('#758: a recreated boot-managed trigger attached to another table refuses', async () => {
  const db = await bootedWith(async (rewrite, sqlOf) => {
    const sql = await sqlOf('trg_sync_zones_defaults_ai');
    rewrite.trg_sync_zones_defaults_ai = sql.replace(/\bON\s+irrigation_zones\b/i, 'ON irrigation_events');
    assert.notEqual(rewrite.trg_sync_zones_defaults_ai, sql);
  });
  await assertRefused(db);
});

test('#758: a migration-owned trigger that a later migration recreates is not excused', async () => {
  // A comment is invisible to the runner's v3 normalizer but not to the strict compare,
  // so only the MIGRATION_OWNED_TRIGGERS check keeps this from being excused (0086 recreates it).
  const db = await bootedWith(async (rewrite, sqlOf) => {
    const sql = await sqlOf('sync_dendro_to_readings');
    rewrite.sync_dendro_to_readings = sql.replace(/\bBEGIN\b/i, 'BEGIN /* boot rewrite */');
    assert.notEqual(rewrite.sync_dendro_to_readings, sql);
  });
  await assertRefused(db);
});

test('#758: a strict match wins over an excusable one at a higher N', async () => {
  for (const n of [15, 16, 64]) {
    const db = await makePreLedgerDeviceAt(n);
    const logs = [];
    const { matched } = await runBaseline({ dbPath: db, log: (l) => logs.push(l) });
    assert.equal(matched, n, logs.join('\n'));
  }
});

test('#758: recreatedTriggerNames lists only triggers a migration drops and then creates', () => {
  const sql = `-- DROP TRIGGER IF EXISTS in_comment;
    DROP TRIGGER IF EXISTS a; CREATE TRIGGER a AFTER INSERT ON t BEGIN SELECT 'DROP TRIGGER b'; END;
    CREATE TRIGGER only_created AFTER INSERT ON t BEGIN SELECT 1; END;
    DROP TRIGGER only_dropped;
    CREATE TRIGGER before_drop AFTER INSERT ON t BEGIN SELECT 1; END; DROP TRIGGER before_drop;
    DROP TRIGGER c; CREATE TRIGGER c AFTER INSERT ON t BEGIN SELECT 1; END; DROP TRIGGER c;
    DROP TRIGGER IF EXISTS main.d; CREATE TRIGGER IF NOT EXISTS main.d AFTER INSERT ON t BEGIN SELECT 1; END;
    DROP TRIGGER e; CREATE TEMP TRIGGER e AFTER INSERT ON t BEGIN SELECT 1; END;
    /* DROP TRIGGER f; */ CREATE TRIGGER f AFTER INSERT ON t BEGIN SELECT 1; END;`;
  assert.deepEqual([...recreatedTriggerNames(sql)].sort(), ['a', 'd']);
});

test('#758: chooseBaselineN prefers a strict match below an excused one, else the highest excused', () => {
  const ok = (n, excused) => ({ n, res: { ok: true }, excused });
  const no = (n) => ({ n, res: { ok: false }, excused: false });
  assert.equal(chooseBaselineN([no(18), ok(17, true), ok(16, false), ok(15, false)]), 16);
  assert.equal(chooseBaselineN([ok(65, true), ok(64, false)]), 64);
  assert.equal(chooseBaselineN([no(18), ok(17, true), no(16), ok(15, true)]), 17);
  assert.equal(chooseBaselineN([no(18), no(17)]), null);
});
