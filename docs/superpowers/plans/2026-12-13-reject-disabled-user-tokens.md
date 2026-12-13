# Reject a disabled account's token on every HTTP route

Status: plan, awaiting independent review. Base: `46cbbfde42f90a8570b12f4fb573744e43f4e729`. Branch: `t3/reject-disabled-user-tokens`. Risk class (auth, tokens), so `docs/engineering-playbook.md` §2 applies.

## Problem

Disabling a user leaves tokens issued earlier usable until they expire, seven days after sign-in. The token verifiers check signature and expiry. Some handlers also read `users.disabled_at`, others do not, and `assertAuthenticatedRole` returns before that check when scoped access is off. The one piece of code that runs before every HTTP-in route, `signInStepGate` in `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js`, reads no account state.

## Simplest change

One `users` read in the existing gate, keyed by the token's `userId` claim, through the `osi-db-helper` the function nodes already use. No flow edit, table, cache, new module, profile mirror or `deploy.sh` change. `settings.js` is one shared file that both the image package and `deploy.sh` already ship.

Rejected: a check in each handler (157 HTTP-in routes, 94 function nodes that mention `authorization`), and a helper in `osi-scope-helper` (needs flow edits, and scoped-off routes must not load that module).

## Invariant

Every token that any route accepts is checked by the gate first.

It holds because the gate reads the same header the routes read and does not filter by signature. On the base commit, every verifier takes the token from `Authorization`, requires the case-sensitive prefix `Bearer `, trims the rest and decodes the first dot-separated segment. No route or module reads a token from the query string, a cookie or the body. No custom node registers its own HTTP route, and `httpAdminRoot` is `false`.

## Behaviour after the change

Both scoped-access modes behave the same.

| Request | Answer |
|---|---|
| No token, another scheme, or no readable `userId` | route answers as today |
| `POST /auth/login`, `POST /auth/register` with any token | route answers as today |
| Step token (`mustChangePassword`) outside `GET /api/me` and `POST /auth/login` | 403 `password_change_required`, as today, without a database read |
| Token of a disabled or missing account | 401 `account_inactive` |
| Account read fails, or the helper cannot load | 503 `account_check_unavailable`, one log line |
| Token of an enabled account | route verifies signature and expiry as today |

## Decisions for the reviewer

1. **The claim is read before the signature is verified.** A forged token can only get its own request refused, but a client on the LAN can learn whether a numeric user id is active by comparing answers. The alternative is an HMAC check inside the gate. That copies the secret resolution into `settings.js`, and any difference from a route's verifier would skip the account check silently. Recommended: keep the unverified read.
2. **401, not 403.** The GUI ends a session on 401 only (`web/react-gui/src/services/api.ts`). Handlers that answer 403 for a disabled account today are now preceded by the gate's 401.
3. **A missing account is refused too**, following `docs/contracts/authority/v1.md` ("disabled/missing accounts fail closed"). No shipped code deletes users.
4. **A database fault refuses every signed-in request**, including one whose handler reads no database. Sign-in itself already needs the database. Recovery is by shell.
5. **Scoped access off: sign-in still issues a token to a disabled account.** Every other route then refuses it, so the GUI signs in and is signed out on its first request without an explanation. Changing this means changing the `blocked` condition in `auth-process-result`, which is outside "preserve login behaviour". Recommended: a separate issue, unless the owner wants it here.
6. **This is not revocation.** Re-enabling the account makes the same unexpired token work again. Revocation stays in issue #520.
7. **`SELECT *` instead of `SELECT disabled_at`.** `deploy.sh` installs `settings.js` before it runs migrations. If a migration fails on a database older than 0044, a later restart runs the new gate on a table without the column. Naming the column would then refuse every signed-in request. `SELECT *` treats that table as having no disabled account, which is true of it. The test `a users table without disabled_at` pins this.
8. **Helper path `/srv/node-red/node_modules/osi-db-helper`.** A factory image holds two copies of the helper (`98_osi_node_red_seed` copies it to `/srv/node-red/` and to `node_modules/`). Function nodes load the `node_modules` one, so requiring that path shares their connection and queue. Please check this claim about Node-RED's `libs` resolution. The release smoke links both paths to one directory and cannot show a difference.

A request is checked when it arrives. An export that passed the gate before the account was disabled runs to its end. The added read waits in the same queue as the routes' own queries.

