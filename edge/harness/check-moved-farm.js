'use strict';
// node check-moved-farm.js CASSETTE...   (rec/cassette.json, rep-*/cassette.json)
// For a run of cloud-http-bootstrap-moved-farm: every seeded farm row reaches
// the cloud in the bootstrap or in the history batch, once, with its seeded
// values, and the repeat of each request carries the same body. The seeded rows
// are the ones the database gained in the step linked-gateway, not the
// requests' own counts. A null column may be left out. What the cloud then
// stores is not checked here.
const fs = require('node:fs'), { isDeepStrictEqual: same } = require('node:util');

// table: the request's list, the columns that name a row, the columns sent under
// another name or form, and the columns the bootstrap of 0.9 does not carry.
const EUI = { deveui: ['device_eui'] }, ZONE = { zone_id: ['zone_uuid', 'zone'] };
const TABLES = {
  devices: { list: 'devices', key: ['deveui'], as: { ...EUI, type_id: ['type'], user_id: ['claimed_user_uuid', 'user'], irrigation_zone_id: ['zone_uuid', 'zone'] },
    kept: ['id', 'created_at', 'updated_at', 'claimed_at', 'dendro_force_legacy', 'dendro_baseline_pending', 'dendro_invert_direction', 'device_mode'] },
  irrigation_zones: { list: 'zones', key: ['zone_uuid'], as: { prediction_card_enabled: ['prediction_card_enabled', 'boolean'] }, kept: ['id', 'user_id', 'created_at', 'updated_at', 'weather_source'] },
  device_data: { list: 'sensorData', key: ['deveui', 'recorded_at'], as: EUI, kept: ['id'] },
  chameleon_readings: { list: 'chameleonReadings', key: ['deveui', 'recorded_at'], as: EUI, kept: ['id', 'calibration_status', 'comp_pending', 'created_at'] },
  dendrometer_readings: { list: 'dendroReadings', key: ['deveui', 'recorded_at'], as: EUI, kept: ['id'] },
  dendrometer_daily: { list: 'dendroDaily', key: ['deveui', 'date'], as: EUI, kept: ['id'] },
  zone_daily_environment: { list: 'zoneEnvironments', key: ['zone_id', 'date'], as: ZONE, kept: ['id'] },
  zone_daily_recommendations: { list: 'zoneRecommendations', key: ['zone_id', 'date'], as: ZONE, kept: ['id'] },
  irrigation_events: { list: 'irrigationEvents', key: ['event_uuid'], as: { id: ['event_id'], event_uuid: ['event_uuid', 'eventUuid'] }, kept: ['created_at'] },
  valve_actuation_expectations: { list: 'valve_actuations', key: ['expectation_id'], as: { ...ZONE, commanded_duration_seconds: ['duration_seconds'], reconciliation_state: ['status', 'reconciled'] }, kept: ['created_at'] },
};
// Seeded, but not rows of the farm's history: identity, link and cursors.
const OTHER = ['installation_identity', 'sync_link_state', 'sync_history_cursors', 'users'];

function check(cassette) {
  const problems = [], step = (id) => cassette.steps.find((s) => s.id.endsWith('/' + id));
  const pair = (id) => step(id)?.cloudHttp || [];
  const seeded = step('linked-gateway').db;
  const [first] = pair('bootstrap-answer-lost'), [repeat] = pair('bootstrap-repeat'), [batch] = pair('batch-answer-lost'), [batchRepeat] = pair('batch-repeat');
  if (!first || !repeat || !batch || !batchRepeat) return ['a request is missing'];
  if (!same(first.body, repeat.body)) problems.push('the two bootstraps differ');
  if (!same(batch.body.rows, batchRepeat.body.rows)) problems.push('the two batches differ');
  const zoneUuid = new Map((seeded.irrigation_zones?.added || []).map((z) => [z.id, z.zone_uuid]));
  const userUuid = new Map((seeded.users?.changed || []).map((u) => [u.__rowid, u.cols.user_uuid?.to]));
  const FORM = { zone: (v) => zoneUuid.get(v), user: (v) => userUuid.get(v), boolean: (v) => v === 1, reconciled: (v) => ({ OBSERVED_COMPLETE: 'COMPLETED' })[v],
    // The bootstrap writes the row number with 12 digits, the trigger with 15.
    eventUuid: (v) => v.replace(/-\d{3}(\d{12})$/, '-$1') };
  for (const table of Object.keys(seeded)) if (seeded[table].added.length && !TABLES[table] && !OTHER.includes(table)) problems.push(`seeded table ${table} is not checked`);
  for (const [attempt, bootstrap, history] of [['first', first, batch], ['repeat', repeat, batchRepeat]]) {
    for (const [table, { list, key, as, kept }] of Object.entries(TABLES)) {
      const rows = seeded[table]?.added || [], left = [...(bootstrap.body[list] || [])];
      const later = history.body.tableName === table ? history.body.rows.map((r) => r.payload) : [];
      const sentAs = (row, column) => { const [name = column, form] = as[column] || []; return [name, form && row[column] !== null ? FORM[form](row[column]) : row[column]]; };
      for (const row of rows) {
        const name = `${attempt} ${table} ${key.map((k) => row[k]).join('|')}`;
        const inBootstrap = left.filter((item) => key.every((k) => { const [n, v] = sentAs(row, k); return item[n] === v; }));
        const inBatch = later.filter((item) => item.id === row.id);
        if (inBootstrap.length + inBatch.length !== 1) { problems.push(`${name}: sent ${inBootstrap.length + inBatch.length} times`); }
        for (const item of inBootstrap) left.splice(left.indexOf(item), 1);
        for (const column of Object.keys(row)) {
          if (column === '__rowid') continue;
          for (const item of inBatch) if (!same(item[column] ?? null, row[column])) problems.push(`${name}: ${column} ${row[column]} sent as ${item[column]} in the batch`);
          for (const item of kept.includes(column) ? [] : inBootstrap) {
            const [n, v] = sentAs(row, column);
            if (!same(item[n] ?? null, v)) problems.push(`${name}: ${column} ${row[column]} sent as ${item[n]}`);
          }
        }
      }
      if (left.length) problems.push(`${attempt} ${list}: ${left.length} items that were not seeded`);
    }
  }
  return problems;
}
module.exports = { check, TABLES };

if (require.main === module) {
  let bad = process.argv.length < 3;
  for (const file of process.argv.slice(2)) {
    const cassette = JSON.parse(fs.readFileSync(file, 'utf8')), problems = check(cassette);
    const seeded = cassette.steps.find((s) => s.id.endsWith('/linked-gateway')).db;
    console.log(`${file}: ${problems.length ? 'FAIL' : 'OK'} (${Object.keys(TABLES).map((t) => `${t} ${seeded[t]?.added.length || 0}`).join(', ')})`);
    problems.forEach((p) => console.log('  ' + p));
    bad ||= problems.length > 0;
  }
  process.exitCode = bad ? 1 : 0;
}
