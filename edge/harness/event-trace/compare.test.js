'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { compareTraces, firstDifference, firstTraceDifference, reorderEnqueue } = require('./compare');
const { historyWindow, SENSOR, VALVE } = require('./scenarios');
const unlinked = { unlinkedBefore: true, unlinkedAfter: true };

test('timestamps can change while repeated identifiers stay linked', () => {
  const a = 'd37c4706-24b0-4b49-8a1d-31c9036de6b8';
  const b = '36f4228f-b833-48e9-af2e-fce6ab066d79';
  const expected = [{ id: 'open', receipt: a, at: '2026-11-04T01:00:00.000Z' }, { id: 'cancel', receipt: a }];
  const actual = [{ at: '2026-11-09T02:06:00.500Z', receipt: b, id: 'open' }, { id: 'cancel', receipt: b }];
  const leftIDs = { 'open/receipt': a };
  const rightIDs = { 'open/receipt': b };
  assert.equal(firstDifference(expected, actual, leftIDs, rightIDs), null);
  actual[1].receipt = 'fa823331-ab30-49d6-8c16-12c96b640eb2';
  assert.equal(firstDifference(expected, actual, leftIDs, rightIDs).index, 1);
  const reorderedJson = [{ row: JSON.stringify({ b, a }) }];
  assert.equal(firstDifference([{ row: JSON.stringify({ a, b }) }], reorderedJson), null);
});

test('swapping enqueue and flush changes the first divergent event', () => {
  const arrivals = ['enqueue', 'flushQueue'].map(rpc => ({ type: 'radio-arrival', rpc }));
  const swapped = [arrivals[1], arrivals[0]];
  assert.deepEqual(firstDifference(arrivals, swapped), { index: 0, expected: arrivals[0], actual: arrivals[1] });
});

test('a missing trailing event and a reversed payload array both diverge', () => {
  const open = { id: 'open' };
  const close = { id: 'cancel' };
  assert.deepEqual(firstDifference([open, close], [open]), { index: 1, expected: close, actual: null });
  assert.equal(firstDifference([{ batch: [open, close] }], [{ batch: [close, open] }]).index, 0);
});

test('same-shape generated ID events retain order when anchored to named stimuli', () => {
  const a = 'd37c4706-24b0-4b49-8a1d-31c9036de6b8';
  const b = '36f4228f-b833-48e9-af2e-fce6ab066d79';
  const c = 'fa823331-ab30-49d6-8c16-12c96b640eb2';
  const d = '1ab2618a-0a86-40ce-87ae-d6b629a9bfc3';
  const expected = [a, b].map(command => ({ type: 'settled', command }));
  const actual = [c, d].map(command => ({ type: 'settled', command }));
  const leftIDs = { 'open-a': a, 'open-b': b };
  const rightIDs = { 'open-a': c, 'open-b': d };
  assert.equal(firstDifference(expected, actual, leftIDs, rightIDs), null);
  const swapped = [actual[1], actual[0]];
  assert.equal(firstDifference(expected, swapped, leftIDs, rightIDs)?.index, 0);
});

test('unanchored opaque values remain literal', () => {
  const a = 'd37c4706-24b0-4b49-8a1d-31c9036de6b8';
  const b = '36f4228f-b833-48e9-af2e-fce6ab066d79';
  const original = [a, b].map(command => ({ type: 'settled', command }));
  assert.equal(firstDifference(original, [original[1], original[0]])?.index, 0);
});

test('history order is independent of valve writes and reply inside the writer release phase', () => {
  const fixture = { ...unlinked, history: { ...historyWindow, verifiedBefore: true, verifiedAfter: true } };
  const trace = events => ({ version: 2, scenario: 'renamed-history-case', fixture, events: [
    { type: 'http-arrival', id: historyWindow.request, method: 'POST', path: '/api/valve/' + VALVE,
      body: { action: 'OPEN_FOR_DURATION' } },
    { type: 'mqtt-input', topic: historyWindow.topic },
    { type: 'checkpoint', id: 'history-writer-release' },
    ...events,
    { type: 'checkpoint', id: 'settled' },
  ] });
  const difference = (left, right) => compareTraces(left, right).differences.length;
  const insert = (deveui, key) => ({ type: 'sql-effect', table: 'device_data',
    operation: 'INSERT', row: { deveui, uplink_key: key, recorded_at: '2026-01-01T00:00:00.000Z' } });
  const sensorA = insert(SENSOR, 'a');
  const sensorB = insert(SENSOR, 'b');
  const valve = insert(VALVE, 'a');
  const reply = { type: 'http-response', id: 'history-open', status: 200 };
  const unrelatedReply = { ...reply, id: 'manual-cancel' };
  const ack = { type: 'radio-reply', rpc: 'enqueue', code: 0 };
  const valveWrite = { type: 'sql-effect', table: 'valve_actuation_expectations',
    operation: 'UPDATE', row: { device_eui: VALVE } };
  assert.equal(difference(trace([sensorA, reply, sensorB]), trace([sensorA, sensorB, reply])), 0);
  assert.equal(difference(trace([valveWrite, sensorA]), trace([sensorA, valveWrite])), 0);
  assert(difference(trace([valveWrite, sensorA, reply]), trace([reply, sensorA, valveWrite])));
  assert(difference(trace([sensorB, reply, sensorA]), trace([sensorA, sensorB, reply])));
  assert(difference(trace([valve, reply]), trace([reply, valve])));
  assert(difference(trace([sensorA, unrelatedReply]), trace([unrelatedReply, sensorA])));
  assert(difference(trace([reply, ack, sensorA]), trace([ack, sensorA, reply])));
  assert(difference(trace([sensorA, valveWrite]), { ...trace([valveWrite, sensorA]), fixture: unlinked }));
  const otherTime = { ...sensorA, row: { ...sensorA.row, recorded_at: '2026-01-01T00:00:01.000Z' } };
  assert(difference(trace([sensorA]), trace([otherTime])));
  assert(difference(trace([sensorA, valveWrite]), {
    ...trace([valveWrite]), events: [sensorA, ...trace([valveWrite]).events],
  }));
});

