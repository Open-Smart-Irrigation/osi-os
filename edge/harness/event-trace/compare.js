'use strict';

const { isDeepStrictEqual } = require('node:util');
const { make } = require('../lib/normalize');

// Object key order is immaterial, but determines the order in which the T1
// normalizer encounters opaque IDs. Keep arrays in observation order.
function orderedKeys(value) {
  if (Array.isArray(value)) return value.map(orderedKeys);
  if (typeof value === 'string' && ((value.startsWith('{') && value.endsWith('}')) ||
      (value.startsWith('[') && value.endsWith(']')))) {
    try { return JSON.stringify(orderedKeys(JSON.parse(value))); } catch { return value; }
  }
  if (value === null || typeof value !== 'object') return value;
  return Object.fromEntries(Object.keys(value).sort().map((key) => [key, orderedKeys(value[key])]));
}

function firstDifference(expected, actual) {
  if (!Array.isArray(expected) || !Array.isArray(actual)) throw new TypeError('expected two event arrays');
  const left = make(), right = make();
  for (let index = 0; index < Math.max(expected.length, actual.length); index++) {
    const a = index < expected.length ? left.value(orderedKeys(expected[index])) : null;
    const b = index < actual.length ? right.value(orderedKeys(actual[index])) : null;
    if (index >= expected.length || index >= actual.length || !isDeepStrictEqual(a, b)) {
      return { index, expected: a, actual: b };
    }
  }
  return null;
}

module.exports = { firstDifference };

if (require.main === module) {
  try {
    const { readFileSync } = require('node:fs');
    const files = process.argv.slice(2);
    if (files.length !== 2) throw new Error('usage: node compare.js EXPECTED.json ACTUAL.json');
    const difference = firstDifference(...files.map(file => JSON.parse(readFileSync(file, 'utf8')).events));
    console.log(JSON.stringify({ difference }, null, 2));
    process.exitCode = difference ? 1 : 0;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 2;
  }
}
