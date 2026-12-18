#!/usr/bin/env node
'use strict';
// The HTTP gate in the shipped settings.js (httpNodeMiddleware). Two checks:
//
// - Account state: on a route that asks for a bearer token, a signed token must
//   be unexpired and name an enabled account, else 401 Unauthorized. The
//   signature is verified before anything is read from the database. A failed
//   read answers 503 account_check_unavailable.
// - Sign-in step: a token carrying the claim mustChangePassword reaches only
//   GET /api/me and POST /auth/login; every other HTTP-in route answers 403
//   password_change_required.
//
// POST /auth/login, POST /auth/register, GET /api/system/features and OPTIONS
// read no account. A token that does not verify is left to the route.
//
// The release smoke (scripts/fixtures/release-smoke/cases.js,
// sign-in-step-gate) runs the same gate through Node-RED 3.1.15 and 4.0.9 with
// the real osi-db-helper.
//
// Run: node --test scripts/test-sign-in-step-gate.js
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const Module = require('node:module');
const path = require('node:path');
const test = require('node:test');
const { DatabaseSync } = require('node:sqlite');

const ROOT = path.resolve(__dirname, '..');
const SETTINGS_PATH = path.join(ROOT, 'feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js');
const MODULES = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const LOCAL = require(path.join(MODULES, 'osi-local-password-reset'));
const SCOPE = require(path.join(MODULES, 'osi-scope-helper'));
const SEED = fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8');

const SECRET = 'test-signing-value-not-real';
const SECRET_FILES = ['/data/db/osi_auth_token_secret', '/var/lib/node-red/.node-red/osi_auth_token_secret'];
const SECRET_VARS = ['AUTH_TOKEN_SECRET', 'JWT_SECRET', 'OSI_SCOPED_ACCESS'];

// The gate reads the account through the gateway's osi-db-helper. This host has
// no gateway path, so that one request resolves to a stand-in which runs the
// gate's own SQL on the shipped seed schema.
const DB_HELPER = '/srv/node-red/node_modules/osi-db-helper';
let store = null;
const realLoad = Module._load;
Module._load = function load(request, ...rest) {
  if (request !== DB_HELPER) return realLoad.call(this, request, ...rest);
  if (!store.helper) throw new Error('osi-db-helper is not installed');
  return store.helper;
};
test.after(() => { Module._load = realLoad; });

// Account 1 is enabled, account 2 is disabled, account 99 does not exist.
function accounts() {
  const db = new DatabaseSync(':memory:');
  db.exec(SEED);
  const add = db.prepare('INSERT INTO users(id,username,password_hash,created_at,user_uuid) VALUES(?,?,?,?,?)');
  add.run(1, 'first-owner', 'synthetic', '2026-01-01', '00000000-0000-4000-8000-000000000001');
  add.run(2, 'grower', 'synthetic', '2026-01-01', '00000000-0000-4000-8000-000000000002');
  const setDisabled = (id, value) => db.prepare('UPDATE users SET disabled_at=? WHERE id=?').run(value, id);
  setDisabled(2, '2026-01-02T00:00:00.000Z');
  const state = { db, setDisabled, statements: [], files: [], closed: 0, fail: null };
  state.helper = {
    Database: class {
      constructor(file) { state.files.push(file); }
      async get(sql, params) {
        state.statements.push([sql, params]);
        const failure = state.fail && state.fail(sql);
        if (failure) throw new Error(failure);
        return db.prepare(sql).get(...params);
      }
      close() { state.closed += 1; }
    },
  };
  return state;
}

let savedEnv;
test.beforeEach(() => {
  store = accounts();
  savedEnv = SECRET_VARS.map((name) => [name, process.env[name]]);
  for (const name of SECRET_VARS) delete process.env[name];
  process.env.AUTH_TOKEN_SECRET = SECRET;
});
test.afterEach(() => {
  for (const [name, value] of savedEnv) {
    if (value === undefined) delete process.env[name];
    else process.env[name] = value;
  }
});

function loadSettings() {
  // settings.js reports its gateway-only start-up check on this host; keep
  // that one known line out of the test output.
  const original = console.error;
  console.error = (line, ...rest) => {
    if (!/^\[osi-(db-startup|sign-in)\]/.test(String(line))) original(line, ...rest);
  };
  try {
    delete require.cache[SETTINGS_PATH];
    return require(SETTINGS_PATH);
  } finally {
    console.error = original;
  }
}
const loadGate = () => loadSettings().httpNodeMiddleware;

function b64url(value) {
  return Buffer.from(value).toString('base64url');
}

function sign(body, secret = SECRET) {
  return body + '.' + crypto.createHmac('sha256', secret).update(body).digest('base64url');
}

const token = (payload, secret) => sign(b64url(JSON.stringify(payload)), secret);

