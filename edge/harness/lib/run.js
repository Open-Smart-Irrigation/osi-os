'use strict';
// Executes one scenario against a started backend and returns the raw
// cassette steps. Raw values are kept; normalisation happens at compare time.
const fs = require('node:fs'), path = require('node:path'), Module = require('node:module');
const { DatabaseSync } = require('node:sqlite');
const { request } = require('./backend');
const { snapshot, diff, jsonable } = require('./snapshot');
const fixtureRequire = Module.createRequire(path.resolve(__dirname, '../../../scripts/fixtures/release-smoke/package.json'));

const CONTRACT_HEADERS = ['content-type', 'content-disposition', 'location', 'cache-control',
  'access-control-allow-origin', 'access-control-allow-methods', 'access-control-allow-headers', 'access-control-allow-credentials'];

function pick(obj, dotted) { return dotted.split('.').reduce((o, k) => (o == null ? undefined : o[k]), obj); }

async function mqttClient(port) {
  const mqtt = fixtureRequire('mqtt');
  const c = mqtt.connect('mqtt://127.0.0.1:' + port, { clientId: 't1-recorder', clean: true });
  await new Promise((res, rej) => { c.once('connect', res); c.once('error', rej); });
  return c;
}

async function runScenario(backend, scenario, { onStep, cloudSeen = 0 } = {}) {
  const vars = {};
  const steps = [];
  let snap = snapshot(backend.db);
  let radioSeen = (await backend.control.radio()).length;
  let mqttSeen = (await backend.control.mqtt()).length;
  let client = null;
  async function publish(u) {
    client = client || await mqttClient(backend.mqtt);
    const payload = typeof u.payload === 'string' ? u.payload : JSON.stringify(u.payload);
    await new Promise((res, rej) => client.publish(u.topic, payload, { qos: 1 }, (e) => e ? rej(e) : res()));
  }
  try {
    for (const step of scenario.steps) {
      const rec = { id: step.id, kind: null, cloud: [] };
      try {
      if (step.http) {
        rec.kind = 'http';
        const s = step.http, headers = { ...(s.headers || {}) };
        if (s.auth && s.auth !== 'none') headers.authorization = s.auth.startsWith('Bearer ') ? s.auth : 'Bearer ' + (vars[s.auth] ?? 'missing-' + s.auth);
        const body = s.rawBodyBase64 !== undefined ? Buffer.from(s.rawBodyBase64, 'base64')
          : s.rawBodyGzipJson !== undefined ? require('node:zlib').gzipSync(Buffer.from(JSON.stringify(s.rawBodyGzipJson)))
          : s.rawBody !== undefined ? s.rawBody : s.body;
        const r = await request(backend.http, s.method, s.path, body, headers, s.timeout || 15000);
        const text = r.raw.toString('utf8');
        let json; try { json = JSON.parse(text); } catch { json = undefined; }
        rec.request = { method: s.method, path: s.path, body: body === undefined ? null : Buffer.isBuffer(body) ? { base64: body.toString('base64') } : body, auth: s.auth || 'none' };
        rec.response = { status: r.status, headers: Object.fromEntries(CONTRACT_HEADERS.filter((h) => r.headers[h] !== undefined).map((h) => [h, r.headers[h]])),
          json: json === undefined ? null : json, text: json === undefined ? text : null, bomUtf8: r.raw.slice(0, 3).equals(Buffer.from([0xef, 0xbb, 0xbf])) };
        for (const [name, p] of Object.entries(step.capture || {})) vars[name] = pick({ json }, p);
        // Writes may finish after the response; attribute them to this step.
        await backend.control.settle();
      } else if (step.uplink) {
        rec.kind = 'uplink';
        const u = step.uplink;
        if (step.cloudHoldPuback) await backend.control.cloud('hold-puback');
        await publish(u);
        rec.request = { topic: u.topic };
        await new Promise((r) => setTimeout(r, step.waitMs ?? 150));
        await backend.control.settle();
        if (step.cloudHoldPuback) await backend.control.cloud('puback-held');
      } else if (step.uplinks) {
        rec.kind = 'uplinks';
        for (const u of step.uplinks) {
          await publish(u);
          if (step.gapMs) await new Promise((r) => setTimeout(r, step.gapMs));
        }
        rec.request = { uplinks: step.uplinks.length };
        await new Promise((r) => setTimeout(r, 500));
        await backend.control.settle();
      } else if (step.cloudBroker === 'restart') {
        rec.kind = 'cloudBroker';
        const outage = step.outageUplinks || [];
        rec.request = { cloudBroker: 'restart', outageUplinks: outage.length };
        await backend.control.cloud('stop');
        try {
          for (const u of outage) await publish(u);
          await new Promise((r) => setTimeout(r, 500));
          await backend.control.settle();
        } finally { await backend.control.cloud('start'); }
      } else if (step.cloudRecovery === 'block' || step.cloudRecovery === 'unblock') {
        rec.kind = 'cloudRecovery';
        rec.request = { cloudRecovery: step.cloudRecovery };
        const journal = path.join(path.dirname(backend.db), 'osi-account-link-config.json');
        if (step.cloudRecovery === 'block') fs.writeFileSync(journal, '{}', { flag: 'wx' });
        else fs.unlinkSync(journal);
      } else if (step.timer) {
        rec.kind = 'timer'; rec.request = { timer: step.timer };
        await backend.control.timer(step.timer);
        await backend.control.settle();
      } else if (step.sql) {
        rec.kind = 'sql'; rec.request = { sql: step.sql };
        const db = new DatabaseSync(backend.db);
        try { db.exec('PRAGMA busy_timeout=5000'); db.exec(step.sql); } finally { db.close(); }
      } else if (step.waitMs) {
        rec.kind = 'wait'; await new Promise((r) => setTimeout(r, step.waitMs));
      } else throw new Error('unknown step ' + JSON.stringify(step));
      } catch (error) {
        // A backend that lacks a route, hook or timer fails this step, not the run.
        if (/unknown step/.test(String(error && error.message))) throw error;
        rec.error = String(error && error.message || error).slice(0, 500);
      }
      const next = snapshot(backend.db);
      rec.db = jsonable(diff(snap, next));
      snap = next;
      const radio = await backend.control.radio(); rec.radio = radio.slice(radioSeen); radioSeen = radio.length;
      const mq = await backend.control.mqtt(); rec.mqtt = mq.slice(mqttSeen).filter((m) => m.topic !== undefined && !String(m.topic).startsWith('$SYS')); mqttSeen = mq.length;
      if (backend.control.cloud) {
        const cloud = await backend.control.cloud();
        rec.cloud = cloud.slice(cloudSeen);
        cloudSeen = cloud.length;
      }
      steps.push(rec);
      if (onStep) onStep(rec);
    }
  } finally { if (client) client.end(true); }
  return { steps, finalSchema: jsonable(snap.schema), cloudSeen };
}
module.exports = { runScenario, CONTRACT_HEADERS };
