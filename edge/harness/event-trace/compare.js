'use strict';

const { isDeepStrictEqual } = require('node:util');
const { make } = require('../lib/normalize');
const { SENSOR, VALVE } = require('./scenarios');

// Keep arrays in observation order, including arrays stored as JSON text.
function orderedKeys(value) {
  if (Array.isArray(value)) return value.map(orderedKeys);
  if (typeof value === 'string' && ((value.startsWith('{') && value.endsWith('}')) ||
      (value.startsWith('[') && value.endsWith(']')))) {
    try { return JSON.stringify(orderedKeys(JSON.parse(value))); } catch { return value; }
  }
  if (value === null || typeof value !== 'object') return value;
  return Object.fromEntries(Object.keys(value).sort().map((key) => [key, orderedKeys(value[key])]));
}

function traceNormalizer(identities) {
  const byValue = new Map();
  for (const [role, value] of Object.entries(identities)) {
    if (!role || typeof value !== 'string' || !value) throw new TypeError('trace identity needs a role and value');
    const key = value.toLowerCase();
    if (byValue.has(key)) throw new TypeError('trace identity has more than one role: ' + role);
    byValue.set(key, role);
  }
  return make(undefined, { opaqueId(kind, value) {
    const role = byValue.get(value.toLowerCase());
    if (!role) return value;
    const casing = kind === 'uuid' && value !== value.toLowerCase() ? ':upper' : '';
    return `<trace-id:${kind}:${role}>${casing}`;
  } });
}

function normalizeEvent(event, normalizer) {
  if (event?.type === 'mqtt-input') return event;
  const normalized = normalizer.value(orderedKeys(event));
  if (event?.type === 'sql-effect' && event.table === 'device_data') {
    // These timestamps came from the input fixture, not from the edge clock.
    normalized.row.recorded_at = event.row.recorded_at;
  }
  return normalized;
}

function firstDifference(expected, actual, expectedIDs = {}, actualIDs = {}) {
  if (!Array.isArray(expected) || !Array.isArray(actual)) throw new TypeError('expected two event arrays');
  const left = traceNormalizer(expectedIDs), right = traceNormalizer(actualIDs);
  for (let index = 0; index < Math.max(expected.length, actual.length); index++) {
    const a = index < expected.length ? normalizeEvent(expected[index], left) : null;
    const b = index < actual.length ? normalizeEvent(actual[index], right) : null;
    if (index >= expected.length || index >= actual.length || !isDeepStrictEqual(a, b)) {
      return { index, expected: a, actual: b };
    }
  }
  return null;
}

function comparableEvents(trace) {
  if (trace.scenario !== 'ack-history') return trace.events;
  const { events } = trace;
  const isMarker = (event, id) => event.type === 'checkpoint' && event.id === id;
  const start = events.findIndex(event => isMarker(event, 'history-writer-release'));
  const end = events.findIndex(event => isMarker(event, 'settled'));
  if (start < 0 || end <= start) return events;

  const comparable = events.slice(0, start + 1);
  const history = [];
  for (const event of events.slice(start + 1, end)) {
    if (event.type === 'sql-effect' && event.table === 'device_data' &&
        event.operation === 'INSERT' && event.row.deveui === SENSOR) {
      history.push(event);
      continue;
    }
    if (!isIndependentValveEffect(event)) comparable.push(...history.splice(0));
    comparable.push(event);
  }
  return comparable.concat(history, events.slice(end));
}

function isIndependentValveEffect(event) {
  if (event.type === 'http-response') return event.id === 'history-open';
  if (event.type !== 'sql-effect') return false;
  switch (event.table) {
    case 'valve_actuation_expectations':
    case 'applied_commands':
      return event.row.device_eui === VALVE;
    case 'actuator_log':
    case 'devices':
      return event.row.deveui === VALVE;
    default:
      return false;
  }
}

function firstTraceDifference(expected, actual) {
  if (expected.scenario !== actual.scenario) throw new Error('trace scenarios differ');
  return firstDifference(comparableEvents(expected), comparableEvents(actual), expected.identities, actual.identities);
}

function reorderEnqueue(trace) {
  const effect = trace.events.findIndex(event => event.type === 'radio-effect' && event.effect.fn === 'enqueue');
  const ack = trace.events.findIndex(event => event.type === 'radio-reply' && event.rpc === 'enqueue');
  if (effect < 0 || ack <= effect) return null;
  const events = trace.events.slice();
  [events[effect], events[ack]] = [events[ack], events[effect]];
  return { scenario: trace.scenario, events, identities: trace.identities };
}

module.exports = { firstDifference, firstTraceDifference, reorderEnqueue };

if (require.main === module) {
  try {
    const { readFileSync } = require('node:fs');
    const files = process.argv.slice(2);
    if (files.length !== 2) throw new Error('usage: node compare.js EXPECTED.json ACTUAL.json');
    const traces = files.map(file => {
      const trace = JSON.parse(readFileSync(file, 'utf8'));
      if (trace.error || trace.cleanupError) throw new Error('incomplete trace: ' + file);
      return trace;
    });
    const difference = firstTraceDifference(...traces);
    console.log(JSON.stringify({ difference }, null, 2));
    process.exitCode = difference ? 1 : 0;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 2;
  }
}
