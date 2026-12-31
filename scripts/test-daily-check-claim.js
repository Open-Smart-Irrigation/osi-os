#!/usr/bin/env node
'use strict';
// The daily check writes the watering to the schedule before the command
// leaves, at most once per zone and local date, and a dendrometer schedule
// follows the same clock rule as a soil schedule. Both profiles: the shipped
// decide() of osi-daily-scheduler on SQLite (seed-blank.sql). Commands are
// only collected.
//
//   node --test scripts/test-daily-check-claim.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { performance } = require('node:perf_hooks');
const { DatabaseSync } = require('node:sqlite');
const { ROOT, PROFILES } = require('./lib/daily-scheduler-harness');

const SEED = fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8');
const NOW = Date.parse('2026-07-01T06:00:00.000Z');
const HOUR = 3600000;
const iso = (ms) => new Date(ms).toISOString();

function farm(metric, last) {
  const db = new DatabaseSync(':memory:');
  db.exec(SEED);
  db.exec(`INSERT INTO users(id,username,password_hash,user_uuid,created_at,role) VALUES(1,'u','h','synthetic-actor','2026-01-01','researcher');
    INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(2,'Zone',1,'synthetic-zone','0016C001F1000001');
    INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
      VALUES(2,'${metric}',30,20,1,'fixed',1,'2026-01-01T00:00:00.000Z');
    INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
      ('A840410000000001','Valve','STREGA_VALVE',1,2,'2026-01-01','2026-01-01'),
      ('A840410000000002','Probe','KIWI_SENSOR',1,2,'2026-01-01','2026-01-01');`);
  db.prepare('UPDATE irrigation_schedules SET last_triggered_at=? WHERE irrigation_zone_id=2').run(last);
  return db;
}

const modules = (profile) => path.join(ROOT, 'conf', profile, 'files/usr/share/node-red');

// The scheduler as after a start of Node-RED.
function started(profile) {
  const dir = path.join(modules(profile), 'osi-daily-scheduler');
  for (const file of Object.keys(require.cache)) if (file.startsWith(dir + path.sep)) delete require.cache[file];
  return require(dir);
}

// One check of a dry zone. `during` runs between the read of the schedule and
// the decision; `claim` replaces the transaction of osi-db-helper.
async function check(profile, { metric = 'SWT_1', now = NOW, last = null, trusted = true, computed = now - HOUR, during = () => {}, claim, reading = 50, checkZone, zoneChange, makeUpSince, db = farm(metric, last), mod = started(profile) } = {}) {
  if (reading !== null) db.prepare('INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?)').run('A840410000000002', iso(now - 600000), reading);
  db.prepare('INSERT OR REPLACE INTO zone_daily_recommendations(zone_id,date,irrigation_action,computed_at) VALUES(2,?,?,?)')
    .run(iso(now).slice(0, 10), 'maintain', iso(computed));
  class Clock extends Date {
    constructor(...args) { super(...(args.length ? args : [now])); }
    static now() { return now; }
  }
  const order = [];
  const log = { warn: [], error: [] };
  const helper = { isolatedFarmingTransaction: claim || (async (executor) => {
    db.exec('BEGIN IMMEDIATE');
    try {
      const out = await executor({
        get: async (sql, params = []) => db.prepare(sql).get(...params),
        run: async (sql, params = []) => { db.prepare(sql).run(...params); },
      });
      db.exec('COMMIT');
      order.push('saved');
      return out;
    } catch (error) { db.exec('ROLLBACK'); throw error; }
  }) };
  const deps = {
    env: { get: () => '0' },
    node: { warn: (m) => log.warn.push(String(m)), error: (m) => log.error.push(String(m)) },
    osiLib: { require: (name) => ({ ok: true, value: {
      'scheduler-mean-query': require(path.join(modules(profile), 'osi-scheduler-mean-query')),
      'osi-irrigation-policy': { readRuntimeClock: () => ({}), clockStatus: () => ({ trusted, reason: 'synthetic' }) },
      'osi-db-helper': helper,
    }[name] }) },
    Date: Clock,
  };
  const start = { payload: null, ...(checkZone && { _checkZone: checkZone }), ...(zoneChange && { _zoneChangeCheck: true }), ...(makeUpSince && { _makeUpSince: makeUpSince }) };
  const [zone] = db.prepare(mod.buildZonesQuery(start, deps).topic).all();
  const msg = mod.buildMeanQuery({ ...start, payload: { ...zone } }, deps);
  msg.payload = db.prepare(msg.topic).all().map((r) => ({ ...r }));
  during(db);
  const out = await mod.decide(msg, deps);
  const [command, event, update] = out || [];
  if (command) order.push('command');
  // As the flow does with the second and third output, after the command left.
  for (const sql of [event, update]) if (sql) db.exec(sql.topic);
  const stored = db.prepare('SELECT action, reason FROM irrigation_events ORDER BY id DESC LIMIT 1').get();
  return { db, order, log, watered: Boolean(command), update, reason: stored && stored.reason,
    last: db.prepare('SELECT last_triggered_at FROM irrigation_schedules WHERE irrigation_zone_id=2').get()?.last_triggered_at };
}