const NOW = Date.now();
const claims = (userId, extra) => ({ userId, username: 'any', iat: NOW, exp: NOW + 3600000, ...extra });
const STEP = { [LOCAL.TOKEN_CLAIM]: true };
const ORDINARY = token(claims(1));
const DISABLED = token(claims(2));
const MISSING = token(claims(99));
const PENDING = token(claims(1, STEP));
const PENDING_DISABLED = token(claims(2, STEP));
const bearer = (value) => 'Bearer ' + value;

// Resolves when the gate either passes the request on or answers it.
function call(gate, { method = 'GET', path: reqPath = '/api/devices', authorization } = {}) {
  return new Promise((resolve) => {
    const out = { nexted: 0, status: null, body: null };
    const res = {
      status(code) { out.status = code; return this; },
      json(body) { out.body = body; resolve(out); return this; },
    };
    const headers = authorization === undefined ? {} : { authorization };
    gate({ method, path: reqPath, headers }, res, () => { out.nexted += 1; resolve(out); });
  });
}

const PASSED = { nexted: 1, status: null, body: null };
const REFUSED = {
  nexted: 0, status: 403,
  body: { code: 'password_change_required', message: 'Set a new password to continue.' },
};
const UNAUTHORIZED = { nexted: 0, status: 401, body: { message: 'Unauthorized' } };
const UNAVAILABLE = {
  nexted: 0, status: 503,
  body: { code: 'account_check_unavailable', message: 'The account could not be checked. Try again.' },
};

async function expect(gate, request, outcome) {
  assert.deepEqual(await call(gate, request), outcome, JSON.stringify(request));
}

test('settings.js installs the gate as httpNodeMiddleware and uses the module claim name', () => {
  const settings = loadSettings();
  assert.equal(typeof settings.httpNodeMiddleware, 'function');
  assert.equal(LOCAL.TOKEN_CLAIM, 'mustChangePassword');
  // The other settings this repo pins stay as they were.
  assert.equal(settings.httpAdminRoot, false);
  assert.equal(settings.httpStaticRoot, '/gui');
  // The fixture signs the way the route verifiers expect.
  assert.equal(SCOPE.verifyBearer(bearer(ORDINARY), { configuredSecret: SECRET }).userId, 1);
});

test('an active account\'s step token is refused on protected routes', async () => {
  const gate = loadGate();
  for (const [method, reqPath] of [
    ['GET', '/api/devices'], ['POST', '/api/valve/A840410000000001'], ['PUT', '/api/irrigation-zones/1'],
    ['DELETE', '/api/devices/A840410000000001'], ['GET', '/api/users'], ['POST', '/api/me'],
    ['GET', '/auth/login'], ['POST', '/api/account-link'], ['GET', '/api/me/extra'],
  ]) {
    await expect(gate, { method, path: reqPath, authorization: bearer(PENDING) }, REFUSED);
  }
});

test('an active account\'s step token still reaches GET /api/me and POST /auth/login', async () => {
  const gate = loadGate();
  for (const [method, reqPath] of [['GET', '/api/me'], ['GET', '/api/me/'], ['get', '/api/me'], ['POST', '/auth/login']]) {
    await expect(gate, { method, path: reqPath, authorization: bearer(PENDING) }, PASSED);
  }
});

test('a token that does not verify keeps the step rule, otherwise goes to the route, and reads nothing', async () => {
  const gate = loadGate();
  const body = DISABLED.split('.')[0];
  for (const authorization of [
    bearer(token(claims(2), 'another-value')), bearer(body), bearer(body + '.'), bearer(body + '.wrong'),
    bearer(DISABLED + 'x'), 'Bearer not-base64-json.sig', 'Bearer .sig', 'Bearer ',
  ]) {
    await expect(gate, { authorization }, PASSED);
  }
  await expect(gate, { authorization: bearer(token(claims(1, STEP), 'another-value')) }, REFUSED);
  await expect(gate, { authorization: bearer(b64url(JSON.stringify(claims(1, STEP)))) }, REFUSED);
  assert.deepEqual(store.statements, []);
});

test('a request without a bearer token reads neither a secret nor an account', async (t) => {
  const gate = loadGate();
  delete process.env.AUTH_TOKEN_SECRET;
  const read = t.mock.method(fs, 'readFileSync');
  for (const authorization of [undefined, '', 'Basic abc', 'bearer ' + DISABLED]) {
    await expect(gate, { authorization }, PASSED);
  }
  // A request object without headers never throws.
  let nexted = 0;
  gate({ method: 'GET', path: '/api/devices' }, {}, () => { nexted += 1; });
  assert.equal(nexted, 1);
  assert.equal(read.mock.callCount(), 0);
  assert.deepEqual(store.statements, []);
});

