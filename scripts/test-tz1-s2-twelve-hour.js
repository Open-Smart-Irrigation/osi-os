#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S2: the 12-hour rule. T6 on real rows (seed-blank.sql, the shipped
// zone and mean queries, the decision's own SQL), the T4 watering counts at the
// section 3 instants, and T11 for unflagged messages.
//
//   node --test scripts/test-tz1-s2-twelve-hour.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { createRequire } = require('node:module');
const { DatabaseSync } = require('node:sqlite');
const { ROOT, PROFILES, execute } = require('./lib/daily-scheduler-harness');
const { cases } = require('./lib/daily-scheduler-cases');
const { rows, reverted, stale } = require('./lib/tz1-t4-rows');
const legacy = require('./fixtures/daily-scheduler/legacy-nodes.json');

const HOUR = 3600000;
const REASON = 'zone_change_recent_watering';
const METRICS = ['SWT', 'DENDRO'];
const moduleRoot = (profile) => path.join(ROOT, 'conf', profile, 'files/usr/share/node-red');
const shipped = (profile) => require(path.join(moduleRoot(profile), 'osi-daily-scheduler'));
const iso = (ms) => new Date(ms).toISOString();
// The decision itself; test-daily-check-claim.js covers how index.js saves it.
const decision = (profile) => ({ ...shipped(profile), ...require(path.join(moduleRoot(profile), 'osi-daily-scheduler/decision')) });

