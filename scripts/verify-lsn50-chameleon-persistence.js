#!/usr/bin/env node

const assert = require('assert');
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const repoRoot = path.resolve(__dirname, '..');
const flowsPath = path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json');
const flows = JSON.parse(fs.readFileSync(flowsPath, 'utf8'));
const chameleonHelperPath = path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chameleon-helper');
const chameleonHelper = require(chameleonHelperPath);
// Issue #356: the insert body (row mapping, diagnostic insert and link) lives
// in osi-chameleon-helper; "Insert Chameleon Reading" delegates to it.
const chameleonHelperSource = fs.readFileSync(path.join(chameleonHelperPath, 'index.js'), 'utf8');

function nodeById(id) {
  const node = flows.find((entry) => entry.id === id);
  assert(node, `missing flow node ${id}`);
  return node;
}

function funcOf(id) {
  const node = nodeById(id);
  assert.strictEqual(node.type, 'function', `${id} must be a function node`);
  return String(node.func || '');
}

function assertIncludes(haystack, needle, label) {
  assert(haystack.includes(needle), `${label}: expected to find ${needle}`);
}

function compileFunctionNode(id) {
  const source = funcOf(id);
  new vm.Script(`(async function(msg,node,flow,env,context,global,get,set){${source}\n})`);
}

function assertStatus(status, expected, label) {
  assert(status, `${label}: missing status`);
  assert.strictEqual(status.fill, expected.fill, `${label}: fill`);
  assert.strictEqual(status.shape, expected.shape, `${label}: shape`);
  assert.strictEqual(status.text, expected.text, `${label}: text`);
}

async function runFunctionNode(id, msg) {
  const source = funcOf(id);
  const writes = [];
  const statuses = [];
  const errors = [];
  let closeCount = 0;
  let transactions = 0;

  class FakeDatabase {
    constructor(dbPath) {
      this.dbPath = dbPath;
    }

    run(sql, params, callback) {
      writes.push({ dbPath: this.dbPath, sql, params });
      callback(null);
    }

    // Mirrors osi-db-helper: one queued BEGIN IMMEDIATE ... COMMIT whose scope
    // returns promises; INSERT ... RETURNING id answers with the write count.
    transaction(executor) {
      transactions += 1;
      const scope = {
        get: (sql, params) => { writes.push({ dbPath: this.dbPath, sql, params }); return Promise.resolve({ id: writes.length }); },
        run: (sql, params) => { writes.push({ dbPath: this.dbPath, sql, params }); return Promise.resolve(); },
      };
      return Promise.resolve().then(() => executor(scope));
    }

    close(callback) {
      closeCount += 1;
      callback(null);
    }
  }

  const fn = new vm.Script(`(async function(msg,node){${source}\n})`).runInNewContext({
    osiDb: { Database: FakeDatabase },
    chameleon: chameleonHelper,
    Buffer,
    Number,
    String,
    console,
    Promise,
  });

  const result = await fn(msg, {
    status(value) { statuses.push(value); },
    error(value) { errors.push(value); },
    warn(value) { errors.push(value); },
  });

  return { result, writes, statuses, errors, closeCount, transactions };
}

const syncInit = funcOf('sync-init-fn');
assertIncludes(syncInit, 'CREATE TABLE IF NOT EXISTS chameleon_readings', 'schema creates chameleon_readings');
assertIncludes(syncInit, 'idx_chameleon_readings_deveui_time', 'schema indexes by device/time');
assertIncludes(syncInit, 'idx_chameleon_readings_array_id', 'schema indexes array id');
assertIncludes(syncInit, 'data_invalid INTEGER DEFAULT 0', 'schema creates chameleon_readings.data_invalid');

const decode = funcOf('lsn50-decode-fn');
assertIncludes(decode, 'isChameleon', 'decode marks chameleon payloads');
assertIncludes(decode, 'Chameleon_Payload_Version', 'decode reads payload version');
assertIncludes(decode, 'chameleonR1OhmComp', 'decode normalizes R1 compensated');
assertIncludes(decode, 'chameleonR1OhmRaw', 'decode normalizes R1 raw');
assertIncludes(decode, 'Chameleon_Array_ID', 'decode normalizes array id');
assertIncludes(decode, 'chameleonDataInvalid', 'decode normalizes V2 Chameleon data invalid flag');

const apply = funcOf('lsn50-apply-config');
assertIncludes(apply, 'if (d.isChameleon === true) {', 'chameleon branch enters isChameleon path');
assertIncludes(apply, 'if (!tempEnabled) {', 'apply-config gates temp_c on tempEnabled');
assertIncludes(apply, 'Chameleon flags 0x', 'apply-config surfaces chameleon status flags');
assertIncludes(apply, 'd.dendroValid = null', 'chameleon branch keeps dendrometer insert guard closed');
assertIncludes(apply, 'd.dendroCalibrationMissing = false;\n    flow.set(prevKey, undefined);', 'chameleon branch clears dendrometer previous state');

