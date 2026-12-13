# Reject a disabled account's token on every protected HTTP route

Status: plan, amended after independent review (requirements R1 to R5 below). Code base: `46cbbfde42f90a8570b12f4fb573744e43f4e729`; this plan was first committed as `6dd591973a940cb6faf3394207198994597aa167`. Branch: `fix/f4-current-account`. Risk class (auth, tokens), so `docs/engineering-playbook.md` §2 applies.

## Problem

Disabling a user leaves tokens issued earlier usable until they expire, seven days after sign-in. The route verifiers check signature and expiry. Some handlers also read `users.disabled_at`, others do not, and `assertAuthenticatedRole` returns before that check when scoped access is off. The one piece of code that runs before every HTTP-in route, `signInStepGate` in `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js`, reads no account state.

## Simplest change

One signature check and one `users.disabled_at` read in the existing gate. The signing secret comes from the places the routes already read, and the database goes through the `osi-db-helper` the function nodes already use. No flow edit, table, cache, new module, profile mirror or `deploy.sh` change. `settings.js` is one shared file that both the image package and `deploy.sh` already ship.

Rejected: a check in each handler (157 HTTP-in routes), and a helper in `osi-scope-helper` (needs flow edits, and scoped-off routes must not load that module).

## Review requirements

| | Requirement |
|---|---|
| R1 | Verify the bearer signature and expiry before any account read. Secret precedence as the routes have it, read only, nothing written, no credential logged. No account read for an invalid, expired or absent token. A signed token with an invalid user id gets a generic 401. Require a positive `userId`, not a `username`. No token a protected route accepts may skip the account check. Keep the route checks, the password-step restriction and the public routes. |
| R2 | Query `disabled_at` only, with a bound id. Fall back to `SELECT 1 AS present` only when the column is missing (schema before 0044). Every other database fault answers 503. Load the helper lazily. No table or cache. |
| R3 | A disabled or missing account gets 401 `Unauthorized`, decided before `mustChangePassword` on protected routes. An active account's step token keeps the 403. |
| R4 | `OPTIONS` passes. Sign-in and registration behave as before, including the step rule. Only bearer enforcement changes. Document the scoped-off sign-in limit, the re-enable behaviour and the follow-up for the owner. No flow edits. |
| R5 | Synthetic unit fixtures cover the cases below. `test-local-signin` gives the gate a test-only signing value and restores the environment. The release smoke checks the generic refusal and restores the account in `finally`; hosted CI runs it. Update the account recovery runbook. |

## What the routes accept

Read from both flows profiles and the helper modules on the code base. The gate has to treat every one of these as a signed token, or a route would accept what the gate did not check.

- The header is `Authorization` with the case-sensitive prefix `Bearer `; the rest is trimmed and split at dots. No route reads a token from the query string, a cookie or the body, no custom node registers its own route, and `httpAdminRoot` is `false`.
- The signature is the base64url HMAC-SHA256 of the first segment. `Get Zone Assignments`, `WATERMARK Calibration` and `Auth + Set Zone Assignments` ignore segments after the second.
- The secret is `AUTH_TOKEN_SECRET`, else `JWT_SECRET` (trimmed), else the first non-empty file of `/data/db/osi_auth_token_secret` and `/var/lib/node-red/.node-red/osi_auth_token_secret`. Function nodes read the two variables with `env.get`; no flow, tab or global-config env sets them, so `process.env` gives the same value.
- Expiry is `exp && Date.now() > exp`, `exp` in milliseconds. The watermark routes do not require a `username`.
- Exception: `Disable All Schedules` compares `Date.now() >= exp * 1000`, so it accepts expired tokens. R1 forbids an account read for them, so the gate answers a signed, expired token with 401 on every protected route. This also closes that gap without a flow edit. The wrong unit in the node is a separate follow-up.
- Public routes, which read no token: `POST /auth/login`, `POST /auth/register`, `GET /api/system/features` (the History router answers it before `verifyBearer`, on the exact path only) and `OPTIONS`. The first draft of this plan refused a disabled account's token on `/api/system/features`; that contradicted "keep the public routes".

## Invariant

On every route that requires a bearer token, a token signed by this gateway reaches the route only if it is unexpired and names an existing, enabled account at the time of the request.

## Behaviour after the change

Both scoped-access modes behave the same. "Step rule" is the existing 403 `password_change_required` for a `mustChangePassword` token outside `GET /api/me` and `POST /auth/login`.

| Request | Answer | Account read |
|---|---|---|
| `OPTIONS` | passes | none |
| `POST /auth/login`, `POST /auth/register`, `GET /api/system/features` | step rule, else passes | none |
| Protected route, no token or a signature that does not verify | step rule, else the route answers as before | none |
| Signed but expired, or `userId` not a positive integer | 401 `Unauthorized` | none |
| Signed, account disabled or missing | 401 `Unauthorized` | one |
| Signed, account enabled | step rule, else the route runs | one |
| Account read fails, helper cannot load, or a secret file cannot be read and nothing else verifies | 503 `account_check_unavailable`, one log line | |

## Limits and follow-up for the owner

