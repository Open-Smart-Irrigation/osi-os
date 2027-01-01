'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const policyApi = require('./api');
const lifecycle = require('./lifecycle');
const { tempDb, linkCloud } = require('../osi-valve-control/test-helpers');

const EUI = '0016C001F1000001';
const POLICY = 'policy-lifecycle-test';
const SCHEDULE = 'schedule-lifecycle-test';

async function seedPolicy(f) {
  await f.db.run("INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,timezone,zone_uuid,sync_version) VALUES (1,'Lifecycle zone',1,?,?, 'UTC','zone-lifecycle-test',1)", ['2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']);
  await f.db.run('UPDATE devices SET irrigation_zone_id=1, updated_at=? WHERE UPPER(deveui)=UPPER(?)', ['2026-10-19T00:00:00.000Z', EUI]);
  await f.db.run("INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled,observation_window_minutes,min_interval_minutes,max_daily_minutes,delivery_settings_json,effective_from,sync_version,created_at,updated_at) VALUES (?,?,?,'UTC',1,60,60,240,'{}',NULL,4,?,?)", [POLICY, 'zone-lifecycle-test', JSON.stringify({ kind: 'SWT', threshold_kpa: 10, sources: [{ device_eui: EUI, channel: 'swt_1' }] }), '2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']);
  await f.db.run("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,label,weekdays_mask,start_time,duration_minutes,timezone,enabled,sync_version,created_at,updated_at,condition_policy_uuid) VALUES (?,?, 'WEEKLY','Conditional',127,'06:00',10,'UTC',1,7,?,?,?)", [SCHEDULE, EUI, '2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z', POLICY]);
  await f.db.run("INSERT INTO irrigation_occurrences(schedule_uuid,local_date,local_time,policy_uuid,zone_uuid,device_eui,due_at,policy_revision,schedule_revision,policy_sync_version,schedule_sync_version,state,created_at,updated_at) VALUES (?,?,? ,?,?,?,?,?,?,?,?, 'PENDING',?,?)", [SCHEDULE, '2026-10-20', '06:00', POLICY, 'zone-lifecycle-test', EUI, '2026-10-20T06:00:00.000Z', 1, 1, 4, 7, '2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']);
}

test('retiring a policy keeps schedule identity and advances each version once', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    const result = await f.db.transaction((tx) => policyApi.retirePolicyTx(tx, {
      zoneId: 1,
      actor: { user_id: 1 },
      now: '2026-10-19T01:00:00.000Z',
      reason: 'zone_deleted',
    }));
    assert.equal(result.policy.enabled, 0);
    assert.equal(result.policy.sync_version, 5);
    const schedule = await f.db.get('SELECT * FROM valve_schedules WHERE schedule_uuid=?', [SCHEDULE]);
    assert.equal(schedule.condition_policy_uuid, POLICY);
    assert.equal(schedule.deleted_at, '2026-10-19T01:00:00.000Z');
    assert.equal(schedule.sync_version, 8);
    const occurrence = await f.db.get('SELECT state,decision,decision_reason FROM irrigation_occurrences WHERE schedule_uuid=?', [SCHEDULE]);
    assert.equal(occurrence.state, 'SKIPPED');
    assert.equal(occurrence.decision, 'SKIPPED');
    assert.equal(occurrence.decision_reason, 'zone_deleted');

    await f.db.transaction((tx) => policyApi.retirePolicyTx(tx, {
      zoneId: 1,
      actor: { user_id: 1 },
      now: '2026-10-19T02:00:00.000Z',
      reason: 'zone_deleted',
    }));
    const afterReplay = await f.db.get('SELECT sync_version,deleted_at FROM valve_schedules WHERE schedule_uuid=?', [SCHEDULE]);
    assert.equal(afterReplay.sync_version, 8);
    assert.equal(afterReplay.deleted_at, '2026-10-19T01:00:00.000Z');
  } finally {
    f.cleanup();
  }
});

test('device lifecycle adapter is exposed for route integration', async () => {
  assert.equal(typeof lifecycle.applyLifecycleMutation, 'function');
});

test('lifecycle transaction seams fence every policy-affecting operation during a pending link', async (t) => {
  const cases = [
    ['zone_delete', { zoneId: 1 }],
    ['disable_all', { zoneIds: [1] }],
    ['legacy_schedule_write', { zoneId: 1, patch: { enabled: false } }],
    ['device_assign', { deviceEui: EUI, zoneId: 2, gatewayDeviceEui: '0016C001F10000FF' }],
    ['device_unassign', { deviceEui: EUI, zoneId: 1 }],
    ['device_unclaim', { deviceEui: EUI, gatewayDeviceEui: '0016C001F10000FF' }],
  ];
  for (const [operation, input] of cases) {
    await t.test(operation, async () => {
      const f = await tempDb();
      try {
        await seedPolicy(f);
        if (operation === 'device_assign') {
          await f.db.run("INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,timezone,zone_uuid,sync_version) VALUES (2,'Target',1,?,?, 'UTC','zone-lifecycle-target',1)", ['2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']);
        }
        await f.db.run("INSERT INTO sync_link_state(peer_node,linked,updated_at,link_attempt_json) VALUES ('cloud',0,'2026-10-19T00:00:00.000Z','{\"nonce\":\"pending\"}')");
        const before = await f.db.get('SELECT enabled,deleted_at,sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY]);
        await assert.rejects(
          f.db.transaction((tx) => lifecycle.applyLifecycleMutationTx(tx, operation, { ...input, now: '2026-10-19T07:00:00.000Z' })),
          (error) => error.code === 'link_in_progress' && error.statusCode === 409,
        );
        assert.deepEqual(await f.db.get('SELECT enabled,deleted_at,sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY]), before);
        assert.equal((await f.db.get('SELECT COUNT(*) AS n FROM sync_outbox')).n, 0);
      } finally { f.cleanup(); }
    });
  }
});

test('direct lifecycle pause and retire helpers also enforce the link fence', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    await f.db.run("INSERT INTO sync_link_state(peer_node,linked,updated_at,link_attempt_json) VALUES ('cloud',0,'2026-10-19T00:00:00.000Z','{\"nonce\":\"pending\"}')");
    const policy = await f.db.get('SELECT * FROM irrigation_policies WHERE policy_uuid=?', [POLICY]);
    await assert.rejects(
      f.db.transaction((tx) => lifecycle.pausePolicyTx(tx, policy, '2026-10-19T07:00:00.000Z', 'test')),
      (error) => error.code === 'link_in_progress',
    );
    await assert.rejects(
      f.db.transaction((tx) => lifecycle.retirePolicyAndSchedulesTx(tx, policy, '2026-10-19T07:00:00.000Z', 'test')),
      (error) => error.code === 'link_in_progress',
    );
  } finally { f.cleanup(); }
});

test('device unclaim retires policy authority and preserves an auditable clear intent', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db,
      operation: 'device_unclaim',
      deviceEui: EUI,
      gatewayDeviceEui: '0016C001F10000FF',
      now: '2026-10-19T03:00:00.000Z',
    });
    assert.equal(result.status, 202);
    const device = await f.db.get('SELECT user_id,irrigation_zone_id,gateway_device_eui,sync_version FROM devices WHERE UPPER(deveui)=UPPER(?)', [EUI]);
    assert.equal(device.user_id, null);
    assert.equal(device.irrigation_zone_id, null);
    assert.equal(device.gateway_device_eui, '0016C001F10000FF');
    assert.equal(device.sync_version, 2);
    const schedule = await f.db.get('SELECT enabled,deleted_at,condition_policy_uuid FROM valve_schedules WHERE schedule_uuid=?', [SCHEDULE]);
    assert.equal(schedule.enabled, 0);
    assert.equal(schedule.deleted_at, '2026-10-19T03:00:00.000Z');
    assert.equal(schedule.condition_policy_uuid, POLICY);
    const policy = await f.db.get('SELECT enabled,deleted_at,sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY]);
    assert.equal(policy.enabled, 0);
    assert.equal(policy.deleted_at, null);
    assert.equal(policy.sync_version, 5);
    assert.equal(result.clear_results.length, 1);
  } finally {
    f.cleanup();
  }
});

