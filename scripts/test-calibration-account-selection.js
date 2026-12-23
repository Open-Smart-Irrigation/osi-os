'use strict';
// #893: the periodic calibration lookup and the manual refresh take address and
// token from one account, the newest link, and close the database before the
// request. Runs the shipped bcm2712 nodes on an in-memory users table;
// verify-profile-parity.js covers the bcm2709 copy. The HTTP client is a mock:
// this proves which server a request is addressed to, not that it is delivered.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { DatabaseSync } = require('node:sqlite');

const root = path.resolve(__dirname, '..');
const flows = JSON.parse(fs.readFileSync(
  path.join(root, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'), 'utf8'));
const usersTable = /CREATE TABLE users \([\s\S]*?\n[^\n]*\);/.exec(
  fs.readFileSync(path.join(root, 'database/seed-blank.sql'), 'utf8'))[0];

// Set in every case: calibration must never use an environment value.
const env = {
  CLOUD_SERVER_URL: 'https://env.example.test', CLOUD_SYNC_TOKEN: 'token-env', SYNC_TOKEN: 'token-env-legacy'
};
const OLD = '2026-01-01T00:00:00.000Z';
const NEW = '2026-02-01T00:00:00.000Z';
const account = (name, linkedAt, overrides) => ({
  name, linkedAt, url: `https://${name}.example.test`, token: `token-${name}`, ...overrides
});
const two = [account('a', OLD), account('b', NEW)];

// `to` is the account that must get the only request; without it there is none.
// Accounts are inserted in the order given, so ids ascend.
const cases = [
  { name: 'newest link has the higher id', accounts: two, to: 'b' },
  { name: 'newest link has the lower id', accounts: [account('a', NEW), account('b', OLD)], to: 'a' },
  { name: 'tied link times use the higher id', accounts: [account('a', NEW), account('b', NEW)], to: 'b' },
  { name: 'missing link time sorts last', accounts: [account('a', OLD), account('b', null)], to: 'a' },
  { name: 'single account, address and token trimmed',
    accounts: [account('a', OLD, { url: ' https://a.example.test/ ', token: ' token-a ' })], to: 'a' },
  { name: 'no account', accounts: [] },
  { name: 'newest link has no token', accounts: [two[0], account('b', NEW, { token: null })] },
  { name: 'newest link has an empty token', accounts: [two[0], account('b', NEW, { token: '' })] },
  { name: 'newest link has a blank token', accounts: [two[0], account('b', NEW, { token: ' ' })] },
  { name: 'newest link has a blank address', accounts: [two[0], account('b', NEW, { url: ' ' })] },
  { name: 'newest server refuses', accounts: two, to: 'b', status: 401 },
  { name: 'request throws', accounts: two, to: 'b', fail: 'request' },
  { name: 'query fails', accounts: two, fail: 'query' },
  { name: 'close fails', accounts: two, fail: 'close' }
];

const routes = [
  { name: 'calibration-batch-fetch', method: 'POST', path: '/api/v1/sync/chameleon/calibrations/lookup',
    msg: { payload: { array_ids: ['ARRAY-1'] } },
    expected: ({ to, status = 200, fail }) => {
      if (fail) return { result: null, warnings: [`calibration-batch-fetch failed: ${fail} failed`] };
      if (!to) return { result: null, warnings: [] };
      if (status !== 200) return { result: null, warnings: [`calibration-batch-fetch HTTP ${status}`] };
      return { result: { payload: { from: to } }, warnings: [] };
    } },
  { name: 'chameleon-refresh-fetch', method: 'GET', path: '/api/v1/sync/chameleon/calibrations/ARRAY-1',
    msg: { _refreshArrayId: 'ARRAY-1' },
    expected: ({ to, status = 200, fail }) => {
      const reply = (statusCode, error) => [null, { _refreshArrayId: 'ARRAY-1', payload: { error }, statusCode }];
      if (fail) return { result: reply(502, `fetch failed: ${fail} failed`), warnings: [] };
      if (!to) return { result: reply(503, 'sync not configured'), warnings: [] };
      const _refreshResult = { statusCode: status, payload: { from: to } };
      return { result: [{ _refreshArrayId: 'ARRAY-1', _refreshResult }, null], warnings: [] };
    } }
];

async function run(func, msg, { accounts, status = 200, fail }) {
  const native = new DatabaseSync(':memory:');
  native.exec(usersTable);
  const insert = native.prepare(`INSERT INTO users(username, password_hash, created_at, auth_mode, server_linked_at, server_url, server_sync_token)
    VALUES (?, 'x', ?, 'server', ?, ?, ?)`);
  for (const row of accounts) insert.run(row.name, OLD, row.linkedAt, row.url, row.token);
  const events = [], requests = [], warnings = [];
  const errorFor = (step) => (fail === step ? new Error(step + ' failed') : null);
  class Database {
    all(sql, params, callback) {
      events.push('query');
      const error = errorFor('query');
      callback(error, error ? undefined : native.prepare(sql).all(...params));
    }
    close(callback) { events.push('close'); callback(errorFor('close')); }
  }
  const osiCloudHttp = {
    async requestJsonIpv4({ method, url, headers, payload }) {
      events.push('request');
      requests.push({ method, url, authorization: headers.Authorization, payload });
      if (fail === 'request') throw errorFor('request');
      return { statusCode: status, payload: { from: new URL(url).hostname.split('.')[0] } };
    }
  };
  try {
    const result = await new Function('msg', 'node', 'env', 'osiDb', 'osiCloudHttp', func)(
      msg, { warn: (text) => warnings.push(text) }, { get: (key) => env[key] }, { Database }, osiCloudHttp);
    return { events, requests, result, warnings };
  } finally {
    native.close();
  }
}

for (const route of routes) {
  const { func } = flows.find((node) => node.name === route.name);
  for (const scenario of cases) {
    test(`${route.name}: ${scenario.name}`, async () => {
      const { to } = scenario;
      assert.deepEqual(await run(func, structuredClone(route.msg), scenario), {
        events: to ? ['query', 'close', 'request'] : ['query', 'close'],
        requests: to ? [{ method: route.method, url: `https://${to}.example.test${route.path}`,
          authorization: `Bearer token-${to}`, payload: route.msg.payload }] : [],
        ...route.expected(scenario)
      });
    });
  }
}
