#!/usr/bin/env node
'use strict';
// Option B Stage 1 deploy-time runner entrypoint.
// Wraps lib/osi-migrate applyPending with a persistent fsync'd pre-migration
// backup and byte-image restore on failure. deploy.sh owns Node-RED stop/start.
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { cliRunner } = require('../lib/osi-migrate/runner-iface');
const { applyPending } = require('../lib/osi-migrate');
const { loadMigrationCorpus, resolveCorpus } = require('../lib/osi-migrate/migrations-loader');
const { ensureLedger, getApplied } = require('../lib/osi-migrate/ledger');
const { assertNoLegacyDeviceCatalog } = require('../lib/osi-migrate/legacy-device-catalog');
const { pruneByPrefix, pruneCandidates, SIDE_FILE_SUFFIXES } = require('../lib/osi-migrate/backup');

const REPO = path.resolve(__dirname, '..');
const DEFAULT_MIGRATIONS_DIR = path.join(REPO, 'database/migrations/ordered');

function fsyncPath(p) {
  const fd = fs.openSync(p, fs.constants.O_RDONLY);
  try {
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
}

function offDeviceBackup(dbPath, backupDir) {
  fs.mkdirSync(backupDir, { recursive: true });
  const stamp = new Date().toISOString().replace(/[:.]/g, '-');
  const dest = path.join(backupDir, `${path.basename(dbPath)}.premigrate-${stamp}`);
  fs.copyFileSync(dbPath, dest);
  const integrity = execFileSync('sqlite3', [dest, 'PRAGMA integrity_check'], {
    encoding: 'utf8',
  }).trim();
  if (integrity !== 'ok') {
    throw new Error(`off-device backup integrity_check failed: ${integrity}`);
  }
  fsyncPath(dest);
  fsyncPath(backupDir);
  return dest;
}

async function pendingRisksAfterApplied(dbPath, migrationsDir, corpus) {
  corpus = resolveCorpus(migrationsDir, corpus);
  const runner = cliRunner(dbPath);
  await ensureLedger(runner);
  const appliedOk = new Set(
    (await getApplied(runner)).filter((m) => m.status === 'applied').map((m) => m.version)
  );
  return corpus.migrations
    .filter((m) => !appliedOk.has(m.version))
    .map((m) => m.risk);
}

const SQLITE_SIDECARS = ['-wal', '-shm', '-journal'];
const DAMAGED_DB_DOC = 'docs/operations/damaged-farm-database.md';

// integrity_check of a staged copy, opened read-only so the check cannot
// change the file after it was synced. null when ok, else the first line
// sqlite3 printed.
function stagedIntegrityFault(file) {
  try {
    const out = execFileSync('sqlite3', ['-readonly', file, 'PRAGMA integrity_check'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim();
    return out === 'ok' ? null : out.split('\n')[0];
  } catch (error) {
    return String(error.stderr || error.message).trim().split('\n')[0];
  }
}

// #872: a -wal or -journal that holds data belongs to the failed image (a
// writer is still running or a write was cut), and removing it can lose the
// failure record. Only a missing entry or an empty regular file passes. lstat,
// so a symbolic link is refused and never followed. -shm is not inspected.
function sidecarRefusal(dbPath) {
  for (const suffix of ['-wal', '-journal']) {
    const target = dbPath + suffix;
    let stat;
    try {
      stat = fs.lstatSync(target);
    } catch (error) {
      if (error && error.code === 'ENOENT') continue;
      return `could not inspect ${target}: ${error.message}`;
    }
    if (stat.isSymbolicLink()) return `${target} is a symbolic link`;
    if (!stat.isFile()) return `${target} is not a regular file`;
    if (stat.size > 0) return `${target} holds ${stat.size} bytes`;
  }
  return null;
}

// Restores <backupPath> over <dbPath> with writers stopped (#872). The backup
// is copied to a staging file beside the database, synced and checked before
// anything of the database changes. The failed image's sidecars go next, and
// their removal is on storage before the staging file is renamed over the
// database. The backup is only read. Returns { ok, unchanged, reason }:
// unchanged is true only when the database and its -wal and -journal were not
// touched.
function restoreByteImage(dbPath, backupPath) {
  const refusal = sidecarRefusal(dbPath);
  if (refusal) {
    return { ok: false, unchanged: true, reason: `${refusal}; stop every writer and let SQLite checkpoint before restoring` };
  }
  const dir = path.dirname(dbPath);
  const staged = `${dbPath}.osi-restore`;
  const removeStaged = () => {
    for (const suffix of ['', ...SQLITE_SIDECARS]) fs.rmSync(staged + suffix, { force: true });
  };
  try {
    removeStaged();
    fs.copyFileSync(backupPath, staged, fs.constants.COPYFILE_EXCL);
    fsyncPath(staged);
    const fault = stagedIntegrityFault(staged);
    if (fault !== null) throw new Error(`integrity_check of the staged copy failed: ${fault}`);
    for (const suffix of SQLITE_SIDECARS) fs.rmSync(staged + suffix, { force: true });
  } catch (error) {
    let reason = `staging failed: ${error.message}`;
    try {
      removeStaged();
    } catch (cleanup) {
      reason += `; staged copy ${staged} not removed: ${cleanup.message}`;
    }
    return { ok: false, unchanged: true, reason };
  }
  try {
    for (const suffix of SQLITE_SIDECARS) fs.rmSync(dbPath + suffix, { force: true });
    fsyncPath(dir);
    fs.renameSync(staged, dbPath);
    fsyncPath(dir);
  } catch (error) {
    return { ok: false, unchanged: false, reason: `publishing the staged copy failed: ${error.message}` };
  }
  return { ok: true, unchanged: false, reason: null };
}

// The error every caller throws when its restore failed (#872): exit code 3,
// the backup named, and the operator's first step. The unchanged-files claim
// appears only when restoreByteImage() proved it.
function restoreFailedError(context, backupPath, restore) {
  const what = restore.unchanged
    ? `the restore did not replace the database (${restore.reason}); the database and its WAL and journal were left unchanged`
    : `the restore failed (${restore.reason})`;
  const e = new Error(`${context} AND ${what}; backup at ${backupPath}; copy the database and its sidecars together before any other action and see ${DAMAGED_DB_DOC}`);
  e.code = 3;
  return e;
}

// Hard floor of 1: an errant/garbage MIGRATE_BACKUP_KEEP must NEVER let
// retention delete every persistent pre-migration backup.
function resolveKeep() {
  return Math.max(1, Number.parseInt(process.env.MIGRATE_BACKUP_KEEP, 10) || 3);
}

// Best-effort, non-fatal: prune of the .premigrate- pile must never fail an
// already-verified backup or mark the migration failed/repair_required.
// `exclude` (the just-created backup's basename, if any) is passed through to
// pruneByPrefix so it is never a deletion candidate regardless of `keep`.
function pruneOldPremigrateBackups(backupDir, dbPath, keep, log, exclude) {
  const prefix = `${path.basename(dbPath)}.premigrate-`;
  try {
    const removed = pruneByPrefix(backupDir, prefix, keep, exclude, log);
    if (removed) log(`[migrate] pruned ${removed} old pre-migration backup(s), keeping newest ${keep}`);
    return removed;
  } catch (err) {
    log(`[migrate] prune of old pre-migration backups failed (non-fatal): ${err.message || err}`);
    return 0;
  }
}

async function runMigrateCli({
  dbPath,
  backupDir,
  migrationsDir = DEFAULT_MIGRATIONS_DIR,
  log = console.error,
  pruneOnly = false,
  prunePlan = false,
}) {
  if (!dbPath) {
    throw new Error('usage: migrate-cli.js <db> --backup-dir <dir> [--migrations-dir <dir>] [--prune-only | --prune-plan]');
  }
  if (!backupDir) {
    throw new Error('refusing: --backup-dir is required (persistent pre-migration backup)');
  }

  // Loaded before the --prune-only branch on purpose: the issue 397 plan
  // requires a valid corpus before any backup creation or pruning, and
  // scripts/migration-caller-corpus.test.js pins that an invalid corpus
  // prunes nothing. Pruning itself never reads the corpus. deploy.sh calls
  // --prune-only only after fetch_migration_runner has validated the corpus,
  // and tolerates its failure (`|| true`).
  const corpus = loadMigrationCorpus(migrationsDir);
  const keep = resolveKeep();

  if (prunePlan) {
    // --prune-plan: the KiB the prune would free, with the same retention
    // (newest MIGRATE_BACKUP_KEEP kept). Reads only; creates nothing.
    const { present, excess } = pruneCandidates(backupDir, `${path.basename(dbPath)}.premigrate-`, keep);
    let bytes = 0;
    for (const f of excess) for (const name of [f, ...SIDE_FILE_SUFFIXES.map((s) => f + s)]) if (present.has(name)) bytes += fs.statSync(path.join(backupDir, name)).size;
    process.stdout.write(`${Math.floor(bytes / 1024)}\n`);
    return { prunePlanKb: Math.floor(bytes / 1024) };
  }

  if (pruneOnly) {
    // --prune-only touches only backup FILES under backupDir, never the DB —
    // safe to run with Node-RED/writers up. Used by deploy.sh as a best-effort
    // self-heal prune ahead of the disk preflight gate on an already-full
    // machine, and does not stop writers, back up, or apply anything.
    fs.mkdirSync(backupDir, { recursive: true });
    pruneOldPremigrateBackups(backupDir, dbPath, keep, log);
    return { pruned: true };
  }

  if (!fs.existsSync(dbPath)) {
    throw new Error(`refusing: database file does not exist: ${dbPath}`);
  }

  await assertNoLegacyDeviceCatalog(cliRunner(dbPath, { readOnly: true }));
  fs.mkdirSync(backupDir, { recursive: true });

  const risks = await pendingRisksAfterApplied(dbPath, migrationsDir, corpus);
  const needsBackup = risks.some((r) => r === 'destructive' || r === 'data');
  let offDevice = null;
  if (needsBackup) {
    offDevice = offDeviceBackup(dbPath, backupDir);
    log(`[migrate] persistent pre-migration backup: ${offDevice} (fsync'd, integrity ok)`);
  } else {
    log('[migrate] no destructive/data migration pending; persistent backup not required');
  }

  // Retention runs UNCONDITIONALLY (both the needsBackup and !needsBackup
  // branches) and BEFORE applyPending, so additive-only deploys also trim the
  // pile and freed space is available to the migration about to run.
  pruneOldPremigrateBackups(backupDir, dbPath, keep, log, offDevice ? path.basename(offDevice) : undefined);

  try {
    const res = await applyPending(cliRunner(dbPath), {
      migrationsDir,
      corpus,
      appVersion: 'stage1-deploy',
      writersStopped: true,
    });
    log(`[migrate] applied: ${JSON.stringify(res.applied)}`);
    return { applied: res.applied, offDeviceBackup: offDevice, restored: false };
  } catch (err) {
    log(`[migrate] FAILED during applyPending: ${err.message}`);
    if (!offDevice) {
      log('[migrate] additive-only failure; runner rolled back, no byte-image restore needed');
      throw err;
    }
    log(`[migrate] restoring pre-migration byte image from ${offDevice}`);
    const restore = restoreByteImage(dbPath, offDevice);
    if (!restore.ok) {
      throw restoreFailedError('migration failed', offDevice, restore);
    }
    const e = new Error(`migration failed; DB restored from ${offDevice}: ${err.message}`);
    e.code = 1;
    e.restored = true;
    throw e;
  }
}

function parseArgs(argv) {
  const opts = { dbPath: null, backupDir: null, migrationsDir: DEFAULT_MIGRATIONS_DIR, pruneOnly: false, prunePlan: false };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--backup-dir') {
      opts.backupDir = argv[++i];
    } else if (arg === '--migrations-dir') {
      opts.migrationsDir = path.resolve(argv[++i] || '');
    } else if (arg === '--prune-only') {
      opts.pruneOnly = true;
    } else if (arg === '--prune-plan') {
      opts.prunePlan = true;
    } else if (!opts.dbPath) {
      opts.dbPath = arg;
    } else {
      throw new Error(`unknown argument: ${arg}`);
    }
  }
  return opts;
}

if (require.main === module) {
  (async () => {
    try {
      await runMigrateCli(parseArgs(process.argv.slice(2)));
      process.exit(0);
    } catch (err) {
      console.error(`[migrate] ${err.message}`);
      process.exit(Number.isInteger(err.code) ? err.code : 2);
    }
  })();
}

module.exports = {
  runMigrateCli,
  parseArgs,
  // Exported for reuse by scripts/reconcile-ledger-numbering.js, which needs
  // the SAME persistent, fsync'd, retention-pruned off-device backup contract
  // (not lib/osi-migrate/backup.js's `backupDb`, which is the runner's own
  // per-migration `.bak-` sibling-file backup used inside applyPending).
  offDeviceBackup,
  restoreByteImage,
  restoreFailedError,
  resolveKeep,
  pruneOldPremigrateBackups,
  pendingRisksAfterApplied,
};
