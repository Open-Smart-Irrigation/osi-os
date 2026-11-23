'use strict';
// Compares two cassettes step by step after normalisation. Each step is
// judged on: status, contract headers, body, database diff, radio calls and
// MQTT publications. A difference anywhere fails the step.
const { make } = require('./normalize');
const { isDeepStrictEqual } = require('node:util');

function firstDiff(a, b, p = '$') {
  if (isDeepStrictEqual(a, b)) return null;
  if (a && b && typeof a === 'object' && typeof b === 'object' && Array.isArray(a) === Array.isArray(b)) {
    const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
    for (const k of keys) {
      if (!(k in a)) return { path: p + '.' + k, expected: '<absent>', actual: b[k] };
      if (!(k in b)) return { path: p + '.' + k, expected: a[k], actual: '<absent>' };
      const d = firstDiff(a[k], b[k], p + '.' + k);
      if (d) return d;
    }
  }
  return { path: p, expected: a, actual: b };
}

function view(step, n) {
  const v = { kind: step.kind };
  if (step.response) {
    v.status = step.response.status;
    v.headers = n.value(step.response.headers);
    v.body = n.value(step.response.json !== null ? step.response.json : step.response.text);
    v.bomUtf8 = step.response.bomUtf8;
  }
  v.db = n.value(step.db);
  v.radio = n.value((step.radio || []).map(({ id, ...r }) => r));
  v.mqtt = n.value((step.mqtt || []).map((m) => { let p; try { p = JSON.parse(m.payload); } catch { p = m.payload; } return { topic: m.topic, payload: p }; }));
  return v;
}

function compare(expected, actual, { ignore = [] } = {}) {
  const ne = make(), na = make();
  const results = [];
  const byId = new Map(actual.steps.map((s) => [s.id, s]));
  for (const e of expected.steps) {
    const a = byId.get(e.id);
    if (!a) { results.push({ id: e.id, pass: false, failures: [{ area: 'missing-step' }] }); continue; }
    const ve = view(e, ne), va = view(a, na);
    const failures = [];
    for (const area of ['status', 'headers', 'body', 'bomUtf8', 'db', 'radio', 'mqtt']) {
      if (ignore.includes(area) || ignore.includes(e.id + ':' + area)) continue;
      const d = firstDiff(ve[area], va[area]);
      if (d) failures.push({ area, ...d });
    }
    const warnings = [];
    if (!failures.length && JSON.stringify(ve.body) !== JSON.stringify(va.body)) warnings.push({ area: 'body-key-order' });
    results.push({ id: e.id, pass: failures.length === 0, failures, warnings });
  }
  return { pass: results.every((r) => r.pass), passed: results.filter((r) => r.pass).length, total: results.length, results };
}
module.exports = { compare, firstDiff, view };