## Files

| File | Change |
|---|---|
| `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js` | account check in the gate |
| `scripts/test-sign-in-step-gate.js` | replaced: 4 tests become 12 |
| `scripts/test-local-signin.js` | gate helper becomes asynchronous |
| `scripts/fixtures/release-smoke/cases.js` | end-to-end check inside `sign-in-step-gate` |
| `docs/operations/account-recovery-runbook.md` | "Session compromise" paragraph |

`flows.json`, both profiles, the seed databases, migrations, `deploy.sh`, the GUI and `AGENTS.md` stay unchanged.

## Execution

Follow the steps in order. If an output differs from Expected, stop and report. `$SCRATCH` is a directory outside the repository. Run commands from the repository root with Node 22.

The code in tasks 1 and 2 was trial-run on copies in a scratch directory while writing this plan, and the Expected counts come from that run. The release smoke addition was not run: it needs `npm ci`.

### Task 1: failing tests

Step 1.1. Replace `scripts/test-sign-in-step-gate.js` with:

```js
#!/usr/bin/env node
'use strict';
// The HTTP gate in the shipped settings.js (httpNodeMiddleware). Two checks:
//
// - Sign-in step: a token carrying the claim mustChangePassword reaches only
//   GET /api/me and POST /auth/login; every other HTTP-in route answers 403
//   password_change_required.
// - Account state: a token whose account is disabled or missing answers 401
//   account_inactive on every route except POST /auth/login and
//   POST /auth/register, in both scoped-access modes. A failed read answers
//   503 account_check_unavailable.
//
// Malformed tokens and requests without a token pass to the route unchanged.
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
const LOCAL = require(path.join(ROOT,
  'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-local-password-reset'));
const SEED = fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8');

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
  const state = { db, setDisabled, files: [], reads: 0, closed: 0, fail: null };
  state.helper = {
    Database: class {
      constructor(file) { state.files.push(file); }
      async get(sql, params) {
        state.reads += 1;
        if (state.fail) throw new Error(state.fail);
        return db.prepare(sql).get(...params);
      }
      close() { state.closed += 1; }
    },
  };
  return state;
}
test.beforeEach(() => { store = accounts(); });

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

function b64url(value) {
  return Buffer.from(value).toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

function token(payload) {
  const body = b64url(JSON.stringify(payload));
  return body + '.' + b64url(crypto.createHmac('sha256', 'test-signing-value').update(body).digest());
}

const NOW = Date.now();
const claims = (userId, extra) => ({ userId, username: 'any', iat: NOW, exp: NOW + 60000, ...extra });
const ORDINARY = token(claims(1));
const DISABLED = token(claims(2));
const MISSING = token(claims(99));
const PENDING = token(claims(1, { [LOCAL.TOKEN_CLAIM]: true }));
const PENDING_DISABLED = token(claims(2, { [LOCAL.TOKEN_CLAIM]: true }));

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

const REFUSED = { code: 'password_change_required', message: 'Set a new password to continue.' };
const INACTIVE = { code: 'account_inactive', message: 'This account is not active. Contact an administrator.' };
const UNAVAILABLE = { code: 'account_check_unavailable', message: 'The account could not be checked. Try again.' };

test('settings.js installs the gate as httpNodeMiddleware and uses the module claim name', () => {
  const settings = loadSettings();
  assert.equal(typeof settings.httpNodeMiddleware, 'function');
  assert.equal(LOCAL.TOKEN_CLAIM, 'mustChangePassword');
  // The other settings this repo pins stay as they were.
  assert.equal(settings.httpAdminRoot, false);
  assert.equal(settings.httpStaticRoot, '/gui');
});

test('a token marked for the password step is refused on protected routes', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  for (const [method, reqPath] of [
    ['GET', '/api/devices'], ['POST', '/api/valve/A840410000000001'], ['PUT', '/api/irrigation-zones/1'],
    ['DELETE', '/api/devices/A840410000000001'], ['GET', '/api/users'], ['POST', '/api/me'],
    ['GET', '/auth/login'], ['POST', '/api/account-link'], ['GET', '/api/me/extra'],
  ]) {
    const out = await call(gate, { method, path: reqPath, authorization: 'Bearer ' + PENDING });
    assert.equal(out.nexted, 0, method + ' ' + reqPath);
    assert.equal(out.status, 403, method + ' ' + reqPath);
    assert.deepEqual(out.body, REFUSED);
  }
  assert.equal(store.reads, 0, 'a refused step token needs no account read');
});

test('the marked token still reaches GET /api/me and POST /auth/login', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  for (const [method, reqPath] of [['GET', '/api/me'], ['GET', '/api/me/'], ['get', '/api/me'], ['POST', '/auth/login']]) {
    const out = await call(gate, { method, path: reqPath, authorization: 'Bearer ' + PENDING });
    assert.equal(out.nexted, 1, method + ' ' + reqPath);
    assert.equal(out.status, null);
  }
});

test('ordinary, malformed and missing tokens pass to the route unchanged', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  const cases = [
    'Bearer ' + ORDINARY,
    'Bearer ' + token({ userId: 1, username: 'first-owner', [LOCAL.TOKEN_CLAIM]: 'true' }),
    'Bearer ' + token({ userId: 1, username: 'first-owner', [LOCAL.TOKEN_CLAIM]: false }),
    'Bearer not-base64-json.sig', 'Bearer .sig', 'Bearer ', 'Basic abc', '', undefined,
    'Bearer ' + b64url('[1,2]') + '.sig', 'Bearer ' + b64url('null') + '.sig',
    // No route reads this scheme spelling, so it is not a token here either.
    'bearer ' + DISABLED,
  ];
  for (const authorization of cases) {
    const out = await call(gate, { authorization });
    assert.equal(out.nexted, 1, String(authorization));
    assert.equal(out.status, null);
  }
  // A request object without headers never throws.
  let nexted = 0;
  loadSettings().httpNodeMiddleware({ method: 'GET', path: '/api/devices' }, {}, () => { nexted += 1; });
  assert.equal(nexted, 1);
});

for (const mode of ['1', '0']) {
  test(`a disabled or missing account is refused on every route (OSI_SCOPED_ACCESS=${mode})`, async (t) => {
    const before = process.env.OSI_SCOPED_ACCESS;
    process.env.OSI_SCOPED_ACCESS = mode;
    t.after(() => {
      if (before === undefined) delete process.env.OSI_SCOPED_ACCESS;
      else process.env.OSI_SCOPED_ACCESS = before;
    });
    const gate = loadSettings().httpNodeMiddleware;
    for (const [method, reqPath] of [
      ['GET', '/api/devices'], ['GET', '/api/me'], ['POST', '/api/valve/A840410000000001'],
      ['GET', '/download-sensordata'], ['PUT', '/api/users/x/disabled'], ['GET', '/api/system/features'],
      ['GET', '/auth/login'], ['POST', '/Auth/Login'],
    ]) {
      for (const authorization of ['Bearer ' + DISABLED, 'Bearer   ' + DISABLED + '  ', 'Bearer ' + MISSING]) {
        const out = await call(gate, { method, path: reqPath, authorization });
        assert.equal(out.nexted, 0, method + ' ' + reqPath);
        assert.equal(out.status, 401, method + ' ' + reqPath);
        assert.deepEqual(out.body, INACTIVE);
      }
    }
    assert.ok(store.files.every((file) => file === '/data/db/farming.db'));
    assert.equal(store.closed, store.files.length);
  });
}

test('the account is read on every request: disable and enable take effect at once', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  const request = () => call(gate, { authorization: 'Bearer ' + ORDINARY });
  assert.equal((await request()).nexted, 1);
  store.setDisabled(1, '2026-01-03T00:00:00.000Z');
  assert.equal((await request()).status, 401);
  store.setDisabled(1, null);
  assert.equal((await request()).nexted, 1, 'the same token works again: this is not revocation');
  assert.equal(store.reads, 3);
});

test('sign-in and registration keep their behaviour with a disabled account token', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  for (const reqPath of ['/auth/login', '/auth/login/', '/auth/register']) {
    for (const value of [DISABLED, PENDING_DISABLED]) {
      if (reqPath === '/auth/register' && value === PENDING_DISABLED) continue;
      const out = await call(gate, { method: 'POST', path: reqPath, authorization: 'Bearer ' + value });
      assert.equal(out.nexted, 1, reqPath);
    }
  }
  assert.equal(store.reads, 0);
});

test('a disabled account with a step token is refused on the two step routes as well', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  const me = await call(gate, { path: '/api/me', authorization: 'Bearer ' + PENDING_DISABLED });
  assert.equal(me.status, 401);
  const devices = await call(gate, { authorization: 'Bearer ' + PENDING_DISABLED });
  assert.equal(devices.status, 403);
  assert.deepEqual(devices.body, REFUSED);
});

test('requests without a readable account claim read nothing', async () => {
  const gate = loadSettings().httpNodeMiddleware;
  for (const authorization of [undefined, 'Basic abc', 'Bearer ' + b64url('{"alg":"HS256"}') + '.e.s',
    'Bearer ' + token({ username: 'no-id' })]) {
    assert.equal((await call(gate, { authorization })).nexted, 1, String(authorization));
  }
  assert.equal(store.reads, 0);
});

test('a failed account read refuses the request and logs why', async (t) => {
  const gate = loadSettings().httpNodeMiddleware;
  const logged = [];
  const original = console.error;
  console.error = (line) => logged.push(String(line));
  t.after(() => { console.error = original; });
  for (const [breakIt, reason] of [
    [() => { store.fail = 'SQLITE_BUSY: database is locked'; }, /database is locked/],
    [() => { store.helper = null; }, /osi-db-helper is not installed/],
  ]) {
    breakIt();
    const out = await call(gate, { authorization: 'Bearer ' + ORDINARY });
    assert.equal(out.nexted, 0);
    assert.equal(out.status, 503);
    assert.deepEqual(out.body, UNAVAILABLE);
    assert.match(logged.at(-1), /^\[osi-sign-in\] ERROR account check failed: /);
    assert.match(logged.at(-1), reason);
  }
});

test('a users table without disabled_at has no disabled accounts', async () => {
  store.db.exec('DROP TABLE users; CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT)');
  store.db.exec("INSERT INTO users VALUES (1,'first-owner')");
  const gate = loadSettings().httpNodeMiddleware;
  assert.equal((await call(gate, { authorization: 'Bearer ' + ORDINARY })).nexted, 1);
});
```

