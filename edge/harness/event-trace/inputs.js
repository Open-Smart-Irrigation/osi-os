'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { createHmac } = require('node:crypto');
const { DatabaseSync } = require('node:sqlite');
const { setTimeout: sleep } = require('node:timers/promises');
const { SHARED_ENV } = require('../lib/backend');

const ROOT = path.resolve(__dirname, '../../..');
// The oracle commit is the one edge/reference.pin names. Evidence recorded
// before the 306d0b9a merge was measured on 7f6fd15b9257faf396e1a50ef006e90b20a284d3.
const PIN = fs.readFileSync(path.join(ROOT, 'edge/reference.pin'), 'utf8').trim();
assert.match(PIN, /^[0-9a-f]{40}$/, 'edge/reference.pin must hold one full commit id');
const PAYLOAD = 'conf/full_raspberrypi_bcm27xx_bcm2712/files';
const FLOWS = PAYLOAD + '/usr/share/flows.json';
const FIXTURE = path.join(__dirname, 'fixture.sql');
const IDENTITY_SCRIPT = PAYLOAD + '/usr/libexec/osi-identityd.sh';

const git = (...args) => execFileSync('git', args, { cwd: ROOT, encoding: 'utf8' }).trim();
const write = (file, value) => fs.writeFileSync(file, JSON.stringify(value, null, 2) + '\n');
const shellQuote = value => "'" + value.replaceAll("'", "'\\''") + "'";

function verifyOracleInputs() {
  // The image smoke runtime loads flows, settings, and usr/share/node-red.
  // It does not start identityd. Check the exact shipped script on each side.
  const difference = git('diff', '--name-status', PIN, '--', IDENTITY_SCRIPT);
  if (difference) {
    assert.equal(difference, 'M\t' + IDENTITY_SCRIPT);
    assert.equal(git('ls-tree', PIN, '--', IDENTITY_SCRIPT),
      '100755 blob 11575964a97a507711f65b4e1b723067832f5ee7\t' + IDENTITY_SCRIPT);
    assert.equal(git('ls-tree', 'HEAD', '--', IDENTITY_SCRIPT),
      '100755 blob 1236b039eb1e7707f12d68dde55583af49e97fe5\t' + IDENTITY_SCRIPT);
    git('diff', '--exit-code', 'HEAD', '--', IDENTITY_SCRIPT);
  }
  git('diff', '--exit-code', PIN, '--', PAYLOAD, 'database', 'scripts/build-seed-db.js',
    'scripts/fixtures/release-smoke', '.github/workflows/release-smoke.yml',
    'feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js', ':(exclude)' + IDENTITY_SCRIPT);
}

function prepare(out, oracleNode, { nativeTimerProbe = false } = {}) {
  verifyOracleInputs();
  const fixtureDb = path.join(out, 'fixture.db');
  execFileSync(process.execPath, ['scripts/build-seed-db.js', '--out', fixtureDb], { cwd: ROOT });
  const db = new DatabaseSync(fixtureDb);
  try { db.exec('PRAGMA foreign_keys=ON; BEGIN; ' + fs.readFileSync(FIXTURE, 'utf8') + ' COMMIT;'); }
  finally { db.close(); }
  const oracleWrapper = path.join(out, 'oracle-node');
  const preload = path.join(__dirname, 'oracle-preload.js');
  const timerProbe = nativeTimerProbe ? ' --expose-internals' : '';
  fs.writeFileSync(oracleWrapper, `#!/bin/sh\nexec ${shellQuote(oracleNode)}${timerProbe} --require ${shellQuote(preload)} "$@"\n`, { mode: 0o700 });
  return { fixtureDb, oracleWrapper };
}

function authorization({ userId = 110, username = 'trace-operator' } = {}) {
  const payload = Buffer.from(JSON.stringify({
    userId, username, iat: 1700000000000, exp: 4102444800000,
  })).toString('base64url');
  const signature = createHmac('sha256', SHARED_ENV.AUTH_TOKEN_SECRET).update(payload).digest('base64url');
  return 'Bearer ' + payload + '.' + signature;
}

async function until(label, predicate, timeout = 5000) {
  const deadline = performance.now() + timeout;
  do {
    if (predicate()) return;
    await sleep(10);
  } while (performance.now() < deadline);
  throw new Error('timed out waiting for ' + label);
}

module.exports = { ROOT, PIN, FLOWS, FIXTURE, git, write, prepare, verifyOracleInputs, authorization, until };
