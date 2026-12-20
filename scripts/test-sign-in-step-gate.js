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
const BCRYPT = require(path.join(MODULES, 'node_modules/bcryptjs'));
const LOCAL = require(path.join(MODULES, 'osi-local-password-reset'));
const SCOPE = require(path.join(MODULES, 'osi-scope-helper'));
const SCOPED_COMMANDS = require(path.join(MODULES, 'osi-scoped-access-commands'));
const { executeFunction, facadeDb, loadNode } = require('./lib/scoped-access-harness');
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
  const add = db.prepare('INSERT INTO users(id,username,password_hash,created_at,updated_at,user_uuid) VALUES(?,?,?,?,?,?)');
  add.run(1, 'first-owner', 'synthetic', '2026-01-01', '2026-01-01 00:00:00', '00000000-0000-4000-8000-000000000001');
  add.run(2, 'grower', 'synthetic', '2026-01-01', '2026-01-01 00:00:00', '00000000-0000-4000-8000-000000000002');
  const setDisabled = (id, value) => db.prepare('UPDATE users SET disabled_at=? WHERE id=?').run(value, id);
  const setUpdatedAt = (id, value) => db.prepare('UPDATE users SET updated_at=? WHERE id=?').run(value, id);
  setDisabled(2, '2026-01-02T00:00:00.000Z');
  const state = { db, setDisabled, setUpdatedAt, statements: [], files: [], closed: 0, fail: null };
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
  SCOPE._resetForTests();
  SCOPED_COMMANDS._resetForTests();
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
  await expect(gate, { authorization: bearer(token({ userId: 1, username: 'any', iat: NOW })) }, PASSED);
  await expect(gate, { authorization: bearer(token({ userId: 2, username: 'any', iat: NOW })) }, UNAUTHORIZED);
});

test('a signed token needs a positive integer userId and no username', async () => {
  const gate = loadGate();
  for (const userId of [undefined, null, 0, -1, 1.5, 'abc', 2 ** 53]) {
    await expect(gate, { authorization: bearer(token(claims(userId))) }, UNAUTHORIZED);
  }
  await expect(gate, { authorization: bearer(sign(b64url('5'))) }, UNAUTHORIZED);
  assert.deepEqual(store.statements, []);
  // The watermark routes ask for userId only.
  await expect(gate, { authorization: bearer(token({ userId: 1, iat: NOW, exp: NOW + 60000 })) }, PASSED);
  await expect(gate, { authorization: bearer(token({ userId: 2, iat: NOW, exp: NOW + 60000 })) }, UNAUTHORIZED);
});

test('a signed token without a numeric iat is refused without an account read', async () => {
  const gate = loadGate();
  for (const iat of [undefined, null, '', '1700000000000', 0, -1, true, false, {}]) {
    const payload = { userId: 1, username: 'any', exp: NOW + 60000 };
    if (iat !== undefined) payload.iat = iat;
    await expect(gate, { authorization: bearer(token(payload)) }, UNAUTHORIZED);
    await expect(gate, { authorization: bearer(token({ ...payload, ...STEP })) }, UNAUTHORIZED);
  }
  assert.deepEqual(store.statements, []);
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

test('the gate reads disabled_at and updated_at on every request: bare disabled_at toggle takes effect at once', async () => {
  const gate = loadGate();
  const request = { authorization: bearer(ORDINARY) };
  await expect(gate, request, PASSED);
  store.setDisabled(1, '2026-01-03T00:00:00.000Z');
  await expect(gate, request, UNAUTHORIZED);
  store.setDisabled(1, null);
  // Clearing disabled_at alone without advancing updated_at lets the token pass again.
  await expect(gate, request, PASSED);
  const read = ['SELECT disabled_at, updated_at FROM users WHERE id = ?', [1]];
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
    ['SELECT disabled_at, updated_at FROM users WHERE id = ?', [1]],
    ['SELECT updated_at FROM users WHERE id = ?', [1]],
    ['SELECT 1 AS present FROM users WHERE id = ?', [1]],
  ]);
  await expect(gate, { authorization: bearer(MISSING) }, UNAUTHORIZED);
});

