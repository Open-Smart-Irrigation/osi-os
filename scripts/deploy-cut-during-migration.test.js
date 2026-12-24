'use strict';

// #636, item 3: a deploy cut between its migration's first commit and its
// payload switch, on a real database migrated by the real runner
// (scripts/migrate-cli.js), with node-red.init's own boot step
// (payload_schema_check, then payload_hold_check). Rule (g), as ruled after
// the old-payload-boot matrix: a cut part way is held only where the retry
// provably cannot finish once the old payload has started, i.e. when a
// pending migration's new body for an object the old boot node recreates is
// already stamped; everywhere else the old payload starts, recorded
// "unverified", and the retry completes. Rows:
// - c3 (commit 73, no stamp): starts unverified; after the old boot rewrites
//   its triggers, the retry completes;
// - s3 (stamp of 73) and c6 (commit 76): held; the retry completes;
// - after the final pending commit: the boot switches forward;
// - a missing record with the database ahead of the active payload: held;
// - before the first commit: the old payload fits and starts.
// The matrix with the real v0.8.0 payload booting under Node-RED is in the
// pull request; here the old boot's effect on the database is reproduced by
// recreating those objects with their bodies at schema 70.
const { splitTests } = require('./helpers/split-tests');
const test = splitTests(require('node:test'));
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawn, spawnSync } = require('node:child_process');
const swap = require('./deploy-payload-swap');
const { buildReference } = require('./baseline-existing-db');
const { readMigrationManifest, loadMigrationCorpus } = require('../lib/osi-migrate/migrations-loader');
const { fingerprintOf, pendingBootOwnedFingerprints } = require('../lib/osi-migrate/boot-owned-fingerprints');

