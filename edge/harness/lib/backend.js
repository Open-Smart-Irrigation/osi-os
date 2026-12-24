'use strict';
// Starts a backend for T1 and returns one neutral handle:
//   { name, http, mqtt, db, control: {radio(), mqtt(), cloud?, settle(), timer(name)}, stop() }
// "node-red" is the oracle (release-smoke runtime, unmodified). Any other
// backend is a command line that honours BACKEND-CONTRACT.md in this folder.
const fs = require('node:fs'), path = require('node:path'), http = require('node:http');
const { spawn, spawnSync, execFileSync } = require('node:child_process');
const ROOT = path.resolve(__dirname, '../../..');
const TIMERS = require('../timers.json');

// Synthetic identity shared by both backends (no real deployment values).
// The CHIRPSTACK_PROFILE_* ids mirror the stand-in's seeded device profiles
// (edge/harness/chirpstack-standin.js), the same values the oracle sets.
const SHARED_ENV = {
  AUTH_TOKEN_SECRET: 'synthetic-smoke-secret', TZ: 'UTC',
  CHIRPSTACK_APP_ACTUATORS: 'synthetic-actuators-app', CHIRPSTACK_APP_SENSORS: 'synthetic-sensors-app',
  CHIRPSTACK_API_KEY: 'synthetic', CHIRPSTACK_TENANT_ID: 'synthetic-tenant',
  DEVICE_EUI: '0016C001F1000001', LINK_GATEWAY_DEVICE_EUI: '0016C001F1000001',
  ...require('../chirpstack-standin').ENV,
  DEVICE_MQTT_PASSWORD: 'synthetic',
};

function request(port, method, p, body, headers = {}, timeout = 15000) {
  return new Promise((resolve, reject) => {
    const data = body === undefined ? undefined : (typeof body === 'string' || Buffer.isBuffer(body) ? body : JSON.stringify(body));
    const h = { ...headers };
    if (data !== undefined) { h['content-type'] = h['content-type'] || 'application/json'; h['content-length'] = Buffer.byteLength(data); }
    const req = http.request({ host: '127.0.0.1', port, path: p, method, headers: h }, (res) => {
      const chunks = []; res.on('data', (c) => chunks.push(c));
      res.on('end', () => resolve({ status: res.statusCode, headers: res.headers, raw: Buffer.concat(chunks) }));
    });
    req.setTimeout(timeout, () => { req.destroy(new Error('timeout ' + method + ' ' + p)); });
    req.on('error', reject); req.end(data);
  });
}
const ctl = async (port, p, body) => {
  const r = await request(port, body === undefined ? 'GET' : 'POST', p, body, {}, 60000);
  const j = JSON.parse(r.raw.toString() || 'null');
  if (r.status !== 200) throw new Error('control ' + p + ': ' + JSON.stringify(j));
  return j;
};
async function waitFile(file, child, label, ms = 120000) {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    // The file exists before its content does; the writer ends it with a newline.
    const text = fs.existsSync(file) ? fs.readFileSync(file, 'utf8') : '';
    if (text.endsWith('\n')) return JSON.parse(text);
    if (child.exitCode !== null || child.signalCode !== null) {
      throw new Error(label + ' exited ' + (child.signalCode || child.exitCode));
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(label + ' not ready in ' + ms + ' ms');
}

// Opt-in V8 coverage of the oracle process (read by ../coverage-report.js):
// one directory per run, named after the recording's output directory.
function coverageEnv(run) {
  if (!process.env.OSI_ORACLE_COVERAGE_DIR) return {};
  const dir = path.join(path.resolve(process.env.OSI_ORACLE_COVERAGE_DIR), path.basename(path.dirname(run)));
  fs.mkdirSync(dir, { recursive: true });
  return { NODE_V8_COVERAGE: dir };
}

function oracleExecutable() {
  const pinned = /OSI_SMOKE_NODE_VERSION:\s*'([^']+)'/.exec(fs.readFileSync(path.join(ROOT, '.github/workflows/release-smoke.yml'), 'utf8'))[1];
  return { pinned, oracleNode: process.env.OSI_ORACLE_NODE || path.join(process.env.HOME || '', '.local/node-v' + pinned + '-linux-x64/bin/node') };
}

