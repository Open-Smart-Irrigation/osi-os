'use strict';

const { isDeepStrictEqual } = require('node:util');
const { make } = require('../lib/normalize');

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

function firstDifference(expected, actual, expectedIDs = {}, actualIDs = {}) {
  if (!Array.isArray(expected) || !Array.isArray(actual)) throw new TypeError('expected two event arrays');
  const left = traceNormalizer(expectedIDs), right = traceNormalizer(actualIDs);
  for (let index = 0; index < Math.max(expected.length, actual.length); index++) {
    const a = index < expected.length ? left.value(orderedKeys(expected[index])) : null;
    const b = index < actual.length ? right.value(orderedKeys(actual[index])) : null;
    if (index >= expected.length || index >= actual.length || !isDeepStrictEqual(a, b)) {
      return { index, expected: a, actual: b };
    }
  }
  return null;
}

function firstTraceDifference(expected, actual) {
  return firstDifference(expected.events, actual.events, expected.identities, actual.identities);
}

module.exports = { firstDifference, firstTraceDifference };

if (require.main === module) {
  try {
    const { readFileSync } = require('node:fs');
    const files = process.argv.slice(2);
    if (files.length !== 2) throw new Error('usage: node compare.js EXPECTED.json ACTUAL.json');
    const difference = firstTraceDifference(...files.map(file => JSON.parse(readFileSync(file, 'utf8'))));
    console.log(JSON.stringify({ difference }, null, 2));
    process.exitCode = difference ? 1 : 0;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 2;
  }
}
