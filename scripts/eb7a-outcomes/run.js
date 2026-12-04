#!/usr/bin/env node
'use strict';
// EB7a slice 1: outcome fixture runner. Drives real producers (scenarios.js), projects
// through the package entry when `projectValveOutcome` exists, adapts to the fixture
// spelling (adapter.js) and compares recursively as K3 requires. At the pin, where the
// export does not exist yet, it records raw producer baselines only.
//
//   node scripts/eb7a-outcomes/run.js [--profile bcm2712|bcm2709|both] [--out report.json]
//        [--write-baseline file] [--check-baseline file]
//        [--baseline-dir dir --baseline-pin sha]   (both profiles: dir/pin-<sha>-<profile>.json)
//        [--ci]            hosted gate: needs the export, the adapter and a golden with full coverage,
//                          and fails on any BASELINE ONLY or NOT RUN fixture or step and on any total
//                          that differs from the sealed ones in ci-gate.js
//        [--ci-precheck]   only the export and adapter check, then exit
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const H = require('./harness');
const { heldDuplicateReordered } = require('./scenarios');
const gate = require('./ci-gate');
const drivers = { ...require('./scenarios').drivers, ...require('./remaining13').drivers };
const { negativeSteps } = require('./negatives');

const ROOT = H.ROOT;
const HELD = new Set(['duplicate-reordered-reports', 'refuse-capability-unavailable']);
// Scenario fixtures whose drivers are not part of this checkpoint (see REPORT).
const args = process.argv.slice(2);
const opt = (name) => { const i = args.indexOf(name); return i >= 0 ? args[i + 1] : null; };

// Same recursive comparison as scripts/verify-valve-command-fixtures.js (assertProjection):
// omitted expected properties are unconstrained; explicit null and array order are asserted.
function assertProjection(actual, expected, label) {
  if (Array.isArray(expected)) {
    assert.ok(Array.isArray(actual), label + ' must be an array');
    assert.equal(actual.length, expected.length, label + ' length');
    expected.forEach((value, i) => assertProjection(actual[i], value, `${label}[${i}]`));
  } else if (expected !== null && typeof expected === 'object') {
    assert.ok(actual !== null && typeof actual === 'object', label + ' must be an object');
    for (const [key, value] of Object.entries(expected)) {
      assert.ok(Object.hasOwn(actual, key), label + '.' + key + ' is missing');
      assertProjection(actual[key], value, label + '.' + key);
    }
  } else assert.deepEqual(actual, expected, label);
}
function compare(actual, expected, label) {
  try { assertProjection(actual, expected, label); return null; } catch (error) { return String(error.message).split('\n')[0]; }
}

function loadAdapter(profile) { try { return require('./adapter'); } catch (error) { if (error.code === 'MODULE_NOT_FOUND') return null; throw error; } }

// collect(): drive the real producers once and keep the evidence. evaluate() is then a
// pure comparison, so the mutation gate can re-evaluate recorded evidence cheaply.
async function collect(profile, { mutate } = {}) {
  H.setMutations(mutate || {});
  const valve = H.loadValve(profile, 'index.js');
  const outcomes = JSON.parse(fs.readFileSync(path.join(ROOT, 'docs/contracts/valve-command/fixtures/outcomes.json'), 'utf8'));
  const order = []; const runs = {}; const baseline = { profile, fixtures: {}, formatter: {} }; const formatter = {}; const notes = {};
  for (const c of outcomes.cases) {
    if (c.check === 'cancel_http') {
      const actual = valve.cancelHttpResponse(c.input.result, c.input.deveui);
      formatter[c.id] = { case: c, actual };
      baseline.formatter[c.id] = actual;
      continue;
    }
    if (c.check !== 'scenario') continue;
    order.push(c.id);
    if (c.id === 'duplicate-reordered-reports') {
      const held = await heldDuplicateReordered(c, profile);
      notes[c.id] = { status: 'HELD', note: 'evidence-only pin recording; nothing compared with expected' };
      baseline.fixtures[c.id] = { raw: held.raw };
      continue;
    }
    if (HELD.has(c.id)) { notes[c.id] = { status: 'HELD' }; continue; }
    if (!drivers[c.id]) { notes[c.id] = { status: 'NOT RUN', note: 'no driver in this checkpoint' }; continue; }
    const run = await drivers[c.id](c, profile);
    baseline.fixtures[c.id] = { seeds: run.seeds, raw: run.raw };
    runs[c.id] = { case: c, run };
  }
  // Projector rule negatives: not K3 fixtures, no fixture credit, no baseline entry (no producer behaviour is recorded).
  order.push('negatives:projection-rules');
  runs['negatives:projection-rules'] = { case: { expected: {} }, run: await negativeSteps(profile) };
  return { order, runs, formatter, notes, baseline };
}