const REPO = path.resolve(__dirname, '..');
const MIGRATIONS = path.join(REPO, 'database', 'migrations', 'ordered');
const INSTALLED_FLOWS = JSON.parse(fs.readFileSync(path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'), 'utf8'));
const INIT = fs.readFileSync(path.join(REPO, 'feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init'), 'utf8');
const LEDGER_SQL = "SELECT COALESCE((SELECT MAX(version) FROM schema_migrations WHERE status='applied'),0) || '|' || COALESCE((SELECT group_concat(version || ':' || checksum, ',') FROM (SELECT version, checksum FROM schema_migrations WHERE status='applied' ORDER BY version)), '')";
const FROM = 70;
const VERSIONS = readMigrationManifest(MIGRATIONS).map(m => m.version).sort((a,b) => a-b);
const PENDING = VERSIONS.filter(version => version > FROM);

const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-cut-migration-'));
process.on('exit', () => fs.rmSync(scratch, { recursive: true, force: true }));

function sqlite(db, sql) {
  const run = spawnSync('sqlite3', [db, sql], { encoding: 'utf8' });
  assert.equal(run.status, 0, run.stderr);
  return run.stdout.trim();
}

function schema(db) {
  const value = sqlite(db, LEDGER_SQL);
  return { head: value.slice(0, value.indexOf('|')), ledger: value.slice(value.indexOf('|') + 1) };
}

function target() {
  const manifest = [...readMigrationManifest(MIGRATIONS)].sort((a, b) => a.version - b.version);
  return { head: String(manifest[manifest.length - 1].version), ledger: manifest.map((m) => `${m.version}:${m.checksum}`).join(',') };
}

// A database at 70, stamped as a gateway's is (ledger rows and fingerprints).
let base70 = null;
async function databaseAt70() {
  if (!base70) {
    fs.mkdirSync(path.join(scratch, 'chain'), { recursive: true });
    const ref = await buildReference(MIGRATIONS, FROM, path.join(scratch, 'chain'));
    base70 = path.join(scratch, 'base70.db');
    fs.copyFileSync(ref, base70);
    const run = spawnSync(process.execPath, [path.join(REPO, 'scripts/baseline-existing-db.js'), base70, '--migrations-dir', MIGRATIONS], { encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
    assert.equal(schema(base70).head, String(FROM));
  }
  return base70;
}

// cut: { commit: k } kills after this run's k-th migration COMMIT on db (before
// its stamp), { stamp: k } after this run's k-th fingerprint stamp on db.
// KILL_DB_PATH limits the count to db: a reference chain that the drift
// preflight builds in the same process never takes the cut.
function migrate(db, cut = null) {
  const args = cut ? ['-r', path.join(__dirname, 'helpers/kill-after-migration-commit.js')] : [];
  return spawnSync(process.execPath, [...args, path.join(REPO, 'scripts/migrate-cli.js'), db, '--backup-dir', path.join(path.dirname(db), 'backups'), '--migrations-dir', MIGRATIONS], {
    encoding: 'utf8',
    env: { ...process.env, KILL_AFTER_COMMIT: String((cut && cut.commit) || 0), KILL_AFTER_STAMP: String((cut && cut.stamp) || 0), KILL_DB_PATH: db },
  });
}

function storedFingerprints(db) {
  return new Map(JSON.parse(spawnSync('sqlite3', ['-json', db, 'SELECT object_type, object_name, fingerprint FROM schema_object_fingerprints'], { encoding: 'utf8' }).stdout || '[]')
    .map((r) => [`${r.object_type} ${r.object_name}`, r.fingerprint]));
}

// What the old payload's boot node does to the objects it recreates: drop
// them and create them again with its own bodies, those at schema 70.
async function oldBoot(g) {
  const base = await databaseAt70();
  for (const o of g.record.boot_owned) {
    const sql = sqlite(base, `SELECT sql FROM sqlite_master WHERE type='${o.type}' AND name='${o.name}'`);
    assert.ok(sql, `${o.name} at schema 70`);
    const run = spawnSync('sqlite3', [g.db], { input: `DROP ${o.type.toUpperCase()} IF EXISTS ${o.name};\n${sql};\n`, encoding: 'utf8' });
    assert.equal(run.status, 0, run.stderr);
  }
}

function writeModule(dir, marker) {
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'package.json'), `${JSON.stringify({ name: path.basename(dir), version: '1.0.0', main: 'index.js' })}\n`);
  fs.writeFileSync(path.join(dir, 'index.js'), `exports.marker = ${JSON.stringify(marker)};\n`);
}

function stage(root, stamp) {
  const flows = path.join(root, `flows-${stamp}.json`);
  const gui = path.join(root, `gui-${stamp}`);
  fs.writeFileSync(flows, JSON.stringify([{ id: 'x', stamp }]));
  fs.mkdirSync(gui);
  fs.writeFileSync(path.join(gui, 'index.html'), `<title>${stamp}</title>\n`);
  swap.stagePayload(root, stamp, flows, gui, 'staged');
  writeModule(path.join(root, 'payloads', stamp, 'modules', 'osi-a'), `a@${stamp}`);
  swap.sealModules(root, stamp);
}

// The gateway the deploy was cut on: payloads/old active, recorded for 70 and
// healthy; payloads/new staged, sealed, with the pending switch the deploy
// writes before migrate-cli; the database copied at 70.
async function gateway() {
  const root = fs.mkdtempSync(path.join(scratch, 'gw-'));
  const guiRoot = path.join(root, 'gui');
  fs.mkdirSync(path.join(root, 'payloads'));
  const db = path.join(root, 'farming.db');
  fs.copyFileSync(await databaseAt70(), db);
  const from = schema(db);
  const to = target();
  stage(root, 'old');
  swap.writeCompatibility(root, 'old', from.head, from.ledger);
  swap.flipTo(root, 'old', guiRoot);
  swap.markHealthy(root, 'old');
  swap.writePayloadState(root, 'old', 'healthy', 'fixture');
  stage(root, 'new');
  // What deploy.sh computes before migrate-cli: the new bodies the pending
  // migrations give objects the installed payload's boot node recreates.
  const bootOwned = pendingBootOwnedFingerprints({
    flows: INSTALLED_FLOWS, migrations: loadMigrationCorpus(MIGRATIONS).migrations, appliedHead: Number(from.head), current: storedFingerprints(db),
  });
  swap.writePendingSwitch(root, 'new', to.head, to.ledger, from.head, from.ledger, JSON.stringify(bootOwned));
  fs.copyFileSync(path.join(__dirname, 'deploy-payload-swap.js'), path.join(root, '.payload-swap.js'));
  const record = swap.readPendingSwitches(root).find((r) => r.payload_stamp === 'new');
  return { root, guiRoot, db, to, record };
}

function bootFunctions(g) {
  const begin = INIT.indexOf('# payload switch repair begin');
  const end = INIT.indexOf('# payload switch repair end');
  return INIT.slice(begin, end).split('/srv/$PACKAGE_NAME').join(g.root).split('/usr/lib/node-red/gui').join(g.guiRoot);
}

// node-red.init's start, up to the point where Node-RED is launched.
function boot(g) {
  const bin = path.join(g.root, 'boot-bin');
  fs.mkdirSync(bin, { recursive: true });
  fs.writeFileSync(path.join(bin, 'logger'), `#!/bin/sh\nshift 2\necho "$*" >> ${JSON.stringify(path.join(g.root, 'boot.log'))}\n`, { mode: 0o755 });
  const run = spawnSync('sh', ['-c', `${bootFunctions(g)}\npayload_switch_repair\nif ! payload_schema_check; then echo NODE_RED_HELD; elif payload_hold_check; then echo NODE_RED_STARTS; else echo NODE_RED_HELD; fi`], {
    encoding: 'utf8',
    env: { PATH: `${bin}:${path.dirname(process.execPath)}:${process.env.PATH}`, OSI_DB_PATH: g.db },
  });
  assert.equal(run.status, 0, run.stderr);
  return { started: run.stdout.includes('NODE_RED_STARTS'), log: fs.existsSync(path.join(g.root, 'boot.log')) ? fs.readFileSync(path.join(g.root, 'boot.log'), 'utf8') : '' };
}

// What the deploy run again does after its migration: verify the head, record
// the payload's schema, switch, and its pending switch is removed.
function completeDeploy(g, stamp) {
  const verify = spawnSync(process.execPath, [path.join(REPO, 'scripts/verify-head-cli.js'), g.db, '--migrations-dir', MIGRATIONS], { encoding: 'utf8' });
  assert.equal(verify.status, 0, verify.stdout + verify.stderr);
  const now = schema(g.db);
  swap.writeCompatibility(g.root, stamp, now.head, now.ledger);
  swap.markActivated(g.root, stamp);
  swap.flipTo(g.root, stamp, g.guiRoot);
  swap.writePayloadState(g.root, stamp, 'unverified', 'switched in by this deploy; its health check is pending');
  swap.clearPendingSwitch(g.root, stamp);
}

// The deploy run again: its own stage and record, the rest of the
// migrations, the switch; then the boot starts the new payload.
function retryCompletes(g, k) {
  stage(g.root, 'retry');
  const from = schema(g.db);
  const bootOwned = pendingBootOwnedFingerprints({
    flows: INSTALLED_FLOWS, migrations: loadMigrationCorpus(MIGRATIONS).migrations, appliedHead: Number(from.head), current: storedFingerprints(g.db),
  });
  swap.writePendingSwitch(g.root, 'retry', g.to.head, g.to.ledger, from.head, from.ledger, JSON.stringify(bootOwned));
  swap.clearOtherPendingSwitches(g.root, 'retry');
  const retry = migrate(g.db);
  assert.equal(retry.status, 0, retry.stdout + retry.stderr);
  const applied = JSON.parse(/\[migrate\] applied: (\[[^\]]*\])/.exec(retry.stdout + retry.stderr)[1]);
  assert.deepEqual(applied, PENDING.slice(k));
  completeDeploy(g, 'retry');
  fs.rmSync(path.join(g.root, 'DEPLOY-HELD'), { force: true });
  const after = boot(g);
  assert.equal(after.started, true, after.log);
  assert.equal(swap.currentStamp(g.root), 'retry');
  assert.deepEqual(swap.readPendingSwitches(g.root), []);
}

test('the record carries the fingerprints of 0073\'s new trigger bodies, derived from the installed boot node', async () => {
  const g = await gateway();
  assert.equal(g.record.format, 2);
  assert.deepEqual(g.record.boot_owned.map((o) => `${o.version} ${o.type} ${o.name}`).sort(),
    ['73 trigger trg_dp_zone_env_outbox_ai', '73 trigger trg_dp_zone_env_outbox_au']);
});

test('(g) c3, a cut after commit 73 before its stamp: the old payload starts unverified; after its boot the retry completes', async () => {
  const g = await gateway();
  const cut = migrate(g.db, { commit: 3 });
  assert.equal(cut.signal, 'SIGKILL', cut.stdout + cut.stderr);
  assert.equal(schema(g.db).head, '73');
  const first = boot(g);
  assert.equal(first.started, true, first.log);
  assert.match(first.log, /was cut during its migration; running the deploy again completes it/);
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  assert.equal(swap.currentStamp(g.root), 'old');
  await oldBoot(g);
  retryCompletes(g, 3);
});

for (const [name, cut, k] of [
  ['s3, a cut after the stamp of 73', { stamp: 3 }, 3],
  ['c6, a cut after commit 76 before its stamp', { commit: 6 }, 6],
]) {
  test(`(g) ${name}: held, because 0073's stamped bodies would be undone by the old boot; the retry completes`, async () => {
    const g = await gateway();
    const run = migrate(g.db, cut);
    assert.equal(run.signal, 'SIGKILL', run.stdout + run.stderr);
    assert.equal(schema(g.db).head, String(FROM + k));
    const first = boot(g);
    assert.equal(first.started, false, first.log);
    assert.match(first.log, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
    const held = fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8');
    assert.match(held, /Run the deploy again/);
    assert.doesNotMatch(held, /[Rr]estore/);
    assert.equal(boot(g).started, false, 'held again after a reboot');
    retryCompletes(g, k);
  });
}

test('(g) a missing pending-switch record with the database ahead of the active payload: held', async () => {
  const g = await gateway();
  const run = migrate(g.db, { commit: 3 });
  assert.equal(run.signal, 'SIGKILL');
  swap.clearPendingSwitch(g.root, 'new');
  const first = boot(g);
  assert.equal(first.started, false, first.log);
  assert.match(first.log, /no readable pending-switch record proves the retry can finish/);
});

test('(a) a cut after the last commit: the boot switches forward to the payload the database was migrated for', async () => {
  const g = await gateway();
  assert.equal(g.record.format, 2, 'the record carries rule (g)\'s fingerprints');
  const cut = migrate(g.db, { commit: PENDING.length });
  assert.equal(cut.signal, 'SIGKILL');
  assert.equal(schema(g.db).ledger, g.to.ledger);
  const first = boot(g);
  assert.equal(first.started, true, first.log);
  assert.match(first.log, /switched forward to payloads\/new/);
  assert.equal(swap.currentStamp(g.root), 'new');
  assert.equal(swap.readHealth(g.root, 'new').state, 'activated', 'its health check is owed');
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  assert.equal(swap.verifyCompatibility(g.root, 'new', g.to.head, g.to.ledger), true);
  assert.deepEqual(swap.readPendingSwitches(g.root), []);
  // The next deploy finds the head: nothing to apply, the drift check passes.
  const next = migrate(g.db);
  assert.equal(next.status, 0, next.stdout + next.stderr);
  assert.equal(boot(g).started, true);
});

// A boot decision that does not complete (here: the candidate already
// carries a conflicting compatibility record, so writing it throws) proves
// nothing about the database: Node-RED is not started (CodeRabbit, #636).
test('a boot schema decision that throws holds, with the error in the log', async () => {
  const g = await gateway();
  const cut = migrate(g.db, { commit: PENDING.length });
  assert.equal(cut.signal, 'SIGKILL');
  assert.deepEqual(schema(g.db), g.to, 'the final commit must reach the target ledger before injecting the metadata conflict');
  fs.writeFileSync(path.join(g.root, 'payloads', 'new', 'compatibility.json'), `${JSON.stringify({ format: 1, payload_stamp: 'new', schema_head: '1', schema_ledger: 'conflict' })}\n`);
  const first = boot(g);
  assert.equal(first.started, false, first.log);
  assert.match(first.log, /the payload schema check failed, so nothing proves the active payload fits the database: .*refusing to overwrite existing metadata/);
  assert.match(first.log, /Run the deploy again, the same way\./, 'the hold line names the remedy');
  assert.equal(swap.currentStamp(g.root), 'old', 'nothing switched');
});

test('a cut before the first commit: the old payload fits and starts; the record is removed', async () => {
  const g = await gateway();
  const first = boot(g);
  assert.equal(first.started, true, first.log);
  assert.equal(swap.currentStamp(g.root), 'old');
  assert.deepEqual(swap.readPendingSwitches(g.root), []);
});

// Delta read of 46cdfc34c0 (S2, S3): a retry replaces the pending record. Its
// own pending set no longer holds 0073, which an earlier attempt applied; the
// record keeps the hazards of the attempts it replaces, and a retry cut before
// its first commit is decided by the same rule.
function recordAttempt(g, stamp) {
  stage(g.root, stamp);
  const from = schema(g.db);
  const bootOwned = pendingBootOwnedFingerprints({
    flows: INSTALLED_FLOWS, migrations: loadMigrationCorpus(MIGRATIONS).migrations, appliedHead: Number(from.head), current: storedFingerprints(g.db),
  });
  swap.writePendingSwitch(g.root, stamp, g.to.head, g.to.ledger, from.head, from.ledger, JSON.stringify(bootOwned));
  swap.clearOtherPendingSwitches(g.root, stamp);
}

function finishAttempt(g, stamp) {
  recordAttempt(g, stamp);
  const retry = migrate(g.db);
  assert.equal(retry.status, 0, retry.stdout + retry.stderr);
  completeDeploy(g, stamp);
  fs.rmSync(path.join(g.root, 'DEPLOY-HELD'), { force: true });
  const after = boot(g);
  assert.equal(after.started, true, after.log);
  assert.equal(swap.currentStamp(g.root), stamp);
  assert.equal(schema(g.db).head, g.to.head);
}

test('(g) s3, held; the retry is cut after 74; the boot holds again; the next retry completes', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
  assert.equal(boot(g).started, false);
  recordAttempt(g, 'retry1');
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  assert.equal(schema(g.db).head, '74');
  const second = boot(g);
  assert.equal(second.started, false, second.log);
  assert.match(second.log, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
  assert.match(fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8'), /Run the deploy again/);
  finishAttempt(g, 'retry2');
});

for (const k of [1, 3]) {
  test(`(g) c${k}, unverified; the retry is cut before its first commit; the old payload runs unverified; the next retry completes`, async () => {
    const g = await gateway();
    assert.equal(migrate(g.db, { commit: k }).signal, 'SIGKILL');
    assert.equal(boot(g).started, true);
    await oldBoot(g);
    recordAttempt(g, 'retry1');
    const second = boot(g);
    assert.equal(second.started, true, second.log);
    assert.equal(swap.readPayloadState(g.root).state, 'unverified');
    assert.equal(swap.currentStamp(g.root), 'old');
    finishAttempt(g, 'retry2');
  });
}

// CodeRabbit r4575758732 (S5): the ledger reads, then the fingerprint read
// fails. An empty answer would read as "nothing stamped" and start the old
// payload; a failed read is no evidence, so the boot holds. The state is c1,
// which starts the old payload unverified when the read succeeds (above).
test('a ledger that reads and stamped fingerprints that do not: held, with the cause and the remedy', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  const real = spawnSync('sh', ['-c', 'command -v sqlite3'], { encoding: 'utf8' }).stdout.trim();
  fs.mkdirSync(path.join(g.root, 'boot-bin'), { recursive: true });
  fs.writeFileSync(path.join(g.root, 'boot-bin', 'sqlite3'), `#!/bin/sh
case "$*" in *"FROM schema_object_fingerprints"*) echo "Error: disk I/O error" >&2; exit 1 ;; esac
exec ${JSON.stringify(real)} "$@"
`, { mode: 0o755 });
  const r = boot(g);
  assert.equal(r.started, false, r.log);
  assert.match(r.log, /HELD: Node-RED not started: the database's stamped schema fingerprints could not be read, .*then run the deploy again, the same way\./);
});

// A transient lock is not a failed read: the boot's reads wait up to the
// flows' 5000 ms busy timeout. A WAL reader is never made busy by a writer,
// so the fixture is switched to a rollback journal, where another process's
// BEGIN EXCLUSIVE makes every reader busy until it ends.
// The lock ends when the shell command `until` returns.
function exclusiveLock(g, until, name) {
  const marker = path.join(g.root, `${name}.locked`);
  const done = path.join(g.root, `${name}.done`);
  return {
    marker, done,
    script: `{ echo 'BEGIN EXCLUSIVE;'; echo ${JSON.stringify(`.shell touch '${marker}'`)}; ${until}; echo 'COMMIT;'; } | sqlite3 ${JSON.stringify(g.db)}; touch ${JSON.stringify(done)}`,
  };
}
const waitFor = (file) => spawnSync('sh', ['-c', `i=0; while [ ! -e ${JSON.stringify(file)} ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; [ -e ${JSON.stringify(file)} ]`]).status === 0;

test('a lock released after about a second: the boot waits and takes its normal decision (c1 starts unverified)', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  assert.equal(spawnSync('sqlite3', [g.db, 'PRAGMA journal_mode=DELETE;'], { encoding: 'utf8' }).stdout.trim(), 'delete');
  const lock = exclusiveLock(g, 'sleep 1', 'short');
  spawn('sh', ['-c', lock.script], { stdio: 'ignore', detached: true }).unref();
  assert.ok(waitFor(lock.marker), 'the lock is held before the boot reads');
  const r = boot(g);
  assert.ok(waitFor(lock.done));
  assert.equal(r.started, true, r.log);
  assert.match(r.log, /was cut during its migration; running the deploy again completes it/);
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
});

test('a lock held past the 5 s timeout at the fingerprint read: held, with the fingerprint line', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  assert.equal(spawnSync('sqlite3', [g.db, 'PRAGMA journal_mode=DELETE;'], { encoding: 'utf8' }).stdout.trim(), 'delete');
  // The ledger reads; the lock is taken just before the fingerprint table
  // check, and held until the boot has ended (at most 60 s), however slow
  // the machine is.
  const release = path.join(g.root, 'long.release');
  const lock = exclusiveLock(g, `i=0; while [ ! -e ${JSON.stringify(release)} ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done`, 'long');
  const real = spawnSync('sh', ['-c', 'command -v sqlite3'], { encoding: 'utf8' }).stdout.trim();
  fs.mkdirSync(path.join(g.root, 'boot-bin'), { recursive: true });
  fs.writeFileSync(path.join(g.root, 'boot-bin', 'sqlite3'), `#!/bin/sh
case "$*" in *sqlite_master*)
  ( ${lock.script.replace('| sqlite3 ', `| ${real} `)} ) >/dev/null 2>&1 &
  while [ ! -e ${JSON.stringify(lock.marker)} ]; do sleep 0.1; done ;;
esac
exec ${JSON.stringify(real)} "$@"
`, { mode: 0o755 });
  const started = Date.now();
  const r = boot(g);
  const waited = Date.now() - started;
  assert.ok(!fs.existsSync(lock.done), 'the lock was held until the boot ended');
  fs.writeFileSync(release, '');
  assert.ok(waitFor(lock.done));
  assert.equal(r.started, false, r.log);
  assert.match(r.log, /HELD: Node-RED not started: the database's stamped schema fingerprints could not be read/);
  assert.ok(waited >= 4500, `the read waited for the busy timeout (${waited} ms)`);
});

// Builder's trial (chain-s2): with no readable record the hold named
// "schema 74 of ?, upgrade to payloads/?". The unknown values are left out.
test('a hold with no readable pending-switch record names only what is known', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { commit: 3 }).signal, 'SIGKILL');
  swap.clearPendingSwitch(g.root, 'new');
  const first = boot(g);
  assert.equal(first.started, false, first.log);
  const note = fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8');
  assert.match(note, /^HELD: Node-RED not started: the upgrade was interrupted while the database was being updated \(schema 73\); no readable pending-switch record proves the retry can finish\. Run the deploy again, the same way/);
  assert.doesNotMatch(note + first.log, /\?/);
});

// ---------------------------------------------------------------------------
// The first script deploy on a factory image. The served flows.json and GUI are
// regular files and nothing resolves to an active payload, so the old schema is
// known only from the legacy capture the deploy made. Stock 0.8.0 and 0.8.1
// start at ledger 70 and reach 0073's stamp: a deploy killed after it, then a
// retry cut before its next commit, leaves a record that starts at the live
// ledger. The boot must hold there as it does on a linked layout.
//
// The database is the release's own seed, booted by its own sync-init-fn, with
// synthetic rows. Seed and flows are read from the release commits and pinned;
// a missing commit fails. The boot runs node-red.init's block up to the start
// decision; Node-RED itself is not launched.
const crypto = require('node:crypto');
const { execFileSync } = require('node:child_process');
const { runBootNode } = require('../lib/osi-migrate/__tests__/helpers/boot-rehearsal');

