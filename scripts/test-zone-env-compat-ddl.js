#!/usr/bin/env node
'use strict';
// The zone environment summary's compatibility DDL, against real SQLite and
// synthetic data. No location is set and the account is not linked, so no
// request leaves the process.
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { DatabaseSync } = require('node:sqlite');

const ROOT = path.resolve(__dirname, '..');
const SECRET = 'compat-ddl-fixture-secret';
const COMPAT_COLUMNS = {
  irrigation_zones: ['timezone', 'latitude', 'longitude', 'phenological_stage', 'gateway_device_eui',
    'area_m2', 'irrigation_efficiency_pct', 'scheduling_mode', 'deleted_at'],
  devices: ['deleted_at'],
};

const columns = (db, table) => db.prepare('PRAGMA table_info(' + table + ')').all().map((row) => row.name);

// `old` removes every column the compatibility DDL adds. Triggers, views and
// named indexes go first: SQLite refuses to drop a column they refer to.
function database({ old = false } = {}) {
  const db = new DatabaseSync(':memory:');
  db.exec(fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8'));
  db.exec(`INSERT INTO users(id,username,password_hash,created_at,updated_at) VALUES(1,'fixture','x','2026-01-01','2026-01-01');
    INSERT INTO irrigation_zones(id,user_id,name) VALUES(1,1,'Fixture zone');`);
  if (old) {
    const named = db.prepare("SELECT type,name FROM sqlite_master WHERE type IN ('trigger','view','index') AND sql IS NOT NULL").all();
    for (const { type, name } of named) db.exec(`DROP ${type.toUpperCase()} IF EXISTS "${name}"`);
    for (const [table, names] of Object.entries(COMPAT_COLUMNS)) {
      for (const name of names) db.exec(`ALTER TABLE ${table} DROP COLUMN ${name}`);
    }
  }
  return db;
}

// The callback-or-promise surface of osi-db-helper that the summary and the
// rain helper use.
function facade(db, call) {
  const get = (sql, params, cb) => {
    if (typeof params === 'function') return call('all', sql, (error, rows) => params(error, rows && rows[0]));
    return Promise.resolve(db.prepare(sql).get(...(params || [])));
  };
  const all = (sql, params, cb) => {
    if (typeof params === 'function') return call('all', sql, params);
    return Promise.resolve(db.prepare(sql).all(...(params || [])));
  };
  return { get, all, run: (sql, cb) => call('run', sql, cb), close: (cb) => cb() };
}

// One summary request through the shipped facade. `intercept(kind, sql)` can
// throw to fail a statement or return rows to replace a read.
async function summary(profile, db, intercept = () => undefined) {
  const nodeRed = path.join(ROOT, `conf/full_raspberrypi_bcm27xx_${profile}/files/usr/share/node-red`);
  const { environmentSummary } = require(path.join(nodeRed, 'osi-zone-env/http-facade'));
  const statements = [];
  const warnings = [];
  const call = (kind, sql, cb) => {
    statements.push(sql);
    let rows;
    try {
      rows = intercept(kind, sql);
      if (rows === undefined) rows = kind === 'run' ? db.exec(sql) : db.prepare(sql).all();
    } catch (error) { return cb(error); }
    return cb(null, rows);
  };
  const body = Buffer.from(JSON.stringify({ userId: 1, username: 'fixture' })).toString('base64url');
  const token = body + '.' + crypto.createHmac('sha256', SECRET).update(body).digest('base64url');
  const noNetwork = { request() { throw new Error('unexpected network request'); } };
  const reply = await environmentSummary(
    { req: { headers: { authorization: 'Bearer ' + token }, params: { zone_id: '1' } } },
    {
      db: facade(db, call),
      ZE: require(path.join(nodeRed, 'osi-zone-env')),
      osiLib: { require: (name) => ({ ok: true, value: require(path.join(nodeRed, name.startsWith('osi-') ? name : 'osi-' + name)) }) },
      crypto,
      httpLib: noNetwork,
      httpsLib: noNetwork,
      env: { get: (key) => (key === 'AUTH_TOKEN_SECRET' ? SECRET : undefined) },
      node: { warn: (message) => warnings.push(String(message)), error: (message) => warnings.push(String(message)) },
      global: { get: () => undefined },
    },
  );
  return {
    status: reply.statusCode,
    error: reply.payload && reply.payload.error,
    statements,
    alters: statements.filter((sql) => sql.startsWith('ALTER TABLE ')),
    warnings: warnings.filter((message) => message.startsWith('zone-env compatibility')),
  };
}

function assertComplete(db) {
  for (const [table, names] of Object.entries(COMPAT_COLUMNS)) {
    for (const name of names) assert.ok(columns(db, table).includes(name), table + '.' + name);
  }
}

// Hide a column from the schema read so that the ALTER runs into the column
// that is really there, as when another request adds it in between.
const hideColumn = (db, table, column) => (kind, sql) =>
  sql === `PRAGMA table_info(${table})`
    ? db.prepare(sql).all().filter((row) => row.name !== column)
    : undefined;

for (const profile of ['bcm2712', 'bcm2709']) {
  test(profile + ': repeated requests on a current database attempt no ADD COLUMN', async () => {
    const db = database();
    for (let request = 0; request < 3; request++) {
      const result = await summary(profile, db);
      assert.equal(result.status, 200, result.error);
      assert.deepEqual(result.alters, []);
      assert.deepEqual(result.warnings, []);
    }
  });

  test(profile + ': an old database gets each missing column once', async () => {
    const db = database({ old: true });
    const first = await summary(profile, db);
    assert.equal(first.status, 200, first.error);
    assert.equal(first.alters.length, 10);
    assert.deepEqual(first.warnings, []);
    assertComplete(db);
    const second = await summary(profile, db);
    assert.deepEqual(second.alters, []);
    // The same process then meets another, still old, database.
    const other = await summary(profile, database({ old: true }));
    assert.equal(other.alters.length, 10);
  });

  test(profile + ': a column name in another case counts as present', async () => {
    const db = database({ old: true });
    db.exec('ALTER TABLE irrigation_zones ADD COLUMN Area_M2 REAL');
    const result = await summary(profile, db);
    assert.equal(result.status, 200, result.error);
    assert.equal(result.alters.length, 9);
    assert.deepEqual(result.warnings, []);
  });

  test(profile + ': the columns are read before any compatibility DDL', async () => {
    const current = await summary(profile, database());
    assert.deepEqual(current.statements.slice(0, 2), ['PRAGMA table_info(irrigation_zones)', 'PRAGMA table_info(devices)']);
    assert.match(current.statements[2], /^CREATE TABLE IF NOT EXISTS zone_shared_environment/);
  });

  for (const [table, names] of Object.entries(COMPAT_COLUMNS)) for (const column of names) {
    test(profile + ': a failed ADD COLUMN ' + table + '.' + column + ' warns and is retried', async () => {
      const db = database({ old: true });
      const failing = `ALTER TABLE ${table} ADD COLUMN ${column} `;
      const first = await summary(profile, db, (kind, sql) => {
        if (sql.startsWith(failing)) throw new Error('SQLITE_BUSY: database is locked');
      });
      assert.equal(first.alters.length, 10);
      assert.equal(first.warnings.length, 1);
      assert.ok(first.warnings[0].startsWith('zone-env compatibility DDL failed: ' + failing), first.warnings[0]);
      assert.ok(first.warnings[0].endsWith(': SQLITE_BUSY: database is locked'), first.warnings[0]);
      const second = await summary(profile, db);
      assert.equal(second.status, 200, second.error);
      assert.equal(second.alters.length, 1);
      assert.ok(second.alters[0].startsWith(failing), second.alters[0]);
      assert.deepEqual(second.warnings, []);
      assertComplete(db);
    });
  }

  for (const prefix of ['', 'SQLITE_ERROR: ']) {
    test(profile + ': a duplicate-column race is quiet, prefix "' + prefix + '"', async () => {
      const db = database();
      const hide = hideColumn(db, 'devices', 'deleted_at');
      const result = await summary(profile, db, (kind, sql) => {
        const rows = hide(kind, sql);
        if (rows !== undefined || !sql.startsWith('ALTER TABLE ')) return rows;
        assert.throws(() => db.exec(sql), /^Error: duplicate column name: deleted_at$/);
        throw new Error(prefix + 'duplicate column name: deleted_at');
      });
      assert.equal(result.status, 200, result.error);
      assert.equal(result.alters.length, 1);
      assert.deepEqual(result.warnings, []);
    });
  }

  test(profile + ': duplicate-column text from a statement other than ALTER warns', async () => {
    const result = await summary(profile, database(), (kind, sql) => {
      if (sql.startsWith('CREATE TABLE IF NOT EXISTS gateway_locations')) {
        throw new Error('SQLITE_ERROR: duplicate column name: status');
      }
    });
    assert.equal(result.warnings.length, 1);
    assert.match(result.warnings[0], /^zone-env compatibility DDL failed: CREATE TABLE IF NOT EXISTS gateway_locations/);
  });

  test(profile + ': another ALTER error that mentions a duplicate column warns', async () => {
    const db = database();
    const hide = hideColumn(db, 'devices', 'deleted_at');
    const result = await summary(profile, db, (kind, sql) => {
      if (sql.startsWith('ALTER TABLE ')) throw new Error('SQLITE_CORRUPT: after duplicate column name: deleted_at');
      return hide(kind, sql);
    });
    assert.equal(result.warnings.length, 1);
    assert.match(result.warnings[0], /^zone-env compatibility DDL failed: ALTER TABLE devices .*SQLITE_CORRUPT/);
  });

  for (const table of Object.keys(COMPAT_COLUMNS)) {
    const failRead = (kind, sql) => {
      if (sql === `PRAGMA table_info(${table})`) throw new Error('SQLITE_BUSY: database is locked');
    };
    const readWarning = `zone-env compatibility schema read failed: ${table}: SQLITE_BUSY: database is locked`;

    test(profile + ': a failed ' + table + ' read warns and still adds the missing columns', async () => {
      const db = database({ old: true });
      const result = await summary(profile, db, failRead);
      assert.equal(result.status, 200, result.error);
      assert.equal(result.alters.length, 10);
      assert.deepEqual(result.warnings, [readWarning]);
      assertComplete(db);
    });

    test(profile + ': a failed ' + table + ' read on a current database stays quiet about duplicates', async () => {
      const result = await summary(profile, database(), failRead);
      assert.equal(result.status, 200, result.error);
      assert.equal(result.alters.length, COMPAT_COLUMNS[table].length);
      assert.ok(result.alters.every((sql) => sql.startsWith(`ALTER TABLE ${table} `)));
      assert.deepEqual(result.warnings, [readWarning]);
    });
  }
}