- With scoped access off, `POST /auth/login` still issues a token to a disabled account. The protected routes refuse it, so the GUI signs in and is signed out on its first request without an explanation. Refusing that sign-in means changing `blocked` in `auth-process-result`, which is outside this change. Follow-up: owner decides.
- This is not revocation. Re-enabling the account makes the same unexpired token work again. Revocation stays in issue #520.
- A database fault refuses every signed-in request on a protected route, including one whose handler reads no database. Recovery is by shell.
- A request is checked when it arrives. An export that passed the gate before the account was disabled runs to its end.
- Helper path `/srv/node-red/node_modules/osi-db-helper`: the path Node-RED resolves for the function nodes. The release smoke maps both helper paths to one directory and cannot show a difference.

## Files

| File | Change |
|---|---|
| `feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js` | signature and account check in the gate |
| `scripts/test-sign-in-step-gate.js` | replaced |
| `scripts/test-local-signin.js` | gate helper becomes asynchronous, with a test-only signing value |
| `scripts/fixtures/release-smoke/cases.js` | disabled-account check inside `sign-in-step-gate` |
| `docs/operations/account-recovery-runbook.md` | "Session compromise" paragraph |

`flows.json`, both profiles, the seed databases, migrations, `deploy.sh`, the GUI and `AGENTS.md` stay unchanged.

## Execution

Stop and report if an output differs from Expected. Only bounded Node unit tests, `git diff --check` and the hygiene scripts run locally.

### Task 1: failing tests

`scripts/test-sign-in-step-gate.js` runs the shipped gate against the seed schema in `node:sqlite`, with tokens signed by a test-only value that `AUTH_TOKEN_SECRET` carries for the duration of each test. The environment is restored afterwards. Cases:

1. The middleware is installed and uses the module's claim name.
2. An active account's step token gets 403 on protected routes and passes on `GET /api/me` and `POST /auth/login`.
3. An unsigned or forged token keeps the step rule and otherwise passes, with no account read.
4. A request without a token passes, with no account read and no secret read.
5. A signed, expired token gets 401 with no account read, including the disable-all path and a step token.
6. A signed token without a positive integer `userId` gets 401 with no account read. One with a `userId` and no `username` is checked.
7. A disabled or missing account gets 401 in both scoped modes, step token or not, also with extra spaces or extra segments.
8. The read is `SELECT disabled_at FROM users WHERE id = ?` with the bound id; disable and enable take effect on the next request.
9. The public routes read nothing and keep the step rule; `/api/system/features/` is protected.
10. `OPTIONS` passes in both modes and reads nothing.
11. Schema before 0044: an existing account passes, a missing one gets 401.
12. Database faults get 503 with one log line that carries no token or secret, including a fault in the fallback read and another missing column.
13. Secret precedence: variables, then the files in order; nothing is written; an unreadable file without another match gets 503; no secret at all passes the request to the route.

In `scripts/test-local-signin.js`, `gateDecision` becomes asynchronous: it sets `AUTH_TOKEN_SECRET` to the test's own signing value, resolves the helper path to the test gateway's database, reads `code` or `message` from the answer, and restores both.

Expected before Task 2: the new cases for 401 and 503 fail because the current gate passes the request on; `test-local-signin` passes.

### Task 2: the gate

Replace the gate block in `settings.js` (from the comment `// Sign-in step gate (httpNodeMiddleware` up to `module.exports = {`) with:

```js
// Sign-in gate (httpNodeMiddleware, runs before every HTTP-in route).
//
// Account state. On every route that asks for a bearer token, a token signed by
// this gateway must be unexpired and name an enabled account: otherwise 401
// Unauthorized. The signature is checked with the secret the routes use before
// anything is read from the database. A token that does not verify is left to
// the route, which refuses it as before. A failed account read answers 503
// account_check_unavailable. Both scoped-access modes. Nothing is cached.
//
// Sign-in step. A token issued while its account must set a new password
// carries the claim mustChangePassword (osi-local-password-reset TOKEN_CLAIM).
// Such a token reaches only GET /api/me and POST /auth/login (where the new
// password is set); every other route answers 403 password_change_required.
//
// Nothing is loaded here at settings time, so the gate cannot fail to load.
const crypto = require('crypto');
const SIGN_IN_STEP_ALLOWED = new Set(['GET /api/me', 'POST /auth/login']);
// Public whatever token comes with them. GET /api/system/features is public
// too, on that exact path only: the History router asks for a token otherwise.
const SIGN_IN_ROUTES = new Set(['POST /auth/login', 'POST /auth/register']);
// The routes' order after AUTH_TOKEN_SECRET and JWT_SECRET.
const AUTH_SECRET_PATHS = [
    '/data/db/osi_auth_token_secret',
    '/var/lib/node-red/.node-red/osi_auth_token_secret'
];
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

// True when a route would accept the token's signature. Read only: a route
// creates a missing secret file, the gate never does. Throws when a secret file
// cannot be read and no other secret verifies, because a route might.
function signedByThisGateway(authorization) {
    if (typeof authorization !== 'string' || !authorization.startsWith('Bearer ')) return false;
    // Some routes ignore segments after the second, so the gate does too.
    const [body, signature] = authorization.slice(7).trim().split('.');
    if (!body || !signature) return false;
    let secret = String(process.env.AUTH_TOKEN_SECRET || process.env.JWT_SECRET || '').trim();
    let readFault = null;
    for (let index = 0; !secret && index < AUTH_SECRET_PATHS.length; index += 1) {
        try {
            secret = String(fs.readFileSync(AUTH_SECRET_PATHS[index], 'utf8') || '').trim();
        } catch (error) {
            if (!error || error.code !== 'ENOENT') readFault = error;
        }
    }
    if (secret) {
        const expected = Buffer.from(crypto.createHmac('sha256', secret).update(body).digest('base64url'));
        const actual = Buffer.from(signature);
        if (actual.length === expected.length && crypto.timingSafeEqual(actual, expected)) return true;
    }
    if (readFault) throw readFault;
    return false;
}

async function accountActive(userId) {
    const osiDb = require(ACCOUNT_DB_HELPER);
    const db = new osiDb.Database('/data/db/farming.db');
    try {
        let row;
        try {
            row = await db.get('SELECT disabled_at FROM users WHERE id = ?', [userId]);
        } catch (error) {
            // A users table from before migration 0044 has no disabled_at
            // column, and so no disabled account.
            if (!/no such column: disabled_at\b/.test(String(error && error.message))) throw error;
            row = await db.get('SELECT 1 AS present FROM users WHERE id = ?', [userId]);
        }
        return Boolean(row) && !row.disabled_at;
    } finally {
        db.close();
    }
}

function signInStepGate(req, res, next) {
    const method = String((req && req.method) || '').toUpperCase();
    if (method === 'OPTIONS') {
        next();
        return;
    }
    const authorization = req && req.headers ? req.headers.authorization : undefined;
    const claims = tokenClaims(authorization) || {};
    const path = String((req && req.path) || '');
    const route = method + ' ' + path.replace(/\/+$/, '');
    const applyStepRule = () => {
        if (claims.mustChangePassword === true && !SIGN_IN_STEP_ALLOWED.has(route)) {
            res.status(403).json({ code: 'password_change_required', message: 'Set a new password to continue.' });
            return;
        }
        next();
    };
    const unauthorized = () => res.status(401).json({ message: 'Unauthorized' });
    const unavailable = (error) => {
        console.error('[osi-sign-in] ERROR account check failed: ' + (error && error.message ? error.message : error));
        res.status(503).json({ code: 'account_check_unavailable', message: 'The account could not be checked. Try again.' });
    };

    if (SIGN_IN_ROUTES.has(route) || (method === 'GET' && path === '/api/system/features')) {
        applyStepRule();
        return;
    }
    let signed;
    try {
        signed = signedByThisGateway(authorization);
    } catch (error) {
        unavailable(error);
        return;
    }
    if (!signed) {
        applyStepRule();
        return;
    }
    const userId = Number(claims.userId);
    const expiresAt = Number(claims.exp || 0);
    if ((expiresAt && Date.now() > expiresAt) || !Number.isSafeInteger(userId) || userId <= 0) {
        unauthorized();
        return;
    }
    accountActive(userId).then((active) => (active ? applyStepRule() : unauthorized()), unavailable);
}
```

Expected: `node --test` on `scripts/test-sign-in-step-gate.js`, `scripts/test-local-signin.js`, `scripts/test-session-refresh.js`, `scripts/test-node-red-admin-root-off.js` and `scripts/test-unlink-stops-cloud-reporting.js` reports no failure.

### Task 3: release smoke

Inside `await test('sign-in-step-gate', ...)` in `scripts/fixtures/release-smoke/cases.js`, after the `ordinary-token` check: set `disabled_at` for the smoke account, check `GET /api/devices` answers 401 with `message: 'Unauthorized'`, clear `disabled_at` in `finally`, then check 200 again. Run `node --check` on the file. The `Release Runtime Smoke` workflow runs the case on Node-RED 3.1.15 and 4.0.9; both jobs must pass before merge.

### Task 4: runbook

Replace the first paragraph under `## Session compromise` in `docs/operations/account-recovery-runbook.md`, then run the slop check on that file and `node scripts/verify-doc-hygiene.js`.

### Task 5: independent verification (not the author of tasks 1 to 4)

Re-run Task 2's tests, `node scripts/verify-profile-parity.js`, `node scripts/verify-flows-size-ratchet.js`, `node scripts/verify-agents-size.js` and `node scripts/verify-doc-hygiene.js`. Check `git diff --stat 46cbbfde4 -- . ':!docs/superpowers'` lists the five files above. Confirm the invariant against every `Authorization` reader on the branch, and the helper path against the pinned Node-RED source. CI also runs `scripts/test-chirpstack-env-file.js`, which evaluates `settings.js`.

## Out of scope

Token revocation (#520), the scoped-off sign-in refusal, the expiry unit in `Disable All Schedules`, per-handler `disabled_at` checks that become redundant, and live or field verification. No gateway is touched by this work.