const FACTORY_EUI = '0016C001F1000001';
const STOCK = {
  'v0.8.0': { commit: 'a0fe1ab72e733b49c8a27fecb94dab2b5f9c8b6a',
    seed: 'c162f49f548d9cc45b7eecda576ad157c0c6c4512688164cf694c42f348d5e60',
    flows: 'aa6e1af1566056360c00e49de0979d169ef9617fe7d26f3cb58e5a6339029205' },
  'v0.8.1': { commit: '5e20911a6575edaa647d11ae72ba54920c10420f',
    seed: 'c162f49f548d9cc45b7eecda576ad157c0c6c4512688164cf694c42f348d5e60',
    flows: '6081c3a850c1a4235cb16689c811e60b0c1ad277f64362d85ff21159fdfe2fc9' },
};
const SERVED = '20261201T000000Z-previous';
const FIRST = '20261201T000000Z';
const RETRY = '20261202T000000Z';
const RETRY2 = '20261203T000000Z';
const HAZARDS = ['trg_dp_zone_env_outbox_ai', 'trg_dp_zone_env_outbox_au'];
const DEPLOY_SH = fs.readFileSync(path.join(REPO, 'deploy.sh'), 'utf8');
const sha = (bytes) => crypto.createHash('sha256').update(bytes).digest('hex');

function stockFile(origin, kind) {
  const file = path.join(scratch, `${origin}-${kind}`);
  if (!fs.existsSync(file)) {
    const source = `conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/${kind === 'seed' ? 'db/farming.db' : 'flows.json'}`;
    const bytes = execFileSync('git', ['-C', REPO, 'show', `${STOCK[origin].commit}:${source}`], { maxBuffer: 64 * 1024 * 1024 });
    assert.equal(sha(bytes), STOCK[origin][kind], `${origin} ${kind}`);
    fs.writeFileSync(file, bytes);
  }
  return file;
}

const FACTORY_ROWS = `BEGIN;
INSERT INTO users(id, username, password_hash, created_at, user_uuid) VALUES (1, 'farmer', 'x', '2026-10-01T00:00:00.000Z', 'aaaaaaaa-0000-4000-8000-000000000001');
INSERT INTO sync_link_state(peer_node, linked, gateway_device_eui, updated_at) VALUES ('cloud', 1, '${FACTORY_EUI}', '2026-10-01T00:00:00.000Z');
INSERT INTO irrigation_zones(id, name, user_id, zone_uuid, gateway_device_eui, created_at, updated_at, sync_version) VALUES
  (1, 'North', 1, '11111111-1111-4111-8111-111111111111', '${FACTORY_EUI}', '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z', 3);
INSERT INTO devices(id, deveui, name, type_id, user_id, irrigation_zone_id, gateway_device_eui, created_at, updated_at, sync_version) VALUES
  (1, 'A840410000000001', 'Kiwi', 'KIWI_SENSOR', 1, 1, '${FACTORY_EUI}', '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z', 1);
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 19)
INSERT INTO device_data(deveui, swt_wm1, swt_wm2, recorded_at)
  SELECT 'A840410000000001', 20 + i, 25 + i, strftime('%Y-%m-%dT%H:%M:%fZ', '2026-11-01T00:00:00Z', '+' || (i * 15) || ' minutes') FROM n;
INSERT INTO zone_daily_environment(zone_id, date, rainfall_mm, flow_liters, rain_source, computed_at, sync_version) VALUES
  (1, '2026-11-01', 2.4, 350, 'weather_station', '2026-11-02T00:00:00.000Z', 1);
COMMIT;`;
// Named samples, over the columns they have at ledger 70.
const SAMPLES = {
  irrigation_zones: 'SELECT id, name, zone_uuid, gateway_device_eui, sync_version FROM irrigation_zones ORDER BY id',
  devices: 'SELECT id, deveui, name, type_id, irrigation_zone_id, sync_version FROM devices ORDER BY id',
  device_data: 'SELECT id, deveui, swt_wm1, swt_wm2, recorded_at FROM device_data ORDER BY id',
  zone_daily_environment: 'SELECT zone_id, date, rainfall_mm, flow_liters, rain_source, computed_at, sync_version FROM zone_daily_environment ORDER BY zone_id, date',
  sync_outbox: 'SELECT event_uuid, aggregate_type, aggregate_key, op, payload_json FROM sync_outbox ORDER BY rowid',
};
function samples(db, rows = SAMPLES) {
  const out = {};
  for (const [name, sql] of Object.entries(rows)) {
    const run = spawnSync('sqlite3', ['-json', db, sql], { encoding: 'utf8' });
    assert.equal(run.status, 0, `${name}: ${run.stderr || run.error}`);
    out[name] = JSON.parse(run.stdout || '[]');
  }
  return out;
}

test('preservation samples reject a failed query and accept an empty result', () => {
  assert.throws(() => samples(':memory:', { broken: 'SELECT missing FROM (SELECT 1)' }), /no such column: missing/);
  assert.deepEqual(samples(':memory:', { empty: 'SELECT 1 WHERE 0' }), { empty: [] });
});

function hazardFingerprints(db) {
  return sqlite(db, `SELECT object_name || '|' || fingerprint FROM schema_object_fingerprints WHERE object_name IN ('${HAZARDS.join("','")}') ORDER BY object_name`);
}

