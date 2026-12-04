'use strict';
// Self-test of the hosted EB7a gate. It proves the gate cannot pass vacuously: the pure
// verdicts in ci-gate.js reject missing, unexecuted or miscounted results, and the real
// runner and mutation gate exit nonzero with an export-specific diagnostic when the
// projector export is absent. The export is suppressed only in an isolated copy of the
// package under the OS temp directory; no product file is edited, and the test checks that.
//
//   node --test scripts/eb7a-outcomes/ci-guard.test.js
const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const gate = require('./ci-gate');

const ROOT = path.resolve(__dirname, '../..');
const PROFILES = { bcm2712: 'full_raspberrypi_bcm27xx_bcm2712', bcm2709: 'full_raspberrypi_bcm27xx_bcm2709' };
const EXPORT_LINE = 'module.exports.projectValveOutcome = projectValveOutcome;';
const sha256 = (file) => crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');

function sealedReport() {
  const fixtures = {};
  for (let i = 0; i < 23; i += 1) fixtures[`pass-${i}`] = { status: 'PASS', steps: [{ name: 'step', status: 'PASS' }] };
  for (let i = 0; i < 2; i += 1) fixtures[`partial-${i}`] = { status: 'PARTIAL', steps: [{ name: 'step', status: 'PASS' }] };
  for (let i = 0; i < 2; i += 1) fixtures[`held-${i}`] = { status: 'HELD' };
  fixtures[gate.RULES_ID] = { status: 'PASS', steps: Array.from({ length: 207 }, (_, i) => ({ name: `rule ${i}`, status: 'PASS' })) };
  const formatter = {};
  for (let i = 0; i < 13; i += 1) formatter[`vector-${i}`] = { status: 'PASS' };
  return { projector: true, fixtures, formatter };
}
const mutated = (change) => { const report = sealedReport(); change(report); return gate.runVerdict(report); };
const problem = (verdict, text) => verdict.problems.some((line) => line.includes(text));

test('the sealed totals pass', () => {
  const verdict = gate.runVerdict(sealedReport());
  assert.deepEqual(verdict.problems, []);
  assert.equal(verdict.ok, true);
  assert.equal(verdict.totals.scenarios, 27);
  assert.deepEqual(verdict.totals.fixtures, { PASS: 23, PARTIAL: 2, HELD: 2 });
});

test('a missing projector export fails with an export-specific diagnostic', () => {
  const verdict = mutated((report) => {
    report.projector = false;
    for (const entry of Object.values(report.fixtures)) { if (entry.status !== 'HELD') entry.status = 'BASELINE ONLY'; for (const step of entry.steps || []) step.status = 'BASELINE ONLY'; }
  });
  assert.equal(verdict.ok, false);
  assert.ok(problem(verdict, 'projectValveOutcome is not exported'));
});

test('a fixture or a step that was not executed fails', () => {
  for (const status of ['BASELINE ONLY', 'NOT RUN']) {
    assert.ok(problem(mutated((report) => { report.fixtures['pass-0'].status = status; }), `fixture status ${status}`), `fixture ${status}`);
    assert.ok(problem(mutated((report) => { report.fixtures['pass-1'].steps[0].status = status; }), `step status ${status}`), `step ${status}`);
    assert.ok(problem(mutated((report) => { report.fixtures['held-0'] = { status }; }), `fixture status ${status}`), `held slot ${status}`);
  }
});

test('totals that differ from the sealed ones fail', () => {
  assert.ok(problem(mutated((report) => { report.fixtures['pass-0'].status = 'PARTIAL'; }), 'status PASS: 22, sealed 23'));
  assert.ok(problem(mutated((report) => { report.fixtures['partial-0'].status = 'PASS'; }), 'status PARTIAL: 1, sealed 2'));
  assert.ok(problem(mutated((report) => { report.fixtures['held-0'].status = 'PASS'; }), 'status HELD: 1, sealed 2'));
  assert.ok(problem(mutated((report) => { report.fixtures['pass-0'].status = 'RECORDED ONLY'; }), 'status RECORDED ONLY: 1, sealed 0'));
  assert.ok(problem(mutated((report) => { report.fixtures['pass-0'].status = 'FAIL'; }), 'status FAIL: 1, sealed 0'));
  assert.ok(problem(mutated((report) => { delete report.fixtures['pass-0']; }), 'status PASS: 22, sealed 23'));
  assert.ok(problem(mutated((report) => { report.fixtures['extra'] = { status: 'PASS', steps: [] }; }), 'status PASS: 24, sealed 23'));
});