test('managed legacy disable accepts the validated numeric false and counts one changed zone', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    await f.db.run(
      "INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,created_at,updated_at) VALUES (1,'SWT_WM1',25,20,0,'proportional',3,?,?)",
      ['2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']
    );
    const first = await lifecycle.applyLifecycleMutation({
      db: f.db,
      operation: 'legacy_schedule_write',
      zoneId: 1,
      patch: { enabled: 0, trigger_metric: 'DENDRO', threshold_kpa: 4, duration_minutes: 90 },
      now: '2026-10-19T04:00:00.000Z',
    });
    assert.equal(first.status, 202);
    assert.equal(first.disabledSchedules, 1);
    assert.equal((await f.db.get('SELECT enabled,sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY])).enabled, 0);
    assert.equal((await f.db.get('SELECT sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY])).sync_version, 5);

    const replay = await lifecycle.applyLifecycleMutation({
      db: f.db,
      operation: 'legacy_schedule_write',
      zoneId: 1,
      patch: { enabled: 0 },
      now: '2026-10-19T05:00:00.000Z',
    });
    assert.equal(replay.disabledSchedules, 0);
    assert.equal((await f.db.get('SELECT sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY])).sync_version, 5);
  } finally {
    f.cleanup();
  }
});

test('a clear transport exception stays pending after the committed authority retirement', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db,
      operation: 'device_unclaim',
      deviceEui: EUI,
      gatewayDeviceEui: '0016C001F10000FF',
      now: '2026-10-19T06:00:00.000Z',
      sendPreparedLifecycleClear: async () => {
        throw Object.assign(new Error('queue unavailable'), { code: 'transport_failed' });
      },
    });
    assert.equal(result.status, 202);
    assert.equal(result.clear_results.length, 1);
    assert.equal(result.clear_results[0].transport_uncertain, true);
    assert.equal((await f.db.get('SELECT sync_version FROM irrigation_policies WHERE policy_uuid=?', [POLICY])).sync_version, 5);
    assert.equal((await f.db.get('SELECT user_id,irrigation_zone_id FROM devices WHERE UPPER(deveui)=UPPER(?)', [EUI])).user_id, null);
  } finally {
    f.cleanup();
  }
});

test('device assignment retires only source policies that lose the moved device', async () => {
  const f = await tempDb();
  try {
    const at = '2026-10-19T00:00:00.000Z';
    await f.db.run(
      "INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,timezone,zone_uuid,sync_version) VALUES (1,'Source',1,?,?, 'UTC','zone-source',1), (2,'Target',1,?,?, 'UTC','zone-target',1)",
      [at, at, at, at]
    );
    await f.db.run('UPDATE devices SET irrigation_zone_id=2, updated_at=? WHERE UPPER(deveui)=UPPER(?)', [at, EUI]);
    await f.db.run(
      "INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES ('0016C001F10000AA','Source sensor','KIWI_SENSOR',1,1,?,?)",
      [at, at]
    );
    const sourceJson = JSON.stringify({ kind: 'SWT', sources: [{ device_eui: '0016C001F10000AA', channel: 'swt_1' }] });
    for (const [policyUuid, zoneUuid] of [['policy-source', 'zone-source'], ['policy-target', 'zone-target']]) {
      await f.db.run(
        "INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled,observation_window_minutes,min_interval_minutes,max_daily_minutes,delivery_settings_json,sync_version,created_at,updated_at) VALUES (?,?,?,'UTC',1,60,60,240,'{}',1,?,?)",
        [policyUuid, zoneUuid, sourceJson, at, at]
      );
    }
    await f.db.run(
      "INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,label,weekdays_mask,start_time,duration_minutes,timezone,enabled,sync_version,created_at,updated_at,condition_policy_uuid) VALUES ('schedule-target',?,'WEEKLY','Target',127,'06:00',10,'UTC',1,1,?,?,?)",
      [EUI, at, at, 'policy-target']
    );

    const result = await lifecycle.applyLifecycleMutation({
      db: f.db,
      operation: 'device_assign',
      deviceEui: '0016C001F10000AA',
      zoneId: 2,
      gatewayDeviceEui: '0016C001F10000FF',
      now: '2026-10-19T07:00:00.000Z',
    });
    assert.equal(result.status, 200);
    assert.deepEqual(result.changed_policies.sort(), ['policy-source']);
    assert.equal((await f.db.get("SELECT enabled FROM irrigation_policies WHERE policy_uuid='policy-source'")).enabled, 0);
    assert.equal((await f.db.get("SELECT enabled FROM irrigation_policies WHERE policy_uuid='policy-target'")).enabled, 1);
    const schedule = await f.db.get("SELECT enabled,deleted_at,condition_policy_uuid FROM valve_schedules WHERE schedule_uuid='schedule-target'");
    assert.equal(schedule.enabled, 1);
    assert.equal(schedule.deleted_at, null);
    assert.equal(schedule.condition_policy_uuid, 'policy-target');
    assert.equal((await f.db.get("SELECT irrigation_zone_id FROM devices WHERE deveui='0016C001F10000AA'")).irrigation_zone_id, 2);
    assert.equal(result.clear_results.length, 0);
  } finally {
    f.cleanup();
  }
});

// S6 (owner decision 2026-10-22): the lifecycle service owns unclaim on both paths and reports
// W1's AUTH-09 cleanup outcome. Same keys and vocabulary as osi-valve-control
// runUnclaimCleanup; a clear prepared for the next snapshot is clearing_scheduled.
const CLEANUP_KEYS = ['attempted', 'clearing_downlinks_sent', 'device_eui', 'final', 'in_flight_cancel', 'in_flight_cancel_error',
  'may_still_hold_plan', 'outcome', 'plan_clear_confirmed', 'reason', 'schedules_cleared', 'whole_queue_flushed'];

test('unclaim cleanup outcome: a programmed valve reports clearing_scheduled, never a confirmed clear', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: '0016C001F1000002', now: '2026-10-19T03:00:00.000Z',
    });
    assert.equal(result.schedules_cleared, 1);
    const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: result });
    assert.deepEqual(Object.keys(cleanup).sort(), CLEANUP_KEYS);
    assert.equal(cleanup.outcome, 'clearing_scheduled');
    assert.equal(cleanup.attempted, true);
    assert.equal(cleanup.device_eui, EUI);
    assert.equal(cleanup.schedules_cleared, 1);
    assert.equal(cleanup.may_still_hold_plan, true);
    assert.equal(cleanup.plan_clear_confirmed, false);
    assert.equal(cleanup.clearing_downlinks_sent, 0, 'no transport here: the clear waits for the snapshot emitter');
  } finally {
    f.cleanup();
  }
});

test('unclaim cleanup outcome: a valve with nothing programmed still schedules the scheduler stop (#877)', async () => {
  const f = await tempDb();
  try {
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: '0016C001F1000002', now: '2026-10-19T03:00:00.000Z',
    });
    assert.equal(result.clears.length, 1);
    assert.deepEqual(result.clears[0].rows.map((row) => [row.purpose, row.fport, row.payload_hex]), [['SCHEDULER_STATUS', 21, '32']]);
    const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: result });
    assert.equal(cleanup.outcome, 'clearing_scheduled');
    assert.equal(cleanup.attempted, true);
    assert.equal(cleanup.schedules_cleared, 0);
    assert.equal(cleanup.clearing_downlinks_sent, 0);
    assert.equal(cleanup.may_still_hold_plan, true, 'a plan set another way cannot be ruled out until the stop is acknowledged');
    assert.equal(cleanup.plan_clear_confirmed, false);
  } finally {
    f.cleanup();
  }
});

