'use strict';
const { fixtureWrite, fixtureCopy } = require('../lib/osi-migrate/__tests__/helpers/migration-fixture');
// Stage 1 migrate-cli: persistent fsync'd backup before destructive/data apply,
// applyPending under writersStopped, and byte-image restore on failure.
// Spec: docs/superpowers/specs/2026-07-08-option-b-stage1-deploy-runner-design.md
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { cliRunner } = require('../lib/osi-migrate/runner-iface');
const { bootstrapFresh, verifyHead } = require('../lib/osi-migrate');
const { runMigrateCli } = require('./migrate-cli');

const REPO = path.resolve(__dirname, '..');
const MIGRATIONS_DIR = path.join(REPO, 'database/migrations/ordered');

function scratch() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'migcli-'));
}

function migrationVersionsAfter(version) {
  return fs.readdirSync(MIGRATIONS_DIR)
    .map((name) => {
      const match = name.match(/^(\d{4})__/);
      return match ? Number(match[1]) : null;
    })
    .filter((n) => n !== null && n > version)
    .sort((a, b) => a - b);
}

test('device at head: no pending migrations, no persistent backup, applied empty', async () => {
  const dir = scratch();
  const db = path.join(dir, 'device.db');
  await bootstrapFresh(cliRunner(db), { migrationsDir: MIGRATIONS_DIR, appVersion: 'test' });
  const backupDir = path.join(dir, 'bak');
  const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: MIGRATIONS_DIR, log: () => {} });
  assert.deepEqual(res.applied, []);
  assert.equal(res.offDeviceBackup, null);
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

async function deviceAtVersion(dir, version) {
  const sub = path.join(dir, `m${version}`);
  fs.mkdirSync(sub);
  for (const f of fs.readdirSync(MIGRATIONS_DIR)) {
    const match = f.match(/^(\d{4})__/);
    if (match && Number(match[1]) <= version) {
      fixtureCopy(path.join(MIGRATIONS_DIR, f), path.join(sub, f));
    }
  }
  const db = path.join(dir, `device-v${version}.db`);
  await bootstrapFresh(cliRunner(db), { migrationsDir: sub, appVersion: 'baseline-existing-db' });
  return db;
}

async function deviceAtV3(dir) {
  return deviceAtVersion(dir, 3);
}

test('pending destructive: persistent backup taken + fsync-verified, applies to head', async () => {
  const dir = scratch();
  const db = await deviceAtV3(dir);
  const backupDir = path.join(dir, 'bak');
  const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: MIGRATIONS_DIR, log: () => {} });
  assert.deepEqual(res.applied, migrationVersionsAfter(3));
  assert.ok(res.offDeviceBackup && fs.existsSync(res.offDeviceBackup), 'persistent backup file must exist');
  const bakRows = await cliRunner(res.offDeviceBackup)
    .all("SELECT name FROM sqlite_master WHERE type='table' LIMIT 1");
  assert.ok(bakRows.length >= 1);
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

test('devices CHECK rebuild preserves child foreign keys when applying 0010', async () => {
  const dir = scratch();
  const db = await deviceAtVersion(dir, 9);
  const r = cliRunner(db);
  await r.exec(`
    PRAGMA foreign_keys=ON;
    INSERT INTO devices(deveui, name, type_id, created_at, updated_at)
    VALUES ('A84041DENDRO0001', 'Dendro fixture', 'DRAGINO_LSN50', '2026-07-12T00:00:00.000Z', '2026-07-12T00:00:00.000Z');
    INSERT INTO dendrometer_readings(deveui, position_um, recorded_at)
    VALUES ('A84041DENDRO0001', 1234.5, '2026-07-12T00:01:00.000Z');
  `);

  const backupDir = path.join(dir, 'bak');
  const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: MIGRATIONS_DIR, log: () => {} });
  assert.deepEqual(res.applied, migrationVersionsAfter(9));
  assert.deepEqual(await cliRunner(db).all('PRAGMA foreign_key_check'), []);
  assert.deepEqual(await verifyHead(cliRunner(db), { migrationsDir: MIGRATIONS_DIR }), { ok: true });
});