test('the 207 projection-rule controls are counted outside the scenarios', () => {
  assert.ok(problem(mutated((report) => { report.fixtures[gate.RULES_ID].steps.pop(); }), 'projection-rule controls: 206, sealed 207'));
  assert.ok(problem(mutated((report) => { report.fixtures[gate.RULES_ID].steps.push({ name: 'extra', status: 'PASS' }); }), 'projection-rule controls: 208, sealed 207'));
  assert.ok(problem(mutated((report) => { report.fixtures[gate.RULES_ID].steps[0].status = 'FAIL'; }), 'projection-rule controls: 206, sealed 207'));
  assert.ok(problem(mutated((report) => { delete report.fixtures[gate.RULES_ID]; }), `${gate.RULES_ID} is missing`));
  // The rule controls do not change the scenario counts.
  assert.deepEqual(gate.runVerdict(sealedReport()).totals.fixtures, { PASS: 23, PARTIAL: 2, HELD: 2 });
});

test('the 13 formatter vectors are counted', () => {
  assert.ok(problem(mutated((report) => { delete report.formatter['vector-0']; }), 'formatter vectors: 12, sealed 13'));
  assert.ok(problem(mutated((report) => { report.formatter['vector-0'].status = 'FAIL'; }), 'formatter vectors: 12, sealed 13'));
});

test('a both-profile run propagates every failure, including a spawn error', () => {
  const ok = { profile: 'bcm2712', status: 0, signal: null, error: undefined };
  assert.equal(gate.aggregateExit([ok, { ...ok, profile: 'bcm2709' }]).code, 0);
  assert.equal(gate.aggregateExit([ok, { ...ok, profile: 'bcm2709', status: 1 }]).code, 1);
  assert.equal(gate.aggregateExit([{ ...ok, status: 1 }, { ...ok, profile: 'bcm2709' }]).code, 1);
  assert.equal(gate.aggregateExit([ok, { ...ok, profile: 'bcm2709', status: null, signal: 'SIGKILL' }]).code, 1);
  assert.equal(gate.aggregateExit([ok, { ...ok, profile: 'bcm2709', status: null }]).code, 1);
  assert.equal(gate.aggregateExit([]).code, 1);
  // A real spawn error: the program does not exist.
  const spawned = spawnSync(path.join(os.tmpdir(), 'eb7a-ci-guard-no-such-program'), [], { encoding: 'utf8' });
  assert.ok(spawned.error, 'spawnSync reports the error');
  const verdict = gate.aggregateExit([ok, { profile: 'bcm2709', status: spawned.status, signal: spawned.signal, error: spawned.error }]);
  assert.equal(verdict.code, 1);
  assert.ok(verdict.problems.some((line) => line.startsWith('bcm2709: could not run')));
});

test('the mutation gate fails on a survivor and on a short or wrong-sized inventory', () => {
  const rows = (n) => Array.from({ length: n }, (_, i) => ({ id: `m${i}`, target: 'projector', killed: true, kinds: ['assertion'] }));
  assert.equal(gate.mutantVerdict(rows(172), { expectEntries: 172 }).ok, true);
  assert.ok(gate.mutantVerdict(rows(171)).problems.some((line) => line.includes('inventory is short')));
  assert.ok(gate.mutantVerdict(rows(173), { expectEntries: 172 }).problems.some((line) => line.includes('expected 172')));
  const survivor = rows(172); survivor[5].killed = false;
  const verdict = gate.mutantVerdict(survivor, { expectEntries: 172 });
  assert.equal(verdict.ok, false);
  assert.ok(verdict.problems.some((line) => line.includes('1 mutants survived: m5')));
});

test('detections are tallied as assertion, assertion and throw, throw only, or static', () => {
  assert.equal(gate.detectionKind('x / y: expected a to equal b'), 'assertion');
  assert.equal(gate.detectionKind('x / y: projector threw: boom'), 'throw');
  assert.equal(gate.detectionKind('check threw: boom'), 'throw');
  const rows = [
    { id: 'a', killed: true, kinds: ['assertion'] },
    { id: 'b', killed: true, kinds: ['assertion', 'throw'] },
    { id: 'c', killed: true, kinds: ['throw'] },
    { id: 'd', killed: true, kinds: ['static'] },
  ];
  assert.deepEqual(gate.mutantVerdict(rows, { minEntries: 4 }).tally, { assertion: 1, assertionAndThrow: 1, throwOnly: 1, static: 1 });
});

// ---- the real runner and mutation gate against an isolated copy without the export

// Mirror `real` into `tmp` as symlinks, except the path named by `override`, which is copied.
function mirror(real, tmp, override) {
  fs.mkdirSync(tmp, { recursive: true });
  const [head, ...rest] = override;
  for (const name of fs.readdirSync(real)) {
    const from = path.join(real, name);
    const to = path.join(tmp, name);
    if (name !== head) fs.symlinkSync(from, to);
    else if (rest.length) mirror(from, to, rest);
    else fs.cpSync(from, to, { recursive: true });
  }
}