test('unclaim cleanup outcome: sensors, refusals, unknown devices and failures use the W1 vocabulary', () => {
  const sensor = lifecycle.unclaimValveCleanup({ deviceEui: 'DENDRO1', mutation: { device: { deveui: 'DENDRO1', type_id: 'DRAGINO_LSN50' }, clears: [] } });
  assert.deepEqual(Object.keys(sensor).sort(), CLEANUP_KEYS);
  assert.equal(sensor.outcome, 'not_applicable');
  assert.equal(sensor.reason, 'not_a_valve');
  assert.equal(sensor.may_still_hold_plan, false);
  assert.equal(sensor.attempted, false);

  const unknown = lifecycle.unclaimValveCleanup({ deviceEui: EUI, refused: { code: 'device_not_found' } });
  assert.equal(unknown.outcome, 'not_applicable');
  assert.equal(unknown.reason, 'not_found');
  assert.equal(unknown.may_still_hold_plan, null);

  const stale = lifecycle.unclaimValveCleanup({ deviceEui: EUI, refused: { code: 'stale_sync_version' } });
  assert.deepEqual(Object.keys(stale).sort(), CLEANUP_KEYS);
  assert.equal(stale.outcome, 'not_attempted');
  assert.equal(stale.reason, 'stale_sync_version');
  assert.equal(stale.attempted, false);
  assert.equal(stale.plan_clear_confirmed, false);

  const failed = lifecycle.unclaimValveCleanup({ deviceEui: EUI, error: new Error('disk I/O error'), mutation: { device: { deveui: EUI, type_id: 'STREGA_VALVE' } } });
  assert.deepEqual(Object.keys(failed).sort(), CLEANUP_KEYS);
  assert.equal(failed.outcome, 'failed');
  assert.equal(failed.reason, 'error: disk I/O error');
  assert.equal(failed.attempted, true);
  assert.equal(failed.may_still_hold_plan, true);
});

test('unclaim cleanup outcome: a sent clear counts its downlinks and its queue flush', () => {
  const mutation = {
    device: { deveui: EUI, type_id: 'STREGA_VALVE' },
    schedules_cleared: 2,
    clears: [{ device_eui: EUI, revision: 3 }],
    clear_results: [{ sent: 7, revision: 3, flush: { ok: true, flush_id: 'f1' }, readiness: { state: 'PENDING', reason: 'awaiting_clear_ack' } }],
  };
  const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation });
  assert.equal(cleanup.outcome, 'clearing_scheduled');
  assert.equal(cleanup.clearing_downlinks_sent, 7);
  assert.equal(cleanup.whole_queue_flushed, true);
  assert.equal(cleanup.may_still_hold_plan, true);

  const skipped = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: { ...mutation, clear_results: [{ sent: 0, revision: 3, flush: { ok: true, skipped: true, phase: 'SKIPPED_ACTIVE_OWNER' }, blocked: true }] } });
  assert.equal(skipped.whole_queue_flushed, false);
  assert.equal(skipped.outcome, 'clearing_scheduled', 'the durable clear intent is retried on the next snapshot');
  assert.equal(skipped.reason, 'clear_waits_for: SKIPPED_ACTIVE_OWNER');
});

// Owner decision 2026-10-22: the unclaim cancels queued opens (D19(a) path), never sends a CLOSE,
// lets a running open run out, and in_flight_cancel reports what happened.
async function insertOpen(f, id, state, transport) {
  await f.db.run("INSERT INTO valve_actuation_expectations(expectation_id, device_eui, commanded_at, commanded_duration_seconds, expected_close_at, volume_source, reconciliation_state, trigger, created_at, transport_json) VALUES (?, ?, '2026-10-19T02:50:00.000Z', 900, '2026-10-19T03:05:00.000Z', 'unknown', ?, 'manual', '2026-10-19T02:50:00.000Z', ?)",
    [id, EUI, state, transport ? JSON.stringify(transport) : null]);
}

function recordingTransport(queue) {
  const calls = { flush: 0, enqueued: [] };
  return {
    calls,
    getDeviceQueue: async () => queue,
    flushDeviceQueue: async () => { calls.flush += 1; return {}; },
    enqueueDownlink: async (item) => { calls.enqueued.push(item); return { id: 'q-' + calls.enqueued.length }; },
  };
}

// Owner decision 2026-10-24 (fail closed, Codex P1 on PR #515): the D19(a) flush stops a queued
// open, but the pre-flush read cannot prove it was not delivered, so the cancel is handed_off and
// the open stays observed (and keeps the valve fenced) until its bounded duration has passed.
test('unclaim with a queued open flushes it through D19(a) and reports in_flight_cancel handed_off', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    await insertOpen(f, 'e-queued', 'PENDING_OBSERVATION', { phase: 'ACCEPTED', queue_id: 'q-open', attempted_at: '2026-10-19T02:50:00.100Z' });
    const transport = recordingTransport([{ id: 'q-open', fPort: 2, data: 'QQ8=', isPending: false }]);
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: '0016C001F1000002', transport, now: '2026-10-19T03:00:00.000Z',
    });
    assert.equal(result.in_flight_cancel.state, 'handed_off', JSON.stringify(result.in_flight_cancel));
    assert.equal((await f.db.get("SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id='e-queued'")).reconciliation_state, 'PENDING_OBSERVATION');
    const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: result });
    assert.equal(cleanup.in_flight_cancel, 'handed_off');
    assert.equal(cleanup.whole_queue_flushed, true);
    assert.equal(cleanup.outcome, 'clearing_scheduled');
    assert.match(cleanup.reason, /queued_open_may_have_been_sent/);
    assert.equal(cleanup.may_still_hold_plan, true);
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 1), 'no CLOSE (or any valve action) is ever enqueued');
  } finally {
    f.cleanup();
  }
});

test('unclaim during a running open sends no CLOSE, leaves the open bounded and says so', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    await insertOpen(f, 'e-run', 'OBSERVED_RUNNING', { phase: 'ACCEPTED', queue_id: 'q-open', attempted_at: '2026-10-19T02:50:00.100Z' });
    const transport = recordingTransport([]);
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: '0016C001F1000002', transport, now: '2026-10-19T03:00:00.000Z',
    });
    assert.equal(result.in_flight_cancel.state, 'already_running');
    assert.equal(result.in_flight_cancel.results[0].expected_close_at, '2026-10-19T03:05:00.000Z');
    const row = await f.db.get("SELECT reconciliation_state, commanded_duration_seconds FROM valve_actuation_expectations WHERE expectation_id='e-run'");
    assert.equal(row.reconciliation_state, 'OBSERVED_RUNNING', 'the bounded open runs out on its own');
    assert.equal(row.commanded_duration_seconds, 900);
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 1), 'no CLOSE is ever enqueued');
    const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: result });
    assert.equal(cleanup.in_flight_cancel, 'already_running');
    assert.match(cleanup.reason, /open_running: closes by itself at 2026-10-19T03:05:00.000Z/);
    assert.equal(cleanup.may_still_hold_plan, true);
  } finally {
    f.cleanup();
  }
});

test('unclaim without a transport reports the in-flight cancel as not attempted', async () => {
  const f = await tempDb();
  try {
    await insertOpen(f, 'e-queued', 'PENDING_OBSERVATION', { phase: 'ACCEPTED', queue_id: 'q-open', attempted_at: '2026-10-19T02:50:00.100Z' });
    const result = await lifecycle.applyLifecycleMutation({
      db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: '0016C001F1000002', now: '2026-10-19T03:00:00.000Z',
    });
    const cleanup = lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation: result });
    assert.equal(cleanup.in_flight_cancel, 'not_attempted');
    assert.equal(cleanup.in_flight_cancel_error, 'transport_unavailable');
    assert.match(cleanup.reason, /in_flight_cancel_not_attempted: transport_unavailable/);
    assert.equal((await f.db.get("SELECT reconciliation_state FROM valve_actuation_expectations WHERE expectation_id='e-queued'")).reconciliation_state, 'PENDING_OBSERVATION');
  } finally {
    f.cleanup();
  }
});