test('injected migration failure: byte-image restored, DB unchanged', async () => {
  const dir = scratch();
  const db = await deviceAtV3(dir);
  const backupDir = path.join(dir, 'bak');
  const poisoned = path.join(dir, 'poisoned');
  fs.mkdirSync(poisoned);
  for (const f of fs.readdirSync(MIGRATIONS_DIR)) {
    fixtureCopy(path.join(MIGRATIONS_DIR, f), path.join(poisoned, f));
  }
  const bad = '-- risk: data\nPRAGMA foreign_keys=ON;\n'
    + "INSERT INTO device_data (deveui, recorded_at) VALUES ('NO_SUCH_DEVICE_EUI', '2020-01-01T00:00:00Z');\n";
  fixtureWrite(path.join(poisoned, '0008__bad.sql'), bad);
  const manifest = JSON.parse(fs.readFileSync(path.join(poisoned, 'CHECKSUMS.json'), 'utf8'));
  const crypto = require('node:crypto');
  manifest['0008__bad.sql'] = crypto.createHash('sha256')
    .update(fs.readFileSync(path.join(poisoned, '0008__bad.sql')))
    .digest('hex');
  fixtureWrite(path.join(poisoned, 'CHECKSUMS.json'), JSON.stringify(manifest, null, 2) + '\n');

  const before = fs.readFileSync(db);
  const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: poisoned, log: () => {} })
    .catch((e) => ({ error: e }));
  assert.ok(res.error, 'expected the run to throw after restoring');
  const integrity = await cliRunner(db).all('PRAGMA integrity_check');
  assert.equal(integrity[0].integrity_check || 'ok', 'ok');
  assert.ok(before.equals(fs.readFileSync(db)), 'DB must be byte-restored to pre-migration image');
});

test('refuses a missing db path', async () => {
  await assert.rejects(
    () => runMigrateCli({
      dbPath: '/nonexistent/nope.db',
      backupDir: scratch(),
      migrationsDir: MIGRATIONS_DIR,
      log: () => {},
    }),
    /does not exist/
  );
});

test('refuses a missing backup-dir argument', async () => {
  const dir = scratch();
  const db = path.join(dir, 'd.db');
  await cliRunner(db).exec('CREATE TABLE x (a TEXT);');
  await assert.rejects(
    () => runMigrateCli({ dbPath: db, backupDir: null, migrationsDir: MIGRATIONS_DIR, log: () => {} }),
    /backup-dir/
  );
});

function writeStalePremigrateFiles(backupDir, dbBasename, stamps) {
  fs.mkdirSync(backupDir, { recursive: true });
  for (const s of stamps) {
    fixtureWrite(path.join(backupDir, `${dbBasename}.premigrate-2020-01-${s}`), 'stale');
  }
}

// Retention only depends on needsBackup + keep + directory state, not on which
// migrations actually ran — so unlike the corpus-replay tests above (which
// exercise the real fingerprint machinery and are inherently slow, spawning a
// `sqlite3` subprocess per table/index per step), the retention tests use a
// tiny synthetic 2-migration corpus: bootstrap the device against a `sub` dir
// containing only the additive migration 0001, then hand runMigrateCli the
// full 2-migration dir so 0002 (risk: data) is the one pending migration —
// this makes needsBackup true cheaply, without replaying the real corpus.
async function deviceWithPendingDataMigration(dir) {
  const crypto = require('node:crypto');
  const migDir = path.join(dir, 'mig');
  fs.mkdirSync(migDir);
  const baseline = '-- risk: additive\nCREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\n';
  const pending = '-- risk: data\nALTER TABLE t ADD COLUMN w TEXT;\n';
  fixtureWrite(path.join(migDir, '0001__baseline.sql'), baseline);
  fixtureWrite(path.join(migDir, '0002__addcol.sql'), pending);
  const manifest = {
    '0001__baseline.sql': crypto.createHash('sha256').update(baseline).digest('hex'),
    '0002__addcol.sql': crypto.createHash('sha256').update(pending).digest('hex'),
  };
  fixtureWrite(path.join(migDir, 'CHECKSUMS.json'), JSON.stringify(manifest, null, 2) + '\n');

  const sub = path.join(dir, 'sub');
  fs.mkdirSync(sub);
  fixtureCopy(path.join(migDir, '0001__baseline.sql'), path.join(sub, '0001__baseline.sql'));
  fixtureWrite(
    path.join(sub, 'CHECKSUMS.json'),
    JSON.stringify({ '0001__baseline.sql': manifest['0001__baseline.sql'] }, null, 2) + '\n'
  );

  const db = path.join(dir, 'device.db');
  await bootstrapFresh(cliRunner(db), { migrationsDir: sub, appVersion: 'test' });
  return { db, migDir };
}