Step 1.2. Run `node --test scripts/test-sign-in-step-gate.js`.

Expected: `# tests 12`, `# pass 7`, `# fail 5`. The failures are tests 5 and 6 (`a disabled or missing account is refused on every route`, both modes), 7 (`the account is read on every request`), 9 (`refused on the two step routes`) and 11 (`a failed account read`). Each fails because the current gate passes the request on.

Step 1.3. Save this as `$SCRATCH/local-signin-edit.js`, then run `node "$SCRATCH/local-signin-edit.js" scripts/test-local-signin.js`.

```js
'use strict';
// One-shot editor for scripts/test-local-signin.js: the gate now reads the
// account, so the test's gate helper answers asynchronously from the test
// gateway's own database.
const fs = require('node:fs');
const file = process.argv[2];
const source = fs.readFileSync(file, 'utf8');
const start = source.indexOf("// Answers 'allowed' or the refusal code for a request with this token.");
const end = source.indexOf("const REFUSED = '403 password_change_required';");
if (start < 0 || end < start) throw new Error('gate helper not found');
const helper = `// Answers 'allowed' or the refusal code for a request with this token. The
// gate reads the account through the gateway's osi-db-helper path; here that
// path resolves to this test gateway's own database.
async function gateDecision(g, token, method, reqPath) {
  const original = Module._load;
  Module._load = function load(request, ...rest) {
    if (request !== '/srv/node-red/node_modules/osi-db-helper') return original.call(this, request, ...rest);
    return { Database: class { async get(sql, params) { return g.native.prepare(sql).get(...params); } close() {} } };
  };
  try {
    return await new Promise((resolve) => {
      let status = null;
      const res = { status(code) { status = code; return this; }, json(body) { resolve(status + ' ' + body.code); return this; } };
      signInGate()({ method, path: reqPath, headers: { authorization: 'Bearer ' + token } }, res, () => resolve('allowed'));
    });
  } finally {
    Module._load = original;
  }
}
`;
let out = source.slice(0, start) + helper + source.slice(end);
const before = out.split('assert.equal(gateDecision(').length - 1;
if (before !== 12) throw new Error('expected 12 gate assertions, found ' + before);
out = out.replaceAll('assert.equal(gateDecision(', 'assert.equal(await gateDecision(g, ');
fs.writeFileSync(file, out);
console.log('rewrote ' + before + ' gate assertions');
```

