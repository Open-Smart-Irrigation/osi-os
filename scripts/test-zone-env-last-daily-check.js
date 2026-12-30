#!/usr/bin/env node
'use strict';
// The zone summary's last daily check, against real SQLite and the event the
// shipped scheduler writes. No request leaves the process.
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { DatabaseSync } = require('node:sqlite');

const ROOT = path.resolve(__dirname, '..');
const SECRET = 'last-daily-check-fixture-secret';
const nodeRed = (profile) => path.join(ROOT, `conf/full_raspberrypi_bcm27xx_${profile}/files/usr/share/node-red`);

function database() {
  const db = new DatabaseSync(':memory:');
  db.exec(fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8'));
  db.exec(`INSERT INTO users(id,username,password_hash,created_at,updated_at) VALUES(1,'fixture','x','2026-01-01','2026-01-01');
    INSERT INTO irrigation_zones(id,user_id,name) VALUES(1,1,'Fixture zone'),(2,1,'Other zone');`);
  return db;
}

// One event as the shipped decision writes it for a zone without readings.
function checkWithoutReadings(profile, db, zoneId = 1) {
  const { decide } = require(path.join(nodeRed(profile), 'osi-daily-scheduler/decision.js'));
  const [command, event, update] = decide(
    { zone: { user_id: 1, zone_id: zoneId, threshold_kpa: 30, duration_minutes: 10, trigger_metric: 'SWT_1', valve_deveui: 'A840410000000001', last_triggered_at: null },
      payload: [{ mean_kpa: null, n_points: 0 }], _soilClock: { wallMs: Date.now(), uptimeMs: performance.now() } },
    { env: { get: () => undefined }, node: { warn() {}, error() {}, status() {} }, osiLib: { require: () => ({ ok: false, error: 'not needed' }) },
      crypto, osiDb: null, global: { get: () => undefined } });
  assert.equal(command, null, 'no order to the valve');
  assert.equal(update, null, 'no watering is recorded');
  db.exec(event.topic);
}

const event = (db, { zone = 1, action, reason, limit, age = '-1 minute' }) =>
  db.prepare(`INSERT INTO irrigation_events(user_id,irrigation_zone_id,action,reason,threshold_kpa,created_at) VALUES(1,?,?,?,?,datetime('now',?))`)
    .run(zone, action, reason, limit, age);

async function summary(profile, db, warnings = []) {
  const { environmentSummary } = require(path.join(nodeRed(profile), 'osi-zone-env/http-facade'));
  const call = (kind, sql, cb) => {
    let rows;
    try { rows = kind === 'run' ? db.exec(sql) : db.prepare(sql).all(); } catch (error) { return cb(error); }
    return cb(null, rows);
  };
  const body = Buffer.from(JSON.stringify({ userId: 1, username: 'fixture' })).toString('base64url');
  const token = body + '.' + crypto.createHmac('sha256', SECRET).update(body).digest('base64url');
  const noNetwork = { request() { throw new Error('unexpected network request'); } };
  const read = (one) => (sql, params, cb) => (typeof params === 'function'
    ? call('all', sql, (error, rows) => params(error, one ? rows && rows[0] : rows))
    : Promise.resolve(one ? db.prepare(sql).get(...(params || [])) : db.prepare(sql).all(...(params || []))));
  const reply = await environmentSummary(
    { req: { headers: { authorization: 'Bearer ' + token }, params: { zone_id: '1' } } },
    {
      db: { get: read(true), all: read(false), run: (sql, cb) => call('run', sql, cb), close: (cb) => cb() },
      ZE: require(path.join(nodeRed(profile), 'osi-zone-env')),
      osiLib: { require: (name) => ({ ok: true, value: require(path.join(nodeRed(profile), name.startsWith('osi-') ? name : 'osi-' + name)) }) },
      crypto, httpLib: noNetwork, httpsLib: noNetwork,
      env: { get: (key) => (key === 'AUTH_TOKEN_SECRET' ? SECRET : undefined) },
      node: { warn: (message) => warnings.push(String(message)), error: (message) => warnings.push(String(message)) },
      global: { get: () => undefined },
    });
  assert.equal(reply.statusCode, 200, reply.payload && reply.payload.error);
  return reply.payload;
}

for (const profile of ['bcm2712', 'bcm2709']) {
  test(profile + ': a check without readings is reported with its time', async () => {
    const db = database();
    assert.equal((await summary(profile, db)).lastDailyCheck, null, 'no check yet');
    const before = Math.floor(Date.now() / 1000) * 1000;
    checkWithoutReadings(profile, db);
    const { lastDailyCheck } = await summary(profile, db);
    assert.equal(lastDailyCheck.action, 'SKIP');
    assert.equal(lastDailyCheck.reason, 'no_data_last_hour');
    assert.match(lastDailyCheck.checkedAt, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/);
    const at = Date.parse(lastDailyCheck.checkedAt);
    assert.ok(at >= before && at <= Date.now(), 'the time is in UTC: ' + lastDailyCheck.checkedAt);
  });

  test(profile + ': the newest check of this zone counts, a valve event does not', async () => {
    const db = database();
    checkWithoutReadings(profile, db);
    event(db, { action: 'IRRIGATE', reason: 'one_time_open', limit: null });
    event(db, { action: 'IRRIGATE', reason: 'unexplained_on_valve_run', limit: null });
    checkWithoutReadings(profile, db, 2);
    assert.equal((await summary(profile, db)).lastDailyCheck.reason, 'no_data_last_hour');
    event(db, { action: 'SKIP', reason: 'below_threshold', limit: 30 });
    checkWithoutReadings(profile, db, 2);
    assert.equal((await summary(profile, db)).lastDailyCheck.reason, 'below_threshold');
  });

  test(profile + ': a check from more than two days ago is not reported', async () => {
    const db = database();
    event(db, { action: 'SKIP', reason: 'no_data_last_hour', limit: 30, age: '-49 hours' });
    assert.equal((await summary(profile, db)).lastDailyCheck, null);
    event(db, { action: 'SKIP', reason: 'no_data_last_hour', limit: 30, age: '-47 hours' });
    assert.equal((await summary(profile, db)).lastDailyCheck.reason, 'no_data_last_hour');
  });

  test(profile + ': the summary is still served when the events cannot be read', async () => {
    const db = database(), warnings = [];
    db.exec('ALTER TABLE irrigation_events RENAME COLUMN reason TO reason_moved');
    assert.equal((await summary(profile, db, warnings)).lastDailyCheck, null);
    assert.ok(warnings.some((message) => message.startsWith('zone-env last daily check failed: ')), warnings.join('\n'));
  });
}
