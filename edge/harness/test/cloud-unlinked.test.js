'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const {
  UNLINKED_CLOUD_BROKER_URL,
  isUnlinkedCloudConnect,
  applyCloudBrokerConnectRule,
  assertNoCloudDial,
} = require('../lib/cloud-unlinked');

test('blank or whitespace password applies #766 unlinked rule and strips retained credentials', () => {
  for (const password of ['', '   ', null, undefined]) {
    const env = { DEVICE_EUI: '0016C001F1000001' };
    const broker = { id: 'ec43625ea99685a6', clientid: 'device_${DEVICE_EUI}' };
    const credentials = {};
    const connect = {
      eui: '0016C001F1000001',
      password,
      previous: { eui: '0016C001F1000002', password: 'synthetic-previous' },
    };
    assert.equal(isUnlinkedCloudConnect(connect), true);
    const res = applyCloudBrokerConnectRule({
      env,
      broker,
      brokerId: broker.id,
      credentials,
      connect,
      cloudUrl: 'mqtt://127.0.0.1:18830',
    });
    assert.equal(res.unlinked, true);
    assert.equal(env.OSI_CLOUD_BROKER_URL, UNLINKED_CLOUD_BROKER_URL);
    assert.equal(env.OSI_CLOUD_BROKER_AUTOCONNECT, 'false');
    assert.equal(Object.prototype.hasOwnProperty.call(credentials, broker.id), false);
    assert.equal(broker.clientid, 'device_0016C001F1000001');
  }
});

test('non-blank password keeps cloud broker URL, autoconnect true, and credentials', () => {
  const env = {};
  const broker = { id: 'ec43625ea99685a6', clientid: 'device_${DEVICE_EUI}' };
  const credentials = {};
  const connect = {
    eui: '0016C001F1000001',
    password: 'synthetic-current',
    previous: { eui: '0016C001F1000002', password: 'synthetic-previous' },
  };
  assert.equal(isUnlinkedCloudConnect(connect), false);
  const res = applyCloudBrokerConnectRule({
    env,
    broker,
    brokerId: broker.id,
    credentials,
    connect,
    cloudUrl: 'mqtt://127.0.0.1:18830',
  });
  assert.equal(res.unlinked, false);
  assert.equal(env.OSI_CLOUD_BROKER_URL, 'mqtt://127.0.0.1:18830');
  assert.equal(env.OSI_CLOUD_BROKER_AUTOCONNECT, 'true');
  assert.deepEqual(credentials[broker.id], { user: '0016C001F1000001', password: 'synthetic-current' });
});

test('assertNoCloudDial passes only with zero dials, zero packets, and no unlinked.invalid NET_REFUSED', () => {
  assert.doesNotThrow(() => assertNoCloudDial({ dialAttempts: 0, packets: [], logs: [] }));
  assert.doesNotThrow(() => assertNoCloudDial({ dialAttempts: 0, packets: [], logs: [{ level: 'info', msg: 'started' }] }));
  assert.throws(() => assertNoCloudDial({ dialAttempts: 1, packets: [], logs: [] }), /unlinked backend dialed cloud broker/);
  assert.throws(() => assertNoCloudDial({ dialAttempts: 0, packets: [{ cmd: 'connect' }], logs: [] }), /unlinked backend dialed cloud broker/);
  assert.throws(
    () => assertNoCloudDial({ dialAttempts: 0, packets: [], logs: [{ level: 'NET_REFUSED', msg: 'dns:unlinked.invalid' }] }),
    /unlinked Node-RED attempted cloud dial/
  );
});