test('retention: destructive/data run prunes old .premigrate- backups to keep=N and never deletes the just-created one', async () => {
  const dir = scratch();
  const { db, migDir } = await deviceWithPendingDataMigration(dir);
  const backupDir = path.join(dir, 'bak');
  writeStalePremigrateFiles(backupDir, path.basename(db), ['01', '02', '03', '04', '05']);
  const prevKeep = process.env.MIGRATE_BACKUP_KEEP;
  process.env.MIGRATE_BACKUP_KEEP = '2';
  try {
    const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: migDir, log: () => {} });
    assert.deepEqual(res.applied, [2]);
    const left = fs.readdirSync(backupDir)
      .filter((f) => f.startsWith(`${path.basename(db)}.premigrate-`))
      .sort();
    assert.strictEqual(left.length, 2, 'only newest keep=2 survive');
    assert.ok(left.includes(path.basename(res.offDeviceBackup)), 'the just-created backup is always kept');
  } finally {
    if (prevKeep === undefined) delete process.env.MIGRATE_BACKUP_KEEP;
    else process.env.MIGRATE_BACKUP_KEEP = prevKeep;
  }
});

test('retention: the just-created backup survives even with MIGRATE_BACKUP_KEEP=0 or garbage (hard floor 1)', async () => {
  for (const badKeep of ['0', 'not-a-number', '-7']) {
    const dir = scratch();
    const { db, migDir } = await deviceWithPendingDataMigration(dir);
    const backupDir = path.join(dir, 'bak');
    writeStalePremigrateFiles(backupDir, path.basename(db), ['01', '02', '03']);
    const prevKeep = process.env.MIGRATE_BACKUP_KEEP;
    process.env.MIGRATE_BACKUP_KEEP = badKeep;
    try {
      const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: migDir, log: () => {} });
      assert.ok(fs.existsSync(res.offDeviceBackup), `just-created backup must survive MIGRATE_BACKUP_KEEP=${badKeep}`);
    } finally {
      if (prevKeep === undefined) delete process.env.MIGRATE_BACKUP_KEEP;
      else process.env.MIGRATE_BACKUP_KEEP = prevKeep;
    }
  }
});

test('retention: runs on the !needsBackup (additive-only) path too, with no new backup created', async () => {
  const dir = scratch();
  const db = path.join(dir, 'device.db');
  const migDir = path.join(dir, 'mig');
  fs.mkdirSync(migDir);
  const baseline = '-- risk: additive\nCREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\n';
  fixtureWrite(path.join(migDir, '0001__baseline.sql'), baseline);
  fixtureWrite(
    path.join(migDir, 'CHECKSUMS.json'),
    JSON.stringify({
      '0001__baseline.sql': require('node:crypto').createHash('sha256').update(baseline).digest('hex'),
    }, null, 2) + '\n'
  );
  await bootstrapFresh(cliRunner(db), { migrationsDir: migDir, appVersion: 'test' });
  const backupDir = path.join(dir, 'bak');
  writeStalePremigrateFiles(backupDir, path.basename(db), ['01', '02', '03', '04', '05']);
  const prevKeep = process.env.MIGRATE_BACKUP_KEEP;
  process.env.MIGRATE_BACKUP_KEEP = '2';
  try {
    const res = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: migDir, log: () => {} });
    assert.deepEqual(res.applied, [], 'device already at head; nothing pending');
    assert.equal(res.offDeviceBackup, null, 'additive-only run creates no persistent backup');
    const left = fs.readdirSync(backupDir)
      .filter((f) => f.startsWith(`${path.basename(db)}.premigrate-`))
      .sort();
    assert.strictEqual(left.length, 2, 'the pre-existing pile is trimmed to keep=2 even with no new backup');
  } finally {
    if (prevKeep === undefined) delete process.env.MIGRATE_BACKUP_KEEP;
    else process.env.MIGRATE_BACKUP_KEEP = prevKeep;
  }
});

