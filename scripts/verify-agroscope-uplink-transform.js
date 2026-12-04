#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const transformPath = path.join(
  __dirname,
  '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/agroscope_uplink_transform.js'
);

const { toAgroscopeUplink } = require(transformPath);

const flowPath = path.join(
  __dirname,
  '../conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'
);
const deployPath = path.join(__dirname, '../deploy.sh');
const nodeRedInitPath = path.join(
  __dirname,
  '../feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init'
);

const rawPayload = Buffer.from('0d3e0001', 'hex');
const dendroUplink = {
  deviceInfo: {
    devEui: 'a840413a10601d75',
    deviceProfileName: 'OSI Dragino LSN50',
  },
  time: '2026-07-07T09:48:32.101+02:00',
  fPort: 2,
  data: rawPayload.toString('base64'),
  object: {
    BatV: 3.39,
    ADC_CH0V: 1.234,
    Work_mode: 'IIC',
  },
};

assert.deepStrictEqual(toAgroscopeUplink(dendroUplink), {
  topic: 'OSI_dendro/A840413A10601D75/uplink',
  payload: {
    DevEUI_uplink: {
      Time: '2026-07-07T09:48:32.101+02:00',
      DevEUI: 'A840413A10601D75',
      FPort: '2',
      payload_hex: '0d3e0001',
      payload: {
        Bat_V: 3.39,
        VDC_intput_V: 1.234,
      },
    },
  },
});

const untimedDendroUplink = JSON.parse(JSON.stringify(dendroUplink));
delete untimedDendroUplink.time;
assert.strictEqual(
  toAgroscopeUplink(untimedDendroUplink),
  null,
  'dendrometer uplinks without ChirpStack time are dropped'
);

assert.strictEqual(
  toAgroscopeUplink({
    deviceInfo: {
      devEui: '70b3d57ed006abcd',
      deviceProfileName: 'OSI Aqua-Scope LoRain',
    },
    time: '2026-07-07T09:49:00.000+02:00',
    fPort: 10,
    data: Buffer.from('060100cd', 'hex').toString('base64'),
    object: { rain_mm_delta: 1.5 },
  }),
  null
);

assert.strictEqual(
  toAgroscopeUplink({
    deviceInfo: {
      devEui: 'a840413a1060cafe',
      deviceProfileName: 'OSI Dragino LSN50',
    },
    time: '2026-07-07T09:50:00.000+02:00',
    fPort: 2,
    data: Buffer.from('01020304', 'hex').toString('base64'),
    object: {
      Chameleon_Payload_Version: 1,
      ADC_CH0V: 1.111,
      BatV: 3.42,
    },
  }),
  null,
  'Chameleon payloads share the LSN50 profile but must not be forwarded as dendrometers'
);

// Chameleon V3 (IM6) frame, FPort 2, MOD3, 41 bytes. A profile whose codec predates V3
// decodes it as stock MOD3 (no Chameleon keys, BatV from byte 11); that must not be
// forwarded as a dendrometer uplink. The object below is that codec's real output
// (codecs/dragino_lsn50_decoder.js at b0bbf796, see verify-lsn50-chameleon-codec.js).
const V3_FRAME = [
  0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21, 0x03, 0x20, 0x07, 0xc3,
  0x00, 0x04, 0x4c, 0x98, 0x96, 0x7f, 0x01, 0x8b, 0x50,
  0x00, 0x04, 0xb0, 0x98, 0x96, 0x7f, 0x01, 0x8f, 0x38,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1, 0x07, 0x27, 0x10
];
assert.strictEqual(V3_FRAME.length, 41);
const oldCodecV3Object = {
  Digital_IStatus: 'L', EXTI_Trigger: 'FALSE', Door_status: 'OPEN', Work_mode: '3ADC+IIC',
  ADC_CH0V: 1.01, ADC_CH1V: 2.02, ADC_CH4V: 3.03, BatV: 19.5, TempC_SHT: 845.1, Hum_SHT: 819.9, Node_type: 'LSN50'
};
const v3Uplink = (frame, object, fPort = 2) => ({
  deviceInfo: { devEui: 'a840413a10601d75', deviceProfileName: 'OSI Dragino LSN50' },
  time: '2026-12-01T09:00:00.000+02:00',
  fPort,
  data: Buffer.from(frame).toString('base64'),
  object,
});
assert.strictEqual(
  toAgroscopeUplink(v3Uplink(V3_FRAME, oldCodecV3Object)),
  null,
  'a V3 frame decoded by a pre-V3 codec is not forwarded as a dendrometer uplink'
);
assert.strictEqual(
  toAgroscopeUplink(v3Uplink(V3_FRAME.concat([0, 0, 0]), oldCodecV3Object)),
  null,
  'a longer V3 frame is not forwarded either'
);
assert.strictEqual(
  toAgroscopeUplink(v3Uplink(V3_FRAME.map((byte, index) => (index === 6 ? 0x8b : byte)), oldCodecV3Object)),
  null,
  'a V3 frame with the door and interrupt bits of byte 6 set is not forwarded either'
);
assert.strictEqual(
  toAgroscopeUplink(v3Uplink(V3_FRAME, { ADC_CH0V: 1.01, BatV: 3.3, Chameleon_Payload_Version: 3 })),
  null,
  'a V3 frame read by the V3 codec stays excluded'
);
for (const [label, uplink] of [
  ['a V3-tagged frame of 40 bytes is a stock frame', v3Uplink(V3_FRAME.slice(0, 40), { ADC_CH0V: 1.01, BatV: 19.5 })],
  ['the same bytes on another FPort', v3Uplink(V3_FRAME, oldCodecV3Object, 3)],
  ['a stock MOD3 frame', v3Uplink([0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x12, 0x34, 0x00, 0x00, 0x21], { ADC_CH0V: 1.01, BatV: 3.3 })],
]) {
  const forwarded = toAgroscopeUplink(uplink);
  assert.ok(forwarded && forwarded.topic === 'OSI_dendro/A840413A10601D75/uplink', label + ' is still forwarded');
}

