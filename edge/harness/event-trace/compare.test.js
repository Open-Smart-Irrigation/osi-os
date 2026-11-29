'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { firstDifference } = require('./compare');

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
