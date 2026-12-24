'use strict';

// A required check whose work is split over parallel jobs reports through one
// last job that carries the check's name. That job must wait for every part
// and fail unless each one succeeded: GitHub counts a skipped required check
// as passed, and nothing waits for a job that is missing from `needs`.
//
// Parts are named <check>-<part>. Every other job of such a workflow must be
// listed here as standing alone, so a new job cannot be forgotten.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { parseYaml } = require('./verify-test-inventory');

const WORKFLOWS = path.resolve(__dirname, '..', '.github', 'workflows');
const SPLIT = [
  { file: 'verify-sync-flow.yml', checks: ['verify-sync-flow'], alone: [] },
  { file: 'migrations.yml', checks: ['migrations'], alone: ['cutover-rehearsal'] },
  { file: 'release-smoke.yml', checks: ['release-runtime-smoke', 'release-stock-runtime-smoke'], alone: [] },
];

const sorted = (list) => JSON.stringify([...list].sort());

function problems(text, { file, checks, alone }) {
  const { jobs, defaults } = parseYaml(text, file);
  const found = [];
  // The final job relies on the default shell, which stops at the first failed test.
  if (defaults !== undefined) found.push('workflow defaults could change the shell of the final job');
  const known = new Set([...checks, ...alone]);
  for (const check of checks) {
    const last = jobs[check];
    if (!last) { found.push(`${check}: no such job`); continue; }
    const parts = Object.keys(jobs).filter((id) => id.startsWith(`${check}-`) && !known.has(id));
    parts.forEach((id) => known.add(id));
    if (parts.length < 2) found.push(`${check}: fewer than two parts`);
    if (last.name !== undefined && last.name !== check) found.push(`${check}: reports as "${last.name}"`);
    if (last.if !== '${{ always() }}') found.push(`${check}: needs if: \${{ always() }}`);
    const extra = Object.keys(last).filter((key) => !['name', 'if', 'needs', 'runs-on', 'timeout-minutes', 'permissions', 'steps'].includes(key));
    if (extra.length) found.push(`${check}: must not set ${extra.join(', ')}`);
    if (sorted(last.needs || []) !== sorted(parts)) found.push(`${check}: needs must list exactly ${parts.join(', ')}`);
    const steps = last.steps || [];
    const step = steps[0] || {};
    if (steps.length !== 1 || Object.keys(step).sort().join() !== 'env,name,run') found.push(`${check}: needs exactly one step with name, env and run`);
    const names = Object.keys(step.env || {});
    const results = names.map((name) => step.env[name]);
    if (sorted(results) !== sorted(parts.map((id) => `\${{ needs.${id}.result }}`))) found.push(`${check}: env must hold the result of every part`);
    if (String(step.run || '').trim() !== names.map((name) => `test "$${name}" = success`).join('\n')) found.push(`${check}: must test every result for success`);
    for (const id of [check, ...parts]) {
      const lenient = [jobs[id], ...(jobs[id].steps || [])].some((item) => item['continue-on-error'] !== undefined);
      if (lenient) found.push(`${id}: continue-on-error hides a failure`);
    }
    for (const id of parts) {
      if (jobs[id].if !== undefined || jobs[id].needs !== undefined) found.push(`${id}: a part must run unconditionally`);
    }
  }
  for (const id of Object.keys(jobs)) {
    if (!known.has(id)) found.push(`${id}: neither part of a check nor listed as standing alone`);
  }
  return found;
}

for (const split of SPLIT) {
  test(`${split.file}: ${split.checks.join(' and ')} wait for every part`, () => {
    const text = fs.readFileSync(path.join(WORKFLOWS, split.file), 'utf8');
    assert.deepEqual(problems(text, split), []);
  });
}

const GOOD = `jobs:
  check-a:
    steps:
      - run: true
  check-b:
    steps:
      - run: true
  check:
    if: \${{ always() }}
    needs:
      - check-a
      - check-b
    steps:
      - name: Every part succeeded
        env:
          A: \${{ needs.check-a.result }}
          B: \${{ needs.check-b.result }}
        run: |
          test "$A" = success
          test "$B" = success
`;
const FIXTURE = { file: 'fixture.yml', checks: ['check'], alone: [] };

test('a complete final job passes', () => {
  assert.deepEqual(problems(GOOD, FIXTURE), []);
});

for (const [name, from, to, want] of [
  ['a part missing from needs', '      - check-b\n', '', /needs must list exactly/],
  ['a result that is not tested', '          test "$B" = success\n', '', /must test every result/],
  ['a result that may be skipped', 'test "$B" = success', 'test "$B" != failure', /must test every result/],
  ['one result read twice', 'needs.check-b.result', 'needs.check-a.result', /env must hold the result/],
  ['no always()', '    if: ${{ always() }}\n', '', /needs if/],
  ['success() instead of always()', 'always()', 'success()', /needs if/],
  ['a conditional part', '  check-b:\n', '  check-b:\n    if: false\n', /run unconditionally/],
  ['a part that may fail', '  check-b:\n', '  check-b:\n    continue-on-error: true\n', /hides a failure/],
  ['a job nobody waits for', 'jobs:\n', 'jobs:\n  extra:\n    steps:\n      - run: true\n', /extra: neither part/],
  ['a new part nobody waits for', 'jobs:\n', 'jobs:\n  check-c:\n    steps:\n      - run: true\n', /needs must list exactly check-c/],
  ['a workflow default shell', 'jobs:\n', 'defaults:\n  run:\n    shell: bash {0}\njobs:\n', /workflow defaults/],
  ['a default shell for the final job', '  check:\n', '  check:\n    defaults:\n      run:\n        shell: bash {0}\n', /must not set defaults/],
  ['a matrix on the final job', '  check:\n', '  check:\n    strategy:\n      fail-fast: false\n', /must not set strategy/],
  ['a renamed check', '  check:\n', '  check:\n    name: other\n', /reports as "other"/],
]) {
  test(`${name} is refused`, () => {
    assert.equal(GOOD.split(from).length, 2, 'the control changes one place');
    assert.match(problems(GOOD.replace(from, () => to), FIXTURE).join('\n'), want);
  });
}