test('--prune-only prunes the .premigrate- pile and does NOT back up or apply pending migrations', async () => {
  const dir = scratch();
  const { db, migDir } = await deviceWithPendingDataMigration(dir);
  const before = fs.readFileSync(db);
  const backupDir = path.join(dir, 'bak');
  writeStalePremigrateFiles(backupDir, path.basename(db), ['01', '02', '03', '04', '05']);
  const prevKeep = process.env.MIGRATE_BACKUP_KEEP;
  process.env.MIGRATE_BACKUP_KEEP = '2';
  try {
    const res = await runMigrateCli({
      dbPath: db, backupDir, migrationsDir: migDir, log: () => {}, pruneOnly: true,
    });
    assert.ok(res.pruned, 'prune-only reports it pruned');
    assert.deepEqual(res.applied, undefined, 'prune-only never applies migrations');
    assert.ok(before.equals(fs.readFileSync(db)), 'prune-only must not touch the DB at all');
    const left = fs.readdirSync(backupDir)
      .filter((f) => f.startsWith(`${path.basename(db)}.premigrate-`))
      .sort();
    assert.strictEqual(left.length, 2, 'prune-only trims to keep=2');
    // Confirm nothing was actually applied: migration 0002 is still pending.
    const headCheck = await verifyHead(cliRunner(db), { migrationsDir: migDir });
    assert.equal(headCheck.ok, false, 'device must still be behind head after --prune-only');
  } finally {
    if (prevKeep === undefined) delete process.env.MIGRATE_BACKUP_KEEP;
    else process.env.MIGRATE_BACKUP_KEEP = prevKeep;
  }
});

// The exact deploy.sh self-heal step (`node migrate-cli.js "$DB_PATH"
// --backup-dir "$backup_dir" --prune-only`), run through `sh` with the default
// keep of 3, against a backup directory where the newest backup was once
// opened in place and left `-shm`/`-wal` side files behind.
test('deploy prune step: side files do not count as backups (default keep 3)', () => {
  const { spawnSync } = require('node:child_process');
  const dir = scratch();
  const db = path.join(dir, 'farming.db');
  fixtureWrite(db, 'live');
  const backupDir = path.join(dir, 'migrate');
  fs.mkdirSync(backupDir);
  const pm = 'farming.db.premigrate-';
  const backups = ['2026-01-05T10-50-05-720Z', '2026-01-09T22-48-02-472Z', '2026-01-17T20-54-56-162Z']
    .map((s) => pm + s);
  const names = [...backups, `${backups[2]}-shm`, `${backups[2]}-wal`];
  for (const n of names) fixtureWrite(path.join(backupDir, n), 'b');
  const env = { ...process.env };
  delete env.MIGRATE_BACKUP_KEEP;
  const cli = path.join(__dirname, 'migrate-cli.js');
  const run = () => spawnSync('sh', ['-c', 'node "$1" "$2" --backup-dir "$3" --prune-only', 'sh', cli, db, backupDir], {
    env, encoding: 'utf8',
  });

  let r = run();
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(fs.readdirSync(backupDir).sort(), names.slice().sort(), 'three backups at keep 3: nothing removed');
  assert.doesNotMatch(r.stderr, /pruned/);

  // A fourth backup arrives: only the oldest backup goes, the newest one and its side files stay.
  const fourth = `${pm}2026-01-20T08-00-00-000Z`;
  fixtureWrite(path.join(backupDir, fourth), 'b');
  r = run();
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(
    fs.readdirSync(backupDir).sort(),
    [backups[1], backups[2], `${backups[2]}-shm`, `${backups[2]}-wal`, fourth].sort()
  );
  assert.match(r.stderr, new RegExp(`removed .*${backups[0]}`));
  assert.match(r.stderr, /pruned 1 old pre-migration backup\(s\), keeping newest 3/);
});

// --- #872: stage and verify the restore before the database changes ------
const restoreFault = require('./helpers/restore-fault-fixture');
const { execFileSync: execSqlite } = require('node:child_process');

