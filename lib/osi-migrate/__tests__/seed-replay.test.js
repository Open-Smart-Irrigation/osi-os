'use strict';
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs'); const os = require('node:os'); const path = require('node:path');
const crypto = require('node:crypto');
const { spawnSync } = require('node:child_process');
const { createTestScratch } = require('../../../scripts/helpers/test-owned-scratch');
const { cliRunner } = require('../runner-iface');
const { bootstrapFresh } = require('../index');
const { computeFingerprints } = require('../fingerprints');

const REPO = path.resolve(__dirname, '../../..');
const scratch = createTestScratch('osimig-cli-');

test('empty DB + replay(migrations) fingerprints == empty DB + seed-blank.sql', async () => {
  const replayDb = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'osimig-rep-')), 'r.db');
  await bootstrapFresh(cliRunner(replayDb), {
    migrationsDir: path.join(REPO, 'database/migrations/ordered'), appVersion: 'test',
  });
  const seedDb = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'osimig-seed-')), 's.db');
  const seedR = cliRunner(seedDb);
  await seedR.exec(fs.readFileSync(path.join(REPO, 'database/seed-blank.sql'), 'utf8'));

  const repFps = await computeFingerprints(cliRunner(replayDb));
  const seedFps = await computeFingerprints(seedR);
  // schema_migrations / fingerprints tables exist only on the replay side; compare app tables/triggers.
  const appOnly = (xs) => xs.filter((x) => !['schema_migrations', 'schema_object_fingerprints'].includes(x.object_name));
  assert.deepEqual(appOnly(repFps), appOnly(seedFps));
});

// Runs an unmodified copy of the CLI against a one-table corpus, so each exit
// status is reached without touching the real migrations or seed.
for (const [status, seedSql, output] of [
  [0, 'CREATE TABLE t (id INTEGER);', /verify-seed-replay: OK/],
  [1, 'CREATE TABLE t (id TEXT);', /FAIL: replay\(migrations\) != seed-blank\.sql/],
  [2, 'NOT VALID SQL;', /syntax error/],
]) {
  test(`verify-seed-replay.js exit ${status} removes only its own temp root`, () => {
    const repo = scratch();
    for (const file of ['scripts/verify-seed-replay.js', 'lib/osi-migrate']) {
      fs.cpSync(path.join(REPO, file), path.join(repo, file), { recursive: true });
    }
    const migrations = path.join(repo, 'database/migrations/ordered');
    fs.mkdirSync(migrations, { recursive: true });
    const sql = '-- risk: additive\nCREATE TABLE t (id INTEGER);\n';
    fs.writeFileSync(path.join(migrations, '0001__t.sql'), sql);
    fs.writeFileSync(path.join(migrations, 'CHECKSUMS.json'),
      JSON.stringify({ '0001__t.sql': crypto.createHash('sha256').update(sql).digest('hex') }));
    fs.writeFileSync(path.join(repo, 'database/seed-blank.sql'), seedSql);

    const tmp = scratch();
    const foreign = path.join(tmp, 'seedreplay-foreign');
    fs.mkdirSync(foreign);
    fs.writeFileSync(path.join(foreign, 'keep'), 'keep');

    // Preloaded, so its exit listener runs before the CLI's cleanup.
    const trace = path.join(repo, 'trace.json');
    const preload = path.join(repo, 'trace.js');
    fs.writeFileSync(preload, `
      const fs = require('node:fs');
      const mkdtempSync = fs.mkdtempSync;
      const made = [];
      fs.mkdtempSync = (...args) => { const root = mkdtempSync(...args); made.push(root); return root; };
      process.on('exit', () => fs.writeFileSync(${JSON.stringify(trace)},
        JSON.stringify(made.map((root) => ({ root, files: fs.readdirSync(root) })))));
    `);
    const run = spawnSync(process.execPath, ['-r', preload, path.join(repo, 'scripts/verify-seed-replay.js')],
      { encoding: 'utf8', env: { ...process.env, TMPDIR: tmp }, timeout: 60_000 });

    assert.equal(run.status, status, run.stderr);
    assert.match(run.stdout + run.stderr, output);
    const made = JSON.parse(fs.readFileSync(trace, 'utf8'));
    assert.equal(made.length, 1);
    assert.equal(path.dirname(made[0].root), tmp);
    assert.ok(path.basename(made[0].root).startsWith('seedreplay-'));
    assert.ok(made[0].files.includes('r.db'), `replay DB not created in ${made[0].root}`);
    assert.deepEqual(fs.readdirSync(tmp), ['seedreplay-foreign']);
    assert.equal(fs.readFileSync(path.join(foreign, 'keep'), 'utf8'), 'keep');
  });
}
