'use strict';
// Outer boundaries for a backend under test that is not Node-RED: the same
// aedes broker (local ChirpStack MQTT) and the same gRPC DeviceService
// stand-in the release-smoke oracle uses (scripts/fixtures/release-smoke/radio.js),
// plus the control endpoints the recorder reads (/radio, /mqtt).
const fs = require('node:fs'), net = require('node:net'), http = require('node:http'), path = require('node:path');
const Module = require('node:module');
const fixture = path.resolve(__dirname, '../../scripts/fixtures/release-smoke');
const load = Module.createRequire(path.join(fixture, 'package.json'));
const READY = process.env.OSI_FAKES_READY_FILE;
(async () => {
  const state = { cs: { queue: {}, calls: [] }, mqtt: [] };
  const broker = load('aedes')();
  const mqttServer = net.createServer(broker.handle);
  await new Promise((r) => mqttServer.listen(0, '127.0.0.1', r));
  broker.on('publish', (packet, client) => { if (client) state.mqtt.push({ topic: packet.topic, payload: packet.payload.toString() }); });
  // Same contract as radio.js (url/stop) so this stays a one-line swap, but
  // the fuller stand-in also carries the device claim/rename RPCs.
  const radio = await require('./chirpstack-standin').start(state, load);
  const control = http.createServer((req, res) => {
    const send = (b) => { res.writeHead(200, { 'content-type': 'application/json' }); res.end(JSON.stringify(b)); };
    if (req.url === '/radio') return send(state.cs.calls);
    if (req.url === '/mqtt') return send(state.mqtt);
    if (req.url === '/stop') { send({ ok: true }); return process.exit(0); }
    res.writeHead(404); res.end();
  });
  await new Promise((r) => control.listen(0, '127.0.0.1', r));
  fs.writeFileSync(READY, JSON.stringify({ mqtt: mqttServer.address().port, radio: radio.url, control: control.address().port, pid: process.pid }) + '\n');
})().catch((e) => { console.error('FAKES FAILED', e && e.stack || e); process.exit(2); });