// A device whose next migration (data risk, so a persistent backup is
// taken) fails: the failed image then differs from the backup by its
// 'failed' ledger row.
async function failingDataMigrationDevice(dir) {
  const corpus = path.join(dir, 'corpus');
  fs.mkdirSync(corpus);
  fixtureWrite(path.join(corpus, '0001__base.sql'), '-- risk: additive\nCREATE TABLE t (id INTEGER PRIMARY KEY, label TEXT);\n');
  const db = path.join(dir, 'live', 'farming.db');
  fs.mkdirSync(path.dirname(db));
  await bootstrapFresh(cliRunner(db), { migrationsDir: corpus, appVersion: 'test' });
  await cliRunner(db).exec("INSERT INTO t (label) VALUES ('before the migration');");
  fixtureWrite(path.join(corpus, '0002__fails.sql'),
    "-- risk: data\nINSERT INTO t (label) VALUES ('half');\nINSERT INTO no_such_table VALUES (1);\n");
  restoreFault.plantSidecars(db);
  return { db, corpus, backupDir: path.join(dir, 'bak') };
}

for (const kind of ['enospc', 'corrupt']) {
  test(`#872 migrate-cli: a restore whose staging copy fails (${kind}) leaves the failed database, its sidecars and the backup unchanged and names the backup`, async () => {
    const { db, corpus, backupDir } = await failingDataMigrationDevice(scratch());
    const fault = restoreFault.injectRestoreFault(db, backupDir, kind);
    let error;
    try {
      error = await runMigrateCli({ dbPath: db, backupDir, migrationsDir: corpus, log: () => {} }).then(() => null, (e) => e);
    } finally {
      fault.restore();
    }
    assert.ok(fault.state.fired > 0, 'the restore copied from the backup');
    const backup = restoreFault.premigrateBackup(backupDir);
    assert.ok(error, 'the run fails');
    assert.equal(error.code, 3, `restore failure exit code: ${error.message}`);
    assert.ok(error.message.includes(`backup at ${backup}`), error.message);
    assert.deepEqual(restoreFault.familyState(db), fault.state.before, 'database and sidecars as the failed migration left them');
    assert.equal(restoreFault.sha(backup), fault.state.backupSha, 'backup unchanged');
    assert.deepEqual(restoreFault.strayBeside(db), [], 'no staging copy left beside the database');
  });
}

// A failed image and a backup that differ, with sidecars that carry no data.
function restorePair(dir) {
  const live = path.join(dir, 'live');
  fs.mkdirSync(live);
  const backup = path.join(dir, 'backup.db');
  execSqlite('sqlite3', [backup, "CREATE TABLE t (label TEXT); INSERT INTO t VALUES ('backup');"]);
  const db = path.join(live, 'farming.db');
  execSqlite('sqlite3', [db, "CREATE TABLE t (label TEXT); INSERT INTO t VALUES ('backup'); INSERT INTO t VALUES ('failed image');"]);
  // offDeviceBackup() copies the database with its mode, so both match.
  fs.chmodSync(db, 0o640);
  fs.chmodSync(backup, 0o640);
  restoreFault.plantSidecars(db);
  return { db, backup, failed: restoreFault.familyState(db), backupSha: restoreFault.sha(backup) };
}

function restoreOutcome(pair) {
  const s = restoreFault.familyState(pair.db);
  const sidecars = restoreFault.SIDECARS;
  if (s.main === pair.failed.main && sidecars.every((x) => s[x] === pair.failed[x])) return 'failed image';
  if (s.main === pair.failed.main && sidecars.every((x) => s[x] === null || s[x] === pair.failed[x])) return 'failed image, data-free sidecars removed';
  if (s.main !== null && restoreFault.sha(pair.db) === pair.backupSha && sidecars.every((x) => s[x] === null)) return 'restored';
  return `UNSAFE main=${s.main === null ? 'absent' : restoreFault.sha(pair.db).slice(0, 12)} sidecars=${sidecars.map((x) => `${x}:${s[x] === null ? 'absent' : s[x] === pair.failed[x] ? 'failed' : 'other'}`).join(',')}`;
}

