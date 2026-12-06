'use strict';

const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { ENV } = require('../chirpstack-standin');
const { until } = require('./inputs');
const { schedulerBoot } = require('./clock');

const VALVE = 'A840410000000001';
const SENSOR = 'A840410000000002';
const SECOND_VALVE = 'A840410000000003';
const valveTopic = eui => 'application/synthetic-actuators-app/device/' + eui.toLowerCase() + '/event/up';
const SENSOR_TOPIC = 'application/synthetic-sensors-app/device/' + SENSOR.toLowerCase() + '/event/up';
const ONCE = 'valve-once-tick';
const OPEN = { id: 'history-open', path: '/api/valve/' + VALVE,
  body: { action: 'OPEN_FOR_DURATION', duration_minutes: 2 } };
const historyWindow = { sensor: SENSOR, topic: SENSOR_TOPIC, valve: VALVE,
  request: OPEN.id, release: 'history-writer-release', settled: 'settled' };
const CANCEL = { id: 'manual-cancel', path: '/api/v1/valves/' + VALVE + '/cancel', body: {} };
const SCHEDULE = 'ca010000-0000-4000-8000-000000000001';
const FOLLOWING_SCHEDULE = 'ca010000-0000-4000-8000-000000000003';
const ONCE_FOLLOWING_CASE = 'once-grace-after-previous-intent';
const ONCE_GRACE_MS = 10 * 60 * 1000;
const DISCOVERY_AGE_MS = ONCE_GRACE_MS - 5000;
const DAILY_WRITE_CASES = ['daily-save-writer', 'daily-policy-pause-writer'];
const DAILY_POLICY = 'ca010000-0000-4000-8000-000000000002';
const ONCE_GRACE_CASES = ['once-grace-expired-in-writer', 'once-grace-still-inside'];
const SCHEDULER_CASES = ['scheduler-tie', 'scheduler-tie-open-first', 'scheduler-tie-clock-first'];
const UPLINK_REPLAY_CASES = ['uplink-commit-failure', 'uplink-commit-exhaustion', 'uplink-crash-before-puback'];
const heldAdmissions = name => {
  if (name === 'pre-reservation') return ['manual-cancel'];
  if (DAILY_WRITE_CASES.includes(name)) return ['daily-write'];
  if (name === 'two-valves-cancel-first') return ['cancel-a'];
  if (['two-valves-close-cancel-first', 'two-valves-close-open-first'].includes(name)) {
    return ['cancel-a', 'second-open-a'];
  }
  return [];
};
const heldTieWorker = name => name === 'scheduler-tie-open-first' ? 'valve-clock-tick' :
  name === 'scheduler-tie-clock-first' ? 'daily-schedule-0600' : null;

function seedScenario(db, name, anchor) {
  const at = new Date(anchor).toISOString();
  const device = db.prepare(`INSERT INTO devices(deveui, name, type_id, user_id, irrigation_zone_id, current_state,
    created_at, updated_at, claimed_at) VALUES (?, ?, ?, 110, 110, ?, ?, ?, ?)`);
  if (name === 'ack-history' || SCHEDULER_CASES.includes(name)) {
    device.run(SENSOR, 'Trace sensor', 'KIWI_SENSOR', null, at, at, at);
  }
  if (name.startsWith('two-valves') || DAILY_WRITE_CASES.includes(name) || name === 'uplink-behind-held-a' || UPLINK_REPLAY_CASES.includes(name)) {
    device.run(SECOND_VALVE, 'Second trace valve', 'STREGA_VALVE', 'OPEN', at, at, at);
  }
  if (name === 'uplink-commit-failure' || name === 'uplink-commit-exhaustion') {
    db.prepare("UPDATE devices SET current_state='OPEN' WHERE deveui=?").run(VALVE);
  }
  if (name.startsWith('two-valves')) {
    db.prepare(`INSERT INTO users(id, username, password_hash, user_uuid, role, created_at)
      VALUES (111, 'trace-viewer', 'unused', 'trace-viewer-id', 'viewer', ?)`).run(at);
  }
  if (SCHEDULER_CASES.includes(name)) {
    db.prepare('INSERT INTO device_data(deveui, recorded_at, swt_1, swt_2, swt_3) VALUES (?, ?, 45, 45, 45)').run(SENSOR, at);
    db.prepare(`INSERT INTO irrigation_schedules(irrigation_zone_id, threshold_kpa, duration_minutes, enabled, trigger_metric,
      created_at, updated_at) VALUES (110, 30, 2, 1, 'SWT_AVG', ?, ?)`).run(at, at);
  }
  if (name === 'daily-policy-pause-writer') {
    const zone = db.prepare('SELECT zone_uuid FROM irrigation_zones WHERE id=110').get();
    db.prepare("INSERT INTO irrigation_policies(policy_uuid, zone_uuid, condition_json, timezone) VALUES (?, ?, '{}', 'UTC')")
      .run(DAILY_POLICY, zone.zone_uuid);
  }
  if (name === 'timer-cancel' || name.startsWith('restart-open') || SCHEDULER_CASES.includes(name) ||
      name === 'two-valves-once-cancel' || ONCE_GRACE_CASES.includes(name) || name === ONCE_FOLLOWING_CASE) {
    const planned = SCHEDULER_CASES.includes(name) ? schedulerBoot + 45 * 60000 :
      anchor - (ONCE_GRACE_CASES.includes(name) || name === ONCE_FOLLOWING_CASE ? DISCOVERY_AGE_MS : 1000);
    const schedule = db.prepare(`INSERT INTO valve_schedules(schedule_uuid, device_eui, kind, fire_at, duration_minutes, timezone, once_state,
      created_at, updated_at) VALUES (?, ?, 'ONCE', ?, 2, 'UTC', 'PENDING', ?, ?)`)
    schedule.run(SCHEDULE, VALVE, new Date(planned).toISOString(), at, at);
    if (name === ONCE_FOLLOWING_CASE) schedule.run(FOLLOWING_SCHEDULE, VALVE, new Date(planned).toISOString(), at, at);
  }
}

function historyUplink(index, anchor) {
  return {
    deduplicationId: 'trace-history-' + index,
    time: new Date(anchor - 60000 + index * 1000).toISOString(),
    fCnt: index,
    fPort: 10,
    deviceInfo: {
      devEui: SENSOR.toLowerCase(), applicationId: 'synthetic-sensors-app',
      deviceProfileId: ENV.CHIRPSTACK_PROFILE_KIWI, deviceProfileName: 'KIWI',
    },
    object: {
      port: '10', input5_frequency: 2811 + index, input6_frequency: 667,
      light_intensity: 4259, ambient_temperature: 19 + index / 10, relative_humidity: 70,
      'Battery Status': { level: 3.37, eos_alert: 0 },
    },
  };
}

function anchorExpectation(h, role, row, receipt = row?.queue_id) {
  if (!row) return;
  h.identities[role + '/expectation'] = row.expectation_id;
  if (row.command_id && row.command_id !== row.expectation_id) {
    h.identities[role + '/command'] = row.command_id;
  }
  if (receipt) h.identities[role + '/receipt'] = receipt;
}

async function captureAttempt(h, timeout) {
  await until('held enqueue acknowledgement', h.radio.held, timeout);
  const expectation = h.sql.state().find(e => e.device_eui === VALVE);
  const queue = h.radio.queue(VALVE);
  assert.equal(expectation?.phase, 'ATTEMPTED');
  assert.equal(queue.length, 1);
  anchorExpectation(h, 'open', expectation, queue[0]);
  h.checkpoint('open-held');
  return queue[0];
}