test('unclaim cleanup outcome: final is true unless the caller marks a commit-time outcome provisional', () => {
  const mutation = { device: { deveui: EUI, type_id: 'STREGA_VALVE' }, clears: [], schedules_cleared: 0 };
  assert.equal(lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation }).final, true);
  assert.equal(lifecycle.unclaimValveCleanup({ deviceEui: EUI, mutation, final: false }).final, false);
  assert.equal(lifecycle.unclaimValveCleanup({ deviceEui: EUI, refused: { code: 'stale_sync_version' } }).final, true);
});

// R19 finding 1 (release review of PR #515): a lifecycle clear that cannot be sent at commit
// (flush failed, or no transport) must stay pending, and the 60-second valve tick must send it
// once ChirpStack answers -- exactly once, and only rows that were never attempted.
const workers = require('../osi-valve-control/workers');

function downTransport() {
  const fail = () => Promise.reject(Object.assign(new Error('chirpstack_transport_unavailable'), { code: 'transport_unavailable' }));
  return { getDeviceQueue: fail, flushDeviceQueue: fail, enqueueDownlink: fail };
}

function upTransport() {
  const calls = { enqueued: [], flushes: 0 };
  return {
    calls,
    getDeviceQueue: async () => [],
    flushDeviceQueue: async () => { calls.flushes += 1; return {}; },
    enqueueDownlink: async (item) => { calls.enqueued.push(item); return { id: 'q-' + calls.enqueued.length }; },
  };
}

async function seedFixedSchedule(f) {
  await f.db.run("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,enabled,sync_version) VALUES (?,?,'WEEKLY',127,'06:00',30,'UTC',1,1)", ['11111111-1111-4111-8111-111111111111', EUI]);
}

async function tickThrice(f, transport, startMs) {
  workers._resetHousekeepingForTests();
  for (let i = 1; i <= 3; i += 1) {
    await workers.runValveTick({ db: f.db, now: new Date(startMs + i * 10 * 60000), appId: 'app', transport, warn: () => {} });
  }
}

test('R19-1: an unclaim clear whose flush failed is sent by the valve tick once ChirpStack answers, exactly once', async () => {
  const f = await tempDb();
  try {
    await seedFixedSchedule(f);
    const now = Date.parse('2026-10-24T10:00:00.000Z');
    const result = await lifecycle.applyLifecycleMutation({ db: f.db, operation: 'device_unclaim', deviceEui: EUI, gatewayDeviceEui: 'AABBCCDDEEFF0011', actor: { user_id: 1 }, transport: downTransport(), now: new Date(now).toISOString() });
    assert.ok(result.clears && result.clears.length === 1, 'the unclaim prepared one clear');
    const control = JSON.parse((await f.db.get('SELECT conditional_control_json c FROM valve_settings WHERE device_eui=?', [EUI])).c);
    const required = control.required_push_ids;
    assert.ok(required.length > 0);
    const up = upTransport();
    await tickThrice(f, up, now);
    assert.equal(up.calls.enqueued.length, required.length, 'every required clear row is sent once');
    assert.ok(up.calls.enqueued.every((item) => Number(item.fPort) !== 1), 'never a CLOSE');
    const rows = await f.db.all('SELECT push_id, transport_json FROM valve_schedule_pushes WHERE push_id IN (' + required.map(() => '?').join(',') + ')', required);
    assert.ok(rows.every((row) => JSON.parse(row.transport_json).phase === 'ACCEPTED'), 'all required rows were handed to ChirpStack');
  } finally {
    f.cleanup();
  }
});

test('R19-1: a zone_delete clear prepared without a transport is sent by the valve tick', async () => {
  const f = await tempDb();
  try {
    await seedPolicy(f);
    const now = Date.parse('2026-10-24T10:00:00.000Z');
    const result = await lifecycle.applyLifecycleMutation({ db: f.db, operation: 'zone_delete', zoneId: 1, actor: { user_id: 1 }, now: new Date(now).toISOString() });
    assert.ok(result.clears && result.clears.length === 1, 'the zone deletion prepared one clear: ' + JSON.stringify(result.clears));
    const control = JSON.parse((await f.db.get('SELECT conditional_control_json c FROM valve_settings WHERE device_eui=?', [EUI])).c);
    const up = upTransport();
    await tickThrice(f, up, now);
    assert.equal(up.calls.enqueued.length, control.required_push_ids.length, 'the clear goes out once');
  } finally {
    f.cleanup();
  }
});

// Found by the council on #631 in the real runtime. irrigation_zone_id is UNIQUE, so a zone has one
// schedule row for good. v0.8.1 saved with INSERT ... ON CONFLICT(irrigation_zone_id) DO UPDATE ...
// deleted_at = NULL and so revived a soft-deleted row; a plain INSERT fails on the constraint.
async function zoneWithSoftDeletedSchedule(f, version) {
  await f.db.run("INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,timezone,zone_uuid,sync_version) VALUES (1,'Lifecycle zone',1,?,?, 'UTC','zone-lifecycle-test',1)", ['2026-10-19T00:00:00.000Z', '2026-10-19T00:00:00.000Z']);
  await f.db.run(
    "INSERT INTO irrigation_schedules(irrigation_zone_id,trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,deleted_at,created_at,updated_at) VALUES (1,'SWT_WM1',40,20,0,'proportional',?,?,?,?)",
    [version, '2026-10-19T02:00:00.000Z', '2026-10-18T00:00:00.000Z', '2026-10-19T02:00:00.000Z']
  );
}
const REVIVE_PATCH = { trigger_metric: 'SWT_WM2', threshold_kpa: 25, duration_minutes: 10, enabled: 1, response_mode: 'proportional' };
const scheduleRows = async (f) => (await f.db.all('SELECT trigger_metric,threshold_kpa,duration_minutes,enabled,response_mode,sync_version,deleted_at,created_at,updated_at FROM irrigation_schedules WHERE irrigation_zone_id=1')).map((row) => ({ ...row }));

test('a schedule save on a zone that holds a soft-deleted schedule row revives that row, as v0.8.1 did', async () => {
  const f = await tempDb();
  try {
    await zoneWithSoftDeletedSchedule(f, 4);
    const result = await lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, now: '2026-10-19T04:00:00.000Z' });
    assert.equal(result.managed, false);
    assert.deepEqual(await scheduleRows(f), [{
      trigger_metric: 'SWT_WM2', threshold_kpa: 25, duration_minutes: 10, enabled: 1, response_mode: 'proportional',
      sync_version: 5, deleted_at: null, created_at: '2026-10-18T00:00:00.000Z', updated_at: '2026-10-19T04:00:00.000Z',
    }], 'one row, revived, one version above the soft-deleted one');
    assert.equal(result.schedule.sync_version, 5);
  } finally {
    f.cleanup();
  }
});

test('a cloud schedule command revives a soft-deleted schedule row at the version it names', async () => {
  const f = await tempDb();
  try {
    await zoneWithSoftDeletedSchedule(f, 4);
    await lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, syncVersion: 6, now: '2026-10-19T04:00:00.000Z' });
    const rows = await scheduleRows(f);
    assert.equal(rows.length, 1);
    assert.equal(rows[0].deleted_at, null);
    assert.equal(rows[0].sync_version, 6);
    assert.equal(rows[0].threshold_kpa, 25);
  } finally {
    f.cleanup();
  }
});