// The stored fingerprints are 0073's, and so are the live bodies.
function assertHazardsStamped(g) {
  assert.equal(hazardFingerprints(g.db), g.owned.map((o) => `${o.name}|${o.fingerprint}`).sort().join('\n'));
  for (const name of HAZARDS) {
    const live = fingerprintOf('trigger', sqlite(g.db, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='${name}'`));
    assert.equal(live, g.owned.find((o) => o.name === name).fingerprint, `${name}: live body`);
  }
}

async function factoryGateway({ origin = 'v0.8.0', layout = 'factory', real = null } = {}) {
  const root = real ? real.srv : fs.mkdtempSync(path.join(scratch, 'factory-'));
  const guiRoot = real ? real.gui : path.join(root, 'gui');
  const db = real ? real.db : path.join(root, 'farming.db');
  fs.copyFileSync(stockFile(origin, 'seed'), db);
  assert.equal(spawnSync('sqlite3', ['-bail', db], { input: FACTORY_ROWS, encoding: 'utf8' }).status, 0);
  assert.deepEqual((await runBootNode(db, FACTORY_EUI, stockFile(origin, 'flows'))).errors, []);
  const flowsPath = path.join(root, 'flows.json');
  fs.copyFileSync(stockFile(origin, 'flows'), flowsPath);
  fs.mkdirSync(guiRoot);
  fs.writeFileSync(path.join(guiRoot, 'index.html'), `<title>stock ${origin}</title>\n`);
  fs.copyFileSync(path.join(__dirname, 'deploy-payload-swap.js'), path.join(root, '.payload-swap.js'));
  const from = schema(db);
  assert.equal(from.head, '70');
  const g = { root, guiRoot, db, flowsPath, from, to: target(), stock: JSON.parse(fs.readFileSync(flowsPath, 'utf8')), origin };
  swap.captureExisting(root, SERVED, flowsPath, guiRoot);
  swap.writeCompatibility(root, SERVED, from.head, from.ledger);
  if (layout === 'linked') {
    swap.flipTo(root, SERVED, guiRoot);
    swap.writePayloadState(root, SERVED, 'healthy', 'fixture');
  }
  assert.equal(swap.activeStamp(root) || swap.currentStamp(root), layout === 'linked' ? SERVED : null);
  g.data = samples(db);
  assert.equal(g.data.device_data.length, 20);
  assert.ok(g.data.sync_outbox.length > 0, 'the linked fixture queued outbox events');
  return g;
}

// What deploy.sh does before migrate-cli: stage, then its own
// record_pending_switch, which derives the hazards from the served flows, records
// the attempt and removes the older records, or at the target does neither.
function factoryAttempt(g, stamp, { clear = true, servedStamp = SERVED, hazards = null } = {}) {
  stage(g.root, stamp);
  const from = schema(g.db);
  const owned = pendingBootOwnedFingerprints({
    flows: g.stock, migrations: loadMigrationCorpus(MIGRATIONS).migrations, appliedHead: Number(from.head), current: storedFingerprints(g.db),
  });
  if (!g.owned) g.owned = owned;
  if (clear) {
    deployRecordsAttempt(g, stamp, servedStamp);
    if (hazards) rewriteJson(payload(g, stamp, 'pending-switch.json'), (r) => ({ ...r, boot_owned: hazards }));
    return;
  }
  // Cut between deploy.sh's write of the new record and its removal of the old.
  swap.writePendingSwitch(g.root, stamp, g.to.head, g.to.ledger, from.head, from.ledger, JSON.stringify(hazards || owned), servedStamp);
}

// The defect: killed after 0073's stamp, no boot, the retry recorded at 73.
async function cutRetryAt73(options = {}) {
  const g = await factoryGateway(options);
  factoryAttempt(g, FIRST);
  assert.deepEqual(g.owned.map((o) => `${o.version} ${o.name}`).sort(), HAZARDS.map((name) => `73 ${name}`));
  const cut = migrate(g.db, { stamp: 3 });
  assert.equal(cut.signal, 'SIGKILL', cut.stdout + cut.stderr);
  assert.equal(schema(g.db).head, '73');
  factoryAttempt(g, RETRY, options);
  const record = swap.readPendingSwitches(g.root).find((r) => r.payload_stamp === RETRY);
  assert.equal(record.from_ledger, schema(g.db).ledger);
  assert.equal(record.served_stamp, options.servedStamp === undefined ? SERVED : options.servedStamp);
  assert.deepEqual(record.boot_owned, g.owned, 'the retry carries the first attempt\'s hazards');
  assertHazardsStamped(g);
  return g;
}

const payload = (g, stamp, name) => path.join(g.root, 'payloads', stamp, name);
const marker = (g) => path.join(g.root, 'payloads', '.legacy-capture.json');
const pendingOf = (g) => (swap.pendingSwitchFiles(g.root) || '').split('\n').filter(Boolean).map((f) => [f, fs.readFileSync(f, 'utf8')]);

// Held by the boot: nothing switched or rewritten, the evidence kept, data and
// 0073's bodies as they were, and held again at the next boot.
function assertFactoryHeld(g, pattern, { head = '73' } = {}) {
  const kept = pendingOf(g);
  const served = sha(fs.readFileSync(g.flowsPath));
  for (const again of [false, true]) {
    const r = boot(g);
    assert.equal(r.started, false, r.log || 'the init gate approved the start');
    assert.match(r.log, pattern);
    assert.match(fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8'), pattern, `note (${again ? 'second' : 'first'} boot)`);
  }
  assert.equal(swap.readPayloadState(g.root).state, 'held');
  assert.deepEqual(pendingOf(g), kept, 'the records are kept');
  assert.equal(sha(fs.readFileSync(g.flowsPath)), served);
  assert.equal(swap.currentStamp(g.root), null, 'nothing was switched in');
  assert.equal(schema(g.db).head, head);
  assert.deepEqual(samples(g.db), g.data);
}

// The deploy run again, with the real migrate CLI, verify-head, and the switch
// through the served capture.
function factoryRetryCompletes(g, stamp, { oldBodies = false } = {}) {
  factoryAttempt(g, stamp);
  const run = migrate(g.db);
  assert.equal(run.status, 0, run.stdout + run.stderr);
  const verify = spawnSync(process.execPath, [path.join(REPO, 'scripts/verify-head-cli.js'), g.db, '--migrations-dir', MIGRATIONS], { encoding: 'utf8' });
  assert.equal(verify.status, 0, verify.stdout + verify.stderr);
  const now = schema(g.db);
  assert.deepEqual(now, g.to);
  swap.writeCompatibility(g.root, stamp, now.head, now.ledger);
  swap.markActivated(g.root, stamp);
  swap.flipTo(g.root, stamp, g.guiRoot, SERVED);
  swap.writePayloadState(g.root, stamp, 'unverified', 'switched in by this deploy; its health check is pending');
  swap.clearPendingSwitch(g.root, stamp);
  assertServes(g, stamp);
  // The health check passed (deploy.sh, after the switch).
  fs.rmSync(path.join(g.root, 'DEPLOY-HELD'), { force: true });
  swap.markHealthy(g.root, stamp);
  swap.writePayloadState(g.root, stamp, 'healthy', 'its deploy health check passed');
  const after = boot(g);
  assert.equal(after.started, true, after.log);
  assert.equal(swap.readPayloadState(g.root).state, 'healthy');
  assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
  assert.deepEqual(swap.readPendingSwitches(g.root), [], 'the boot on the active payload removed what was left');
  assert.deepEqual(samples(g.db), g.data);
  if (!oldBodies) {
    assert.equal(hazardFingerprints(g.db), hazardFingerprints(path.join(REPO, 'database/farming.db')));
    assertHazardsStamped(g);
  }
  assert.equal(sqlite(g.db, 'PRAGMA integrity_check'), 'ok');
  assert.equal(sqlite(g.db, 'PRAGMA foreign_key_check'), '');
}

// Both live links lead into the payload, and its bytes are the target's.
function assertServes(g, stamp) {
  assert.equal(swap.currentStamp(g.root), stamp);
  assert.equal(swap.guiStamp(g.root, g.guiRoot), stamp);
  assert.equal(fs.realpathSync(g.flowsPath), fs.realpathSync(payload(g, stamp, 'flows.json')));
  assert.equal(fs.realpathSync(g.guiRoot), fs.realpathSync(payload(g, stamp, 'gui')));
  assert.deepEqual(JSON.parse(fs.readFileSync(g.flowsPath, 'utf8')), [{ id: 'x', stamp }]);
  assert.equal(fs.readFileSync(path.join(g.guiRoot, 'index.html'), 'utf8'), `<title>${stamp}</title>\n`);
  assert.equal(swap.verifyPair(g.root, stamp, g.guiRoot), true);
}

for (const origin of Object.keys(STOCK)) {
  test(`factory retry hold: ${origin}, linked control: 0073 stamped, the retry cut before its first commit: held`, async () => {
    const g = await cutRetryAt73({ origin, layout: 'linked' });
    const r = boot(g);
    assert.equal(r.started, false, r.log);
    assert.match(r.log, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
    assert.equal(swap.currentStamp(g.root), SERVED);
    assertHazardsStamped(g);
    assert.deepEqual(samples(g.db), g.data);
  });
  test(`factory retry hold: ${origin}, factory layout: 0073 stamped, the retry cut before its first commit: held; the retry completes`, async () => {
    const g = await cutRetryAt73({ origin });
    assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
    assertHazardsStamped(g);
    factoryRetryCompletes(g, RETRY2);
  });
}

test('factory: the retry is cut before it removes the first attempt\'s record: held; the retry completes', async () => {
  const g = await cutRetryAt73({ clear: false });
  assert.equal(swap.readPendingSwitches(g.root).length, 2);
  assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
  assertHazardsStamped(g);
  factoryRetryCompletes(g, RETRY2);
});

test('factory: held at the first cut, the retry cut before its first commit: held again; the retry completes', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
  assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
  factoryAttempt(g, RETRY);
  assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
  assertHazardsStamped(g);
  factoryRetryCompletes(g, RETRY2);
});

test('factory: the retry cut after its first commit: held by the carried hazard; the retry completes', async () => {
  const g = await cutRetryAt73();
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/, { head: '74' });
  factoryRetryCompletes(g, RETRY2);
});

test('factory: no deploy ever ran: starts, nothing is written', async () => {
  const g = await factoryGateway();
  fs.rmSync(path.join(g.root, 'payloads'), { recursive: true });
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.equal(swap.readPayloadState(g.root), null);
  assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
});

test('factory: captured, cut before any migration: the served payload starts; the deploy run again completes', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.equal(swap.readPayloadState(g.root), null);
  assert.deepEqual(samples(g.db), g.data);
  factoryRetryCompletes(g, RETRY);
});

test('factory: a recapture at the live ledger cannot hide a recorded stamped cut', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
  assertHazardsStamped(g);
  const live = schema(g.db);
  assert.equal(live.head, '73');

  // An older deploy recaptured the same factory files after losing the original capture.
  fs.rmSync(marker(g));
  fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true });
  swap.captureExisting(g.root, 'recaptured', g.flowsPath, g.guiRoot);
  swap.writeCompatibility(g.root, 'recaptured', live.head, live.ledger);

  assertFactoryHeld(g, /schema the served flows ran on cannot be established.*capture.*recorded after/);
  assertHazardsStamped(g);
});

for (const [label, recaptureFirst, cut, reason, lostHazards, replaceRetry] of [
  ['recapture before a stamped retry', true, { stamp: 3 }, /capture was recorded after the database advanced/],
  ['recapture before a stamped retry with unavailable fingerprints', true, { stamp: 3 }, /pending-switch\.json.*cannot prove when the capture was recorded/, true],
  ['recapture with unavailable fingerprints followed by a newer retry', true, { stamp: 3 }, /pending-switch\.json.*cannot prove when the capture was recorded/, true, true],
  ['recapture after a stamped retry', false, { stamp: 3 }, /capture was recorded after the database advanced/],
  ['recapture after an older null-fingerprint retry, then a replacement', false, { stamp: 3 }, /pending-switch\.json.*cannot prove when the capture was recorded/, true, true],
  ['recapture after an unstamped retry', false, { commit: 3 }, /names payloads\/.*-previous as the served payload, not payloads\/recaptured/],
]) {
  test(`factory: the older helper's ${label} cannot approve startup`, async () => {
    const g = await factoryGateway();
    const legacy = require(olderHelper());
    factoryAttempt(g, FIRST);
    if (lostHazards) rewriteJson(payload(g, FIRST, 'pending-switch.json'), (r) => ({ ...r, boot_owned: null }));
    assert.equal(migrate(g.db, cut).signal, 'SIGKILL');
    const live = schema(g.db);
    assert.equal(live.head, '73');

    const recapture = () => {
      fs.rmSync(marker(g));
      fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true });
      legacy.captureExisting(g.root, 'recaptured', g.flowsPath, g.guiRoot);
      legacy.writeCompatibility(g.root, 'recaptured', live.head, live.ledger);
    };
    if (recaptureFirst) recapture();
    stage(g.root, RETRY);
    const servedStamp = recaptureFirst ? 'recaptured' : SERVED;
    const owned = pendingBootOwnedFingerprints({
      flows: g.stock, migrations: loadMigrationCorpus(MIGRATIONS).migrations, appliedHead: 73, current: storedFingerprints(g.db),
    });
    legacy.writePendingSwitch(g.root, RETRY, g.to.head, g.to.ledger, live.head, live.ledger, owned, servedStamp);
    legacy.clearOtherPendingSwitches(g.root, RETRY);
    if (!recaptureFirst) recapture();

    const records = swap.readPendingSwitches(g.root);
    assert.equal(records.length, 1);
    assert.equal(records[0].format, 2);
    assert.equal(records[0].served_stamp, servedStamp);
    assert.equal(records[0].from_ledger, live.ledger);
    assert.equal(Object.hasOwn(records[0], 'since_ledger'), false);
    assert.deepEqual(records[0].boot_owned, lostHazards ? null : g.owned);
    if (!lostHazards) {
      const stored = storedFingerprints(g.db);
      assert.equal(records[0].boot_owned.some((entry) => stored.get(`${entry.type} ${entry.name}`) === entry.fingerprint), cut.stamp === 3);
    }

    if (replaceRetry) {
      assert.equal(swap.legacyCapturePreflight(g.root, g.flowsPath, g.guiRoot), null);
      assert.equal(swap.legacyCaptureStamp(g.root, g.flowsPath, g.guiRoot), 'recaptured');
      factoryAttempt(g, RETRY2, { servedStamp: 'recaptured' });
    }
    assertFactoryHeld(g, /schema the served flows ran on cannot be established/);
    assert.match(fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8'), reason);
    if (replaceRetry) {
      const [replacement] = swap.readPendingSwitches(g.root);
      assert.equal(replacement.payload_stamp, RETRY2);
      assert.equal(replacement.boot_owned, null);
      assert.equal(replacement.since_ledger, null, 'the replacement must retain the unknown earlier ledger');
    }
    if (cut.stamp) assertHazardsStamped(g);
  });
}

for (const [label, change, reason] of [
  ['a malformed earlier ledger', (r) => ({ ...r, since_ledger: '70:bad' }), /cannot prove when the capture was recorded/],
  ['a malformed fingerprint list', (r) => ({ ...r, boot_owned: [null] }), /cannot prove when the capture was recorded/],
  ['a standalone unnamed record', (r) => ({ ...r, served_stamp: '' }), /is invalid/],
  ['a standalone unreadable record', null, /is unreadable/],
]) {
  test(`factory: a capture at the live ledger with ${label} is held`, async () => {
    const g = await factoryGateway();
    factoryAttempt(g, FIRST);
    const file = payload(g, FIRST, 'pending-switch.json');
    if (change) rewriteJson(file, change);
    else fs.writeFileSync(file, '{"format":2');
    assertFactoryHeld(g, new RegExp(`schema the served flows ran on cannot be established.*pending-switch\\.json.*${reason.source}`), { head: '70' });
  });
}

test('factory: a matched retry at the live ledger cannot hide an unreadable earlier record', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  fs.writeFileSync(payload(g, FIRST, 'pending-switch.json'), '{"format":2');
  factoryAttempt(g, RETRY);
  const [retry] = swap.readPendingSwitches(g.root);
  assert.equal(retry.since_ledger, g.from.ledger);
  assert.equal(retry.boot_owned, null);
  assertFactoryHeld(g, /schema the served flows ran on cannot be established.*pending-switch\.json is unreadable/, { head: '70' });
});

test('factory: a capture at the live ledger with a matching earlier ledger starts without fingerprints', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  rewriteJson(payload(g, FIRST, 'pending-switch.json'), (r) => ({ ...r, boot_owned: null }));
  const before = pendingOf(g);
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.equal(swap.readPayloadState(g.root), null);
  assert.deepEqual(pendingOf(g), before);
});