async function timerCancel(h) {
  h.radio.arm('timer-open/enqueue-reply', 'enqueue', VALVE);
  const receipt = await captureAttempt(h, 35000);
  assert(h.runtime(h.side === 'go' ? 'timer-wake' : 'timer-send', ONCE), 'live ONCE wake missing');
  const cancel = h.send(CANCEL);
  await h.waitRuntime('http-entry', CANCEL.id);
  await h.waitRuntime('valve-writer-wait', CANCEL.id);
  assert(h.radio.held() && !cancel.responded && !cancel.error, 'cancel must enter during held enqueue');
  h.checkpoint('product-ingress-overlap');
  h.radio.release();
  await h.finish(cancel);
  await h.settle();
  h.checkpoint('settled');
  h.check('manual cancel settled the actuation', h.sql.state()[0]?.reconciliation_state === 'CANCELLED');
  h.check('manual cancel removed the open receipt', !h.radio.queue(VALVE).includes(receipt));
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
}

async function dailyWrite(h, pause) {
  h.radio.arm('daily-write-a/enqueue-reply', 'enqueue', VALVE);
  const open = h.send({ ...OPEN, id: 'daily-write-held-a' });
  const receipt = await captureAttempt(h);
  const stimulus = { id: 'daily-write', method: 'PUT', path: '/api/irrigation-zones/110/schedule',
    body: { trigger_metric: 'SWT_1', threshold_kpa: 30, duration_minutes: 4, enabled: !pause } };
  const read = () => h.sql.dailyWriteState(110, DAILY_POLICY);
  const start = read();
  assert.deepEqual({ ...start }, { saved: 0, policyEnabled: pause ? 1 : null });
  const write = h.send(stimulus);
  await h.waitRuntime('http-entry', stimulus.id);
  if (h.side === 'node-red') await h.waitRuntime('valve-writer-wait', stimulus.id);
  await waitForReply(write, write.sentMs + B_PROGRESS_LIMIT_MS, 'schedule reply while A is held');
  const during = read();
  const respondedWhileHeld = write.responded;
  assert(h.radio.held() && !open.responded);
  const unrelated = h.send({ id: 'close-with-daily-waiter', path: '/api/valve/' + SECOND_VALVE, body: { action: 'CLOSE' } });
  await waitForReply(unrelated, unrelated.sentMs + B_PROGRESS_LIMIT_MS, 'B CLOSE during the schedule writer wait');
  const bFrame = h.enqueues(SECOND_VALVE)[0]?.effect;
  h.check('B CLOSE completed independently of the schedule writer wait',
    unrelated.responded && unrelated.status === 202 && unrelated.receivedMs - unrelated.sentMs <= B_PROGRESS_LIMIT_MS &&
    h.radio.held() && bFrame?.port === 1 && unrelated.json?.queue_id === bFrame.id && h.sql.target(SECOND_VALVE) === 'CLOSED');
  h.check('daily schedule mutation waited for the zone writer',
    !respondedWhileHeld && during.saved === start.saved && during.policyEnabled === start.policyEnabled);
  if (unrelated.status === 202) {
    const owner = h.sql.state().find(row => row.device_eui === SECOND_VALVE);
    assert.equal(owner?.queue_id, bFrame?.id);
    assert.equal(owner?.command_id, unrelated.json.command_id);
    anchorExpectation(h, 'daily-waiter-b-close', owner);
    await holdCloseBookkeeping(h, unrelated, h.side === 'node-red');
  }
  assert(h.radio.held());
  h.checkpoint('schedule-write-during-held-a', { respondedWhileHeld, state: during });
  h.radio.release();
  if (h.side === 'node-red') {
    await h.waitRuntime('writer-gate-wait', stimulus.id);
    await h.finish(open);
    await until('held A open audit committed before the daily callback', () => h.sql.openAuditCount(VALVE, 2) === 1);
    assert.equal(open.json?.queue_id, receipt);
    h.checkpoint('daily-writer-predecessor-settled', { receipt });
    h.releaseGate('writer-' + stimulus.id);
  }
  await Promise.all([h.finish(open), h.finish(write), h.finish(unrelated)]);
  await h.settle();
  const after = read();
  h.check('daily schedule mutation committed with the original holder still owning its accepted receipt',
    write.status === 200 && (pause ? after.policyEnabled === 0 : after.saved === 1) &&
    open.status === 202 && h.sql.state().some(e => e.queue_id === receipt && e.phase === 'ACCEPTED'));
  h.finding('dailyWriter', { pause, start, during, after, respondedWhileHeld, status: write.status,
    beforeWriter: h.runtimeEvents().filter(e => e.key === stimulus.id), receivedMs: write.receivedMs,
    unrelated: { sentMs: unrelated.sentMs, receivedMs: unrelated.receivedMs, status: unrelated.status, frame: bFrame },
    ...h.radio.timing() });
  h.checkpoint('settled');
}

function valveReport(h, device, bit, fCnt, offset = 0) {
  return {
    deduplicationId: 'trace-valve-report-' + fCnt, time: new Date(h.clock() + offset).toISOString(), fCnt, fPort: 4,
    deviceInfo: { devEui: device.toLowerCase(), deviceProfileName: 'OSI STREGA Valve', applicationId: 'synthetic-actuators-app' },
    object: { Valve: String(bit), Battery: 90, Temperature: 21, Hygrometry: 40 },
  };
}

function reportKey(report) {
  return createHash('sha256').update(JSON.stringify(['strega', ['id', report.deduplicationId]])).digest('hex');
}

function hasReport(snapshot, report, state) {
  const matches = snapshot.history.filter(row => row.uplink_key === reportKey(report) && row.recorded_at === report.time);
  return snapshot.current_state === state && matches.length === 1;
}

async function uplinkBehindA(h) {
  h.radio.arm('a-during-uplink/enqueue-reply', 'enqueue', VALVE);
  const open = h.send({ ...OPEN, id: 'open-a-during-uplink' });
  const receipt = await captureAttempt(h);
  assert.equal(h.sql.reported(SECOND_VALVE), 'OPEN');
  await h.publish(valveTopic(VALVE), valveReport(h, VALVE, 1, 301));
  await h.waitRuntime('mqtt-receipt', valveTopic(VALVE));
  if (h.side === 'go') await h.waitRuntime('valve-writer-wait', 'strega-uplink/' + VALVE);
  else await h.waitRuntime('flow-receive', 'strega-process-fn');

  const sentMs = performance.now();
  await h.publish(valveTopic(SECOND_VALVE), valveReport(h, SECOND_VALVE, 0, 302));
  await h.waitRuntime('mqtt-receipt', valveTopic(SECOND_VALVE));
  let reportedMs;
  const bObserved = () => {
    if (h.sql.reported(SECOND_VALVE) !== 'CLOSED' || h.sql.historyCount(SECOND_VALVE) !== 1) return false;
    reportedMs = performance.now();
    return true;
  };
  try {
    await until('B CLOSED report before releasing A', bObserved, Math.max(0, sentMs + B_PROGRESS_LIMIT_MS - performance.now()));
  } catch (error) {
    if (!error.message.startsWith('timed out waiting for ')) throw error;
  }
  assert(h.radio.held() && !open.responded);
  const during = { observed: reportedMs !== undefined, reportedMs, state: h.sql.reported(SECOND_VALVE),
    history: h.sql.historyCount(SECOND_VALVE) };
  h.checkpoint('uplink-b-during-a-hold', { observed: during.observed, state: during.state, history: during.history });
  h.radio.release();
  await h.finish(open);
  if (!during.observed) await until('B CLOSED report after releasing A', bObserved);
  await h.settle();
  h.check('B recorded the CLOSED uplink and A kept its queue receipt',
    h.sql.reported(SECOND_VALVE) === 'CLOSED' && h.sql.historyCount(SECOND_VALVE) === 1 &&
    h.sql.state().some(row => row.device_eui === VALVE && row.queue_id === receipt));
  h.finding('uplinkProgress', { sentMs, reportedMs, latencyMs: reportedMs - sentMs, boundMs: B_PROGRESS_LIMIT_MS, during,
    ...h.radio.timing(), runtime: h.runtimeEvents().filter(e =>
      e.key === valveTopic(VALVE) || e.key === valveTopic(SECOND_VALVE) || e.key.startsWith('strega-uplink/') ||
      e.key === 'strega-process-fn') });
  h.checkpoint('settled');
}