const CLOUD_BROKER_ID = 'ec43625ea99685a6';
const connectEnv = ({ eui, password }) => ({ DEVICE_EUI: eui, DEVICE_MQTT_PASSWORD: password });

const { guiFixture } = require('./gui-fixture');
const { stubPath } = require('./reboot-guard');
const { seedHost, confine } = require('./host-fs');
// A synthetic host is a provisioned gateway: the init passes the version the
// image wrote to UCI. Without one the two releases name their own default
// (edge/DELTAS.md, firmware version), which every heartbeat would repeat.
const HOST_ENV = { FIRMWARE_VERSION: '0.0.0-synthetic' };

async function startNodeRed({ run, scoped = false, cloud = false, log, reuseDb = false, brokers, cloudConnect, threadpoolSize = 4, extraEnv = {}, onSpawn, host }) {
  fs.mkdirSync(path.join(run, 'data/db'), { recursive: true });
  if (host) seedHost(run, host);
  if (reuseDb) fs.accessSync(path.join(run, 'data/db/farming.db'));
  else {
    const seed = spawnSync(process.execPath, ['scripts/build-seed-db.js', '--out', path.join(run, 'data/db/farming.db')], { cwd: ROOT, encoding: 'utf8' });
    fs.writeFileSync(path.join(run, 'seed.log'), seed.stdout + seed.stderr);
    if (seed.status !== 0) throw new Error('seed build failed: ' + seed.stderr);
  }
  const ready = path.join(run, 'oracle-ready.json');
  fs.rmSync(ready, { force: true });
  // The oracle must run the Node version the device and the release smoke run
  // (.github/workflows/release-smoke.yml OSI_SMOKE_NODE_VERSION). Under a newer
  // Node, node_sqlite3 binds to Node's own embedded SQLite and the oracle runs
  // a different engine from the device (found 23 Nov: 3.51.2 instead of 3.44.2).
  const { pinned, oracleNode } = oracleExecutable();
  const actual = spawnSync(oracleNode, ['-p', 'process.versions.node'], { encoding: 'utf8' });
  if (actual.status !== 0 || actual.stdout.trim() !== pinned) throw new Error('oracle needs Node ' + pinned + ' at ' + oracleNode + ' (set OSI_ORACLE_NODE); got ' + (actual.stdout || actual.stderr || '').trim());
  // reboot-guard.js: reboot, poweroff, halt and shutdown resolve to stubs
  // that exit 1, or the oracle does not start. PATH comes last so that no
  // extraEnv can replace it.
  const PATH = stubPath(run);
  const out = fs.openSync(log || path.join(run, 'oracle.log'), 'w');
  const child = spawn(oracleNode, ['--max-old-space-size=1536', path.join(__dirname, '../oracle-node-red.js')], {
    cwd: ROOT, stdio: ['ignore', out, out],
    env: { HOME: run, LANG: 'C.UTF-8', TZ: 'UTC', TMPDIR: run, UV_THREADPOOL_SIZE: String(threadpoolSize),
      OSI_SMOKE_RUNTIME: 'image', OSI_SMOKE_RUN: run, OSI_EDGE_GUI_DIR: guiFixture(run), OSI_ORACLE_READY_FILE: ready, OSI_ORACLE_SCOPED: scoped ? '1' : '0',
      OSI_HARNESS_CLOUD: cloud ? '1' : '0', OSI_HARNESS_PODMAN_HOME: process.env.HOME, XDG_RUNTIME_DIR: process.env.XDG_RUNTIME_DIR,
      ...(brokers && { OSI_HARNESS_LOCAL_PORT: String(brokers.local), OSI_HARNESS_CLOUD_URL: brokers.cloud }),
      ...(cloudConnect && { OSI_HARNESS_CLOUD_CONNECT: JSON.stringify(cloudConnect) }),
      ...(host && { OSI_HARNESS_HOST: '1', ...HOST_ENV }),
      ...coverageEnv(run), ...extraEnv, PATH },
    });
  fs.closeSync(out);
  onSpawn?.(child);
  const info = await waitFile(ready, child, 'node-red oracle').catch((error) => {
    child.kill('SIGTERM');
    throw error;
  });
  return {
    name: 'node-red', http: info.http, mqtt: info.mqtt, db: info.db, info, child, hostRoot: host && run,
    control: {
      radio: () => ctl(info.control, '/radio'), mqtt: () => ctl(info.control, '/mqtt'),
      cloud: cloud ? (action) => ctl(info.control, '/cloud', action && { action }) : undefined,
      settle: () => ctl(info.control, '/settle', {}),
      timer: (name) => { const id = TIMERS[name] && TIMERS[name]['node-red']; if (!id) throw new Error('unknown timer ' + name); return ctl(info.control, '/inject', { id }); },
      backup: (to) => ctl(info.control, '/backup', { to }),
      logs: () => ctl(info.control, '/logs'),
    },
    async stop() {
      if (child.exitCode !== null || child.signalCode !== null) return;
      try { await ctl(info.control, '/stop', {}); } finally {
        await new Promise((r) => child.exitCode !== null || child.signalCode !== null ? r() : child.once('exit', r));
      }
    },
  };
}