function isolatedRoot(profile, { suppressExport }) {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'eb7a-ci-guard-'));
  fs.mkdirSync(path.join(tmp, 'scripts'), { recursive: true });
  fs.cpSync(__dirname, path.join(tmp, 'scripts', 'eb7a-outcomes'), { recursive: true });
  fs.symlinkSync(path.join(ROOT, 'docs'), path.join(tmp, 'docs'));
  mirror(path.join(ROOT, 'conf', PROFILES[profile]), path.join(tmp, 'conf', PROFILES[profile]), ['files', 'usr', 'share', 'node-red', 'osi-valve-control']);
  const index = path.join(tmp, 'conf', PROFILES[profile], 'files/usr/share/node-red/osi-valve-control/index.js');
  const source = fs.readFileSync(index, 'utf8');
  assert.equal(source.split(EXPORT_LINE).length, 2, 'the export line is present exactly once in the isolated copy');
  if (suppressExport) fs.writeFileSync(index, source.replace(EXPORT_LINE, '/* export suppressed in this isolated copy */'));
  return { tmp, index };
}

function child(tmp, script, args) {
  return spawnSync(process.execPath, [path.join(tmp, 'scripts', 'eb7a-outcomes', script), ...args], { encoding: 'utf8', env: { ...process.env, NODE_NO_WARNINGS: '1' } });
}

for (const profile of Object.keys(PROFILES)) {
  test(`${profile}: a copy without the projector export fails the runner and the mutation gate; the normal copy is green`, () => {
    const realIndex = path.join(ROOT, 'conf', PROFILES[profile], 'files/usr/share/node-red/osi-valve-control/index.js');
    const before = sha256(realIndex);
    const normal = isolatedRoot(profile, { suppressExport: false });
    const bare = isolatedRoot(profile, { suppressExport: true });
    try {
      assert.notEqual(sha256(bare.index), before, 'the isolated copy lost the export');
      assert.equal(sha256(normal.index), before, 'the control copy is byte-identical to the product file');
      const green = child(normal.tmp, 'run.js', ['--profile', profile, '--ci-precheck']);
      assert.equal(green.status, 0, green.stdout + green.stderr);
      assert.match(green.stdout, /CI precheck OK/);
      const red = child(bare.tmp, 'run.js', ['--profile', profile, '--ci-precheck']);
      assert.notEqual(red.status, 0, 'the runner must fail without the export');
      assert.match(red.stderr, /projectValveOutcome is not exported by osi-valve-control\/index\.js/);
      const redCi = child(bare.tmp, 'run.js', ['--profile', profile, '--ci', '--check-baseline', path.join(bare.tmp, 'scripts/eb7a-outcomes/baseline', `pin-43b16dcac-${profile}.json`)]);
      assert.notEqual(redCi.status, 0, 'the full CI run must fail without the export');
      assert.match(redCi.stderr, /projectValveOutcome is not exported by osi-valve-control\/index\.js/);
      const redMutants = child(bare.tmp, 'mutants.js', ['--profile', profile, '--expect-entries', '172']);
      assert.notEqual(redMutants.status, 0, 'the mutation gate must fail without the export');
      assert.match(redMutants.stderr, /projectValveOutcome is not exported by osi-valve-control\/index\.js/);
    } finally {
      fs.rmSync(normal.tmp, { recursive: true, force: true });
      fs.rmSync(bare.tmp, { recursive: true, force: true });
    }
    assert.equal(sha256(realIndex), before, 'the product file was not touched');
  });
}

test('the CI flags refuse an incomplete setup before any producer runs', () => {
  const both = spawnSync(process.execPath, [path.join(__dirname, 'run.js'), '--profile', 'both', '--ci'], { encoding: 'utf8', env: { ...process.env, NODE_NO_WARNINGS: '1' } });
  assert.notEqual(both.status, 0);
  assert.match(both.stderr, /--ci needs --baseline-dir and --baseline-pin/);
  const missing = spawnSync(process.execPath, [path.join(__dirname, 'run.js'), '--profile', 'both', '--ci', '--baseline-dir', path.join(os.tmpdir(), 'eb7a-no-such-dir'), '--baseline-pin', '43b16dcac'], { encoding: 'utf8', env: { ...process.env, NODE_NO_WARNINGS: '1' } });
  assert.notEqual(missing.status, 0);
  assert.match(missing.stderr, /the golden for bcm2712 is missing/);
  const single = spawnSync(process.execPath, [path.join(__dirname, 'run.js'), '--profile', 'bcm2712', '--ci'], { encoding: 'utf8', env: { ...process.env, NODE_NO_WARNINGS: '1' } });
  assert.notEqual(single.status, 0);
  assert.match(single.stderr, /--ci needs --check-baseline/);
});