async function uplinkCommitFailure(h, persistent = false) {
  const failed = valveReport(h, VALVE, 0, 401);
  const other = valveReport(h, SECOND_VALVE, 0, 402);
  const deliveries = (type, connection) => h.mqttEvents().filter(e => e.type === type && e.connection === connection);
  const disconnected = () => deliveries('mqtt-session', 1).some(e => e.id === 'disconnect');
  const initial = h.sql.valveReport(VALVE);
  const key = reportKey(failed);
  h.sql.armReportCommitFault(VALVE, key);
  const beforeHealth = h.side === 'go' ? (await h.settle()).strega_report_dead_letters_total : undefined;
  h.holdReconnect();
  await h.publish(valveTopic(VALVE), failed);
  const sentMs = performance.now();
  await h.publish(valveTopic(SECOND_VALVE), other);
  const failedCommit = () => h.side === 'go' ? h.logIncludes('FOREIGN KEY constraint failed') :
    h.runtimeEvents().some(e => e.kind === 'transaction-commit-error' && e.error.includes('FOREIGN KEY constraint failed'));
  await until('deferred constraint rejects report COMMIT', failedCommit);
  await until('independent B history and CLOSED after the failed report',
    () => hasReport(h.sql.valveReport(SECOND_VALVE), other, 'CLOSED'), B_PROGRESS_LIMIT_MS);
  const bLatencyMs = performance.now() - sentMs;
  const beforeDisconnect = !disconnected();
  const rolledBack = h.sql.valveReport(VALVE);
  const rollbackRows = h.sql.reportFaultRows();
  h.check('failed COMMIT rolled back history and reported state',
    JSON.stringify(rolledBack) === JSON.stringify(initial) && rollbackRows === 0);
  h.check('B committed its own report during the fault window',
    beforeDisconnect && bLatencyMs <= B_PROGRESS_LIMIT_MS && h.sql.historyCount(SECOND_VALVE) === 1);
  if (h.side === 'node-red') {
    await until('oracle PUBACKs failed report and independent successor', () => deliveries('mqtt-puback', 1).length === 2);
    h.dropMQTT();
  } else {
    // A bad candidate may ACK the failed packet and never recycle the
    // connection. Preserve its old-session ACK and finish the replay probe.
    await until('failed report caused disconnect or an erroneous PUBACK', () => disconnected() ||
      deliveries('mqtt-puback', 1).some(e => e.id === failed.deduplicationId));
    if (!disconnected()) h.dropMQTT();
  }
  await until('first MQTT connection disconnected', disconnected);
  const firstACKs = deliveries('mqtt-puback', 1);
  h.check('failed delivery and suffix follow the backend acknowledgement policy',
    h.side === 'go' ? firstACKs.length === 0 :
      JSON.stringify(firstACKs.map(e => e.id)) === JSON.stringify([failed.deduplicationId, other.deduplicationId]));
  h.checkpoint('report-fault-before-reconnect', { rolledBack, rollbackRows, beforeDisconnect });
  if (!persistent) h.sql.clearReportCommitFault();
  h.allowReconnect();
  await until('persistent MQTT session resumed', () => deliveries('mqtt-session', 2).some(e => e.id === 'connect' && e.sessionPresent), 15000);
  if (persistent) {
    const afterFirstRetry = h.side === 'go' && firstACKs.length === 0;
    if (afterFirstRetry) {
      await until('second failure recycled the socket', () => deliveries('mqtt-session', 2).some(e => e.id === 'disconnect'), 15000);
      await until('third session PUBACK after exhaustion', () => deliveries('mqtt-puback', 3).length === 2, 15000);
    }
    const queued = h.mqttEvents().filter(e => e.type === 'mqtt-forward' && e.id === failed.deduplicationId);
    const acknowledgements = h.mqttEvents().filter(e => e.type === 'mqtt-puback');
    const failedACKs = acknowledgements.filter(e => e.id === failed.deduplicationId);
    const faultLog = h.side === 'go' ? h.backendLog().split('\n').filter(line => line.includes('uplink_key=' + key)) : [];
    const retryLog = faultLog.filter(line => line.includes('WARN STREGA report write will be retried'));
    const deadLetters = faultLog.filter(line => line.includes('ERROR STREGA report dead letter'));
    const health = h.side === 'go' ? (await h.settle()).strega_report_dead_letters_total : undefined;
    const stillRolledBack = h.sql.valveReport(VALVE);
    const go = h.side === 'go';
    h.check('the failed publication exhausted exactly three attempts and one health increment on Go', go ?
      retryLog.length === 2 && retryLog.every((line, i) => line.includes('attempt=' + (i + 1) + ' ') && line.includes('FOREIGN KEY constraint failed')) &&
      deadLetters.length === 1 && deadLetters[0].includes('attempt=3 ') && deadLetters[0].includes('device=' + VALVE) &&
      deadLetters[0].includes('FOREIGN KEY constraint failed') && deadLetters[0].includes('strega_report_dead_letters_total=1') &&
      beforeHealth === 0 && health === 1 && JSON.stringify(queued.map(p => p.connection)) === '[1,2,3]' &&
      deliveries('mqtt-session', 3).some(e => e.id === 'connect' && e.sessionPresent) &&
      queued.slice(1).every(p => p.dup && p.bytes === queued[0].bytes && p.packetId === failedACKs[0]?.packetId) :
      queued.length === 1 && h.runtimeEvents().filter(e => e.kind === 'transaction-commit-error' &&
        e.error.includes('FOREIGN KEY constraint failed')).length === 1);
    h.check('failed report PUBACK followed exhaustion and preceded B PUBACK on Go',
      failedACKs.length === 1 && failedACKs[0].connection === (go ? 3 : 1) &&
      (!go || failedACKs[0].deadLetterVisible) &&
      JSON.stringify(acknowledgements.map(e => e.id)) === JSON.stringify([failed.deduplicationId, other.deduplicationId]));
    const next = valveReport(h, VALVE, 0, 403, -1);
    await h.publish(valveTopic(VALVE), next);
    await until('the next same-device report persisted and received PUBACK', () =>
      h.mqttEvents().some(e => e.type === 'mqtt-puback' && e.id === next.deduplicationId) &&
      hasReport(h.sql.valveReport(VALVE), next, 'CLOSED'));
    await h.settle();
    const finalA = h.sql.valveReport(VALVE);
    const finalB = h.sql.valveReport(SECOND_VALVE);
    h.check('A stayed rolled back until its next report and B kept its own committed row',
      JSON.stringify(stillRolledBack) === JSON.stringify(initial) && h.sql.reportFaultRows() === 0 &&
      hasReport(finalA, next, 'CLOSED') && finalA.history.length === 1 && hasReport(finalB, other, 'CLOSED') && finalB.history.length === 1);
    h.finding('reportCommitExhaustion', { queued, acknowledgements, beforeHealth, health, faultLog,
      bLatencyMs, beforeDisconnect, stillRolledBack, finalA, finalB });
    h.checkpoint('settled');
    return;
  }
  if (h.side === 'go' && firstACKs.length === 0) {
    await until('broker redelivery and ordered PUBACK of the retained suffix', () => deliveries('mqtt-puback', 2).length === 2);
  }
  await h.settle();
  const replay = deliveries('mqtt-forward', 2);
  const secondACKs = deliveries('mqtt-puback', 2);
  const expected = [failed, other].map(payload => Buffer.from(JSON.stringify(payload)).toString('base64'));
  const finalA = h.sql.valveReport(VALVE);
  const finalB = h.sql.valveReport(SECOND_VALVE);
  h.check('persistent-session replay preserved bytes, order and one row per device', h.side === 'go' ?
    JSON.stringify(replay.map(e => e.bytes)) === JSON.stringify(expected) &&
    JSON.stringify(secondACKs.map(e => e.bytes)) === JSON.stringify(expected) &&
    replay.every((e, i) => e.packetId && e.packetId === secondACKs[i]?.packetId) &&
    hasReport(finalA, failed, 'CLOSED') && finalA.history.length === 1 && hasReport(finalB, other, 'CLOSED') && finalB.history.length === 1 :
    replay.length === 0 && secondACKs.length === 0 && finalA.history.length === 0 && finalA.current_state === 'OPEN' &&
    hasReport(finalB, other, 'CLOSED') && finalB.history.length === 1);
  h.finding('reportCommitFailure', { initial, rolledBack, rollbackRows, bLatencyMs, beforeDisconnect,
    firstACKs, replay, secondACKs, finalA, finalB });
  h.checkpoint('settled');
}