// --init-env: the backend gets exactly the environment the osi-edge init
// derives on a device (edge/package/test/init-env.sh) from a synthetic root:
// UCI carries the keys node-red.init reads from UCI; .chirpstack.env carries
// the keys Node-RED only gets through settings.js. Harness plumbing (database,
// ports, stand-in URLs, test hooks) is the only addition; SHARED_ENV is not
// used, so a variable the init forgets stays unset.
const STANDIN = require('../chirpstack-standin');
const PROCD_PROFILE_KEYS = { KIWI: 'kiwi', STREGA: 'strega', LSN50: 'lsn50', CLOVER: 'clover', S2120: 's2120', SDI12: 'sdi12', RAK10701: 'rak10701' };
function initEnv(run, { radio, scoped }) {
  const write = (rel, text, mode) => { const f = path.join(run, rel); fs.mkdirSync(path.dirname(f), { recursive: true }); fs.writeFileSync(f, text, { mode }); };
  const uci = { device_eui: SHARED_ENV.DEVICE_EUI, link_gateway_device_eui: SHARED_ENV.LINK_GATEWAY_DEVICE_EUI, mqtt_password: 'synthetic',
    scoped_access_enabled: scoped ? '1' : '0', chirpstack_app_sensors: SHARED_ENV.CHIRPSTACK_APP_SENSORS, chirpstack_app_actuators: SHARED_ENV.CHIRPSTACK_APP_ACTUATORS };
  const fileEnv = { CHIRPSTACK_API_URL: radio, CHIRPSTACK_API_KEY: SHARED_ENV.CHIRPSTACK_API_KEY };
  for (const [name, value] of Object.entries(STANDIN.ENV)) {
    const key = PROCD_PROFILE_KEYS[name.replace('CHIRPSTACK_PROFILE_', '')];
    if (key) uci['chirpstack_profile_' + key] = value; else fileEnv[name] = value;
  }
  write('etc/TZ', (process.env.OSI_HARNESS_INIT_TZ || 'UTC') + '\n');
  write('uci', Object.entries(uci).map(([k, v]) => 'osi-server.cloud.' + k + '=' + v + '\n').join(''));
  write('srv/node-red/.chirpstack.env', Object.entries(fileEnv).map(([k, v]) => k + '=' + v + '\n').join(''), 0o600);
  write('data/db/osi_auth_token_secret', SHARED_ENV.AUTH_TOKEN_SECRET + '\n', 0o600);
  const init = process.env.OSI_HARNESS_EDGE_INIT || path.join(ROOT, 'edge/package/files/etc/init.d/osi-edge');
  const r = spawnSync('sh', [path.join(ROOT, 'edge/package/test/init-env.sh'), run, init], { encoding: 'utf8', env: { PATH: process.env.PATH } });
  fs.writeFileSync(path.join(run, 'init-env.txt'), r.stdout + r.stderr);
  if (r.status !== 0) throw new Error('init-env.sh failed: ' + r.stderr);
  const env = {};
  for (const line of r.stdout.split('\n')) { const i = line.indexOf('='); if (i > 0) env[line.slice(0, i)] = line.slice(i + 1); }
  return env;
}