test('a pre-0044 users table that has updated_at still enforces session freshness', async () => {
  store.db.exec('DROP TABLE users; CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, updated_at TEXT)');
  const changedAt = new Date(NOW - 5000).toISOString();
  store.db.prepare('INSERT INTO users VALUES (1, ?, ?)').run('first-owner', changedAt);
  const gate = loadGate();
  const before = token(claims(1, { iat: NOW - 6000 }));
  const after = token(claims(1, { iat: NOW - 4000 }));
  await expect(gate, { authorization: bearer(before) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(after) }, PASSED);
  await expect(gate, { authorization: bearer(MISSING) }, UNAUTHORIZED);
});

test('a failed account read refuses the request and logs why, without the token', async (t) => {
  const gate = loadGate();
  const logged = t.mock.method(console, 'error', () => {});
  const failures = [
    [() => { store.fail = () => 'SQLITE_BUSY: database is locked'; }, /database is locked/],
    [() => { store.fail = () => 'SQLITE_ERROR: no such column: id'; }, /no such column: id/],
    [() => { store.fail = () => 'SQLITE_ERROR: no such column: updated_at'; }, /no such column: updated_at/],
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

// Helpers to drive the real shipped route nodes against the gate's database.
const ADMIN_ROUTER = loadNode('scoped-admin-account-router');
const AUTH_RESULT = loadNode('auth-process-result');
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function seedRouteUsers(db) {
  db.exec('DELETE FROM users');
  db.exec("INSERT OR REPLACE INTO installation_identity(singleton_id,installation_uuid,current_gateway_device_eui,created_at,updated_at) VALUES(1,'123e4567-e89b-42d3-a456-426614174000','0016C001F1000001','2026-01-01','2026-01-01')");
  const insert = db.prepare(
    "INSERT INTO users(id,username,password_hash,created_at,updated_at,user_uuid,role,auth_mode,sync_version) VALUES(?,?,?,?,?,?,?,'local',1)"
  );
  insert.run(1, 'admin-a', BCRYPT.hashSync('admin-a-pass', 4), '2026-01-01T00:00:00.000Z', '2026-01-01 00:00:00', '11111111-1111-4111-8111-111111111111', 'admin');
  insert.run(2, 'admin-b', BCRYPT.hashSync('admin-b-pass', 4), '2026-01-01T00:00:00.000Z', '2026-01-01 00:00:00', '22222222-2222-4222-8222-222222222222', 'admin');
}

function barrierDb(db, beforeTransaction) {
  const base = facadeDb(db);
  return {
    Database: function Database() {
      return {
        all: (...args) => base.all(...args),
        get: (...args) => base.get(...args),
        run: (...args) => base.run(...args),
        close: (...args) => base.close(...args),
        async transaction(fn) {
          if (beforeTransaction) await beforeTransaction();
          return base.transaction(fn);
        },
      };
    },
  };
}

function makeBarrier() {
  let markEntered;
  let release;
  const entered = new Promise((resolve) => { markEntered = resolve; });
  const gate = new Promise((resolve) => { release = resolve; });
  return {
    entered,
    release,
    wait: async () => {
      markEntered();
      await gate;
    },
  };
}

async function loginThroughNode(db, { username, password, newPassword }, scoped = '1', extra = {}) {
  const rows = db.prepare(
    'SELECT users.*, (SELECT installation_uuid FROM installation_identity WHERE singleton_id=1) AS installation_uuid FROM users WHERE username = ? OR server_username = ? ORDER BY CASE WHEN username = ? THEN 0 ELSE 1 END, id ASC'
  ).all(username, username, username).map((r) => ({ ...r }));
  const { result } = await executeFunction(AUTH_RESULT, {
    db,
    env: { AUTH_TOKEN_SECRET: SECRET, OSI_SCOPED_ACCESS: scoped, DEVICE_EUI: '0016C001F1000001' },
    msg: {
      checkType: 'login',
      payload: rows,
      _authwork: { username, password },
      req: { body: { username, password, ...(newPassword === undefined ? {} : { newPassword }) } },
    },
    ...extra,
  });
  return { status: result[1].statusCode, payload: result[1].payload };
}

async function adminRoute(db, actorToken, method, suffix, body = {}, extra = {}) {
  const uuid = suffix.split('/')[1];
  const { result } = await executeFunction(ADMIN_ROUTER, {
    db,
    env: { AUTH_TOKEN_SECRET: SECRET, OSI_SCOPED_ACCESS: '1', DEVICE_EUI: '0016C001F1000001' },
    msg: {
      req: {
        method,
        path: '/api/users' + suffix,
        params: { uuid },
        headers: { authorization: bearer(actorToken) },
        body,
      },
      payload: body,
    },
    ...extra,
  });
  return { status: result.statusCode, payload: result.payload };
}

test('#520 sequence through real routes: disable, reset password, re-enable revokes old token; fresh login works', async () => {
  seedRouteUsers(store.db);
  const gate = loadGate();
  const loginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  const loginB = await loginThroughNode(store.db, { username: 'admin-b', password: 'admin-b-pass' });
  assert.equal(loginA.status, 200);
  assert.equal(loginB.status, 200);
  const oldTokenA = loginA.payload.token;
  const tokenB = loginB.payload.token;
  const uuidA = '11111111-1111-4111-8111-111111111111';

  await expect(gate, { authorization: bearer(oldTokenA) }, PASSED);
  await sleep(5);

  const disabled = await adminRoute(store.db, tokenB, 'PUT', `/${uuidA}/disabled`, { disabled: true });
  assert.equal(disabled.status, 200);
  await expect(gate, { authorization: bearer(oldTokenA) }, UNAUTHORIZED);

  const reset = await adminRoute(store.db, tokenB, 'POST', `/${uuidA}/password-reset`, { password: 'new-admin-a-pass' });
  assert.equal(reset.status, 200);
  await expect(gate, { authorization: bearer(oldTokenA) }, UNAUTHORIZED);

  const reenabled = await adminRoute(store.db, tokenB, 'PUT', `/${uuidA}/disabled`, { disabled: false });
  assert.equal(reenabled.status, 200);
  // #520: old token remains refused after re-enable.
  await expect(gate, { authorization: bearer(oldTokenA) }, UNAUTHORIZED);
  await expect(gate, { path: '/api/users', authorization: bearer(oldTokenA) }, UNAUTHORIZED);

  // Fresh login after re-enable works with the new password.
  const freshA = await loginThroughNode(store.db, { username: 'admin-a', password: 'new-admin-a-pass' });
  assert.equal(freshA.status, 200);
  await expect(gate, { authorization: bearer(freshA.payload.token) }, PASSED);
  // Actor B was not modified and keeps working.
  await expect(gate, { authorization: bearer(tokenB) }, PASSED);
});

test('re-enable alone through PUT /api/users/:uuid/disabled revokes an earlier token', async () => {
  seedRouteUsers(store.db);
  const gate = loadGate();
  const uuidA = '11111111-1111-4111-8111-111111111111';
  const loginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  const loginB = await loginThroughNode(store.db, { username: 'admin-b', password: 'admin-b-pass' });
  const oldTokenA = loginA.payload.token;
  // Simulate a pre-existing disabled_at without advancing updated_at.
  store.db.prepare("UPDATE users SET disabled_at='2026-01-02T00:00:00.000Z' WHERE id=1").run();
  await expect(gate, { authorization: bearer(oldTokenA) }, UNAUTHORIZED);
  await sleep(5);

  const reenabled = await adminRoute(store.db, loginB.payload.token, 'PUT', `/${uuidA}/disabled`, { disabled: false });
  assert.equal(reenabled.status, 200);
  await expect(gate, { authorization: bearer(oldTokenA) }, UNAUTHORIZED);

  const freshA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  assert.equal(freshA.status, 200);
  await expect(gate, { authorization: bearer(freshA.payload.token) }, PASSED);
});

test('a user setting their own new password via POST /auth/login revokes earlier tokens and keeps the new token working', async () => {
  seedRouteUsers(store.db);
  store.db.prepare("UPDATE users SET password_hash='legacy-plain-pass' WHERE id=1").run();
  const gate = loadGate();
  const stepLogin = await loginThroughNode(store.db, { username: 'admin-a', password: 'legacy-plain-pass' });
  assert.equal(stepLogin.status, 200);
  assert.equal(stepLogin.payload.passwordChangeRequired, true);
  const oldStepToken = stepLogin.payload.token;
  await expect(gate, { path: '/api/me', authorization: bearer(oldStepToken) }, PASSED);
  await sleep(5);

  const changed = await loginThroughNode(store.db, {
    username: 'admin-a', password: 'legacy-plain-pass', newPassword: 'chosen-strong-pass',
  });
  assert.equal(changed.status, 200);
  assert.equal(changed.payload.passwordChange, 'changed');
  // The newly issued token stays valid (iat >= updated_at).
  await expect(gate, { authorization: bearer(changed.payload.token) }, PASSED);
  // The earlier step token is revoked even on /api/me.
  await expect(gate, { path: '/api/me', authorization: bearer(oldStepToken) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(oldStepToken) }, UNAUTHORIZED);
});

test('a cloud scoped-access user update and password reset revoke earlier tokens', async () => {
  seedRouteUsers(store.db);
  const gate = loadGate();
  const uuidA = '11111111-1111-4111-8111-111111111111';
  const loginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  const oldToken = loginA.payload.token;
  await expect(gate, { authorization: bearer(oldToken) }, PASSED);
  await sleep(5);

  const runtime = { gateway_device_eui: '0016C001F1000001', scope_helper: SCOPE };
  const upsertRes = await SCOPED_COMMANDS.applyScopedAccessCommand(facadeDb(store.db), {
    commandId: 101,
    commandType: 'UPSERT_SCOPED_USER',
    payload: {
      command_id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa',
      command_type: 'UPSERT_SCOPED_USER',
      effect_key: `scoped_user:${uuidA}:1`,
      user: {
        gateway_device_eui: '0016C001F1000001',
        user_uuid: uuidA,
        username: 'admin-a',
        role: 'researcher',
        disabled_at: null,
        base_sync_version: 1,
      },
    },
  }, runtime);
  assert.equal(upsertRes.ack.result, 'APPLIED');
  await expect(gate, { authorization: bearer(oldToken) }, UNAUTHORIZED);

  const midLogin = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  assert.equal(midLogin.status, 200);
  await expect(gate, { authorization: bearer(midLogin.payload.token) }, PASSED);
  await sleep(5);

  const resetRes = await SCOPED_COMMANDS.applyScopedAccessCommand(facadeDb(store.db), {
    commandId: 102,
    commandType: 'RESET_SCOPED_USER_PASSWORD',
    payload: {
      command_id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb',
      command_type: 'RESET_SCOPED_USER_PASSWORD',
      effect_key: `scoped_user_password:${uuidA}:2`,
      user_uuid: uuidA,
      password_hash: BCRYPT.hashSync('cloud-reset-pass', 4),
      base_sync_version: 2,
    },
  }, runtime);
  assert.equal(resetRes.ack.result, 'APPLIED');
  await expect(gate, { authorization: bearer(midLogin.payload.token) }, UNAUTHORIZED);

  const finalLogin = await loginThroughNode(store.db, { username: 'admin-a', password: 'cloud-reset-pass' });
  assert.equal(finalLogin.status, 200);
  await expect(gate, { authorization: bearer(finalLogin.payload.token) }, PASSED);
});

test('a role change through PUT /api/users/:uuid/role revokes earlier tokens', async () => {
  seedRouteUsers(store.db);
  const gate = loadGate();
  const uuidA = '11111111-1111-4111-8111-111111111111';
  const loginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  const loginB = await loginThroughNode(store.db, { username: 'admin-b', password: 'admin-b-pass' });
  await expect(gate, { authorization: bearer(loginA.payload.token) }, PASSED);
  await sleep(5);

  const demoted = await adminRoute(store.db, loginB.payload.token, 'PUT', `/${uuidA}/role`, { role: 'viewer' });
  assert.equal(demoted.status, 200);
  await expect(gate, { authorization: bearer(loginA.payload.token) }, UNAUTHORIZED);

  const freshA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  assert.equal(freshA.status, 200);
  await expect(gate, { authorization: bearer(freshA.payload.token) }, PASSED);
});

test('updated_at parses SQLite UTC and ISO UTC accurately, and warns without revoking on NULL or unparseable values', async (t) => {
  const gate = loadGate();
  const warned = t.mock.method(console, 'warn', () => {});

  // SQLite CURRENT_TIMESTAMP format (YYYY-MM-DD HH:MM:SS) must always be parsed as UTC.
  const utcSec = Date.UTC(2026, 5, 15, 12, 30, 45);
  store.setUpdatedAt(1, '2026-06-15 12:30:45');
  await expect(gate, { authorization: bearer(token(claims(1, { iat: utcSec - 1 }))) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(token(claims(1, { iat: utcSec }))) }, PASSED);
  await expect(gate, { authorization: bearer(token(claims(1, { iat: utcSec + 1 }))) }, PASSED);

  // ISO format with milliseconds (...T...Z).
  const isoMs = Date.UTC(2026, 5, 15, 12, 30, 45, 678);
  store.setUpdatedAt(1, '2026-06-15T12:30:45.678Z');
  await expect(gate, { authorization: bearer(token(claims(1, { iat: isoMs - 1 }))) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(token(claims(1, { iat: isoMs }))) }, PASSED);
  await expect(gate, { authorization: bearer(token(claims(1, { iat: isoMs + 1 }))) }, PASSED);
  assert.equal(warned.mock.callCount(), 0);

  // NULL or unparseable updated_at: do not revoke, log once per account, keep other checks.
  for (const bad of [null, '', 'not-a-timestamp', '2026-06-15T12:30:45', '2026-02-30T00:00:00Z']) {
    store.setUpdatedAt(1, bad);
    await expect(gate, { authorization: bearer(ORDINARY) }, PASSED);
    assert.equal(warned.mock.callCount(), 1, `one warning per account for ${JSON.stringify(bad)}`);
    const line = warned.mock.calls[0].arguments.join(' ');
    assert.match(line, /^\[osi-sign-in\] WARN /);
    assert.ok(!line.includes(SECRET) && !line.includes(ORDINARY.split('.')[1]));
    // Independent step rule still applies.
    await expect(gate, { authorization: bearer(PENDING) }, REFUSED);
  }
  // Independent disabled_at check still applies even when updated_at is NULL/unparseable.
  store.setUpdatedAt(2, null);
  await expect(gate, { authorization: bearer(DISABLED) }, UNAUTHORIZED);
  store.setUpdatedAt(2, 'unparseable');
  await expect(gate, { authorization: bearer(DISABLED) }, UNAUTHORIZED);
});

for (const mode of ['1', '0']) {
  test(`revocation applies in both scoped-access modes (OSI_SCOPED_ACCESS=${mode})`, async () => {
    process.env.OSI_SCOPED_ACCESS = mode;
    const gate = loadGate();
    const changedAt = NOW - 2000;
    store.setUpdatedAt(1, new Date(changedAt).toISOString());
    const stale = token(claims(1, { iat: changedAt - 1000 }));
    const staleStep = token(claims(1, { iat: changedAt - 1000, ...STEP }));
    const fresh = token(claims(1, { iat: changedAt + 1000 }));
    await expect(gate, { authorization: bearer(stale) }, UNAUTHORIZED);
    await expect(gate, { path: '/api/me', authorization: bearer(staleStep) }, UNAUTHORIZED);
    await expect(gate, { authorization: bearer(fresh) }, PASSED);
  });

  test(`future updated_at skips timestamp revocation, logs one warning, and keeps independent checks (OSI_SCOPED_ACCESS=${mode})`, async (t) => {
    process.env.OSI_SCOPED_ACCESS = mode;
    const gate = loadGate();
    const warned = t.mock.method(console, 'warn', () => {});
    const futureIso = new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString();
    store.setUpdatedAt(1, futureIso);
    store.setUpdatedAt(2, futureIso);

    // Ordinary active token is not revoked on a future updated_at, and logs one warning.
    await expect(gate, { authorization: bearer(ORDINARY) }, PASSED);
    assert.equal(warned.mock.callCount(), 1);
    const line = warned.mock.calls[0].arguments.join(' ');
    assert.match(line, /^\[osi-sign-in\] WARN /);
    assert.ok(!line.includes(SECRET) && !line.includes(ORDINARY.split('.')[1]));

    // Independent checks remain enforced: disabled account, expired token, missing iat, step token.
    await expect(gate, { authorization: bearer(DISABLED) }, UNAUTHORIZED);
    await expect(gate, { authorization: bearer(token(claims(1, { exp: NOW - 1000 }))) }, UNAUTHORIZED);
    await expect(gate, { authorization: bearer(token({ userId: 1, username: 'any', exp: NOW + 60000 })) }, UNAUTHORIZED);
    await expect(gate, { authorization: bearer(PENDING) }, REFUSED);
    await expect(gate, { path: '/api/me', authorization: bearer(PENDING) }, PASSED);
    assert.equal(warned.mock.callCount(), 1);
    store.setDisabled(2, null);
    await expect(gate, { authorization: bearer(DISABLED) }, PASSED);
    assert.equal(warned.mock.callCount(), 2, 'another account gets its own warning');

    // The gate rechecks freshness as soon as the timestamp is in range.
    store.setUpdatedAt(1, new Date(NOW - 1000).toISOString());
    await expect(gate, { authorization: bearer(token(claims(1, { iat: NOW - 2000 }))) }, UNAUTHORIZED);
    assert.equal(warned.mock.callCount(), 2);
  });
}

test('interleave (a) resetLocalPassword: token issued after request starts and before commit is refused after commit', async (t) => {
  const T0 = Date.UTC(2026, 11, 19, 12, 0, 0, 0);
  t.mock.timers.enable({ apis: ['Date'], now: T0 });
  seedRouteUsers(store.db);
  const gate = loadGate();
  const uuidA = '11111111-1111-4111-8111-111111111111';
  const loginB = await loginThroughNode(store.db, { username: 'admin-b', password: 'admin-b-pass' });
  assert.equal(loginB.status, 200);

  const barrier = makeBarrier();
  const resetPromise = adminRoute(
    store.db,
    loginB.payload.token,
    'POST',
    `/${uuidA}/password-reset`,
    { password: 'reset-after-barrier' },
    { libOverrides: { osiDb: barrierDb(store.db, barrier.wait) } },
  );
  await barrier.entered;

  // Request started at T0; now issue a token for admin-a at T0 + 2000 before the local write commits.
  t.mock.timers.tick(2000);
  const midLoginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  assert.equal(midLoginA.status, 200);
  const midTokenA = midLoginA.payload.token;
  await expect(gate, { authorization: bearer(midTokenA) }, PASSED);

  // Advance clock to T0 + 4000 and let the reset transaction commit.
  t.mock.timers.tick(2000);
  barrier.release();
  const resetRes = await resetPromise;
  assert.equal(resetRes.status, 200);

  // Token issued after request start but before commit must now be refused.
  await expect(gate, { authorization: bearer(midTokenA) }, UNAUTHORIZED);
  assert.equal(store.db.prepare('SELECT updated_at FROM users WHERE id=1').get().updated_at, new Date(T0 + 4000).toISOString());
  const freshA = await loginThroughNode(store.db, { username: 'admin-a', password: 'reset-after-barrier' });
  assert.equal(freshA.status, 200);
  await expect(gate, { authorization: bearer(freshA.payload.token) }, PASSED);
});

test('interleave (a) storeNewPassword: token issued after sign-in password change starts and before commit is refused', async (t) => {
  const T0 = Date.UTC(2026, 11, 19, 12, 0, 0, 0);
  t.mock.timers.enable({ apis: ['Date'], now: T0 });
  seedRouteUsers(store.db);
  store.db.prepare("UPDATE users SET password_hash='legacy-plain-pass' WHERE id=1").run();
  const gate = loadGate();

  // First login rehashes and records pending password change at T0.
  const first = await loginThroughNode(store.db, { username: 'admin-a', password: 'legacy-plain-pass' });
  assert.equal(first.status, 200);
  assert.equal(first.payload.passwordChangeRequired, true);

  // Start the password-change login at T0 + 1000, paused right before storeNewPassword's transaction.
  t.mock.timers.tick(1000);
  const barrier = makeBarrier();
  const changePromise = loginThroughNode(
    store.db,
    { username: 'admin-a', password: 'legacy-plain-pass', newPassword: 'chosen-after-barrier' },
    '1',
    { osiLibModules: { 'osi-db-helper': barrierDb(store.db, barrier.wait) } },
  );
  await barrier.entered;

  // Concurrent step-login at T0 + 2000 gets a token strictly after change request start (T0 + 1000).
  t.mock.timers.tick(1000);
  const midStep = await loginThroughNode(store.db, { username: 'admin-a', password: 'legacy-plain-pass' });
  assert.equal(midStep.status, 200);
  await expect(gate, { path: '/api/me', authorization: bearer(midStep.payload.token) }, PASSED);

  // Advance clock to T0 + 4000 and commit the new password.
  t.mock.timers.tick(2000);
  barrier.release();
  const changed = await changePromise;
  assert.equal(changed.status, 200);
  assert.equal(changed.payload.passwordChange, 'changed');

  await expect(gate, { path: '/api/me', authorization: bearer(midStep.payload.token) }, UNAUTHORIZED);
  await expect(gate, { authorization: bearer(midStep.payload.token) }, UNAUTHORIZED);
  assert.equal(store.db.prepare('SELECT updated_at FROM users WHERE id=1').get().updated_at, new Date(T0 + 4000).toISOString());
  await expect(gate, { authorization: bearer(changed.payload.token) }, PASSED);
});

test('interleave (a) rehashStoredValue: token issued after legacy login starts and before rehash commit is refused; marker keeps request-start now', async (t) => {
  const T0 = Date.UTC(2026, 11, 19, 12, 0, 0, 0);
  t.mock.timers.enable({ apis: ['Date'], now: T0 });
  seedRouteUsers(store.db);
  store.db.prepare("UPDATE users SET password_hash='legacy-plain-pass' WHERE id=1").run();
  const gate = loadGate();

  const barrier = makeBarrier();
  const rehashPromise = loginThroughNode(
    store.db,
    { username: 'admin-a', password: 'legacy-plain-pass' },
    '1',
    { osiLibModules: { 'osi-db-helper': barrierDb(store.db, barrier.wait) } },
  );
  await barrier.entered;

  // At T0 + 2000, an overlapping sign-in (skipping DB write) issues a token strictly after T0.
  t.mock.timers.tick(2000);
  const midLogin = await loginThroughNode(
    store.db,
    { username: 'admin-a', password: 'legacy-plain-pass' },
    '1',
    { osiLibModules: { 'osi-db-helper': { Database: function Broken() { throw new Error('unavailable'); } } } },
  );
  assert.equal(midLogin.status, 200);
  await expect(gate, { path: '/api/me', authorization: bearer(midLogin.payload.token) }, PASSED);

  // Advance clock to T0 + 4000 and commit the rehash.
  t.mock.timers.tick(2000);
  barrier.release();
  const rehashed = await rehashPromise;
  assert.equal(rehashed.status, 200);
  assert.equal(rehashed.payload.passwordChangeRequired, true);

  await expect(gate, { path: '/api/me', authorization: bearer(midLogin.payload.token) }, UNAUTHORIZED);
  assert.equal(store.db.prepare('SELECT updated_at FROM users WHERE id=1').get().updated_at, new Date(T0 + 4000).toISOString());

  // The pending change marker keeps request-start now (T0), untouched.
  const marker = store.db.prepare("SELECT value, updated_at FROM app_settings WHERE key='local_password_change_required:1'").get();
  assert.equal(marker.updated_at, new Date(T0).toISOString());
  assert.equal(JSON.parse(marker.value).since, new Date(T0).toISOString());

  await expect(gate, { path: '/api/me', authorization: bearer(rehashed.payload.token) }, PASSED);
  await expect(gate, { authorization: bearer(rehashed.payload.token) }, REFUSED);
});

test('interleave (b) cloud reset commits in local reset window: local completion does not lower cutoff or restore token', async (t) => {
  const T0 = Date.UTC(2026, 11, 19, 12, 0, 0, 0);
  t.mock.timers.enable({ apis: ['Date'], now: T0 });
  seedRouteUsers(store.db);
  const gate = loadGate();
  const uuidA = '11111111-1111-4111-8111-111111111111';
  const loginB = await loginThroughNode(store.db, { username: 'admin-b', password: 'admin-b-pass' });
  assert.equal(loginB.status, 200);

  // Local password reset starts at T0 and pauses before its write transaction.
  const barrier = makeBarrier();
  const localResetPromise = adminRoute(
    store.db,
    loginB.payload.token,
    'POST',
    `/${uuidA}/password-reset`,
    { password: 'local-reset-pass' },
    { libOverrides: { osiDb: barrierDb(store.db, barrier.wait) } },
  );
  await barrier.entered;

  // At T0 + 1000, admin-a signs in (iat > T0).
  t.mock.timers.tick(1000);
  const loginA = await loginThroughNode(store.db, { username: 'admin-a', password: 'admin-a-pass' });
  assert.equal(loginA.status, 200);
  const tokenBeforeCloud = loginA.payload.token;
  await expect(gate, { authorization: bearer(tokenBeforeCloud) }, PASSED);

  // At T0 + 2000, a real cloud RESET_SCOPED_USER_PASSWORD commits and revokes tokenBeforeCloud.
  t.mock.timers.tick(1000);
  const cloudReset = await SCOPED_COMMANDS.applyScopedAccessCommand(facadeDb(store.db), {
    commandId: 201,
    commandType: 'RESET_SCOPED_USER_PASSWORD',
    payload: {
      command_id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc',
      command_type: 'RESET_SCOPED_USER_PASSWORD',
      effect_key: `scoped_user_password:${uuidA}:1`,
      user_uuid: uuidA,
      password_hash: BCRYPT.hashSync('cloud-reset-pass', 4),
      base_sync_version: 1,
    },
  }, { gateway_device_eui: '0016C001F1000001', scope_helper: SCOPE });
  assert.equal(cloudReset.ack.result, 'APPLIED');
  assert.equal(store.db.prepare('SELECT updated_at FROM users WHERE id=1').get().updated_at, new Date(T0 + 2000).toISOString());
  await expect(gate, { authorization: bearer(tokenBeforeCloud) }, UNAUTHORIZED);

  // At T0 + 3000, the paused local reset completes. It must not lower updated_at back to T0 or restore tokenBeforeCloud.
  t.mock.timers.tick(1000);
  barrier.release();
  const localReset = await localResetPromise;
  assert.equal(localReset.status, 200);
  await expect(gate, { authorization: bearer(tokenBeforeCloud) }, UNAUTHORIZED);
  const finalUpdatedAt = store.db.prepare('SELECT updated_at FROM users WHERE id=1').get().updated_at;
  assert.equal(finalUpdatedAt, new Date(T0 + 3000).toISOString());
  assert.ok(Date.parse(finalUpdatedAt) >= T0 + 2000);

  // Fresh login with the local-reset password succeeds.
  const freshA = await loginThroughNode(store.db, { username: 'admin-a', password: 'local-reset-pass' });
  assert.equal(freshA.status, 200);
  await expect(gate, { authorization: bearer(freshA.payload.token) }, PASSED);
});