const chameleonInsert = funcOf('chameleon-readings-insert-fn');
assertIncludes(chameleonInsert, 'if (!d || d.isChameleon !== true) return msg;', 'insert passes non-chameleon payloads downstream');
assertIncludes(chameleonInsert, 'const row = chameleon.buildReadingRow(d);', 'insert maps the message through osi-chameleon-helper');
assertIncludes(chameleonInsert, 'await chameleon.insertReadingWithLink(db, row)', 'insert writes through osi-chameleon-helper');
assertIncludes(chameleonInsert, "statusFlags == null ? 'grey' : (statusFlags ? 'yellow' : 'green')", 'insert status handles unknown flags');
assertIncludes(chameleonInsert, 'return msg;', 'insert function passes through downstream flow');
assertIncludes(chameleonHelperSource, 'INSERT INTO chameleon_readings', 'insert function writes chameleon table');
assertIncludes(chameleonHelperSource, 'r1_ohm_comp', 'insert stores compensated resistance');
assertIncludes(chameleonHelperSource, 'r1_ohm_raw', 'insert stores raw resistance');
assertIncludes(chameleonHelperSource, 'payload_b64', 'insert stores raw payload for replay');
assertIncludes(chameleonHelperSource, 'rawPayloadB64 is ChirpStack data.data', 'insert documents payload_b64 replay semantics');
assertIncludes(chameleonHelperSource, 'const statusFlags = toInt(d.chameleonStatusFlags);', 'insert normalizes status flags once');
assertIncludes(chameleonHelperSource, 'const dataInvalidFlag = dataInvalid ? 1 : 0;', 'insert stores computed data_invalid');
assertIncludes(chameleonHelperSource, 'const tempInvalid = dataInvalid || toInt(d.chameleonTempFault) === 1;', 'insert explicitly nulls temp_c on temp_fault');
assertIncludes(chameleonHelperSource, 'INSERT INTO chameleon_reading_links', 'insert links its diagnostic to the uplink device_data row');
assertIncludes(chameleonHelperSource, 'return db.transaction(', 'insert writes the diagnostic and its link in one scoped transaction');

const dendroInsert = funcOf('dendro-readings-insert-fn');
assertIncludes(dendroInsert, 'd.dendroValid === null', 'dendrometer insert skips chameleon frames via dendroValid null guard');

const zoneAgg = nodeById('lsn50-zone-agg-fn');
const zoneAggTargets = (zoneAgg.wires && zoneAgg.wires[0]) || [];
assert(zoneAggTargets.includes('chameleon-readings-insert-fn'), 'zone agg first output must feed chameleon insert');
const chameleonInsertNode = nodeById('chameleon-readings-insert-fn');
const chameleonTargets = (chameleonInsertNode.wires && chameleonInsertNode.wires[0]) || [];
assert(chameleonTargets.includes('dendro-readings-insert-fn'), 'chameleon insert must pass through to dendro insert');

compileFunctionNode('lsn50-decode-fn');
compileFunctionNode('lsn50-apply-config');
compileFunctionNode('chameleon-readings-insert-fn');
compileFunctionNode('dendro-readings-insert-fn');