function assertRestoredAndClean(pair, label) {
  assert.equal(restoreOutcome(pair), 'restored', label);
  assert.equal(execSqlite('sqlite3', [pair.db, 'PRAGMA integrity_check'], { encoding: 'utf8' }).trim(), 'ok', label);
  assert.equal(restoreFault.sha(pair.backup), pair.backupSha, `${label}: backup unchanged`);
  assert.deepEqual(restoreFault.strayBeside(pair.db), [], `${label}: no staging copy left`);
  assert.equal(fs.statSync(pair.db).mode & 0o777, 0o640, `${label}: the database keeps its mode`);
}

test('#872 restore killed after each step, and while copying, leaves the failed image or the restored one; a rerun, itself killed at each step, ends restored', () => {
  const pair = restorePair(scratch());
  const full = restoreFault.killedRestore(pair.db, pair.backup, 0);
  assert.equal(full.status, 0, full.stderr);
  const steps = full.count;
  const copies = restoreFault.copyStepsFromBackup(pair.db, pair.backup);
  assert.ok(copies.length > 0, 'the restore copies from the backup');
  const cuts = [...Array.from({ length: steps }, (_, i) => ({ k: i + 1 })), ...copies.map((k) => ({ k, midCopy: true }))];
  const report = [];
  for (const cut of cuts) {
    const fresh = restorePair(scratch());
    const run = restoreFault.killedRestore(fresh.db, fresh.backup, cut.k, cut);
    assert.equal(run.status, restoreFault.KILLED, `cut ${JSON.stringify(cut)}: ${run.stderr}`);
    const outcome = restoreOutcome(fresh);
    report.push(`${cut.midCopy ? 'mid-copy ' : ''}k=${cut.k}: ${outcome}`);
    // Interrupted again while recovering, then run to the end.
    const again = restoreFault.killedRestore(fresh.db, fresh.backup, 0);
    for (let k2 = 1; k2 <= again.count; k2 += 1) {
      const nested = restorePair(scratch());
      restoreFault.killedRestore(nested.db, nested.backup, cut.k, cut);
      restoreFault.killedRestore(nested.db, nested.backup, k2);
      const nestedOutcome = restoreOutcome(nested);
      if (nestedOutcome.startsWith('UNSAFE')) report.push(`  rerun killed at k2=${k2}: ${nestedOutcome}`);
      const finish = restoreFault.killedRestore(nested.db, nested.backup, 0);
      assert.equal(finish.status, 0, finish.stderr);
      assertRestoredAndClean(nested, `cut ${JSON.stringify(cut)} then k2=${k2}`);
    }
    assert.equal(again.status, 0, again.stderr);
    assertRestoredAndClean(fresh, `cut ${JSON.stringify(cut)} then a full rerun`);
  }
  assert.ok(!report.some((line) => line.includes('UNSAFE')), report.join('\n'));
});

test('#872 restore order: staged beside the database, synced and checked before any sidecar goes; sidecar removal synced before the rename; rename synced', () => {
  const pair = restorePair(scratch());
  const { events } = restoreFault.recordRestoreSteps(pair.db, pair.backup);
  const show = events.map((e, i) => `#${i} ${e.op} ${e.from ? `${path.basename(e.from)} -> ${path.basename(e.to)}` : path.basename(e.path)}`).join('\n');
  const dir = path.dirname(pair.db);
  const sidecar = (p) => restoreFault.SIDECARS.some((s) => p === pair.db + s);
  const stage = events.findIndex((e) => e.op === 'copy' && e.from === path.resolve(pair.backup));
  assert.ok(stage !== -1, `a copy from the backup\n${show}`);
  const temp = events[stage].to;
  assert.notEqual(temp, pair.db, `the backup is staged beside the database, not over it\n${show}`);
  assert.equal(path.dirname(temp), dir, `the staging copy is in the database directory\n${show}`);
  const fileSync = events.findIndex((e, i) => i > stage && e.op === 'fsync-file' && e.path === temp);
  const check = events.findIndex((e, i) => i > stage && e.op === 'integrity' && e.path === temp);
  const firstSidecar = events.findIndex((e) => e.op === 'rm' && sidecar(e.path));
  const rename = events.findIndex((e) => e.op === 'rename' && e.from === temp && e.to === pair.db);
  assert.ok(fileSync !== -1 && check !== -1, `staging copy fsynced and integrity-checked\n${show}`);
  assert.ok(firstSidecar === -1 || (fileSync < firstSidecar && check < firstSidecar), `checked before any sidecar is removed\n${show}`);
  assert.ok(rename !== -1, `published by rename\n${show}`);
  const lastSidecar = events.reduce((at, e, i) => (e.op === 'rm' && sidecar(e.path) ? i : at), -1);
  const dirSyncBeforeRename = events.findIndex((e, i) => i > lastSidecar && i < rename && e.op === 'fsync-dir' && e.path === dir);
  assert.ok(lastSidecar === -1 || dirSyncBeforeRename !== -1, `sidecar removal synced before the rename\n${show}`);
  assert.ok(events.some((e, i) => i > rename && e.op === 'fsync-dir' && e.path === dir), `rename synced\n${show}`);
  assert.ok(!events.some((e) => e.op === 'copy' && e.to === pair.db), `nothing is copied over the database\n${show}`);
  assertRestoredAndClean(pair, 'recorded run');
});