Expected: `rewrote 12 gate assertions`. Then `node --test scripts/test-local-signin.js` gives `# tests 57`, `# pass 57`, `# fail 0` (this step adapts the helper and changes no expectation).

### Task 2: the gate

Step 2.1. In `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js`, replace everything from the line that starts `// Sign-in step gate (httpNodeMiddleware` up to, not including, `module.exports = {` with the following block and one empty line. Indentation is four spaces.

```js
// Sign-in gate (httpNodeMiddleware, runs before every HTTP-in route). It reads
// the token's claims without checking the signature: a forged claim can only
// restrict its own request, and each route still verifies the token as before.
//
// Sign-in step. A token issued while its account must set a new password
// carries the claim mustChangePassword (osi-local-password-reset TOKEN_CLAIM).
// Such a token reaches only GET /api/me and POST /auth/login (where the new
// password is set); every other route answers 403 password_change_required.
//
// Account state. A token names its account in the claim userId. Every route
// except POST /auth/login and POST /auth/register reads that account: a
// disabled or missing one answers 401 account_inactive, and a failed read
// answers 503 account_check_unavailable. Both scoped-access modes. Nothing is
// cached. Because the claim is read unverified, this check sees every token a
// route can accept and never needs the signing secret.
//
// Nothing is loaded here at settings time, so the gate cannot fail to load.
const SIGN_IN_STEP_ALLOWED = new Set(['GET /api/me', 'POST /auth/login']);
const ACCOUNT_CHECK_EXEMPT = new Set(['POST /auth/login', 'POST /auth/register']);
// The path Node-RED resolves for the function nodes' osiDb, so this read uses
// their connection and queue. Loaded on the first request: at settings time
// Node-RED has not loaded its SQLite driver yet.
const ACCOUNT_DB_HELPER = '/srv/node-red/node_modules/osi-db-helper';

function tokenClaims(authorization) {
    if (typeof authorization !== 'string' || !authorization.startsWith('Bearer ')) return null;
    const body = authorization.slice(7).trim().split('.')[0];
    if (!body) return null;
    try {
        const claims = JSON.parse(Buffer.from(body, 'base64url').toString('utf8'));
        return claims && typeof claims === 'object' ? claims : null;
    } catch (error) {
        // Not a token this gate can read; the route answers it as before.
        return null;
    }
}

async function accountActive(userId) {
    const osiDb = require(ACCOUNT_DB_HELPER);
    const db = new osiDb.Database('/data/db/farming.db');
    try {
        // SELECT *: a users table from before migration 0044 has no
        // disabled_at column, and so no disabled account.
        const row = await db.get('SELECT * FROM users WHERE id = ?', [userId]);
        return Boolean(row) && !row.disabled_at;
    } finally {
        db.close();
    }
}

function signInStepGate(req, res, next) {
    const claims = tokenClaims(req && req.headers ? req.headers.authorization : undefined);
    if (!claims) {
        next();
        return;
    }
    const route = String(req.method || '').toUpperCase() + ' ' + String(req.path || '').replace(/\/+$/, '');
    if (claims.mustChangePassword === true && !SIGN_IN_STEP_ALLOWED.has(route)) {
        res.status(403).json({ code: 'password_change_required', message: 'Set a new password to continue.' });
        return;
    }
    const userId = Number(claims.userId);
    if (!Number.isFinite(userId) || ACCOUNT_CHECK_EXEMPT.has(route)) {
        next();
        return;
    }
    accountActive(userId).then((active) => {
        if (!active) {
            res.status(401).json({ code: 'account_inactive', message: 'This account is not active. Contact an administrator.' });
            return;
        }
        next();
    }, (error) => {
        console.error('[osi-sign-in] ERROR account check failed: ' + (error && error.message ? error.message : error));
        res.status(503).json({ code: 'account_check_unavailable', message: 'The account could not be checked. Try again.' });
    });
}
```