async function uplinkCrashBeforePuback(h) {
  h.radio.arm('crash-before-puback/enqueue-reply', 'enqueue', VALVE);
  const open = h.send({ ...OPEN, id: 'open-a-during-crash' });
  const receipt = await captureAttempt(h);
  const a = valveReport(h, VALVE, 1, 411);
  const b = valveReport(h, SECOND_VALVE, 0, 412);
  const packets = (type, connection) => h.mqttEvents().filter(e => e.type === type && e.connection === connection);
  await h.publish(valveTopic(VALVE), a);
  await h.waitRuntime('mqtt-receipt', valveTopic(VALVE));
  if (h.side === 'go') await h.waitRuntime('valve-writer-wait', 'strega-uplink/' + VALVE);
  const sentMs = performance.now();
  await h.publish(valveTopic(SECOND_VALVE), b);
  await until('B history and CLOSED during the actual A hold', () => hasReport(h.sql.valveReport(SECOND_VALVE), b, 'CLOSED'), B_PROGRESS_LIMIT_MS);
  const before = h.sql.valveReport(SECOND_VALVE);
  const latencyMs = performance.now() - sentMs;
  assert(h.radio.held() && !open.responded);
  if (h.side === 'node-red') await until('oracle PUBACK before cut', () => packets('mqtt-puback', 1).length === 2);
  const beforeACK = packets('mqtt-puback', 1);
  h.check('B committed once during the A hold with the original radio receipt',
    latencyMs <= B_PROGRESS_LIMIT_MS && before.history.length === 1 && h.radio.queue(VALVE).includes(receipt) &&
    (h.side === 'go' ? beforeACK.length === 0 : beforeACK.some(e => e.id === b.deduplicationId)));
  h.checkpoint('before-cut-with-b-committed', { receipt, before });
  await h.cut();
  await until('cancelled radio and old MQTT connection', () => h.radio.cancelled() &&
    packets('mqtt-session', 1).some(e => e.id === 'disconnect'));
  h.radio.abandon();
  assert.deepEqual(h.radio.queue(VALVE), [receipt]);
  await h.start();
  assert(packets('mqtt-session', 2).some(e => e.id === 'connect' && e.sessionPresent));
  if (h.side === 'go') await until('broker replay ACKs after process cut', () => packets('mqtt-puback', 2).length === 2);
  await h.settle();
  const replay = packets('mqtt-forward', 2);
  const afterACK = packets('mqtt-puback', 2);
  const after = h.sql.valveReport(SECOND_VALVE);
  const radioAfter = h.radio.queue(VALVE);
  h.check('cut and replay retained the original A radio receipt', radioAfter.includes(receipt) && h.enqueues(VALVE).length === 1);
  const expected = [a, b].map(payload => Buffer.from(JSON.stringify(payload)).toString('base64'));
  h.check('broker replay after cut kept B state and the identical committed history row',
    JSON.stringify(before) === JSON.stringify(after) && (h.side === 'go' ?
      JSON.stringify(replay.map(e => e.bytes)) === JSON.stringify(expected) &&
      JSON.stringify(afterACK.map(e => e.bytes)) === JSON.stringify(expected) &&
      replay.every((e, i) => e.packetId && e.packetId === afterACK[i]?.packetId) : replay.length === 0 && afterACK.length === 0));
  h.finding('reportCrashReplay', { receipt, before, after, latencyMs, beforeACK, replay, afterACK,
    radioAfter, expectationAfter: h.sql.state().filter(row => row.device_eui === VALVE) });
  h.checkpoint('settled');
}

async function onceGrace(h, crossed) {
  const holder = { id: 'close-holding-once', path: '/api/valve/' + VALVE, body: { action: 'CLOSE' } };
  h.radio.arm('same-valve-close/enqueue-reply', 'enqueue', VALVE);
  const close = h.send(holder);
  const receipt = await captureAttempt(h);
  assert.deepEqual(h.enqueues(VALVE).map(e => e.effect.port), [1]);
  const seen = h.runtimeEvents().length;
  const tick = h.tick(ONCE);
  const key = h.side === 'go' ? 'once' : '';
  let queued;
  await until('ONCE queued on the held valve writer', () => {
    queued = h.runtimeEvents().slice(seen).find(e => e.kind === 'valve-writer-wait' && e.key === key &&
      (h.side === 'go' || e.eui === VALVE));
    return queued;
  });
  const before = h.sql.onceSettlement(SCHEDULE);
  assert(h.radio.held() && !close.responded && before.once_state === 'PENDING');
  assert.equal(queued.wallMs - Date.parse(before.fire_at), DISCOVERY_AGE_MS);
  const releaseAt = queued.wallMs + (crossed ? 6000 : 4000);
  h.setClock(releaseAt);
  h.checkpoint('once-clock-advanced-in-writer', { queuedWallMs: queued.wallMs, releaseAt, fireAt: before.fire_at });
  h.radio.release();
  await h.finish(close);
  assert.equal(close.status, 202);
  assert.ifError((await tick).error);
  await h.settle();

  const settled = h.sql.onceSettlement(SCHEDULE);
  const rows = h.sql.state();
  const manual = rows.find(e => e.queue_id === receipt);
  const owner = rows.find(e => e.command_id === settled.command_id);
  const opens = h.enqueues(VALVE).map(e => e.effect).filter(e => e.port === 2);
  const missed = settled.missed === 1 && settled.once_state === 'SKIPPED' && settled.intent_state === 'SKIPPED' &&
    settled.command_id && !owner && opens.length === 0;
  const fired = settled.missed === 0 && settled.once_state === 'FIRED' && settled.intent_state === 'SENT' &&
    owner?.phase === 'ACCEPTED' && owner.device_eui === VALVE && opens.length === 1 &&
    opens[0].id === owner.queue_id && opens[0].hex === '4102';
  h.check('held CLOSE keeps its accepted receipt and command owner', manual?.phase === 'ACCEPTED' &&
    manual.device_eui === VALVE && manual.command_id === close.json?.command_id);
  h.check('ONCE reached a provable durable terminal outcome', Boolean(missed || fired));
  if (h.side === 'go') h.check('ONCE respects the grace boundary under writer ownership', Boolean(crossed ? missed : fired));
  if (owner) anchorExpectation(h, 'once', owner);
  else if (settled.command_id) h.identities['once/command'] = settled.command_id;
  const runtime = h.runtimeEvents();
  const entered = runtime.slice(seen).find(e => e.kind === 'valve-writer-enter' && e.key === key &&
    (h.side === 'go' || e.eui === VALVE));
  assert.equal(entered?.wallMs, releaseAt, 'worker must enter at the controlled time');
  const sentAt = runtime.findIndex(e => e.kind === 'http-send' && e.key === holder.id);
  const writerEntry = runtime.indexOf(entered);
  const closeSend = h.side === 'go' ? { sentAt, writerEntry, event: runtime[sentAt] } : undefined;
  h.finding('onceGrace', { crossed, queued, entered, releaseAt, releaseAgeMs: releaseAt - Date.parse(before.fire_at),
    boundaryMs: ONCE_GRACE_MS, missed: Boolean(missed), fired: Boolean(fired), settlement: settled, manual, owner, opens, closeSend });
  h.checkpoint('settled');
}