test('only positive integral uptime receipts use host uptime equivalence', () => {
  const trace = uptime_ms => ({ version: 2, events: [{ attempt_receipt: { boot_id: 'test-boot', uptime_ms } }] });
  assert.equal(compareTraces(trace(15), trace(20)).differences.length, 0);
  for (const invalid of [0, null, -1, '15', 0.5]) {
    const result = compareTraces(trace(15), trace(invalid));
    assert.equal(result.differences[0].actual.value.attempt_receipt.uptime_ms, invalid);
    assert.equal(result.exemptions.actual.length, 0);
  }
});

test('the Go negative control exchanges the queue effect and acknowledgement', () => {
  const effect = { type: 'radio-effect', effect: { fn: 'enqueue', hex: '1234' } };
  const ack = { type: 'radio-reply', rpc: 'enqueue', code: 0 };
  const trace = { scenario: 'timer-cancel', events: [effect, { type: 'barrier-release' }, ack] };
  const control = reorderEnqueue(trace);
  assert.deepEqual(firstTraceDifference(trace, control), { index: 0, expected: effect, actual: ack });
  assert.equal(reorderEnqueue({ ...trace, events: [effect] }), null);
});

test('all reported mismatches retain both positional and raw journal addresses', () => {
  const event = value => ({ type: 'sql-effect', table: 'valve_actuation_expectations',
    operation: 'UPDATE', journalSeq: value, row: { value } });
  const trace = events => ({ version: 2, events });
  const result = compareTraces(trace([event(1), event(2), event(3)]), trace([event(9), event(2), event(8)]));
  assert.deepEqual(result.differences.map(d => [d.expected.at.journalSeq, d.actual.at.journalSeq]), [[1, 9], [3, 8]]);
  assert.deepEqual(result.differences.map(d => d.expected.at.events[0]), [0, 2]);
});

test('snapshot fold needs unlinked state, rollback controls, exact adjacency and one committed transaction', () => {
  const proof = ['node-red', 'go'].map(side => [side, [1, 2, 3].map(n => ({
    faultOp: side === 'go' ? 'INSERT' : 'UPDATE', expectations: 0, journalWrites: 0, radioArrivals: 0,
    status: 503, traceFile: side + '-' + n,
  }))]);
  const insert = { type: 'sql-effect', table: 'valve_actuation_expectations', operation: 'INSERT',
    journalSeq: 1, row: { expectation_id: 'test-expectation', commanded_duration_seconds: 120, transport_json: null } };
  const update = { ...insert, operation: 'UPDATE', journalSeq: 2,
    row: { ...insert.row, transport_json: '{"effect_snapshot":{"anchor_at":"2026-01-01T00:00:00.000Z"}}' } };
  const oracle = { version: 2, side: 'node-red', fixture: unlinked, snapshotAbort: Object.fromEntries(proof),
    reservationTransactions: [{ expectation: 'test-expectation', generation: 1, tx: '6', begin: 10,
      insert: 11, snapshot: 12, commit: 13 }], events: [insert, update] };
  const go = { ...oracle, side: 'go', events: [{ ...insert, row: update.row }] };
  const paired = compareTraces(oracle, go);
  assert.equal(paired.differences.length, 0);
  assert.equal(paired.exemptions.expected[0].proof.tx, '6');
  assert(compareTraces(oracle, go, { raw: true }).differences.length);
  for (const trace of [
    { ...oracle, fixture: { unlinkedBefore: false, unlinkedAfter: true } },
    { ...oracle, snapshotAbort: undefined },
    { ...oracle, reservationTransactions: [] },
    { ...oracle, reservationTransactions: [{ ...oracle.reservationTransactions[0], commit: 11 }] },
    { ...oracle, events: [insert, { type: 'radio-arrival' }, update] },
    { ...oracle, events: [insert, { ...update, operation: 'INSERT' }] },
    { ...oracle, events: [insert, { ...update, row: { ...update.row, expectation_id: 'unrelated' } }] },
    { ...oracle, events: [insert, { ...update, row: { ...update.row, commanded_duration_seconds: 90 } }] },
    { ...oracle, events: [insert, update, { type: 'sql-effect', table: 'sync_history_dirty_keys', row: {} }] },
  ]) {
    const result = compareTraces(trace, go);
    assert(result.differences.length);
    assert.equal(result.exemptions.expected.length, 0);
  }
  assert(compareTraces(oracle, { ...go, fixture: { unlinkedBefore: true, unlinkedAfter: false } }).differences.length);
});

test('controlled effect timestamps retain reservation window and receipt order values', () => {
  const times = { commanded_at: '2026-11-25T06:00:00.000Z', expected_close_at: '2026-11-25T06:02:00.000Z',
    attempted_at: '2026-11-25T06:00:01.000Z', accepted_at: '2026-11-25T06:00:02.000Z' };
  const a = { version: 2, events: [{ row: times }] };
  const b = { version: 2, events: [{ row: { ...times, accepted_at: '2026-11-25T05:59:59.000Z' } }] };
  assert.equal(compareTraces(a, b).differences[0].actual.value.row.accepted_at, '2026-11-25T05:59:59.000Z');
});
