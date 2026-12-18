'use strict';

const { spawnSync } = require('node:child_process');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { after } = test;

const REPO = path.resolve(__dirname, '..');
const TARGET = path.join(REPO, 'scripts/reconcile-ledger-numbering.test.js');
const HELPER = path.join(REPO, 'scripts/helpers/test-owned-scratch.js');
const SELECTED_PATTERN = 'buildMainIndex builds exact';
const SELECTED_TEST = 'buildMainIndex builds exact + header-stripped indices keyed correctly';
const ASSERTION_TOKEN = 'RECONCILE_SCRATCH_ASSERTION_TOKEN_R2';
const REACHED_MARKER = 'RECONCILE_SCRATCH_REACHED_AFTER_OWNED_BIN_WRITE_R2';
const SENTINEL = Buffer.from('private TMPDIR sentinel\n', 'utf8');
const parents = new Set();

function createPrivateParent(fixtureName = null) {
  const parent = fs.mkdtempSync(path.join(os.tmpdir(), 'reconcile-cleanup-oracle-'));
  const record = {
    parent,
    sentinel: path.join(parent, 'sentinel.bin'),
    fixture: fixtureName ? path.join(parent, fixtureName) : null,
    roots: new Set(),
  };
  try {
    parents.add(record);
  } catch (error) {
    try {
      fs.rmdirSync(parent);
    } catch (cleanupError) {
      error.cleanupError = cleanupError;
    }
    throw error;
  }
  try {
    fs.writeFileSync(record.sentinel, SENTINEL);
  } catch (error) {
    try {
      cleanupParent(record);
    } catch (cleanupError) {
      error.cleanupError = cleanupError;
    }
    throw error;
  }
  return record;
}

function discoverOwnedRoots(record) {
  const names = fs.readdirSync(record.parent);
  const allowed = new Set(['sentinel.bin']);
  if (record.fixture) allowed.add(path.basename(record.fixture));
  const roots = [];
  for (const name of names) {
    if (name.startsWith('reconcile-test-')) {
      roots.push(name);
      record.roots.add(name);
    } else if (!allowed.has(name)) {
      assert.fail(`unexpected entry in private TMPDIR: ${path.join(record.parent, name)}`);
    }
  }
  return roots;
}

function cleanupParent(record) {
  const names = fs.readdirSync(record.parent);
  const fixtureName = record.fixture ? path.basename(record.fixture) : null;
  const allowed = new Set(['sentinel.bin', ...record.roots]);
  if (fixtureName) allowed.add(fixtureName);
  const unexpected = names.filter((name) => !allowed.has(name));

  const failures = [];
  for (const name of record.roots) {
    try {
      fs.rmSync(path.join(record.parent, name), { recursive: true, force: true });
    } catch (error) {
      failures.push(error);
    }
  }
  for (const ownedPath of [record.fixture, record.sentinel]) {
    if (!ownedPath || !fs.existsSync(ownedPath)) continue;
    try {
      fs.unlinkSync(ownedPath);
    } catch (error) {
      failures.push(error);
    }
  }
  if (failures.length) throw new AggregateError(failures, 'oracle owned-path cleanup failed');
  if (unexpected.length) {
    throw new Error(`preserving private TMPDIR with unexpected entries: ${unexpected.join(', ')}`);
  }
  fs.rmdirSync(record.parent);
  parents.delete(record);
}

after(() => {
  const failures = [];
  for (const record of parents) {
    try {
      cleanupParent(record);
    } catch (error) {
      failures.push(error);
    }
  }
  if (failures.length) throw new AggregateError(failures, 'oracle private TMPDIR cleanup failed');
});

function runChild(args, tmpdir, timeout, maxBuffer) {
  const env = { ...process.env, TMPDIR: tmpdir };
  delete env.NODE_TEST_CONTEXT;
  const child = spawnSync(process.execPath, args, {
    cwd: REPO,
    encoding: 'utf8',
    env,
    maxBuffer,
    timeout,
  });
  assert.equal(child.error, undefined, `child launch/timeout/output limit: ${child.error || ''}`);
  assert.equal(child.signal, null, `child ended by signal ${child.signal}`);
  return child;
}

