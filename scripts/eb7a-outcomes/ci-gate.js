'use strict';
// Pure verdicts for the hosted EB7a outcome gate. No I/O, no producers, no clock: run.js,
// mutants.js and ci-guard.test.js call these with a report or a list of results.
//
// The sealed totals are the independent gate's counts at the reviewed head: 27 scenario
// fixtures with 23 PASS, 2 PARTIAL and 2 HELD; 207 projection-rule controls (kept outside the
// scenario counts); 13 formatter vectors; 172 mutation-gate entries (170 mutants plus two
// adapter entries). A change that moves a total has to move the number here in the same commit.
const SEALED = Object.freeze({
  fixtures: Object.freeze({ PASS: 23, PARTIAL: 2, HELD: 2 }),
  rules: 207,
  formatter: 13,
  mutantEntries: 172,
});
const RULES_ID = 'negatives:projection-rules';
const NOT_EXECUTED = new Set(['BASELINE ONLY', 'NOT RUN']);

function countBy(values) {
  const out = {};
  for (const value of values) out[value] = (out[value] || 0) + 1;
  return out;
}

// A report from run.js evaluate(). `expect` may override the sealed totals.
function runVerdict(report, expect = SEALED) {
  const problems = [];
  if (!report || typeof report !== 'object') return { ok: false, problems: ['no report'], totals: null };
  if (report.projector !== true) problems.push('projectValveOutcome is not exported by osi-valve-control/index.js: every fixture would be BASELINE ONLY');
  const fixtures = report.fixtures && typeof report.fixtures === 'object' ? report.fixtures : {};
  const scenarioIds = Object.keys(fixtures).filter((id) => id !== RULES_ID);
  for (const id of Object.keys(fixtures)) {
    const entry = fixtures[id];
    if (NOT_EXECUTED.has(entry.status)) problems.push(`${id}: fixture status ${entry.status}`);
    for (const step of entry.steps || []) {
      if (NOT_EXECUTED.has(step.status)) problems.push(`${id} / ${step.name}: step status ${step.status}`);
    }
  }
  const statusCounts = countBy(scenarioIds.map((id) => fixtures[id].status));
  const expectedFixtures = expect.fixtures;
  for (const status of new Set([...Object.keys(statusCounts), ...Object.keys(expectedFixtures)])) {
    const got = statusCounts[status] || 0;
    const want = expectedFixtures[status] || 0;
    if (got !== want) problems.push(`scenario fixtures with status ${status}: ${got}, sealed ${want}`);
  }
  const rules = fixtures[RULES_ID];
  const ruleSteps = rules && Array.isArray(rules.steps) ? rules.steps : [];
  const rulePass = ruleSteps.filter((step) => step.status === 'PASS').length;
  if (!rules) problems.push(`${RULES_ID} is missing`);
  if (rulePass !== expect.rules) problems.push(`passing projection-rule controls: ${rulePass}, sealed ${expect.rules}`);
  if (ruleSteps.length !== rulePass) problems.push(`${ruleSteps.length - rulePass} projection-rule controls are not PASS`);
  const formatter = report.formatter && typeof report.formatter === 'object' ? Object.values(report.formatter) : [];
  const formatterPass = formatter.filter((entry) => entry.status === 'PASS').length;
  if (formatterPass !== expect.formatter) problems.push(`passing formatter vectors: ${formatterPass}, sealed ${expect.formatter}`);
  if (formatter.length !== formatterPass) problems.push(`${formatter.length - formatterPass} formatter vectors are not PASS`);
  return { ok: problems.length === 0, problems, totals: { scenarios: scenarioIds.length, fixtures: statusCounts, rules: { pass: rulePass, total: ruleSteps.length }, formatter: { pass: formatterPass, total: formatter.length } } };
}

// Exit status for the both-profile run. `results` is one entry per profile with the child's
// spawnSync outcome: a spawn error, a signal or a missing status is a failure like a nonzero exit.
function aggregateExit(results) {
  const problems = [];
  if (!Array.isArray(results) || results.length === 0) return { code: 1, problems: ['no profile was run'] };
  for (const result of results) {
    if (result.error) problems.push(`${result.profile}: could not run (${result.error.message || result.error})`);
    else if (result.signal) problems.push(`${result.profile}: ended by signal ${result.signal}`);
    else if (result.status !== 0) problems.push(`${result.profile}: exit ${result.status === null || result.status === undefined ? 'unknown' : result.status}`);
  }
  return { code: problems.length ? 1 : 0, problems };
}

// How a failing step was detected. A throw is counted as a failed step by the runner; it shows
// the projector crashed on that input, not that the intended rule fired.
function detectionKind(mismatch) {
  return /projector threw|check threw/.test(String(mismatch || '')) ? 'throw' : 'assertion';
}

// Rows of the mutation gate: { id, target, killed, kinds }. `expectEntries` pins the exact total.
function mutantVerdict(rows, { expectEntries = null, minEntries = SEALED.mutantEntries } = {}) {
  const problems = [];
  const survivors = rows.filter((row) => !row.killed).map((row) => row.id);
  if (survivors.length) problems.push(`${survivors.length} mutants survived: ${survivors.join(', ')}`);
  if (rows.length < minEntries) problems.push(`the mutation inventory is short: ${rows.length} entries, sealed ${minEntries}`);
  if (expectEntries !== null && rows.length !== expectEntries) problems.push(`the mutation inventory has ${rows.length} entries, expected ${expectEntries}`);
  const tally = { assertion: 0, assertionAndThrow: 0, throwOnly: 0, static: 0 };
  for (const row of rows.filter((entry) => entry.killed)) {
    const kinds = new Set(row.kinds || []);
    if (kinds.has('static')) tally.static += 1;
    else if (kinds.has('throw') && kinds.has('assertion')) tally.assertionAndThrow += 1;
    else if (kinds.has('throw')) tally.throwOnly += 1;
    else tally.assertion += 1;
  }
  return { ok: problems.length === 0, problems, survivors, tally };
}

module.exports = { SEALED, RULES_ID, runVerdict, aggregateExit, detectionKind, mutantVerdict };