// ---- V3 (VIA IM6) end to end: codec -> "Decode LSN50" -> "Apply Config" ->
// "LSN50 Normalize + Write" -> "Insert Chameleon Reading" -> calibration miss,
// then "calibration-persist" + "calibration-local-backfill" -> history rows.
// Every node is the shipped body, run through scripts/lib/flow-node-harness.js
// over an in-memory database on database/seed-blank.sql.
const { facadeDb, loadNode } = require('./lib/flow-node-harness');
const { DatabaseSync } = require('node:sqlite');
const historyHelper = require(path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-sync-helper'));

// Same 41 bytes as V3_HEALTHY_R2_OPEN in scripts/verify-lsn50-chameleon-codec.js
// (the script does not export it). 0-7 stock prefix, 8 version 3, 9 flags, 10-11 temp x100,
// 12-20 comp R1-R3, 21-29 raw R1-R3, 30-37 array ID, 38 IM6 status, 39-40 reference ohm.
const V3_HEALTHY_R2_OPEN = [
  0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21,
  0x03,
  0x20,
  0x07, 0xc3,
  0x00, 0x04, 0x4c,
  0x98, 0x96, 0x7f,
  0x01, 0x8b, 0x50,
  0x00, 0x04, 0xb0,
  0x98, 0x96, 0x7f,
  0x01, 0x8f, 0x38,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1,
  0x07,
  0x27, 0x10
];
assert.strictEqual(V3_HEALTHY_R2_OPEN.length, 41, 'shared V3 vector is 41 bytes');
function v3Frame(mods) {
  const f = V3_HEALTHY_R2_OPEN.slice();
  Object.keys(mods).forEach((k) => { f[Number(k)] = mods[k]; });
  return f;
}
const V3_TIMEOUT = v3Frame({ 9: 0x02, 38: 0x00 });
const V3_REF_GROSS = v3Frame({ 39: 0x2a, 40: 0xf8 });

const V3_EUI = 'A840410000000001';
const V3_ARRAY = '286D6ADB0F0000F1';
const V3_GATEWAY = '0016C001F1000001';
// Fixture coefficients (kPa = a*ln(kOhm) + b*kOhm + c); R2 is open so only sensors 1 and 3 are read.
const V3_CALIBRATION = {
  array_id: V3_ARRAY, sensor_id: 'S-TEST', source: 'test',
  sensor1_a: 10.71, sensor1_b: 0.13, sensor1_c: 7.18, sensor1_r2: 1,
  sensor2_a: 10.40, sensor2_b: 0.13, sensor2_c: 7.31, sensor2_r2: 1,
  sensor3_a: 10.33, sensor3_b: 0.12, sensor3_c: 7.21, sensor3_r2: 1,
};
const V3_EXPECT_SWT1 = chameleonHelper.resistanceOhmsToKpa(1100, { a: 10.71, b: 0.13, c: 7.18 });
const V3_EXPECT_SWT3 = chameleonHelper.resistanceOhmsToKpa(101200, { a: 10.33, b: 0.12, c: 7.21 });

const codecSandbox = {};
vm.createContext(codecSandbox);
vm.runInContext(
  fs.readFileSync(path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_lsn50_im6_decoder.js'), 'utf8'),
  codecSandbox
);

function v3Database() {
  const db = new DatabaseSync(':memory:');
  db.exec(fs.readFileSync(path.join(repoRoot, 'database/seed-blank.sql'), 'utf8'));
  db.exec('PRAGMA foreign_keys=ON');
  db.exec(`INSERT INTO users (username, password_hash, created_at, user_uuid) VALUES ('owner', 'h', '2026-01-01', 'u-owner');
    INSERT INTO devices (deveui, name, type_id, user_id, chameleon_enabled, created_at, updated_at)
    VALUES ('${V3_EUI}', 'IM6 fixture', 'DRAGINO_LSN50', 1, 1, '2026-01-01', '2026-01-01');`);
  return db;
}

// Runs a shipped function node body. The harness's executeFunction wraps nodes in a
// synchronous Function, so nodes that await at top level run here with the same
// facade (facadeDb) and the helper modules the node declares in its libs.
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
async function runShipped(db, id, msg, opts = {}) {
  const node = loadNode(id);
  const errors = [];
  const warnings = [];
  const facade = facadeDb(db);
  const nodeRedRoot = path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
  const modules = {
    dendro: require(path.join(nodeRedRoot, 'osi-dendro-helper')),
    chameleon: chameleonHelper,
    'lsn50-normalize': require(path.join(nodeRedRoot, 'osi-lsn50-normalize')),
    'device-writer': require(path.join(nodeRedRoot, 'osi-device-writer')),
    rain: require(path.join(nodeRedRoot, 'osi-rain')),
  };
  Object.assign(modules, opts.modules || {});
  const manifest = fs.readFileSync(path.join(nodeRedRoot, 'edge-channels.json'), 'utf8');
  const libs = {
    osiDb: { Database: function Database() { if (opts.onDatabase) opts.onDatabase(); return facade; } },
    osiLib: { require: (name) => (modules[name] ? { ok: true, value: modules[name] } : { ok: false, error: name }) },
    dendro: modules.dendro,
    chameleon: modules.chameleon,
  };
  const names = (node.libs || []).map((l) => l.var);
  const flowStore = new Map();
  const fn = new AsyncFunction('msg', 'node', 'flow', 'global', 'env', 'context', ...names, node.func);
  const result = await fn(
    msg,
    { status() {}, log() {}, warn: (m) => warnings.push(String(m)), error: (m) => errors.push(String(m)) },
    { get: (k) => flowStore.get(k), set: (k, v) => flowStore.set(k, v) },
    { get: (k) => (k === 'fs' ? { readFileSync: () => manifest } : undefined) },
    { get: (key) => (opts.env || {})[key] },
    opts.context || { get: () => undefined, set() {} },
    ...names.map((v) => libs[v])
  );
  assert.deepStrictEqual(errors, [], `${id} raised errors`);
  return { result, warnings };
}

async function deliverV3(db, frame, fCnt) {
  const decoded = codecSandbox.decodeUplink({ fPort: 2, bytes: frame });
  const event = {
    deviceInfo: { devEui: V3_EUI.toLowerCase(), deviceProfileName: 'LSN50 fixture', deviceProfileId: 'fixture' },
    time: '2026-11-30T06:00:00.000Z',
    fPort: 2,
    fCnt,
    data: Buffer.from(frame).toString('base64'),
    object: decoded.data,
  };
  let out = await runShipped(db, 'lsn50-decode-fn', { payload: event });
  assert(out.result, 'Decode LSN50 passes the V3 uplink on');
  const config = [{ chameleon_enabled: 1, dendro_enabled: 0, temp_enabled: 1, device_mode: 1 }];
  out = await runShipped(db, 'lsn50-apply-config', { ...out.result, payload: config });
  const applied = out.result;
  out = await runShipped(db, '460e0bfd95f89e67', applied);
  out = await runShipped(db, 'lsn50-zone-agg-fn', out.result);
  out = await runShipped(db, 'chameleon-readings-insert-fn', out.result);
  return out.result.formattedData;
}

async function calibrate(db) {
  let out = await runShipped(db, '51c0ae3799c97131', { payload: { calibrations: [V3_CALIBRATION], not_found: [] } });
  assert.deepStrictEqual(out.result.calibrated, [V3_ARRAY], 'calibration-persist reports the array');
  out = await runShipped(db, 'd20948dd9120a3d2', out.result);
  assert.strictEqual(out.result, null, 'calibration-local-backfill ends the chain');
  assert.deepStrictEqual(out.warnings, [], 'backfill raised no warnings');
}

function v3Rows(db) {
  const data = db.prepare('SELECT * FROM device_data WHERE deveui = ? ORDER BY id').all(V3_EUI).map((r) => ({ ...r }));
  const readings = db.prepare('SELECT * FROM chameleon_readings WHERE deveui = ? ORDER BY id').all(V3_EUI).map((r) => ({ ...r }));
  assert.strictEqual(data.length, 1, 'one canonical device_data row');
  assert.strictEqual(readings.length, 1, 'one chameleon_readings diagnostic');
  const links = db.prepare('SELECT * FROM chameleon_reading_links').all();
  assert.strictEqual(links.length, 1, 'one link');
  assert.strictEqual(links[0].device_data_id, data[0].id);
  assert.strictEqual(links[0].chameleon_reading_id, readings[0].id);
  return { data: data[0], reading: readings[0] };
}

// The history payload the sync worker uploads: the same SELECT * rows, through the shipped canonicalizer.
function historyPayloads(db, rows) {
  const out = {};
  for (const [table, row] of [['device_data', rows.data], ['chameleon_readings', rows.reading]]) {
    const selected = db.prepare(historyHelper.batchQuery(table, 'live'))
      .all(...historyHelper.batchQueryParams(table, 'live', 0, null, 100)).map((r) => ({ ...r }));
    assert(selected.some((r) => r.id === row.id), `${table} row is selected for history`);
    const prepared = historyHelper.prepareRow(table, V3_GATEWAY, selected.find((r) => r.id === row.id));
    assert.strictEqual(prepared.quarantineReason, null, `${table} row is not quarantined`);
    out[table] = prepared;
  }
  return out;
}

async function verifyV3EndToEnd() {
  // Healthy frame, R2 open, no calibration yet.
  {
    const db = v3Database();
    const d = await deliverV3(db, V3_HEALTHY_R2_OPEN, 41);
    assert.strictEqual(d.chameleonPayloadVersion, 3, 'decode carries payload_version 3');
    assert.strictEqual(d.calibrationStatus, 'default', 'no calibration yet: default curve');
    let rows = v3Rows(db);
    assert.strictEqual(rows.reading.payload_version, 3);
    assert.strictEqual(rows.reading.data_invalid, 0);
    assert.strictEqual(rows.reading.ch1_open, 0);
    assert.strictEqual(rows.reading.ch2_open, 1, 'R2 open detected from the value');
    assert.strictEqual(rows.reading.ch3_open, 0);
    assert.strictEqual(rows.reading.r2_ohm_comp, null);
    assert.strictEqual(rows.reading.r2_ohm_raw, null);
    assert.strictEqual(rows.reading.r1_ohm_comp, 1100);
    assert.strictEqual(rows.reading.r3_ohm_comp, 101200);
    assert.strictEqual(rows.reading.array_id, V3_ARRAY);
    assert.strictEqual(rows.reading.calibration_status, 'default');
    assert.strictEqual(rows.data.swt_1, 8.23, 'swt_1 estimated with the default curve');
    assert.strictEqual(rows.data.swt_2, null, 'the open channel has no estimate');
    assert.strictEqual(rows.data.swt_3, 67.05, 'swt_3 estimated with the default curve');

    await calibrate(db);
    rows = v3Rows(db);
    assert.strictEqual(rows.data.swt_1, V3_EXPECT_SWT1, 'swt_1 recalculated with the fixture coefficients');
    assert.strictEqual(rows.data.swt_3, V3_EXPECT_SWT3, 'swt_3 recalculated with the fixture coefficients');
    assert(Number.isFinite(rows.data.swt_1) && Number.isFinite(rows.data.swt_3), 'swt_1 and swt_3 are finite');
    assert.strictEqual(rows.data.swt_2, null, 'the open channel stays null after backfill');
    assert.strictEqual(rows.reading.calibration_status, 'calibrated');
    assert.strictEqual(rows.reading.r2_ohm_comp, null);
    assert.strictEqual(rows.reading.r2_ohm_raw, null);

    const history = historyPayloads(db, rows);
    assert.strictEqual(history.device_data.payload.swt_2, null, 'history device_data payload carries swt_2 null');
    assert.strictEqual(history.device_data.payload.swt_1, V3_EXPECT_SWT1);
    assert.strictEqual(history.chameleon_readings.payload.r2_ohm_comp, null, 'history diagnostic carries R2 comp null');
    assert.strictEqual(history.chameleon_readings.payload.r2_ohm_raw, null, 'history diagnostic carries R2 raw null');
    assert.strictEqual(history.chameleon_readings.payload.ch2_open, 1);
    assert.strictEqual(history.chameleon_readings.payload.payload_version, 3);
    const dataColumns = historyHelper.buildCanonicalColumns('device_data', history.device_data.payload);
    assert.strictEqual(dataColumns.find(([n]) => n === 'swt_2')[2], null, 'canonical swt_2 is null');
    assert(dataColumns.find(([n]) => n === 'swt_1')[2] !== null, 'canonical swt_1 is set');
    const readingColumns = historyHelper.buildCanonicalColumns('chameleon_readings', history.chameleon_readings.payload);
    assert.strictEqual(readingColumns.find(([n]) => n === 'payload_version')[2], '3', 'canonical payload_version is 3');
    db.close();
  }

  // Variants: no SWT at all, before or after calibration.
  for (const [label, frame, expectTimeout] of [['timeout', V3_TIMEOUT, 1], ['ref-gross', V3_REF_GROSS, 0]]) {
    const db = v3Database();
    await deliverV3(db, frame, 42);
    await calibrate(db);
    const rows = v3Rows(db);
    assert.strictEqual(rows.reading.payload_version, 3, `${label}: payload_version 3`);
    assert.strictEqual(rows.reading.data_invalid, 1, `${label}: data_invalid=1`);
    assert.strictEqual(rows.reading.timeout, expectTimeout, `${label}: timeout flag`);
    for (const column of ['swt_1', 'swt_2', 'swt_3']) {
      assert.strictEqual(rows.data[column], null, `${label}: ${column} null after backfill`);
    }
    for (const column of ['r1_ohm_comp', 'r2_ohm_comp', 'r3_ohm_comp', 'r1_ohm_raw', 'r2_ohm_raw', 'r3_ohm_raw', 'array_id']) {
      assert.strictEqual(rows.reading[column], null, `${label}: ${column} null`);
    }
    const history = historyPayloads(db, rows);
    for (const column of ['swt_1', 'swt_2', 'swt_3']) {
      assert.strictEqual(history.device_data.payload[column], null, `${label}: history ${column} null`);
    }
    assert.strictEqual(history.chameleon_readings.payload.data_invalid, 1, `${label}: history data_invalid`);
    db.close();
  }
}

// ---- A V3 uplink from a profile whose codec predates V3 (the codec a gateway keeps when
// nothing replaces it in ChirpStack). That codec decodes the 41-byte frame as stock MOD3,
// so battery, temperature and humidity come from Chameleon bytes. Every consumer of the
// event must drop it: "Decode LSN50" (persistence), "Build Telemetry" (cloud MQTT) and the
// Agroscope forward. Valid V3, legacy V1/V2/stock frames and other ports must pass as before.
//
// The object is the old codec's real output for V3_HEALTHY_R2_OPEN (codecs/dragino_lsn50_decoder.js
// at b0bbf796, blob 0a46d4e0733c4feaa860a4901b996e0f1c44bef5). scripts/verify-lsn50-chameleon-codec.js
// verifies the same constant against the default bootstrap codec.
const OLD_CODEC_V3_OBJECT = {
  Digital_IStatus: 'L', EXTI_Trigger: 'FALSE', Door_status: 'OPEN', Work_mode: '3ADC+IIC',
  ADC_CH0V: 1.01, ADC_CH1V: 2.02, ADC_CH4V: 3.03, BatV: 19.5, TempC_SHT: 845.1, Hum_SHT: 819.9, Node_type: 'LSN50'
};
const STOCK_MOD3 = [0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x12, 0x34, 0x00, 0x00, 0x21];
const V1_FRAME = [
  0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21, 0x01, 0x00, 0x07, 0xc3,
  0x00, 0x00, 0x04, 0x4c, 0x00, 0x00, 0x27, 0x74, 0x00, 0x01, 0x8b, 0x50,
  0x00, 0x00, 0x04, 0xb0, 0x00, 0x00, 0x27, 0xd8, 0x00, 0x01, 0x8f, 0x38,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1
];
const V2_FRAME = [
  0x03, 0xf2, 0x07, 0xe4, 0x0b, 0xd6, 0x08, 0x21, 0x02, 0x00, 0x07, 0xc3,
  0x00, 0x00, 0x04, 0x4c, 0x00, 0x00, 0x27, 0x74, 0x00, 0x01, 0x8b, 0x50,
  0x28, 0x6d, 0x6a, 0xdb, 0x0f, 0x00, 0x00, 0xf1
];
assert.strictEqual(V1_FRAME.length, 44, 'V1 fixture is 44 bytes');
assert.strictEqual(V2_FRAME.length, 32, 'V2 fixture is 32 bytes');

function uplinkEvent(frame, object, fCnt, fPort = 2) {
  return {
    deviceInfo: { devEui: V3_EUI.toLowerCase(), deviceProfileName: 'LSN50 fixture', deviceProfileId: 'fixture' },
    time: '2026-11-30T06:00:00.000Z',
    fPort,
    fCnt,
    data: Buffer.from(frame).toString('base64'),
    object
  };
}
const shippedObject = (frame) => JSON.parse(JSON.stringify(codecSandbox.decodeUplink({ fPort: 2, bytes: frame }).data));

// Same contract as osi-uplink-dedup-guard: warnOncePerWindow warns once per key and window.
function dedupSpy() {
  const calls = [];
  const lastAt = new Map();
  return {
    calls,
    module: {
      isDuplicateUplink: () => false,
      warnOncePerWindow(node, context, key, nowMs, windowMs, message) {
        calls.push({ key, windowMs, message });
        if (lastAt.has(key) && nowMs - lastAt.get(key) < windowMs) return;
        lastAt.set(key, nowMs);
        node.warn(message);
      }
    }
  };
}

function countRows(db, table) {
  return db.prepare(`SELECT COUNT(*) AS n FROM ${table}`).get().n;
}

async function verifyOldCodecV3Dropped() {
  const nodeRedRoot = path.join(repoRoot, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
  const transform = require(path.join(nodeRedRoot, 'codecs/agroscope_uplink_transform'));
  const db = v3Database();

  // 1. "Decode LSN50": the old-codec V3 uplink ends there, with one bounded diagnostic.
  const spy = dedupSpy();
  let warned = 0;
  for (let i = 0; i < 3; i += 1) {
    const out = await runShipped(db, 'lsn50-decode-fn',
      { payload: uplinkEvent(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT, 60 + i) },
      { modules: { 'uplink-dedup': spy.module } });
    assert.strictEqual(out.result, null, 'old-codec V3 uplink is dropped by Decode LSN50');
    warned += out.warnings.length;
  }
  assert.strictEqual(spy.calls.length, 3, 'the diagnostic goes through warnOncePerWindow on every drop');
  assert.strictEqual(spy.calls[0].key, 'lsn50-v3-undecoded:' + V3_EUI, 'one key per device');
  assert.strictEqual(spy.calls[0].windowMs, 3600000, 'one-hour window');
  assert(spy.calls[0].message.includes(V3_EUI) && /does not decode V3/.test(spy.calls[0].message), 'diagnostic names the device and the cause');
  assert.strictEqual(warned, 1, 'three drops, one warning: the diagnostic is bounded');
  for (const missing of [undefined, null, {}]) {
    const out = await runShipped(db, 'lsn50-decode-fn', { payload: uplinkEvent(V3_HEALTHY_R2_OPEN, missing, 66) });
    assert.strictEqual(out.result, null, 'a V3 uplink with no decoded object is dropped');
    assert.deepStrictEqual(out.warnings, [], 'no dedup module, no warning, still dropped');
  }
  assert.strictEqual(countRows(db, 'device_data'), 0, 'nothing reached device_data');
  assert.strictEqual(countRows(db, 'chameleon_readings'), 0, 'nothing reached chameleon_readings');
  assert.strictEqual(countRows(db, 'dendrometer_readings'), 0, 'nothing reached dendrometer_readings');

  // 2. Valid V3 under the shipped codec is still recorded after the drops (one canonical row, linked, version 3).
  const d = await deliverV3(db, V3_HEALTHY_R2_OPEN, 67);
  assert.strictEqual(d.chameleonPayloadVersion, 3, 'valid V3 is recorded');
  const rows = v3Rows(db);
  assert.strictEqual(rows.reading.payload_version, 3, 'the recorded diagnostic is version 3');

  // 3. Everything else still passes Decode LSN50 as before.
  const legacy = [
    ['stock MOD3', STOCK_MOD3, 2, shippedObject(STOCK_MOD3), undefined],
    ['V1', V1_FRAME, 2, shippedObject(V1_FRAME), 1],
    ['V2', V2_FRAME, 2, shippedObject(V2_FRAME), 2],
    ['V3', V3_HEALTHY_R2_OPEN, 2, shippedObject(V3_HEALTHY_R2_OPEN), 3],
    ['V3 with explicit temperature', V3_HEALTHY_R2_OPEN, 2, { ...shippedObject(V3_HEALTHY_R2_OPEN), TempC1: 17 }, 3],
    ['V3-tagged, 40 bytes (stock per the codec)', V3_HEALTHY_R2_OPEN.slice(0, 40), 2, shippedObject(V3_HEALTHY_R2_OPEN.slice(0, 40)), undefined],
    ['V3 bytes on another port', V3_HEALTHY_R2_OPEN, 3, OLD_CODEC_V3_OBJECT, undefined]
  ];
  for (const [label, frame, port, object, version] of legacy) {
    const out = await runShipped(db, 'lsn50-decode-fn', { payload: uplinkEvent(frame, object, 70, port) });
    assert(out.result && out.result.formattedData, label + ' passes Decode LSN50');
    assert.strictEqual(out.result.formattedData.chameleonPayloadVersion, version, label + ' payload version');
    assert.strictEqual(out.result.formattedData.isChameleon, version === undefined ? undefined : true, label + ' Chameleon flag');
    if (version) assert.strictEqual(out.result.formattedData.tempC1, object.TempC1 ?? null, label + ' temperature');
  }

  // 4. "Build Telemetry": no cloud message for the old-codec V3 uplink, and no database access.
  let opened = 0;
  const telemetryOpts = { onDatabase: () => { opened += 1; } };
  const droppedTelemetry = await runShipped(db, '8809bb5239dfb3d4',
    { payload: uplinkEvent(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT, 80) }, telemetryOpts);
  assert.strictEqual(droppedTelemetry.result, null, 'Build Telemetry drops the old-codec V3 uplink');
  assert.strictEqual(opened, 0, 'Build Telemetry dropped it before reading any configuration');
  const setTemp = db.prepare('UPDATE devices SET temp_enabled = ? WHERE deveui = ?');
  for (const [label, frame, object, expected, enabled = 1] of [
    ['V1', V1_FRAME, shippedObject(V1_FRAME), null],
    ['V2', V2_FRAME, shippedObject(V2_FRAME), null],
    ['valid V3', V3_HEALTHY_R2_OPEN, shippedObject(V3_HEALTHY_R2_OPEN), null],
    ['explicit', V1_FRAME, { ...shippedObject(V1_FRAME), TempC1: 18.5 }, 18.5],
    ['zero', V2_FRAME, { ...shippedObject(V2_FRAME), TempC1: 0 }, 0],
    ['disabled', V1_FRAME, { ...shippedObject(V1_FRAME), TempC1: 18.5 }, null, 0],
    ['stock MOD3', STOCK_MOD3, shippedObject(STOCK_MOD3), 202]
  ]) {
    setTemp.run(enabled, V3_EUI);
    const out = await runShipped(db, '8809bb5239dfb3d4', { payload: uplinkEvent(frame, object, 81) }, telemetryOpts);
    assert(out.result && typeof out.result.payload === 'string', label + ' still reaches the cloud telemetry mirror');
    const body = JSON.parse(out.result.payload);
    assert.strictEqual(body.deviceType, 'DRAGINO_LSN50', label + ' device type');
    assert.strictEqual(body.ext_temperature_c, expected, label + ' telemetry temperature');
    assert.strictEqual(body.bat_v, 3.3, label + ' battery comes from the frame the codec read');
  }
  assert(opened > 0, 'the control uplinks did read the device configuration');

  // 5. The Agroscope forward publishes nothing for it; a plain dendrometer uplink still goes out.
  const forwardOpts = { env: { AGROSCOPE_FORWARD_ENABLED: '1' }, modules: { 'agroscope-uplink-transform': transform } };
  const droppedForward = await runShipped(db, 'agroscope-forward-fn',
    { payload: uplinkEvent(V3_HEALTHY_R2_OPEN, OLD_CODEC_V3_OBJECT, 90) }, forwardOpts);
  assert.strictEqual(droppedForward.result, null, 'Agroscope forward drops the old-codec V3 uplink');
  const forwarded = await runShipped(db, 'agroscope-forward-fn',
    { payload: uplinkEvent(STOCK_MOD3, shippedObject(STOCK_MOD3), 91) }, forwardOpts);
  assert(forwarded.result && /^OSI_dendro\//.test(forwarded.result.topic), 'a dendrometer uplink is still forwarded');

  db.close();
}

(async () => {
  const passThroughMsg = { formattedData: { devEui: 'AA', isChameleon: false } };
  const passThrough = await runFunctionNode('chameleon-readings-insert-fn', passThroughMsg);
  assert.strictEqual(passThrough.result, passThroughMsg, 'non-chameleon payload passes through unchanged');
  assert.strictEqual(passThrough.writes.length, 0, 'non-chameleon payload does not write chameleon_readings');

  const normalMsg = {
    formattedData: {
      devEui: 'a84041ffffffffff',
      timestamp: '2026-05-01T10:00:00.000Z',
      isChameleon: true,
      chameleonPayloadVersion: 1,
      chameleonStatusFlags: 0,
      chameleonCompPending: 0,
      chameleonDataInvalid: 0,
      chameleonI2cMissing: 0,
      chameleonTimeout: 0,
      chameleonTempFault: 0,
      chameleonIdFault: 0,
      chameleonCh1Open: 0,
      chameleonCh2Open: 0,
      chameleonCh3Open: 0,
      chameleonTempC: 28.43,
      chameleonR1OhmComp: 1168,
      chameleonR2OhmComp: 10257,
      chameleonR3OhmComp: 101195,
      chameleonR1OhmRaw: 1168,
      chameleonR2OhmRaw: 10257,
      chameleonR3OhmRaw: 101195,
      chameleonArrayId: '286D6ADB0F0000F1',
      adcV: 0.085,
      adcCh1V: 0.521,
      adcCh4V: 0.002,
      batV: 3.6,
      rawPayloadB64: 'AAECAwQ=',
      fPort: 2,
      fCnt: 123,
    },
  };
  const normal = await runFunctionNode('chameleon-readings-insert-fn', normalMsg);
  assert.strictEqual(normal.result, normalMsg, 'normal chameleon payload passes downstream');
  assert.strictEqual(normal.writes.length, 1, 'normal chameleon payload writes one row');
  assert(normal.writes[0].sql.includes('INSERT INTO chameleon_readings'), 'normal write targets chameleon_readings');
  // params: deveui(0) recorded_at(1) payload_version(2) status_flags(3) data_invalid(4)
  //         comp_pending(5) i2c_missing(6) timeout(7) temp_fault(8) id_fault(9)
  //         ch1_open(10) ch2_open(11) ch3_open(12) temp_c(13) r1_ohm_comp(14)
  //         r2_ohm_comp(15) r3_ohm_comp(16) r1_ohm_raw(17) r2_ohm_raw(18) r3_ohm_raw(19)
  //         array_id(20) adc_ch0v(21) adc_ch1v(22) adc_ch4v(23) bat_v(24)
  //         payload_b64(25) f_port(26) f_cnt(27) calibration_status(28)
  assert.strictEqual(normal.writes[0].params.length, 29, 'normal write uses all insert parameters');
  assert.strictEqual(normal.writes[0].params[0], 'A84041FFFFFFFFFF', 'devEui is stored uppercase');
  assert.strictEqual(normal.writes[0].params[4], 0, 'data_invalid is stored for valid data');
  assert.strictEqual(normal.writes[0].params[5], 0, 'comp_pending flag is persisted');
  assert.strictEqual(normal.writes[0].params[6], 0, 'i2c_missing flag is persisted');
  assert.strictEqual(normal.writes[0].params[13], 28.43, 'temp_c is stored for valid data');
  assert.strictEqual(normal.writes[0].params[14], 1168, 'r1_ohm_comp is stored for valid data');
  assert.strictEqual(normal.writes[0].params[17], 1168, 'r1_ohm_raw is stored for valid data');
  assert.strictEqual(normal.writes[0].params[20], '286D6ADB0F0000F1', 'array_id is stored for valid data');
  assert.strictEqual(normal.writes[0].params[25], 'AAECAwQ=', 'payload_b64 stores the LoRaWAN payload base64');
  assert.strictEqual(normal.writes[0].params[26], 2, 'f_port is stored when present');
  assert.strictEqual(normal.writes[0].params[27], 123, 'f_cnt is stored when present');
  assert.strictEqual(normal.closeCount, 1, 'normal write closes the database handle');
  assertStatus(normal.statuses[0], { fill: 'green', shape: 'dot', text: 'Chameleon stored a84041ffffffffff' }, 'valid flags show green status');

  const unknownFlagsMsg = JSON.parse(JSON.stringify(normalMsg));
  unknownFlagsMsg.formattedData.chameleonStatusFlags = null;
  const unknownFlags = await runFunctionNode('chameleon-readings-insert-fn', unknownFlagsMsg);
  assert.strictEqual(unknownFlags.writes[0].params[3], null, 'unknown status_flags stores NULL');
  assert.strictEqual(unknownFlags.writes[0].params[4], 0, 'unknown flags with valid data stores data_invalid=0');
  assertStatus(unknownFlags.statuses[0], { fill: 'grey', shape: 'dot', text: 'Chameleon stored a84041ffffffffff' }, 'unknown flags show grey status');

  const v2Msg = JSON.parse(JSON.stringify(normalMsg));
  v2Msg.formattedData.chameleonPayloadVersion = 2;
  delete v2Msg.formattedData.chameleonR1OhmRaw;
  delete v2Msg.formattedData.chameleonR2OhmRaw;
  delete v2Msg.formattedData.chameleonR3OhmRaw;
  const v2 = await runFunctionNode('chameleon-readings-insert-fn', v2Msg);
  assert.strictEqual(v2.writes.length, 1, 'v2 chameleon payload writes one row');
  assert.strictEqual(v2.writes[0].params[2], 2, 'payload_version stores v2');
  assert.strictEqual(v2.writes[0].params[14], 1168, 'v2 r1_ohm_comp is stored');
  assert.strictEqual(v2.writes[0].params[17], null, 'v2 omitted r1_ohm_raw stores NULL');
  assert.strictEqual(v2.writes[0].params[18], null, 'v2 omitted r2_ohm_raw stores NULL');
  assert.strictEqual(v2.writes[0].params[19], null, 'v2 omitted r3_ohm_raw stores NULL');

  const v2InvalidMsg = JSON.parse(JSON.stringify(v2Msg));
  v2InvalidMsg.formattedData.chameleonStatusFlags = 1;
  v2InvalidMsg.formattedData.chameleonDataInvalid = 1;
  v2InvalidMsg.formattedData.chameleonI2cMissing = null;
  v2InvalidMsg.formattedData.chameleonTimeout = null;
  v2InvalidMsg.formattedData.chameleonCh1Open = null;
  v2InvalidMsg.formattedData.chameleonCh2Open = null;
  v2InvalidMsg.formattedData.chameleonCh3Open = null;
  v2InvalidMsg.formattedData.chameleonTempC = 0;
  v2InvalidMsg.formattedData.chameleonR1OhmComp = 0;
  v2InvalidMsg.formattedData.chameleonArrayId = 'SHOULD_NOT_STORE';
  const v2Invalid = await runFunctionNode('chameleon-readings-insert-fn', v2InvalidMsg);
  assert.strictEqual(v2Invalid.writes[0].params[3], 1, 'v2 simplified status_flags stores data-invalid bit');
  assert.strictEqual(v2Invalid.writes[0].params[4], 1, 'v2 data_invalid column stores computed invalid state');
  assert.strictEqual(v2Invalid.writes[0].params[5], 0, 'v2 comp_pending is 0 when bit 0x80 not set in status_flags=1');
  assert.strictEqual(v2Invalid.writes[0].params[6], null, 'v2 i2c_missing remains NULL when not sent');
  assert.strictEqual(v2Invalid.writes[0].params[7], null, 'v2 timeout remains NULL when not sent');
  assert.strictEqual(v2Invalid.writes[0].params[10], null, 'v2 ch1_open remains NULL when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[11], null, 'v2 ch2_open remains NULL when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[12], null, 'v2 ch3_open remains NULL when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[13], null, 'v2 temp_c is nulled when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[14], null, 'v2 r1_ohm_comp is nulled when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[15], null, 'v2 r2_ohm_comp is nulled when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[16], null, 'v2 r3_ohm_comp is nulled when data_invalid is set');
  assert.strictEqual(v2Invalid.writes[0].params[20], null, 'v2 array_id is nulled when data_invalid is set');
  assertStatus(v2Invalid.statuses[0], { fill: 'yellow', shape: 'dot', text: 'Chameleon stored a84041ffffffffff' }, 'nonzero flags show yellow status');

  const faultMsg = JSON.parse(JSON.stringify(normalMsg));
  faultMsg.formattedData.chameleonI2cMissing = 1;
  faultMsg.formattedData.chameleonStatusFlags = 1;
  faultMsg.formattedData.chameleonTempC = 0;
  faultMsg.formattedData.chameleonR1OhmComp = 0;
  faultMsg.formattedData.chameleonR1OhmRaw = 0;
  faultMsg.formattedData.chameleonArrayId = 'SHOULD_NOT_STORE';
  const fault = await runFunctionNode('chameleon-readings-insert-fn', faultMsg);
  assert.strictEqual(fault.writes.length, 1, 'fault chameleon payload still writes one row');
  assert.strictEqual(fault.writes[0].params[4], 1, 'data_invalid is set when i2c_missing is set');
  assert.strictEqual(fault.writes[0].params[6], 1, 'i2c_missing flag is persisted');
  assert.strictEqual(fault.writes[0].params[13], null, 'temp_c is nulled when data is invalid');
  assert.strictEqual(fault.writes[0].params[14], null, 'r1_ohm_comp is nulled when data is invalid');
  assert.strictEqual(fault.writes[0].params[17], null, 'r1_ohm_raw is nulled when data is invalid');
  assert.strictEqual(fault.writes[0].params[20], null, 'array_id is nulled when data is invalid');

  const tempFaultMsg = JSON.parse(JSON.stringify(normalMsg));
  tempFaultMsg.formattedData.chameleonTempFault = 1;
  tempFaultMsg.formattedData.chameleonStatusFlags = 4;
  tempFaultMsg.formattedData.chameleonTempC = 0;
  const tempFault = await runFunctionNode('chameleon-readings-insert-fn', tempFaultMsg);
  assert.strictEqual(tempFault.writes[0].params[8], 1, 'temp_fault flag is persisted');
  assert.strictEqual(tempFault.writes[0].params[13], null, 'temp_c is nulled on temp_fault');
  assert.strictEqual(tempFault.writes[0].params[14], 1168, 'r1_ohm_comp is preserved on temp_fault-only frames');
  assert.strictEqual(tempFault.writes[0].params[20], '286D6ADB0F0000F1', 'array_id is preserved on temp_fault-only frames');

  const emptyFieldMsg = JSON.parse(JSON.stringify(normalMsg));
  emptyFieldMsg.formattedData.chameleonTempC = '';
  emptyFieldMsg.formattedData.chameleonR1OhmComp = '';
  emptyFieldMsg.formattedData.fCnt = undefined;
  const emptyFields = await runFunctionNode('chameleon-readings-insert-fn', emptyFieldMsg);
  assert.strictEqual(emptyFields.writes[0].params[13], null, 'empty temp string stores NULL');
  assert.strictEqual(emptyFields.writes[0].params[14], null, 'empty resistance string stores NULL');
  assert.strictEqual(emptyFields.writes[0].params[27], null, 'missing fCnt stores NULL');

  assert.strictEqual(normal.transactions, 1, 'normal write uses one scoped transaction');

  // Issue #356: a message carrying its device_data id links the diagnostic.
  const linkedMsg = JSON.parse(JSON.stringify(normalMsg));
  linkedMsg.formattedData.deviceDataId = 77;
  const linked = await runFunctionNode('chameleon-readings-insert-fn', linkedMsg);
  assert.strictEqual(linked.result, linkedMsg, 'linked chameleon payload passes downstream');
  assert.strictEqual(linked.transactions, 1, 'diagnostic and link share one transaction');
  assert.strictEqual(linked.writes.length, 2, 'linked payload writes the diagnostic and its link');
  assert(linked.writes[0].sql.endsWith(' RETURNING id'), 'diagnostic insert returns its row id');
  assert(linked.writes[1].sql.includes('INSERT INTO chameleon_reading_links'), 'second write is the link');
  assert.strictEqual(linked.writes[1].params.length, 2, 'link has two parameters');
  assert.strictEqual(linked.writes[1].params[0], 1, 'link uses the returned diagnostic id');
  assert.strictEqual(linked.writes[1].params[1], 77, 'link uses this uplink device_data id');
  assert.strictEqual(linked.closeCount, 1, 'linked write closes the database handle');

  await verifyV3EndToEnd();
  await verifyOldCodecV3Dropped();

  console.log('LSN50 Chameleon persistence checks passed');
})().catch((error) => {
  console.error(error);
  process.exit(1);
});