function evaluate(collected, { projector, adapter, evidenceMutation, controls }) {
  const report = { projector: Boolean(projector), fixtures: {}, formatter: {} };
  for (const [id, { case: c, actual }] of Object.entries(collected.formatter)) {
    const mismatch = compare(actual, c.expected, id);
    report.formatter[id] = mismatch ? { status: 'FAIL', mismatch } : { status: 'PASS' };
  }
  for (const id of collected.order) {
    if (collected.notes[id]) { report.fixtures[id] = collected.notes[id]; continue; }
    const { case: c, run } = collected.runs[id];
    const steps = []; let failed = 0; let recorded = 0; let partial = 0; let outside = 0;
    for (const step of run.steps) {
      const entry = { name: step.name, against: step.control ? 'control' : 'fixture' };
      if (projector && adapter) {
        const evidence = evidenceMutation ? evidenceMutation(id, step) : step.evidence;
        let adapted;
        if (evidence == null) adapted = { fields: {}, sources: {} };
        else try { adapted = adapter.adaptOutcome(projector(evidence)); }
        catch (error) { adapted = { fields: { projector_threw: String(error.message) }, sources: {} }; }
        const actual = { ...adapted.fields, ...(step.raw || {}), ...(step.counters || {}) };
        const sources = { ...adapted.sources };
        for (const key of Object.keys(step.raw || {})) sources[key] = 'producer raw result';
        for (const key of Object.keys(step.counters || {})) sources[key] = 'harness counter';
        // A fixture step compares the fixture's expected fields less those withheld for want of a
        // signed mapping, plus the extra values a signed ruling adds. Withheld fields are listed, never passed.
        const withheld = step.control ? {} : (step.withheld || {});
        // `replaced`: a fixture field a CTO ruling compares differently (its replacement is in `also`). Listed, not counted partial.
        const replaced = step.control ? {} : (step.replaced || {});
        const expected = step.control || { ...Object.fromEntries(Object.entries(c.expected).filter(([k]) => !Object.hasOwn(withheld, k) && !Object.hasOwn(replaced, k))), ...(step.also || {}) };
        if (Object.keys(withheld).length) entry.withheld = withheld;
        if (Object.keys(replaced).length) entry.replaced = replaced;
        if (step.outsideMapping) { entry.status = 'OUTSIDE MAPPING'; entry.note = step.outsideMapping; outside += 1; steps.push(entry); continue; }
        let mismatch = adapted.fields.projector_threw ? id + ' / ' + step.name + ': projector threw: ' + adapted.fields.projector_threw : compare(actual, expected, id + ' / ' + step.name);
        if (!mismatch && evidence != null && adapted.fields.may_water === false) mismatch = id + ' / ' + step.name + ': may_water must never be false (silence is not evidence)';
        if (!mismatch && step.check && evidence != null) { try { mismatch = step.check(projector(evidence)) ? id + ' / ' + step.name + ': ' + step.check(projector(evidence)) : null; } catch (error) { mismatch = 'check threw: ' + error.message; } }
        if (!mismatch) {
          // Absent-field controls: a verdict with no applicable scope must not appear.
          for (const key of (step.absent || [])) if (Object.hasOwn(actual, key)) { mismatch = `${id} / ${step.name}: ${key} must be absent but is ${JSON.stringify(actual[key])}`; break; }
        }
        const unclassifiedNote = step.recordOnlyUnclassified && !Object.hasOwn(adapted.fields, 'admission') ? step.recordOnlyUnclassified : null;
        if (mismatch && (step.recordOnly || unclassifiedNote)) { entry.status = 'RECORDED'; entry.mismatch = mismatch; entry.record_reason = step.recordOnly || unclassifiedNote; recorded += 1; }
        else { entry.status = mismatch ? 'FAIL' : 'PASS'; if (mismatch) { entry.mismatch = mismatch; failed += 1; } }
        if (Object.keys(withheld).length) partial += 1;
        entry.asserted = [...Object.keys(expected), ...(step.absent || []).map((k) => k + ' (absent)')].map((k) => [k, sources[k.replace(' (absent)', '')] || (k.endsWith('(absent)') ? 'projector absence' : 'unsourced')]);
      } else entry.status = 'BASELINE ONLY';
      steps.push(entry);
    }
    const fixturePasses = steps.filter((s) => s.against === 'fixture' && s.status === 'PASS').length;
    report.fixtures[id] = { status: !projector ? 'BASELINE ONLY' : failed ? 'FAIL' : (!fixturePasses && (recorded || outside)) ? 'RECORDED ONLY' : (recorded || partial) ? 'PARTIAL' : 'PASS', outside_mapping: outside, seeds: run.seeds, steps };
  }
  return report;
}

