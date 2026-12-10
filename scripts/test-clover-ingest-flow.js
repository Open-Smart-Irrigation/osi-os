#!/usr/bin/env node
'use strict';

// TEKTELIC Clover uplink, end to end on the edge, with a synthetic device:
//   shipped Tektelic codec (what the "OSI CLOVER Sensor" profile runs in
//   ChirpStack) -> Process Data -> the Build SQL INSERT it is wired to
//   -> device_data on the seed schema
//   -> the DEVICE_DATA_APPENDED outbox event the cloud sync sends
//   -> GET /api/devices (format-devices + merge-device-data), as the GUI reads it.
// A second case pins the defect this replaces: the same frame without a
// decoded object (a Clover on the codec-less field-tester profile) is dropped.
//
// Run: node scripts/test-clover-ingest-flow.js

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { executeFunction, loadNode, seedTestDb } = require('./lib/flow-node-harness');

const ROOT = path.resolve(__dirname, '..');
const NR = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const CODEC = path.join(NR, 'codecs/tektelic_agriculture_decoder.js');
const dedupGuard = require(path.join(NR, 'osi-uplink-dedup-guard'));
const historySync = require(path.join(NR, 'osi-history-sync-helper'));
const FLOWS = JSON.parse(fs.readFileSync(path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json'), 'utf8'));

// Nodes are found by name and wiring, so the test follows the real chain.
function processDataNode() {
  const matches = FLOWS.filter((n) => n.type === 'function' && n.name === 'Process Data');
  assert.equal(matches.length, 1, 'exactly one Process Data node');
  return loadNode(matches[0].id);
}
function buildSqlInsertNode() {
  const targets = processDataNode().wires.flat().map((id) => FLOWS.find((n) => n.id === id));
  const matches = targets.filter((n) => n && n.type === 'function' && n.name === 'Build SQL INSERT');
  assert.equal(matches.length, 1, 'Process Data is wired to exactly one Build SQL INSERT');
  return loadNode(matches[0].id);
}

const DEVEUI = 'A840410000000001';
const GATEWAY_EUI = '0016C001F1000001';
const CLOVER_PROFILE = '0b6f3c1e-1d2a-4c5b-8e9f-000000000001';
const RAK_PROFILE = '0b6f3c1e-1d2a-4c5b-8e9f-000000000002';
const KIWI_PROFILE = '0b6f3c1e-1d2a-4c5b-8e9f-000000000003';
const LSN50_PROFILE = '0b6f3c1e-1d2a-4c5b-8e9f-000000000004';
const SENSORS_APP = '0b6f3c1e-1d2a-4c5b-8e9f-0000000000a1';
const FIELD_TESTER_APP = '0b6f3c1e-1d2a-4c5b-8e9f-0000000000a2';
const ENV = Object.freeze({
  CHIRPSTACK_PROFILE_CLOVER: CLOVER_PROFILE,
  CHIRPSTACK_PROFILE_RAK10701: RAK_PROFILE,
  CHIRPSTACK_PROFILE_KIWI: KIWI_PROFILE,
  CHIRPSTACK_APP_SENSORS: SENSORS_APP,
  CHIRPSTACK_APP_FIELD_TESTER: FIELD_TESTER_APP,
  DEVICE_EUI: GATEWAY_EUI,
});
// The upstream example frame of the codec (t00059xx-codec.yaml): soil moisture
// and soil temperature inputs, light, ambient temperature, humidity.
const CLOVER_FRAME = [0x01, 0x04, 0x05, 0x6E, 0x02, 0x02, 0x03, 0x5C, 0x09, 0x65, 0x0D, 0x57, 0x0B, 0x67, 0x00, 0xAD, 0x0B, 0x68, 0xA5];

function decode(bytes, fPort) {
  const sandbox = {};
  vm.createContext(sandbox);
  vm.runInContext(fs.readFileSync(CODEC, 'utf8'), sandbox, { filename: CODEC });
  return JSON.parse(JSON.stringify(sandbox.decodeUplink({ bytes, fPort })));
}

function chirpstackEvent({ object, time, fCnt }) {
  const event = {
    deduplicationId: `dedup-${fCnt}`,
    time,
    deviceInfo: {
      tenantId: '0b6f3c1e-1d2a-4c5b-8e9f-0000000000t1',
      applicationId: SENSORS_APP,
      deviceProfileId: CLOVER_PROFILE,
      deviceProfileName: 'OSI CLOVER Sensor',
      deviceName: 'Clover row 1',
      devEui: DEVEUI.toLowerCase(),
    },
    devAddr: '01020304',
    fCnt,
    fPort: 10,
    data: Buffer.from(CLOVER_FRAME).toString('base64'),
  };
  if (object !== undefined) event.object = object;
  return event;
}

function freshDb() {
  const db = seedTestDb();
  const now = new Date().toISOString();
  db.prepare(
    "INSERT INTO devices (deveui, name, type_id, user_id, irrigation_zone_id, gateway_device_eui, created_at, updated_at) VALUES (?, 'Clover row 1', 'TEKTELIC_CLOVER', 1, 2, ?, ?, ?)"
  ).run(DEVEUI, GATEWAY_EUI, now, now);
  db.prepare(
    "INSERT INTO sync_link_state (peer_node, linked, server_url, gateway_device_eui, updated_at) VALUES ('cloud', 1, 'https://cloud.invalid', ?, ?)"
  ).run(GATEWAY_EUI, now);
  return db;
}

async function processData(event) {
  return executeFunction(processDataNode(), {
    msg: { payload: event },
    env: ENV,
    osiLibModules: { 'uplink-dedup': dedupGuard },
  });
}

async function ingest(db, event, osiLibModules = {}) {
  const processed = await processData(event);
  assert.deepEqual(processed.errors, [], 'Process Data errors');
  assert.ok(processed.result && processed.result.formattedData, 'Process Data passes the Clover uplink on');
  const built = await executeFunction(buildSqlInsertNode(), {
    msg: processed.result,
    env: ENV,
    osiLibModules: { 'uplink-dedup': dedupGuard, ...osiLibModules },
  });
  assert.deepEqual(built.errors, [], 'Build SQL INSERT errors');
  const { topic, payload } = built.result;
  assert.ok(Array.isArray(payload), 'SQLite node receives bound values');
  assert.equal(payload.length, topic.split('$').length - 1, 'SQLite node binds every value');
  const bindings = Object.fromEntries(payload.map((value, index) => [`$${index + 1}`, value]));
  db.prepare(topic).run(bindings);
  return processed.result.formattedData;
}

async function deviceList(db) {
  const deviceRows = db.prepare('SELECT * FROM devices ORDER BY deveui').all();
  const formatted = await executeFunction(loadNode('format-devices'), { msg: { payload: deviceRows } });
  assert.deepEqual(formatted.errors, [], 'format-devices errors');
  const latest = db.prepare(formatted.result.topic).all();
  const merged = await executeFunction(loadNode('merge-device-data'), {
    msg: { devices_to_format: formatted.result.devices_to_format, payload: latest },
    db,
    osiLibModules: { 'sdi12-commissioning': { projectDeployment: () => null } },
  });
  assert.deepEqual(merged.errors, [], 'merge-device-data errors');
  return new Map(JSON.parse(JSON.stringify(merged.result.payload)).map((device) => [device.deveui, device]));
}

const CASES = [];

CASES.push({
  name: 'Clover replay after a decoder restart keeps one measurement and one outbox event',
  async run() {
    const db = freshDb();
    try {
      const event = chirpstackEvent({object:decode(CLOVER_FRAME,10).data,time:'2026-11-19T10:00:00Z',fCnt:901});
      dedupGuard._defaultGuard.reset();
      const second = { ...event, deduplicationId: 'after-rejoin' };
      await ingest(db, event);
      await ingest(db, second);
      const measurements = db.prepare(`SELECT id, uplink_key, recorded_at, clover_gwc_mass_ratio, soil_temp_1
        FROM device_data ORDER BY id`);
      const appends = db.prepare("SELECT event_uuid FROM sync_outbox WHERE op='DEVICE_DATA_APPENDED' ORDER BY rowid");
      const rowsBeforeReplay = measurements.all();
      const eventsBeforeReplay = appends.all();
      assert.equal(rowsBeforeReplay.length, 2);
      assert.equal(new Set(rowsBeforeReplay.map((row) => row.uplink_key)).size, 2);
      assert.equal(new Set(rowsBeforeReplay.map((row) => row.recorded_at)).size, 1);
      assert.equal(new Set(eventsBeforeReplay.map((row) => row.event_uuid)).size, 2);
      dedupGuard._defaultGuard.reset();
      await ingest(db, event);
      await ingest(db, second);
      assert.deepEqual(measurements.all(), rowsBeforeReplay);
      assert.deepEqual(appends.all(), eventsBeforeReplay);
    } finally { db.close(); dedupGuard._defaultGuard.reset(); }
  }
});

CASES.push({
  name: 'the shipped codec decodes the Clover frame into the fields Process Data reads',
  async run() {
    const decoded = decode(CLOVER_FRAME, 10);
    assert.deepEqual(decoded.errors, []);
    assert.equal(decoded.data.ambient_temperature, 17.3);
    assert.equal(decoded.data.relative_humidity, 82.5);
    assert.equal(decoded.data.light_intensity, 3415);
  },
});

CASES.push({
  name: 'a decoded Clover uplink lands in device_data, the sync outbox and the device list',
  async run() {
    const db = freshDb();
    try {
      const time = new Date(Date.now() - 10 * 60 * 1000).toISOString();
      const formatted = await ingest(db, chirpstackEvent({ object: decode(CLOVER_FRAME, 10).data, time, fCnt: 41 }));
      assert.equal(formatted.devEui, DEVEUI);

      const rows = db.prepare('SELECT * FROM device_data WHERE deveui = ?').all(DEVEUI);
      assert.equal(rows.length, 1, 'one device_data row');
      const [row] = rows;
      assert.equal(row.recorded_at, time);
      assert.equal(row.ambient_temperature, 17.3);
      assert.equal(row.relative_humidity, 82.5);
      assert.equal(row.light_lux, 3415);
      assert.equal(row.clover_gwc_mass_ratio, 0.3);
      assert.equal(row.clover_gwc_category, null);
      assert.equal(row.soil_temp_1, 236.36 - 32.46 * Math.log(860));
      assert.equal(row.vwc_1, null);
      // A Clover has no watermark inputs: soil tension stays null, never 0.
      for (const column of ['swt_1', 'swt_2', 'swt_3', 'swt_wm1', 'swt_wm2']) {
        assert.equal(row[column], null, `${column} stays null`);
      }

      const outbox = db.prepare("SELECT * FROM sync_outbox WHERE op = 'DEVICE_DATA_APPENDED'").all();
      assert.equal(outbox.length, 1, 'one DEVICE_DATA_APPENDED event for the cloud');
      assert.equal(outbox[0].aggregate_key, `${DEVEUI}|${time}`);
      assert.equal(outbox[0].gateway_device_eui, GATEWAY_EUI);
      const payload = JSON.parse(outbox[0].payload_json);
      assert.equal(payload.device_eui, DEVEUI);
      assert.equal(payload.device_type, 'TEKTELIC_CLOVER');
      assert.equal(payload.recorded_at, time);
      assert.equal(payload.ambient_temperature, 17.3);
      assert.equal(payload.relative_humidity, 82.5);
      assert.equal(payload.light_lux, 3415);
      assert.equal(payload.swt_1, null);
      assert.ok(Math.abs(payload.soil_temp_1 - row.soil_temp_1) < 1e-12);
      for (const key of ['uplink_key', 'clover_gwc_mass_ratio', 'clover_gwc_category']) {
        assert.equal(Object.hasOwn(payload, key), false);
      }

      const { uplink_key, clover_gwc_mass_ratio, clover_gwc_category, ...priorShape } = row;
      const expected = historySync.prepareRow('device_data', GATEWAY_EUI, priorShape);
      assert.deepEqual(historySync.prepareRow('device_data', GATEWAY_EUI, row), {
        ...expected, payload: { ...expected.payload, clover_gwc_mass_ratio },
      });
      assert.deepEqual(historySync.prepareRow('device_data', GATEWAY_EUI, {
        ...row, clover_gwc_mass_ratio: null, clover_gwc_category: null,
      }), expected);
      assert.equal(row.clover_gwc_mass_ratio, clover_gwc_mass_ratio);
      assert.equal(row.clover_gwc_category, clover_gwc_category);
      assert.equal(row.uplink_key, uplink_key);

      const device = (await deviceList(db)).get(DEVEUI);
      assert.ok(device, 'the Clover is in GET /api/devices');
      assert.equal(device.type_id, 'TEKTELIC_CLOVER');
      assert.equal(device.last_seen, time);
      assert.equal(device.latest_data.ambient_temperature, 17.3);
      assert.equal(device.latest_data.relative_humidity, 82.5);
      assert.equal(device.latest_data.light_lux, 3415);
      assert.equal(device.latest_data.swt_1, null);
    } finally {
      db.close();
    }
  },
});

CASES.push({
  name: 'the same frame without a decoded object (codec-less field-tester profile) is dropped',
  async run() {
    const processed = await processData(chirpstackEvent({ time: new Date().toISOString(), fCnt: 42 }));
    assert.equal(processed.result, null);
    assert.deepEqual(processed.errors, ['Unexpected payload structure']);
  },
});

CASES.push({
  name: 'an LSN50 uplink without a decoded object is skipped without an error',
  async run() {
    const event = chirpstackEvent({ time: new Date().toISOString(), fCnt: 44 });
    event.deviceInfo.deviceProfileId = LSN50_PROFILE;
    event.deviceInfo.deviceProfileName = 'OSI LSN50';
    event.deviceInfo.deviceName = 'LSN50 row 1';
    const processed = await processData(event);
    assert.equal(processed.result, null);
    assert.deepEqual(processed.errors, []);
  },
});

CASES.push({
  name: 'a Kiwi uplink without a decoded object still logs Unexpected payload structure',
  async run() {
    const event = chirpstackEvent({ time: new Date().toISOString(), fCnt: 45 });
    event.deviceInfo.deviceProfileId = KIWI_PROFILE;
    event.deviceInfo.deviceProfileName = 'OSI KIWI Sensor';
    const processed = await processData(event);
    assert.equal(processed.result, null);
    assert.deepEqual(processed.errors, ['Unexpected payload structure']);
  },
});

CASES.push({
  name: 'the field-tester application stays fenced even on the Clover profile id',
  async run() {
    const event = chirpstackEvent({ object: decode(CLOVER_FRAME, 10).data, time: new Date().toISOString(), fCnt: 43 });
    event.deviceInfo.applicationId = FIELD_TESTER_APP;
    const processed = await processData(event);
    assert.equal(processed.result, null);
    assert.deepEqual(processed.errors, []);
  },
});

CASES.push({
  name:'legacy rejoin with reused fCnt and a distinct network time stores both readings',
  async run() {
    const db=freshDb(); const realNow=Date.now;
    Date.now=()=>1800000000000;
    dedupGuard._defaultGuard.reset();
    try {
      const first=chirpstackEvent({object:decode(CLOVER_FRAME,10).data,time:'2026-11-19T10:00:00Z',fCnt:1});
      delete first.deduplicationId;
      await ingest(db,first);
      const next={...first,time:'2026-11-19T10:00:30Z',object:{...first.object,ambient_temperature:19}};
      await ingest(db,next);
      const rows=db.prepare('SELECT ambient_temperature FROM device_data ORDER BY id').all();
      assert.equal(rows.length,2);
      assert.equal(rows[1].ambient_temperature,19);
      assert.notEqual(rows[0].ambient_temperature,rows[1].ambient_temperature);
    } finally {db.close();dedupGuard._defaultGuard.reset();Date.now=realNow;}
  }
});
CASES.push({
  name: 'only matching Clover registration and positively routed Kiwi observations write their soil fields',
  async run() {
    const db = freshDb();
    const object = { ...decode(CLOVER_FRAME, 10).data, input5_frequency: 6500, input6_frequency: 800 };
    const time = new Date().toISOString();
    const query = db.prepare(`SELECT swt_wm1, swt_wm2, swt_1, swt_2, soil_temp_1,
      clover_gwc_mass_ratio, clover_gwc_category, ambient_temperature FROM device_data ORDER BY id DESC LIMIT 1`);
    const rowCount = db.prepare('SELECT COUNT(*) AS count FROM device_data');
    const updateType = db.prepare('UPDATE devices SET type_id = ?, deleted_at = ? WHERE deveui = ?');
    const cloverEvent = chirpstackEvent({ object, time, fCnt: 1001 });
    const kiwiEvent = chirpstackEvent({ object, time, fCnt: 1002 });
    kiwiEvent.deviceInfo.deviceProfileId = KIWI_PROFILE;
    kiwiEvent.deviceInfo.deviceProfileName = 'OSI KIWI Sensor';
    const expectedAmbientOnly = {
      swt_wm1: null, swt_wm2: null, swt_1: null, swt_2: null, soil_temp_1: null,
      clover_gwc_mass_ratio: null, clover_gwc_category: null, ambient_temperature: 17.3,
    };
    try {
      const conflictingProfiles = [
        { ...cloverEvent.deviceInfo, deviceProfileName: 'OSI KIWI Sensor' },
        { ...kiwiEvent.deviceInfo, deviceProfileName: 'OSI CLOVER Sensor' },
      ];
      for (const [index, deviceInfo] of conflictingProfiles.entries()) {
        await ingest(db, { ...cloverEvent, deduplicationId: `clover-conflict-${index}`, deviceInfo });
        assert.equal(rowCount.get().count, index + 1);
        assert.deepEqual({ ...query.get() }, expectedAmbientOnly, 'conflicting profile cannot confirm Clover');
      }

      const suppressed = await processData({ ...cloverEvent, deduplicationId: 'clover-watermark-warning' });
      assert.match(suppressed.warnings.join('\n'), /WATERMARK inputs on CLOVER route/);

      await ingest(db, kiwiEvent);
      assert.deepEqual({ ...query.get() }, expectedAmbientOnly, 'Clover registration fences Kiwi SWT');

      updateType.run('KIWI_SENSOR', null, DEVEUI);
      await ingest(db, cloverEvent);
      assert.deepEqual({ ...query.get() }, expectedAmbientOnly, 'wrong registration cannot relabel Clover as Kiwi');

      await ingest(db, { ...kiwiEvent, deduplicationId: 'kiwi-on-kiwi' });
      const row = query.get();
      assert.equal(row.swt_1, 0);
      assert.equal(row.swt_wm1, 0);
      assert.equal(row.swt_2, 55 - (800 - 770) * 0.05884);
      assert.equal(row.swt_wm2, row.swt_2);
      assert.equal(row.soil_temp_1, null);

      await ingest(db, {
        ...cloverEvent,
        deduplicationId: 'conflicting-profile',
        deviceInfo: { ...cloverEvent.deviceInfo, deviceProfileName: 'OSI KIWI Sensor' },
      });
      assert.deepEqual({ ...query.get() }, expectedAmbientOnly, 'conflicting Clover profile cannot confirm Kiwi');

      updateType.run('TEKTELIC_CLOVER', time, DEVEUI);
      await ingest(db, { ...cloverEvent, deduplicationId: 'deleted-clover' });
      assert.deepEqual({ ...query.get() }, expectedAmbientOnly, 'deleted Clover has no soil observation');
    } finally {
      db.close();
      dedupGuard._defaultGuard.reset();
    }
  },
});

CASES.push({
  name: 'raw Clover records store exact readings and unusable soil retains ambient',
  async run() {
    const db = freshDb();
    const object = decode(CLOVER_FRAME, 10).data;
    const time = new Date().toISOString();
    const frame = (frequency, voltage) => Buffer.from([
      1, 4, frequency >> 8, frequency & 255,
      ...(voltage === null ? [] : [2, 2, voltage >> 8, voltage & 255]),
    ]).toString('base64');
    const temp = (voltage) => 236.36 - 32.46 * Math.log(voltage);
    const observations = [
      { data: frame(1402, 1), expected: [null, 'Dry', temp(1)] },
      { data: frame(1322, 65535), expected: [null, 'Wet', temp(65535)] },
      { data: frame(1399, 1457), expected: [0.1, null, temp(1457)] },
      { data: frame(1321, 860), expected: [null, null, temp(860)] },
      { data: frame(1399, 0), expected: [0.1, null, null] },
      { data: frame(1399, null), expected: [0.1, null, null] },
      { data: frame(1399, 860), fPort: 3 },
      { data: frame(1399, 860) + ' ' },
      { data: Buffer.from([1, 4, 5]).toString('base64') },
      { data: Buffer.from([0xff, 0xff, 0, 0]).toString('base64') },
      { data: frame(1399, 860), decoder: { decodeSoilUplink() { throw new Error('fixture decoder failure'); } } },
    ];
    const rows = db.prepare(`SELECT clover_gwc_mass_ratio, clover_gwc_category, soil_temp_1,
      ambient_temperature FROM device_data ORDER BY id DESC LIMIT 1`);
    const rowCount = db.prepare('SELECT COUNT(*) AS count FROM device_data');
    try {
      for (const [index, { data, fPort = 10, expected = [null, null, null], decoder }] of observations.entries()) {
        const event = chirpstackEvent({ object, time, fCnt: 1100 + index });
        await ingest(db, { ...event, data, fPort }, decoder ? { 'clover-soil': decoder } : {});
        assert.equal(rowCount.get().count, index + 1, `frame ${index} adds one observation`);
        assert.deepEqual(Object.values(rows.get()), [...expected, 17.3], `frame ${index}`);
      }
    } finally {
      db.close();
      dedupGuard._defaultGuard.reset();
    }
  },
});

(async () => {
  let failed = 0;
  for (const testCase of CASES) {
    try {
      await testCase.run();
      console.log(`OK   ${testCase.name}`);
    } catch (error) {
      failed += 1;
      console.log(`FAIL ${testCase.name}\n     ${String(error && error.stack ? error.stack : error).split('\n').slice(0, 6).join('\n     ')}`);
    }
  }
  console.log(failed ? `\n${failed} of ${CASES.length} case(s) failed` : `\nAll ${CASES.length} Clover ingest cases passed`);
  process.exit(failed ? 1 : 0);
})();