// One zone, one valve. SWT: one KIWI channel against 30 kPa. DENDRO: one recommendation.
function farm(metric, lastTriggeredAt = null) {
  const db = new DatabaseSync(':memory:');
  db.exec(fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8'));
  db.exec(`INSERT INTO users(id,username,password_hash,user_uuid,created_at,role) VALUES(1,'u','h','synthetic-actor','2026-01-01','researcher');
    INSERT INTO irrigation_zones(id,name,user_id,zone_uuid,gateway_device_eui) VALUES(2,'Zone',1,'synthetic-zone','0016C001F1000001');
    INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,updated_at)
      VALUES(2,'${metric === 'SWT' ? 'SWT_1' : 'DENDRO'}',30,20,1,'fixed',1,'2026-01-01T00:00:00.000Z');
    INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES
      ('A840410000000001','Valve','STREGA_VALVE',1,2,'2026-01-01','2026-01-01'),
      ('A840410000000002','Probe','KIWI_SENSOR',1,2,'2026-01-01','2026-01-01');`);
  db.prepare('UPDATE irrigation_schedules SET last_triggered_at=? WHERE irrigation_zone_id=2').run(lastTriggeredAt);
  return db;
}
function observe(db, metric, nowMs, kpa) {
  if (metric === 'SWT') {
    db.prepare('INSERT INTO device_data(deveui,recorded_at,swt_1) VALUES(?,?,?)').run('A840410000000002', iso(nowMs - 600000), kpa);
  } else {
    db.prepare('INSERT OR REPLACE INTO zone_daily_recommendations(zone_id,date,irrigation_action,computed_at) VALUES(2,?,?,?)')
      .run(iso(nowMs).slice(0, 10), 'maintain', iso(nowMs - HOUR));
  }
}
const schedule = (db) => ({ ...db.prepare('SELECT last_triggered_at, updated_at FROM irrigation_schedules WHERE irrigation_zone_id=2').get() });

// One scheduler tick at nowMs: the zones query, the mean query per zone, the
// decision, and its event and schedule SQL. `flag` is msg._zoneChangeCheck; the
// split node copies it to each zone's message.
function tick(profile, db, metric, nowMs, flag, { kpa = 50, mod = decision(profile) } = {}) {
  observe(db, metric, nowMs, kpa);
  class Clock extends Date {
    constructor(...args) { super(...(args.length ? args : [nowMs])); }
    static now() { return nowMs; }
  }
  const warnings = [];
  const deps = {
    env: { get: () => '0' },
    node: { warn: (m) => warnings.push(m), error: (m) => assert.fail(String(m)) },
    osiLib: { require: () => ({ ok: true, value: require(path.join(moduleRoot(profile), 'osi-scheduler-mean-query')) }) },
    Date: Clock,
  };
  const start = { payload: null, ...(flag === undefined ? {} : { _zoneChangeCheck: flag }) };
  const zones = db.prepare(mod.buildZonesQuery(start, deps).topic).all();
  assert.equal(zones.length, 1);
  const msg = mod.buildMeanQuery({ ...start, payload: { ...zones[0] } }, deps);
  msg.payload = db.prepare(msg.topic).all().map((r) => ({ ...r }));
  const [command, event, update] = mod.decide(msg, deps);
  db.exec(event.topic);
  if (update) db.exec(update.topic);
  const stored = db.prepare('SELECT action, reason, payload_json FROM irrigation_events ORDER BY id DESC LIMIT 1').get();
  return {
    watered: Boolean(command), action: stored.action, reason: stored.reason,
    payload: JSON.parse(stored.payload_json), warnings, command,
  };
}

// The decision one `age` after a watering recorded at NOW - age. NOW and the
// ages are chosen so that UTC midnight falls between the two.
const NOW = Date.parse('2026-07-01T04:00:00.000Z');
function afterWatering(profile, metric, lastTriggeredAt, flag = true, options) {
  const db = farm(metric, lastTriggeredAt);
  const before = schedule(db);
  const out = tick(profile, db, metric, NOW, flag, options);
  return { ...out, before, after: schedule(db) };
}

for (const profile of PROFILES) {
  for (const metric of METRICS) {
    test(`T6 ${profile} ${metric}: under 12 h skips and writes no debounce`, () => {
      for (const [age, hours] of [[0, 0], [12 * HOUR - 60000, 11.9], [12 * HOUR - 1, 11.9]]) {
        const last = iso(NOW - age);
        const out = afterWatering(profile, metric, last);
        assert.deepEqual([out.watered, out.action, out.reason], [false, 'SKIP', REASON], 'age ' + age);
        assert.equal(out.payload.reason, REASON);
        assert.equal(out.payload.last_triggered_at, last);
        assert.equal(out.payload.hours_since_last_triggered, hours);
        assert.equal(out.warnings.length, 1);
        assert.ok(out.warnings[0].startsWith(REASON + ':'), out.warnings[0]);
        assert.deepEqual(out.after, out.before, 'a skip writes nothing to the schedule');
      }
    });

    test(`T6 ${profile} ${metric}: 12 h, future, malformed and absent water`, () => {
      // A far-future time stops the decision while the clock is unconfirmed (#890).
      const future = afterWatering(profile, metric, iso(NOW + 48 * HOUR));
      assert.equal(future.reason, 'clock_behind_last_watering');
      const values = [iso(NOW - 12 * HOUR), iso(NOW - 48 * HOUR), iso(NOW + 1), 'not-a-date', '', null];
      for (const last of values) {
        const out = afterWatering(profile, metric, last);
        assert.deepEqual([out.watered, out.action], [true, 'IRRIGATE'], 'last_triggered_at ' + last);
        assert.equal(out.after.last_triggered_at, iso(NOW));
        assert.deepEqual(out.warnings, []);
      }
    });

    test(`T6 ${profile} ${metric}: only the boolean true switches the rule`, () => {
      // Same UTC date, 13 h old: main's date rule skips, the 12-hour rule waters.
      const now = Date.parse('2026-07-01T16:00:00.000Z');
      for (const flag of [undefined, false, null, 'true', 1, {}]) {
        const db = farm(metric, iso(now - 13 * HOUR));
        assert.equal(tick(profile, db, metric, now, flag).reason, 'clock_jump_backward_suppressed', String(flag));
      }
      assert.equal(tick(profile, farm(metric, iso(now - 13 * HOUR)), metric, now, true).watered, true);
      // Other UTC date, 5 h old: unflagged waters as main does.
      assert.equal(afterWatering(profile, metric, iso(NOW - 5 * HOUR), null).watered, true);
    });
  }

  // A last watering later than an unconfirmed clock ends in its own refusal, see
  // test-daily-soil-clock.js; here it is only within the tolerance.
  test(`T6 ${profile}: a wet SWT zone does not water, whatever the last watering`, () => {
    for (const last of [null, 'not-a-date', iso(NOW - HOUR), iso(NOW - 48 * HOUR), iso(NOW + 1000)]) {
      const out = afterWatering(profile, 'SWT', last, true, { kpa: 29 });
      assert.deepEqual([out.watered, out.reason], [false, 'below_threshold'], String(last));
      assert.equal('last_triggered_at' in out.payload, false);
      assert.deepEqual(out.after, out.before);
    }
  });

  // ── T4: watering counts at the section 3 instants ──────────────────────────
  // [decision at B, hours from A to the next watering]
  const expected = {
    UTC_ZURICH_SUMMER: ['water', 22], UTC_CET_WINTER: ['water', 23], UTC_CET_OVER_SPRING: ['water', 23],
    UTC_KAMPALA: ['water', 21], ZURICH_KAMPALA: ['water', 23], KAMPALA_ZURICH: ['skip', 25],
    KAMPALA_CET_WINTER: ['skip', 26], UTC_NEW_YORK: ['skip', 28], ZURICH_LOS_ANGELES: ['skip', 33],
    BANGKOK_KOLKATA: ['skip', 25.5], KOLKATA_BANGKOK: ['water', 22.5], KAMPALA_KIRITIMATI: ['water', 13],
    YANGON_CHICAGO: ['skip', 36.5], CHATHAM_ZURICH: ['skip', 36.75],
  };
  for (const metric of METRICS) {
    test(`T4 ${profile} ${metric}: section 3 decisions and watering gaps`, () => {
      assert.deepEqual(Object.keys(expected), rows.map((r) => r[0]));
      for (const [name, , , A, B, N] of rows) {
        const [atB, gap] = expected[name];
        const db = farm(metric);
        const outs = [[A, undefined], [B, true], [N, undefined]].map(([when, flag]) => tick(profile, db, metric, Date.parse(when), flag));
        assert.deepEqual(outs.map((o) => o.watered), [true, atB === 'water', true], name);
        assert.equal(outs[1].reason === REASON, atB === 'skip', name);
        const second = atB === 'water' ? B : N;
        assert.equal((Date.parse(second) - Date.parse(A)) / HOUR, gap, name);
      }
    });

    test(`T6 ${profile} ${metric}: edit reverted between A and B`, () => {
      const [A, B, C, D] = reverted;
      const db = farm(metric);
      const outs = [[A, undefined], [B, true], [C, true], [D, undefined]].map(([when, flag]) => tick(profile, db, metric, Date.parse(when), flag));
      assert.deepEqual(outs.map((o) => o.watered), [true, true, false, true]);
      assert.equal(outs[2].reason, REASON);
    });
  }

  // ── T8: watering counts when the stored row is stale ───────────────────────
  // Same UTC date: main's date rule holds C. Other UTC date: exactly one extra
  // against the stored row, which runs no C. Traces a-c run no extra check.
  const counts = {
    SAME_UTC_DATE: [true, true, false, true], OTHER_UTC_DATE: [true, true, true, true],
    TRACE_A: [true, true], TRACE_B: [true, true], TRACE_C: [true, true],
  };
  for (const metric of METRICS) {
    test(`T8 ${profile} ${metric}: stale-row watering counts`, () => {
      const decideAt = (checks) => {
        const db = farm(metric);
        return checks.map(([when, flag]) => tick(profile, db, metric, Date.parse(when), flag || undefined));
      };
      for (const [name, checks] of Object.entries(stale)) {
        const outs = decideAt(checks);
        assert.deepEqual(outs.map((o) => o.watered), counts[name], name);
      }
      assert.equal(decideAt(stale.SAME_UTC_DATE)[2].reason, 'clock_jump_backward_suppressed');
      // With the row stored, C does not run.
      const watered = (checks) => decideAt(checks).filter((o) => o.watered).length;
      const storedRow = (checks) => checks.filter((_, i) => i !== 2);
      assert.equal(watered(stale.SAME_UTC_DATE) - watered(storedRow(stale.SAME_UTC_DATE)), 0);
      assert.equal(watered(stale.OTHER_UTC_DATE) - watered(storedRow(stale.OTHER_UTC_DATE)), 1);
    });
  }

  // ── T11: an unflagged message runs main's code ─────────────────────────────
  test(`T11 ${profile}: decide matches the frozen legacy node unless the flag is true`, async () => {
    const node = legacy.find((n) => n.name === 'Decide + build actuator cmd + build DB logs');
    const decisions = cases().filter((c) => c.id === node.id);
    assert.equal(decisions.length, 93);
    for (const c of decisions) {
      for (const flag of [false, 'true', 1, {}]) {
        const flagged = { ...c, msg: { ...c.msg, _zoneChangeCheck: flag } };
        const run = (source, invoke) => execute(source, flagged, profile, invoke);
        assert.deepEqual(await run('', (msg, deps) => shipped(profile).decide(msg, deps)), await run(node.func), `${c.name} with ${String(flag)}`);
      }
    }
  });
}

test('T6: both profiles ship the same decision.js', () => {
  const [a, b] = PROFILES.map((p) => fs.readFileSync(path.join(moduleRoot(p), 'osi-daily-scheduler/decision.js')));
  assert.ok(a.equals(b));
});

// ── Negative controls: a mutated decision.js must break the named outcome ────
function mutant(find, replace) {
  const source = fs.readFileSync(path.join(moduleRoot(PROFILES[0]), 'osi-daily-scheduler/decision.js'), 'utf8');
  assert.equal(source.split(find).length, 2, 'mutation target: ' + find);
  const module = { exports: {} };
  const load = createRequire(path.join(moduleRoot(PROFILES[0]), 'osi-daily-scheduler/decision.js'));
  new Function('module', 'require', source.replace(find, () => replace))(module, load);
  return { ...shipped(PROFILES[0]), decide: module.exports.decide };
}
const wateredAt = (mod, metric, last, when, flag = true) =>
  tick(PROFILES[0], farm(metric, last), metric, Date.parse(when), flag, { mod }).watered;

test('controls: each mutation changes the outcome its T6 case asserts', () => {
  const bangkokKolkata = ['2026-06-30T23:00:00.000Z', '2026-07-01T00:30:00.000Z'];
  const kolkataBangkok = ['2026-07-01T00:30:00.000Z', '2026-07-01T23:00:00.000Z'];
  const noRule = mutant('const __zoneChange = msg._zoneChangeCheck === true;', 'const __zoneChange = false;');
  const dateToo = mutant('__sinceMs >= 0 && __sinceMs < 12 * 3600000', 'sameLogicalWindow(Date.now(), zone.last_triggered_at) || (__sinceMs >= 0 && __sinceMs < 12 * 3600000)');
  const truthy = mutant('msg._zoneChangeCheck === true', '!!msg._zoneChangeCheck');
  const inclusive = mutant('__sinceMs < 12 * 3600000', '__sinceMs <= 12 * 3600000');
  const futureSkips = mutant('__sinceMs >= 0 && ', '');
  for (const metric of METRICS) {
    const real = decision(PROFILES[0]);
    // Remove the rule: Bangkok -> Kolkata waters twice.
    assert.equal(wateredAt(real, metric, ...bangkokKolkata), false);
    assert.equal(wateredAt(noRule, metric, ...bangkokKolkata), true);
    // Restore the UTC-date test: Kolkata -> Bangkok skips.
    assert.equal(wateredAt(real, metric, ...kolkataBangkok), true);
    assert.equal(wateredAt(dateToo, metric, ...kolkataBangkok), false);
    const sameDay = ['2026-07-01T03:00:00.000Z', '2026-07-01T16:00:00.000Z', 1];
    assert.equal(wateredAt(real, metric, ...sameDay), false);
    assert.equal(wateredAt(truthy, metric, ...sameDay), true);
    const twelve = [iso(NOW - 12 * HOUR), iso(NOW)];
    assert.equal(wateredAt(real, metric, ...twelve), true);
    assert.equal(wateredAt(inclusive, metric, ...twelve), false);
    const future = [iso(NOW + 1000), iso(NOW)];
    assert.equal(wateredAt(real, metric, ...future), true);
    assert.equal(wateredAt(futureSkips, metric, ...future), false);
  }
});
