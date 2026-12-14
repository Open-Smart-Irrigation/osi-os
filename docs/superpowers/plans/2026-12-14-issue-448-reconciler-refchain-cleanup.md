# Issue #448: remove the reconciler's reference chain at process exit

Base: `870305fec3fbd1c1fb51440f0264c0c01165b4f4`. Risk class (a repair script that `deploy.sh` fetches): adversarial plan review, TDD, independent verification, then council approval and lead-architect sign-off on one head (`docs/engineering-playbook.md` §2).

## Verified on the base

- `scripts/reconcile-ledger-numbering.js:290-294` creates `osi-reconcile-refchain-*` in `os.tmpdir()` and nothing removes it. The issue's line numbers (298-301) are stale.
- A synthetic two-row ledger with one header-only difference, run under a private `TMPDIR`, left the directory behind. No real database was used. The 58 MB size is the issue's figure and was not re-measured.
- The chain is needed only when a row is `pending-proof`. The per-run root (`:503`, removed at `:557`) and the proof directories (`:358`, on success only; the per-run root covers a throw) are already cleaned.

## Simplest change

Register one `process.once('exit')` handler when the root is first created. `lib/osi-migrate/runner.js:185-196` already does this for its own chain (#762). No new module, flag or `deploy.sh` change.

Rejected, both suggested in the issue: removing the root when `runReconcile` returns, or nesting it in the per-run root. `scripts/baseline-existing-db.js:66-78` caches the chain by corpus and runner, not by scratch root, so the next call in the same process gets paths into the deleted directory. Tried on the synthetic ledger: the second call failed with `ENOENT ... copyfile '.../ref-0001.db'`. `scripts/rehearse-ledger-cutover.js:925,966` calls `runReconcile` twice in one process.

Properties the handler must keep:

- It removes only the path this module's `mkdtemp` returned. No prefix sweep: another process may own a matching directory.
- It runs after `process.exit()`, a drained event loop, an uncaught exception and an unhandled rejection. A removal failure is logged and does not change the exit status.
- `runner.js` recreates its root if it has vanished. Do not copy that: the cached paths still point at the old directory.

Limit: `SIGINT`, `SIGTERM`, `SIGHUP`, `SIGKILL`, the OOM killer, a native crash and power loss skip `'exit'`. The directory then stays until it is removed by hand or, on a gateway, until reboot. Peak use during the run is unchanged.

## Step 1: failing test

Append to `scripts/reconcile-ledger-scratch-cleanup.test.js`. CI already runs that file (`.github/workflows/migrations.yml:108`). The block reuses its `REPO`, `SENTINEL`, `spawnSync`, `assert`, `fs`, `os`, `path` and `test`.

```js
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
```

Run:

```bash
node --test --test-reporter=tap scripts/reconcile-ledger-scratch-cleanup.test.js
```

On Node 22 expect `# tests 10`, `# pass 3`, `# fail 7` before the fix. Six cases detect leftover scratch and the injected failure lacks its warning. Stop on any other failure.

The children select the gateway CLI runner explicitly by clearing the inherited setting. One repeat-call case selects node-sqlite on Linux, where unlinking an open database is supported. The fixture uses the default journal mode. The warning test captures piped stderr under ordinary conditions. Like the runner, it cannot guarantee delivery to a blocked pipe.

## Step 2: fix

In `scripts/reconcile-ledger-numbering.js`, replace

```js
// are kept in one process-lifetime scratch directory that is never deleted —
// the same (undeleted) contract baseline-existing-db.js's own scratchRoot
// already relies on; runReconcile's per-call scratchRoot (which IS cleaned
// up) is used only for the ephemeral structural-proof copies below, never
// for the reference chain itself.
let referenceScratchRoot = null;
function getReferenceScratchRoot() {
  if (!referenceScratchRoot) referenceScratchRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-reconcile-refchain-'));
  return referenceScratchRoot;
}
```

with

```js
// are kept in one process-lifetime scratch directory, removed when the process
// exits (#448; on a gateway os.tmpdir() is RAM), as runner.js's
// graceScratchRoot does. A signal or a kill skips 'exit' and leaves the
// directory behind. runReconcile's per-call scratchRoot holds only the
// structural-proof copies below, never the reference chain itself.
let referenceScratchRoot = null;
function getReferenceScratchRoot() {
  if (referenceScratchRoot) return referenceScratchRoot;
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-reconcile-refchain-'));
  process.once('exit', () => {
    try { fs.rmSync(dir, { recursive: true, force: true }); } catch (e) { console.error(`[reconcile] could not remove ${dir}: ${e && e.message ? e.message : e}`); }
  });
  referenceScratchRoot = dir;
  return dir;
}
```

Run under both parent environments to check that child selection is independent of CI settings.

```bash
node --test --test-reporter=tap scripts/reconcile-ledger-scratch-cleanup.test.js
OSI_BASELINE_RUNNER=node-sqlite node --test --test-reporter=tap scripts/reconcile-ledger-scratch-cleanup.test.js
```

Expect 10 passes and zero failures each time.

## Step 3: review the diff, then update the pin

`deploy.sh` checks the fetched reconciler against `scripts/deploy-runner-checksums.json`. Compare `git diff -- scripts/reconcile-ledger-numbering.js` with step 2 verbatim before writing the pin. An independent reviewer checks the committed script and pin together afterwards.

```bash
node scripts/deploy-runner-checksums.js --write
git diff scripts/deploy-runner-checksums.json
node scripts/deploy-runner-checksums.js
```

Expected: exactly one changed line, `scripts/reconcile-ledger-numbering.js`, from `672250c746f1217d90ed9edb1120172682cd6308db20042852493c9ae43950ad` to `c8fb8ef23979699cc482325d2edd12b73a10ae0dc41260bc29077a78d5253204` (the hash of the step 2 text; a review edit changes it). Last command: `deploy-runner-checksums: OK (22 files)`. Any other changed line means stop.

## Step 4: gates and commit

Use hosted CI for the long reconciler, migration and deploy suites. Locally run the focused scratch and checksum tests, hygiene and diff checks before the commit. The full verification commands follow.

```bash
OSI_BASELINE_RUNNER=node-sqlite node --test scripts/reconcile-ledger-numbering.test.js scripts/reconcile-ledger-scratch-cleanup.test.js scripts/deploy-runner-checksums.test.js scripts/test-deploy-migration-wiring.js scripts/test-deploy-reconcile-probe.js scripts/migration-caller-corpus.test.js
node --test --test-concurrency=1 scripts/deploy-renumbered-ledger-cuts.test.js
node scripts/verify-doc-hygiene.js
git diff --check
git diff --stat
```

Expected: `fail 0`, exit 0, and three working-tree files changed (test, reconciler, manifest), plus the already committed plan in the branch diff. The reconciler suite alone took about 6.5 minutes on the workstation. The last three test files were not run while planning.

Commit the three together, so no commit carries a stale pin:

```bash
git add scripts/reconcile-ledger-scratch-cleanup.test.js scripts/reconcile-ledger-numbering.js scripts/deploy-runner-checksums.json
git commit -m "fix(migrate): remove the reconciler reference chain at process exit (#448)"
```

Add the executor's attribution trailer. Council and lead-architect approval apply to this head.

## Independent verification

A non-author checks the committed diff and pin, verifies the gates, then removes the `process.once` block in a disposable copy and confirms all seven new tests fail again. Discard the copy and verify the candidate stays clean. Probe: two calls in one process; a chain first built by the other consumer (`runner.js`'s drift path shares the cache); a `TMPDIR` holding a foreign `osi-reconcile-refchain-*` directory.

## Rollback

`git revert <fix commit>` restores the script, pin and test together. The change touches no database, schema, payload or gateway state, so there is nothing to repair; the revert only brings the leftover back. Reverting the script without its pin makes `deploy.sh` refuse the fetched reconciler.

## Out of scope, file as follow-up

`scripts/baseline-existing-db.js` `runBaseline` creates `osi-baseline-*` in `os.tmpdir()` on each call and never removes it. Track that separately before closing #448 and consider shared ownership of the default scratch root. `deploy.sh` runs that script for a database without a ledger, so it is the same kind of leak on a separate path.
