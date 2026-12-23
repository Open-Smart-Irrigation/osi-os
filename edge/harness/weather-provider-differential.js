'use strict';
// Item 11c oracle for weather-provider-tick: runs the 0.9 module
// (osi-weather-provider runTick and httpDeps, through osi-db-helper, as the
// flow's weather-provider-fn does) over the synthetic scenarios and writes
// the golden that TestWeatherProviderModuleDifferential compares the Go port
// with.
//
// node weather-provider-differential.js OUT PRELOAD CHECKER NODE_MODULES [--writers]
//
// Run it under the pinned Node 20.18.3, in a box with no network but lo, with
// PRELOAD loaded first (--require). OUT must not exist; its parent must.
// - The recorder is a TLS server on 127.0.0.1 in this process, with a
//   synthetic CA and one leaf for both provider names, generated here with
//   openssl. Nothing leaves OUT.
// - Each scenario runs in its own child process (fresh module state), started
//   with --require PRELOAD, OSI_WEATHER_GUARD_TARGET set to the recorder and
//   NODE_EXTRA_CA_CERTS set to the synthetic CA. The child's guard log must
//   pass the checker with roster node/other/0 and --positive, and its mapped
//   TLS connects must equal the requests the recorder saw.
// - The recorder answers each path from the scenario's list in order and 404
//   once the list is used up; every answer carries Connection: close.
// Ends with "WEATHER DIFFERENTIAL ORACLE OK <golden sha256>" or exits 1.
const fs = require('node:fs'), path = require('node:path'), https = require('node:https'), http = require('node:http');
const crypto = require('node:crypto');
const { spawn, execFileSync } = require('node:child_process');

const ROOT = path.resolve(__dirname, '..', '..');
const NODE_RED = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const MODULE = path.join(NODE_RED, 'osi-weather-provider/index.js');
const DB_HELPER = path.join(NODE_RED, 'osi-db-helper');
const SEED = path.join(ROOT, 'database/farming.db');
const writers = process.argv.at(-1) === '--writers';
const SCENARIOS = path.join(ROOT, 'edge/go/cmd/osi-edge/testdata', writers ? 'weather-writers' : 'weather-provider', 'scenarios.json');
// osi-weather-provider/index.js at f7466016 (and at dc878ef9).
const MODULE_BLOB = '0ab6b38b11fd1af0cf2451b15d1c944a65f659fb';
const NODE_VERSION = 'v20.18.3';

const sha256 = (data) => crypto.createHash('sha256').update(data).digest('hex');
const gitBlob = (data) => crypto.createHash('sha1').update('blob ' + data.length + '\0').update(data).digest('hex');

// The SQL both backends dump after every tick (created_at is the insert time
// and is left out).
const DUMP = {
  weather_locations: 'SELECT location_key, provider, latitude, typeof(latitude) AS latitude_type, longitude, typeof(longitude) AS longitude_type, timezone, ' +
    'station_id, station_name, station_distance_km, typeof(station_distance_km) AS station_distance_km_type, station_resolved_at, ' +
    'last_fetch_at, last_success_at, last_error FROM weather_locations ORDER BY location_key',
  weather_provider_hours: 'SELECT location_key, hour_start, air_temperature_c, typeof(air_temperature_c) AS air_temperature_c_type, ' +
    'relative_humidity_pct, typeof(relative_humidity_pct) AS relative_humidity_pct_type, rain_mm, typeof(rain_mm) AS rain_mm_type, ' +
    'wind_speed_mps, typeof(wind_speed_mps) AS wind_speed_mps_type, global_radiation_wm2, typeof(global_radiation_wm2) AS global_radiation_wm2_type, ' +
    'et0_mm, typeof(et0_mm) AS et0_mm_type, fetched_at, station_id FROM weather_provider_hours ORDER BY location_key, hour_start',
};

