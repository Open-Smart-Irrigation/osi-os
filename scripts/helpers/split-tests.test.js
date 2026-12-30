'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const { parsePartFile } = require('./split-tests');
const { verify } = require('../verify-test-inventory');

const SCRIPTS = path.resolve(__dirname, '..');
const ROOT = path.dirname(SCRIPTS);
const HELPER = path.join(__dirname, 'split-tests.js');

const partFile = (helper, source) => `'use strict';\n\nrequire('${helper}').runPart(__filename, './${source}');\n`;

// Every problem in the set of part files of one directory. An empty part file
// would pass on its own, so each must hold exactly the call that runs its part.
function partProblems(dir, helper = './helpers/split-tests') {
  const files = fs.readdirSync(dir);
  const groups = new Map();
  const problems = [];
  for (const file of files) {
    const parsed = parsePartFile(file);
    if (!parsed) continue;
    groups.set(parsed.source, [...(groups.get(parsed.source) || []), parsed]);
    if (fs.readFileSync(path.join(dir, file), 'utf8') !== partFile(helper, parsed.source)) problems.push(`${file}: must only run its part of ./${parsed.source}`);
  }
  for (const file of files.filter((name) => name.endsWith('.test.js') && !parsePartFile(name))) {
    const splits = /\bsplitTests\(require\('node:test'\)\)/.test(fs.readFileSync(path.join(dir, file), 'utf8'));
    if (splits && !groups.has(file)) problems.push(`${file}: splits its tests but has no part files`);
    if (!splits && groups.has(file)) problems.push(`${file}: has part files but does not split its tests`);
  }
  for (const [source, parts] of groups) {
    if (!files.includes(source)) problems.push(`${source}: part files without it`);
    const of = parts[0].of;
    const have = parts.map((p) => `${p.part}/${p.of}`).sort();
    const want = Array.from({ length: of }, (_, i) => `${i + 1}/${of}`).sort();
    if (JSON.stringify(have) !== JSON.stringify(want)) problems.push(`${source}: parts ${have.join(', ')}; expected ${want.join(', ')}`);
  }
  return problems;
}

function fixture(t, parts, body) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-split-tests-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  fs.writeFileSync(path.join(dir, 'long.test.js'), `const { splitTests } = require(${JSON.stringify(HELPER)});\nconst test = splitTests(require('node:test'));\n${body}`);
  for (const name of parts) fs.writeFileSync(path.join(dir, name), partFile(HELPER, 'long.test.js'));
  return dir;
}

function run(dir, file) {
  const env = { ...process.env };
  delete env.NODE_TEST_CONTEXT;
  const result = spawnSync(process.execPath, ['--test', '--test-reporter=tap', path.join(dir, file)], { encoding: 'utf8', env });
  return { status: result.status, names: [...result.stdout.matchAll(/^ *(?:not )?ok \d+ - (case \d+)$/gm)].map((m) => m[1]) };
}

const SEVEN = "for (let i = 1; i <= 7; i += 1) test(`case ${i}`, () => {});\n";
const THREE = [1, 2, 3].map((k) => `long.part${k}of3.test.js`);

test('every split test file in scripts/ has each of its parts exactly once', () => {
  assert.deepEqual(partProblems(SCRIPTS), []);
});

// verify-test-inventory.js accepts a test file that is excluded with a reason,
// and leaves out of `status` a file that no workflow names. A part file has to
// be run by a workflow.
test('part files are only in scripts/ and a workflow runs each of them', () => {
  const { status } = verify(ROOT);
  const here = fs.readdirSync(SCRIPTS).filter(parsePartFile).map((file) => `scripts/${file}`);
  assert.ok(here.length > 0);
  assert.deepEqual(here.filter((file) => status.get(file)?.kind !== 'run'), []);
  assert.deepEqual([...status.keys()].filter((file) => parsePartFile(file) && path.dirname(file) !== 'scripts'), []);
});

test('the parts together run each test exactly once; the file itself runs all', (t) => {
  const dir = fixture(t, THREE, SEVEN);
  const all = run(dir, 'long.test.js').names;
  assert.equal(all.length, 7);
  const parts = THREE.map((name) => run(dir, name).names);
  assert.deepEqual(parts.map((p) => p.length), [3, 2, 2]);
  assert.deepEqual(parts.flat().sort(), [...all].sort());
});

test('a failing test fails its part and no other', (t) => {
  const dir = fixture(t, THREE, `${SEVEN}test('case 8', () => { throw new Error('broken'); });\n`);
  assert.deepEqual(THREE.map((name) => run(dir, name).status), [0, 1, 0]);
});

test('a part without a test, a wrong name and a second selection fail', (t) => {
  const dir = fixture(t, THREE, "test('case 1', () => {});\n");
  assert.deepEqual(THREE.map((name) => run(dir, name).status), [0, 1, 1]);
  for (const name of ['long.part4of3.test.js', 'other.part1of3.test.js']) {
    fs.copyFileSync(path.join(dir, THREE[0]), path.join(dir, name));
    assert.equal(run(dir, name).status, 1, name);
  }
  const twice = path.join(fixture(t, THREE, SEVEN), THREE[0]);
  fs.appendFileSync(twice, partFile(HELPER, 'long.test.js'));
  assert.equal(run(path.dirname(twice), THREE[0]).status, 1, 'a second selection');
});

test('a missing, extra or renumbered part file and an unsplit source are reported', (t) => {
  const cases = [
    [THREE, SEVEN, null],
    [THREE.slice(0, 2), SEVEN, /expected 1\/3, 2\/3, 3\/3/],
    [[...THREE, 'long.part1of2.test.js'], SEVEN, /parts 1\/2, 1\/3/],
    [[], SEVEN, /has no part files/],
  ];
  for (const [parts, body, want] of cases) {
    const problems = partProblems(fixture(t, parts, body), HELPER);
    if (want) assert.match(problems.join('\n'), want); else assert.deepEqual(problems, []);
  }
  const dir = fixture(t, THREE, SEVEN);
  fs.writeFileSync(path.join(dir, 'long.test.js'), "require('node:test')('case 1', () => {});\n");
  assert.match(partProblems(dir, HELPER).join('\n'), /does not split its tests/);
});

test('an empty, commented-out or extended part file is reported', (t) => {
  const line = partFile(HELPER, 'long.test.js');
  for (const text of ['', line.replace('require', '// require'), `process.exit(0);\n${line}`]) {
    const dir = fixture(t, THREE, SEVEN);
    fs.writeFileSync(path.join(dir, THREE[1]), text);
    assert.deepEqual(partProblems(dir, HELPER), [`${THREE[1]}: must only run its part of ./long.test.js`]);
  }
});
