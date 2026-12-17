'use strict';

// Offline only. Inputs are stationary, synthetic files under the test root.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { spawnSync, execFileSync } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');
const { performance } = require('node:perf_hooks');
const { classify } = require('../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-helper/startup');
const scratch = require('./helpers/test-owned-scratch').createTestScratch('osi-uncertain-');

// Match the background check without importing its ten-minute timer or retry.
const sql = "PRAGMA quick_check(1); SELECT 'core_tables=' || count(*) FROM sqlite_master " +
  "WHERE type='table' AND name IN ('users','devices','irrigation_zones');";

function trial(source, { enabled = false, prior = 'unknown', fenced = false, budget = 5000 } = {}) {
  const start = performance.now();
  const remaining = () => Math.floor(budget - (performance.now() - start));
  let outcome = 'inconclusive';
  try {
    if (!enabled) { outcome = 'off'; return outcome; }
    if (prior === 'clean') { outcome = 'skip'; return outcome; }
    if (!fenced || fs.existsSync(source + '-journal')) return outcome;
    const copy = path.join(scratch(), 'copy.db');
    // A read-only SQLite connection can still create or update SHM. Only
    // open the private copy. Rebuild its WAL index from the copied WAL.
    for (const suffix of ['', '-wal']) {
      if (suffix && !fs.existsSync(source + suffix)) continue;
      const timeout = remaining();
      if (timeout <= 0) return outcome;
      execFileSync('cp', ['--', source + suffix, copy + suffix], { timeout, killSignal: 'SIGKILL', stdio: 'ignore' });
    }
    const timeout = remaining();
    if (timeout <= 0) return outcome;
    const result = spawnSync('sqlite3', ['-init', '/dev/null', '-readonly', copy, sql],
      { timeout, killSignal: 'SIGKILL', encoding: 'utf8' });
    if (remaining() <= 0 || result.error || result.signal) return outcome;
    const status = classify(result).status;
    if (['healthy', 'damaged', 'missing_core_tables'].includes(status)) outcome = status;
    return outcome;
  } catch (error) {
    if (error.syscall == null && error.status == null) throw error;
    return outcome;
  } finally {
    console.log(JSON.stringify({ prior, outcome, budget, elapsedMs: +(performance.now() - start).toFixed(2) }));
  }
}

function fixtureSql(db, statement) {
  return execFileSync('sqlite3', ['-init', '/dev/null', db, statement], { encoding: 'utf8', timeout: 5000 }).trim();
}

const on = { enabled: true, fenced: true };
const schema = 'CREATE TABLE users(x); CREATE TABLE devices(x); CREATE TABLE irrigation_zones(x);';
function snapshot(dir) {
  return fs.readdirSync(dir).sort().map(file => {
    const name = path.join(dir, file);
    return [file, fs.statSync(name).ino, fs.readFileSync(name)];
  });
}

test('default off, skip clean, refuse an unfenced copy, expired budget and missing input', () => {
  const db = path.join(scratch(), 'farm.db');
  assert.equal(trial(db), 'off');
  assert.equal(trial(db, { ...on, prior: 'clean' }), 'skip');
  assert.equal(trial(db, on), 'inconclusive');
  fixtureSql(db, schema);
  assert.equal(trial(db, { enabled: true }), 'inconclusive');
  assert.equal(trial(db, { ...on, budget: 0 }), 'inconclusive');
  assert.equal(trial(db, on), 'healthy');
  const { DatabaseSync } = require('node:sqlite');
  const writer = new DatabaseSync(db);
  try {
    writer.exec('BEGIN EXCLUSIVE');
    assert.equal(trial(db, { enabled: true, fenced: false }), 'inconclusive');
    const locked = spawnSync('sqlite3', ['-init', '/dev/null', '-readonly', db, sql], { encoding: 'utf8', timeout: 2000 });
    assert.match(locked.stderr, /locked/);
    assert.equal(classify(locked).status, 'not_checked');
  } finally { writer.close(); }
  fs.writeFileSync(db + '-journal', 'interrupted');
  assert.equal(trial(db, on), 'inconclusive');
});

test('a blocked copy is killed at its deadline', () => {
  const pipe = path.join(scratch(), 'blocked');
  execFileSync('mkfifo', [pipe]);
  const start = performance.now();
  assert.equal(trial(pipe, { ...on, budget: 100 }), 'inconclusive');
  const elapsed = performance.now() - start;
  // Allow scheduling jitter while rejecting immediate errors and the 5 s default.
  assert.ok(elapsed >= 75 && elapsed < 1500, 'blocked copy took ' + elapsed + ' ms');
});

test('a committed table in a stranded WAL participates without changing source files', () => {
  const root = scratch();
  const db = path.join(root, 'farm.db');
  fixtureSql(db, 'CREATE TABLE users(x); CREATE TABLE devices(x);');
  assert.equal(trial(db, on), 'missing_core_tables');
  const writer = spawnSync('python3', ['-c', `
import os, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
assert c.execute('pragma journal_mode=wal').fetchone()[0] == 'wal'
c.execute('create table irrigation_zones(x)')
c.commit()
os._exit(0)
`, db]);
  assert.equal(writer.status, 0, String(writer.stderr));
  assert.ok(fs.statSync(db + '-wal').size > 0);
  const before = snapshot(root);
  assert.equal(trial(db, on), 'healthy');
  assert.deepEqual(snapshot(root), before);
});

test('report damage without changing the file or replacing it from backup', () => {
  const root = scratch();
  const db = path.join(root, 'farm.db');
  fixtureSql(db + '.bak-1', schema);
  fs.writeFileSync(db, Buffer.alloc(4096, 42));
  const before = snapshot(root);
  assert.equal(trial(db, on), 'damaged');
  assert.deepEqual(snapshot(root), before);
});

test('quick check misses an index entry that disagrees with its row', () => {
  const db = path.join(scratch(), 'farm.db');
  fixtureSql(db, schema + "INSERT INTO users VALUES ('alpha'); CREATE INDEX by_x ON users(x);");
  // As in the integrity recovery fixture, change only the later, indexed copy.
  const bytes = fs.readFileSync(db);
  const index = bytes.lastIndexOf('alpha');
  assert.ok(bytes.indexOf('alpha') >= 0 && index > bytes.indexOf('alpha'));
  bytes.write('bravo', index);
  fs.writeFileSync(db, bytes);
  assert.equal(trial(db, on), 'healthy');
  assert.match(fixtureSql(db, 'PRAGMA integrity_check(1);'), /missing from index by_x/);
});

test('quick check misses a reference to a missing parent', () => {
  const db = path.join(scratch(), 'farm.db');
  fixtureSql(db, schema + 'PRAGMA foreign_keys=OFF; CREATE TABLE parent(id INTEGER PRIMARY KEY);' +
    'CREATE TABLE child(id REFERENCES parent(id)); INSERT INTO child VALUES (4);');
  assert.equal(trial(db, on), 'healthy');
  assert.equal(fixtureSql(db, 'PRAGMA foreign_key_check;'), 'child|1|parent|0');
});