async function onceGraceAfterPrevious(h) {
  h.radio.arm('preceding-once/enqueue-reply', 'enqueue', VALVE);
  const tick = h.tick(ONCE);
  const receipt = await captureAttempt(h);
  const first = h.sql.onceSettlement(SCHEDULE);
  const next = h.sql.onceSettlement(FOLLOWING_SCHEDULE);
  const firstAttempt = h.sql.state()[0];
  const before = h.clock();
  assert.equal(firstAttempt.command_id, first.command_id);
  assert(next.command_id && next.command_id !== first.command_id && next.intent_state === 'PENDING');
  assert.equal(before - Date.parse(next.fire_at), DISCOVERY_AGE_MS);
  const releaseAt = before + 6000;
  h.setClock(releaseAt);
  h.checkpoint('once-clock-advanced-during-previous-intent', { before, releaseAt, priorReceipt: receipt });
  h.radio.release();
  assert.ifError((await tick).error);
  await h.settle();

  const settled = h.sql.onceSettlement(FOLLOWING_SCHEDULE);
  const prior = h.sql.onceSettlement(SCHEDULE);
  const rows = h.sql.state();
  const predecessor = rows.find(e => e.command_id === first.command_id);
  const owner = rows.find(e => e.command_id === next.command_id);
  h.identities['following/command'] = next.command_id;
  if (owner) anchorExpectation(h, 'following', owner);
  const frames = h.enqueues(VALVE).map(e => e.effect);
  const missed = settled.intent_state === 'SKIPPED' && settled.once_state === 'SKIPPED' && settled.missed === 1 &&
    !owner && frames.length === 1;
  const fired = settled.intent_state === 'SENT' && settled.once_state === 'FIRED' && settled.missed === 0 &&
    owner?.phase === 'ACCEPTED' && owner.device_eui === VALVE && frames.length === 2 && frames[1].id === owner.queue_id &&
    frames[1].port === 2 && frames[1].hex === '4102';
  h.check('preceding ONCE kept its accepted receipt and command owner',
    prior.intent_state === 'SENT' && prior.once_state === 'FIRED' && predecessor?.phase === 'ACCEPTED' &&
    predecessor.queue_id === receipt && frames[0].id === receipt && frames[0].port === 2 && frames[0].hex === '4102');
  h.check('following ONCE reached a provable durable terminal outcome', Boolean(missed || fired));
  if (h.side === 'go') h.check('following ONCE resampled grace after the preceding enqueue', Boolean(missed));
  h.finding('followingOnceGrace', { before, releaseAt, fireAt: next.fire_at, boundaryMs: ONCE_GRACE_MS,
    missed: Boolean(missed), fired: Boolean(fired), settled, prior, frames });
  h.checkpoint('settled');
}