test('a cloud schedule command older than the soft-deleted schedule row is refused as stale and changes nothing', async () => {
  const f = await tempDb();
  try {
    await zoneWithSoftDeletedSchedule(f, 4);
    const before = await scheduleRows(f);
    await assert.rejects(
      lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, syncVersion: 2, now: '2026-10-19T04:00:00.000Z' }),
      (error) => error && error.code === 'stale_sync_version' && Number(error.statusCode || error.status) === 409
    );
    assert.deepEqual(await scheduleRows(f), before);
  } finally {
    f.cleanup();
  }
});

// Sol's review 2, finding 8. The soft-deleted row's version already stands for "deleted" at the
// cloud. A command that names the same version with a live schedule would put two different
// contents at one version, which the cloud rejects (equal_version_payload_conflict).
const outboxEvents = async (f) => (await f.db.all('SELECT op, sync_version FROM sync_outbox ORDER BY rowid')).map((row) => ({ ...row }));
async function linkedZoneWithSoftDeletedSchedule(f, version) {
  await linkCloud(f.db);
  await zoneWithSoftDeletedSchedule(f, version);
  await f.db.run('DELETE FROM sync_outbox');
}

test('a cloud schedule command at the version of the soft-deleted schedule row is refused with 409; row and outbox stay as they are', async () => {
  const f = await tempDb();
  try {
    await linkedZoneWithSoftDeletedSchedule(f, 4);
    const before = await scheduleRows(f);
    await assert.rejects(
      lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, syncVersion: 4, now: '2026-10-19T04:00:00.000Z' }),
      (error) => error && error.code === 'version_conflict' && Number(error.statusCode || error.status) === 409
    );
    assert.deepEqual(await scheduleRows(f), before, 'the row is still soft-deleted at version 4');
    assert.deepEqual(await outboxEvents(f), [], 'nothing goes to the cloud');
  } finally {
    f.cleanup();
  }
});

test('a cloud schedule command below the version of the soft-deleted schedule row leaves the outbox empty', async () => {
  const f = await tempDb();
  try {
    await linkedZoneWithSoftDeletedSchedule(f, 4);
    await assert.rejects(
      lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, syncVersion: 3, now: '2026-10-19T04:00:00.000Z' }),
      (error) => error && error.code === 'stale_sync_version' && Number(error.statusCode || error.status) === 409
    );
    assert.deepEqual(await outboxEvents(f), []);
  } finally {
    f.cleanup();
  }
});

test('a cloud schedule command above the version of the soft-deleted schedule row revives it once; the same command again is a replay', async () => {
  const f = await tempDb();
  try {
    await linkedZoneWithSoftDeletedSchedule(f, 4);
    const input = { db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, syncVersion: 5, now: '2026-10-19T04:00:00.000Z' };
    const first = await lifecycle.applyLifecycleMutation(input);
    assert.notEqual(first.replayed, true);
    const revived = await scheduleRows(f);
    assert.equal(revived.length, 1);
    assert.equal(revived[0].deleted_at, null);
    assert.equal(revived[0].sync_version, 5, 'one above the soft-deleted version is enough');
    assert.deepEqual(await outboxEvents(f), [{ op: 'SCHEDULE_UPSERTED', sync_version: 5 }]);
    const again = await lifecycle.applyLifecycleMutation(input);
    assert.equal(again.replayed, true);
    assert.deepEqual(await scheduleRows(f), revived, 'the replay changes nothing');
    assert.deepEqual(await outboxEvents(f), [{ op: 'SCHEDULE_UPSERTED', sync_version: 5 }], 'and sends nothing more');
  } finally {
    f.cleanup();
  }
});

test('a local schedule save on a soft-deleted schedule row goes one version above it and sends one event', async () => {
  const f = await tempDb();
  try {
    await linkedZoneWithSoftDeletedSchedule(f, 4);
    await lifecycle.applyLifecycleMutation({ db: f.db, operation: 'legacy_schedule_write', zoneId: 1, patch: REVIVE_PATCH, now: '2026-10-19T04:00:00.000Z' });
    assert.equal((await scheduleRows(f))[0].sync_version, 5);
    assert.deepEqual(await outboxEvents(f), [{ op: 'SCHEDULE_UPSERTED', sync_version: 5 }]);
  } finally {
    f.cleanup();
  }
});

// #877: removing a STREGA valve (local delete or cloud unclaim) deactivates its scheduler
// (fPort 21, ASCII '2') before the plan clears, and an empty schedule table still sends the
// deactivate: the valve may hold a program this gateway never stored. Only the removed valve
// gets it. A clear that could not reach ChirpStack stays unattempted and is sent by the valve
// tick; an UNKNOWN frame is never replayed; any proven pre-acceptance rejection rebuilds the
// whole revision after the backoff. clearing_downlinks_sent counts frames ChirpStack accepted.
const valveStore = require('../osi-valve-control/store');
const valvePush = require('../osi-valve-control/push');
const { facade: valveFacade } = require('../osi-valve-control/test-helpers');
const { DatabaseSync } = require('node:sqlite');

const REMOVAL_AT = '2026-10-19T12:00:00.000Z';
const SECOND_VALVE = '0016C001F1000003';
const SENSOR = 'A840410000000001';
const EMPTY_GEN1_DAY = 'FF'.repeat(24);
const PLAN_PURPOSES_877 = { GEN1: Array(7).fill('WEEKDAY_PLAN'), GEN2: ['DAYMASK_PLAN'] };

function minutesAfter(iso, minutes) { return new Date(Date.parse(iso) + minutes * 60000); }
// dispatch stamps attempted_at with the wall clock, so an ACK must come after it.
function ackInstant() { return new Date(Date.now() + 1000).toISOString(); }

function wireFrames(items) {
  return items.map((item) => ({ devEui: item.devEui, fPort: Number(item.fPort), hex: Buffer.from(item.data, 'base64').toString('hex').toUpperCase() }));
}

function removalFrames(eui, generation, { plan = true, status = true } = {}) {
  const frames = status ? [{ devEui: eui, fPort: 21, hex: '32' }] : [];
  if (!plan) return frames;
  if (generation === 'GEN2') return frames.concat([{ devEui: eui, fPort: 25, hex: '80' }]);
  return frames.concat(Array.from({ length: 7 }, (_, day) => ({ devEui: eui, fPort: 14 + day, hex: EMPTY_GEN1_DAY })));
}

function preacceptanceRejection(grpcCode = 3) {
  return Object.assign(new Error('rejected before acceptance'), { provenance: 'chirpstack_enqueue_preacceptance', grpcCode, step: 'enqueueDownlink' });
}

function unknownOutcome(grpcCode = 14) {
  return Object.assign(new Error('RPC outcome unknown'), { provenance: 'post_start_unknown', grpcCode, step: 'enqueueDownlink' });
}

// A recording ChirpStack client whose n-th enqueue (1-based) answers as `plan(n)` says:
// 'ok' (a queue id), or an Error to throw.
function scriptedTransport(plan = () => 'ok') {
  const calls = { flush: 0, enqueued: [], attempts: 0 };
  return {
    calls,
    getDeviceQueue: async () => [],
    flushDeviceQueue: async () => { calls.flush += 1; return {}; },
    enqueueDownlink: async (item) => {
      calls.attempts += 1;
      const outcome = plan(calls.attempts);
      if (outcome instanceof Error) throw outcome;
      calls.enqueued.push(item);
      return { id: 'q-' + calls.attempts };
    },
  };
}

async function unclaimValve(db, transport, { deviceEui = EUI, at = REMOVAL_AT } = {}) {
  const result = await lifecycle.applyLifecycleMutation({ db, operation: 'device_unclaim', deviceEui, gatewayDeviceEui: '0016C001F1000002', transport, now: at });
  return { result, cleanup: lifecycle.unclaimValveCleanup({ deviceEui, mutation: result }) };
}

