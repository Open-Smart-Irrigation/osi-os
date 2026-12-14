# Issue #448, second path: remove the baseline tool's scratch root at process exit

Base: `77f0f58a8a81348b24f78039dce4002911c54795`. Risk class (a repair script that `deploy.sh` fetches): adversarial plan review, TDD, independent verification, then council approval and lead-architect sign-off on one head (`docs/engineering-playbook.md` §2). Sibling of `2026-12-14-issue-448-reconciler-refchain-cleanup.md` (#829), which left this path out of scope.

## Verified on the base, by reading the code

- `scripts/baseline-existing-db.js:314` creates `osi-baseline-*` in `os.tmpdir()` on every `runBaseline` call. Nothing removes it.
- `referenceChains` (`:65-78`) is keyed by corpus and runner mode, not by scratch root. The first call's chain lives under that call's root; a later call with the same key reads those paths and leaves its own root empty.
- `deploy.sh:3220` runs the CLI for a database without a ledger. The CLI ends through `process.exit`, which emits `'exit'`.
- `scripts/baseline-existing-db.test.js` already runs in hosted CI (`.github/workflows/migrations.yml`, the long `node --test` step, with `sqlite3` installed).

Nothing was executed, so the leftover has not been reproduced for this script.

## Simplest change

Copy what #829 did in `reconcile-ledger-numbering.js`: one lazily created root per process and one `process.once('exit')` handler, used by `runBaseline` only. No new module, flag, workflow or `deploy.sh` change.

Removing the root when `runBaseline` returns is wrong: the cached chain would point into a deleted directory. A helper shared with the reconciler and `runner.js` would add a file to the deploy fetch list and checksum manifest for a few lines of code.

Unchanged: `referenceChains`, the roots that `buildReference` callers pass in, exit statuses, the target database, `deploy.sh`.

Tradeoffs:

- A signal, a kill, the OOM killer or power loss skips `'exit'`; the directory stays until reboot or manual removal.
- A library caller keeps the root until its process ends. Peak use during a run is unchanged.
- If someone deletes the root while the process runs, a later call with a new corpus fails with `ENOENT`. Cached keys already fail that way on the base.

## Step 1: tests only

Start on the reviewed plan revision on top of `2f95e4f6`, including the plan and its amendments. Append to `scripts/baseline-existing-db.test.js`. It reuses that file's imports, `REPO` and `scratch()`.

```js

// --- scratch root (#448) ---------------------------------------------------
// runBaseline keeps one scratch root per process and removes it at exit. Each
// child gets a private TMPDIR holding a foreign directory with the same prefix,
// which must survive. A preload records every root the child creates, so a run
// that created none fails.

const { spawnSync } = require('node:child_process');
const SCRATCH_PREFIX = 'osi-baseline-';
const FOREIGN_ROOT = `${SCRATCH_PREFIX}foreign`;
const TABLES = {
  '0001__a.sql': 'CREATE TABLE a (id INTEGER PRIMARY KEY);\n',
  '0002__b.sql': 'CREATE TABLE b (id INTEGER PRIMARY KEY);\n',
};

const SCRATCH_SPY = `
'use strict';
const fs = require('node:fs');
const path = require('node:path');
let owned;
const mkdtemp = fs.mkdtempSync;
fs.mkdtempSync = function (prefix, ...rest) {
  const dir = mkdtemp.call(this, prefix, ...rest);
  if (path.basename(String(prefix)) === '${SCRATCH_PREFIX}') {
    owned = dir;
    fs.appendFileSync(process.env.SCRATCH_LOG, dir + '\\n');
  }
  return dir;
};
if (process.env.SCRATCH_FAULT === 'fail-remove') {
  const remove = fs.rmSync;
  fs.rmSync = function (target, ...rest) {
    if (owned && target === owned) throw new Error('SCRATCH_REMOVE_FAILED');
    return remove.call(this, target, ...rest);
  };
}
`;

const REPEAT_CHILD = `
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { runBaseline } = require(${JSON.stringify(path.join(REPO, 'scripts/baseline-existing-db.js'))});
const [dbPath, migrationsDir] = process.argv.slice(2);
(async () => {
  for (let call = 1; call <= 2; call += 1) {
    assert.equal((await runBaseline({ dbPath, migrationsDir, log: () => {} })).matched, 2);
    const roots = fs.readFileSync(process.env.SCRATCH_LOG, 'utf8').trim().split('\\n');
    assert.equal(roots.length, 1, 'one scratch root per process, got ' + roots.length + ' after call ' + call);
    const chains = fs.readdirSync(roots[0]).filter((n) => n.startsWith('ref-chain-'));
    assert.equal(chains.length, 1, 'the root holds the reference chain');
    assert.ok(fs.existsSync(path.join(roots[0], chains[0], 'ref-0002.db')), 'reference(2) must outlive call ' + call);
  }
  process.stdout.write('BOTH_CALLS_OK\\n');
})().catch((e) => { console.error(e); process.exitCode = 9; });
`;

async function scratchFixture(t, liveSql = Object.values(TABLES).join('')) {
  const root = scratch();
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const fx = {
    tmp: path.join(root, 'tmp'),
    db: path.join(root, 'live.db'),
    migrations: path.join(root, 'migrations'),
    spy: path.join(root, 'spy.cjs'),
    log: path.join(root, 'scratch.log'),
    caller: path.join(root, 'caller.cjs'),
  };
  fs.mkdirSync(path.join(fx.tmp, FOREIGN_ROOT), { recursive: true });
  fs.writeFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'keep');
  fs.mkdirSync(fx.migrations);
  for (const [name, sql] of Object.entries(TABLES)) {
    fixtureWrite(path.join(fx.migrations, name), `-- risk: additive\n${sql}`);
  }
  fs.writeFileSync(fx.spy, SCRATCH_SPY);
  fs.writeFileSync(fx.caller, REPEAT_CHILD);
  await cliRunner(fx.db).exec(liveSql);
  return fx;
}

function runScratchChild(fx, args, { native = false, fault = '' } = {}) {
  const env = { ...process.env, TMPDIR: fx.tmp, SCRATCH_LOG: fx.log, SCRATCH_FAULT: fault };
  delete env.NODE_TEST_CONTEXT;
  delete env.OSI_BASELINE_RUNNER; // the gateway's default CLI runner
  if (native) env.OSI_BASELINE_RUNNER = 'node-sqlite';
  const child = spawnSync(process.execPath, ['--require', fx.spy, ...args], {
    cwd: REPO, encoding: 'utf8', env, timeout: 60_000,
  });
  assert.equal(child.error, undefined, `child launch/timeout: ${child.error || ''}`);
  assert.equal(child.signal, null, `child ended by signal ${child.signal}`);
  return child;
}

const baselineCli = (fx) => [path.join(REPO, 'scripts/baseline-existing-db.js'), fx.db, '--migrations-dir', fx.migrations];

function assertOnlyForeignRootLeft(fx) {
  const roots = fs.readFileSync(fx.log, 'utf8').trim().split('\n');
  assert.equal(roots.length, 1, `expected one scratch root, got ${roots.join(', ')}`);
  assert.equal(path.dirname(roots[0]), fx.tmp);
  assert.equal(fs.existsSync(roots[0]), false, 'scratch left behind');
  assert.deepEqual(fs.readdirSync(fx.tmp), [FOREIGN_ROOT]);
  assert.equal(fs.readFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'utf8'), 'keep');
}

for (const runner of ['cli', 'node-sqlite']) {
  test(`two runBaseline calls share one scratch root, removed on exit (${runner})`, async (t) => {
    const fx = await scratchFixture(t);
    const child = runScratchChild(fx, [fx.caller, fx.db, fx.migrations], { native: runner === 'node-sqlite' });
    assert.equal(child.status, 0, child.stderr);
    assert.match(child.stdout, /BOTH_CALLS_OK/);
    assertOnlyForeignRootLeft(fx);
  });
}

for (const outcome of [
  { name: 'match', status: 0, stderr: /stamped versions 1\.\.2/ },
  { name: 'no match', status: 1, stderr: /NO VERSION MATCHES/, liveSql: 'CREATE TABLE rogue (x TEXT);' },
  { name: 'error', status: 2, stderr: /\[baseline\] FAILED:/, corrupt: true },
]) {
  test(`baseline CLI ${outcome.name} removes its scratch root and exits ${outcome.status}`, async (t) => {
    const fx = await scratchFixture(t, outcome.liveSql);
    if (outcome.corrupt) fs.writeFileSync(fx.db, 'not a database\n'.repeat(100));
    const child = runScratchChild(fx, baselineCli(fx));
    assert.equal(child.status, outcome.status, child.stderr);
    assert.match(child.stderr, outcome.stderr);
    assertOnlyForeignRootLeft(fx);
  });
}

test('baseline warns on failed scratch removal and preserves exit 0', async (t) => {
  const fx = await scratchFixture(t);
  const child = runScratchChild(fx, baselineCli(fx), { fault: 'fail-remove' });
  assert.equal(child.status, 0, child.stderr);
  assert.match(child.stderr, /\[baseline\] could not remove .*SCRATCH_REMOVE_FAILED/);
  const owned = fs.readFileSync(fx.log, 'utf8').trim();
  assert.equal(path.dirname(owned), fx.tmp);
  assert.ok(fs.existsSync(owned));
  assert.equal(fs.readFileSync(path.join(fx.tmp, FOREIGN_ROOT, 'sentinel.bin'), 'utf8'), 'keep');
  assert.throws(() => assertOnlyForeignRootLeft(fx), /scratch left behind/);
});
```

Commit this file alone:

```bash
git diff --check
git add scripts/baseline-existing-db.test.js
git commit -m "test(migrate): pin baseline scratch cleanup (#448)"
```

## Step 2: hosted red run

Tests run in hosted CI only. The lead runs `node scripts/verify-doc-hygiene.js` (expect OK), then uses `pull_request_create` on `fix/448-baseline-scratch` with base `main` and `draft: true`. The push runs the installed pre-push hook. Leave auto-merge off. Wait for the `migrations` job in Edge Migrations to finish before pushing step 3. The separate `cutover-rehearsal` job can still be running. The next push can cancel unfinished jobs.

Expected in the log of the long `node --test` step, not yet observed:

| New test | Expected on the base |
|---|---|
| two calls (cli and node-sqlite) | fail: child exits 9, `one scratch root per process, got 2 after call 2` |
| CLI `match`, `no match`, `error` | fail: `scratch left behind` |
| failed removal | fail because stderr lacks the expected cleanup warning |

Six failures, all new, and every other test in the step passes. The job stops at this step, so later steps do not run. Stop on any other failure or a different reason. Record the run URL and the six names for the PR body.

## Step 3: fix and pin

In `scripts/baseline-existing-db.js`, insert directly above `async function runBaseline(`:

```js
// runBaseline's scratch root: one per process, removed at exit (#448; on a
// gateway os.tmpdir() is RAM), as the ledger reconciler does. It must outlive
// each call, because referenceChains keeps paths inside it. A signal or a kill
// skips 'exit' and leaves the directory behind.
let baselineScratchRoot = null;
function getBaselineScratchRoot() {
  if (baselineScratchRoot) return baselineScratchRoot;
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-baseline-'));
  process.once('exit', () => {
    try { fs.rmSync(dir, { recursive: true, force: true }); } catch (e) { console.error(`[baseline] could not remove ${dir}: ${e && e.message ? e.message : e}`); }
  });
  baselineScratchRoot = dir;
  return dir;
}

```

Inside `runBaseline`, replace

```js
  const scratchRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-baseline-'));
```

with

```js
  const scratchRoot = getBaselineScratchRoot();
```

Compare `git diff -- scripts/baseline-existing-db.js` with the two blocks above, then write the pin. Check for `deploy-runner-checksums: OK (22 files)` before committing.

```bash
node scripts/deploy-runner-checksums.js --write
node scripts/deploy-runner-checksums.js
git diff scripts/deploy-runner-checksums.json
```

Expected: one changed line, `scripts/baseline-existing-db.js`, from `16f7c4b8fd1f16f2365110fd33fc59a80e855a192a1a878156006b49f0cf7072` to `05d62f12974dc68c3efdce1358db76caef9ae9638bc18e060ba46b83e701de55`. The new value is the hash of the base file with exactly this edit, computed on a scratch copy. Any other changed line means stop.

```bash
git diff --check
git add scripts/baseline-existing-db.js scripts/deploy-runner-checksums.json
git commit -m "fix(migrate): remove the baseline scratch root at process exit (#448)"
```

Script and pin share a commit, because `deploy.sh` refuses a fetched script whose hash differs from the manifest. Add the executor's attribution trailer to both commits.

## Step 4: hosted green run and review

The lead runs `node scripts/verify-doc-hygiene.js`, then `git push origin HEAD:refs/heads/fix/448-baseline-scratch` after the expected red run. Expect six new passes and all required checks green. The failed-removal case confirms the warning, exit status and survival of both directories. It also proves that the normal cleanup assertion detects the leftover.

The independent verifier reads the diff and pin against this plan and the two CI runs, without local test runs. Trace two cases statically in the code without running probes locally. Check a chain built first by another consumer of the cache (`runBaseline`'s root then stays empty and is still removed) and a caller that runs both the reconciler and `runBaseline`. Council and lead-architect approval apply to the green head.

Close #448 only if the maintainer agrees that no other path in the issue remains.

## Rollback

After a squash merge, revert the single squash commit on main. No database, schema, payload or gateway state is touched. Reverting the script without its pin makes `deploy.sh` refuse the download.