// Hosted gate precheck: the export and the adapter have to exist before any producer is driven.
// Without the export every fixture is BASELINE ONLY and a plain run would exit 0.
function ciPrecheck(profile) {
  const problems = [];
  let valve = null;
  try { valve = H.loadValve(profile, 'index.js'); } catch (error) { problems.push(`${profile}: osi-valve-control/index.js did not load: ${error.message}`); }
  if (valve && typeof valve.projectValveOutcome !== 'function') problems.push(`${profile}: projectValveOutcome is not exported by osi-valve-control/index.js`);
  let adapter = null;
  try { adapter = require('./adapter'); } catch (error) { problems.push(`${profile}: the adapter did not load: ${error.message}`); }
  if (adapter && typeof adapter.adaptOutcome !== 'function') problems.push(`${profile}: adapter.adaptOutcome is missing`);
  return problems;
}

async function runProfile(profile) {
  const valve = H.loadValve(profile, 'index.js');
  const projector = typeof valve.projectValveOutcome === 'function' ? valve.projectValveOutcome : null;
  const adapter = projector ? loadAdapter(profile) : null;
  const collected = await collect(profile);
  const report = { profile, ...evaluate(collected, { projector, adapter }) };
  return { report, baseline: collected.baseline, collected, projector, adapter };
}

