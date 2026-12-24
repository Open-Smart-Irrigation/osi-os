'use strict';

// Mirror node-red.init (#766): an unlinked gateway (blank DEVICE_MQTT_PASSWORD)
// never dials a cloud broker, drops stored cloud broker credentials, and sets
// OSI_CLOUD_BROKER_AUTOCONNECT=false with the RFC 6761 unlinked URL.
const UNLINKED_CLOUD_BROKER_URL = 'wss://unlinked.invalid/mqtt';

function isUnlinkedCloudConnect(connect) {
  return Boolean(connect && !String(connect.password ?? '').trim());
}

function applyCloudBrokerConnectRule({ env, broker, brokerId, credentials, connect, cloudUrl }) {
  env.OSI_CLOUD_BROKER_URL = cloudUrl;
  env.OSI_CLOUD_BROKER_AUTOCONNECT = 'true';
  env.DEVICE_MQTT_PASSWORD = 'synthetic';
  if (connect) {
    env.DEVICE_EUI = connect.eui;
    env.DEVICE_MQTT_PASSWORD = connect.password;
    if (connect.previous) {
      broker.clientid = 'device_' + connect.previous.eui;
      credentials[brokerId] = { user: connect.previous.eui, password: connect.previous.password };
    }
  }
  const eui = env.DEVICE_EUI;
  const password = env.DEVICE_MQTT_PASSWORD;
  if (!connect || eui) broker.clientid = 'device_' + eui;
  if (isUnlinkedCloudConnect(connect)) {
    env.OSI_CLOUD_BROKER_URL = UNLINKED_CLOUD_BROKER_URL;
    env.OSI_CLOUD_BROKER_AUTOCONNECT = 'false';
    delete credentials[brokerId];
    return { unlinked: true };
  }
  if (!connect || (eui && password)) {
    credentials[brokerId] = { user: eui, password };
  }
  return { unlinked: false };
}

function assertNoCloudDial({ dialAttempts = 0, packets = [], logs = [] }) {
  if (dialAttempts > 0 || packets.length > 0) {
    throw new Error(`unlinked backend dialed cloud broker: ${dialAttempts} dial(s), ${packets.length} packet(s)`);
  }
  const refused = logs.filter((l) => l && l.level === 'NET_REFUSED' && String(l.msg || '').includes('unlinked.invalid'));
  if (refused.length > 0) {
    throw new Error('unlinked Node-RED attempted cloud dial: ' + refused.map((l) => l.msg).join(', '));
  }
}

module.exports = {
  UNLINKED_CLOUD_BROKER_URL,
  isUnlinkedCloudConnect,
  applyCloudBrokerConnectRule,
  assertNoCloudDial,
};