function assertIntentionalAssertionReached(child) {
  const output = `${child.stdout}\n${child.stderr}`;
  assert.notEqual(child.status, 0, `assertion-failure child unexpectedly passed:\n${output}`);
  assert.match(output, /(?:#|ℹ) fail 1\b/, 'failure child did not report one failed test');
  assert.match(
    output,
    new RegExp(`error:\\s*['"]${ASSERTION_TOKEN}['"]`),
    'failure child did not report the intended assertion diagnostic',
  );
  assert.ok(child.stdout.includes(REACHED_MARKER), 'failure child did not reach the post-owned.bin-write marker');
}

test('selected reconcile test leaves the private TMPDIR clean and preserves its sentinel', () => {
  const record = createPrivateParent();
  const child = runChild(
    ['--test', `--test-name-pattern=${SELECTED_PATTERN}`, TARGET],
    record.parent,
    120_000,
    2 * 1024 * 1024,
  );

  assert.equal(child.status, 0, `selected child failed:\n${child.stdout}\n${child.stderr}`);
  assert.ok(
    child.stdout.includes(SELECTED_TEST) || child.stderr.includes(SELECTED_TEST),
    `selected case was not reported; child output:\n${child.stdout}\n${child.stderr}`,
  );
  assert.match(`${child.stdout}\n${child.stderr}`, /(?:#|ℹ) pass 1\b/, 'selected child did not report exactly one passing test');

  const roots = discoverOwnedRoots(record);
  assert.deepEqual(fs.readFileSync(record.sentinel), SENTINEL, 'selected child changed the sentinel');
  assert.deepEqual(roots, [], `selected test left owned roots: ${roots.join(', ')}`);
  cleanupParent(record);
});

test('test-owned scratch cleanup runs after an assertion failure and preserves the sentinel', (t) => {
  const record = createPrivateParent('assertion-failure.cjs');
  const helperImport = JSON.stringify(HELPER);
  fs.writeFileSync(record.fixture, `
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { createTestScratch } = require(${helperImport});
const scratch = createTestScratch('reconcile-test-');
test('intentional cleanup oracle failure', () => {
  const root = scratch();
  fs.writeFileSync(path.join(root, 'owned.bin'), 'x');
  process.stdout.write('${REACHED_MARKER}\\n');
  assert.fail('${ASSERTION_TOKEN}');
});
`);

  const child = runChild(
    ['--test', record.fixture],
    record.parent,
    30_000,
    1024 * 1024,
  );
  const output = `${child.stdout}\n${child.stderr}`;
  t.diagnostic(`assertion-failure child stdout:\n${child.stdout}`);
  t.diagnostic(`assertion-failure child stderr:\n${child.stderr}`);
  assertIntentionalAssertionReached(child);

  const roots = discoverOwnedRoots(record);
  assert.deepEqual(fs.readFileSync(record.sentinel), SENTINEL, 'assertion-failure child changed the sentinel');
  assert.deepEqual(roots, [], `assertion failure left owned roots: ${roots.join(', ')}`);
  cleanupParent(record);
});

test('failure oracle rejects an owned.bin setup error before its intentional assertion', (t) => {
  const record = createPrivateParent('setup-failure.cjs');
  const helperImport = JSON.stringify(HELPER);
  fs.writeFileSync(record.fixture, `
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { createTestScratch } = require(${helperImport});
const scratch = createTestScratch('reconcile-test-');
test('owned.bin setup fails before the intentional assertion', () => {
  const root = scratch();
  fs.mkdirSync(path.join(root, 'owned.bin'));
  fs.writeFileSync(path.join(root, 'owned.bin'), 'x');
  process.stdout.write('${REACHED_MARKER}\\n');
  assert.fail('${ASSERTION_TOKEN}');
});
`);

  const child = runChild(
    ['--test', record.fixture],
    record.parent,
    30_000,
    1024 * 1024,
  );
  const output = `${child.stdout}\n${child.stderr}`;
  t.diagnostic(`setup-failure mutant child stdout:\n${child.stdout}`);
  t.diagnostic(`setup-failure mutant child stderr:\n${child.stderr}`);
  assert.notEqual(child.status, 0, `setup-failure mutant unexpectedly passed:\n${output}`);
  assert.match(output, /(?:#|ℹ) fail 1\b/, 'setup-failure mutant did not report one failed test');
  assert.match(output, /EISDIR/, 'setup-failure mutant did not fail while writing owned.bin');
  assert.equal(output.includes(ASSERTION_TOKEN), false, 'setup-failure mutant reached the intentional assertion');
  assert.equal(child.stdout.includes(REACHED_MARKER), false, 'setup-failure mutant reached the post-write marker');
  assert.throws(
    () => assertIntentionalAssertionReached(child),
    /failure child did not report the intended assertion diagnostic/,
    'parent oracle accepted a setup failure as the intentional assertion',
  );

  const roots = discoverOwnedRoots(record);
  assert.deepEqual(fs.readFileSync(record.sentinel), SENTINEL, 'setup-failure mutant changed the sentinel');
  assert.deepEqual(roots, [], `setup failure left owned roots: ${roots.join(', ')}`);
  cleanupParent(record);
});

// --- reference chain (#448) ------------------------------------------------
// The chain is memoized for the whole process (baseline-existing-db.js), so it
// is removed at process exit. Each child gets a private TMPDIR holding a
// foreign directory with the same prefix, which must survive. A preload records
// every chain root the child creates, so a run that never built one fails.

const { cliRunner } = require('../lib/osi-migrate/runner-iface');
const { ensureLedger, successInsertSql } = require('../lib/osi-migrate/ledger');
const { writeFixture } = require('../lib/osi-migrate/__tests__/helpers/migration-fixture');

const RECONCILER = path.join(REPO, 'scripts/reconcile-ledger-numbering.js');
const CHAIN_PREFIX = 'osi-reconcile-refchain-';
const FOREIGN_CHAIN = `${CHAIN_PREFIX}foreign`;

const CHAIN_SPY = `
'use strict';
const fs = require('node:fs');
const path = require('node:path');
const original = fs.mkdtempSync;
let owned;
if (process.env.CHAIN_FAIL_REMOVE === '1') {
  const remove = fs.rmSync;
  fs.rmSync = function (target, ...args) {
    if (owned && target === owned) throw new Error('CHAIN_REMOVE_FAILED');
    return remove.call(this, target, ...args);
  };
}
fs.mkdtempSync = function (prefix, ...rest) {
  const dir = original.call(this, prefix, ...rest);
  if (path.basename(String(prefix)) === '${CHAIN_PREFIX}') {
    owned = dir;
    fs.appendFileSync(process.env.CHAIN_LOG, dir + '\\n');
  }
  return dir;
};
`;

const LIBRARY_CHILD = `
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { runReconcile } = require(${JSON.stringify(RECONCILER)});
const [dbPath, migrationsDir, fixturesDir, ending] = process.argv.slice(2);
(async () => {
  for (let call = 1; call <= 2; call += 1) {
    const res = await runReconcile({ dbPath, migrationsDir, fixturesDir, log: () => {} });
    assert.equal(res.refused, false);
    assert.equal(res.summary.remapHeaderStripped, 1);
    const roots = fs.readFileSync(process.env.CHAIN_LOG, 'utf8').trim().split('\\n');
    assert.equal(roots.length, 1, 'one chain root per process');
    assert.ok(fs.existsSync(roots[0]), 'chain root must outlive call ' + call);
  }
  process.stdout.write('BOTH_CALLS_OK\\n');
  if (ending === 'crash') setImmediate(() => { throw new Error('CALLER_CRASH_448'); });
})().catch((e) => { console.error(e); process.exitCode = 9; });
`;

function checksum(text) { return require('node:crypto').createHash('sha256').update(text).digest('hex'); }

function writeCorpus(dir, files) {
  fs.mkdirSync(dir, { recursive: true });
  writeFixture(dir, files);
}

// A two-row ledger whose second row differs from main only in its header, so
// classification has to build the chain. <unknownRow> adds a row nothing
// recognises, which the reconciler refuses after the chain exists.
async function chainFixture(t, { unknownRow = false } = {}) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'reconcile-refchain-oracle-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const fx = {
    root,
    tmp: path.join(root, 'tmp'),
    db: path.join(root, 'live.db'),
    main: path.join(root, 'main'),
    fixtures: path.join(root, 'fixtures'),
    log: path.join(root, 'chain.log'),
    spy: path.join(root, 'spy.cjs'),
  };
  fs.mkdirSync(path.join(fx.tmp, FOREIGN_CHAIN), { recursive: true });
  fs.writeFileSync(path.join(fx.tmp, FOREIGN_CHAIN, 'sentinel.bin'), SENTINEL);
  fs.writeFileSync(fx.spy, CHAIN_SPY);

  const base = '-- risk: additive\nCREATE TABLE t (id INTEGER PRIMARY KEY);\n';
  const widget = 'CREATE TABLE widget (id INTEGER PRIMARY KEY);\n';
  const foreign = `-- risk: additive\n-- foreign header\n${widget}`;
  writeCorpus(fx.main, { '0001__base.sql': base, '0002__widget.sql': `-- risk: additive\n${widget}` });
  writeCorpus(path.join(fx.fixtures, 'acme'), { '0007__widget.sql': foreign });

  const runner = cliRunner(fx.db);
  await runner.exec(base);
  await ensureLedger(runner);
  const rows = [[1, '0001__base.sql', checksum(base)], [7, '0007__widget.sql', checksum(foreign)]];
  if (unknownRow) rows.push([9, '0009__unknown.sql', 'f'.repeat(64)]);
  for (const [version, name, sum] of rows) {
    await runner.exec(successInsertSql({ version, name, checksum: sum, appVersion: 'test', backupPath: '' }));
  }
  return fx;
}

function runChainChild(fx, args, { native = false, failRemove = false } = {}) {
  const env = { ...process.env, TMPDIR: fx.tmp, CHAIN_LOG: fx.log };
  delete env.NODE_TEST_CONTEXT;
  delete env.OSI_BASELINE_RUNNER;
  if (native) env.OSI_BASELINE_RUNNER = 'node-sqlite';
  env.CHAIN_FAIL_REMOVE = failRemove ? '1' : '0';
  const child = spawnSync(process.execPath, ['--require', fx.spy, ...args], {
    cwd: REPO, encoding: 'utf8', env, timeout: 60_000, maxBuffer: 1024 * 1024,
  });
  assert.equal(child.error, undefined, `child launch/timeout/output limit: ${child.error || ''}`);
  assert.equal(child.signal, null, `child ended by signal ${child.signal}`);
  return child;
}

function assertOnlyForeignChainLeft(fx, child) {
  const output = `${child.stdout}\n${child.stderr}`;
  assert.ok(fs.existsSync(fx.log), `child built no reference chain:\n${output}`);
  const roots = fs.readFileSync(fx.log, 'utf8').trim().split('\n');
  assert.equal(roots.length, 1, `expected one chain root, got ${roots.join(', ')}`);
  assert.equal(path.dirname(roots[0]), fx.tmp);
  assert.deepEqual(fs.readdirSync(fx.tmp), [FOREIGN_CHAIN], 'scratch left behind, or a foreign directory removed');
  assert.deepEqual(fs.readFileSync(path.join(fx.tmp, FOREIGN_CHAIN, 'sentinel.bin')), SENTINEL);
}

const CLI_OUTCOMES = [
  { name: 'success', args: (fx) => ['--apply', '--backup-dir', path.join(fx.root, 'backups')], status: 0, stderr: /post-apply consistency self-check: ok/ },
  { name: 'refusal', unknownRow: true, args: () => ['--report'], status: 1, stderr: /REFUSED/ },
  { name: 'error', args: () => ['--apply'], status: 2, stderr: /FAILED: refusing: --backup-dir is required/ },
];

for (const outcome of CLI_OUTCOMES) {
  test(`CLI ${outcome.name} removes its reference chain and keeps exit status ${outcome.status}`, async (t) => {
    const fx = await chainFixture(t, { unknownRow: outcome.unknownRow });
    const child = runChainChild(fx, [RECONCILER, fx.db, '--migrations-dir', fx.main, '--fixtures-dir', fx.fixtures, ...outcome.args(fx)]);
    assert.equal(child.status, outcome.status, child.stderr);
    assert.match(child.stderr, outcome.stderr);
    assertOnlyForeignChainLeft(fx, child);
  });
}

test('cleanup failure warns without changing a successful exit', async (t) => {
  const fx = await chainFixture(t);
  const child = runChainChild(fx, [RECONCILER, fx.db, '--migrations-dir', fx.main, '--fixtures-dir', fx.fixtures, '--report'], { failRemove: true });
  assert.equal(child.status, 0, child.stderr);
  assert.match(child.stderr, /\[reconcile\] could not remove .*CHAIN_REMOVE_FAILED/);
  assert.ok(fs.existsSync(fs.readFileSync(fx.log, 'utf8').trim()));
  assert.deepEqual(fs.readFileSync(path.join(fx.tmp, FOREIGN_CHAIN, 'sentinel.bin')), SENTINEL);
});

for (const [ending, status] of [['return', 0], ['crash', 1], ['node-sqlite', 0]]) {
  test(`two calls share one reference chain, removed on exit (${ending})`, async (t) => {
    const fx = await chainFixture(t);
    const script = path.join(fx.root, 'caller.cjs');
    fs.writeFileSync(script, LIBRARY_CHILD);
    const child = runChainChild(fx, [script, fx.db, fx.main, fx.fixtures, ending], { native: ending === 'node-sqlite' });
    assert.equal(child.status, status, child.stderr);
    assert.match(child.stdout, /BOTH_CALLS_OK/);
    if (ending === 'crash') assert.match(child.stderr, /CALLER_CRASH_448/);
    assertOnlyForeignChainLeft(fx, child);
  });
}