test('factory: cut after commit 73 before its stamp: starts unverified; after the real 0.8.0 boot node the retry completes', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: 3 }).signal, 'SIGKILL');
  assert.equal(schema(g.db).head, '73');
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.match(r.log, new RegExp(`payloads/${SERVED} was recorded for schema 70, the database is at schema 73`));
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  assert.equal(swap.currentStamp(g.root), null);
  assert.deepEqual((await runBootNode(g.db, FACTORY_EUI, stockFile('v0.8.0', 'flows'))).errors, []);
  assert.equal(boot(g).started, true, 'a second boot starts it too');
  // 0073 is in the ledger and the 0.8.0 boot node put its own bodies back: they
  // stay until the new payload's boot node writes its own, which are 0073's.
  const liveBody = (name) => fingerprintOf('trigger', sqlite(g.db, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='${name}'`));
  const old = HAZARDS.map(liveBody);
  const wanted = HAZARDS.map((name) => g.owned.find((o) => o.name === name).fingerprint);
  HAZARDS.forEach((name, i) => assert.notEqual(old[i], wanted[i], `${name}: the 0.8.0 body`));
  factoryRetryCompletes(g, RETRY, { oldBodies: true });
  assert.deepEqual(HAZARDS.map(liveBody), old);
  assert.deepEqual((await runBootNode(g.db, FACTORY_EUI, path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'))).errors, []);
  assert.deepEqual(HAZARDS.map(liveBody), wanted);
  const verify = spawnSync(process.execPath, [path.join(REPO, 'scripts/verify-head-cli.js'), g.db, '--migrations-dir', MIGRATIONS], { encoding: 'utf8', env: { ...process.env, OSI_BASELINE_RUNNER: 'node-sqlite' } });
  assert.equal(verify.status, 0, verify.stdout + verify.stderr);
  assert.equal(hazardFingerprints(g.db), hazardFingerprints(path.join(REPO, 'database/farming.db')));
  assert.deepEqual(samples(g.db), g.data);
});

test('factory: the unstamped cut, then a retry cut before its first commit: starts unverified; the next retry completes', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  factoryAttempt(g, RETRY);
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  factoryRetryCompletes(g, RETRY2);
});

test('factory: the complete target switches forward through the served capture; its health check is owed', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: PENDING.length }).signal, 'SIGKILL');
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.match(r.log, new RegExp(`switched forward to payloads/${FIRST}`));
  assertServes(g, FIRST);
  assert.equal(swap.readHealth(g.root, FIRST).state, 'activated');
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  assert.equal(swap.verifyCompatibility(g.root, FIRST, g.to.head, g.to.ledger), true);
  assert.deepEqual(swap.readPendingSwitches(g.root), []);
  assert.deepEqual(samples(g.db), g.data);
});

// The complete target still switches forward when the original record is gone:
// the database alone proves which payload fits.
test('factory: the complete target switches forward without the original compatibility', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: PENDING.length }).signal, 'SIGKILL');
  fs.rmSync(payload(g, SERVED, 'compatibility.json'));
  assert.equal(boot(g).started, true);
  assertServes(g, FIRST);
});

const rewriteJson = (file, change) => fs.writeFileSync(file, `${JSON.stringify(change(JSON.parse(fs.readFileSync(file, 'utf8'))))}\n`);
const compat = (g) => payload(g, SERVED, 'compatibility.json');

// The capture cannot vouch for the original schema.
const CAPTURE_FAULTS = {
  'the live flows changed': (g) => fs.appendFileSync(g.flowsPath, '\n'),
  'the live GUI changed': (g) => fs.appendFileSync(path.join(g.guiRoot, 'index.html'), 'x'),
  'the retained flows changed': (g) => fs.appendFileSync(payload(g, SERVED, 'flows.json'), '\n'),
  'the retained GUI changed': (g) => fs.writeFileSync(payload(g, SERVED, 'gui/extra.html'), 'x'),
  'the retained flows are a link': (g) => { fs.rmSync(payload(g, SERVED, 'flows.json')); fs.symlinkSync(g.flowsPath, payload(g, SERVED, 'flows.json')); },
  'the retained GUI is a link': (g) => { fs.rmSync(payload(g, SERVED, 'gui'), { recursive: true }); fs.symlinkSync(g.guiRoot, payload(g, SERVED, 'gui')); },
  'the capture is a link out of payloads': (g) => { const out = path.join(g.root, 'elsewhere'); fs.renameSync(path.join(g.root, 'payloads', SERVED), out); fs.symlinkSync(out, path.join(g.root, 'payloads', SERVED)); },
  'the capture is gone': (g) => fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true }),
  'the marker is absent': (g) => fs.rmSync(marker(g)),
  'the marker is unreadable': (g) => fs.writeFileSync(marker(g), '{'),
  'the marker is a link': (g) => { fs.renameSync(marker(g), path.join(g.root, 'm.json')); fs.symlinkSync(path.join(g.root, 'm.json'), marker(g)); },
  'the marker names another path': (g) => rewriteJson(marker(g), (m) => ({ ...m, flows_path: '/elsewhere/flows.json' })),
  'the marker names a foreign directory': (g) => rewriteJson(marker(g), (m) => ({ ...m, stamp: `../payloads/${SERVED}` })),
  'the compatibility is absent': (g) => fs.rmSync(compat(g)),
  'the compatibility is unreadable': (g) => fs.writeFileSync(compat(g), '{"format":1'),
  'the compatibility is empty': (g) => fs.writeFileSync(compat(g), ''),
  'the compatibility is a link': (g) => { fs.renameSync(compat(g), path.join(g.root, 'c.json')); fs.symlinkSync(path.join(g.root, 'c.json'), compat(g)); },
  'the compatibility names another payload': (g) => rewriteJson(compat(g), (c) => ({ ...c, payload_stamp: FIRST })),
  'the compatibility has another format': (g) => rewriteJson(compat(g), (c) => ({ ...c, format: 9 })),
  'the compatibility head disagrees with its ledger': (g) => rewriteJson(compat(g), (c) => ({ ...c, schema_head: '69' })),
  'the compatibility ledger repeats a version': (g) => rewriteJson(compat(g), (c) => ({ ...c, schema_ledger: `${c.schema_ledger},70:${'0'.repeat(64)}` })),
  'the compatibility ledger is not version:checksum pairs': (g) => rewriteJson(compat(g), (c) => ({ ...c, schema_ledger: '70:a' })),
};
const MISSING_EVIDENCE = /the schema the served flows ran on cannot be established/;
for (const [label, fault] of Object.entries(CAPTURE_FAULTS)) {
  test(`factory: ${label}, with a retry record at the live ledger: held, the evidence kept, no deploy advised`, async () => {
    const g = await cutRetryAt73();
    fault(g);
    assertFactoryHeld(g, MISSING_EVIDENCE);
    assert.doesNotMatch(fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8'), /[Rr]un the deploy again/);
    assertHazardsStamped(g);
  });
}

for (const label of ['the compatibility is absent', 'the compatibility is unreadable', 'the live flows changed', 'the marker is absent']) {
  test(`factory: ${label}, nothing shows a transition: starts`, async () => {
    const g = await factoryGateway();
    CAPTURE_FAULTS[label](g);
    const r = boot(g);
    assert.equal(r.started, true, r.log);
    assert.equal(swap.readPayloadState(g.root), null);
  });
  test(`factory: ${label}, and only an unreadable pending record: starts`, async () => {
    const g = await factoryGateway();
    stage(g.root, FIRST);
    fs.writeFileSync(payload(g, FIRST, 'pending-switch.json'), '{"format":2');
    CAPTURE_FAULTS[label](g);
    const r = boot(g);
    assert.equal(r.started, true, r.log);
  });
}

// A record that is not a credible attempt is no evidence on its own.
for (const [label, change] of Object.entries({
  'an empty served stamp': (r) => ({ ...r, served_stamp: '' }),
  'a served stamp with a path': (r) => ({ ...r, served_stamp: '../x' }),
  'no served stamp (format 1)': ({ served_stamp, ...r }) => ({ ...r, format: 1 }),
  'an invalid ledger': (r) => ({ ...r, from_ledger: '73:a' }),
  'another payload\'s stamp': (r) => ({ ...r, payload_stamp: FIRST }),
})) {
  test(`factory: compatibility absent and a record with ${label}: not credible, starts`, async () => {
    const g = await cutRetryAt73();
    fs.rmSync(compat(g));
    rewriteJson(payload(g, RETRY, 'pending-switch.json'), change);
    const r = boot(g);
    assert.equal(r.started, true, r.log);
  });
  test(`factory: verified capture, database advanced, a record with ${label}: held, naming the record`, async () => {
    const g = await cutRetryAt73();
    rewriteJson(payload(g, RETRY, 'pending-switch.json'), change);
    assertFactoryHeld(g, new RegExp(`payloads/${RETRY}/pending-switch\\.json`));
    factoryRetryCompletes(g, RETRY2);
  });
}

test('factory: verified capture, database advanced, no pending record: held, named; the retry completes', async () => {
  const g = await cutRetryAt73();
  swap.clearPendingSwitch(g.root, RETRY);
  assertFactoryHeld(g, /no pending-switch record/);
  factoryRetryCompletes(g, RETRY2);
});

test('factory: verified capture, database advanced, the record unreadable: held, naming it; the retry completes', async () => {
  const g = await cutRetryAt73();
  fs.writeFileSync(payload(g, RETRY, 'pending-switch.json'), '{"format":2');
  assertFactoryHeld(g, new RegExp(`payloads/${RETRY}/pending-switch\\.json is unreadable`));
});

test('factory: verified capture, database advanced, the record names another capture: held, naming both', async () => {
  const g = await cutRetryAt73({ servedStamp: '20261130T000000Z-previous' });
  assertFactoryHeld(g, new RegExp(`payloads/${RETRY}/pending-switch\\.json names payloads/20261130T000000Z-previous`));
});

test('factory: an unstamped cut with a bound record beside an unreadable one: held, naming it; the retry completes', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  stage(g.root, RETRY);
  fs.writeFileSync(payload(g, RETRY, 'pending-switch.json'), '{"format":2');
  assertFactoryHeld(g, new RegExp(`payloads/${RETRY}/pending-switch\\.json is unreadable`), { head: '71' });
  fs.rmSync(path.join(g.root, 'payloads', RETRY), { recursive: true });
  factoryRetryCompletes(g, RETRY2);
});

// A gateway without a GUI directory is not captured (deploy.sh records an empty
// served stamp): the first-cut rule decides as it did before.
for (const [label, cut, held] of [['stamped', { stamp: 3 }, true], ['unstamped', { commit: 1 }, false]]) {
  test(`factory: no capture was made, 0073 ${label} at a first cut: ${held ? 'held' : 'starts unverified'}`, async () => {
    const g = await factoryGateway();
    fs.rmSync(marker(g));
    fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true });
    factoryAttempt(g, FIRST, { servedStamp: '' });
    assert.equal(migrate(g.db, cut).signal, 'SIGKILL');
    const r = boot(g);
    assert.equal(r.started, !held, r.log);
    assert.match(r.log, held ? /migration 73's new body of trigger/ : /the served payload was recorded for schema 70, the database is at schema 71/);
    assert.equal(swap.readPayloadState(g.root).state, held ? 'held' : 'unverified');
  });
}

test('factory: a first cut with 0073 stamped and the original compatibility absent: held without advising a deploy', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
  fs.rmSync(compat(g));
  assertFactoryHeld(g, MISSING_EVIDENCE);
  assertHazardsStamped(g);
});

test('factory: the hazard list is unavailable: held; the retry keeps it unavailable and completes', async () => {
  const g = await cutRetryAt73();
  rewriteJson(payload(g, RETRY, 'pending-switch.json'), (r) => ({ ...r, boot_owned: null }));
  assertFactoryHeld(g, /could not derive what the old payload would rewrite/);
  factoryRetryCompletes(g, RETRY2);
});

test('factory: a hold the deploy wrote stays in force', async () => {
  const g = await cutRetryAt73();
  swap.writePayloadState(g.root, '', 'held', 'the deploy wrote this');
  fs.writeFileSync(path.join(g.root, 'DEPLOY-HELD'), 'HELD: deploy note\n');
  const before = fs.readFileSync(path.join(g.root, 'payload-state.json'), 'utf8');
  const kept = pendingOf(g);
  const r = boot(g);
  assert.equal(r.started, false, r.log);
  assert.match(r.log, /HELD: deploy note/);
  assert.equal(fs.readFileSync(path.join(g.root, 'payload-state.json'), 'utf8'), before);
  assert.deepEqual(pendingOf(g), kept);
});

for (const [why, spoil, names, cut = { stamp: PENDING.length }] of [
  ['its GUI is missing', (g) => fs.rmSync(payload(g, FIRST, 'gui'), { recursive: true }), /its flows or GUI are missing/, { commit: PENDING.length }],
  ['its flows are missing', (g) => fs.rmSync(payload(g, FIRST, 'flows.json')), /its flows or GUI are missing/],
  ['a module is incomplete', (g) => fs.rmSync(payload(g, FIRST, 'modules/osi-a'), { recursive: true }), /its helper modules are incomplete/],
  ['its health check failed', (g) => swap.markFailed(g.root, FIRST, 'fixture'), /its health check failed/],
]) {
  for (const original of ['verified', 'unreadable']) {
    test(`factory: the target ledger is reached, ${why}, original compatibility ${original}: held, naming the target`, async () => {
      const g = await factoryGateway();
      factoryAttempt(g, FIRST);
      assert.equal(migrate(g.db, cut).signal, 'SIGKILL');
      spoil(g);
      if (original === 'unreadable') fs.writeFileSync(compat(g), '{');
      assertFactoryHeld(g, new RegExp(`payloads/${FIRST}[^\\n]*${names.source}`), { head: g.to.head });
      if (original === 'verified') factoryRetryCompletes(g, RETRY);
    });
  }
}

test('factory without a capture: a reached target with missing GUI is held until it can start', async () => {
  const g = await factoryGateway();
  fs.rmSync(marker(g));
  fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true });
  fs.rmSync(g.guiRoot, { recursive: true });
  factoryAttempt(g, FIRST, { servedStamp: '' });
  assert.equal(migrate(g.db, { stamp: PENDING.length }).signal, 'SIGKILL');
  assert.deepEqual(schema(g.db), g.to);
  const gui = payload(g, FIRST, 'gui');
  fs.renameSync(gui, `${gui}-held`);

  assertFactoryHeld(g, new RegExp(`payloads/${FIRST} fits the database and cannot be started: its flows or GUI are missing`), { head: g.to.head });
  fs.renameSync(`${gui}-held`, gui);
  const started = boot(g);
  assert.equal(started.started, true, started.log);
  assert.equal(swap.currentStamp(g.root), FIRST);
  assert.deepEqual(pendingOf(g), []);
});

// EB22: the same boundary for an upgrade that gives the old boot node nothing to
// undo. The base before this fix started the old files there.
const BASE_BEFORE_FACTORY_HOLD = '42b10f4968ad19f68abe8c77144727a37e2c0685';
test('factory: the target ledger is committed, the hazard list is empty and the candidate cannot activate: the base started the old files, now held', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST, { hazards: [] });
  assert.equal(migrate(g.db, { stamp: PENDING.length }).signal, 'SIGKILL');
  assert.deepEqual(schema(g.db), g.to);
  swap.markFailed(g.root, FIRST, 'fixture');
  const [record] = swap.readPendingSwitches(g.root);
  assert.deepEqual([record.payload_stamp, record.served_stamp, record.from_ledger, record.schema_ledger, record.boot_owned],
    [FIRST, SERVED, g.from.ledger, g.to.ledger, []]);
  assert.equal(swap.legacyCaptureStamp(g.root, g.flowsPath, g.guiRoot), SERVED, 'the original capture is verified');
  assert.equal(swap.verifyCompatibility(g.root, SERVED, g.from.head, g.from.ledger), true);
  const kept = pendingOf(g);

  const helper = path.join(g.root, '.payload-swap.js');
  const fixed = fs.readFileSync(helper);
  fs.writeFileSync(helper, execFileSync('git', ['-C', REPO, 'show', `${BASE_BEFORE_FACTORY_HOLD}:scripts/deploy-payload-swap.js`], { maxBuffer: 8 * 1024 * 1024 }));
  const base = boot(g);
  assert.equal(base.started, true, 'the base approved the start');
  assert.equal(swap.readPayloadState(g.root), null);
  assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
  assert.deepEqual(pendingOf(g), kept);

  fs.writeFileSync(helper, fixed);
  assertFactoryHeld(g, new RegExp(`payloads/${FIRST} fits the database and cannot be started: its health check failed`), { head: g.to.head });
  assert.equal(sha(fs.readFileSync(g.flowsPath)), STOCK[g.origin].flows, 'the old flows are the stock bytes');
  assert.ok(fs.lstatSync(g.flowsPath).isFile() && fs.lstatSync(g.guiRoot).isDirectory(), 'the old files are still regular');
  assert.equal(swap.legacyCaptureStamp(g.root, g.flowsPath, g.guiRoot), SERVED, 'the capture is kept');
  assert.equal(swap.verifyCompatibility(g.root, SERVED, g.from.head, g.from.ledger), true);
  assert.equal(swap.readHealth(g.root, FIRST).state, 'failed');
  assertHazardsStamped(g);
  factoryRetryCompletes(g, RETRY);
});

// --- Council round 1 --------------------------------------------------------
const shellFn = (name) => new RegExp(`^${name}\\(\\) \\{\\n[\\s\\S]*?^\\}\\n`, 'm').exec(DEPLOY_SH)[0];
const shellEnv = (g, extra) => ({ ...process.env, SWAP_ROOT: g.root, SWAP_JS: path.join(__dirname, 'deploy-payload-swap.js'), DB_PATH: g.db, GUI_ROOT: g.guiRoot,
  TMP_DIR: REPO, migrations_dir: MIGRATIONS, ...extra });

// deploy.sh's record_pending_switch, as it runs just before migrate-cli.
function deployRecordsAttempt(g, stamp, servedStamp, { cutAfterRecord = false } = {}) {
  const cut = cutAfterRecord ? '\nkill -KILL "$$"' : '';
  const run = spawnSync('sh', ['-eu', '-c', `${['swap_call', 'schema_compatibility_metadata', 'record_pending_switch'].map(shellFn).join('\n')}\nrecord_pending_switch\necho RECORDED${cut}`], {
    encoding: 'utf8', env: shellEnv(g, { DEPLOY_STAMP: stamp, SERVED_STAMP: servedStamp }),
  });
  if (cutAfterRecord) assert.equal(run.signal, 'SIGKILL', run.stderr);
  else assert.equal(run.status, 0, run.stderr);
  assert.match(run.stdout, /RECORDED/);
}

// (d) At the target, deploy.sh records no attempt and removes no record.
test('factory fixture: an attempt at the target leaves the records as deploy.sh does', async () => {
  const build = async () => {
    const g = await factoryGateway();
    factoryAttempt(g, FIRST);
    assert.equal(migrate(g.db, { stamp: PENDING.length }).signal, 'SIGKILL');
    swap.markFailed(g.root, FIRST, 'fixture');
    return g;
  };
  const records = (g) => pendingOf(g).map(([file, text]) => [path.relative(g.root, file), text]);
  const deployed = await build();
  const before = records(deployed);
  stage(deployed.root, RETRY);
  deployRecordsAttempt(deployed, RETRY, SERVED);
  assert.deepEqual(records(deployed), before, 'deploy.sh returns before it writes or clears');
  const fixture = await build();
  const own = records(fixture);
  factoryAttempt(fixture, RETRY);
  assert.deepEqual(records(fixture).map(([file]) => file), own.map(([file]) => file), 'the fixture does the same');
  assert.deepEqual(records(fixture), own);
});

// (c) deploy.sh's exit handler for a deploy refused before its first commit that
// found Node-RED stopped or running, with the init gate on the restart path.
// <helper>: the swap helper the deploy ran with.
function ordinaryAbort(g, stamp, prev, helper = path.join(__dirname, 'deploy-payload-swap.js'), wasRunning = false) {
  const begin = DEPLOY_SH.indexOf('        # A pre-activation failure still has the old pair live');
  const end = DEPLOY_SH.indexOf('    if [ "${DEPLOY_HOLD_SERVICES:-0}" != "1" ] && ! restore_identityd_prior_state', begin);
  assert.ok(begin !== -1 && end > begin);
  const run = spawnSync('sh', ['-c', `${['swap_call', 'schema_compatibility_metadata', 'verify_payload_db_compatibility', 'restore_as_found', 'restart_previous_payload'].map(shellFn).join('\n')}
${wasRunning ? bootFunctions(g) : ''}
logger() { echo "$*" >&2; }
repair_health_start() { ${wasRunning ? 'payload_switch_repair; payload_schema_check && payload_hold_check' : 'echo "(stub) start"'}; }
wait_for_node_red_health() { return 0; }
restore_previous_firmware_version() { :; }
restart_node_red() { echo "(stub) restart"; }
hold_node_red_stopped() { :; }
hold_identityd_stopped() { :; }
PRE_STOP_SCHEMA="$(schema_compatibility_metadata)"
PRE_STOP_ACTIVE="$(swap_call currentStamp)"
if false; then :; else
${DEPLOY_SH.slice(begin, end)}
echo ABORTED`], { encoding: 'utf8', env: shellEnv(g, { SWAP_JS: helper, DEPLOY_STAMP: stamp, PREV_STAMP: prev, PRE_STOP_RUNNING: wasRunning ? '1' : '0', PAYLOAD_FLIPPED: '0', node_red_restart_needed: '1', TMP_DIR: path.join(g.root, 'no-tmp'), OSI_DB_PATH: g.db }) });
  assert.equal(run.status, 0, run.stderr);
  assert.match(run.stdout, /ABORTED/);
  assert.match(run.stderr, wasRunning ? /runs again as this deploy found it/ : /Node-RED was not running when this deploy began; left as found/);
  assert.ok(!fs.existsSync(path.join(g.root, 'payloads', stamp, 'flows.json')), 'the handler discards the stage');
}

// The helper of main before this change: it discards a stage with its record.
function olderHelper() {
  const file = path.join(scratch, 'older-payload-swap.js');
  if (!fs.existsSync(file)) fs.writeFileSync(file, execFileSync('git', ['-C', REPO, 'show', `${BASE_BEFORE_FACTORY_HOLD}:scripts/deploy-payload-swap.js`], { maxBuffer: 8 * 1024 * 1024 }));
  return file;
}

const UNACCOUNTED = /the record of an earlier attempt is gone/;
const CARRIED = /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/;
for (const [who, helper, reason] of [['this helper', () => undefined, CARRIED], ['an older helper, which drops the record', olderHelper, UNACCOUNTED]]) {
  for (const [label, advance] of [['before its first commit', null], ['after its first commit', { commit: 1 }]]) {
    test(`factory: a retry of ${who} exits on its own, the next one is cut ${label}: held; the deploy completes`, async () => {
      const g = await cutRetryAt73();
      ordinaryAbort(g, RETRY, SERVED, helper());
      const left = swap.readPendingSwitches(g.root).map((r) => r.boot_owned);
      assert.equal(swap.readPayloadState(g.root), null, 'the handler left no hold');
      factoryAttempt(g, RETRY2);
      if (advance) assert.equal(migrate(g.db, advance).signal, 'SIGKILL');
      assertFactoryHeld(g, reason, { head: advance ? '74' : '73' });
      assert.deepEqual(left, reason === CARRIED ? [g.owned] : []);
      factoryRetryCompletes(g, '20261204T000000Z');
    });
    test(`(g) linked: a retry of ${who} exits on its own, the next one is cut ${label}: held; the deploy completes`, async () => {
      const g = await gateway();
      assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
      recordAttempt(g, 'retry1');
      ordinaryAbort(g, 'retry1', 'old', helper());
      recordAttempt(g, 'retry2');
      if (advance) assert.equal(migrate(g.db, advance).signal, 'SIGKILL');
      const r = boot(g);
      assert.equal(r.started, false, r.log || 'the init gate approved the start');
      assert.match(r.log, reason);
      assert.equal(swap.currentStamp(g.root), 'old');
      assert.equal(swap.readPayloadState(g.root).state, 'held');
      finishAttempt(g, 'retry3');
    });
  }
}

test('(g) a refused first attempt leaves no record behind; a retry over an advanced database leaves only its record', async () => {
  const first = await gateway();
  ordinaryAbort(first, 'new', 'old');
  assert.ok(!fs.existsSync(path.join(first.root, 'payloads', 'new')));
  const g = await gateway();
  assert.equal(migrate(g.db, { stamp: 1 }).signal, 'SIGKILL');
  recordAttempt(g, 'retry1');
  ordinaryAbort(g, 'retry1', 'old');
  assert.deepEqual(fs.readdirSync(path.join(g.root, 'payloads', 'retry1')), ['pending-switch.json']);
  recordAttempt(g, 'retry2');
  assert.ok(!fs.existsSync(path.join(g.root, 'payloads', 'retry1')), 'the next attempt takes the record over and removes what was left');
  assert.equal(swap.readPendingSwitches(g.root).length, 1);
});

// The same with nothing of 0073 stamped: the kept record is evidence for the
// deploy run again and does not let the old payload start, then or at a later cut.
const REFUSED = /a retry was refused after an earlier attempt advanced the database \(payloads\//;
test('factory, nothing stamped: a refusal restarts the unchanged payload that was running', async () => {
  const g = await factoryGateway();
  factoryAttempt(g, FIRST);
  assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
  const started = boot(g);
  assert.equal(started.started, true, started.log);
  const before = schema(g.db);
  const served = sha(fs.readFileSync(g.flowsPath));
  factoryAttempt(g, RETRY);
  const kept = pendingOf(g);

  ordinaryAbort(g, RETRY, SERVED, undefined, true);
  assert.deepEqual(schema(g.db), before);
  assert.equal(sha(fs.readFileSync(g.flowsPath)), served);
  assert.deepEqual(samples(g.db), g.data);
  assert.deepEqual(pendingOf(g), kept);
  assert.equal(swap.currentStamp(g.root), null);
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
  assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
  assertFactoryHeld(g, REFUSED, { head: '71' });
});
const LATER = { 'at the next boot': null, 'the next one cut before its first commit': {}, 'the next one cut after its first commit': { commit: 1 } };
for (const [label, later] of Object.entries(LATER)) {
  test(`(g) linked, nothing stamped: a refused retry, ${label}: held, the record kept; the deploy completes`, async () => {
    const g = await gateway();
    assert.equal(migrate(g.db, { stamp: 1 }).signal, 'SIGKILL');
    recordAttempt(g, 'retry1');
    const kept = pendingOf(g);
    ordinaryAbort(g, 'retry1', 'old');
    assert.deepEqual(pendingOf(g), kept, 'the record is kept as it was');
    if (later) recordAttempt(g, 'retry2');
    if (later && later.commit) assert.equal(migrate(g.db, later).signal, 'SIGKILL');
    for (const again of [false, true]) {
      const r = boot(g);
      assert.equal(r.started, false, r.log || `the init gate approved the start (${again ? 'second' : 'first'} boot)`);
      assert.match(r.log, REFUSED);
    }
    assert.equal(swap.currentStamp(g.root), 'old');
    assert.equal(swap.readPayloadState(g.root).state, 'held');
    finishAttempt(g, 'retry3');
    assert.deepEqual(pendingOf(g), []);
  });
  test(`factory, nothing stamped: a refused retry, ${label}: held, the record kept; the deploy completes`, async () => {
    const g = await factoryGateway();
    factoryAttempt(g, FIRST);
    assert.equal(migrate(g.db, { commit: 1 }).signal, 'SIGKILL');
    factoryAttempt(g, RETRY);
    const kept = pendingOf(g);
    ordinaryAbort(g, RETRY, SERVED);
    assert.deepEqual(pendingOf(g), kept, 'the record is kept as it was');
    if (later) factoryAttempt(g, RETRY2);
    if (later && later.commit) assert.equal(migrate(g.db, later).signal, 'SIGKILL');
    if (later && later.commit) assert.equal(schema(g.db).head, String(71 + later.commit), "the cut landed after live 0072's commit");
    assertFactoryHeld(g, REFUSED, { head: later && later.commit ? '72' : '71' });
    factoryRetryCompletes(g, '20261204T000000Z');
  });
}
// Without a capture deploy.sh removes the failed first payload
// (cleanup_failed_first_payload), which discards the stage the same way.
test('factory: no capture was made, 0073 stamped, a refused retry: still held', async () => {
  const g = await factoryGateway();
  fs.rmSync(marker(g));
  fs.rmSync(path.join(g.root, 'payloads', SERVED), { recursive: true });
  factoryAttempt(g, FIRST, { servedStamp: '' });
  assert.equal(migrate(g.db, { stamp: 3 }).signal, 'SIGKILL');
  assert.equal(boot(g).started, false);
  factoryAttempt(g, RETRY, { servedStamp: '' });
  swap.discardPayload(g.root, RETRY);
  assertFactoryHeld(g, CARRIED);
});

// Controls: a complete chain of records is not held by that rule.
test('(g) linked: an unstamped cut and two recorded retries: the chain is complete, starts unverified', async () => {
  const g = await gateway();
  assert.equal(migrate(g.db, { stamp: 1 }).signal, 'SIGKILL');
  recordAttempt(g, 'retry1');
  recordAttempt(g, 'retry2');
  const r = boot(g);
  assert.equal(r.started, true, r.log);
  assert.equal(swap.readPayloadState(g.root).state, 'unverified');
});

// (b) One checksum of the original record disagrees with the database.
const contradict = (g) => rewriteJson(compat(g), (c) => ({ ...c, schema_ledger: c.schema_ledger.replace(/(^|,)5:./, (m, p) => `${p}5:${m.endsWith('a') ? 'b' : 'a'}`) }));
const CONTRADICTED = new RegExp(`payloads/${SERVED}'s schema record contradicts the database at migration 5`);
for (const [label, make] of [
  ['a named retry that carries a stamped 0073', () => cutRetryAt73()],
  ['a first cut with nothing stamped', async () => { const g = await factoryGateway(); factoryAttempt(g, FIRST); assert.equal(migrate(g.db, { stamp: 1 }).signal, 'SIGKILL'); return g; }],
  ['a record at the live ledger with an unavailable hazard list', async () => { const g = await cutRetryAt73(); rewriteJson(payload(g, RETRY, 'pending-switch.json'), (r) => ({ ...r, boot_owned: null })); return g; }],
]) {
  test(`factory: the original record contradicts the database, ${label}: held, named`, async () => {
    const g = await make();
    contradict(g);
    assert.notEqual(JSON.parse(fs.readFileSync(compat(g), 'utf8')).schema_ledger, g.from.ledger);
    assertFactoryHeld(g, CONTRADICTED, { head: schema(g.db).head });
  });
}
test('factory: the original record exchanges two checksums of the database: a contradiction, not a renumber', async () => {
  const g = await cutRetryAt73();
  rewriteJson(compat(g), (c) => {
    const entries = new Map(c.schema_ledger.split(',').map((e) => e.split(':')));
    const [five, six] = [entries.get('5'), entries.get('6')];
    entries.set('5', six).set('6', five);
    return { ...c, schema_ledger: [...entries].map((e) => e.join(':')).join(',') };
  });
  assertFactoryHeld(g, CONTRADICTED);
});
test('factory: the original record contradicts the database and no attempt is recorded: starts', async () => {
  const g = await factoryGateway();
  contradict(g);
  assert.equal(boot(g).started, true);
  assert.equal(swap.readPayloadState(g.root), null);
});

// --- Held, then the ordinary deploy run again -------------------------------
// deploy.sh from its first line (scripts/lib/deploy-real-prefix.js), then its own
// run_schema_migration, switch, start check and commit of the payload. Real: the
// capture and record steps, reconciliation probe, migrate-cli, verify-head-cli,
// flipTo, and node-red.init's start decision, which the service stand-in runs on
// every start. Not run: the module, ChirpStack and npm steps between, Node-RED.
const { gateway: realGateway, runPrefix } = require('./lib/deploy-real-prefix');
const REAL_MARKER = 'fetch_required "Node-RED init script"';

function realFixture() {
  const real = realGateway({ layout: 'image' });
  fs.rmSync(real.gui, { recursive: true });
  fs.rmSync(path.join(real.srv, 'flows.json'));
  fs.rmSync(real.db);
  const gate = path.join(real.root, 'gate.log');
  const begin = INIT.indexOf('# payload switch repair begin');
  const end = INIT.indexOf('# payload switch repair end');
  const block = INIT.slice(begin, end).split('/srv/$PACKAGE_NAME').join(real.srv).split('/usr/lib/node-red/gui').join(real.gui);
  const q = JSON.stringify;
  fs.writeFileSync(path.join(real.gw, 'etc/init.d/node-red'), `#!/bin/sh
state=${q(path.join(real.root, 'node-red.state'))}
case "$1" in
  stop) echo 0 > "$state"; exit 0 ;;
  start|restart) ;;
  *) exit 0 ;;
esac
OSI_DB_PATH=${q(real.db)}
logger() { shift 2; echo "$*" >> ${q(gate)}; }
${block}
payload_switch_repair
if payload_schema_check && payload_hold_check; then
  echo "STARTS note=$([ -e ${q(path.join(real.srv, 'DEPLOY-HELD'))} ] && echo present || echo absent) state=$(sed -n 's/.*"state":"\\([a-z]*\\)".*/\\1/p' ${q(path.join(real.srv, 'payload-state.json'))})" >> ${q(gate)}
  echo 1 > "$state"
  case "$(cat ${q(path.join(real.root, 'start-outcome'))} 2>/dev/null)" in
    unverified) ;;
    failed) echo "node-red: Uncaught Exception: fixture" >> ${q(path.join(real.root, 'syslog'))} ;;
    *) echo "node-red: sync-init: schema init complete" >> ${q(path.join(real.root, 'syslog'))} ;;
  esac
else
  echo HELD >> ${q(gate)}
  echo 0 > "$state"
fi
exit 0
`, { mode: 0o755 });
  real.gate = () => (fs.existsSync(gate) ? fs.readFileSync(gate, 'utf8') : '');
  real.setOutcome = (outcome) => fs.writeFileSync(path.join(real.root, 'start-outcome'), outcome);
  real.setRunning = (on) => fs.writeFileSync(path.join(real.root, 'node-red.state'), on ? '1' : '0');
  return real;
}

// Prints ENDED only when deploy.sh's own health verdict block was left by its end.
function redeploy(g, env = {}) {
  const from = DEPLOY_SH.indexOf("if ! write_payload_compatibility \"$DEPLOY_STAMP\"; then\n    echo \"ERROR: could not record the payload's schema compatibility; refusing activation\"");
  const to = DEPLOY_SH.indexOf('# self-check verdict end', from);
  assert.ok(from !== -1 && to > from);
  return runPrefix(g.real, REAL_MARKER, `DISCARD_STAGE_ON_EXIT=0
install_deploy_exit_trap
stage_command_ledger_dependency
run_schema_migration || exit 1
activate_command_ledger_dependency || exit 1
${DEPLOY_SH.slice(from, to)}
echo "ENDED $PROBE_OK $DEPLOY_STAMP"`, { OSI_BASELINE_RUNNER: 'node-sqlite', ...env });
}

const heldNow = (g) => ({ state: fs.readFileSync(path.join(g.root, 'payload-state.json'), 'utf8'), note: fs.readFileSync(path.join(g.root, 'DEPLOY-HELD'), 'utf8') });

// The deploy run again succeeds: migrations, verify-head, switch, start, a health
// check that passed, commit. No other health outcome is a success.
function assertRedeployed(g, { rows = SAMPLES, before } = {}) {
  const hold = heldNow(g);
  assert.equal(JSON.parse(hold.state).state, 'held');
  const r = redeploy(g);
  assert.equal(r.status, 0, r.stdout + r.stderr);
  const ended = /^ENDED 0 (\S+)$/m.exec(r.stdout);
  assert.ok(ended, `the health check passed\n${r.stdout}${r.stderr}`);
  const stamp = ended[1];
  const receipts = ['OK: verify-head-cli confirmed', `OK: activated flows+GUI payloads/${stamp}`, 'OK: local health self-check PASSED', `OK: committing payload ${stamp}`, `ENDED 0 ${stamp}`].map((line) => r.stdout.indexOf(line));
  assert.ok(receipts.every((at, i) => at !== -1 && (i === 0 || at > receipts[i - 1])), `receipts in order: ${receipts}`);
  assert.match(r.stdout, /OK: verify-head-cli confirmed the post-migration ledger and schema fingerprints/);
  // The hold's note is there until the payload is committed: at the start the
  // switch has been made and its check is pending.
  assert.match(g.real.gate().trim().split('\n').at(-1), /^STARTS note=present state=unverified$/);
  assert.match(r.stdout, /OK: local health self-check PASSED/);
  assert.match(r.stdout, new RegExp(`OK: committing payload ${stamp}`));
  assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
  assert.equal(swap.readPayloadState(g.root).state, 'healthy');
  assert.equal(swap.readPayloadState(g.root).active, stamp);
  assert.equal(swap.readHealth(g.root, stamp).state, 'healthy');
  assert.equal(swap.currentStamp(g.root), stamp);
  assert.equal(swap.guiStamp(g.root, g.guiRoot), stamp);
  assert.equal(swap.verifyPair(g.root, stamp, g.guiRoot), true);
  assert.equal(sha(fs.readFileSync(path.join(g.root, 'flows.json'))), sha(fs.readFileSync(path.join(REPO, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'))), 'the release\'s flows are served');
  assert.deepEqual(schema(g.db), g.to);
  const verify = spawnSync(process.execPath, [path.join(REPO, 'scripts/verify-head-cli.js'), g.db, '--migrations-dir', MIGRATIONS], { encoding: 'utf8', env: { ...process.env, OSI_BASELINE_RUNNER: 'node-sqlite' } });
  assert.equal(verify.status, 0, verify.stdout + verify.stderr);
  assert.equal(hazardFingerprints(g.db), hazardFingerprints(path.join(REPO, 'database/farming.db')));
  for (const name of HAZARDS) {
    const body = (db) => fingerprintOf('trigger', sqlite(db, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='${name}'`));
    assert.equal(body(g.db), body(path.join(REPO, 'database/farming.db')), `${name}: live body`);
  }
  assert.deepEqual(samples(g.db, rows), before || g.data);
  assert.equal(sqlite(g.db, 'PRAGMA integrity_check'), 'ok');
  assert.equal(sqlite(g.db, 'PRAGMA foreign_key_check'), '');
  const again = boot(g);
  assert.equal(again.started, true, again.log);
  assert.deepEqual(swap.readPendingSwitches(g.root), []);
}

async function heldOnRealDeploy(make) {
  const real = realFixture();
  const g = await make(real);
  g.real = real;
  real.setRunning(false);
  return g;
}

test('real deploy: intact retry after a stamped factory cut without a capture: held, then redeploys', async () => {
  const g = await heldOnRealDeploy(async (real) => {
    const fixture = await factoryGateway({ real });
    fs.rmSync(fixture.guiRoot, { recursive: true });
    fs.rmSync(marker(fixture));
    fs.rmSync(path.join(fixture.root, 'payloads', SERVED), { recursive: true });
    assert.equal(swap.legacyCapturePreflight(fixture.root, fixture.flowsPath, fixture.guiRoot), null);

    factoryAttempt(fixture, FIRST, { servedStamp: '' });
    assert.equal(migrate(fixture.db, { stamp: 3 }).signal, 'SIGKILL');
    const live = schema(fixture.db);
    assert.equal(live.head, '73');

    stage(fixture.root, RETRY);
    deployRecordsAttempt(fixture, RETRY, '', { cutAfterRecord: true });
    assert.deepEqual(schema(fixture.db), live, 'the retry was cut before its first commit');
    assert.ok(fs.statSync(payload(fixture, RETRY, 'flows.json')).isFile(), 'the retry stage is intact');
    const records = swap.readPendingSwitches(fixture.root);
    assert.equal(records.length, 1);
    assert.equal(records[0].payload_stamp, RETRY);
    assert.equal(records[0].served_stamp, '');
    assert.equal(records[0].from_ledger, live.ledger);
    assert.equal(records[0].since_ledger, fixture.from.ledger);
    assert.deepEqual(records[0].refused, []);
    assert.deepEqual(records[0].boot_owned, fixture.owned);
    assertHazardsStamped(fixture);
    return fixture;
  });
  try {
    assertFactoryHeld(g, /migration 73's new body of trigger trg_dp_zone_env_outbox_a[iu] is stamped/);
    assertHazardsStamped(g);
    assertRedeployed(g);
  } finally { g.real.cleanup(); }
});

test('real deploy: the original record contradicts the database: held; the deploy run again activates and ends the hold', async () => {
  const g = await heldOnRealDeploy((real) => cutRetryAt73({ real }));
  try {
    contradict(g);
    assertFactoryHeld(g, CONTRADICTED);
    assertRedeployed(g);
  } finally { g.real.cleanup(); }
});

test('real deploy: linked, the record of an earlier attempt is gone: held; the deploy run again activates and ends the hold', async () => {
  const g = await heldOnRealDeploy((real) => cutRetryAt73({ real, layout: 'linked' }));
  try {
    ordinaryAbort(g, RETRY, SERVED, olderHelper());
    factoryAttempt(g, RETRY2);
    const r = boot(g);
    assert.equal(r.started, false, r.log || 'the init gate approved the start');
    assert.match(r.log, UNACCOUNTED);
    assert.equal(swap.currentStamp(g.root), SERVED);
    assertRedeployed(g);
  } finally { g.real.cleanup(); }
});

// A foreign lineage whose reconcile rewrites checksums: the original record names
// checksums the renumbered ledger no longer holds at any version.
test('real deploy: factory, a foreign lineage with rewritten checksums: held after the reconcile; the deploy run again activates and ends the hold', async () => {
  const rows = {
    users: 'SELECT id, username, user_uuid FROM users ORDER BY id',
    irrigation_zones: 'SELECT id, name, zone_uuid, gateway_device_eui FROM irrigation_zones ORDER BY id',
    devices: 'SELECT id, deveui, name, type_id, irrigation_zone_id FROM devices ORDER BY id',
    device_data: 'SELECT id, deveui, recorded_at, swt_wm1, swt_wm2, bat_v FROM device_data ORDER BY id',
  };
  const g = await heldOnRealDeploy(async (real) => {
    const { buildEarlierLineageGatewayDb } = require('./fixtures/earlier-lineage-gateway-db');
    const { runReconcile } = require('./reconcile-ledger-numbering');
    await buildEarlierLineageGatewayDb(real.db, { scratchDir: fs.mkdtempSync(path.join(scratch, 'lineage-')) });
    fs.writeFileSync(path.join(real.srv, 'flows.json'), JSON.stringify(INSTALLED_FLOWS));
    fs.mkdirSync(real.gui, { recursive: true });
    fs.writeFileSync(path.join(real.gui, 'index.html'), '<title>earlier line</title>\n');
    fs.copyFileSync(path.join(__dirname, 'deploy-payload-swap.js'), path.join(real.srv, '.payload-swap.js'));
    const it = { root: real.srv, guiRoot: real.gui, db: real.db, flowsPath: path.join(real.srv, 'flows.json'), from: schema(real.db), to: target(), stock: INSTALLED_FLOWS };
    swap.captureExisting(it.root, SERVED, it.flowsPath, it.guiRoot);
    swap.writeCompatibility(it.root, SERVED, it.from.head, it.from.ledger);
    it.before = samples(it.db, rows);
    for (const [name, found] of Object.entries(it.before)) assert.ok(found.length > 0, `${name}: the lineage fixture has rows`);
    it.data = samples(it.db);
    const res = await runReconcile({ dbPath: it.db, migrationsDir: MIGRATIONS, backupDir: path.join(scratch, 'lineage-backups'), apply: true, writersStopped: true, log: () => {} });
    assert.equal(res.applied, true);
    const now = schema(it.db);
    const live = new Set(now.ledger.split(',').map((e) => e.split(':')[1]));
    assert.ok(it.from.ledger.split(',').some((e) => !live.has(e.split(':')[1])), 'the reconcile rewrote a checksum');
    factoryAttempt(it, FIRST);
    it.heldHead = now.head;
    return it;
  });
  try {
    assertFactoryHeld(g, new RegExp(`payloads/${SERVED}'s schema record contradicts the database at migration \\d+`), { head: g.heldHead });
    assertRedeployed(g, { rows, before: g.before });
  } finally { g.real.cleanup(); }
});

// A refusal at the migration step: the hold, the capture, the records and the
// database stay; once the cause is gone the ordinary deploy completes.
for (const layout of ['factory', 'linked']) {
  test(`real deploy: ${layout}, the deploy run again is refused by a schema drift: hold and evidence stay; then it completes`, async () => {
    const g = await heldOnRealDeploy((real) => cutRetryAt73({ real, layout }));
    try {
      const first = boot(g);
      assert.equal(first.started, false, first.log || 'the init gate approved the start');
      const index = sqlite(g.db, "SELECT sql FROM sqlite_master WHERE name='idx_device_data_deveui_recorded_at'");
      sqlite(g.db, 'DROP INDEX idx_device_data_deveui_recorded_at');
      const before = { ...heldNow(g), ledger: schema(g.db), compat: fs.readFileSync(compat(g), 'utf8'), marker: fs.readFileSync(marker(g), 'utf8'), flows: sha(fs.readFileSync(g.flowsPath)), current: swap.currentStamp(g.root) };
      const [record] = swap.readPendingSwitches(g.root);
      const r = redeploy(g);
      assert.notEqual(r.status, 0, r.stdout + r.stderr);
      assert.doesNotMatch(r.stdout, /^ENDED|activated flows\+GUI/m);
      assert.match(r.stdout + r.stderr, /schema drift detected before applying migrations/);
      assert.deepEqual({ ...heldNow(g), ledger: schema(g.db), compat: fs.readFileSync(compat(g), 'utf8'), marker: fs.readFileSync(marker(g), 'utf8'), flows: sha(fs.readFileSync(g.flowsPath)), current: swap.currentStamp(g.root) }, before, 'the hold and the evidence stay');
      assert.deepEqual(samples(g.db), g.data);
      const kept = swap.readPendingSwitches(g.root);
      assert.equal(kept.length, 1, 'an attempt\'s record is left');
      assert.deepEqual([kept[0].boot_owned, kept[0].since_ledger, kept[0].from_ledger, kept[0].served_stamp], [record.boot_owned, record.since_ledger, record.from_ledger, record.served_stamp]);
      assert.equal(boot(g).started, false, 'held at the next boot');
      sqlite(g.db, index);
      assertRedeployed(g);
    } finally { g.real.cleanup(); }
  });
}

// Neither health outcome below earns a success. The switch ended the "held" state
// after verify-head; an unverified start removes the note as well (known limit,
// references/repair.md), a failed one is held again by deploy.sh.
for (const outcome of ['unverified', 'failed']) {
  test(`real deploy: the deploy run again ends with a health check that is ${outcome}: no success`, async () => {
    const g = await heldOnRealDeploy((real) => cutRetryAt73({ real }));
    try {
      contradict(g);
      assertFactoryHeld(g, CONTRADICTED);
      g.real.setOutcome(outcome);
      const r = redeploy(g, { NODE_RED_INIT_TIMEOUT: '2', NODE_RED_HEALTH_TIMEOUT: '2' });
      assert.doesNotMatch(r.stdout, /^ENDED 0|committing payload|self-check PASSED/m);
      assert.deepEqual(schema(g.db), g.to);
      assert.deepEqual(samples(g.db), g.data);
      const state = swap.readPayloadState(g.root);
      const stamp = swap.currentStamp(g.root);
      assert.ok(stamp && stamp !== SERVED);
      if (outcome === 'unverified') {
        assert.match(r.stdout, /^ENDED unverified /m);
        assert.deepEqual([state.state, state.active, swap.readHealth(g.root, stamp).state], ['unverified', stamp, 'activated']);
        assert.ok(!fs.existsSync(path.join(g.root, 'DEPLOY-HELD')), 'known limit: the note is gone');
        assert.ok(fs.existsSync(marker(g)), 'the capture marker is kept until a check passes');
      } else {
        assert.notEqual(r.status, 0);
        assert.doesNotMatch(r.stdout, /^ENDED/m);
        assert.deepEqual([state.state, state.writer, swap.readHealth(g.root, stamp).state], ['held', 'deploy.sh', 'failed']);
        assert.ok(fs.existsSync(path.join(g.root, 'DEPLOY-HELD')));
        assert.equal(boot(g).started, false, 'held at the next boot');
      }
    } finally { g.real.cleanup(); }
  });
}

// deploy.sh's own block, with the real swap helper and sqlite3.
function captureCompatibilityBlock(g) {
  const fn = (name) => new RegExp(`^${name}\\(\\) \\{\\n[\\s\\S]*?^\\}\\n`, 'm').exec(DEPLOY_SH)[0];
  const begin = DEPLOY_SH.indexOf('# legacy capture compatibility begin');
  const end = DEPLOY_SH.indexOf('# legacy capture compatibility end');
  assert.ok(begin !== -1 && end > begin);
  return spawnSync('sh', ['-eu', '-c', `${['swap_call', 'schema_compatibility_metadata', 'write_payload_compatibility'].map(fn).join('\n')}\n${DEPLOY_SH.slice(begin, end)}\necho BLOCK_DONE`], {
    encoding: 'utf8',
    env: { ...process.env, SWAP_ROOT: g.root, SWAP_JS: path.join(__dirname, 'deploy-payload-swap.js'), DB_PATH: g.db, PREV_STAMP: SERVED, PREV_LEGACY_STAMP: SERVED, PREV_CAPTURED: '0' },
  });
}

for (const [label, spoil] of [['absent', (g) => fs.rmSync(compat(g))], ['unreadable', (g) => fs.writeFileSync(compat(g), '{')]]) {
  test(`factory: held, original compatibility ${label}, the deploy run again refuses: the record stays, nothing is derived from the live ledger`, async () => {
    const g = await cutRetryAt73();
    spoil(g);
    const compatBefore = fs.existsSync(compat(g)) ? fs.readFileSync(compat(g), 'utf8') : null;
    assert.equal(swap.readPendingSwitches(g.root)[0].from_ledger, schema(g.db).ledger, 'the retry starts at the live ledger');
    assertFactoryHeld(g, MISSING_EVIDENCE);
    const kept = pendingOf(g);
    const run = captureCompatibilityBlock(g);
    assert.notEqual(run.status, 0, run.stdout + run.stderr);
    assert.doesNotMatch(run.stdout, /BLOCK_DONE/);
    assert.match(run.stderr, /a migration attempt is recorded; refusing before anything is changed/);
    assert.match(run.stderr, /Keep that record and the capture as they are/);
    assert.doesNotMatch(run.stderr, /remove that pending-switch|database is untouched/);
    assert.deepEqual(pendingOf(g), kept);
    assert.equal(fs.existsSync(compat(g)) ? fs.readFileSync(compat(g), 'utf8') : null, compatBefore);
    assert.equal(boot(g).started, false, 'still held');
    assert.deepEqual(samples(g.db), g.data);
    // Once the original record is back (established by the owner), it completes.
    fs.rmSync(compat(g), { force: true });
    swap.writeCompatibility(g.root, SERVED, g.from.head, g.from.ledger);
    const again = captureCompatibilityBlock(g);
    assert.equal(again.status, 0, again.stderr);
    factoryRetryCompletes(g, RETRY2);
  });
}