async function main() {
  const profile = opt('--profile') || 'both';
  const ci = args.includes('--ci');
  if (profile === 'both') {
    const skip = ['--profile', '--out', '--baseline-dir', '--baseline-pin'];
    const passthrough = args.filter((a, i) => !skip.includes(a) && !skip.includes(args[i - 1]));
    const dir = opt('--baseline-dir'); const pin = opt('--baseline-pin');
    const setup = [];
    if ((dir === null) !== (pin === null)) setup.push('--baseline-dir and --baseline-pin go together');
    if (ci && dir === null) setup.push('--ci needs --baseline-dir and --baseline-pin (a golden with full coverage per profile)');
    const children = [];
    for (const p of ['bcm2712', 'bcm2709']) {
      const extra = [];
      if (dir !== null && pin !== null) {
        const golden = path.join(dir, `pin-${pin}-${p}.json`);
        if (!fs.existsSync(golden)) setup.push(`the golden for ${p} is missing: ${golden}`);
        extra.push('--check-baseline', golden);
      }
      if (ci) extra.push('--require-full-coverage');
      children.push({ profile: p, extra });
    }
    if (setup.length) { for (const line of setup) console.error('CI GATE FAIL: ' + line); process.exitCode = 1; return; }
    const results = [];
    for (const { profile: p, extra } of children) {
      const out = path.join(require('node:os').tmpdir(), `eb7a-run-${p}-${process.pid}.json`);
      const r = spawnSync(process.execPath, [__filename, '--profile', p, '--out', out, ...passthrough, ...extra], { stdio: ['ignore', 'inherit', 'inherit'] });
      results.push({ profile: p, status: r.status, signal: r.signal, error: r.error });
      try { fs.rmSync(out); } catch (_) { /* no report written */ }
    }
    const verdict = gate.aggregateExit(results);
    for (const line of verdict.problems) console.error('FAIL ' + line);
    console.log('both profiles: ' + results.map((r) => `${r.profile} ${r.error ? 'spawn error' : r.signal ? 'signal ' + r.signal : 'exit ' + r.status}`).join(', '));
    process.exitCode = verdict.code;
    return;
  }
  if (ci || args.includes('--ci-precheck')) {
    const problems = ciPrecheck(profile);
    for (const line of problems) console.error('CI GATE FAIL: ' + line);
    if (problems.length) { process.exitCode = 1; return; }
    if (args.includes('--ci-precheck')) { console.log(`${profile}: CI precheck OK (projectValveOutcome exported, adapter loaded)`); return; }
    if (!opt('--check-baseline')) { console.error('CI GATE FAIL: --ci needs --check-baseline'); process.exitCode = 1; return; }
  }
  const { report, baseline } = await runProfile(profile);
  const sorted = JSON.stringify(baseline, null, 2) + '\n';
  if (opt('--write-baseline')) fs.writeFileSync(opt('--write-baseline'), sorted);
  if (opt('--check-baseline')) {
    // A recorded file is a golden for the fixtures it names. Byte-compare each of them and the
    // formatter vectors; a fixture the file does not name is not covered by it and is reported.
    const golden = JSON.parse(fs.readFileSync(opt('--check-baseline'), 'utf8'));
    const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
    const ids = Object.keys(golden.fixtures);
    const differing = ids.filter((id) => !same(golden.fixtures[id], baseline.fixtures[id]));
    if (golden.profile !== baseline.profile || differing.length || !same(golden.formatter, baseline.formatter)) { report.baseline_check = 'DIFFERS: ' + differing.join(','); process.exitCode = 1; }
    else report.baseline_check = 'IDENTICAL';
    report.baseline_coverage = { golden_fixtures: ids.length, current_fixtures: Object.keys(baseline.fixtures).length, uncovered: Object.keys(baseline.fixtures).filter((id) => !ids.includes(id)) };
    if ((ci || process.argv.includes('--require-full-coverage')) && report.baseline_coverage.uncovered.length) { report.baseline_check += ' (NOT FULL COVERAGE)'; process.exitCode = 1; }
  }
  if (opt('--out')) fs.writeFileSync(opt('--out'), JSON.stringify(report, null, 2) + '\n');
  const line = (id, r) => `${profile} ${String(r.status).padEnd(13)} ${id}${r.steps ? '  steps:' + r.steps.map((s) => s.status[0]).join('') : ''}${r.mismatch ? '  ' + r.mismatch : ''}${r.note ? '  (' + r.note + ')' : ''}`;
  for (const [id, r] of Object.entries(report.fixtures)) console.log(line(id, r));
  for (const [id, r] of Object.entries(report.formatter)) console.log(line('formatter:' + id, r));
  for (const [id, r] of Object.entries(report.fixtures)) for (const s of r.steps || []) { if (s.status === 'FAIL') console.log(`  FAIL ${id} / ${s.name}: ${s.mismatch}`); else if (s.status === 'RECORDED') console.log(`  RECORDED ${id} / ${s.name}: ${s.record_reason}`); else if (s.status === 'OUTSIDE MAPPING') console.log(`  OUTSIDE MAPPING ${id} / ${s.name}: ${s.note}`); }
  if (report.baseline_check) console.log(profile + ' baseline check: ' + report.baseline_check + ' (fixtures covered ' + report.baseline_coverage.golden_fixtures + ' of ' + report.baseline_coverage.current_fixtures + ')');
  const failed = Object.values(report.fixtures).some((r) => r.status === 'FAIL') || Object.values(report.formatter).some((r) => r.status === 'FAIL');
  if (failed) process.exitCode = 1;
  if (ci) {
    const verdict = gate.runVerdict(report);
    const t = verdict.totals;
    console.log(`${profile} CI totals: ${t.scenarios} scenarios ${JSON.stringify(t.fixtures)}; rule controls ${t.rules.pass}/${t.rules.total} PASS; formatter ${t.formatter.pass}/${t.formatter.total} PASS`);
    for (const line of verdict.problems) console.error(`CI GATE FAIL (${profile}): ${line}`);
    if (!verdict.ok) process.exitCode = 1;
  }
}
if (require.main === module) main().catch((error) => { console.error(error); process.exitCode = 1; });
module.exports = { collect, evaluate, compare, assertProjection, ciPrecheck };