Step 2.2. Run each command.

| Command | Expected |
|---|---|
| `node --test scripts/test-sign-in-step-gate.js` | `# pass 12`, `# fail 0` |
| `node --test scripts/test-local-signin.js` | `# pass 57`, `# fail 0` |
| `node --test scripts/test-session-refresh.js` | `# pass 10`, `# fail 0` |
| `node --test scripts/test-node-red-admin-root-off.js` | `# pass 3`, `# fail 0` |
| `node --test scripts/test-unlink-stops-cloud-reporting.js` | `# pass 77`, `# fail 0` |

### Task 3: end-to-end check in the release smoke

Step 3.1. In `scripts/fixtures/release-smoke/cases.js`, inside `await test('sign-in-step-gate', ...)`, directly after the line that ends `httpCheck(check,ordinary,200,'ordinary-token');`, add:

```js
    // A disabled account's token is refused by the same middleware, reading
    // through the real osi-db-helper.
    await h.sql("UPDATE users SET disabled_at='2026-01-01T00:00:00.000Z' WHERE id=?",user.id);
    const off=await h.http('GET','/api/devices',undefined,token);e.disabled=off.json;
    check('disabled',off.status===401&&off.json?.code==='account_inactive',off);
    await h.sql('UPDATE users SET disabled_at=NULL WHERE id=?',user.id);
    const on=await h.http('GET','/api/devices',undefined,token);httpCheck(check,on,200,'enabled-again');
```

