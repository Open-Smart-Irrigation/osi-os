#!/usr/bin/env node
'use strict';
const fs = require('node:fs');
const { OLD_MARKERS, assertRepairHealth, retiredPayloadIdentity } = require('./recovery-hold');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { execFileSync } = require('node:child_process');

const SQLITE_TIMEOUT_MS = 120_000;
const SQLITE_MAX_BUFFER = 64 * 1024 * 1024;
const SQLITE_EXEC_OPTIONS = {
  encoding: 'utf8',
  timeout: SQLITE_TIMEOUT_MS,
  maxBuffer: SQLITE_MAX_BUFFER,
};

function sqliteDotQuote(value) {
  const text = String(value);
  if (/[\r\n]/.test(text)) throw new Error('sqlite .backup path must not contain a newline');
  return `"${text.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`;
}

function pruneBackups(dbPath, keep = 5) {
  const dir = path.dirname(dbPath);
  const prefix = `${path.basename(dbPath)}.bak-`;
  const backups = fs.readdirSync(dir).filter((f) => f.startsWith(prefix)).sort();
  const excess = backups.slice(0, Math.max(0, backups.length - keep));
  let removed = 0;
  for (const f of excess) {
    try {
      fs.unlinkSync(path.join(dir, f));
      removed++;
    } catch (err) {
      console.error(`[backup] failed to prune ${f} (non-fatal): ${err.message || err}`);
    }
  }
  return removed;
}

function backupDb(dbPath, { keep = 5 } = {}) {
  if (!fs.existsSync(dbPath)) {
    throw new Error(`refusing to back up: source DB does not exist: ${dbPath}`);
  }
  const stamp = new Date().toISOString().replace(/[:.]/g, '-');
  const backupPath = `${dbPath}.bak-${stamp}`;
  publishAtomic(backupPath, file => {
    execFileSync('sqlite3', [dbPath, `.backup ${sqliteDotQuote(file)}`], SQLITE_EXEC_OPTIONS);
    const check = checkStandalone(file, 'integrity_check');
    if (check !== 'ok') throw new Error(`backup integrity_check failed: ${check}`);
  }, { exclusive: true });
  try {
    pruneBackups(dbPath, keep);
  } catch (err) {
    console.error(`[backup] pruneBackups failed (non-fatal): ${err.message || err}`);
  }
  return backupPath;
}

const SIDECARS = ['-wal', '-shm', '-journal'];

function sqliteCorruption(error) {
  if (typeof error.status !== 'number' || error.signal || error.code) return false;
  const message = [error.stderr, error.stdout].join('\n');
  const codes = Array.from(message.matchAll(/^.+ \((\d+)\)\s*$/gm), match => Number(match[1]) & 255);
  if (!codes.length) return /malformed|file is not a database/i.test(message);
  return codes.every(code => code === 11 || code === 26);
}

// A normal, existing-file-only open lets SQLite replay a hot DELETE journal
// before verifying the live database. A busy, inaccessible or unavailable
// database is a failed check with no evidence that justifies restoration.
function liveQuickCheck(dbPath, immutable = false) {
  let result;
  try {
    const liveUri = pathToFileURL(dbPath);
    liveUri.searchParams.set('mode', 'rw');
    result = immutable ? checkStandalone(dbPath, 'quick_check') : execFileSync('sqlite3', ['-batch', '-bail', '-cmd', '.timeout 5000',
      liveUri.href, 'PRAGMA quick_check;'], SQLITE_EXEC_OPTIONS).trim();
  } catch (error) {
    if (sqliteCorruption(error)) return false;
    throw new Error('live database check could not complete; restoration refused: ' +
      (String(error.stderr || '').trim() || error.message));
  }
  if (!result) throw new Error('live database returned no quick_check result; restoration refused');
  return result === 'ok' && fs.statSync(dbPath).size >= 100;
}