async function ackHistory(h) {
  h.radio.arm('history-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  const receipt = await captureAttempt(h);
  const releaseWriter = h.sql.lockWriter();
  try {
    await h.publishHistory(1, 8);
    await h.waitRuntime('mqtt-receipt', SENSOR_TOPIC, 8);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    assert(h.radio.held() && !open.responded, 'open reply must be held during initial history intake');
    h.checkpoint('history-backlog', { inputUplinks: 8, committedHistory: 0 });
    h.radio.release();
    await h.waitRuntime('enqueue-continuation', VALVE);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    h.checkpoint('enqueue-ack-during-history');
    await h.publishHistory(9, 16);
    await h.waitRuntime('mqtt-receipt', SENSOR_TOPIC, 16);
    assert.equal(h.sql.historyCount(SENSOR), 0);
    h.checkpoint('history-writer-release');
  } finally {
    const releaseStartedMs = performance.now();
    releaseWriter();
    h.finding('historyWriterRelease', { releaseStartedMs, releaseCompletedMs: performance.now() });
  }
  await h.finish(open);
  await until('all history writes', () => h.sql.historyCount(SENSOR) === 16);
  await h.settle();
  h.checkpoint('settled', { committedHistory: h.sql.historyCount(SENSOR) });
  h.check('the open persisted the acknowledged receipt',
    h.sql.state()[0]?.phase === 'ACCEPTED' && h.sql.state()[0]?.queue_id === receipt);
  h.check('exactly 16 history writes committed', h.sql.historyCount(SENSOR) === 16);
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
}

async function restartOpen(h, ageMs) {
  h.radio.arm('restart-open/enqueue-reply', 'enqueue', VALVE);
  const dispatch = h.tick(ONCE);
  const receipt = await captureAttempt(h);
  await h.cut();
  const originalDispatch = await dispatch;
  assert(originalDispatch.error, 'cut must prevent the pre-restart tick response');
  await until('dead backend disconnects from held RPC', h.radio.cancelled);
  h.radio.abandon();
  assert.equal(h.sql.state()[0]?.phase, 'ATTEMPTED');
  assert.deepEqual(h.radio.queue(VALVE), [receipt]);
  const attemptedAt = Date.parse(h.sql.attempt().attempted_at);
  assert(Number.isFinite(attemptedAt));
  h.checkpoint('open-survived-cut');
  await h.start();
  const recoveryAt = attemptedAt + ageMs;
  h.setClock(recoveryAt);
  h.checkpoint('recovery-age', { attemptedAt, recoveryAt, ageMs });
  const recovery = await h.tick(ONCE);
  assert.ifError(recovery.error);
  await h.settle();
  h.checkpoint('restart-recovery', { integrity: h.sql.integrity() });
  h.check('SQLite integrity after process cut', h.sql.integrity().join(',') === 'ok');
  h.check('recovery used the original queued receipt', h.sql.state()[0]?.queue_id === receipt);
  h.check('recovery settled the ONCE schedule',
    h.sql.schedule()?.once_state === 'FIRED' && h.sql.attempt()?.state === 'SENT');
  h.check('one open reached ChirpStack', h.enqueues(VALVE).length === 1);
  const recoveryWrites = h.eventsAfter('recovery-age').filter(e => e.table === 'valve_once_dispatch_intents');
  assert(recoveryWrites.length > 0, 'missing product SQLite clock sample for recovery');
  assert(recoveryWrites.every(e => e.sqliteMs === recoveryAt), 'recovery SQLite did not use the controlled clock');
  h.check('UNKNOWN branch matches the one-second age threshold',
    recoveryWrites.some(e => e.row.state === 'UNKNOWN') === (ageMs > 1000));
}

async function snapshotAbort(h) {
  const open = h.send(OPEN);
  await h.finish(open);
  await h.settle();
  const faultOp = h.side === 'node-red' ? 'UPDATE' : 'INSERT';
  assert(h.side === 'node-red' ? h.runtime('snapshot-abort', faultOp) :
    h.logIncludes('trace snapshot abort INSERT'), 'missing actual product SQLite abort');
  const result = { faultOp, expectations: h.sql.state().length, status: open.status,
    journalWrites: h.eventsAfter('backend-ready').filter(e => e.table === 'valve_actuation_expectations').length,
    radioArrivals: h.eventsAfter('backend-ready').filter(e => e.type === 'radio-arrival').length };
  assert.equal(result.expectations, 0);
  assert.equal(result.journalWrites, 0);
  assert.equal(result.radioArrivals, 0);
  assert(open.status >= 400);
  h.finding('snapshotRollback', result);
  h.checkpoint('snapshot-rolled-back', { expectations: result.expectations, status: result.status });
}

async function auditHold(h) {
  h.radio.arm('audit-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  const receipt = await captureAttempt(h);
  h.radio.release();
  await h.waitRuntime('audit-wait', 'manual');
  const waitingSinceMs = performance.now();
  await waitForReply(open, waitingSinceMs + 1000, 'reply during the held audit insert');
  const row = h.sql.state().find(item => item.device_eui === VALVE);
  const before = { replyReceived: open.responded, accepted: row?.queue_id === receipt && row.phase === 'ACCEPTED',
    receipt, command: row?.command_id, device: VALVE, target: h.sql.target(VALVE), audits: h.sql.auditCount() };
  h.check('held audit is absent while the accepted receipt and OPEN target are visible',
    before.audits === 0 && before.accepted && before.target === 'OPEN');
  h.check('reply before audit release matches the measured backend chronology', before.replyReceived === (h.side === 'node-red'));
  h.checkpoint('audit-held', before);
  const releasedMs = performance.now();
  h.releaseGate('audit');
  await h.finish(open);
  await h.settle();
  const after = { replyReceived: open.responded, status: open.status, audits: h.sql.auditCount() };
  h.check('release committed one audit for the same accepted 202',
    after.audits === 1 && after.status === 202 && open.json?.command_id === before.command &&
    open.json?.queue_id === receipt && h.runtime('http-202-visible', OPEN.id) === 1);
  h.check('monotonic reply order agrees with the hold and release',
    (open.receivedMs < releasedMs) === before.replyReceived);
  h.finding('auditChronology', { before, after, waitingSinceMs, releasedMs, replyMs: open.receivedMs });
  h.checkpoint('audit-released', after);
}

const cancelFor = (device, id) => ({ ...CANCEL, id, path: '/api/v1/valves/' + device + '/cancel' });
const openFor = (device, id, minutes) => ({ ...OPEN, id, path: '/api/valve/' + device,
  body: { ...OPEN.body, duration_minutes: minutes } });

const B_PROGRESS_LIMIT_MS = 1000;

async function waitForReply(call, deadline, label) {
  try { await until(label, () => call.responded, Math.max(0, deadline - performance.now())); }
  catch (error) {
    if (!error.message.startsWith('timed out waiting for ')) throw error;
  }
}

async function holdCloseBookkeeping(h, call, holdAudit) {
  if (holdAudit) {
    await h.waitRuntime('audit-wait', 'manual');
    assert.equal(h.sql.closeBookkeeping(SECOND_VALVE, call.json.command_id).audit, 0);
    h.releaseGate('audit');
  }
  let bookkeeping;
  await until('B CLOSE ledger and audit committed before A releases', () => {
    bookkeeping = h.sql.closeBookkeeping(SECOND_VALVE, call.json.command_id);
    return bookkeeping.ledger === 1 && bookkeeping.audit === 1;
  });
  assert(h.radio.held());
  return { ...bookkeeping, device: SECOND_VALVE };
}

async function twoValves(h, order, operation, { once = false, blockB = false, holdFirstCancel = false } = {}) {
  const cancel = operation === 'cancel';
  const requestB = cancel ? cancelFor(SECOND_VALVE, 'cancel-b') :
    { id: 'close-b', path: '/api/valve/' + SECOND_VALVE, body: { action: 'CLOSE' } };
  let existing;
  if (cancel) {
    const openB = h.send(openFor(SECOND_VALVE, 'open-b', 3));
    await h.finish(openB);
    assert.equal(openB.status, 202);
    await h.settle();
    existing = h.sql.state().find(e => e.device_eui === SECOND_VALVE);
    assert(existing?.queue_id, 'second valve needs its own receipt');
    anchorExpectation(h, 'b', existing);
  }

  h.radio.arm('a/enqueue-reply', 'enqueue', VALVE);
  const tickA = once ? h.tick(ONCE) : null;
  const openA = once ? null : h.send(openFor(VALVE, 'hold-a', 2));
  const heldReceipt = await captureAttempt(h);
  const requests = { cancel: cancelFor(VALVE, 'cancel-a'), open: openFor(VALVE, 'second-open-a', 4) };
  const calls = [];
  for (const kind of order) {
    calls.push(h.send(requests[kind]));
    await h.waitRuntime('valve-writer-wait', requests[kind].id);
    assert(h.radio.held() && !calls.at(-1).responded);
  }
  h.checkpoint('two-a-waiters', { arrivalOrder: order });

  const denied = h.send({ ...requestB, id: 'ungranted-b' }, { userId: 111, username: 'trace-viewer' });
  await h.finish(denied);
  h.check('scoped viewer cannot mutate B', denied.status === 403 || denied.status === 404);
  h.check('denial leaves B queue untouched', h.radio.queue(SECOND_VALVE).length === (cancel ? 1 : 0));

  const blockGate = 'b/control-enqueue-reply';
  if (blockB) h.radio.arm(blockGate, 'enqueue', SECOND_VALVE, true);
  const callB = h.send(requestB);
  const deadline = callB.sentMs + B_PROGRESS_LIMIT_MS;
  await until('B reached the product writer while A is held', () => h.runtime('valve-writer-wait', requestB.id),
    Math.max(0, deadline - performance.now()));
  const writerObservedMs = performance.now();
  assert(h.radio.held());
  await waitForReply(callB, deadline, 'second valve response during the held A enqueue');
  const bResponded = callB.responded && callB.receivedMs - callB.sentMs <= B_PROGRESS_LIMIT_MS && h.radio.held();
  const bQueue = h.radio.queue(SECOND_VALVE);
  const aQueue = h.radio.queue(VALVE);
  const aRow = h.sql.state().find(e => e.device_eui === VALVE);
  const bRow = h.sql.state().find(e => e.device_eui === SECOND_VALVE);
  const bReported = h.sql.reported(SECOND_VALVE);
  const bTarget = h.sql.target(SECOND_VALVE);
  const bEnqueue = h.enqueues(SECOND_VALVE).at(-1)?.effect;
  const correctB = cancel
    ? callB.status === 200 && callB.json?.expectation_id === existing.expectation_id &&
      callB.json?.confirmation === 'queue_flushed' && !bQueue.includes(existing.queue_id) &&
      bRow?.reconciliation_state === 'CANCELLED'
    : callB.status === 202 && callB.json?.deveui === SECOND_VALVE && callB.json.action === 'CLOSE' &&
      callB.json.queue_id === bEnqueue?.id && bEnqueue.port === 1 && bEnqueue.hex === '30' &&
      bQueue.includes(bEnqueue.id) && bRow?.queue_id === bEnqueue.id && bRow.phase === 'ACCEPTED' && bTarget === 'CLOSED';
  if (blockB) {
    h.check('blocking control withheld B reply and settlement during the A hold', !callB.responded && !correctB);
  } else {
    h.check('B completed within 1000 ms before releasing A', bResponded);
    h.check('B settled its own requested effect during the hold', Boolean(correctB));
  }
  h.check('A still owns its attempted open and B still reports OPEN',
    aRow?.phase === 'ATTEMPTED' && aQueue.length === 1 && aQueue[0] === heldReceipt && bReported === 'OPEN');
  // Keep the timed B reply separate from its later bookkeeping.
  const bookkeeping = !cancel && bResponded ? await holdCloseBookkeeping(h, callB, h.side === 'node-red' && !blockB) : null;
  const ids = order.map(kind => requests[kind].id);
  const beforeRelease = {
    entered: h.runtimeEvents().filter(e => e.kind === 'valve-writer-enter' && ids.includes(e.key)).map(e => e.key),
    replied: calls.flatMap((call, index) => call.responded ? [ids[index]] : []),
  };
  h.check('A waiters did not enter or reply during the held enqueue',
    h.radio.held() && beforeRelease.entered.length === 0 && beforeRelease.replied.length === 0);
  h.checkpoint('b-during-held-a', { bResponded, bQueueLength: bQueue.length,
    ...(bookkeeping && { closeBookkeeping: bookkeeping }) });
  h.radio.release();
  if (h.side === 'node-red' && (holdFirstCancel || (!cancel && !blockB))) {
    // Drain the predecessor's HTTP and audit after measuring B progress.
    const gatedOrder = holdFirstCancel ? ['cancel'] : order;
    for (const [index, kind] of gatedOrder.entries()) {
      const id = requests[kind].id;
      await h.waitRuntime('writer-gate-wait', id);
      const predecessor = index === 0 ? openA : calls[index - 1];
      await h.finish(predecessor);
      if (index === 0 || order[index - 1] === 'open') {
        const minutes = index === 0 ? 2 : 4;
        await until('preceding A open audit committed before writer continues', () => h.sql.openAuditCount(VALVE, minutes) === 1);
        assert.equal(predecessor.status, 202);
      }
      assert(!calls[index].responded);
      if (!holdFirstCancel) h.checkpoint('a-predecessor-settled', { next: id, previousStatus: predecessor.status });
      h.releaseGate('writer-' + id);
    }
  }
  if (blockB) {
    await until('B reaches the controlled radio hold', () => h.radio.held(blockGate));
    assert(!callB.responded && !h.radio.cancelled(blockGate));
    await Promise.all([openA, ...calls].filter(Boolean).map(h.finish));
    await until('A second open audit while B radio is held', () => h.sql.openAuditCount(VALVE, 4) === 1);
    assert(h.radio.held(blockGate) && !callB.responded);
    h.checkpoint('a-settled-before-b-radio-release');
    h.radio.release(blockGate);
  }
  await Promise.all([openA, callB, ...calls].filter(Boolean).map(h.finish));
  if (tickA) assert.ifError((await tickA).error);
  await h.settle();
  const fromTimeOriginMs = performance.timeOrigin;
  const progress = { operation, once, blockB, boundMs: B_PROGRESS_LIMIT_MS, bResponded, correctB: Boolean(correctB),
    bReported, bTarget, bQueue, aQueue, heldReceipt, bStatus: callB.status, sentMs: callB.sentMs,
    arrivedMs: callB.arrivedMs, writerObservedMs, receivedMs: callB.receivedMs,
    elapsedMs: callB.receivedMs - callB.sentMs, arrivalToReplyMs: callB.receivedMs - callB.arrivedMs, fromTimeOriginMs,
    ...h.radio.timing(), runtime: h.runtimeEvents().filter(e => e.key === requestB.id) };
  if (blockB) {
    progress.blockingGate = h.radio.timing(blockGate);
    h.check('actual B radio barrier preceded the accepted CLOSE',
      progress.blockingGate.heldMs < progress.blockingGate.releaseMs && progress.blockingGate.releaseMs < callB.receivedMs &&
      callB.status === 202 && callB.json?.queue_id === h.enqueues(SECOND_VALVE).at(-1)?.effect.id &&
      h.sql.target(SECOND_VALVE) === 'CLOSED');
  }
  h.check('B entry was recorded by the product', progress.runtime.some(e => e.kind === 'http-entry'));
  h.finding('secondValveProgress', progress);
  const admitted = h.runtimeEvents().filter(e => e.kind === 'valve-writer-enter' && ids.includes(e.key)).map(e => e.key);
  assert.deepEqual(admitted, ids, 'same-valve waiters crossed');
  h.finding('sameValveAdmission', { requested: ids, admitted, beforeRelease });
  const second = h.sql.state().find(e => e.device_eui === VALVE && e.expectation_id !== h.identities['open/expectation']);
  anchorExpectation(h, 'a2', second);
  if (!cancel) anchorExpectation(h, 'b-close', h.sql.state().find(e => e.device_eui === SECOND_VALVE));
  h.checkpoint('settled');
}

async function preReservation(h) {
  const open = h.send(OPEN);
  await h.waitRuntime('reservation-wait', VALVE);
  assert.equal(h.sql.state().length, 0);
  const cancel = h.send(CANCEL);
  await h.waitRuntime('http-entry', CANCEL.id);
  assert.equal(h.enqueues(VALVE).length, 0);
  h.checkpoint('cancel-before-reservation-commit');
  h.releaseGate('reservation');
  if (h.side === 'node-red') {
    await h.waitRuntime('writer-gate-wait', CANCEL.id);
    await h.waitRuntime('audit-wait', 'manual');
    await h.finish(open);
    assert.equal(open.status, 202);
    assert.equal(h.sql.state()[0]?.queue_id, open.json?.queue_id);
    assert.equal(h.sql.target(VALVE), 'OPEN');
    assert.equal(h.sql.openAuditCount(VALVE, 2), 0);
    h.releaseGate('audit');
    await until('pre-reservation open audit committed', () => h.sql.openAuditCount(VALVE, 2) === 1);
    assert(!cancel.responded && !h.eventsAfter('cancel-before-reservation-commit').some(e => e.rpc === 'getQueue'));
    h.checkpoint('pre-cancel-after-open-202', { receipt: open.json.queue_id });
    h.releaseGate('writer-' + CANCEL.id);
  }
  await Promise.all([h.finish(open), h.finish(cancel)]);
  await h.settle();
  const rows = h.sql.state();
  if (rows.length === 1) anchorExpectation(h, 'open', rows[0]);
  h.check('pre-reservation cancel removed the accepted open receipt',
    cancel.status === 200 && cancel.json?.expectation_id === rows[0]?.expectation_id &&
    !h.radio.queue(VALVE).includes(open.json?.queue_id) && rows[0]?.reconciliation_state === 'CANCELLED');
  h.checkpoint('settled');
}

async function postAckCancel(h) {
  h.radio.arm('post-ack-open/enqueue-reply', 'enqueue', VALVE);
  const open = h.send(OPEN);
  await captureAttempt(h);
  const unlock = h.sql.lockWriter();
  let cancel;
  try {
    h.radio.release();
    await h.waitRuntime('enqueue-continuation', VALVE);
    cancel = h.send(CANCEL);
    await h.waitRuntime('http-entry', CANCEL.id);
    assert.equal(h.sql.state()[0]?.phase, 'ATTEMPTED');
    h.checkpoint('cancel-after-ack-before-acceptance');
  } finally {
    unlock();
  }
  await Promise.all([h.finish(open), h.finish(cancel)]);
  await h.settle();
  h.checkpoint('settled');
}

async function schedulerTie(h, held = null) {
  const deadline = schedulerBoot + 90000;
  const daily = h.side === 'go' ? 'daily-schedule-0600' : '4b7b6d3b8d1f0d31';
  const names = ['valve-clock-tick', daily];
  const sources = h.side === 'go' ? ['timer-wake', 'calendar-wake'] : ['timer-send', 'timer-send'];
  if (h.side === 'go') {
    await h.waitRuntime('timer-registration', 'valve-clock-tick=2026-11-25T06:00:00Z');
    await h.waitRuntime('timer-registration', 'daily-schedule-0600=2026-11-25T06:00:00Z');
  }
  const onceSource = h.side === 'go' ? 'timer-wake' : 'timer-send';
  await h.advanceScheduler(20000);
  await h.waitRuntime(onceSource, ONCE);
  await h.settle();
  await h.advanceScheduler(30000);
  if (h.side === 'node-red') await h.waitRuntime('timer-send', 'dendro-daily-inject');
  else await h.waitRuntime('timer-registration', 'dendro-daily-inject=2026-11-25T08:00:00Z');
  await h.settle();
  await h.advanceScheduler(80000);
  await h.waitRuntime(onceSource, ONCE, 2);
  await h.settle();
  await h.advanceScheduler(89999);
  assert(names.every((name, i) => !h.runtime(sources[i], name)), 'timer woke before the shared deadline');
  h.checkpoint('immediately-before-tie', { utc: new Date(deadline - 1).toISOString() });
  await h.advanceScheduler(90000);
  await until('production 06:00 wakes', () => names.every((name, i) => h.runtime(sources[i], name)));
  if (held) {
    await h.waitRuntime('tie-' + held + '-wait', held);
    const first = held === 'valve-clock-tick' ? 2 : 12;
    await until('first timer effect committed while the second worker waits', () => {
      const state = h.sql.schedulerState(VALVE);
      return first === 2 ? state.deviceState[0].target_state === 'OPEN' && state.actuatorLog.length === 1 &&
        state.expectations[0]?.phase === 'ACCEPTED' : state.clockPushes[0]?.phase === 'ACCEPTED' &&
        Date.parse(state.clockSettings[0]?.last_clock_sync_queued_at) === deadline;
    });
    assert.deepEqual(h.enqueues(VALVE).map(e => e.effect.port), [first]);
    h.checkpoint('first-worker-committed', { heldWorker: held, firstPort: first });
    h.releaseGate('tie-' + held);
  }
  await until('clock and daily open frames for the same valve', () => {
    const ports = h.enqueues(VALVE).map(e => e.effect.port);
    return ports.includes(12) && ports.includes(2);
  });
  await h.settle();
  const events = h.runtimeEvents();
  const boot = events.find(e => e.kind === 'scheduler-boot');
  assert.equal(Date.parse(boot?.key), schedulerBoot);
  const registrations = events.filter(e => e.kind === 'timer-registration' &&
    ['valve-clock-tick', 'daily-schedule-0600'].includes(e.key.split('=')[0]));
  for (const name of ['valve-clock-tick', 'daily-schedule-0600']) {
    assert(registrations.some(e => e.key === name ? e.dueMs === deadline :
      e.key.startsWith(name + '=') && Date.parse(e.key.split('=')[1]) === deadline), 'missing equal deadline: ' + name);
  }
  const wakes = events.filter(e => names.some((name, i) => e.key === name && e.kind === sources[i]));
  assert(wakes.length === 2 && wakes.every(e => e.wallMs === deadline), 'native wakes must land in the 06:00 tie second');
  const sqliteMs = h.eventsAfter('backend-ready').filter(e =>
    e.table === 'valve_actuation_expectations' || e.table === 'valve_schedule_pushes').map(e => e.sqliteMs);
  assert(sqliteMs.length && sqliteMs.every(ms => ms === deadline), 'product SQL writes outside the controlled tie second');
  const frames = h.enqueues(VALVE);
  const clockFrames = frames.filter(e => e.effect.port === 12);
  if (clockFrames.length === 1) h.identities['clock/receipt'] = clockFrames[0].effect.id;
  const rows = h.sql.state();
  if (rows.length === 1) anchorExpectation(h, 'daily', rows[0]);
  const nextCalendar = events.flatMap((e, line) => (h.side === 'go'
    ? e.kind === 'timer-registration' && e.key.startsWith('daily-schedule-0600=')
    : e.kind === 'calendar-next-due' && e.key === 'daily-schedule-0600') ?
    [{ line, event: e, due: h.side === 'go' ? Date.parse(e.key.split('=')[1]) : e.dueMs }] : []);
  const nextDaily = nextCalendar.findLast(item => item.due > deadline);
  assert(nextDaily, 'actual calendar rearm after tie is missing');
  const listed = await h.inspect('/api/valves');
  const valve = (Array.isArray(listed) ? listed : listed.valves)?.find(row => row.device_eui === VALVE);
  assert(valve && Object.hasOwn(valve, 'next_run'), 'valve API did not report next_run');
  const durable = h.sql.schedulerState(VALVE);
  const radio = frames.map(e => e.effect);
  if (held) assert.deepEqual(radio.map(e => e.port), held === 'valve-clock-tick' ? [2, 12] : [12, 2]);
  h.finding('schedulerTie', { boot, registrations, wakes, sqliteMs, ports: radio.map(e => e.port),
    outcome: { radio, queue: h.radio.queue(VALVE), nextDaily, nextValve: valve.next_run, durable } });
  h.checkpoint('settled');
}

module.exports = {
  cases: {
    'timer-cancel': timerCancel, 'ack-history': ackHistory,
    'once-grace-expired-in-writer': h => onceGrace(h, true),
    'once-grace-still-inside': h => onceGrace(h, false),
    [ONCE_FOLLOWING_CASE]: onceGraceAfterPrevious,
    'uplink-behind-held-a': uplinkBehindA,
    'uplink-commit-failure': uplinkCommitFailure,
    'uplink-commit-exhaustion': h => uplinkCommitFailure(h, true),
    'uplink-crash-before-puback': uplinkCrashBeforePuback,
    'daily-save-writer': h => dailyWrite(h, false),
    'daily-policy-pause-writer': h => dailyWrite(h, true),
    'restart-open-young': h => restartOpen(h, 250), 'restart-open-old': h => restartOpen(h, 1750),
    'audit-hold': auditHold, 'pre-reservation': preReservation, 'post-ack-cancel': postAckCancel,
    'two-valves-cancel-first': h => twoValves(h, ['cancel', 'open'], 'cancel', { holdFirstCancel: true }),
    'two-valves-open-first': h => twoValves(h, ['open', 'cancel'], 'cancel'),
    'two-valves-close-cancel-first': h => twoValves(h, ['cancel', 'open'], 'close'),
    'two-valves-close-open-first': h => twoValves(h, ['open', 'cancel'], 'close'),
    'two-valves-once-cancel': h => twoValves(h, ['cancel', 'open'], 'cancel', { once: true }),
    'two-valves-blocking-control': h => twoValves(h, ['cancel', 'open'], 'close', { blockB: true }),
    'scheduler-tie': schedulerTie,
    'scheduler-tie-open-first': h => schedulerTie(h, heldTieWorker('scheduler-tie-open-first')),
    'scheduler-tie-clock-first': h => schedulerTie(h, heldTieWorker('scheduler-tie-clock-first')),
    'snapshot-abort': snapshotAbort,
  },
  seedScenario, historyUplink, historyWindow, heldTieWorker, heldAdmissions, SCHEDULER_CASES, UPLINK_REPLAY_CASES,
  ONCE_GRACE_CASES, ONCE_FOLLOWING_CASE, DAILY_WRITE_CASES, SENSOR, SENSOR_TOPIC, VALVE,
};