for (const profile of PROFILES) for (const metric of ['SWT_1', 'DENDRO']) {
  const name = (text) => `${profile} ${metric}: ${text}`;

  test(name('the watering is saved before the command leaves'), async () => {
    const out = await check(profile, { metric });
    assert.deepEqual(out.order, ['saved', 'command']);
    assert.equal(out.last, iso(NOW));
    assert.equal(out.update, null, 'nothing is left for the third output');
    assert.deepEqual(out.log, { warn: [], error: [] });
  });

  test(name('no command when the watering cannot be saved'), async () => {
    const out = await check(profile, { metric, claim: async () => { throw new Error('database is locked'); } });
    assert.deepEqual([out.watered, out.last, out.reason], [false, null, undefined]);
    assert.equal(out.log.error.length, 1);
    assert.match(out.log.error[0], /zone 2 not watered.*could not be saved: database is locked/);
  });

  test(name('a second check of the same morning does not water'), async () => {
    const other = iso(NOW - 1000);
    const out = await check(profile, { metric, during: (db) => db.prepare('UPDATE irrigation_schedules SET last_triggered_at=?').run(other) });
    assert.deepEqual([out.watered, out.last, out.reason], [false, other, undefined]);
    assert.match(out.log.warn[0], /zone 2 not watered, another check/);
  });

  for (const [what, sql] of [
    ['a schedule deleted', 'DELETE FROM irrigation_schedules'],
    ['a schedule switched off', 'UPDATE irrigation_schedules SET enabled=0'],
    ['a zone deleted', "UPDATE irrigation_zones SET deleted_at='2026-07-01T06:00:00.000Z'"],
  ]) test(name(what + ' during the check does not water'), async () => {
    const out = await check(profile, { metric, during: (db) => db.exec(sql) });
    assert.deepEqual([out.watered, out.reason, out.last ?? null], [false, undefined, null]);
    assert.match(out.log.warn[0], /zone 2 not watered.*switched off/);
  });

  // [zone of the check, last watering, this check, waters]
  for (const [zone, last, now, waters] of [
    ['Europe/Zurich', '2026-01-10T05:00:00Z', '2026-01-10T23:36:00Z', true], // 06:00, then 00:36 the next day
    ['Europe/Zurich', '2026-01-10T23:36:00Z', '2026-01-11T05:00:00Z', false], // 00:36, then 06:00 the same day
    ['Asia/Tokyo', '2026-01-09T21:00:00Z', '2026-01-10T00:35:00Z', false], // 06:00, then 09:35 the same day
    ['Asia/Tokyo', '2026-01-10T00:35:00Z', '2026-01-10T21:00:00Z', true], // 09:35, then 06:00 the next day
    ['Africa/Kampala', '2026-01-10T03:00:00Z', '2026-01-11T03:00:00Z', true],
  ]) test(name(`${zone}: last watering ${last}, check ${now}: ${waters ? 'waters' : 'skips'}`), async () => {
    const tz = process.env.TZ;
    process.env.TZ = zone; // the zone of the check when none is stored
    try {
      const out = await check(profile, { metric, last, now: Date.parse(now) });
      assert.equal(out.watered, waters, out.reason);
      if (!waters) assert.equal(out.reason, 'clock_jump_backward_suppressed');
    } finally { process.env.TZ = tz; }
  });

  test(name('the date is the one of the saved time zone, not of the process'), async () => {
    for (const [zone, waters] of [['Asia/Tokyo', false], ['UTC', true]]) { // 06:00, then 09:35 in Tokyo
      const out = await check(profile, { metric, checkZone: zone, last: '2026-01-09T21:00:00Z', now: Date.parse('2026-01-10T00:35:00Z') });
      assert.equal(out.watered, waters, zone);
    }
  });

  // The first check runs at 06:00 of a clock that is 20 hours behind. Internet
  // time returns an hour later, so the next real 06:00 is 4 hours of uptime away.
  test(name('after a check on a wrong clock the next one waits 12 hours of uptime'), async (t) => {
    let uptime = 60000;
    t.mock.method(performance, 'now', () => uptime);
    const at = async (days, hours, more = {}) => {
      uptime += hours * HOUR;
      return check(profile, { metric, db, mod, now: NOW + days * 24 * HOUR, ...more });
    };
    let mod = started(profile), db = farm(metric, null);
    assert.equal((await at(0, 0, { trusted: false })).watered, true);
    const held = await at(1, 4);
    assert.deepEqual([held.watered, held.reason, held.last], [false, 'clock_jump_backward_suppressed', iso(NOW)]);
    assert.match(held.log.warn.join(), /was watered by a check under 12 h ago/);
    assert.equal((await at(2, 24)).watered, true, 'the day after waters again');

    // The gateway time zone is changed in between: its first check waits as well.
    [mod, db] = [started(profile), farm(metric, null)];
    assert.equal((await at(0, 0, { trusted: false })).watered, true);
    const moved = await at(1, 10, { zoneChange: true });
    assert.deepEqual([moved.watered, moved.reason, moved.last], [false, 'zone_change_recent_watering', iso(NOW)]);
    assert.equal((await at(1.5, 12, { zoneChange: true })).watered, true);

    // A check made up at 11:00 does not hold the 06:00 of the next day.
    [mod, db] = [started(profile), farm(metric, null)];
    assert.equal((await at(5 / 24, 0)).watered, true);
    assert.equal((await at(1, 19)).watered, true, 'a late check does not hold the next morning');

    [mod, db] = [started(profile), farm(metric, null)];
    assert.equal((await at(0, 0, { trusted: false })).watered, true);
    assert.equal((await at(1, 12)).watered, true, '12 hours are enough');

    // A watering that was not saved did not happen and holds nothing.
    [mod, db] = [started(profile), farm(metric, null)];
    assert.equal((await at(0, 0, { claim: async () => { throw new Error('database is locked'); } })).watered, false);
    assert.equal((await at(1, 4)).watered, true);
  });

  // [opened, seconds, planned end, left out by a make-up check that looks back to 09:00 the day before]
  for (const [what, opened, seconds, until, skipped] of [
    ['an opening at the valve at 06:05', 5, -1, null, true],
    ['an opening at the valve at 05:50 that still runs', -10, -1, null, true],
    ['a check in the old time zone 7 hours before', -420, 1200, -400, true],
    ['an order at 09:00 the day before', -1260, 1200, -1240, true],
    ['a make-up check at 08:00 the day before', -1320, 1200, -1300, false],
    ['a closing order at 06:05', 5, 0, 5, false],
  ]) test(name(`a make-up check after ${what} ${skipped ? 'leaves the zone out' : 'waters'}`), async () => {
    const at = (minutes) => (minutes === null ? '' : iso(NOW + minutes * 60000));
    for (const [valve, makeUpSince, waters] of [
      ['a840410000000001', iso(NOW - 21 * HOUR), !skipped],
      ['A840410000000009', iso(NOW - 21 * HOUR), true], // the valve of another zone
      ['A840410000000001', undefined, true], // the check at 06:00 does not look at openings
    ]) {
      const db = farm(metric, null);
      db.prepare(`INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at)
        VALUES('x',?,?,?,?,'unknown',?)`).run(valve, at(opened), seconds, at(until), at(opened));
      const out = await check(profile, { metric, db, now: NOW + 40 * 60000, makeUpSince });
      assert.deepEqual([out.watered, out.log.error], [waters, []], valve);
      if (!waters) assert.match(out.log.warn[0], /zone 2 not watered.*or the valve was opened after /);
    }
  });

  // "Pause all schedules" and "Skip today" are pressed on a valve. The page says
  // so at once, the check at 06:00 and the one made up until 08:00 follow it.
  const press = (status, day = null, valve = 'A840410000000001') => (db) => db.prepare(`INSERT INTO valve_settings(device_eui,scheduler_status,skip_today_date)
    VALUES(?,?,?) ON CONFLICT(device_eui) DO UPDATE SET scheduler_status=excluded.scheduler_status, skip_today_date=excluded.skip_today_date`).run(valve, status, day);
  const pressed = (...args) => { const db = farm(metric, null); press(...args)(db); return db; };
  const makeUp = { now: NOW + 40 * 60000, makeUpSince: iso(NOW - 21 * HOUR) };

  for (const [what, when] of [['the check at 06:00', {}], ['a make-up check', makeUp]]) {
    for (const [status, day, reason] of [['DEACTIVATED', null, 'scheduler_paused'], ['SKIP_TODAY', '2026-07-01', 'skip_today']]) {
      test(name(`${what} does not water after ${status}, the record says why`), async () => {
        const out = await check(profile, { metric, db: pressed(status, day), ...when });
        assert.deepEqual([out.watered, out.last, out.reason, out.log.error], [false, null, reason, []]);
        const [event, ...more] = out.db.prepare('SELECT * FROM irrigation_events').all();
        assert.equal(more.length, 0);
        assert.deepEqual([event.user_id, event.irrigation_zone_id, event.action, event.threshold_kpa, event.valve_deveui], [1, 2, 'SKIP', 30, 'A840410000000001']);
        assert.deepEqual([JSON.parse(event.payload_json).action, JSON.parse(event.payload_json).reason], ['SKIP', reason]);
        assert.match(out.log.warn.join(), new RegExp('zone 2 not watered.*A840410000000001.*' + reason));
      });
    }

    test(name(`${what} waters with an active valve, or after the day of "Skip today"`), async () => {
      for (const db of [pressed('ACTIVE'), pressed('SKIP_TODAY', '2026-06-30')]) {
        const out = await check(profile, { metric, db, ...when });
        assert.deepEqual([out.watered, out.log], [true, { warn: [], error: [] }]);
      }
    });
  }

  test(name('"Skip today" is a day in the time zone of the valve'), async () => {
    for (const [day, waters] of [['2026-07-01', true], ['2026-07-02', false]]) { // 06:00 on 2 July in Tokyo
      for (const [zone, gateway] of [['Asia/Tokyo', 'UTC'], ['', 'Asia/Tokyo']]) {
        const db = pressed('SKIP_TODAY', day);
        db.prepare('UPDATE irrigation_zones SET timezone=?').run(zone);
        db.prepare("INSERT OR REPLACE INTO app_settings(key,value) VALUES('gateway_timezone',?)").run(gateway);
        assert.equal((await check(profile, { metric, db, now: Date.parse('2026-07-01T21:00:00Z') })).watered, waters, day + zone);
      }
    }
    const db = pressed('SKIP_TODAY', '2026-06-30');
    db.exec("UPDATE irrigation_zones SET timezone='Europe/Zurich '"); // unreadable, counts as UTC on the page as well
    assert.equal((await check(profile, { metric, db })).watered, true);
  });

  test(name('a pause or a resume during the check still counts'), async () => {
    assert.equal((await check(profile, { metric, during: press('DEACTIVATED') })).reason, 'scheduler_paused');
    assert.equal((await check(profile, { metric, db: pressed('DEACTIVATED'), during: press('ACTIVE') })).watered, true);
  });

  test(name('of two valves in a zone only the first one counts, and the second never takes its place'), async () => {
    for (const [valve, waters] of [['A840410000000003', true], ['A840410000000001', false]]) {
      const db = farm(metric, null);
      db.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at)
        VALUES('A840410000000003','Second','STREGA_VALVE',1,2,'2026-02-01','2026-02-01')`);
      press('DEACTIVATED', null, valve)(db);
      const out = await check(profile, { metric, db });
      assert.deepEqual([out.watered, out.reason === 'scheduler_paused'], [waters, !waters], valve);
    }
  });

  test(name('a watering that fell into a pause is not made up after "Resume", the next morning waters'), async () => {
    const mod = started(profile), db = pressed('DEACTIVATED');
    assert.equal((await check(profile, { metric, db, mod })).reason, 'scheduler_paused');
    db.prepare('UPDATE irrigation_events SET created_at=?').run('2026-07-01 06:00:00');
    press('ACTIVE')(db);
    const late = await check(profile, { metric, db, mod, ...makeUp });
    assert.deepEqual([late.watered, late.last], [false, null]);
    assert.match(late.log.warn[0], /zone 2 not watered.*paused/);
    for (const other of ['2026-06-30 09:00:00', '2026-07-03 06:00:00']) { // another time zone the day before, a clock that was ahead
      const db2 = pressed('DEACTIVATED');
      await check(profile, { metric, db: db2 });
      db2.prepare('UPDATE irrigation_events SET created_at=?').run(other);
      press('ACTIVE')(db2);
      assert.equal((await check(profile, { metric, db: db2, ...makeUp })).watered, true, other);
    }
    const morning = NOW + 24 * HOUR;
    assert.equal((await check(profile, { metric, db, mod, now: morning + 40 * 60000, makeUpSince: iso(morning - 21 * HOUR) })).watered, true);
  });

  test(name('watering by the saved time leaves one log line'), async () => {
    const out = await check(profile, { metric, trusted: false });
    assert.equal(out.watered, true, 'no internet does not stop the watering');
    assert.equal(out.log.warn.length, 1);
    assert.match(out.log.warn[0], /zone 2 .*time not confirmed/);
  });
}

for (const profile of PROFILES) {
  // Waiting transactions hold the four worker threads of the sqlite3 driver.
  test(`${profile}: the zones of one check are saved one after the other, a failure stops only its own zone`, async () => {
    let open = 0, most = 0;
    const claim = (fails) => async (executor) => {
      most = Math.max(most, ++open);
      try {
        await new Promise((resolve) => setImmediate(resolve));
        if (fails) throw new Error('database is locked');
        return await executor({ get: async () => ({ last_triggered_at: null }), run: async () => {} });
      } finally { open--; }
    };
    const mod = started(profile);
    const outs = await Promise.all([0, 1, 2, 3, 4, 5].map((i) => check(profile, { mod, claim: claim(i === 1) })));
    assert.deepEqual(outs.map((o) => o.watered), [true, false, true, true, true, true]);
    assert.equal(most, 1);
  });

  test(`${profile} DENDRO: a clock behind the recommendation or the last watering`, async () => {
    for (const late of [{ computed: NOW + 6000 }, { last: iso(NOW + 48 * HOUR) }]) {
      const reason = late.last ? 'clock_behind_last_watering' : 'clock_behind_dendro_data';
      const refused = await check(profile, { metric: 'DENDRO', trusted: false, ...late });
      assert.deepEqual([refused.watered, refused.reason, refused.last], [false, reason, late.last || null]);
      assert.ok(refused.log.warn[0].startsWith(reason + ':'), refused.log.warn[0]);
      // With internet time the later date is wrong, not the clock.
      assert.equal((await check(profile, { metric: 'DENDRO', ...late })).watered, true);
    }
    assert.equal((await check(profile, { metric: 'DENDRO', trusted: false, computed: NOW + 5000 })).watered, true, 'within the tolerance');
  });

  // The estimate waters at 06:00, the real calibration arrives at 06:20 and
  // changes the stored values of the same morning in either direction.
  for (const [what, c] of [['drier', 40], ['wetter', -10]]) {
    test(`${profile}: a calibration that arrives after the watering does not water again (${what})`, async () => {
      const chameleon = require(path.join(ROOT, 'conf', profile, 'files/usr/share/node-red/osi-chameleon-helper'));
      const array = 'AABBCCDDEEFF0011';
      const db = farm('SWT_1', null);
      db.exec("UPDATE devices SET type_id='DRAGINO_LSN50', chameleon_enabled=1 WHERE deveui='A840410000000002'");
      const scope = { get: async (sql, p) => db.prepare(sql).get(...p), all: async (sql, p) => db.prepare(sql).all(...p), run: async (sql, p) => { db.prepare(sql).run(...p); } };
      const uplink = async (at) => {
        const d = { chameleonArrayId: array, chameleonR1OhmComp: 20000 };
        await chameleon.applyCalibration(scope, d, true);
        const data = db.prepare('INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?) RETURNING id').get('A840410000000002', iso(at), d.swt1Kpa).id;
        const id = db.prepare('INSERT INTO chameleon_readings(deveui,recorded_at,array_id,r1_ohm_comp,payload_version,calibration_status) VALUES(?,?,?,?,2,?) RETURNING id')
          .get('A840410000000002', iso(at), array, 20000, d.calibrationStatus).id;
        db.prepare('INSERT INTO chameleon_reading_links(chameleon_reading_id,device_data_id) VALUES(?,?)').run(id, data);
        return [d.swt1Kpa, d.calibrationStatus];
      };
      const values = () => db.prepare('SELECT swt_1 FROM device_data ORDER BY id').all().map((r) => r.swt_1);

      assert.deepEqual(await uplink(NOW - 20 * 60000), [39.62, 'default']);
      assert.deepEqual(await uplink(NOW - 5 * 60000), [39.62, 'default']);
      assert.equal((await check(profile, { db, reading: null })).watered, true, 'the estimate waters');

      db.prepare(`INSERT INTO chameleon_calibrations(array_id,sensor_id,sensor1_a,sensor1_b,sensor1_c,sensor2_a,sensor2_b,sensor2_c,sensor3_a,sensor3_b,sensor3_c,source,fetched_at)
        VALUES(?,'F8C1',9.9,0.14,?,9.9,0.14,7,9.9,0.14,7,'via_api','2026-07-01')`).run(array, c);
      await chameleon.recalculateSwt(scope);
      const real = chameleon.resistanceOhmsToKpa(20000, { a: 9.9, b: 0.14, c });
      assert.deepEqual(values(), [real, real]);
      assert.equal(real > 30, what === 'drier');

      const second = await check(profile, { db, reading: null, now: NOW + 30 * 60000 });
      assert.deepEqual([second.watered, second.last], [false, iso(NOW)], second.reason);
      assert.equal(db.prepare("SELECT COUNT(*) AS n FROM irrigation_events WHERE action='IRRIGATE'").get().n, 1);

      // The next morning decides by the real calibration.
      assert.deepEqual(await uplink(NOW + 24 * HOUR - 5 * 60000), [real, 'calibrated']);
      assert.equal((await check(profile, { db, reading: null, now: NOW + 24 * HOUR })).watered, what === 'drier');
    });
  }

  // The server's clock is a minute ahead of a gateway without internet time.
  test(`${profile} DENDRO: a recommendation of the server is not compared with the server's clock`, async () => {
    const db = farm('DENDRO', null);
    db.exec("UPDATE irrigation_zones SET scheduling_mode='server_preferred'");
    db.prepare('INSERT INTO zone_shared_environment(zone_uuid,zone_id,summary_json,last_received_at) VALUES(?,2,?,?)').run('synthetic-zone',
      JSON.stringify({ display: { sharedGeneratedAt: iso(NOW + 60000) }, water: { action: { code: 'maintain', source: 'dendro' } } }), iso(NOW - 5000));
    const out = await check(profile, { metric: 'DENDRO', trusted: false, db });
    assert.equal(out.watered, true, out.reason);
    assert.equal(JSON.parse(db.prepare('SELECT payload_json FROM irrigation_events').get().payload_json).recommendation_source, 'server_shared_bundle');
  });
}