// DECISION-GATED (see the #872 plan, "Window W3"): a write-ahead log with
// committed frames belongs to the failed image. Removing it and then being
// cut before the rename leaves a failed image that lost those commits,
// including its ledger status row. This test expects the guard the plan
// proposes: refuse such a restore and name the backup.
test('#872 a restore refuses to remove a write-ahead log that holds commits, and keeps it with the failed image', () => {
  const dir = scratch();
  const pair = restorePair(dir);
  const { DatabaseSync } = require('node:sqlite');
  const source = path.join(dir, 'wal-source.db');
  const writer = new DatabaseSync(source);
  const reader = new DatabaseSync(source);
  try {
    writer.exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE t (label TEXT); INSERT INTO t VALUES ('backup');");
    reader.exec('SELECT 1');
    writer.exec("CREATE TABLE schema_migrations (version INTEGER, status TEXT); INSERT INTO schema_migrations VALUES (2, 'failed');");
    for (const suffix of ['', '-wal', '-shm']) fs.copyFileSync(source + suffix, pair.db + suffix);
  } finally {
    writer.close();
    reader.close();
  }
  fs.rmSync(pair.db + '-journal', { force: true });
  const failed = restoreFault.familyState(pair.db);
  const statusOf = (main) => {
    // Read a copy, so the read cannot checkpoint or remove anything.
    const probe = fs.mkdtempSync(path.join(dir, 'probe-'));
    for (const suffix of ['', '-wal', '-shm']) if (fs.existsSync(main + suffix)) fs.copyFileSync(main + suffix, path.join(probe, `db${suffix}`));
    try {
      return execSqlite('sqlite3', [path.join(probe, 'db'), "SELECT group_concat(status) FROM schema_migrations"], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
    } catch (error) {
      return `unreadable: ${String(error.stderr || error.message).trim()}`;
    } finally {
      fs.rmSync(probe, { recursive: true, force: true });
    }
  };
  assert.ok(Buffer.from(failed['-wal'], 'base64').length > 0, 'fixture: the log holds frames');
  assert.equal(statusOf(pair.db), 'failed', 'fixture: the failed image records its failure');
  const cut = restoreFault.killedRestore(pair.db, pair.backup, 1);
  const after = restoreFault.familyState(pair.db);
  assert.ok(after['-wal'] === failed['-wal'] && after.main === failed.main,
    `cut after the restore's first step (exit ${cut.status}): write-ahead log ${after['-wal'] === null ? 'removed' : after['-wal'] === failed['-wal'] ? 'kept' : 'changed'}; ` +
    `the failed image now reads schema_migrations status: ${statusOf(pair.db)}`);
  const run = restoreFault.killedRestore(pair.db, pair.backup, 0);
  assert.equal(run.status, 0, run.stderr);
  assert.equal(run.result && run.result.ok, false, `the restore refuses: ${JSON.stringify(run.result)}`);
  assert.deepEqual(restoreFault.familyState(pair.db), failed, 'failed image and its log unchanged');
});

// #872 window W3: what may stand at <db>-wal and <db>-journal when a restore
// starts. Only a missing entry or an empty regular file lets it proceed;
// everything else refuses before anything changes, and a link is never
// followed.
const { restoreByteImage } = require('./migrate-cli');

const SIDECAR_SHAPES = {
  missing: { passes: true, make: (p) => fs.rmSync(p, { force: true }) },
  'empty regular file': { passes: true, make: (p) => fs.writeFileSync(p, '') },
  'nonempty regular file': { passes: false, make: (p) => fs.writeFileSync(p, 'frames of the failed image\n') },
  'symbolic link to an empty file': {
    passes: false,
    make: (p, dir) => {
      fs.writeFileSync(path.join(dir, 'empty-target'), '');
      fs.rmSync(p, { force: true });
      fs.symlinkSync(path.join(dir, 'empty-target'), p);
    },
  },
  'dangling symbolic link': {
    passes: false,
    make: (p, dir) => {
      fs.rmSync(p, { force: true });
      fs.symlinkSync(path.join(dir, 'no-such-target'), p);
    },
  },
  directory: {
    passes: false,
    make: (p) => {
      fs.rmSync(p, { force: true });
      fs.mkdirSync(p);
      fs.writeFileSync(path.join(p, 'kept'), 'kept\n');
    },
  },
  'inspection failure': { passes: false, make: (p) => fs.writeFileSync(p, ''), lstatFails: true },
};

for (const suffix of ['-wal', '-journal']) {
  for (const [shape, spec] of Object.entries(SIDECAR_SHAPES)) {
    test(`#872 sidecar ${suffix}, ${shape}: ${spec.passes ? 'the restore proceeds' : 'the restore refuses and changes nothing'}`, () => {
      const dir = scratch();
      const pair = restorePair(dir);
      const target = pair.db + suffix;
      spec.make(target, dir);
      const outside = () => ['empty-target', 'no-such-target'].map((name) => restoreFault.entryState(path.join(dir, name)));
      const before = { family: restoreFault.familyEntries(pair.db), outside: outside() };
      const realLstat = fs.lstatSync;
      if (spec.lstatFails) {
        fs.lstatSync = function (file, ...rest) {
          if (path.resolve(String(file)) === path.resolve(target)) {
            throw Object.assign(new Error(`EACCES: permission denied, lstat '${file}'`), { code: 'EACCES', syscall: 'lstat' });
          }
          return realLstat.call(this, file, ...rest);
        };
      }
      let result;
      try {
        result = restoreByteImage(pair.db, pair.backup);
      } finally {
        fs.lstatSync = realLstat;
      }
      if (spec.passes) {
        assertRestoredAndClean(pair, `${suffix} ${shape}`);
        return;
      }
      assert.equal(result && result.ok, false, `the restore refuses: ${JSON.stringify(result)}`);
      assert.equal(result.unchanged, true, JSON.stringify(result));
      assert.ok(result.reason.includes(target), result.reason);
      assert.deepEqual(restoreFault.familyEntries(pair.db), before.family, 'database and sidecars as they were, link text included');
      assert.deepEqual(outside(), before.outside, 'a link target is neither created nor changed');
      assert.equal(restoreFault.sha(pair.backup), pair.backupSha, 'backup unchanged');
      assert.deepEqual(restoreFault.strayBeside(pair.db), [], 'no staging copy left beside the database');
    });
  }
}

test('#872 a stale staging copy and its log are never published; the restore rebuilds from the backup', () => {
  const pair = restorePair(scratch());
  execSqlite('sqlite3', [`${pair.db}.osi-restore`, "CREATE TABLE t (label TEXT); INSERT INTO t VALUES ('stale');"]);
  fs.writeFileSync(`${pair.db}.osi-restore-wal`, 'not a log\n');
  const run = restoreFault.killedRestore(pair.db, pair.backup, 0);
  assert.equal(run.status, 0, run.stderr);
  assert.equal(run.result && run.result.ok, true, JSON.stringify(run.result));
  assertRestoredAndClean(pair, 'stale staging copy');
});

for (const kind of ['writer', 'publish']) {
  test(`#872 CLI migrate-cli.js: a restore that fails (${kind}) exits 3 and names the backup and the first step`, async () => {
    const { db, corpus, backupDir } = await failingDataMigrationDevice(scratch());
    const run = restoreFault.cliWithRestoreFault(path.join(__dirname, 'migrate-cli.js'),
      [db, '--backup-dir', backupDir, '--migrations-dir', corpus], db, kind);
    restoreFault.assertCliRestoreFailure(run, { db, backup: restoreFault.premigrateBackup(backupDir), kind });
  });
}
