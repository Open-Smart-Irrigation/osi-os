const fs = require('fs');

if (process.env.OSI_NODE_RED_STARTUP_WARNING) {
    console.warn('[node-red.init] ' + process.env.OSI_NODE_RED_STARTUP_WARNING);
}

// Runtime config precedence:
// 1. node-red.init exports UCI values first.
// 2. node-red.init falls back per key to /srv/node-red/.chirpstack.env.
// 3. This loader fills only still-missing non-identity keys for non-procd starts.
const chirpstackEnvPath = '/srv/node-red/.chirpstack.env';
const protectedKeys = new Set([
    'DEVICE_EUI',
    'DEVICE_EUI_SOURCE',
    'DEVICE_EUI_CONFIDENCE',
    'DEVICE_EUI_LAST_VERIFIED_AT',
    'LINK_GATEWAY_DEVICE_EUI',
    // node-red.init exports it empty on an unlinked gateway (#766); the env
    // file must never refill it and bring cloud reporting back.
    'DEVICE_MQTT_PASSWORD'
]);

function loadChirpstackEnvFile(filePath) {
    if (!fs.existsSync(filePath)) return;
    const lines = fs.readFileSync(filePath, 'utf8').split(/\r?\n/);
    for (const line of lines) {
        const trimmed = line.trim();
        if (!trimmed || trimmed.startsWith('#')) continue;
        const equalsIndex = trimmed.indexOf('=');
        if (equalsIndex <= 0) continue;
        const key = trimmed.slice(0, equalsIndex).trim();
        let value = trimmed.slice(equalsIndex + 1).trim();
        value = value.replace(/^['"]|['"]$/g, '');
        if (!key || protectedKeys.has(key)) continue;
        if (process.env[key]) continue;
        process.env[key] = value;
        if (process.env.LOG_CHIRPSTACK_ENV_LOADS === '1') {
            console.log(`[settings] loaded ${key} from .chirpstack.env`);
        }
    }
}

loadChirpstackEnvFile(chirpstackEnvPath);

// Read-only check of the farm database (NEW-15), started here in a child
// process beside the flows, which do not wait for it. It reports only. If it
// cannot load, Node-RED still starts and osi-db-helper starts the check at
// its first connection.
try {
    require('/srv/node-red/osi-db-helper/startup').check();
} catch (error) {
    console.error('[osi-db-startup] ERROR farm database start-up check did not run: ' + (error && error.message ? error.message : error));
}

// One-time refresh of local sessions after the sign-in update
// (osi-local-password-reset refreshSessionsOnce: it replaces the local session
// secret once, only when an account still needs the sign-in step, and records a
// marker in /data/db). It runs beside start-up, like the database check above,
// and never stops or delays Node-RED starting.
try {
    require('/srv/node-red/osi-local-password-reset').refreshSessionsOnce({
        fs,
        execFile: require('child_process').execFile,
        crypto: require('crypto'),
        env: process.env,
        warn: (message) => console.warn('[osi-sign-in] ' + message),
    }).then((refresh) => {
        if (refresh && refresh.message) console.log('[osi-sign-in] ' + refresh.message);
    }).catch((error) => {
        console.error('[osi-sign-in] ERROR session refresh failed: ' + (error && error.message ? error.message : error));
    });
} catch (error) {
    console.error('[osi-sign-in] ERROR session refresh did not run: ' + (error && error.message ? error.message : error));
}

// Sign-in gate (httpNodeMiddleware, runs before every HTTP-in route).
//
// Account state. On every route that asks for a bearer token, a token signed by
// this gateway must be unexpired, carry a numeric iat, name an enabled account,
// and have been issued at or after users.updated_at: otherwise 401 Unauthorized.
// The signature is checked with the secret the routes use before anything is
// read from the database. A token that does not verify is left to the route,
// which refuses it as before. A failed account read answers 503
// account_check_unavailable. A null, unparseable, or future updated_at logs one
// warning per account per process and skips only the timestamp check.
// The Set suppresses repeat logs only. Both modes recheck every request.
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

// Parse users.updated_at as UTC in SQLite CURRENT_TIMESTAMP (YYYY-MM-DD HH:MM:SS)
// or ISO UTC (...T...Z) form. Returns epoch milliseconds, or null when missing
// or unparseable (never falls back to local time).
function parseUpdatedAtUtc(value) {
    if (typeof value !== 'string') return null;
    const trimmed = value.trim();
    const match = /^(\d{4})-(\d{2})-(\d{2})(?: |T)(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z)?$/.exec(trimmed);
    if (!match) return null;
    const hasT = trimmed[10] === 'T';
    const hasZ = match[8] === 'Z';
    if (hasT !== hasZ) return null;
    const year = Number(match[1]);
    const month = Number(match[2]);
    const day = Number(match[3]);
    const hour = Number(match[4]);
    const minute = Number(match[5]);
    const second = Number(match[6]);
    const ms = match[7] ? Number(match[7].padEnd(3, '0').slice(0, 3)) : 0;
    const epochMs = Date.UTC(year, month - 1, day, hour, minute, second, ms);
    const check = new Date(epochMs);
    if (
        check.getUTCFullYear() !== year ||
        check.getUTCMonth() !== month - 1 ||
        check.getUTCDate() !== day ||
        check.getUTCHours() !== hour ||
        check.getUTCMinutes() !== minute ||
        check.getUTCSeconds() !== second
    ) {
        return null;
    }
    return epochMs;
}

const warnedAccountIds = new Set();

async function accountActive(userId, issuedAt) {
    const osiDb = require(ACCOUNT_DB_HELPER);
    const db = new osiDb.Database('/data/db/farming.db');
    try {
        let row;
        let hasUpdatedAt = true;
        try {
            row = await db.get('SELECT disabled_at, updated_at FROM users WHERE id = ?', [userId]);
        } catch (error) {
            // A users table from before migration 0044 has no disabled_at
            // column, and so no disabled account.
            if (!/no such column: disabled_at\b/.test(String(error && error.message))) throw error;
            try {
                row = await db.get('SELECT updated_at FROM users WHERE id = ?', [userId]);
            } catch (fallbackError) {
                if (!/no such column: updated_at\b/.test(String(fallbackError && fallbackError.message))) throw fallbackError;
                hasUpdatedAt = false;
                row = await db.get('SELECT 1 AS present FROM users WHERE id = ?', [userId]);
            }
        }
        if (!row || row.disabled_at) return false;
        if (!hasUpdatedAt) return true;
        const updatedAtMs = parseUpdatedAtUtc(row.updated_at);
        if (updatedAtMs === null || updatedAtMs > Date.now()) {
            if (!warnedAccountIds.has(userId)) {
                warnedAccountIds.add(userId);
                const reason = updatedAtMs === null ? 'missing or unparseable' : 'future';
                console.warn('[osi-sign-in] WARN account ' + userId + ' has ' + reason + ' updated_at; skipping session freshness check');
            }
            return true;
        }
        return issuedAt >= updatedAtMs;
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
    const issuedAt = claims.iat;
    const expiresAt = Number(claims.exp || 0);
    if (
        (expiresAt && Date.now() > expiresAt) ||
        !Number.isSafeInteger(userId) || userId <= 0 ||
        typeof issuedAt !== 'number' || !Number.isFinite(issuedAt) || issuedAt <= 0
    ) {
        unauthorized();
        return;
    }
    accountActive(userId, issuedAt).then((active) => (active ? applyStepRule() : unauthorized()), unavailable);
}

module.exports = {
    flowFile: "flows.json",
    userDir: "/srv/node-red",
    uiPort: process.env.PORT || 1880,

    // Editor/admin API closed by default: an unauthenticated visitor on the
    // shared :1880 listener could otherwise deploy a function node and run
    // code as the gateway's (root) service account. httpAdminRoot: false
    // disables the editor and the /flows, /settings, /nodes admin routes
    // while leaving HTTP-node product routes and httpStatic/httpStaticRoot
    // below untouched on the same listener. Do NOT set uiHost: that would
    // bind the whole listener to loopback and remove LAN access to /gui and
    // /api for every farmer browser on the shared port. Re-enabling the
    // editor for field repair is a deliberate shell/deploy-path operation
    // (see AGENTS.md "Security"), not a config default. Durable per-device
    // adminAuth is a tracked follow-up (see PR body / consult Q3).
    httpAdminRoot: false,

    // Serve React GUI at /gui path
    httpStatic: '/usr/lib/node-red/gui',
    httpStaticRoot: '/gui',

    // Every HTTP-in route passes the sign-in gate first (see above).
    httpNodeMiddleware: signInStepGate,

    mqttReconnectTime: 15000,
    serialReconnectTime: 15000,
    debugMaxLength: 1000,

    functionExternalModules: true,

    functionGlobalContext: {
        os: require('os'),
        fs: require('fs'),
        cp: require('child_process'),
    },

    exportGlobalContextKeys: false,

    logging: {
        console: {
            level: "info",
            metrics: false,
            audit: false
        }
    },

    editorTheme: {
        projects: {
            enabled: false
        }
    }
};
