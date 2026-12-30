#!/usr/bin/env node
'use strict';
// #890: the daily soil decision when the gateway clock is behind its evidence
// or is corrected between the query and the decision. Both profiles: the
// shipped query and decision on SQLite (seed-blank.sql), the real clock check
// of osi-irrigation-policy over synthetic boot files, a fake wall clock and a
// fake uptime. Commands are only collected.
//
//   node --test scripts/test-daily-soil-clock.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { DatabaseSync } = require('node:sqlite');
const { ROOT, PROFILES } = require('./lib/daily-scheduler-harness');

const SEED = fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8');
const NOW = Date.parse('2026-07-01T06:00:00.000Z');
const NEAR_MIDNIGHT = Date.parse('2026-07-01T23:59:58.000Z');
const MINUTE = 60000;
const DAY = 86400000;
const VALVE = 'A840410000000001';
const KIWI = 'A840410000000002';
const CHAMELEON = 'A840410000000003';
const iso = (ms) => new Date(ms).toISOString();
const moduleRoot = (profile) => path.join(ROOT, 'conf', profile, 'files/usr/share/node-red');
// The decision itself; test-daily-check-claim.js covers how index.js saves it.
const decision = (profile) => require(path.join(moduleRoot(profile), 'osi-daily-scheduler/decision')).decide;

// ── Synthetic boot evidence ──────────────────────────────────────────────────
const BOOT = '/proc/sys/kernel/random/boot_id';
const UPTIME = '/proc/uptime';
const MARKER = '/var/run/osi-irrigation-clock.json';
const UP_AT_START = 600000;
const marker = (now, change = {}) => JSON.stringify({ boot_id: 'boot-a', epoch_ms: now - 300000, uptime_ms: UP_AT_START - 300000, stratum: 3, ...change });
const TRUST = {
  trusted: (now) => ({ [BOOT]: 'boot-a\n', [MARKER]: marker(now) }),
  'no marker': () => ({ [BOOT]: 'boot-a\n' }),
  'marker of another boot': (now) => ({ [BOOT]: 'boot-b\n', [MARKER]: marker(now) }),
  'clock stepped since the marker': (now) => ({ [BOOT]: 'boot-a\n', [MARKER]: marker(now + 60000) }),
  'malformed marker': () => ({ [BOOT]: 'boot-a\n', [MARKER]: '{bad' }),
};
const UNTRUSTED = Object.keys(TRUST).slice(1);

// Serve the boot files to the real module and record every file operation.
function withFiles(files, clock, fn) {
  const calls = [];
  const saved = {};
  const guard = (name, act) => { saved[name] = fs[name]; fs[name] = (...args) => { calls.push([name, String(args[0])]); return act(...args); }; };
  guard('readFileSync', (file) => {
    if (file === UPTIME) return `${(clock.up / 1000).toFixed(2)} 0.00\n`;
    if (files[file] === undefined) throw Object.assign(new Error('absent ' + file), { code: 'ENOENT' });
    return files[file];
  });
  for (const name of ['writeFileSync', 'renameSync', 'unlinkSync', 'mkdirSync', 'rmSync', 'appendFileSync']) {
    guard(name, () => { throw new Error('unexpected ' + name); });
  }
  try { return { result: fn(), calls }; } finally { Object.assign(fs, saved); }
}