Step 3.2. Run `node --check scripts/fixtures/release-smoke/cases.js`. Expected: no output, exit 0. The `Release Runtime Smoke` workflow runs the case on Node-RED 3.1.15 and 4.0.9. Both jobs must be green before merge, with `sign-in-step-gate` passing.

Step 3.3. Commit.

```bash
git add feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js \
  scripts/test-sign-in-step-gate.js scripts/test-local-signin.js \
  scripts/fixtures/release-smoke/cases.js
git -c user.name=Project-OSI -c user.email="$(git log -1 --format=%ae 46cbbfde4)" \
  commit -m "fix: refuse a disabled account's token on every HTTP route"
```

Append the executor's own attribution trailer to the message.

### Task 4: operator documentation

Step 4.1. In `docs/operations/account-recovery-runbook.md`, under `## Session compromise`, replace the first paragraph (it starts `Password reset, Node-RED restart`) with:

```markdown
Password reset, Node-RED restart and disable/reset/re-enable do not revoke an issued bearer token. While an account is disabled, the HTTP gate in `settings.js` answers its token with 401 `account_inactive` on every Node-RED route except `POST /auth/login` and `POST /auth/register`, in both scoped-access modes. Re-enabling the account permits the same unexpired token again. Tokens normally expire seven days after issuance. With scoped access off, `POST /auth/login` still issues a token to a disabled account; the other routes refuse that token.
```

Keep the second paragraph.

Step 4.2.

```bash
node .claude/skills/anti-slop-writing/slop-check.js docs/operations/account-recovery-runbook.md
node scripts/verify-doc-hygiene.js
```

Expected: `slop-check: PASS (no tier-1 findings)` and `verify-doc-hygiene: OK`. If the slop check reports a line this change did not touch, leave that line and report it.

```bash
git add docs/operations/account-recovery-runbook.md
git -c user.name=Project-OSI -c user.email="$(git log -1 --format=%ae 46cbbfde4)" \
  commit -m "docs: say what disabling an account does to its token"
```

### Task 5: independent verification (not the author of tasks 1 to 4)

Re-run the Step 2.2 table, then:

| Command | Expected |
|---|---|
| `node scripts/verify-profile-parity.js` | `All parity checks passed.` |
| `node scripts/verify-flows-size-ratchet.js` | `verify-flows-size-ratchet: OK` |
| `node scripts/verify-agents-size.js` | `verify-agents-size: OK` |
| `node scripts/verify-doc-hygiene.js` | `verify-doc-hygiene: OK` |
| `git diff --stat 46cbbfde4 -- . ':!docs/superpowers'` | the five files in the Files table |

Probe beyond the tests: confirm the invariant against every `Authorization` reader on the branch, and confirm decision 8 against the pinned Node-RED source once `npm ci` is available. CI also runs `scripts/test-chirpstack-env-file.js`, which evaluates `settings.js`.

## Out of scope

Token revocation (#520), the scoped-off sign-in refusal (decision 5), per-handler `disabled_at` checks that become redundant, and live or field verification. No gateway is touched by this work.
