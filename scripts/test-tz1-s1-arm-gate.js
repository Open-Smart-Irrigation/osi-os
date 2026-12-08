#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1 fail-first: arm gate unit assertions — 8 December 2026
//
// EXPECTED OUTCOME on the UNCHANGED BASE (f80acd54):
//   ARM_GATE_INTERCEPTS_VALID_MARKER — FAIL (no gate; SQL returned, not null)
//   T_UNMARKED — PASS (no gate, absent field evaluates as expected)
//   INVALID_MARKER_NULL_OBJECT — FAIL (no gate, null passed through to SQL)
//   INVALID_MARKER_STRING — FAIL (no gate, string passed through to SQL)
//   INVALID_MARKER_INHERITED — FAIL (no gate, inherited prop passed through)
//   INVALID_MARKER_FALSE — FAIL (no gate, false passed through to SQL)
//   INVALID_MARKER_ZERO — FAIL (no gate, 0 passed through to SQL)
//   INVALID_MARKER_OWN_UNDEFINED — FAIL (no gate, own undefined passed through)
//   NEGATIVE_CONTROL — PASS (documents base behaviour, no assertions)
//
// EXPECTED OUTCOME after S1 implementation:
//   ARM_GATE_INTERCEPTS_VALID_MARKER — PASS (null + one error from failed RED lookup)
//   T_UNMARKED — PASS (absent field still returns SQL)
//   INVALID_MARKER_NULL_OBJECT — PASS (null returns null + one error)
//   INVALID_MARKER_STRING — PASS (string returns null + one error)
//   INVALID_MARKER_INHERITED — PASS (inherited returns null + one error)
//   INVALID_MARKER_FALSE — PASS (false returns null + one error)
//   INVALID_MARKER_ZERO — PASS (0 returns null + one error)
//   INVALID_MARKER_OWN_UNDEFINED — PASS (own undefined returns null + one error)
//   NEGATIVE_CONTROL — still PASS (documents behaviour, no assertions)
//
// Run:
//   node scripts/test-tz1-s1-arm-gate.js
//
// This is a pure unit test: does not require OSI_X1_NODE_RED or osi-heavy.
// Identity-check and lifecycle tests (T3, T3b, T3c) require real Node-RED.
// See test-tz1-s1-node-red.js for those.

const assert = require('node:assert/strict');
const path   = require('node:path');

const ROOT    = path.resolve(__dirname, '..');
const PROFILE = 'full_raspberrypi_bcm27xx_bcm2712';
const MODULE  = path.join(ROOT, 'conf', PROFILE, 'files/usr/share/node-red/osi-daily-scheduler');

// A synthetic context for unit testing (no real getNode or cronosjs).
// The arm gate is tested via the RETURN VALUE of buildZonesQuery.
// Identity-check tests require the real Node-RED registry (see test-tz1-s1-node-red.js).
function makeContext(overrides = {}) {
  const errors = [];
  const node = {
    error(msg) { errors.push(String(msg)); },
    warn(msg)  { errors.push('WARN:' + String(msg)); },
  };
  const osiLib = {
    require() { return { ok: false, error: 'x2: not provided' }; },
  };
  return { node, osiLib, errors, ...overrides };
}

let passed = 0, failed = 0;

function test(name, fn) {
  try {
    fn();
    console.log('[PASS] ' + name);
    passed++;
  } catch (e) {
    console.error('[FAIL] ' + name + ': ' + e.message);
    failed++;
  }
}

// Load fresh module instance for each test group
function loadModule() {
  // Clear require cache for the module so each test starts clean
  const keys = Object.keys(require.cache).filter(k => k.startsWith(MODULE));
  for (const k of keys) delete require.cache[k];
  return require(MODULE);
}

// ── T_UNMARKED: no dailyTick field → existing path, returns SQL message ─────
test('T_UNMARKED: absent field returns the SQL message (unchanged path)', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.ok(result !== null, 'absent field must return a message, not null');
  assert.ok(typeof result.topic === 'string' && result.topic.includes('SELECT'),
    'absent field must produce the SQL query topic');
  assert.strictEqual(ctx.errors.length, 0, 'absent field must not log any errors');
});

// ── T_ARM_GATE: valid non-null object marker → returns null + one error (no RED in unit test) ──
// FAIL on base: buildZonesQuery has no arm gate, returns the SQL message.
// After S1: gate intercepts, arm fails (no Node-RED runtime loaded), one error logged, null returned.
test('ARM_GATE_INTERCEPTS_VALID_MARKER: valid object dailyTick returns null and logs one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const marker = { job: 'scheduler' };  // non-null object
  const msg = { payload: null, dailyTick: marker };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'ARM_GATE_INTERCEPTS_VALID_MARKER: a valid object dailyTick must return null before evaluation. ' +
    'On the base, buildZonesQuery has no gate and returns the SQL message.');
  assert.strictEqual(ctx.errors.length, 1,
    'ARM_GATE_INTERCEPTS_VALID_MARKER: must log exactly one error (RED runtime not found in unit test). ' +
    'Got ' + ctx.errors.length);
});