test('a signed, expired token is refused on protected routes without an account read', async () => {
  const gate = loadGate();
  const expired = token(claims(1, { exp: NOW - 1000 }));
  const expiredStep = token(claims(1, { exp: NOW - 1000, ...STEP }));
  // Disable All Schedules reads exp as seconds and would accept these.
  await expect(gate, { method: 'POST', path: '/api/irrigation-zones/schedules/disable-all', authorization: bearer(expired) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(expired) }, UNAUTHORIZED);
  await expect(gate, { path: '/api/me', authorization: bearer(expiredStep) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(expiredStep) }, UNAUTHORIZED);
  assert.deepEqual(store.statements, []);
  // The routes treat a token without exp as not expiring, so it is still checked.
  await expect(gate, { authorization: bearer(token({ userId: 1, username: 'any' })) }, PASSED);
  await expect(gate, { authorization: bearer(token({ userId: 2, username: 'any' })) }, UNAUTHORIZED);
});

test('a signed token needs a positive integer userId and no username', async () => {
  const gate = loadGate();
  for (const userId of [undefined, null, 0, -1, 1.5, 'abc', 2 ** 53]) {
    await expect(gate, { authorization: bearer(token(claims(userId))) }, UNAUTHORIZED);
  }
  await expect(gate, { authorization: bearer(sign(b64url('5'))) }, UNAUTHORIZED);
  assert.deepEqual(store.statements, []);
  // The watermark routes ask for userId only.
  await expect(gate, { authorization: bearer(token({ userId: 1, exp: NOW + 60000 })) }, PASSED);
  await expect(gate, { authorization: bearer(token({ userId: 2, exp: NOW + 60000 })) }, UNAUTHORIZED);
});

for (const mode of ['1', '0']) {
  test(`a disabled or missing account is refused on protected routes (OSI_SCOPED_ACCESS=${mode})`, async () => {
    process.env.OSI_SCOPED_ACCESS = mode;
    const gate = loadGate();
    for (const [method, reqPath] of [
      ['GET', '/api/devices'], ['GET', '/api/me'], ['POST', '/api/valve/A840410000000001'],
      ['GET', '/download-sensordata'], ['PUT', '/api/users/x/disabled'], ['GET', '/auth/login'],
      ['HEAD', '/api/system/features'], ['GET', '/api/system/features/'],
    ]) {
      // Extra spaces and segments are accepted by some route verifiers.
      for (const authorization of [
        bearer(DISABLED), 'Bearer   ' + DISABLED + '  ', bearer(DISABLED + '.extra'), bearer(MISSING),
        // Refused before the step rule, on the step routes too.
        bearer(PENDING_DISABLED),
      ]) {
        await expect(gate, { method, path: reqPath, authorization }, UNAUTHORIZED);
      }
    }
    assert.ok(store.files.every((file) => file === '/data/db/farming.db'));
    assert.equal(store.closed, store.files.length);
  });
}

test('the gate reads disabled_at only, on every request: disable and enable take effect at once', async () => {
  const gate = loadGate();
  const request = { authorization: bearer(ORDINARY) };
  await expect(gate, request, PASSED);
  store.setDisabled(1, '2026-01-03T00:00:00.000Z');
  await expect(gate, request, UNAUTHORIZED);
  store.setDisabled(1, null);
  // The same token works again: this is not revocation.
  await expect(gate, request, PASSED);
  const read = ['SELECT disabled_at FROM users WHERE id = ?', [1]];
  assert.deepEqual(store.statements, [read, read, read]);
});

test('public routes read no account and keep the step rule', async () => {
  const gate = loadGate();
  for (const [method, reqPath] of [
    ['POST', '/auth/login'], ['POST', '/auth/login/'], ['POST', '/auth/register'], ['GET', '/api/system/features'],
  ]) {
    await expect(gate, { method, path: reqPath, authorization: bearer(DISABLED) }, PASSED);
  }
  await expect(gate, { method: 'POST', path: '/auth/login', authorization: bearer(PENDING_DISABLED) }, PASSED);
  await expect(gate, { method: 'POST', path: '/auth/register', authorization: bearer(PENDING) }, REFUSED);
  await expect(gate, { path: '/api/system/features', authorization: bearer(PENDING) }, REFUSED);
  assert.deepEqual(store.statements, []);
});

for (const mode of ['1', '0']) {
  test(`OPTIONS passes and reads nothing (OSI_SCOPED_ACCESS=${mode})`, async () => {
    process.env.OSI_SCOPED_ACCESS = mode;
    const gate = loadGate();
    for (const value of [DISABLED, MISSING, PENDING, PENDING_DISABLED]) {
      await expect(gate, { method: 'OPTIONS', authorization: bearer(value) }, PASSED);
    }
    assert.deepEqual(store.statements, []);
  });
}