async function currentClear(db, eui = EUI) {
  const control = await valveStore.conditionalControl(db, eui);
  const ids = Array.isArray(control.required_push_ids) ? control.required_push_ids : [];
  const found = ids.length ? await db.all('SELECT * FROM valve_schedule_pushes WHERE push_id IN (' + ids.map(() => '?').join(',') + ')', ids) : [];
  const byId = new Map(found.map((row) => [row.push_id, row]));
  return { control, rows: ids.map((id) => byId.get(id)) };
}

function phaseOf(row) {
  const parsed = row && row.transport_json ? JSON.parse(row.transport_json) : {};
  return parsed.phase == null ? null : parsed.phase;
}

async function statusRows(db, eui) {
  return db.all("SELECT push_id FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose='SCHEDULER_STATUS'", [eui]);
}

async function withGeneration(f, generation) {
  await valveStore.upsertSettings(f.db, EUI, { strega_generation: generation });
}

async function insertOwner(db, state) {
  await db.run("INSERT INTO valve_actuation_expectations(expectation_id,device_eui,commanded_at,commanded_duration_seconds,expected_close_at,volume_source,created_at,reconciliation_state,trigger) VALUES ('owner-877',?,?,600,?,'unknown',?,?,'manual')",
    [EUI, REMOVAL_AT, '2026-10-19T12:10:00.000Z', REMOVAL_AT, state]);
}

function reopen(f) {
  try { f.raw.close(); } catch (_) { /* closed */ }
  return valveFacade(new DatabaseSync(f.path));
}

for (const generation of ['GEN1', 'GEN2']) {
  test(`#877 ${generation}: unclaiming a programmed valve deactivates its scheduler first, then clears the plan; every frame is accepted`, async () => {
    const f = await tempDb();
    try {
      await seedFixedSchedule(f);
      await withGeneration(f, generation);
      const transport = scriptedTransport();
      const { result, cleanup } = await unclaimValve(f.db, transport);
      assert.deepEqual(wireFrames(transport.calls.enqueued), removalFrames(EUI, generation));
      const total = generation === 'GEN2' ? 2 : 8;
      assert.equal(result.clear_results[0].sent, total);
      assert.equal(cleanup.clearing_downlinks_sent, total);
      assert.equal(cleanup.outcome, 'clearing_scheduled');
      assert.equal(cleanup.may_still_hold_plan, true);
      assert.equal(cleanup.plan_clear_confirmed, false);
      const { control, rows } = await currentClear(f.db);
      assert.equal(control.mode, 'LIFECYCLE_CLEAR');
      assert.deepEqual(rows.map((row) => row.purpose), ['SCHEDULER_STATUS'].concat(PLAN_PURPOSES_877[generation]));
      assert.equal(rows[0].payload_hex, '32');
      assert.ok(rows.every((row) => JSON.parse(row.transport_json).lifecycle_clear_revision === control.desired_revision), 'every required row carries the revision marker');
      assert.ok(rows.every((row) => phaseOf(row) === 'ACCEPTED'));
      assert.equal((await f.db.get('SELECT COUNT(*) AS n FROM valve_actuation_expectations')).n, 0, 'removal creates no actuation');
      const tick = await valvePush.emitPendingClears({ db: f.db, transport, now: minutesAfter(REMOVAL_AT, 60) });
      assert.equal(tick.sent, 0, 'an accepted removal is not repeated by the tick');
      assert.equal(transport.calls.attempts, total);
    } finally {
      f.cleanup();
    }
  });

  test(`#877 ${generation}: unclaiming a valve with no stored schedule still deactivates its scheduler`, async () => {
    const f = await tempDb();
    try {
      await withGeneration(f, generation);
      const transport = scriptedTransport();
      const { cleanup } = await unclaimValve(f.db, transport);
      assert.deepEqual(wireFrames(transport.calls.enqueued), removalFrames(EUI, generation, { plan: false }));
      assert.equal(cleanup.outcome, 'clearing_scheduled');
      assert.equal(cleanup.clearing_downlinks_sent, 1);
      assert.equal(cleanup.may_still_hold_plan, true);
      const { rows } = await currentClear(f.db);
      assert.deepEqual(rows.map((row) => [row.purpose, row.fport, row.payload_hex]), [['SCHEDULER_STATUS', 21, '32']]);
    } finally {
      f.cleanup();
    }
  });
}

test('#877: zone and policy changes, a sensor unclaim and other valves get no deactivate frame', async () => {
  const unassign = await tempDb();
  try {
    await seedPolicy(unassign);
    const transport = scriptedTransport();
    await lifecycle.applyLifecycleMutation({ db: unassign.db, operation: 'device_unassign', deviceEui: EUI, zoneId: 1, transport, now: REMOVAL_AT });
    assert.equal(transport.calls.enqueued.length, 7, 'zone unassignment clears the plan');
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 21));
    assert.equal((await statusRows(unassign.db, EUI)).length, 0);
  } finally {
    unassign.cleanup();
  }

  const zoneDelete = await tempDb();
  try {
    await seedPolicy(zoneDelete);
    const transport = scriptedTransport();
    await lifecycle.applyLifecycleMutation({ db: zoneDelete.db, operation: 'zone_delete', zoneId: 1, actor: { user_id: 1 }, transport, now: REMOVAL_AT });
    assert.equal(transport.calls.enqueued.length, 7);
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 21));
    assert.equal((await statusRows(zoneDelete.db, EUI)).length, 0);
  } finally {
    zoneDelete.cleanup();
  }

  const disableAll = await tempDb();
  try {
    await seedPolicy(disableAll);
    const transport = scriptedTransport();
    await lifecycle.applyLifecycleMutation({ db: disableAll.db, operation: 'disable_all', zoneIds: [1], actor: { user_id: 1 }, transport, now: REMOVAL_AT });
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 21));
    assert.equal((await statusRows(disableAll.db, EUI)).length, 0);
  } finally {
    disableAll.cleanup();
  }

  const sensor = await tempDb();
  try {
    await seedPolicy(sensor);
    await sensor.db.run("INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES (?,'Probe','KIWI_SENSOR',1,1,datetime('now'),datetime('now'))", [SENSOR]);
    await sensor.db.run('UPDATE irrigation_policies SET condition_json=? WHERE policy_uuid=?', [JSON.stringify({ kind: 'SWT', threshold_kpa: 10, sources: [{ device_eui: SENSOR, channel: 'swt_1' }] }), POLICY]);
    const transport = scriptedTransport();
    const { result } = await unclaimValve(sensor.db, transport, { deviceEui: SENSOR });
    assert.equal(result.clears.length, 1, 'the valve that lost its source is cleared');
    assert.equal(transport.calls.enqueued.length, 7);
    assert.ok(transport.calls.enqueued.every((item) => Number(item.fPort) !== 21), 'a sensor unclaim never deactivates the valve');
    assert.equal((await statusRows(sensor.db, EUI)).length, 0);
  } finally {
    sensor.cleanup();
  }

  const twoValves = await tempDb();
  try {
    await seedPolicy(twoValves);
    await twoValves.db.run("INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,created_at,updated_at) VALUES (?,'Valve B','STREGA_VALVE',1,1,datetime('now'),datetime('now'))", [SECOND_VALVE]);
    await twoValves.db.run("INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,label,weekdays_mask,start_time,duration_minutes,timezone,enabled,sync_version,created_at,updated_at,condition_policy_uuid) VALUES ('schedule-877-b',?, 'WEEKLY','Conditional',127,'07:00',10,'UTC',1,1,?,?,?)", [SECOND_VALVE, REMOVAL_AT, REMOVAL_AT, POLICY]);
    const transport = scriptedTransport();
    await unclaimValve(twoValves.db, transport);
    const frames = wireFrames(transport.calls.enqueued);
    assert.deepEqual(frames.filter((frame) => frame.devEui === EUI), removalFrames(EUI, 'GEN1'));
    assert.ok(frames.filter((frame) => frame.devEui === SECOND_VALVE).every((frame) => frame.fPort !== 21), 'the other valve keeps its scheduler');
    assert.equal((await statusRows(twoValves.db, SECOND_VALVE)).length, 0);
  } finally {
    twoValves.cleanup();
  }
});

