'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const share = '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share';
const flows = require(share + '/flows.json');
const loader = require(share + '/node-red/osi-lib');

function worker(id) {
  const warnings = [], logs = [], errors = [];
  const flow = new Map(), context = new Map();
  const env = new Map([['DEVICE_EUI', '0016C001F1000001'], ['DEVICE_EUI_CONFIDENCE', 'provisional']]);
  const state = { linked: false, failure: null, ticks: 0 };
  const replication = {
    journalModuleEnabled: async () => true,
    async runReplicationTick() {
      state.ticks++;
      if (state.failure) throw state.failure;
      return { capability_state: 'enabled' };
    }
  };
  const lib = { ...loader, require(name) {
    if (name === 'installation') return { ok: true, value: { gatewayWorkBlocked: () => false } };
    if (name === 'journal-replication') return { ok: true, value: replication };
    throw Error(name);
  } };
  class Database {
    all(sql, params, cb) { cb(null, state.linked ? [{}] : []); }
    close(cb) { cb(); }
  }
  const node = { id, warn: x => warnings.push(x), log: x => logs.push(x), error: x => errors.push(x) };
  const fn = new Function('msg', 'node', 'flow', 'context', 'env', 'global', 'osiLib', 'osiDb', 'osiCloudHttp',
    flows.find(f => f.id === id).func);
  const tick = () => fn({}, node, flow, context, env, { get: () => ({ existsSync: () => false }) }, lib, { Database }, {});
  return { warnings, logs, errors, tick, flow, env, state };
}

const identityWait = 'Gateway identity is not ready yet. Wait for ChirpStack gateway detection before syncing.';
for (const [id, warning] of [
  ['sync-pending-build', 'Sync pending build failed: ' + identityWait],
  ['sync-outbox-build', 'Sync outbox build failed: ' + identityWait],
  ['journal-v2-replication-worker', 'Journal V2 replication waiting for a linked cloud account and stable gateway identity']
]) {
  test(id + ' logs entry, reminders, one recovery and immediate re-entry', async t => {
    t.mock.timers.enable({ apis: ['Date'], now: 1000000 });
    const w = worker(id);
    for (let i = 0; i < 110; i++) {
      await w.tick();
      assert.equal(w.warnings.length, 1 + Math.floor(i / 30), 'tick ' + i);
      if (id.startsWith('sync-')) {
        const last = w.flow.get('sync_state').lastError;
        assert.equal(last.message, identityWait);
        assert.equal(last.statusCode, 503);
        assert.equal(last.at, new Date().toISOString());
      }
      t.mock.timers.tick(30000);
    }
    assert.deepEqual(w.warnings, Array(4).fill(warning));
    if (id.startsWith('sync-')) w.env.set('DEVICE_EUI_CONFIDENCE', 'authoritative');
    else w.state.linked = true;
    await w.tick();
    await w.tick();
    assert.equal(w.logs.length, 1);
    w.env.set('DEVICE_EUI_CONFIDENCE', 'provisional');
    w.state.linked = false;
    await w.tick();
    assert.equal(w.warnings.length, 5);
    assert.deepEqual(w.errors, []);
  });
}

test('Journal waits quietly for first activation but still probes and reports other errors', async () => {
  const w = worker('journal-v2-replication-worker');
  w.state.linked = true;
  w.state.failure = Object.assign(Error('waiting for activation'), { code: 'workspace_not_linked', retryable: true });
  await w.tick();
  await w.tick();
  assert.equal(w.warnings.length, 1);
  w.state.failure = Object.assign(Error('network'), { retryable: true });
  await w.tick();
  await w.tick();
  assert.equal(w.warnings.length, 3);
  w.state.failure = Error('workspace link lost');
  await w.tick();
  assert.equal(w.errors.length, 1);
  assert.equal(w.logs.length, 0);
  w.state.failure = null;
  await w.tick();
  assert.equal(w.logs.length, 1);
  assert.equal(w.state.ticks, 6);
});

test('outbox delivery logs only the status, suppresses repeats and resets on success', async () => {
  const warnings = [], logs = [];
  const node = { warn: text => warnings.push(text), log: text => logs.push(text) };
  const flow = new Map(), context = new Map();
  const mark = new Function('msg', 'node', 'flow', 'context', 'osiLib',
    flows.find(f => f.id === 'sync-outbox-mark').func);
  for (const statusCode of [403, 403, 0, 0, 200, 200, 0]) {
    await mark({ statusCode, payload: { error: 'private detail' } }, node, flow, context, loader);
  }
  assert.deepEqual(warnings, ['HTTP 403', 'no connection', 'no connection'].map(text => 'Outbox delivery failed: ' + text));
  assert.deepEqual(logs, ['Wait ended: Outbox delivery failed: no connection']);
});
