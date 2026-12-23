'use strict';
// The weather-provider-tick-station-rows scenario, run in process through
// runScenario with the 0.9 modules behind the timer step. It pins what the
// scenario covers (every tier, linked and unlinked, a retraction, the clock
// guard) at several hours of the day. Any provider request fails the test.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { test } = require('node:test');
const { DatabaseSync } = require('node:sqlite');
const { runScenario } = require('../lib/run');
const { compare } = require('../lib/compare');

const ROOT = path.resolve(__dirname, '../../..');
const NODE_RED = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red');
const weather = require(path.join(NODE_RED, 'osi-weather-provider'));
const station = require(path.join(NODE_RED, 'osi-station-hours'));
const daily = require(path.join(NODE_RED, 'osi-agronomy-daily'));
const scenario = require('../scenarios/weather-provider-tick-station-rows.json');
const TIMER = 'weather-provider-tick';

async function run(t, now, { skipDaily = false } = {}) {
  const dir = fs.mkdtempSync(path.join(process.env.TMPDIR || process.cwd(), 'weather-tick-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'farming.db');
  fs.copyFileSync(path.join(ROOT, 'database/farming.db'), file);
  station.resetState();
  daily.resetState();
  const requests = [], provider = [];
  const refuse = (...args) => { requests.push(args); throw new Error('provider request in an offline scenario'); };
  async function timer(name) {
    assert.equal(name, TIMER);
    const raw = new DatabaseSync(file);
    const db = {
      all: async (sql, params = []) => raw.prepare(sql).all(...params),
      run: async (sql, params = []) => { raw.prepare(sql).run(...params); },
      async transaction(fn) {
        raw.exec('BEGIN IMMEDIATE');
        try { const result = await fn(db); raw.exec('COMMIT'); return result; } catch (error) { raw.exec('ROLLBACK'); throw error; }
      },
    };
    try {
      const input = { db, nowIso: now, deploymentDefault: undefined, warn: () => {} };
      provider.push(await weather.runTick({ ...input, deps: weather.httpDeps({ http: { request: refuse, get: refuse }, https: { request: refuse, get: refuse } }) }));
      await station.aggregateStationHours(input);
      if (!skipDaily) await daily.runDaily(input);
    } finally { raw.close(); }
  }
  // The account comes from the product's HTTP route in a real run.
  const steps = scenario.steps.map((s) => (s.http
    ? { id: s.id, sql: "INSERT INTO users(id,username,password_hash,created_at) VALUES (1,'farmer','synthetic-unused','2026-01-01T00:00:00.000Z')" } : s));
  const backend = { db: file, control: { radio: async () => [], mqtt: async () => [], settle: async () => {}, timer } };
  const result = await runScenario(backend, { ...scenario, steps }, { anchorMs: Date.parse(now) });
  for (const step of result.steps) assert.equal(step.error, undefined, step.id);
  assert.deepEqual(requests, []);
  for (const summary of provider) assert.deepEqual([summary.locations, summary.failed], [0, 0]);
  return { meta: { anchorMs: Date.parse(now), anchorDay: now.slice(0, 10) }, steps: result.steps };
}

const step = (cassette, id) => cassette.steps.find((s) => s.id === id).db;
const events = (db) => (db.sync_outbox?.added || []).filter((r) => r.aggregate_type === 'ZONE_AGRONOMY')
  .map((r) => ({ op: r.op, version: r.sync_version, ...JSON.parse(r.payload_json) }));
const count = (rows, key) => rows.reduce((out, r) => ({ ...out, [r[key]]: (out[r[key]] || 0) + 1 }), {});

for (const now of ['2026-12-23T00:00:30.000Z', '2026-12-23T03:30:00.000Z', '2026-12-23T23:59:00.000Z', '2027-01-02T12:00:00.000Z', '2026-06-21T12:00:00.000Z']) {
  test('station rows reach the hourly table, the daily table and the outbox at ' + now, async (t) => {
    const cassette = await run(t, now);

    const first = step(cassette, 'tick-unlinked');
    assert.deepEqual(Object.keys(first).sort(), ['weather_station_hours', 'zone_daily_agronomy']);
    assert.deepEqual(count(first.weather_station_hours.added, 'deveui'), { A840410000000001: 84, A840410000000002: 72 });
    assert.ok(first.weather_station_hours.added.every((r) => r.air_temperature_max_c < 60), 'the sample ahead of the clock stays out');
    const days = first.zone_daily_agronomy.added;
    const zone = (id) => days.filter((r) => r.zone_id === id).map((r) => r.et0_tier || r.null_reason);
    const none = ['no_source', 'no_source', 'no_source'];
    assert.deepEqual(zone(1), [...none, 'partial_day', 'station_fao56', 'station_fao56', 'station_fao56']);
    assert.deepEqual(zone(2), zone(1));
    assert.deepEqual(zone(3), [...none, 'no_source', 'hargreaves_station', 'hargreaves_station', 'hargreaves_station']);
    assert.deepEqual(zone(4), Array(7).fill('no_location'));
    assert.ok(days.every((r) => r.et0_tier === null || r.et0_mm > 1));

    assert.deepEqual(step(cassette, 'tick-unchanged'), {});

    const linked = step(cassette, 'tick-linked');
    assert.equal(linked.weather_station_hours.changed.length, 1);
    assert.equal(linked.zone_daily_agronomy.added.length, 7);
    assert.equal(linked.zone_daily_agronomy.changed.length, 4, 'yesterday and the retracted day, for A and for B');
    const sent = events(linked);
    assert.deepEqual(count(sent, 'zone_id'), { 1: 2, 5: 7 }, 'B has no UUID and sends nothing');
    assert.ok(sent.every((e) => e.op === 'ZONE_AGRONOMY_UPSERTED'));
    assert.deepEqual(sent.filter((e) => e.zone_id === 1).map((e) => [e.null_reason, e.version, e.crop_type]).sort(),
      [['retracted', 4, null], [null, 2, 'tomato']].sort());

    assert.deepEqual(step(cassette, 'tick-clock-ahead'), {});

    const recovered = step(cassette, 'tick-recovered');
    assert.equal(recovered.weather_station_hours.changed.length, 10);
    assert.equal(recovered.zone_daily_agronomy.changed.length, 3);
    assert.deepEqual(count(events(recovered), 'zone_id'), { 1: 1, 5: 1 });
  });
}

test('the comparison is independent of the hour and fails without the daily writer', async (t) => {
  const early = await run(t, '2026-12-23T00:00:30.000Z');
  const late = await run(t, '2026-12-23T23:59:00.000Z');
  const same = compare(early, late);
  assert.equal(same.pass, true, JSON.stringify(same.results.filter((r) => !r.pass)));
  const broken = compare(early, await run(t, '2026-12-23T12:00:00.000Z', { skipDaily: true }));
  // seed-linked differs too: the row ids follow the missing daily rows.
  assert.deepEqual(broken.results.filter((r) => !r.pass).map((r) => r.id), ['tick-unlinked', 'seed-linked', 'tick-linked', 'tick-recovered']);
});
