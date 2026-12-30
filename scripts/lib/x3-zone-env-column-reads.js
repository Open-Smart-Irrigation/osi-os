'use strict';
// The three reviewed differences from the frozen legacy trace. The environment
// summary reads both tables' columns and attempts ADD COLUMN only for missing
// ones; the legacy node attempted all ten on every request. And a summary ends
// with one read of the zone's last daily check. The recent runs carry what the
// valve reported without internet time. compare() stays strict; callers state
// the new expectation with these two functions.
const assert = require('node:assert/strict');
const NODE = 'zone-env-fn';
const RUNS_NODE = 'get-actuations-response';
const ALTERS = [
  "ALTER TABLE irrigation_zones ADD COLUMN timezone TEXT DEFAULT 'UTC'",
  'ALTER TABLE irrigation_zones ADD COLUMN latitude REAL',
  'ALTER TABLE irrigation_zones ADD COLUMN longitude REAL',
  "ALTER TABLE irrigation_zones ADD COLUMN phenological_stage TEXT DEFAULT 'default'",
  'ALTER TABLE irrigation_zones ADD COLUMN gateway_device_eui TEXT',
  'ALTER TABLE irrigation_zones ADD COLUMN area_m2 REAL',
  'ALTER TABLE irrigation_zones ADD COLUMN irrigation_efficiency_pct REAL',
  "ALTER TABLE irrigation_zones ADD COLUMN scheduling_mode TEXT DEFAULT 'local'",
  'ALTER TABLE irrigation_zones ADD COLUMN deleted_at DATETIME',
  'ALTER TABLE devices ADD COLUMN deleted_at DATETIME',
];
const READS = ['PRAGMA table_info(irrigation_zones)', 'PRAGMA table_info(devices)'];
const LAST_CHECK = "SELECT action,reason,strftime('%Y-%m-%dT%H:%M:%SZ',created_at) AS checked_at FROM irrigation_events WHERE irrigation_zone_id=1" +
  " AND threshold_kpa IS NOT NULL AND created_at>=datetime('now','-2 days') ORDER BY id DESC LIMIT 1";
const statements = kind => sql => ({ kind, sql, params: [] });
// Only the legacySchema fixture lacks compatibility columns, and it lacks all ten.
const needed = c => c.legacySchema ? ALTERS : [];
// The fixtures hold no daily check, so the new field is null.
const withNewFields = message => message && message.statusCode === 200
  ? { ...message, payload: { ...message.payload, lastDailyCheck: null } } : message;

// The same for the messages that the real Node-RED sent.
function expectNative(native, c) {
  return c.node === NODE ? { ...native, outputs: native.outputs.map(sent => sent.map(withNewFields)) } : native;
}

// The fixtures hold no such report, so the new field is null on every run.
function expectUntimedReport(legacy) {
  if (!legacy.result) return legacy;
  const expected = { ...legacy };
  for (const key of ['result', 'msg']) {
    const payload = legacy[key].payload;
    expected[key] = { ...legacy[key], payload: { ...payload, actuations: payload.actuations.map(run => ({ ...run, untimedReport: null })) } };
  }
  return expected;
}

function expectColumnReads(legacy, c) {
  if (c.node === RUNS_NODE) return expectUntimedReport(legacy);
  const isAlter = t => String(t.sql).startsWith('ALTER TABLE ');
  const at = legacy.trace.findIndex(isAlter);
  // A request that never reaches the compatibility DDL must not read columns.
  if (at < 0) return legacy;
  assert.equal(c.node, NODE, 'only the environment summary changes');
  // faultAfterColumnReads() relies on this ordinal; scoped cases read the account first.
  if (c.faultSql !== undefined) assert.equal(legacy.trace.findIndex(t => t.sql !== undefined), at, 'the legacy ALTERs are SQL statements 1-10');
  assert.deepEqual(legacy.trace.slice(at, at + ALTERS.length), ALTERS.map(statements('run')), 'legacy ALTER block');
  assert.equal(legacy.trace.filter(isAlter).length, ALTERS.length, 'one legacy ALTER block');
  const trace = [...legacy.trace.slice(0, at), ...READS.map(statements('all')), ...needed(c).map(statements('run')),
    ...legacy.trace.slice(at + ALTERS.length)];
  const expected = { ...legacy, trace };
  const served = legacy.result && legacy.result.statusCode === 200;
  if (served || c.closeError) {
    trace.splice(trace.findIndex(t => t.kind === 'close'), 0, statements('all')(LAST_CHECK));
  }
  // The real Node-RED run has no msg.
  for (const key of served ? ['result', 'msg'] : []) if (legacy[key]) expected[key] = withNewFields(legacy[key]);
  if (legacy.branches && !c.legacySchema) {
    // The ten swallowed duplicate-column errors are no longer raised.
    const raised = ALTERS.map(sql => ({ sql, message: 'duplicate column name: ' + sql.split(' ')[5] }));
    const first = legacy.branches.sqlErrors.findIndex(e => e.sql === ALTERS[0]);
    assert.deepEqual(legacy.branches.sqlErrors.slice(first, first + ALTERS.length), raised, 'legacy duplicate-column errors');
    expected.branches = { ...legacy.branches, sqlErrors: legacy.branches.sqlErrors.filter((_, i) => i < first || i >= first + ALTERS.length) };
  }
  return expected;
}

// faultSql is a statement ordinal. Ordinals after the ALTERs move by the net
// change, so the same statement fails. On a current database ALTERs 1-10 are
// not issued and their faults have no target; test-x3-zone-env-revision.js
// injects them on the missing-column path.
function faultAfterColumnReads(c) {
  if (c.node !== NODE || c.faultSql === undefined) return c;
  if (c.faultSql <= ALTERS.length && !c.legacySchema) return { ...c, faultSql: undefined };
  return { ...c, faultSql: c.faultSql + READS.length + needed(c).length - ALTERS.length };
}

// Runs the adapted node with the moved ordinal and checks which statement the
// fault reached: a swallowed DDL fault leaves no other trace for compare().
async function runAdapted(run, c, legacy) {
  const mapped = faultAfterColumnReads(c);
  if (mapped === c) return run(c);
  const reached = [];
  const result = await run({ ...mapped, onFault: sql => reached.push(sql) });
  const target = legacy.trace.filter(t => t.sql !== undefined)[c.faultSql - 1].sql;
  assert.deepEqual(reached, mapped.faultSql === undefined ? [] : [target], c.name + ' fault target');
  return result;
}
module.exports = { expectColumnReads, expectNative, faultAfterColumnReads, runAdapted, ALTERS, READS, LAST_CHECK };