test('a users table from before migration 0044: an account is enabled, a missing one is refused', async () => {
  store.db.exec('DROP TABLE users; CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT)');
  store.db.exec("INSERT INTO users VALUES (1,'first-owner')");
  const gate = loadGate();
  await expect(gate, { authorization: bearer(ORDINARY) }, PASSED);
  assert.deepEqual(store.statements, [
    ['SELECT disabled_at FROM users WHERE id = ?', [1]],
    ['SELECT 1 AS present FROM users WHERE id = ?', [1]],
  ]);
  await expect(gate, { authorization: bearer(MISSING) }, UNAUTHORIZED);
});

test('a failed account read refuses the request and logs why, without the token', async (t) => {
  const gate = loadGate();
  const logged = t.mock.method(console, 'error', () => {});
  const failures = [
    [() => { store.fail = () => 'SQLITE_BUSY: database is locked'; }, /database is locked/],
    [() => { store.fail = () => 'SQLITE_ERROR: no such column: id'; }, /no such column: id/],
    [() => {
      store.fail = (sql) => (sql.includes('disabled_at')
        ? 'SQLITE_ERROR: no such column: disabled_at' : 'SQLITE_IOERR: disk I/O error');
    }, /disk I\/O error/],
    [() => { store.helper = null; }, /osi-db-helper is not installed/],
  ];
  for (const [index, [breakIt, reason]] of failures.entries()) {
    breakIt();
    await expect(gate, { authorization: bearer(ORDINARY) }, UNAVAILABLE);
    assert.equal(logged.mock.callCount(), index + 1, 'one log line per refusal');
    const line = logged.mock.calls[index].arguments.join(' ');
    assert.match(line, /^\[osi-sign-in\] ERROR account check failed: /);
    assert.match(line, reason);
    assert.ok(!line.includes(SECRET) && !line.includes(ORDINARY.split('.')[1]));
  }
});

// Stands in for the two secret files: a string is the content, an Error is thrown.
function secretFiles(t, contents) {
  const realRead = fs.readFileSync;
  const reads = [];
  t.mock.method(fs, 'readFileSync', (file, ...rest) => {
    const index = SECRET_FILES.indexOf(file);
    if (index < 0) return realRead.call(fs, file, ...rest);
    reads.push(index);
    const value = contents[index];
    if (value instanceof Error) throw value;
    if (value === undefined) throw Object.assign(new Error('ENOENT'), { code: 'ENOENT' });
    return value;
  });
  return reads;
}
const unreadable = () => Object.assign(new Error('EACCES: permission denied'), { code: 'EACCES' });
// A token is checked against the account exactly when its signature verifies.
const checks = (gate, secret) => expect(gate, { authorization: bearer(token(claims(2), secret)) }, UNAUTHORIZED);
const leaves = (gate, secret) => expect(gate, { authorization: bearer(token(claims(2), secret)) }, PASSED);

test('the signing secret has the routes\' precedence: AUTH_TOKEN_SECRET, JWT_SECRET, then the files', async (t) => {
  const gate = loadGate();
  const contents = ['first-file\n', 'second-file\n'];
  const reads = secretFiles(t, contents);
  const writes = t.mock.method(fs, 'writeFileSync', () => { throw new Error('the gate must not write'); });
  process.env.AUTH_TOKEN_SECRET = '  from-auth  ';
  process.env.JWT_SECRET = 'from-jwt';
  await checks(gate, 'from-auth');
  await leaves(gate, 'from-jwt');
  delete process.env.AUTH_TOKEN_SECRET;
  await checks(gate, 'from-jwt');
  assert.deepEqual(reads, [], 'a configured value reads no file');
  delete process.env.JWT_SECRET;
  await checks(gate, 'first-file');
  await leaves(gate, 'second-file');
  contents[0] = ' \n';
  await checks(gate, 'second-file');
  contents[0] = undefined;
  await checks(gate, 'second-file');
  assert.equal(writes.mock.callCount(), 0);
});

test('no secret yet: the request goes to the route and nothing is written', async (t) => {
  const gate = loadGate();
  delete process.env.AUTH_TOKEN_SECRET;
  secretFiles(t, []);
  const writes = t.mock.method(fs, 'writeFileSync', () => { throw new Error('the gate must not write'); });
  await leaves(gate, SECRET);
  assert.equal(writes.mock.callCount(), 0);
  assert.deepEqual(store.statements, []);
});

test('an unreadable secret file refuses a token nothing else verifies', async (t) => {
  const gate = loadGate();
  delete process.env.AUTH_TOKEN_SECRET;
  const contents = [unreadable(), 'second-file'];
  secretFiles(t, contents);
  t.mock.method(console, 'error', () => {});
  await checks(gate, 'second-file');
  await expect(gate, { authorization: bearer(token(claims(1), 'first-file')) }, UNAVAILABLE);
  contents[1] = undefined;
  await expect(gate, { authorization: bearer(ORDINARY) }, UNAVAILABLE);
});