// ── One zone, one valve, one soil decision ───────────────────────────────────
function farm({ metric = 'SWT_1', trigger = null, valve = true } = {}) {
  const db = new DatabaseSync(':memory:');
  db.exec(SEED);
  db.exec(`INSERT INTO users(id,username,password_hash,user_uuid,created_at,role) VALUES(1,'u','h','synthetic-actor','2026-01-01','researcher');
    INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(2,'Zone',1,'synthetic-zone','0016C001F1000001');
    INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
      VALUES(2,'${metric}',30,17,1,'fixed',1,'2026-01-01T00:00:00.000Z');
    INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,chameleon_enabled,created_at,updated_at) VALUES
      ('${KIWI}','Probe','KIWI_SENSOR',1,2,0,'2026-01-01','2026-01-01'),
      ('${CHAMELEON}','Chameleon','DRAGINO_LSN50',1,2,1,'2026-01-01','2026-01-01');`);
  if (valve) db.exec(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES('${VALVE}','Valve','STREGA_VALVE',1,2,'2026-01-01','2026-01-01');`);
  db.prepare('UPDATE irrigation_schedules SET last_triggered_at=? WHERE irrigation_zone_id=2').run(trigger);
  return db;
}
const reading = (db, at, kpa, deveui = KIWI) =>
  Number(db.prepare('INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?) RETURNING id').get(deveui, at, kpa).id);

// readings: [offset from now in ms, kPa]. arrange(db, now) adds other rows.
// duringSql(clock) runs between the query and the decision.
function decide(profile, options = {}) {
  const { now = NOW, readings = [[-10 * MINUTE, 50]], trigger = null, trust = 'no marker', flag, metric, valve,
    arrange = () => {}, duringSql = () => {}, change = (msg) => msg, policy } = options;
  const db = farm({ metric, valve, trigger: typeof trigger === 'number' ? iso(now + trigger) : trigger });
  for (const [offset, kpa] of readings) reading(db, iso(now + offset), kpa);
  arrange(db, now);
  const clock = { wall: now, up: UP_AT_START };
  class Clock extends Date {
    constructor(...args) { super(...(args.length ? args : [clock.wall])); }
    static now() { return clock.wall; }
  }
  const modules = moduleRoot(profile);
  const mod = require(path.join(modules, 'osi-daily-scheduler'));
  const realPolicy = require(path.join(modules, 'osi-irrigation-policy'));
  const warnings = [];
  const loads = [];
  const deps = {
    env: { get: () => '0' },
    node: { warn: (m) => warnings.push(m), error: (m) => assert.fail(String(m)) },
    osiLib: { require(name) {
      loads.push(name);
      if (name === 'scheduler-mean-query') return { ok: true, value: require(path.join(modules, 'osi-scheduler-mean-query')) };
      assert.equal(name, 'osi-irrigation-policy');
      return policy || { ok: true, value: realPolicy };
    } },
    Date: Clock,
  };
  const schedule = () => ({ ...db.prepare('SELECT last_triggered_at, updated_at FROM irrigation_schedules WHERE irrigation_zone_id=2').get() });
  const before = schedule();
  const uptime = performance.now;
  performance.now = () => clock.up;
  try {
    const start = { payload: null, ...(flag === undefined ? {} : { _zoneChangeCheck: flag }) };
    const zones = db.prepare(mod.buildZonesQuery(start, deps).topic).all();
    assert.equal(zones.length, 1);
    // Node-RED clones messages between nodes.
    let msg = structuredClone(mod.buildMeanQuery({ ...start, payload: { ...zones[0] } }, deps));
    const soilClock = msg._soilClock;
    msg.payload = db.prepare(msg.topic).all().map((r) => ({ ...r }));
    duringSql(clock);
    msg = change(msg);
    const { result, calls } = withFiles(TRUST[trust](now), clock, () => decision(profile)(msg, deps));
    const [command, event, update] = result;
    db.exec(event.topic);
    if (update) db.exec(update.topic);
    const events = db.prepare('SELECT action, reason, duration_minutes, valve_deveui, payload_json FROM irrigation_events').all();
    assert.equal(events.length, 1, 'one event per decision');
    return {
      command, update, warnings, calls, before, after: schedule(), soilClock, at: clock.wall,
      loadedPolicy: loads.includes('osi-irrigation-policy'),
      event: { ...events[0] }, payload: JSON.parse(events[0].payload_json),
    };
  } finally {
    performance.now = uptime;
    db.close();
  }
}

function assertWaters(out, kpa = 50) {
  assert.equal(out.event.action, 'IRRIGATE', out.event.reason);
  assert.equal(out.event.reason, 'scheduler_threshold');
  assert.equal(out.command.payload.device.devEui, VALVE);
  assert.equal(out.command.payload.data.action, 'OPEN_FOR_DURATION');
  assert.equal(out.command.payload.data.duration_minutes, 17);
  assert.equal(out.command.payload.data.mean_kpa_last_hour, kpa);
  assert.equal(out.after.last_triggered_at, iso(out.at));
}
function assertSkips(out, reason) {
  assert.deepEqual([out.event.action, out.event.reason], ['SKIP', reason]);
  assert.equal(out.payload.reason, reason);
  assert.equal(out.payload.action, 'SKIP');
  assert.equal(out.command, null, 'no command');
  assert.equal(out.update, null, 'no schedule update');
  assert.deepEqual(out.after, out.before, 'the schedule row is unchanged');
}
function assertRefused(out, reason) {
  assertSkips(out, reason);
  assert.equal(out.event.duration_minutes, 17);
  assert.equal(out.warnings.length, 1);
  assert.ok(out.warnings[0].startsWith(reason + ':'), out.warnings[0]);
  // irrigation_events reaches the cloud: the evidence stays in the local log.
  assert.deepEqual(Object.keys(out.payload).sort(), ['action', 'n_points', 'reason', 'threshold_kpa',
    'timestamp', 'trigger_metric', 'valve_deveui', 'window', 'zone_id']);
}
const logged = (out) => JSON.parse(out.warnings[0].slice(out.warnings[0].indexOf('{')));

for (const profile of PROFILES) {
  const check = (name, fn) => test(`${profile}: ${name}`, fn);

  check('ordinary dry readings water once without a time server', () => {
    const out = decide(profile);
    assertWaters(out);
    assert.deepEqual(out.warnings, []);
    assert.equal(out.loadedPolicy, false, 'ordinary evidence needs no clock marker');
  });

  check('the window is the hour before the query to 5 s after it, both included', () => {
    for (const offset of [-60 * MINUTE, 0, 1, 5000]) assertWaters(decide(profile, { readings: [[offset, 50]] }));
    assertSkips(decide(profile, { readings: [[-60 * MINUTE - 1, 50]] }), 'no_data_last_hour');
    assertRefused(decide(profile, { readings: [[5001, 50]] }), 'clock_behind_soil_data');
  });

  check('no readings and a wet mean keep their existing results', () => {
    assertSkips(decide(profile, { readings: [] }), 'no_data_last_hour');
    assertSkips(decide(profile, { readings: [[-MINUTE, 20]] }), 'below_threshold');
  });

  for (const trust of UNTRUSTED) {
    check(`future readings with ${trust} stop the whole decision`, () => {
      for (const readings of [[[DAY, 50]], [[DAY, 50], [-10 * MINUTE, 50]], [[DAY, 5], [-10 * MINUTE, 50]]]) {
        const out = decide(profile, { trust, readings });
        assertRefused(out, 'clock_behind_soil_data');
        assert.equal(logged(out).future_points, 1);
        assert.equal(logged(out).future_max_recorded_at, iso(NOW + DAY));
        assert.match(logged(out).clock_reason, /^clock_untrusted_/);
        assert.equal(out.event.valve_deveui, VALVE);
      }
    });
  }

  check('a trusted clock leaves future readings out before averaging, and warns', () => {
    const dry = decide(profile, { trust: 'trusted', readings: [[DAY, 5], [5001, 5], [-10 * MINUTE, 50], [-20 * MINUTE, 40]] });
    assertWaters(dry, 45);
    assert.equal(dry.command.payload.data.n_points_last_hour, 2);
    assert.equal(dry.command.payload.data.window.max_recorded_at, iso(NOW - 10 * MINUTE));
    assert.equal(dry.warnings.length, 1);
    assert.match(dry.warnings[0], /ignored 2 future soil reading/);
    assertSkips(decide(profile, { trust: 'trusted', readings: [[DAY, 90], [-10 * MINUTE, 20]] }), 'below_threshold');
    const only = decide(profile, { trust: 'trusted', readings: [[DAY, 50]] });
    assertSkips(only, 'no_data_last_hour');
    assert.equal(only.warnings.length, 1);
  });

  check('an unavailable clock check counts as untrusted', () => {
    for (const policy of [{ ok: false, error: 'synthetic load failure' }, { ok: true, value: {} },
      { ok: true, value: { clockStatus() { throw new Error('synthetic'); }, readRuntimeClock: () => ({}) } }]) {
      assertRefused(decide(profile, { policy, readings: [[DAY, 50], [-MINUTE, 50]] }), 'clock_behind_soil_data');
    }
  });

  check('the clock check only reads the boot files', () => {
    for (const trust of Object.keys(TRUST)) {
      const { calls } = decide(profile, { trust, readings: [[DAY, 50], [-MINUTE, 50]] });
      assert.deepEqual(calls, [['readFileSync', BOOT], ['readFileSync', UPTIME], ['readFileSync', MARKER]], trust);
    }
  });

  // ── Last watering ──────────────────────────────────────────────────────────
  check('a last watering is future from 5001 ms after the query', () => {
    // Just before UTC midnight, so the same-day guard does not decide.
    for (const trust of ['trusted', 'no marker']) assertWaters(decide(profile, { now: NEAR_MIDNIGHT, trust, trigger: 5000 }));
    assertRefused(decide(profile, { now: NEAR_MIDNIGHT, trigger: 5001 }), 'clock_behind_last_watering');
    const ignored = decide(profile, { now: NEAR_MIDNIGHT, trust: 'trusted', trigger: 5001 });
    assertWaters(ignored);
    assert.match(ignored.warnings[0], /ignored a future last watering/);
    assert.equal(ignored.warnings.length, 1);
  });

  check('a far-future last watering under each trust state', () => {
    for (const trust of UNTRUSTED) {
      for (const flag of [undefined, true]) {
        const out = decide(profile, { trust, trigger: 30 * DAY, flag });
        assertRefused(out, 'clock_behind_last_watering');
        assert.equal(logged(out).last_triggered_at, iso(NOW + 30 * DAY));
      }
      assertRefused(decide(profile, { trust, trigger: 30 * DAY, readings: [[-MINUTE, 20]] }), 'clock_behind_last_watering');
    }
    for (const flag of [undefined, true]) assertWaters(decide(profile, { trust: 'trusted', trigger: 30 * DAY, flag }));
  });

  check('the same-day and zone-change guards still hold', () => {
    for (const trust of ['trusted', 'no marker']) {
      for (const trigger of [-5 * MINUTE, 0, 5000]) {
        assertSkips(decide(profile, { trust, trigger }), 'clock_jump_backward_suppressed');
      }
      assertSkips(decide(profile, { trust, trigger: -11 * 60 * MINUTE, flag: true }), 'zone_change_recent_watering');
      for (const trigger of [-DAY, 'not-a-date', null]) assertWaters(decide(profile, { trust, trigger }));
    }
    // Later today holds whether or not the clock is confirmed, and says so once.
    for (const trust of ['trusted', 'no marker']) {
      for (const trigger of [5001, 15000, 17 * 60 * MINUTE]) {
        const out = decide(profile, { trust, trigger });
        assertSkips(out, 'clock_jump_backward_suppressed');
        assert.equal(out.warnings.length, 1);
        assert.match(out.warnings[0], /^clock_jump_backward_suppressed:/);
      }
    }
    // Also beside a future reading that a confirmed clock ignores.
    assertSkips(decide(profile, { trust: 'trusted', trigger: 15000, readings: [[DAY, 50], [-MINUTE, 50]] }), 'clock_jump_backward_suppressed');
    // The first check after a zone change has its own 12-hour rule for past times.
    assertWaters(decide(profile, { trust: 'trusted', trigger: 5001, flag: true }));
    assertRefused(decide(profile, { trigger: 5001, flag: true }), 'clock_behind_last_watering');
  });

  // ── Between the query and the decision ─────────────────────────────────────
  check('a reading an hour old stays eligible while the query runs', () => {
    for (const ms of [1, 5001, 10 * MINUTE]) {
      const out = decide(profile, { readings: [[-60 * MINUTE, 50]], duringSql: (c) => { c.wall += ms; c.up += ms; } });
      assertWaters(out);
      assert.deepEqual(out.warnings, []);
    }
  });

  check('a clock corrected while the query runs stops the decision', () => {
    for (const ms of [5000, -5000]) assertWaters(decide(profile, { duringSql: (c) => { c.wall += ms + 100; c.up += 100; } }));
    for (const trust of ['trusted', 'no marker']) {
      for (const ms of [5001, -5001, DAY, -DAY]) {
        assertRefused(decide(profile, { trust, duringSql: (c) => { c.wall += ms + 100; c.up += 100; } }), 'clock_corrected_during_check');
      }
    }
    assertRefused(decide(profile, { readings: [], duringSql: (c) => { c.wall += DAY; } }), 'clock_corrected_during_check');
  });

  // ── Unusable times ─────────────────────────────────────────────────────────
  check('missing, malformed, reversed or outside reading times stop the decision', () => {
    const early = iso(NOW - 10 * MINUTE);
    for (const [min, max] of [[null, early], [early, null], [undefined, undefined], ['bad', early], [early, 'bad'],
      [iso(NOW), early], [iso(NOW - 60 * MINUTE - 1), early], [early, iso(NOW + 5001)], ['2026-07-01 05:50:00', early]]) {
      const change = (msg) => ({ ...msg, payload: [{ ...msg.payload[0], min_recorded_at: min, max_recorded_at: max }] });
      assertRefused(decide(profile, { change }), 'soil_data_time_invalid');
    }
    const arrange = (db) => reading(db, '2026-07-01T05:50', 50);
    assertRefused(decide(profile, { readings: [], arrange }), 'soil_data_time_invalid');
  });

  check('a soil message without a usable query time stops the decision', () => {
    for (const pair of [undefined, null, {}, { wallMs: NOW }, { wallMs: 'x', uptimeMs: 1 }, { wallMs: NOW, uptimeMs: NaN }]) {
      assertRefused(decide(profile, { change: (msg) => ({ ...msg, _soilClock: pair }) }), 'soil_data_time_invalid');
    }
  });

  check('a refusal without a valve is stored too', () => {
    const out = decide(profile, { valve: false, readings: [[DAY, 50]] });
    assertRefused(out, 'clock_behind_soil_data');
    assert.equal(out.event.valve_deveui, null);
  });

  // ── Excluded sources stay excluded ─────────────────────────────────────────
  check('future rows that cannot contribute do not count as evidence', () => {
    const chameleon = (flags, { link = true, kpa = 50, watermark = false } = {}) => (db, now) => {
      const at = iso(now + DAY);
      const id = reading(db, at, kpa, CHAMELEON);
      const f = { i2c_missing: 0, timeout: 0, data_invalid: 0, ch1_open: 0, payload_version: null, ...flags };
      const cr = Number(db.prepare(`INSERT INTO chameleon_readings(deveui,recorded_at,i2c_missing,timeout,data_invalid,ch1_open,payload_version)
        VALUES(?,?,?,?,?,?,?) RETURNING id`).get(CHAMELEON, at, f.i2c_missing, f.timeout, f.data_invalid, f.ch1_open, f.payload_version).id);
      if (link) db.prepare('INSERT INTO chameleon_reading_links(chameleon_reading_id,device_data_id) VALUES(?,?)').run(cr, id);
      if (watermark) {
        db.prepare("INSERT INTO watermark_readings(deveui,recorded_at,device_data_id,payload_hex,frame_status,conversion_version) VALUES(?,?,?,'00','accepted','test')")
          .run(CHAMELEON, at, id);
      }
    };
    for (const arrange of [chameleon({ i2c_missing: 1 }), chameleon({ timeout: 1 }), chameleon({ data_invalid: 1 }), chameleon({ ch1_open: 1 }),
      chameleon({ payload_version: 3 }), chameleon({}, { link: false }), chameleon({}, { kpa: 301 }), chameleon({}, { watermark: true }),
      (db, now) => reading(db, iso(now + DAY), null), (db, now) => reading(db, iso(now + DAY), -1)]) {
      const out = decide(profile, { arrange });
      assertWaters(out);
      assert.deepEqual(out.warnings, []);
    }
    assertRefused(decide(profile, { arrange: chameleon({}) }), 'clock_behind_soil_data'); // control: this one contributes
  });

  check('the bound follows the selected channel', () => {
    const arrange = (db, now) => db.prepare('INSERT INTO device_data(deveui,recorded_at,swt_2) VALUES(?,?,60)').run(KIWI, iso(now + DAY));
    assertWaters(decide(profile, { metric: 'SWT_1', arrange }));
    assertRefused(decide(profile, { metric: 'SWT_2', arrange }), 'clock_behind_soil_data');
    assertRefused(decide(profile, { metric: 'SWT_AVG', arrange }), 'clock_behind_soil_data');
  });

  // ── DENDRO: only a last watering in the future matters here ────────────────
  // test-daily-check-claim.js covers a recommendation from the future.
  check('DENDRO decisions do not look at soil readings or a clock correction', () => {
    const recommend = (db, now) => {
      db.prepare('INSERT INTO zone_daily_recommendations(zone_id,date,irrigation_action,computed_at) VALUES(2,?,?,?)').run('2026-07-01', 'maintain', iso(now));
      reading(db, iso(now + DAY), 50);
    };
    for (const options of [{}, { duringSql: (c) => { c.wall += MINUTE; } }]) {
      const out = decide(profile, { metric: 'DENDRO', arrange: recommend, ...options });
      assert.deepEqual([out.event.action, out.event.reason], ['IRRIGATE', 'scheduler_dendro']);
      assert.equal(out.command.payload.data.duration_minutes, 17);
      assert.equal(out.soilClock, undefined);
      assert.equal(out.loadedPolicy, false);
    }
    assertSkips(decide(profile, { metric: 'DENDRO', arrange: recommend, trigger: 30 * DAY }), 'clock_behind_last_watering');
    assertSkips(decide(profile, { metric: 'DENDRO', arrange: recommend, trigger: 5001 }), 'clock_jump_backward_suppressed');
  });
}