for (const owner of [null, 'OBSERVED_RUNNING', 'PENDING_OBSERVATION']) {
  test(`#877 missing ChirpStack client (${owner || 'idle'}): nothing is attempted or counted; after a restart the tick sends the whole removal once`, async () => {
    const f = await tempDb();
    let db2;
    try {
      await seedFixedSchedule(f);
      if (owner) await insertOwner(f.db, owner);
      const missing = valvePush.lazyTransport(() => { throw new Error('missing config'); });
      const { result, cleanup } = await unclaimValve(f.db, missing);
      assert.equal(result.clear_results[0].sent, 0);
      assert.equal(cleanup.clearing_downlinks_sent, 0);
      const { rows, control } = await currentClear(f.db);
      if (owner === 'PENDING_OBSERVATION') {
        assert.equal(cleanup.in_flight_cancel, 'not_attempted');
        assert.equal(cleanup.in_flight_cancel_error, 'transport_unavailable');
        assert.equal((control.flushes || []).length, 0);
      }
      assert.equal(rows.length, 8);
      assert.deepEqual(rows.map(phaseOf), Array(8).fill(null), 'no attempt is recorded without a client');
      assert.ok(rows.every((row) => row.state === 'QUEUED'));
      db2 = reopen(f);
      const healthy = scriptedTransport();
      const tick = await valvePush.emitPendingClears({ db: db2, transport: healthy, now: minutesAfter(REMOVAL_AT, 60) });
      assert.equal(tick.sent, 8);
      assert.deepEqual(wireFrames(healthy.calls.enqueued), removalFrames(EUI, 'GEN1'));
      const again = await valvePush.emitPendingClears({ db: db2, transport: healthy, now: minutesAfter(REMOVAL_AT, 120) });
      assert.equal(again.sent, 0);
      assert.equal(healthy.calls.attempts, 8, 'no repeat tick after acceptance');
    } finally {
      if (db2) db2.close();
      f.cleanup();
    }
  });
}

test('#877 RPC 14 after a successful flush: UNKNOWN frames are neither counted nor replayed, and a same-revision resend reports uncertainty', async () => {
  const f = await tempDb();
  try {
    await seedFixedSchedule(f);
    const transport = scriptedTransport(() => unknownOutcome(14));
    const { result, cleanup } = await unclaimValve(f.db, transport);
    assert.equal(transport.calls.flush, 1);
    assert.equal(transport.calls.attempts, 8);
    assert.equal(result.clear_results[0].sent, 0);
    assert.equal(result.clear_results[0].attempted, 8, 'attempts stay visible as diagnostics');
    assert.equal(cleanup.clearing_downlinks_sent, 0);
    const { control, rows } = await currentClear(f.db);
    assert.deepEqual(rows.map(phaseOf), Array(8).fill('UNKNOWN'));
    const healthy = scriptedTransport();
    const tick = await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 240) });
    assert.equal(tick.sent, 0);
    assert.equal(healthy.calls.attempts, 0, 'UNKNOWN alone never triggers a retry');
    const resend = await valvePush.retryLifecycleClear({ db: f.db, deviceEui: EUI, transport: healthy, now: minutesAfter(REMOVAL_AT, 240) });
    assert.equal(resend.revision, control.desired_revision);
    assert.equal(healthy.calls.attempts, 0);
    const failure = valvePush.transportFailure(resend);
    assert.ok(failure, 'a resend with only unresolved frames is not a success');
    assert.equal(failure.error, 'transport_uncertain');
  } finally {
    f.cleanup();
  }
});

test('#877 trusted rejection controls: only a proven pre-acceptance rejection is retried, as a whole new revision after the backoff', async () => {
  for (const grpcCode of [3, 16]) {
    const f = await tempDb();
    try {
      await seedFixedSchedule(f);
      const rejecting = scriptedTransport(() => preacceptanceRejection(grpcCode));
      const { cleanup } = await unclaimValve(f.db, rejecting);
      assert.equal(cleanup.clearing_downlinks_sent, 0);
      const first = await currentClear(f.db);
      assert.deepEqual(first.rows.map(phaseOf), Array(8).fill('enqueue_rejected'));
      const healthy = scriptedTransport();
      assert.equal((await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 29) })).sent, 0, 'not before the backoff');
      const tick = await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 30) });
      assert.equal(tick.sent, 8);
      assert.deepEqual(wireFrames(healthy.calls.enqueued), removalFrames(EUI, 'GEN1'));
      const second = await currentClear(f.db);
      assert.notEqual(second.control.desired_revision, first.control.desired_revision);
      assert.equal((await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 90) })).sent, 0);
      assert.equal(healthy.calls.attempts, 8);
    } finally {
      f.cleanup();
    }
  }
  const untrusted = await tempDb();
  try {
    await seedFixedSchedule(untrusted);
    const transport = scriptedTransport(() => Object.assign(new Error('looks like a rejection'), { grpcCode: 3, step: 'enqueueDownlink', provenance: 'post_start_unknown' }));
    await unclaimValve(untrusted.db, transport);
    assert.deepEqual((await currentClear(untrusted.db)).rows.map(phaseOf), Array(8).fill('UNKNOWN'));
    const healthy = scriptedTransport();
    assert.equal((await valvePush.emitPendingClears({ db: untrusted.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 240) })).sent, 0);
    assert.equal(healthy.calls.attempts, 0);
  } finally {
    untrusted.cleanup();
  }
});

test('#877 mixed accepted, rejected and UNKNOWN frames: exact partial count, uncertainty on resend, whole-revision rebuild after a late ACK and a restart', async () => {
  const f = await tempDb();
  let db2;
  try {
    await seedFixedSchedule(f);
    const transport = scriptedTransport((n) => (n <= 2 ? 'ok' : (n === 3 ? preacceptanceRejection(3) : unknownOutcome(14))));
    const { result, cleanup } = await unclaimValve(f.db, transport);
    assert.equal(result.clear_results[0].sent, 2);
    assert.equal(result.clear_results[0].attempted, 8);
    assert.equal(cleanup.clearing_downlinks_sent, 2);
    const first = await currentClear(f.db);
    assert.deepEqual(first.rows.map(phaseOf), ['ACCEPTED', 'ACCEPTED', 'enqueue_rejected', 'UNKNOWN', 'UNKNOWN', 'UNKNOWN', 'UNKNOWN', 'UNKNOWN']);
    const resend = await valvePush.sendPreparedLifecycleClear({ db: f.db, deviceEui: EUI, revision: first.control.desired_revision, transport, now: minutesAfter(REMOVAL_AT, 5) });
    assert.equal(resend.sent, 0);
    assert.equal(transport.calls.attempts, 8, 'the same revision is never replayed');
    assert.ok(valvePush.transportFailure(resend), 'same-revision resend reports the unresolved frames');
    // A late ACK for the accepted Sunday clear.
    const acked = await valveStore.ackPush(f.db, EUI, 'WEEKDAY_PLAN', 14, 0, 1, ackInstant(), {
      verifiedRule: ({ row, status }) => row.purpose === 'WEEKDAY_PLAN' && status === 1 && String(row.payload_hex).toUpperCase() === EMPTY_GEN1_DAY,
      generation: 'GEN1', generationIdentity: 'GEN1',
    });
    assert.equal(acked, 1);
    db2 = reopen(f);
    const healthy = scriptedTransport();
    assert.equal((await valvePush.emitPendingClears({ db: db2, transport: healthy, now: minutesAfter(REMOVAL_AT, 20) })).sent, 0, 'not before the backoff');
    const tick = await valvePush.emitPendingClears({ db: db2, transport: healthy, now: minutesAfter(REMOVAL_AT, 31) });
    assert.equal(tick.sent, 8, 'a proven rejection rebuilds the whole revision, even beside UNKNOWN and accepted frames');
    assert.deepEqual(wireFrames(healthy.calls.enqueued), removalFrames(EUI, 'GEN1'));
    const second = await currentClear(db2);
    assert.notEqual(second.control.desired_revision, first.control.desired_revision);
    assert.equal((await db2.get('SELECT state FROM valve_schedule_pushes WHERE push_id=?', [first.rows[1].push_id])).state, 'ACKED', 'the late ACK stays on the old row');
    assert.equal((await valvePush.emitPendingClears({ db: db2, transport: healthy, now: minutesAfter(REMOVAL_AT, 120) })).sent, 0, 'repeated tick sends nothing');
    assert.equal(healthy.calls.attempts, 8);
  } finally {
    if (db2) db2.close();
    f.cleanup();
  }
});

