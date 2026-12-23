'use strict';
// #893: the periodic calibration lookup and the manual refresh use the account
// that sync-outbox-build uses, the newest link, and never an older one.
// Runs the shipped nodes of both profiles on an in-memory users table. The
// cloud servers are in-process mocks, so nothing here opens a connection.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { DatabaseSync } = require('node:sqlite');

const root = path.resolve(__dirname, '..');
const usersTable = /CREATE TABLE users \([\s\S]*?\n[^\n]*\);/.exec(
  fs.readFileSync(path.join(root, 'database/seed-blank.sql'), 'utf8'))[0];

const OLD = '2026-01-01T00:00:00.000Z';
const NEW = '2026-02-01T00:00:00.000Z';
const account = (name, linkedAt, overrides) => ({
  username: name, server_linked_at: linkedAt, auth_mode: 'server',
  server_url: `https://${name}.example.test`, server_sync_token: `token-${name}`, ...overrides
});

// `to` names the mock that must receive the only request; null means no request.
// Accounts are inserted in the order given, so ids ascend.
const cases = [
  { name: 'newest link has the higher id', accounts: [account('a', OLD), account('b', NEW)], to: 'b' },
  { name: 'newest link has the lower id', accounts: [account('a', NEW), account('b', OLD)], to: 'a' },
  { name: 'tied link times: higher id', accounts: [account('a', NEW), account('b', NEW)], to: 'b' },
  { name: 'missing link time sorts last', accounts: [account('a', null), account('b', OLD), account('c', null)], to: 'b' },
  { name: 'single account', accounts: [account('a', OLD)], to: 'a' },
  { name: 'trailing slash and spaces in the address', accounts: [account('a', OLD, { server_url: ' https://a.example.test/ ' })], to: 'a' },
  { name: 'no account', accounts: [], to: null },
  { name: 'only an unlinked account', accounts: [account('a', null, { auth_mode: 'local', server_url: null, server_sync_token: null })], to: null },
  { name: 'newest link has no token', accounts: [account('a', OLD), account('b', NEW, { server_sync_token: null })], to: null },
  { name: 'newest link has an empty token', accounts: [account('a', OLD), account('b', NEW, { server_sync_token: '' })], to: null },
  { name: 'newest link has a blank token', accounts: [account('a', OLD), account('b', NEW, { server_sync_token: ' ' })], to: null },
  { name: 'newest link has a blank address', accounts: [account('a', OLD), account('b', NEW, { server_url: ' ' })], to: null },
  { name: 'newest server refuses', accounts: [account('a', OLD), account('b', NEW)], to: 'b', status: 401 },
  // Existing environment fallback, as in sync-outbox-build: it fills in a
  // missing token but does not bring an older account back.
  { name: 'newest link has no token, environment token', accounts: [account('a', OLD), account('b', NEW, { server_sync_token: null })],
    env: { CLOUD_SYNC_TOKEN: 'token-env' }, to: 'b', token: 'token-env' },
  { name: 'no account, environment server', accounts: [], env: { CLOUD_SERVER_URL: 'https://env.example.test', CLOUD_SYNC_TOKEN: 'token-env' }, to: 'env' }
];

const paths = [
  { name: 'calibration-batch-fetch', method: 'POST', path: '/api/v1/sync/chameleon/calibrations/lookup',
    msg: () => ({ payload: { array_ids: ['ARRAY-1'] } }),
    check(result, { reply, ok }) {
      if (ok) assert.deepEqual(result.payload, reply);
      else assert.equal(result, null);
    } },
  { name: 'chameleon-refresh-fetch', method: 'GET', path: '/api/v1/sync/chameleon/calibrations/ARRAY-1',
    msg: () => ({ _refreshArrayId: 'ARRAY-1' }),
    check(result, { reply, status }) {
      if (reply) {
        assert.equal(result[1], null);
        assert.deepEqual(result[0]._refreshResult, { statusCode: status, payload: reply });
      } else {
        assert.equal(result[0], null);
        assert.equal(result[1].statusCode, 503);
        assert.deepEqual(result[1].payload, { error: 'sync not configured' });
      }
    } }
];

async function run(func, msg, { accounts, env = {}, status = 200 }) {
  const native = new DatabaseSync(':memory:');
  native.exec(usersTable);
  for (const row of accounts) {
    native.prepare(`INSERT INTO users(username, password_hash, created_at, server_linked_at, auth_mode, server_url, server_sync_token)
      VALUES (?, 'x', ?, ?, ?, ?, ?)`)
      .run(row.username, OLD, row.server_linked_at, row.auth_mode, row.server_url, row.server_sync_token);
  }
  const mocks = Object.fromEntries(['a', 'b', 'c', 'env'].map((name) => [name, []]));
  const osiCloudHttp = {
    async requestJsonIpv4(request) {
      const url = new URL(request.url);
      const name = Object.keys(mocks).find((key) => url.origin === `https://${key}.example.test`);
      assert.ok(name, 'request to an unknown server: ' + request.url);
      mocks[name].push({ method: request.method, path: url.pathname, authorization: request.headers.Authorization, payload: request.payload });
      return { statusCode: status, payload: { from: name } };
    }
  };
  let open = 0;
  class Database {
    constructor() { open++; }
    all(sql, params, callback) {
      let rows;
      try { rows = native.prepare(sql).all(...params); } catch (error) { callback(error); return; }
      callback(null, rows);
    }
    close(callback) { open--; callback(); }
  }
  const warnings = [];
  const result = await new Function('msg', 'node', 'env', 'osiDb', 'osiCloudHttp', func)(
    msg, { warn: (text) => warnings.push(text) }, { get: (key) => env[key] }, { Database }, osiCloudHttp);
  native.close();
  assert.equal(open, 0, 'database handle left open');
  return { result, mocks, warnings };
}

for (const profile of ['bcm2712', 'bcm2709']) {
  const flows = JSON.parse(fs.readFileSync(
    path.join(root, `conf/full_raspberrypi_bcm27xx_${profile}/files/usr/share/flows.json`), 'utf8'));
  for (const route of paths) {
    const { func } = flows.find((node) => node.name === route.name);
    for (const scenario of cases) {
      test(`${profile} ${route.name}: ${scenario.name}`, async () => {
        const msg = route.msg();
        const sent = msg.payload;
        const { result, mocks, warnings } = await run(func, msg, scenario);
        const expected = { a: [], b: [], c: [], env: [] };
        if (scenario.to) {
          expected[scenario.to].push({ method: route.method, path: route.path,
            authorization: 'Bearer ' + (scenario.token || 'token-' + scenario.to), payload: sent });
        }
        assert.deepEqual(mocks, expected);
        const status = scenario.status || 200;
        route.check(result, { reply: scenario.to && { from: scenario.to }, status, ok: scenario.to && status === 200 });
        assert.deepEqual(warnings, status === 200 || route.method === 'GET' ? [] : ['calibration-batch-fetch HTTP ' + status]);
      });
    }
    test(`${profile} ${route.name}: same selection rule as sync-outbox-build`, () => {
      const rule = (code) => /FROM users WHERE [^"]*? LIMIT 1/.exec(code)[0];
      assert.equal(rule(func), rule(flows.find((node) => node.id === 'sync-outbox-build').func));
    });
  }
}
