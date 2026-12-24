'use strict';
// #872 test helper: fault injection around restoreByteImage() on disposable
// SQLite fixtures. Nothing here touches a real database.
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const { spawnSync } = require('node:child_process');
const assert = require('node:assert/strict');

const SIDECARS = ['-wal', '-shm', '-journal'];
const MIGRATE_CLI = path.join(__dirname, '..', 'migrate-cli.js');
const KILLED = 86;
const WRITER_BYTES = 'frames of a writer that is still running\n';

const sha = (file) => crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');

function readOrNull(file) {
  try {
    return fs.readFileSync(file).toString('base64');
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
}

// The database file and its sidecars, byte for byte (null = absent).
function familyState(db) {
  const out = { main: readOrNull(db) };
  for (const suffix of SIDECARS) out[suffix] = readOrNull(db + suffix);
  return out;
}

// One directory entry as lstat sees it, never following a symbolic link:
// absent, a symbolic link and its text, a directory and its listing, a
// regular file's hash, size and mode, or another file type.
function entryState(file) {
  let stat;
  try {
    stat = fs.lstatSync(file);
  } catch (error) {
    if (error.code === 'ENOENT') return { kind: 'absent' };
    throw error;
  }
  if (stat.isSymbolicLink()) return { kind: 'symlink', target: fs.readlinkSync(file) };
  if (stat.isDirectory()) return { kind: 'dir', entries: fs.readdirSync(file).sort() };
  if (stat.isFile()) return { kind: 'file', sha: sha(file), size: stat.size, mode: stat.mode & 0o7777 };
  return { kind: 'other', mode: stat.mode };
}

// The database and its sidecars, entry by entry, with lstat.
function familyEntries(db) {
  const out = { main: entryState(db) };
  for (const suffix of SIDECARS) out[suffix] = entryState(db + suffix);
  return out;
}

// Sidecars of a stopped database that carry no committed data: a shared
// memory index and an empty write-ahead log. In rollback-journal mode SQLite
// ignores both, so the fixture database stays readable.
function plantSidecars(db) {
  fs.writeFileSync(db + '-shm', 'shm-of-the-failed-image\n');
  fs.writeFileSync(db + '-wal', '');
}

// Entries beside <db> named after it that are not the database, a sidecar
// or the runner's own .bak- copies: a staging copy left behind.
function strayBeside(db) {
  const base = path.basename(db);
  return fs.readdirSync(path.dirname(db)).filter((name) => name.startsWith(base) &&
    name !== base && !SIDECARS.some((s) => name === base + s) && !name.startsWith(`${base}.bak-`));
}

function premigrateBackup(backupDir) {
  const found = fs.readdirSync(backupDir).filter((name) => name.includes('.premigrate-'));
  if (found.length !== 1) throw new Error(`expected one persistent backup in ${backupDir}: ${found}`);
  return path.join(backupDir, found[0]);
}

// Patches fs in this process. A copy whose source lies in <backupDir> is the
// restore staging the backup: 'enospc' writes half of it and fails with
// ENOSPC; 'corrupt' copies it and overwrites 64 bytes of page 2. The state of
// the database family is recorded at the restore's first step (that copy, or
// the first removal, rename or copy onto the database family, whichever
// comes first), before anything in it can change.
function injectRestoreFault(db, backupDir, kind) {
  const real = { copyFileSync: fs.copyFileSync, rmSync: fs.rmSync, unlinkSync: fs.unlinkSync, renameSync: fs.renameSync };
  const family = new Set([db, ...SIDECARS.map((s) => db + s)].map((p) => path.resolve(p)));
  const inFamily = (p) => family.has(path.resolve(String(p)));
  const fromBackup = (src) => path.resolve(String(src)).startsWith(path.resolve(backupDir) + path.sep);
  const state = { before: null, backup: null, backupSha: null, fired: 0 };
  const touch = () => { if (!state.before) state.before = familyState(db); };
  fs.copyFileSync = function (src, dest, ...rest) {
    if (fromBackup(src)) {
      touch();
      state.fired += 1;
      state.backup = path.resolve(String(src));
      if (!state.backupSha) state.backupSha = sha(src);
      if (kind === 'enospc') {
        const bytes = fs.readFileSync(src);
        fs.writeFileSync(dest, bytes.subarray(0, Math.floor(bytes.length / 2)));
        const error = new Error(`ENOSPC: no space left on device, copyfile '${src}' -> '${dest}'`);
        Object.assign(error, { code: 'ENOSPC', errno: -28, syscall: 'copyfile' });
        throw error;
      }
      const result = real.copyFileSync.call(this, src, dest, ...rest);
      if (kind === 'corrupt') {
        const fd = fs.openSync(dest, 'r+');
        try {
          fs.writeSync(fd, Buffer.alloc(64, 0xff), 0, 64, 4096);
        } finally {
          fs.closeSync(fd);
        }
      }
      return result;
    }
    if (inFamily(dest)) touch();
    return real.copyFileSync.call(this, src, dest, ...rest);
  };
  fs.rmSync = function (target, ...rest) {
    if (inFamily(target)) touch();
    return real.rmSync.call(this, target, ...rest);
  };
  fs.unlinkSync = function (target, ...rest) {
    if (inFamily(target)) touch();
    return real.unlinkSync.call(this, target, ...rest);
  };
  fs.renameSync = function (from, to) {
    if (inFamily(from) || inFamily(to)) touch();
    return real.renameSync.call(this, from, to);
  };
  return { state, restore: () => Object.assign(fs, real) };
}

// Runs restoreByteImage(db, backup) in a child that exits on the spot (no
// catch, no finally) right after its <k>-th filesystem call; with <midCopy>,
// the k-th call is a copy from the backup that exits after writing half of
// it. k = 0 runs to the end. Returns { status, count, result }.
function killedRestore(db, backup, k, { midCopy = false } = {}) {
  const run = spawnSync(process.execPath, ['-e', `
    const fs = require('node:fs');
    const path = require('node:path');
    const { restoreByteImage } = require(${JSON.stringify(MIGRATE_CLI)});
    const backup = path.resolve(${JSON.stringify(backup)});
    const limit = ${Number(k)};
    const midCopy = ${midCopy ? 'true' : 'false'};
    const realWrite = fs.writeFileSync;
    let count = 0;
    let depth = 0;
    // Only top-level calls count: rmSync calls unlinkSync itself.
    for (const name of ['copyFileSync', 'rmSync', 'unlinkSync', 'renameSync', 'writeFileSync', 'fsyncSync', 'chmodSync', 'chownSync']) {
      const real = fs[name];
      fs[name] = function (...args) {
        if (depth > 0) return real.apply(this, args);
        count += 1;
        if (midCopy && count === limit && name === 'copyFileSync' && path.resolve(String(args[0])) === backup) {
          const bytes = fs.readFileSync(args[0]);
          realWrite(args[1], bytes.subarray(0, Math.floor(bytes.length / 2)));
          process.exit(${KILLED});
        }
        depth += 1;
        let result;
        try { result = real.apply(this, args); } finally { depth -= 1; }
        if (!midCopy && count === limit) process.exit(${KILLED});
        return result;
      };
    }
    let result;
    try { result = restoreByteImage(${JSON.stringify(db)}, backup); }
    catch (error) { result = { threw: error.message }; }
    process.stdout.write(JSON.stringify({ count, result }));
  `], { encoding: 'utf8' });
  let parsed = {};
  try { parsed = JSON.parse(run.stdout || '{}'); } catch (_) { parsed = { raw: run.stdout }; }
  return { status: run.status, stderr: run.stderr, ...parsed };
}

// Indices of copyFileSync calls whose source is <backup> in a full run, in
// the same numbering killedRestore() uses.
function copyStepsFromBackup(db, backup) {
  const run = spawnSync(process.execPath, ['-e', `
    const fs = require('node:fs');
    const path = require('node:path');
    const { restoreByteImage } = require(${JSON.stringify(MIGRATE_CLI)});
    const backup = path.resolve(${JSON.stringify(backup)});
    let count = 0;
    let depth = 0;
    const steps = [];
    for (const name of ['copyFileSync', 'rmSync', 'unlinkSync', 'renameSync', 'writeFileSync', 'fsyncSync', 'chmodSync', 'chownSync']) {
      const real = fs[name];
      fs[name] = function (...args) {
        if (depth > 0) return real.apply(this, args);
        count += 1;
        if (name === 'copyFileSync' && path.resolve(String(args[0])) === backup) steps.push(count);
        depth += 1;
        try { return real.apply(this, args); } finally { depth -= 1; }
      };
    }
    try { restoreByteImage(${JSON.stringify(db)}, backup); } catch (_) {}
    process.stdout.write(JSON.stringify(steps));
  `], { encoding: 'utf8' });
  if (run.status !== 0) throw new Error(run.stderr);
  return JSON.parse(run.stdout);
}

// Records, in a child, the order of the restore's steps: copies, file and
// directory fsyncs, integrity checks (sqlite3 runs), removals, renames.
function recordRestoreSteps(db, backup) {
  const run = spawnSync(process.execPath, ['-e', `
    const fs = require('node:fs');
    const path = require('node:path');
    const cp = require('node:child_process');
    const events = [];
    const realExec = cp.execFileSync;
    cp.execFileSync = function (file, args, ...rest) {
      if (file === 'sqlite3' && Array.isArray(args) && args.some((a) => /integrity_check/.test(String(a)))) {
        events.push({ op: 'integrity', path: path.resolve(String(args.find((a) => !String(a).startsWith('-') && !/integrity_check/.test(String(a))))) });
      }
      return realExec.call(this, file, args, ...rest);
    };
    const realOpen = fs.openSync, realClose = fs.closeSync, realFsync = fs.fsyncSync;
    const fds = new Map();
    fs.openSync = function (file, ...rest) {
      const fd = realOpen.call(this, file, ...rest);
      fds.set(fd, { path: path.resolve(String(file)), dir: fs.fstatSync(fd).isDirectory() });
      return fd;
    };
    fs.closeSync = function (fd) { fds.delete(fd); return realClose.call(this, fd); };
    fs.fsyncSync = function (fd) {
      const f = fds.get(fd);
      if (f) events.push({ op: f.dir ? 'fsync-dir' : 'fsync-file', path: f.path });
      return realFsync.call(this, fd);
    };
    for (const name of ['copyFileSync', 'renameSync']) {
      const real = fs[name];
      fs[name] = function (from, to, ...rest) {
        const result = real.call(this, from, to, ...rest);
        events.push({ op: name === 'copyFileSync' ? 'copy' : 'rename', from: path.resolve(String(from)), to: path.resolve(String(to)) });
        return result;
      };
    }
    let removing = 0;
    for (const name of ['rmSync', 'unlinkSync']) {
      const real = fs[name];
      fs[name] = function (target, ...rest) {
        if (removing > 0) return real.call(this, target, ...rest);
        const existed = Boolean(fs.lstatSync(target, { throwIfNoEntry: false }));
        removing += 1;
        let result;
        try { result = real.call(this, target, ...rest); } finally { removing -= 1; }
        if (existed) events.push({ op: 'rm', path: path.resolve(String(target)) });
        return result;
      };
    }
    const { restoreByteImage } = require(${JSON.stringify(MIGRATE_CLI)});
    let result;
    try { result = restoreByteImage(${JSON.stringify(db)}, ${JSON.stringify(backup)}); }
    catch (error) { result = { threw: error.message }; }
    process.stdout.write(JSON.stringify({ events, result }));
  `], { encoding: 'utf8' });
  if (run.status !== 0) throw new Error(run.stderr);
  return JSON.parse(run.stdout);
}

// The rules for a CLI whose restore failed (#872): exit 3, the backup named,
// the copy-together instruction and the recovery document. 'writer' fails
// before anything changes, so the claim that the files were left unchanged
// must be there and the log must be kept; 'publish' fails after the restore
// started to change them, so the claim must be absent.
function assertCliRestoreFailure(run, { db, backup, kind }) {
  const out = `${run.stdout}${run.stderr}`;
  assert.equal(run.status, 3, `exit code\n${out}`);
  assert.ok(out.includes(`backup at ${backup}`), out);
  assert.ok(out.includes('copy the database and its sidecars together before any other action'), out);
  assert.ok(out.includes('docs/operations/damaged-farm-database.md'), out);
  if (kind === 'writer') {
    assert.ok(out.includes('the database and its WAL and journal were left unchanged'), out);
    assert.equal(fs.readFileSync(`${db}-wal`, 'utf8'), WRITER_BYTES, 'the log is kept');
    assert.notEqual(sha(db), sha(backup), 'the failed image stays at the database path');
    assert.deepEqual(strayBeside(db), [], 'no staging copy left beside the database');
  } else {
    assert.ok(!out.includes('left unchanged'), out);
  }
}

// Spawns a CLI with restore-fault-preload.js loaded and the fault named in
// OSI_TEST_RESTORE_FAULT ('writer' or 'publish', see that file).
function cliWithRestoreFault(script, args, db, kind) {
  return spawnSync(process.execPath, ['-r', path.join(__dirname, 'restore-fault-preload.js'), script, ...args], {
    encoding: 'utf8',
    env: { ...process.env, OSI_TEST_RESTORE_FAULT: JSON.stringify({ db: path.resolve(db), kind }) },
  });
}

module.exports = {
  SIDECARS, KILLED, sha, familyState, entryState, familyEntries, plantSidecars, strayBeside, premigrateBackup,
  injectRestoreFault, killedRestore, copyStepsFromBackup, recordRestoreSteps, cliWithRestoreFault,
  assertCliRestoreFailure, WRITER_BYTES,
};