// The image inputs the Go farm boot reads under OSI_EDGE_DATA_ROOT
// (edge/go/cmd/osi-edge/farm_boot_production.go). The 0.9 seed and its
// migration manifest come from the commit edge/reference.pin names; the
// binary pins both digests and refuses any other file. /tmp/lock holds the
// boot lock and /tmp/run the identity restart sentinel, so both directories
// must exist. Neither the lock file nor the sentinel is made here: Go creates
// the lock, and a sentinel is a hold. Directories are 0755 because the
// ownership walk refuses group- or world-writable ones. The provider's
// ownership policy is root:root with no override, so a Go child of a
// non-root harness refuses (request/policy_root); nothing here relaxes that.
const RELEASE_INPUTS = {
  'usr/share/db/farming.db': 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db',
  'usr/share/osi-edge/CHECKSUMS.json': 'database/migrations/ordered/CHECKSUMS.json',
};
function stageGoRoot(run) {
  const pin = fs.readFileSync(path.join(ROOT, 'edge/reference.pin'), 'utf8').trim();
  if (!/^[0-9a-f]{40}$/.test(pin)) throw new Error('edge/reference.pin must hold one full commit id');
  for (const [to, from] of Object.entries(RELEASE_INPUTS)) {
    const file = path.join(run, to);
    fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o755 });
    fs.writeFileSync(file, execFileSync('git', ['cat-file', 'blob', pin + ':' + from], { cwd: ROOT, maxBuffer: 64 << 20 }), { mode: 0o644 });
  }
  for (const dir of ['tmp/lock', 'tmp/run']) fs.mkdirSync(path.join(run, dir), { recursive: true, mode: 0o755 });
}