// A standalone backup has no committed sidecars. An immutable read prevents
// SQLite from creating empty WAL files that would make a retry skip it.
function checkStandalone(file, pragma) {
  const uri = pathToFileURL(file);
  uri.searchParams.set('immutable', '1');
  return execFileSync('sqlite3', ['-batch', '-bail', '-readonly', uri.href,
    `PRAGMA ${pragma};`], SQLITE_EXEC_OPTIONS).trim();
}

// Even a failed SQLite open can delete a journal or rebuild a WAL index.
// Inspect the offline set in private first. Only a healthy set goes through
// the normal live open, which must still replay a hot rollback journal.
function checkLiveSet(dbPath) {
  const sidecars = SIDECARS.filter(ext => fs.lstatSync(dbPath + ext, { throwIfNoEntry: false }));
  // Even without sidecars, a writable open of a damaged WAL database can
  // create them. Keep the normal lock-aware check for healthy files.
  if (!sidecars.length) return liveQuickCheck(dbPath, true) && liveQuickCheck(dbPath);
  const dir = fs.mkdtempSync(path.join(path.dirname(dbPath), '.integrity-check-'));
  const copy = path.join(dir, 'live');
  try {
    for (const ext of ['', ...sidecars]) {
      if (!fs.lstatSync(dbPath + ext).isFile()) throw new Error('non-regular database or sidecar; restoration refused');
      fs.copyFileSync(dbPath + ext, copy + ext, fs.constants.COPYFILE_EXCL);
    }
    return liveQuickCheck(copy) && liveQuickCheck(dbPath);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

function newestBackupAge(dbPath, now) {
  const dir = path.dirname(dbPath);
  const prefix = `${path.basename(dbPath)}.bak-`;
  const backups = fs.readdirSync(dir).filter(f => f.startsWith(prefix)).sort();
  if (backups.length === 0) return Infinity;
  const newest = backups[backups.length - 1];
  const stat = fs.statSync(path.join(dir, newest));
  return now - stat.mtimeMs;
}

// Detect changes during the held recheck and potentially lengthy backup scan.
// Manual recovery still requires stopped writers.
function liveSetVersion(dbPath) {
  return ['', ...SIDECARS].map(ext => {
    const stat = fs.lstatSync(dbPath + ext, { bigint: true, throwIfNoEntry: false });
    return stat ? [stat.dev, stat.ino, stat.size, stat.ctimeNs].join(':') : '-';
  }).join('/');
}

function quarantine(dbPath, stamp) {
  const quarantinedTo = `${dbPath}.corrupt-${stamp}`;
  fs.renameSync(dbPath, quarantinedTo);
  for (const ext of SIDECARS) {
    const sidecar = dbPath + ext;
    if (fs.existsSync(sidecar)) {
      fs.renameSync(sidecar, quarantinedTo + ext);
    }
  }
  return quarantinedTo;
}

// Validate exactly the bytes we will publish. A staging or I/O failure
// aborts recovery rather than silently falling back to older history.
function stagePassingBackup(dbPath, candidate) {
  const dir = path.dirname(dbPath);
  const prefix = `${path.basename(dbPath)}.bak-`;
  const backups = fs.readdirSync(dir).filter(f => f.startsWith(prefix) &&
    !SIDECARS.some(ext => f.endsWith(ext))).sort().reverse();
  for (const name of backups) {
    const file = path.join(dir, name);
    const stat = fs.lstatSync(file);
    const sidecar = SIDECARS.find(ext => fs.lstatSync(file + ext, { throwIfNoEntry: false }));
    if (!stat.isFile() || stat.size < 100 || sidecar) {
      console.error(`[osi-db-integrity] rejected ${file}: ${sidecar ? 'has sidecar ' + sidecar : 'not a regular SQLite file'}`);
      continue;
    }
    fs.copyFileSync(file, candidate, fs.constants.COPYFILE_EXCL);
    let check;
    try {
      check = checkStandalone(candidate, 'integrity_check');
    } catch (error) {
      if (!sqliteCorruption(error)) throw error;
      check = [error.stderr, error.stdout].join('\n').trim();
    }
    if (fs.statSync(candidate).size !== stat.size) throw new Error('backup size changed while staging ' + file);
    if (check === 'ok') return file;
    console.error(`[osi-db-integrity] rejected ${file}: integrity_check: ${check.slice(0, 512)}`);
    fs.unlinkSync(candidate);
  }
  return null;
}

// The boot check always derives a new file from a complete source. Keep
// partial copies private so neither startup nor the next check can use one.
function publishAtomic(target, write, { exclusive = false } = {}) {
  const dir = path.dirname(target);
  const staging = fs.mkdtempSync(path.join(dir, '.integrity-stage-'));
  const file = path.join(staging, 'candidate');
  try {
    write(file);
    const fd = fs.openSync(file, 'r');
    try {
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    if (exclusive) {
      fs.linkSync(file, target);
    } else {
      fs.renameSync(file, target);
    }
    const directory = fs.openSync(dir, 'r');
    try {
      fs.fsyncSync(directory);
    } finally {
      fs.closeSync(directory);
    }
  } finally {
    fs.rmSync(staging, { recursive: true, force: true });
  }
}

function writeStamp(dbPath, data) {
  const stampPath = path.join(path.dirname(dbPath), '.integrity-recovery.json');
  publishAtomic(stampPath, file => fs.writeFileSync(file, JSON.stringify(data, null, 2) + '\n'));
  return stampPath;
}

function syncDirectory(dir) {
  const fd = fs.openSync(dir, 'r');
  try {
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
}

function recordHold(marker) {
  // Existence alone holds the boot, even if a media error prevents the
  // diagnostic text or the marker's fsync from making it to storage.
  const fd = fs.openSync(marker, 'wx', 0o600);
  try {
    fs.writeFileSync(fd, 'Database recovery is in progress or held. Inspect the preserved database and backups before clearing this record.\n');
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
  syncDirectory(path.dirname(marker));
}

function clearHold(marker, owned) {
  const current = fs.lstatSync(marker);
  if (!current.isFile() || current.dev !== owned.dev || current.ino !== owned.ino) throw new Error('database recovery hold changed; preserve it');
  fs.unlinkSync(marker);
  try {
    syncDirectory(path.dirname(marker));
  } catch (error) {
    recordHold(marker);
    throw error;
  }
}

async function runBootIntegrityCheck(dbPath, opts = {}) {
  const { recentBackupMaxAgeMs = 24 * 3600 * 1000, backupKeep = 5, now = Date.now() } = opts;
  const marker = dbPath + '.osi-recovery';

  for (const suffix of ['.osi-recovery', ...OLD_MARKERS]) {
    if (fs.lstatSync(dbPath + suffix, { throwIfNoEntry: false })) return { status: 'held', marker: dbPath + suffix };
  }
  if (!fs.lstatSync(dbPath, { throwIfNoEntry: false })) {
    for (const suffix of ['-wal', '-shm', '-journal']) {
      if (fs.lstatSync(dbPath + suffix, { throwIfNoEntry: false })) return { status: 'held', marker: dbPath + suffix };
    }
  }
  const live = fs.lstatSync(dbPath, { throwIfNoEntry: false });
  if (!live) return { status: 'ok-missing' };
  if (!live.isFile()) throw new Error('live database is not a regular file; restoration refused');

  if (checkLiveSet(dbPath)) {
    const age = newestBackupAge(dbPath, now);
    if (age >= recentBackupMaxAgeMs) {
      try { backupDb(dbPath, { keep: backupKeep }); } catch (err) {
        console.error(`[osi-db-integrity] opportunistic backup failed (non-fatal): ${err.message}`);
      }
    }
    return { status: 'ok' };
  }

  recordHold(marker);
  const ownedHold = fs.lstatSync(marker);
  // A concurrent recovery can finish between our first check and acquiring
  // the hold. Recheck before replacing anything under the exclusive marker.
  const version = liveSetVersion(dbPath);
  let liveRecovered;
  try {
    liveRecovered = checkLiveSet(dbPath);
  } catch (error) {
    clearHold(marker, ownedHold);
    throw error;
  }
  if (liveRecovered) {
    clearHold(marker, ownedHold);
    return { status: 'ok' };
  }
  const dir = path.dirname(dbPath);
  const staging = fs.mkdtempSync(path.join(dir, '.integrity-restore-'));
  const candidate = path.join(staging, 'candidate');
  try {
    const goodBackup = stagePassingBackup(dbPath, candidate);
    if (!goodBackup) {
      const stampPath = writeStamp(dbPath, { event: 'unrecoverable', timestamp: new Date(now).toISOString() });
      return { status: 'unrecoverable', marker, stampPath };
    }
    const fd = fs.openSync(candidate, 'r');
    try {
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }

    for (const suffix of OLD_MARKERS) {
      if (fs.lstatSync(dbPath + suffix, { throwIfNoEntry: false })) return { status: 'held', marker: dbPath + suffix };
    }
    const currentHold = fs.lstatSync(marker, { throwIfNoEntry: false });
    if (!currentHold?.isFile() || currentHold.dev !== ownedHold.dev || currentHold.ino !== ownedHold.ino) return { status: 'held', marker };
    const stamp = new Date(now).toISOString().replace(/[:.]/g, '-');
    if (liveSetVersion(dbPath) !== version) throw new Error('live database set changed; restoration refused');
    const quarantinedTo = quarantine(dbPath, stamp);
    syncDirectory(dir);
    fs.linkSync(candidate, dbPath);
    syncDirectory(dir);
    const stampPath = writeStamp(dbPath, {
      event: 'recovered',
      restoredFrom: goodBackup,
      quarantinedTo,
      timestamp: new Date(now).toISOString(),
    });
    clearHold(marker, ownedHold);
    return { status: 'recovered', restoredFrom: goodBackup, quarantinedTo, stampPath };
  } finally {
    fs.rmSync(staging, { recursive: true, force: true });
  }
}

function checkRepairHealth(dbPath, flowsPath) {
  assertRepairHealth(dbPath, flowsPath);
  const check = execFileSync('sqlite3', ['-init', '/dev/null', '-batch', '-bail', '-readonly', '-cmd', '.timeout 30000', dbPath, 'PRAGMA integrity_check; PRAGMA foreign_key_check;'], SQLITE_EXEC_OPTIONS).trim();
  if (check !== 'ok') throw new Error('repaired database health check failed: ' + check);
}

function recordRepairHealth(dbPath, flowsPath) {
  checkRepairHealth(dbPath, flowsPath);
  const proof = { kind: 'legacy-device-retirement-health', ...retiredPayloadIdentity(flowsPath) };
  publishAtomic(path.join(dbPath + '.osi-recovery', 'retirement-health.json'), file => fs.writeFileSync(file, JSON.stringify(proof) + '\n', { mode: 0o600 }));
}

if (require.main === module && process.argv[2] === '--record-repair-health') {
  try { recordRepairHealth(process.argv[3], process.argv[4]); }
  catch (error) { console.error('HELD: ' + error.message); process.exitCode = 1; }
} else if (require.main === module && process.argv[2] === '--repair-health-check') {
  try { checkRepairHealth(process.argv[3], process.argv[4]); }
  catch (error) { console.error('HELD: ' + error.message); process.exitCode = 1; }
} else if (require.main === module) {
  const dbPath = process.argv[2] || '/data/db/farming.db';
  runBootIntegrityCheck(dbPath).then(result => {
    console.error(`[osi-db-integrity] ${result.status}${result.restoredFrom ? ` (restored from ${result.restoredFrom})` : ''}${result.quarantinedTo ? ` (quarantined to ${result.quarantinedTo})` : ''}`);
    if (result.marker) console.error('[osi-db-integrity] HELD: resolve ' + result.marker + ' before starting Node-RED');
    process.exit(result.marker ? 1 : 0);
  }).catch(err => {
    console.error(`[osi-db-integrity] FATAL: ${err.message}`);
    process.exit(1);
  });
}

module.exports = { runBootIntegrityCheck, checkRepairHealth, recordRepairHealth };