test('#877 reclaim before the retry stops the stale removal; no frame is sent', async () => {
  const f = await tempDb();
  try {
    await seedFixedSchedule(f);
    await unclaimValve(f.db, scriptedTransport(() => preacceptanceRejection(3)));
    await f.db.run('UPDATE devices SET user_id=1 WHERE UPPER(deveui)=UPPER(?)', [EUI]);
    const healthy = scriptedTransport();
    const tick = await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 60) });
    assert.equal(tick.sent, 0);
    assert.equal(healthy.calls.attempts, 0);
    assert.equal(healthy.calls.flush, 0);
    const control = await valveStore.conditionalControl(f.db, EUI);
    assert.equal(control.lifecycle_clear.state, 'SUPERSEDED');
    assert.equal((await valvePush.emitPendingClears({ db: f.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 120) })).sent, 0);
  } finally {
    f.cleanup();
  }
});

test('#877 recovery keeps the frame set of the revision: an older plan-only clear gains no deactivate, a status-only removal stays status-only', async () => {
  const legacy = await tempDb();
  try {
    await seedPolicy(legacy);
    await lifecycle.applyLifecycleMutation({ db: legacy.db, operation: 'zone_delete', zoneId: 1, actor: { user_id: 1 }, transport: scriptedTransport(() => preacceptanceRejection(3)), now: REMOVAL_AT });
    const healthy = scriptedTransport();
    const tick = await valvePush.emitPendingClears({ db: legacy.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 30) });
    assert.equal(tick.sent, 7);
    assert.deepEqual(wireFrames(healthy.calls.enqueued), removalFrames(EUI, 'GEN1', { status: false }));
    assert.equal((await statusRows(legacy.db, EUI)).length, 0);
  } finally {
    legacy.cleanup();
  }

  const statusOnly = await tempDb();
  try {
    await unclaimValve(statusOnly.db, scriptedTransport(() => preacceptanceRejection(16)));
    const healthy = scriptedTransport();
    const tick = await valvePush.emitPendingClears({ db: statusOnly.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 30) });
    assert.equal(tick.sent, 1);
    assert.deepEqual(wireFrames(healthy.calls.enqueued), removalFrames(EUI, 'GEN1', { plan: false }));
  } finally {
    statusOnly.cleanup();
  }
});

test('#877 after a reclaim, an explicit schedule setup activates the scheduler again', async () => {
  const f = await tempDb();
  try {
    await seedFixedSchedule(f);
    await unclaimValve(f.db, scriptedTransport());
    await f.db.run('UPDATE devices SET user_id=1 WHERE UPPER(deveui)=UPPER(?)', [EUI]);
    await valveStore.insertSchedule(f.db, { schedule_uuid: '22222222-2222-4222-8222-222222222222', device_eui: EUI, kind: 'WEEKLY', weekdays_mask: 1, start_time: '05:00', duration_minutes: 15, timezone: 'UTC', enabled: 1 });
    const transport = scriptedTransport();
    await valvePush.compileAndQueue({ db: f.db, deviceEui: EUI, transport, now: minutesAfter(REMOVAL_AT, 60) });
    await valvePush.emitPendingSnapshots({ db: f.db, transport, now: minutesAfter(REMOVAL_AT, 61), debounceMs: 0 });
    const frames = wireFrames(transport.calls.enqueued);
    assert.deepEqual(frames[0], { devEui: EUI, fPort: 21, hex: '30' }, 'the setup snapshot starts with scheduler ACTIVE');
    assert.equal(frames.length, 8);
    assert.notEqual(frames[1].hex, EMPTY_GEN1_DAY, 'Sunday carries the new window');
    assert.notEqual((await valveStore.conditionalControl(f.db, EUI)).mode, 'LIFECYCLE_CLEAR');
  } finally {
    f.cleanup();
  }
});

test('#877 acknowledgements: the deactivate and plan rows are matched separately; only a verified set is READY', async () => {
  const gen2 = await tempDb();
  try {
    await seedFixedSchedule(gen2);
    await valveStore.upsertSettings(gen2.db, EUI, { strega_generation: 'GEN2' });
    await unclaimValve(gen2.db, scriptedTransport());
    const at = ackInstant();
    assert.equal(await valveStore.ackPush(gen2.db, EUI, 'SCHEDULER_STATUS', 21, null, 2, at), 1, 'GEN2 confirms status 2 for the deactivate');
    let readiness = await valvePush.conditionalReadiness(gen2.db, EUI);
    assert.equal(readiness.ready, false);
    assert.equal(await valveStore.ackPush(gen2.db, EUI, 'DAYMASK_PLAN', 25, null, 1, at, { generation: 'GEN2', generationIdentity: 'GEN2' }), 1);
    readiness = await valvePush.conditionalReadiness(gen2.db, EUI);
    assert.equal(readiness.ready, true);
  } finally {
    gen2.cleanup();
  }

  const gen1 = await tempDb();
  try {
    await seedFixedSchedule(gen1);
    await unclaimValve(gen1.db, scriptedTransport());
    const at = ackInstant();
    assert.equal(await valveStore.ackPush(gen1.db, EUI, 'SCHEDULER_STATUS', 21, null, 0, at), 0, 'an answer with another mode does not confirm the deactivate');
    const verifiedRule = ({ row, status }) => row.purpose === 'WEEKDAY_PLAN' && status === 1 && String(row.payload_hex).toUpperCase() === EMPTY_GEN1_DAY;
    for (let day = 0; day < 7; day += 1) {
      assert.equal(await valveStore.ackPush(gen1.db, EUI, 'WEEKDAY_PLAN', 14 + day, day, 1, at, { verifiedRule, generation: 'GEN1', generationIdentity: 'GEN1' }), 1);
    }
    const { rows } = await currentClear(gen1.db);
    let readiness = await valvePush.conditionalReadiness(gen1.db, EUI);
    assert.equal(readiness.ready, false);
    assert.deepEqual(readiness.missing_push_ids, [rows[0].push_id], 'only the unanswered deactivate keeps the clear pending');
    const healthy = scriptedTransport();
    assert.equal((await valvePush.emitPendingClears({ db: gen1.db, transport: healthy, now: minutesAfter(REMOVAL_AT, 240) })).sent, 0, 'a missing answer triggers no resend');
    assert.equal(await valveStore.ackPush(gen1.db, EUI, 'SCHEDULER_STATUS', 21, null, 2, at), 1, 'GEN1 confirms mode 2 for the deactivate');
    readiness = await valvePush.conditionalReadiness(gen1.db, EUI);
    assert.equal(readiness.ready, true);
  } finally {
    gen1.cleanup();
  }
});