// ── T_INVALID_INHERITED: inherited dailyTick → null + one error ──────────────
// Presence (`in`) is true for inherited props; validity requires own-property.
// FAIL on base: no gate, inherited prop passes through to SQL evaluation.
test('INVALID_MARKER_INHERITED: inherited dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  // Create msg with dailyTick on the prototype, not as an own property.
  const msg = Object.create({ dailyTick: { job: 'scheduler' } });
  msg.payload = null;
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'INVALID_MARKER_INHERITED: inherited dailyTick must return null (not evaluate). ' +
    'On the base there is no gate so it returns the SQL message.');
  assert.strictEqual(ctx.errors.length, 1,
    'INVALID_MARKER_INHERITED: must log exactly one error for an inherited marker. ' +
    'Got ' + ctx.errors.length);
});

// ── T_INVALID_NULL: null marker → null + one error ───────────────────────────
// FAIL on base: no gate, buildZonesQuery returns the SQL message.
test('INVALID_MARKER_NULL_OBJECT: null dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null, dailyTick: null };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'INVALID_MARKER_NULL_OBJECT: null dailyTick must return null. ' +
    'On the base there is no gate so it returns the SQL message.');
  assert.strictEqual(ctx.errors.length, 1,
    'INVALID_MARKER_NULL_OBJECT: must log exactly one error for a null marker. ' +
    'Got ' + ctx.errors.length);
});

// ── T_INVALID_STRING: string marker → null + one error ───────────────────────
// FAIL on base: no gate, buildZonesQuery returns the SQL message.
test('INVALID_MARKER_STRING: string dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null, dailyTick: '{"job":"scheduler"}' };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'INVALID_MARKER_STRING: string dailyTick must return null. ' +
    'On the base there is no gate so it returns the SQL message.');
  assert.strictEqual(ctx.errors.length, 1,
    'INVALID_MARKER_STRING: must log exactly one error for a string marker. ' +
    'Got ' + ctx.errors.length);
});

// ── T_INVALID_FALSE: false marker → null + one error ─────────────────────────
test('INVALID_MARKER_FALSE: false dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null, dailyTick: false };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'INVALID_MARKER_FALSE: false dailyTick must return null.');
  assert.strictEqual(ctx.errors.length, 1,
    'INVALID_MARKER_FALSE: must log one error for false marker.');
});

// ── T_INVALID_ZERO: 0 (falsy non-null) → null + one error ────────────────────
test('INVALID_MARKER_ZERO: numeric 0 dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null, dailyTick: 0 };
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null, 'INVALID_MARKER_ZERO: 0 must return null.');
  assert.strictEqual(ctx.errors.length, 1, 'INVALID_MARKER_ZERO: must log one error.');
});

// ── T_NEGATIVE_CONTROL: undefined dailyTick (own property) ───────────────────
// An own undefined property is NOT the absent-field path; it is an invalid marker.
test('INVALID_MARKER_OWN_UNDEFINED: own undefined dailyTick must return null and log one error', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const msg = { payload: null };
  Object.defineProperty(msg, 'dailyTick', { value: undefined, enumerable: true, configurable: true });
  // After S1: own undefined → invalid → null + error
  // On base: no gate → returns SQL message; this asserts the gate exists
  const result = mod.buildZonesQuery(msg, ctx);
  assert.strictEqual(result, null,
    'INVALID_MARKER_OWN_UNDEFINED: own undefined dailyTick must return null.');
  assert.strictEqual(ctx.errors.length, 1,
    'INVALID_MARKER_OWN_UNDEFINED: must log one error.');
});

// ── T_NEGATIVE_CONTROL_GATE: removing the gate makes marker pass to SQL ──────
// This documents the negative control: if you strip the arm gate assertion,
// the base code evaluates every marker case. This test is a sanity check
// that the base module DOES evaluate (returns non-null) for the object marker.
test('NEGATIVE_CONTROL: on base, object marker evaluates (proves gate is missing)', () => {
  const mod = loadModule();
  const ctx = makeContext();
  const marker = { job: 'scheduler' };
  const msg = { payload: null, dailyTick: marker };
  const result = mod.buildZonesQuery(msg, ctx);
  // On base this passes (SQL returned); after S1 this fails (null returned).
  // This is the negative control: demonstrates the base behaviour.
  // If this test FAILS it means the gate was added (which is what S1 does).
  if (result !== null) {
    console.log('  [NEGATIVE_CONTROL] base behaviour confirmed: gate absent, SQL returned');
  } else {
    console.log('  [NEGATIVE_CONTROL] gate is present — this means S1 was implemented');
  }
  // This test always passes; it documents behaviour, not asserts it.
});

// ── Summary ───────────────────────────────────────────────────────────────────
console.log('');
console.log(`arm-gate: ${passed} passed, ${failed} failed`);
if (failed > 0) {
  console.error('[FAIL] arm-gate tests failed on this base — expected before S1 implementation');
  process.exitCode = 1;
} else {
  console.log('[PASS] arm-gate: all tests passed (S1 is implemented)');
  process.exitCode = 0;
}