async function startCommand({ run, command, fixtureDb, scoped = false, cloud = false, extraEnv = {}, useInitEnv = false, reuseDb = false, brokers, cloudConnect, host }) {
  fs.mkdirSync(path.join(run, 'data/db'), { recursive: true, mode: 0o755 });
  if (host) seedHost(run, host);
  // Real paths: the ownership walk opens every component with O_NOFOLLOW.
  const root = fs.realpathSync(run);
  const db = path.join(fs.realpathSync(path.join(run, 'data/db')), 'farming.db');
  if (reuseDb) fs.accessSync(db);
  else fs.copyFileSync(fixtureDb, db);
  if (cloudConnect?.previous) {
    const { eui, password } = cloudConnect.previous;
    const dir = path.join(run, 'srv/node-red');
    fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(path.join(dir, 'flows.json'), JSON.stringify([{ id: CLOUD_BROKER_ID, clientid: 'device_' + eui }]));
    fs.writeFileSync(path.join(dir, 'flows_cred.json'), JSON.stringify({ [CLOUD_BROKER_ID]: { user: eui, password } }), { mode: 0o600 });
  }
  if (cloudConnect?.edgeStore) {
    fs.writeFileSync(path.join(run, 'data/db/osi-edge-cloud-connect.json'),
      JSON.stringify(cloudConnect.edgeStore), { mode: 0o600 });
  }
  if (cloudConnect) extraEnv = { ...extraEnv, ...connectEnv(cloudConnect) };
  if (host) extraEnv = { ...HOST_ENV, ...extraEnv };
  stageGoRoot(root);
  const fr = path.join(run, 'fakes-ready.json');
  fs.rmSync(fr, { force: true });
  const fout = fs.openSync(path.join(run, 'fakes.log'), 'w');
  const fakes = spawn(process.execPath, [path.join(__dirname, '../fakes.js')], { cwd: ROOT, stdio: ['ignore', fout, fout],
    env: { PATH: process.env.PATH, HOME: process.env.HOME, XDG_RUNTIME_DIR: process.env.XDG_RUNTIME_DIR,
      TMPDIR: run, OSI_HARNESS_CONNECT_DETAILS: cloudConnect ? '1' : '0', OSI_FAKES_READY_FILE: fr, OSI_HARNESS_CLOUD: cloud ? '1' : '0' } });
  fs.closeSync(fout);
  const f = await waitFile(fr, fakes, 'fakes');
  const mqtt = brokers?.local || f.mqtt;
  const cloudUrl = brokers?.cloud || f.cloud;
  // A port the kernel just handed out, not a random guess: a random port once
  // landed on another service whose catch-all route answered every request.
  const port = await new Promise((resolve, reject) => { const srv = require('node:net').createServer(); srv.once('error', reject); srv.listen(0, '127.0.0.1', () => { const p = srv.address().port; srv.close(() => resolve(p)); }); });
  const nonce = require('node:crypto').randomUUID();
  const out = fs.openSync(path.join(run, 'backend.log'), 'w');
  const [cmd, ...args] = host ? confine(run, command) : command;
  const gui = guiFixture(run);
  const env = useInitEnv ? { PATH: process.env.PATH, HOME: run, ...initEnv(run, { radio: f.radio, scoped }),
      OSI_EDGE_GUI_DIR: gui, OSI_EDGE_DB: db, OSI_EDGE_DATA_ROOT: root, OSI_EDGE_HTTP_ADDR: '127.0.0.1:' + port,
      OSI_EDGE_MQTT_URL: 'tcp://127.0.0.1:' + mqtt, OSI_EDGE_TEST_HOOKS: '1', OSI_EDGE_TEST_NONCE: nonce,
      // Never the init's real default broker: the cloud stand-in, or none.
      OSI_CLOUD_BROKER_URL: cloudUrl || '', ...extraEnv }
      : { PATH: process.env.PATH, HOME: run, ...SHARED_ENV, OSI_SCOPED_ACCESS: scoped ? '1' : '0',
      OSI_EDGE_GUI_DIR: gui, OSI_EDGE_DB: db, OSI_EDGE_DATA_ROOT: root, OSI_EDGE_HTTP_ADDR: '127.0.0.1:' + port,
      OSI_EDGE_MQTT_URL: 'tcp://127.0.0.1:' + mqtt, CHIRPSTACK_API_URL: f.radio, OSI_EDGE_TEST_HOOKS: '1', OSI_EDGE_TEST_NONCE: nonce,
      ...(cloudUrl && { OSI_CLOUD_BROKER_URL: cloudUrl }), ...extraEnv };
  const child = spawn(cmd, args, { cwd: run, stdio: ['ignore', out, out], env });
  fs.closeSync(out);
  async function stop() {
    child.kill('SIGTERM');
    await new Promise((r) => child.exitCode !== null || child.signalCode !== null ? r() : child.once('exit', r));
    try { await ctl(f.control, '/stop'); } finally {
      await new Promise((r) => fakes.exitCode !== null || fakes.signalCode !== null ? r() : fakes.once('exit', r));
    }
  }
  try {
    const end = Date.now() + 30000;
    for (;;) {
      let foreign = false;
      try {
        const r = await request(port, 'GET', '/__test/ready', undefined, {}, 1000);
        let body = null; try { body = JSON.parse(r.raw.toString()); } catch { /* not JSON */ }
        // Only this run's backend echoes this run's nonce.
        if (r.status === 200 && body && body.ok === true && body.nonce === nonce) break;
        foreign = r.status === 200;
      } catch { /* starting */ }
      if (foreign) throw new Error('port ' + port + ' answered /__test/ready without this run\'s nonce: not our backend');
      if (child.exitCode !== null) throw new Error('backend exited ' + child.exitCode + '; see ' + path.join(run, 'backend.log'));
      if (Date.now() > end) throw new Error('backend not ready');
      await new Promise((r) => setTimeout(r, 100));
    }
  } catch (error) {
    await stop();
    throw error;
  }
  const hook = async (p) => {
    const r = await request(port, 'POST', p, {}, {}, 60000);
    if (r.status !== 200) throw new Error(p + ' -> ' + r.status + ' ' + r.raw);
    return JSON.parse(r.raw.toString('utf8'));
  };
  return {
    name: command.join(' '), http: port, mqtt, db, child, hostRoot: host && run,
    control: {
      radio: () => ctl(f.control, '/radio'), mqtt: () => ctl(f.control, '/mqtt'),
      cloud: cloud ? (action) => ctl(f.control, '/cloud', action && { action }) : undefined,
      settle: () => hook('/__test/settle'), timer: (name) => hook('/__test/timer/' + encodeURIComponent(name)),
    },
    stop,
  };
}
module.exports = { startNodeRed, startCommand, stageGoRoot, request, SHARED_ENV, oracleExecutable };