const flows = JSON.parse(fs.readFileSync(flowPath, 'utf8'));
const findNode = (id) => flows.find((node) => node && node.id === id);
const localUplink = findNode('e73a11a2a36aab22');
const forwardFn = findNode('agroscope-forward-fn');
const mqttOut = findNode('agroscope-mqtt-out');
const broker = findNode('agroscope-mqtt-broker');
const agroscopeInboundNodes = flows.filter((node) => node && node.type === 'mqtt in' && (
  node.broker === 'agroscope-mqtt-broker'
    || /agroscope|ags\//i.test(String(node.name || '') + ' ' + String(node.topic || ''))
    || /actuator/i.test(String(node.topic || ''))
));

assert.ok(localUplink, 'local ChirpStack uplink node exists');
assert.strictEqual(localUplink.topic, 'application/+/device/+/event/up');
assert.ok(
  Array.isArray(localUplink.wires) && Array.isArray(localUplink.wires[0]) && localUplink.wires[0].includes('agroscope-forward-fn'),
  'local uplink node fans out to the Agroscope forward branch'
);

assert.ok(forwardFn, 'Agroscope forward function exists');
assert.match(forwardFn.func, /AGROSCOPE_FORWARD_ENABLED/, 'forward branch is opt-in gated');
assert.match(forwardFn.func, /deviceProfileName/, 'forward branch has a deviceProfileName guard');
assert.ok(
  forwardFn.func.includes("osiLib.require('agroscope-uplink-transform')"),
  'forward branch loads the pure transform via osi-lib'
);
assert.ok(
  (forwardFn.libs || []).some((lib) => lib && lib.var === 'osiLib' && lib.module === 'osi-lib'),
  'forward node declares osiLib in libs'
);
assert.match(forwardFn.func, /toAgroscopeUplink/, 'forward branch calls toAgroscopeUplink');

assert.ok(mqttOut, 'Agroscope MQTT-out node exists');
assert.strictEqual(mqttOut.broker, 'agroscope-mqtt-broker');
assert.strictEqual(mqttOut.qos, '1');

assert.ok(broker, 'Agroscope MQTT broker config exists');
assert.strictEqual(broker.broker, '127.0.0.1');
assert.strictEqual(broker.port, '1883');
assert.strictEqual(broker.usetls, false);
assert.deepStrictEqual(
  agroscopeInboundNodes.map((node) => ({ id: node.id, name: node.name, topic: node.topic, broker: node.broker })),
  [],
  'Agroscope integration is publish-only with no inbound MQTT subscription'
);

const deploySource = fs.readFileSync(deployPath, 'utf8');
assert.match(
  deploySource,
  /agroscope_uplink_transform\.js/,
  'deploy.sh copies the Agroscope transform codec to /srv/node-red/codecs'
);

const nodeRedInitSource = fs.readFileSync(nodeRedInitPath, 'utf8');
assert.match(
  nodeRedInitSource,
  /resolve_chirpstack_value osi-server\.cloud\.agroscope_forward_enabled AGROSCOPE_FORWARD_ENABLED/,
  'node-red.init resolves the Agroscope forwarding opt-in flag'
);
assert.match(
  nodeRedInitSource,
  /resolve_chirpstack_value osi-server\.cloud\.agroscope_mqtt_host AGROSCOPE_MQTT_HOST/,
  'node-red.init resolves the Agroscope broker host override'
);
assert.match(
  nodeRedInitSource,
  /resolve_chirpstack_value osi-server\.cloud\.agroscope_mqtt_port AGROSCOPE_MQTT_PORT/,
  'node-red.init resolves the Agroscope broker port override'
);
assert.match(
  nodeRedInitSource,
  /agroscope-mqtt-broker/,
  'node-red.init provisions credentials for the Agroscope broker node'
);
assert.match(
  nodeRedInitSource,
  /AGROSCOPE_FORWARD_ENABLED="\$agroscope_forward_enabled"/,
  'node-red.init exports the Agroscope opt-in flag to Node-RED'
);
assert.match(
  nodeRedInitSource,
  /agroscope_runtime_mqtt_host="127\.0\.0\.1"/,
  'node-red.init keeps the Agroscope broker target local when forwarding is disabled'
);
assert.match(
  nodeRedInitSource,
  /agroscope_forward_normalized.*\n[\s\S]*1\|true\|yes\|on\)[\s\S]*agroscope_runtime_mqtt_host="\$agroscope_mqtt_host"/,
  'node-red.init only rewrites the real Agroscope broker host when forwarding is enabled'
);
assert.match(
  nodeRedInitSource,
  /AGROSCOPE_MQTT_HOST_VALUE="\$agroscope_runtime_mqtt_host"/,
  'node-red.init rewrites the flow broker with the gated runtime host'
);
assert.match(
  nodeRedInitSource,
  /AGROSCOPE_MQTT_PORT="\$agroscope_runtime_mqtt_port"/,
  'node-red.init exports the gated Agroscope broker port to Node-RED'
);

console.log('Agroscope uplink transform checks passed');