// A response body: text is UTF-8, latin1 is one byte per character.
function body(response) {
  if (typeof response.latin1 === 'string') {
    if (/[^\x00-\xff]/.test(response.latin1)) throw new Error('latin1 body with a character above 0xFF');
    return Buffer.from(response.latin1, 'latin1');
  }
  return Buffer.from(response.text || '', 'utf8');
}

if (process.argv[2] === '--child') child().catch((e) => { console.error(e && e.stack || e); process.exit(1); });
else parent().catch((e) => { console.error(e && e.stack || e); process.exit(1); });

async function parent() {
  const [OUT, PRELOAD, CHECKER, NODE_MODULES] = process.argv.slice(2);
  for (const p of [OUT, PRELOAD, CHECKER, NODE_MODULES]) if (!p || !path.isAbsolute(p)) throw new Error('usage: OUT PRELOAD CHECKER NODE_MODULES (absolute)');
  if (process.version !== NODE_VERSION) throw new Error('node ' + process.version + ', want ' + NODE_VERSION);
  const moduleBytes = fs.readFileSync(MODULE);
  if (gitBlob(moduleBytes) !== MODULE_BLOB) throw new Error('osi-weather-provider/index.js blob ' + gitBlob(moduleBytes) + ', want ' + MODULE_BLOB);
  fs.mkdirSync(OUT, { recursive: false });
  const scenariosBytes = fs.readFileSync(SCENARIOS);
  const seedBytes = fs.readFileSync(SEED);
  const { scenarios } = JSON.parse(scenariosBytes.toString('utf8'));
  console.log('module blob ' + MODULE_BLOB + ', scenarios sha256 ' + sha256(scenariosBytes) + ', seed sha256 ' + sha256(seedBytes));

  const certs = path.join(OUT, 'certs');
  fs.mkdirSync(certs);
  const ssl = (...args) => execFileSync('openssl', args, { cwd: certs, stdio: ['ignore', 'pipe', 'pipe'] });
  ssl('req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes', '-keyout', 'ca.key', '-out', 'ca.pem', '-days', '2', '-subj', '/CN=osi 11c synthetic test CA');
  ssl('req', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes', '-keyout', 'leaf.key', '-out', 'leaf.csr', '-subj', '/CN=api.open-meteo.com');
  fs.writeFileSync(path.join(certs, 'leaf.ext'), 'subjectAltName=DNS:api.open-meteo.com,DNS:data.geo.admin.ch\nextendedKeyUsage=serverAuth\n');
  ssl('x509', '-req', '-in', 'leaf.csr', '-CA', 'ca.pem', '-CAkey', 'ca.key', '-CAcreateserial', '-out', 'leaf.pem', '-days', '2', '-extfile', 'leaf.ext');
  const CA = path.join(certs, 'ca.pem');

  // Recorder state for the scenario that runs now.
  let queues = new Map();
  let requests = [];
  const server = https.createServer({ key: fs.readFileSync(path.join(certs, 'leaf.key')), cert: fs.readFileSync(path.join(certs, 'leaf.pem')) }, (req, res) => {
    requests.push({ method: req.method, host: req.headers.host == null ? null : req.headers.host, url: req.url, ua: req.headers['user-agent'] == null ? null : req.headers['user-agent'] });
    const pathname = new URL(req.url, 'https://recorder.invalid').pathname;
    const queue = queues.get(pathname) || [];
    const response = queue.length ? queue.shift() : { status: 404, text: 'no synthetic response' };
    const data = body(response);
    const headers = { 'Content-Type': 'text/plain', Connection: 'close', 'Content-Length': data.length + (response.truncate ? 10 : 0) };
    res.writeHead(response.status, headers);
    if (response.truncate) res.write(data, () => res.socket.destroy());
    else res.end(data);
  });
  server.on('tlsClientError', () => {});
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const TARGET = '127.0.0.1:' + server.address().port;
  console.log('recorder ' + TARGET + ', synthetic CA sha256 ' + sha256(fs.readFileSync(CA)));

  const golden = {
    _comment: 'Generated by edge/harness/weather-provider-differential.js from the 0.9 module; do not edit.',
    module: { path: path.relative(ROOT, MODULE), blob: MODULE_BLOB },
    node: process.version,
    scenariosSha256: sha256(scenariosBytes),
    seedSha256: sha256(seedBytes),
    scenarios: [],
  };
  let failed = false;
  for (let index = 0; index < scenarios.length; index += 1) {
    const scenario = scenarios[index];
    queues = new Map(Object.entries(scenario.responses).map(([p, list]) => [p, list.slice()]));
    requests = [];
    const dir = path.join(OUT, 's' + index);
    fs.mkdirSync(dir);
    const log = path.join(dir, 'guard.jsonl');
    const env = { PATH: '/usr/bin', HOME: dir, TZ: 'UTC', LANG: 'C.UTF-8', NODE_PATH: NODE_MODULES, NODE_EXTRA_CA_CERTS: CA, OSI_WEATHER_GUARD_LOG: log, OSI_WEATHER_GUARD_TARGET: TARGET };
    const child = spawn(process.execPath, ['--require', PRELOAD, __filename, '--child', String(index), dir, ...(writers ? ['--writers'] : [])], { env, stdio: ['ignore', 'pipe', 'pipe', 'ipc'] });
    let stdout = '', stderr = '', results = null, seenRequests = 0;
    child.stdout.on('data', (d) => { stdout += d; });
    child.stderr.on('data', (d) => { stderr += d; });
    child.on('message', (message) => {
      if (message.op === 'begin') { requests = []; child.send({ op: 'begun' }); }
      else if (message.op === 'end') { seenRequests += requests.length; child.send({ op: 'requests', requests }); requests = []; }
      else if (message.op === 'result') results = message.results;
    });
    const { code, signal } = await new Promise((resolve) => child.on('exit', (code, signal) => resolve({ code, signal })));
    fs.writeFileSync(path.join(dir, 'stdout.txt'), stdout);
    fs.writeFileSync(path.join(dir, 'stderr.txt'), stderr);
    const unused = [...queues].filter(([, list]) => list.length).map(([p, list]) => p + ' x' + list.length);
    let check;
    try {
      const out = execFileSync('python3', ['-I', CHECKER, log, '--roster', 'node/other/0', '--positive', '--json'], { encoding: 'utf8' });
      const lines = out.trim().split('\n');
      check = { ok: lines.at(-1).startsWith('WEATHER GUARD LOG OK'), last: lines.at(-1), groups: lines.slice(0, -1).map((l) => JSON.parse(l)) };
    } catch (e) {
      check = { ok: false, last: String(e.stdout || e.message).trim().split('\n').at(-1), groups: [] };
    }
    const counts = check.groups.length === 1 ? check.groups[0].counts : null;
    const problems = [];
    if (code !== 0 || signal) problems.push('child exit ' + code + ' signal ' + signal + ': ' + stderr.slice(0, 400));
    if (!results || results.length !== scenario.ticks.length) problems.push('results for ' + (results ? results.length : 0) + ' of ' + scenario.ticks.length + ' ticks');
    if (!check.ok) problems.push('guard log: ' + check.last);
    if (counts && counts.tlsMapped !== seenRequests) problems.push('tlsMapped ' + counts.tlsMapped + ' but the recorder saw ' + seenRequests + ' requests');
    if (unused.length) problems.push('responses never served: ' + unused.join(', '));
    console.log((problems.length ? 'FAIL ' : 'ok   ') + scenario.name + ': ' + scenario.ticks.length + ' ticks, ' + seenRequests + ' requests, guard ' + JSON.stringify(counts) + (problems.length ? ' -- ' + problems.join('; ') : ''));
    if (problems.length) { failed = true; continue; }
    golden.scenarios.push({ name: scenario.name, ticks: results });
  }
  server.close();
  if (failed) { console.log('WEATHER DIFFERENTIAL ORACLE FAILED'); process.exit(1); }
  const text = JSON.stringify(golden, null, 1) + '\n';
  fs.writeFileSync(path.join(OUT, 'golden.json'), text);
  console.log('WEATHER DIFFERENTIAL ORACLE OK ' + sha256(text));
}

// One scenario in its own process: the flow function's steps, tick by tick.
async function child() {
  const index = Number(process.argv[3]);
  const dir = process.argv[4];
  const scenario = JSON.parse(fs.readFileSync(SCENARIOS, 'utf8')).scenarios[index];
  const dbPath = path.join(dir, 'farming.db');
  fs.copyFileSync(SEED, dbPath);
  const osiDb = require(DB_HELPER);
  const weather = require(MODULE);
  const ipc = (op, reply) => new Promise((resolve) => {
    const on = (message) => { if (message.op === reply) { process.removeListener('message', on); resolve(message); } };
    process.on('message', on);
    process.send({ op });
  });
  const setup = new osiDb.Database(dbPath);
  for (const sql of scenario.sql) await setup.run(sql, []);
  const results = [];
  for (const [index, nowIso] of scenario.ticks.entries()) {
    if (writers) {
      for (const sql of scenario.before[index]) await setup.run(sql, []);
      results.push(await writerTick(setup, nowIso, scenario.deploymentDefault));
      continue;
    }
    await ipc('begin', 'begun');
    // weather-provider-fn (flows.json), with node.warn recorded.
    const warnings = [];
    let summary = null, thrown = null;
    const db = new osiDb.Database(dbPath);
    const client = {
      all: (sql, params) => Promise.resolve(db.all(sql, params || [])),
      run: (sql, params) => Promise.resolve(db.run(sql, params || [])).then(() => undefined),
    };
    const close = () => new Promise((res) => db.close(() => res()));
    try {
      summary = await weather.runTick({
        db: client,
        nowIso,
        deploymentDefault: scenario.deploymentDefault,
        deps: weather.httpDeps({ http, https }),
        warn: (message) => warnings.push(message),
      });
    } catch (error) {
      thrown = String(error && error.message ? error.message : error);
    } finally {
      await close();
    }
    const { requests } = await ipc('end', 'requests');
    const tables = {};
    const present = new Set((await db.all("SELECT name FROM sqlite_master WHERE type = 'table'", [])).map((r) => r.name));
    for (const [table, sql] of Object.entries(DUMP)) tables[table] = present.has(table) ? await db.all(sql, []) : null;
    results.push({ now: nowIso, summary, thrown, warnings, requests, tables });
  }
  process.send({ op: 'result', results }, () => process.exit(0));
}

// Feed the downstream stages prefilled provider rows. No provider runs.
async function writerTick(db, nowIso, deploymentDefault) {
  const station = require(path.join(NODE_RED, 'osi-station-hours'));
  const daily = require(path.join(NODE_RED, 'osi-agronomy-daily'));
  const warnings = [];
  const params = { db, nowIso, deploymentDefault, warn: (message) => warnings.push(message) };
  const stationSummary = await station.aggregateStationHours(params);
  const hours = await db.all('SELECT * FROM weather_station_hours ORDER BY deveui, hour_start', []);
  const events = async () => {
    const rows = await db.all("SELECT aggregate_key, op, payload_json, sync_version FROM sync_outbox WHERE aggregate_type='ZONE_AGRONOMY' ORDER BY rowid", []);
    return rows.map(({ aggregate_key, op, payload_json, sync_version }) =>
      ({ aggregate_key, op, payload: JSON.parse(payload_json), sync_version }));
  };
  const afterStation = await events();
  const dailySummary = await daily.runDaily(params);
  const days = await db.all('SELECT * FROM zone_daily_agronomy ORDER BY zone_id, date', []);
  return { nowIso, hours, days, afterStation, afterDaily: await events(), stationSummary, dailySummary, warnings };
}
