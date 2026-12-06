'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { comparisonEvents, orderControl } = require('./conditional-due');
const { firstTraceDifference } = require('./compare');

const valve = 'A840410000000001';
const occurrence = state => ({
  type: 'sql-effect', table: 'irrigation_occurrences', operation: 'UPDATE',
  row: { state, device_eui: valve },
});
const radio = { type: 'radio-arrival', rpc: 'enqueue', eui: valve };
const reserved = occurrence('RESERVED');
const attempted = occurrence('ATTEMPTED');
const sent = occurrence('SENT');

test('wrong order diverges while the terminal state is identical', () => {
  const trace = { raw: [reserved, attempted, radio, sent] };
  trace.events = comparisonEvents(trace);
  const { mutated, difference } = orderControl(trace);
  assert.equal(difference.index, 1);
  assert.equal(difference.expected.state, 'ATTEMPTED');
  assert.deepEqual(difference.actual, radio);
  assert.deepEqual(mutated.events.at(-1), trace.events.at(-1));
  assert.equal(firstTraceDifference(trace, trace), null);
});

test('a missing worker diverges before the later manual enqueue', () => {
  const oracle = { events: comparisonEvents({ raw: [reserved, attempted, radio, sent] }) };
  const missing = { events: comparisonEvents({ raw: [
    { type: 'checkpoint', id: 'due-owner-missing-after-boot-window' },
    radio,
    { type: 'http-result', status: 202 },
  ] }) };
  assert.equal(firstTraceDifference(oracle, missing)?.index, 0);
  assert.throws(() => orderControl(missing), /committed ATTEMPTED must precede/);
});
