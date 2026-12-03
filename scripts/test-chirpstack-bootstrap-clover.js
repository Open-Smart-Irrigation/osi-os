#!/usr/bin/env node
'use strict';

// chirpstack-bootstrap.js and the TEKTELIC KIWI and CLOVER device profiles.
//
// The bootstrap once created the Kiwi profile without a codec and wrote
// CHIRPSTACK_PROFILE_CLOVER as an alias of the RAK10701 field-tester profile,
// which has no codec either. Kiwi and Clover uplinks are decoded only by the
// profile codec, so on a bootstrapped gateway they never produced a decoded
// `object`, and Process Data dropped every one. These cases run the real
// script source as a CLI against an in-memory ChirpStack, file system and UCI
// store, and check:
//   - a fresh gateway gets a Kiwi and a Clover profile with the Tektelic codec;
//   - a profile that already runs a codec (also one attached by hand) keeps it;
//   - `--repair-soil-profiles` fixes an already provisioned gateway without a
//     re-provision: codec on the Kiwi and Clover profiles, one UCI key, one env
//     line, nothing else, and zero writes once everything is correct;
//   - `--repoint-clover-device` moves a registered Clover off the field-tester
//     profile through the ChirpStack API, and refuses anything else.
//
// Run: node --test scripts/test-chirpstack-bootstrap-clover.js
// OSI_BOOTSTRAP_UNDER_TEST=<path> runs the cases against another copy of the
// script (used to show the cases fail on the unfixed script).

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const ROOT = path.resolve(__dirname, '..');
const SCRIPT = process.env.OSI_BOOTSTRAP_UNDER_TEST
  ? path.resolve(process.env.OSI_BOOTSTRAP_UNDER_TEST)
  : path.join(ROOT, 'scripts', 'chirpstack-bootstrap.js');
const CODEC_DIR = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs');
// The DevEUI normalisation is the real helper's, so the tests pin production
// validation; only the ChirpStack client is faked.
const realHelper = require(path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chirpstack-helper'));
const { normalizeDevEui } = realHelper;
const TEKTELIC_CODEC = path.join(CODEC_DIR, 'tektelic_agriculture_decoder.js');
const ENV_FILE = '/srv/node-red/.chirpstack.env';
const API_KEY = 'synthetic-api-key-0001';
const JS_RUNTIME = 2;

let uuidCounter = 0;
const testWorlds = [];
process.on('exit', () => {
  for (const world of testWorlds) {
    try { fs.rmSync(world.tempDir, { recursive: true, force: true }); } catch (_) {}
  }
});
function nextUuid() {
  uuidCounter += 1;
  return `0000abcd-0000-4000-8000-${String(uuidCounter).padStart(12, '0')}`;
}

// ------------------------------------------------------------ fake world --

function makeWorld(seed = {}) {
  const world = {
    tenants: (seed.tenants || []).map((t) => ({ ...t })),
    apps: (seed.apps || []).map((a) => ({ ...a })),
    profiles: (seed.profiles || []).map((p) => ({ ...p })),
    devices: new Map(Object.entries(seed.devices || {}).map(([eui, d]) => [eui, { ...d }])),
    files: new Map(Object.entries(seed.files || {})),
    fileModes: new Map(),
    uci: new Map(Object.entries(seed.uci || {})),
    uciAvailable: seed.uciAvailable !== false,
    writes: [],
    codecCalls: [],
    uciCommands: [],
    cliApiKeyCalls: 0,
    cliExecOptions: [],
    cliApiKeyOutcomes: [],
    realClientValidation: Boolean(seed.realClientValidation),
    clientApiKeys: [],
    clientApiUrls: [],
    cliApiKeyOutput: seed.cliApiKeyOutput === undefined ? 'id: x\ntoken: minted-by-cli\n' : seed.cliApiKeyOutput,
    cliApiKeyError: seed.cliApiKeyError || null,
    logs: [],
    stdoutLogs: [],
    stderrLogs: [],
    fsEvents: [],
    exitCode: null,
    tempDir: fs.mkdtempSync(path.join(require('node:os').tmpdir(), 'osi-clover-test-')),
  };
  world.envFile = path.join(world.tempDir, '.chirpstack.env');
  testWorlds.push(world);
  return world;
}

function profileView(profile) {
  return {
    getName: () => profile.name,
    getDescription: () => profile.description || '',
    getTenantId: () => profile.tenantId,
    getUplinkInterval: () => profile.uplinkInterval || 3600,
    getDeviceStatusReqInterval: () => profile.deviceStatusReqInterval || 1,
    getPayloadCodecRuntime: () => profile.runtime,
    getPayloadCodecScript: () => profile.script,
    getAutoDetectMeasurements: () => profile.autoDetect,
  };
}

function makeChirpStack(world) {
  const client = {
    async listTenants() {
      if (world.failListTenants) throw new Error('14 UNAVAILABLE: listTenants');
      return world.tenants.map((t) => ({ id: t.id, name: t.name }));
    },
    async createTenant(input) {
      const id = nextUuid();
      world.tenants.push({ id, name: input.name });
      world.writes.push(['createTenant', input.name]);
      return { getId: () => id };
    },
    async listApplications(tenantId) {
      return world.apps.filter((a) => a.tenantId === tenantId).map((a) => ({ id: a.id, name: a.name }));
    },
    async createApplication(input) {
      const id = nextUuid();
      world.apps.push({ id, name: input.name, tenantId: input.tenantId });
      world.writes.push(['createApplication', input.name]);
      return { getId: () => id };
    },
    async listDeviceProfiles(tenantId) {
      return world.profiles.filter((p) => p.tenantId === tenantId).map((p) => ({ id: p.id, name: p.name }));
    },
    async getDeviceProfile(id) {
      if (world.failProfileReads) throw new Error('14 UNAVAILABLE: connect ECONNREFUSED');
      const profile = world.profiles.find((p) => p.id === id);
      return profile ? profileView(profile) : null;
    },
    async createDeviceProfile(input) {
      const id = nextUuid();
      const script = input.payloadCodecScript === undefined ? '' : String(input.payloadCodecScript);
      world.profiles.push({
        id,
        name: input.name,
        description: input.description,
        uplinkInterval: input.uplinkInterval,
        deviceStatusReqInterval: input.deviceStatusReqInterval,
        tenantId: input.tenantId,
        runtime: script.trim() ? JS_RUNTIME : 0,
        script,
        autoDetect: Boolean(input.autoDetectMeasurements),
      });
      world.writes.push(['createDeviceProfile', input.name]);
      return { getId: () => id };
    },
    async updateDeviceProfile(input) {
      const profile = world.profiles.find((p) => p.id === input.id);
      // UpdateDeviceProfile replaces the whole profile with what was sent.
      profile.name = input.name;
      profile.description = input.description;
      profile.uplinkInterval = input.uplinkInterval;
      profile.deviceStatusReqInterval = input.deviceStatusReqInterval;
      const script = String(input.payloadCodecScript || '');
      profile.script = script;
      profile.runtime = script.trim() ? JS_RUNTIME : 0;
      profile.autoDetect = Boolean(input.autoDetectMeasurements);
      world.writes.push(['updateDeviceProfile', input.name]);
    },
    // Stand-in for the helper's in-place codec update (its own tests cover the
    // message-level behaviour): records the call, keeps the previous script in
    // backupDir the way the helper does, and can fail like the real one.
    async setDeviceProfileCodec(id, script, opts = {}) {
      world.codecCalls.push({ id, backupDir: opts.backupDir || '' });
      const profile = world.profiles.find((p) => p.id === id);
      if (!profile || world.codecMissingId === id) return { changed: false, missing: true };
      const desired = String(script || '').replace(/\r\n/g, '\n').trim();
      if (!desired) throw new Error('setDeviceProfileCodec: empty codec script');
      if (profile.runtime === JS_RUNTIME && String(profile.script || '').replace(/\r\n/g, '\n').trim() === desired) {
        return { changed: false };
      }
      if (opts.backupDir && world.writeBackups !== false) {
        fs.mkdirSync(opts.backupDir, { recursive: true });
        const attemptDir = fs.mkdtempSync(path.join(opts.backupDir, 'attempt-'));
        fs.writeFileSync(path.join(attemptDir, `${id}-codec-previous.js`), profile.script || '', { flag: 'wx' });
      }
      if (world.failCodecUpdate) throw new Error('14 UNAVAILABLE: updateDeviceProfile');
      if (world.codecVerifyMismatch) {
        throw new Error(`setDeviceProfileCodec: verification failed for profile ${id}: the stored codec differs from the one sent`);
      }
      profile.runtime = JS_RUNTIME;
      profile.script = desired;
      world.writes.push(['setDeviceProfileCodec', id]);
      return { changed: true };
    },
    async getDevice(devEui) {
      const device = world.devices.get(devEui);
      return device ? { getDeviceProfileId: () => device.profileId } : null;
    },
    async setDeviceProfile(devEui, profileId) {
      const device = world.devices.get(devEui);
      if (!device || device.profileId === profileId) return false;
      device.profileId = profileId;
      world.writes.push(['setDeviceProfile', devEui, profileId]);
      return true;
    },
  };
  return {
    createClient: (options) => {
      world.clientApiKeys.push(options.apiKey);
      world.clientApiUrls.push(options.apiUrl);
      if (world.realClientValidation) {
        // Build (and close) a real helper client first, so its API key
        // validation runs exactly as on a gateway. ChirpStack itself stays fake.
        realHelper.createClient(options).close();
      }
      return client;
    },
    listItemToObject: (item) => item,
    normalizeDevEui,
  };
}

function enoent(file) {
  const error = new Error(`ENOENT: no such file or directory, open '${file}'`);
  error.code = 'ENOENT';
  return error;
}

function makeFs(world) {
  const codecFor = (file) => {
    const match = /^\/srv\/node-red\/codecs\/([^/]+)$/.exec(String(file));
    if (!match) return null;
    const local = path.join(CODEC_DIR, match[1]);
    return fs.existsSync(local) ? fs.readFileSync(local, 'utf8') : null;
  };
  const fakeRootStat = (stat) => {
    const copy = Object.assign(Object.create(Object.getPrototypeOf(stat)), stat);
    copy.uid = 0;
    copy.gid = 0;
    return copy;
  };
  return new Proxy(fs, {
    get(target, key) {
      if (key === 'readFileSync') return (file, options) => {
        if (typeof file === 'string') {
          const codec = codecFor(file);
          if (codec !== null) return codec;
        }
        return target.readFileSync(file, options);
      };
      if (key === 'existsSync') return (file) => codecFor(file) !== null || target.existsSync(file);
      if (key === 'fchownSync') return () => {};
      if (key === 'fstatSync' || key === 'lstatSync' || key === 'statSync') {
        return (...args) => fakeRootStat(target[key](...args));
      }
      if (key === 'writeFileSync') return (file, content, options) => {
        world.fsEvents.push(['write', typeof file === 'number' ? 'fd' : String(file), Buffer.isBuffer(content) ? content.length : String(content).length]);
        return target.writeFileSync(file, content, options);
      };
      if (key === 'fsyncSync') return (fd) => {
        world.fsEvents.push(['fsync', target.fstatSync(fd).isDirectory() ? 'directory' : 'file']);
        return target.fsyncSync(fd);
      };
      if (key === 'renameSync' || key === 'linkSync') return (from, to) => {
        world.fsEvents.push([key === 'renameSync' ? 'rename' : 'link', String(from), String(to)]);
        return target[key](from, to);
      };
      const value = target[key];
      return typeof value === 'function' ? value.bind(target) : value;
    }
  });
}

function makeChildProcess(world) {
  const uci = (args) => {
    if (!world.uciAvailable) {
      const error = new Error('spawnSync uci ENOENT');
      error.code = 'ENOENT';
      throw error;
    }
    world.uciCommands.push(args.join(' '));
    if (args[0] === 'set') {
      const [key, ...rest] = args[1].split('=');
      world.uci.set(key, rest.join('='));
      return '';
    }
    if (args[0] === 'commit') return '';
    if (args[0] === '-q' && args[1] === 'get') {
      if (!world.uci.has(args[2])) {
        const error = new Error('uci: Entry not found');
        error.status = 1;
        throw error;
      }
      return `${world.uci.get(args[2])}\n`;
    }
    throw new Error(`unexpected uci call: ${args.join(' ')}`);
  };
  return {
    execSync(command, options) {
      if (/create-api-key/.test(command)) {
        world.cliApiKeyCalls += 1;
        world.cliExecOptions.push({ command, options });
        if (world.cliApiKeyError) {
          world.cliApiKeyOutcomes.push('threw');
          throw world.cliApiKeyError;
        }
        world.cliApiKeyOutcomes.push('returned');
        return world.cliApiKeyOutput;
      }
      throw new Error(`unexpected execSync: ${command}`);
    },
    execFileSync(file, args) {
      if (file === 'uci') return uci(args);
      throw new Error(`unexpected execFileSync: ${file}`);
    },
  };
}

// Runs the script source as `node chirpstack-bootstrap.js <args>` would, with
// every side effect redirected into `world`. The fakes resolve synchronously or
// as already-settled promises, so one macrotask turn drains the whole run.
async function runBootstrap(world, { args = [], env = {} } = {}) {
  if (world.files.has(ENV_FILE)) {
    fs.writeFileSync(world.envFile, world.files.get(ENV_FILE), { mode: world.fileModes.get(ENV_FILE) || 0o600 });
    fs.chmodSync(world.envFile, world.fileModes.get(ENV_FILE) || 0o600);
  } else {
    try { fs.unlinkSync(world.envFile); } catch (error) { if (error.code !== 'ENOENT') throw error; }
  }
  const source = fs.readFileSync(SCRIPT, 'utf8').replace(/^#!.*\n/, '');
  const helper = makeChirpStack(world);
  const fakeFs = makeFs(world);
  const fakeCp = makeChildProcess(world);
  const fakeRequire = (name) => {
    if (/osi-chirpstack-helper$/.test(name)) return helper;
    if (name === 'fs') return fakeFs;
    if (name === 'child_process') return fakeCp;
    if (name === 'path') return path;
    return require(name);
  };
  const fakeModule = { exports: {} };
  fakeRequire.main = fakeModule;
  const fakeProcess = {
    env: { ENV_FILE: world.envFile, CHIRPSTACK_API_KEY: API_KEY, ...env },
    argv: ['node', '/srv/node-red/chirpstack-bootstrap.js', ...args],
    getuid: () => 0,
    geteuid: () => 0,
    exit: (code) => { if (world.exitCode === null) world.exitCode = code; },
  };
  const fakeConsole = {
    log: (...parts) => {
      const line = parts.join(' ');
      world.logs.push(line);
      world.stdoutLogs.push(line);
    },
    error: (...parts) => {
      const line = parts.join(' ');
      world.logs.push(line);
      world.stderrLogs.push(line);
    },
    warn: (...parts) => {
      const line = parts.join(' ');
      world.logs.push(line);
      world.stderrLogs.push(line);
    },
  };
  // eslint-disable-next-line no-new-func
  const run = new Function('require', 'module', 'exports', '__dirname', '__filename', 'process', 'console', source);
  run(fakeRequire, fakeModule, fakeModule.exports, '/srv/node-red', '/srv/node-red/chirpstack-bootstrap.js', fakeProcess, fakeConsole);
  await new Promise((resolve) => setImmediate(resolve));
  if (fs.existsSync(world.envFile)) {
    world.files.set(ENV_FILE, fs.readFileSync(world.envFile, 'utf8'));
    world.fileModes.set(ENV_FILE, fs.statSync(world.envFile).mode & 0o7777);
  } else {
    world.files.delete(ENV_FILE);
  }
  if (world.exitCode === null) world.exitCode = 0;
  return world;
}

function parseEnv(text) {
  const out = {};
  for (const line of String(text || '').split('\n')) {
    const eq = line.indexOf('=');
    if (eq > 0) out[line.slice(0, eq)] = line.slice(eq + 1);
  }
  return out;
}

function profileByName(world, name) {
  return world.profiles.find((p) => p.name === name) || null;
}

function tektelicCodec() {
  return fs.readFileSync(TEKTELIC_CODEC, 'utf8');
}

// A gateway provisioned by an earlier bootstrap: every profile present, the
// env file and UCI with CLOVER aliased to the field-tester profile, and lines
// an operator or deploy.sh added after the bootstrap.
function provisionedGatewaySeed({ kiwiCodec = '' } = {}) {
  const tenantId = nextUuid();
  const sensorsApp = nextUuid();
  const fieldTesterApp = nextUuid();
  const kiwi = nextUuid();
  const lsn50 = nextUuid();
  const rak = nextUuid();
  const envText = [
    'CHIRPSTACK_API_URL=http://localhost:8080',
    `CHIRPSTACK_API_KEY=${API_KEY}`,
    `CHIRPSTACK_APP_SENSORS=${sensorsApp}`,
    `CHIRPSTACK_APP_FIELD_TESTER=${fieldTesterApp}`,
    `CHIRPSTACK_PROFILE_KIWI=${kiwi}`,
    `CHIRPSTACK_PROFILE_LSN50=${lsn50}`,
    `CHIRPSTACK_PROFILE_CLOVER=${rak}`,
    `CHIRPSTACK_PROFILE_RAK10701=${rak}`,
    'DEVICE_EUI=0016C001F1000001',
    'OPERATOR_NOTE=kept',
    '',
  ].join('\n');
  return {
    ids: { tenantId, sensorsApp, fieldTesterApp, kiwi, lsn50, rak },
    envText,
    seed: {
      tenants: [{ id: tenantId, name: 'Open Smart Irrigation' }],
      apps: [
        { id: sensorsApp, name: 'OSI Sensors', tenantId },
        { id: fieldTesterApp, name: 'OSI Field Tester', tenantId },
      ],
      profiles: [
        { id: kiwi, name: 'OSI KIWI Sensor', description: 'Kiwi as provisioned', uplinkInterval: 900, deviceStatusReqInterval: 4, tenantId, runtime: kiwiCodec ? JS_RUNTIME : 0, script: kiwiCodec, autoDetect: Boolean(kiwiCodec) },
        { id: lsn50, name: 'OSI Dragino LSN50', tenantId, runtime: JS_RUNTIME, script: 'function decodeUplink(){return {data:{}};}', autoDetect: true },
        { id: rak, name: 'OSI RAK Field Tester', tenantId, runtime: 0, script: '', autoDetect: false },
      ],
      files: { [ENV_FILE]: envText },
      uci: {
        'osi-server.cloud.chirpstack_profile_clover': rak,
        'osi-server.cloud.chirpstack_profile_rak10701': rak,
        'osi-server.cloud.chirpstack_profile_kiwi': kiwi,
      },
    },
  };
}

// ------------------------------------------------------------------ cases --

test('CLI key creation success provisions with the parsed synthetic token', async () => {
  const world = await runBootstrap(makeWorld(), { env: { CHIRPSTACK_API_KEY: '' } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.cliApiKeyCalls, 1);
  assert.deepEqual(world.clientApiKeys, ['minted-by-cli']);
  assert.equal(parseEnv(world.files.get(ENV_FILE)).CHIRPSTACK_API_KEY, 'minted-by-cli');
});

test('CLI key creation failures do not log output or process errors', async () => {
  const malformedMarker = 'SYNTHETIC_MALFORMED_OUTPUT_SECRET_522';
  const malformed = await runBootstrap(makeWorld({
    cliApiKeyOutput: `warning: ${malformedMarker}\n`,
  }), { env: { CHIRPSTACK_API_KEY: '' } });
  const malformedLogs = [...malformed.stdoutLogs, ...malformed.stderrLogs].join('\n');
  assert.equal(malformed.exitCode, 1);
  assert.match(malformedLogs, /CLI create-api-key failed \(invalid output\)/);
  for (const [streamName, logs] of [['stdout', malformed.stdoutLogs], ['stderr', malformed.stderrLogs]]) {
    assert.ok(!logs.join('\n').includes(malformedMarker), `malformed command output is not logged to ${streamName}`);
  }

  const messageMarker = 'SYNTHETIC_ERROR_MESSAGE_SECRET_522';
  const stdoutMarker = 'SYNTHETIC_API_KEY_FIXTURE_522';
  const stderrMarker = 'SYNTHETIC_ERROR_STDERR_SECRET_522';
  const commandError = Object.assign(new Error(`command failed: ${messageMarker}`), {
    status: 23,
    stdout: Buffer.from(`token: ${stdoutMarker}\n`),
    stderr: Buffer.from(`command output: ${stderrMarker}`),
  });
  const failed = await runBootstrap(makeWorld({ cliApiKeyError: commandError }), {
    env: { CHIRPSTACK_API_KEY: '' },
  });
  const failedLogs = [...failed.stdoutLogs, ...failed.stderrLogs].join('\n');
  assert.equal(failed.exitCode, 1);
  assert.match(failedLogs, /CLI create-api-key failed \(command error, exit status 23\)/);
  for (const [streamName, logs] of [['stdout', failed.stdoutLogs], ['stderr', failed.stderrLogs]]) {
    const output = logs.join('\n');
    for (const marker of [messageMarker, stdoutMarker, stderrMarker]) {
      assert.ok(!output.includes(marker), `${marker} is not logged to ${streamName}`);
    }
  }

  const invalidStatusError = Object.assign(new Error('synthetic process error'), { status: 256 });
  const invalidStatus = await runBootstrap(makeWorld({ cliApiKeyError: invalidStatusError }), {
    env: { CHIRPSTACK_API_KEY: '' },
  });
  const invalidStatusLogs = [...invalidStatus.stdoutLogs, ...invalidStatus.stderrLogs].join('\n');
  assert.equal(invalidStatus.exitCode, 1);
  assert.match(invalidStatusLogs, /CLI create-api-key failed \(command error\)/);
  assert.doesNotMatch(invalidStatusLogs, /exit status/);
});

test('CLI key creation captures the child stderr instead of inheriting it', async () => {
  const world = await runBootstrap(makeWorld(), { env: { CHIRPSTACK_API_KEY: '' } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.cliExecOptions.length, 1);
  const { command, options } = world.cliExecOptions[0];
  assert.deepEqual(options, { stdio: ['ignore', 'pipe', 'pipe'] });
  assert.doesNotMatch(command, /2>&1/, 'stderr is piped by execSync, not merged by the shell');
});

const CLI_COMMAND_183 = 'chirpstack -c /var/etc/chirpstack create-api-key --name osi-nodered';
const CLI_OPTIONS_183 = { stdio: ['ignore', 'pipe', 'pipe'] };
const CLI_ENV_183 = { CHIRPSTACK_API_KEY: '', CS_API_KEY: '' };
const COMMAND_ERROR_183 = 'CLI create-api-key failed (command error)';
const INVALID_OUTPUT_183 = 'CLI create-api-key failed (invalid output)';
const ERROR_MARKERS_183 = [
  'SYNTHETIC_MESSAGE_183', 'SYNTHETIC_STDOUT_183', 'SYNTHETIC_STDERR_183',
  'SYNTHETIC_CMD_183', 'SYNTHETIC_STACK_183', 'SYNTHETIC_OUTPUT_183'
];

function assertCliInvocation183(world, outcome) {
  assert.equal(world.cliApiKeyCalls, 1, 'one CLI attempt');
  assert.deepEqual(world.cliExecOptions, [{ command: CLI_COMMAND_183, options: CLI_OPTIONS_183 }]);
  assert.deepEqual(world.cliApiKeyOutcomes, [outcome], 'fake provenance is explicit');
}

function assertCliFailure183(world, expected, outcome, markers = []) {
  assertCliInvocation183(world, outcome);
  assert.equal(world.exitCode, 1, 'generic CLI exit, distinct from 74 and 2');
  assert.deepEqual(world.clientApiKeys, [], 'no client after failed CLI');
  assert.deepEqual(world.writes, [], 'no ChirpStack API mutation after failed CLI');
  assert.equal(world.files.has(ENV_FILE), false, 'no env content appeared');
  assert.equal(world.fsEvents.some(event => ['write', 'rename', 'link'].includes(event[0])), false,
    'no env content write or publication');
  assert.equal(world.uciCommands.some(command => /^(?:set|commit)(?:\s|$)/.test(command)), false,
    'no UCI mutation');
  assert.deepEqual(world.stderrLogs.flatMap(line => line.split('\n').map(part => part.trim()).filter(Boolean)),
    [`Bootstrap failed: ${expected}`]);
  for (const [stream, lines] of [['stdout', world.stdoutLogs], ['stderr', world.stderrLogs]]) {
    const output = lines.join('\n');
    for (const marker of markers) {
      assert.equal(output.includes(marker), false, `${marker} absent from ${stream}`);
    }
  }
}

function hostileCliError183() {
  const error = new Error(ERROR_MARKERS_183[0]);
  error.stdout = Buffer.from(ERROR_MARKERS_183[1]);
  error.stderr = Buffer.from(ERROR_MARKERS_183[2]);
  error.cmd = ERROR_MARKERS_183[3];
  error.stack = ERROR_MARKERS_183[4];
  error.output = [ERROR_MARKERS_183[5]];
  return error;
}

for (const [label, value, expected] of [
  ['own 1', 1, 'CLI create-api-key failed (command error, exit status 1)'],
  ['own 255', 255, 'CLI create-api-key failed (command error, exit status 255)'],
  ['own zero', 0, COMMAND_ERROR_183],
  ['own negative', -1, COMMAND_ERROR_183],
  ['own 256', 256, COMMAND_ERROR_183],
  ['own fraction', 1.5, COMMAND_ERROR_183],
  ['own numeric string', '23', COMMAND_ERROR_183],
  ['own null', null, COMMAND_ERROR_183]
]) {
  test(`CLI command failure with ${label} status uses only fixed diagnostics`, async () => {
    const error = hostileCliError183();
    Object.defineProperty(error, 'status', { value, configurable: true });
    const world = await runBootstrap(makeWorld({ cliApiKeyError: error }), { env: CLI_ENV_183 });
    assertCliFailure183(world, expected, 'threw', ERROR_MARKERS_183);
  });
}

test('CLI command failure with absent status omits exit metadata', async () => {
  const world = await runBootstrap(makeWorld({ cliApiKeyError: hostileCliError183() }), { env: CLI_ENV_183 });
  assertCliFailure183(world, COMMAND_ERROR_183, 'threw', ERROR_MARKERS_183);
});

test('CLI command failure ignores inherited status', async () => {
  const error = hostileCliError183();
  Object.setPrototypeOf(error, Object.create(Error.prototype, { status: { value: 23, enumerable: true } }));
  const world = await runBootstrap(makeWorld({ cliApiKeyError: error }), { env: CLI_ENV_183 });
  assertCliFailure183(world, COMMAND_ERROR_183, 'threw', ERROR_MARKERS_183);
});

for (const [label, getter] of [
  ['changing', count => count === 1 ? 1 : 255],
  ['throwing', () => { throw new Error('SYNTHETIC_STATUS_GETTER_183'); }]
]) {
  test(`CLI command failure never invokes an own ${label} status getter`, async () => {
    let calls = 0;
    const error = hostileCliError183();
    Object.defineProperty(error, 'status', { get() { calls += 1; return getter(calls); } });
    const world = await runBootstrap(makeWorld({ cliApiKeyError: error }), { env: CLI_ENV_183 });
    assertCliFailure183(world, COMMAND_ERROR_183, 'threw', [...ERROR_MARKERS_183, 'SYNTHETIC_STATUS_GETTER_183']);
    assert.equal(calls, 0, 'status getter was not invoked');
  });
}

test('CLI command failure contains a throwing descriptor trap', async () => {
  let descriptorCalls = 0;
  const error = new Proxy(hostileCliError183(), {
    getOwnPropertyDescriptor(target, key) {
      if (key === 'status') {
        descriptorCalls += 1;
        throw new Error('SYNTHETIC_DESCRIPTOR_TRAP_183');
      }
      return Reflect.getOwnPropertyDescriptor(target, key);
    }
  });
  const world = await runBootstrap(makeWorld({ cliApiKeyError: error }), { env: CLI_ENV_183 });
  assertCliFailure183(world, COMMAND_ERROR_183, 'threw', [...ERROR_MARKERS_183, 'SYNTHETIC_DESCRIPTOR_TRAP_183']);
  assert.equal(descriptorCalls, 1, 'one guarded descriptor lookup');
});

test('CLI return conversion throw is invalid output, not a command error', async () => {
  const marker = 'SYNTHETIC_CONVERSION_THROW_183';
  const output = { toString() { throw new Error(marker); } };
  const world = await runBootstrap(makeWorld({ cliApiKeyOutput: output }), { env: CLI_ENV_183 });
  assertCliFailure183(world, INVALID_OUTPUT_183, 'returned', [marker]);
});

test('CLI return conversion to a nonstring is invalid output', async () => {
  const marker = 'SYNTHETIC_NONSTRING_RETURN_183';
  const output = { toString() { return { marker }; } };
  const world = await runBootstrap(makeWorld({ cliApiKeyOutput: output }), { env: CLI_ENV_183 });
  assertCliFailure183(world, INVALID_OUTPUT_183, 'returned', [marker]);
});

test('CLI nonstring return cannot forge a successful match or client key', async () => {
  const marker = 'SYNTHETIC_FORGED_TOKEN_183';
  let matchCalls = 0;
  const forged = {
    match() {
      matchCalls += 1;
      return [null, { trim() { return { toString() { return marker; } }; } }];
    }
  };
  const output = { toString() { return forged; } };
  const world = await runBootstrap(makeWorld({ cliApiKeyOutput: output }), { env: CLI_ENV_183 });
  assertCliFailure183(world, INVALID_OUTPUT_183, 'returned', [marker]);
  assert.equal(matchCalls, 0, 'parser rejects the nonstring before match');
});

test('CLI rejects the first regex capture with an internal tab despite a valid later line', async () => {
  const marker = 'SYNTHETIC_BAD\tKEY_183';
  const output = `token:${marker}\ntoken:good-key\n`;
  assert.equal(output.match(/^token:\s*(.+)$/m)[1], marker, 'fixture binds the first capture');
  const world = await runBootstrap(makeWorld({ cliApiKeyOutput: output }), { env: CLI_ENV_183 });
  assertCliFailure183(world, INVALID_OUTPUT_183, 'returned', [marker, 'good-key']);
});

test('CLI selects the first of two valid regex matches', async () => {
  const output = 'token:first-key\ntoken:second-key\n';
  assert.equal(output.match(/^token:\s*(.+)$/m)[1], 'first-key');
  const world = await runBootstrap(makeWorld({ cliApiKeyOutput: output }), { env: CLI_ENV_183 });
  assertCliInvocation183(world, 'returned');
  assert.equal(world.exitCode, 0);
  assert.deepEqual(world.clientApiKeys, ['first-key']);
  assert.equal(parseEnv(world.files.get(ENV_FILE)).CHIRPSTACK_API_KEY, 'first-key');
  for (const lines of [world.stdoutLogs, world.stderrLogs]) {
    assert.equal(lines.join('\n').includes('second-key'), false, 'later token never appears on a stream');
  }
});

// A token gRPC metadata cannot carry: grpc-js would throw an error that quotes
// the whole `Bearer <token>` header value. Synthetic values only.
const UNSENDABLE_TOKENS = [
  ['an ANSI colour code', 'SYNTHETIC_ESC_TOKEN_522', (marker) => `\x1b[32m${marker}\x1b[0m`],
  ['a tab', 'SYNTHETIC_TAB_TOKEN_522', (marker) => `${marker}\tsuffix`],
  ['a non-ASCII character', 'SYNTHETIC_NONASCII_TOKEN_522', (marker) => `${marker}é`],
];

function assertMarkerNotLogged(world, marker) {
  for (const [streamName, logs] of [['stdout', world.stdoutLogs], ['stderr', world.stderrLogs], ['console', world.logs]]) {
    assert.ok(!logs.join('\n').includes(marker), `${marker} is not logged to ${streamName}`);
  }
}

for (const [label, marker, build] of UNSENDABLE_TOKENS) {
  test(`CLI key creation rejects a token with ${label} before it reaches the ChirpStack client`, async () => {
    const world = await runBootstrap(makeWorld({
      cliApiKeyOutput: `id: x\ntoken: ${build(marker)}\n`,
      realClientValidation: true,
    }), { env: { CHIRPSTACK_API_KEY: '' } });
    assert.equal(world.exitCode, 1);
    assert.match(world.stderrLogs.join('\n'), /CLI create-api-key failed \(invalid output\)/);
    assert.deepEqual(world.clientApiKeys, [], 'the token never reaches createClient');
    assert.equal(world.files.has(ENV_FILE), false, 'the token is never written to the env file');
    assertMarkerNotLogged(world, marker);
  });

  test(`a pre-created CHIRPSTACK_API_KEY with ${label} fails without logging the key`, async () => {
    const world = await runBootstrap(makeWorld({ realClientValidation: true }), {
      env: { CHIRPSTACK_API_KEY: build(marker) },
    });
    assert.equal(world.exitCode, 1);
    assert.equal(world.cliApiKeyCalls, 0);
    assert.match(world.stderrLogs.join('\n'), /CHIRPSTACK_API_KEY contains characters not allowed in gRPC metadata/);
    assertMarkerNotLogged(world, marker);
  });

  test(`--repair-soil-profiles with a CHIRPSTACK_API_KEY containing ${label} fails without logging the key`, async () => {
    const gw = provisionedGatewaySeed();
    const world = makeWorld({ ...gw.seed, realClientValidation: true });
    await runBootstrap(world, {
      args: ['--repair-soil-profiles'],
      env: { CHIRPSTACK_API_KEY: build(marker) },
    });
    assert.equal(world.exitCode, 1);
    assert.match(world.stderrLogs.join('\n'), /CHIRPSTACK_API_KEY contains characters not allowed in gRPC metadata/);
    assert.deepEqual(world.writes, []);
    assertMarkerNotLogged(world, marker);
  });
}

test('a well-formed pre-created API key passes the real client validation', async () => {
  const world = await runBootstrap(makeWorld({ realClientValidation: true }));
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.clientApiKeys, [API_KEY]);
});

test('the Tektelic agriculture codec ships in the codecs directory', () => {
  assert.ok(fs.existsSync(TEKTELIC_CODEC), `missing ${path.relative(ROOT, TEKTELIC_CODEC)}`);
});

test('fresh gateway: Kiwi and Clover get the Tektelic codec, Clover its own profile; the field tester keeps its profile', async () => {
  const world = await runBootstrap(makeWorld());
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const env = parseEnv(world.files.get(ENV_FILE));
  const rak = profileByName(world, 'OSI RAK Field Tester');
  const clover = profileByName(world, 'OSI CLOVER Sensor');

  assert.ok(rak, 'field-tester profile created');
  assert.equal(env.CHIRPSTACK_PROFILE_RAK10701, rak.id);
  assert.equal(rak.runtime, 0, 'field-tester profile stays without a codec');

  assert.notEqual(env.CHIRPSTACK_PROFILE_CLOVER, env.CHIRPSTACK_PROFILE_RAK10701,
    'CHIRPSTACK_PROFILE_CLOVER must not alias the field-tester profile');
  assert.ok(clover, 'a profile named "OSI CLOVER Sensor" exists');
  assert.equal(env.CHIRPSTACK_PROFILE_CLOVER, clover.id);
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_clover'), clover.id);
  assert.equal(clover.runtime, JS_RUNTIME, 'Clover profile runs a JS codec');
  assert.equal(clover.script.trim(), tektelicCodec().trim(), 'Clover profile carries the shipped Tektelic codec');
  assert.equal(clover.autoDetect, true);

  const kiwi = profileByName(world, 'OSI KIWI Sensor');
  assert.equal(env.CHIRPSTACK_PROFILE_KIWI, kiwi.id);
  assert.equal(kiwi.runtime, JS_RUNTIME, 'Kiwi profile runs a JS codec');
  assert.equal(kiwi.script.trim(), tektelicCodec().trim(), 'Kiwi profile carries the shipped Tektelic codec');
});

test('full bootstrap leaves a codec attached by hand to the Kiwi profile alone', async () => {
  const tenantId = nextUuid();
  const kiwiId = nextUuid();
  const handCodec = 'function decodeUplink(input){return {data:{watermark1_frequency:1}};}';
  const world = await runBootstrap(makeWorld({
    tenants: [{ id: tenantId, name: 'Open Smart Irrigation' }],
    profiles: [{ id: kiwiId, name: 'OSI KIWI Sensor', tenantId, runtime: JS_RUNTIME, script: handCodec, autoDetect: true }],
  }));
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.profiles.find((p) => p.id === kiwiId).script, handCodec);
  assert.ok(!world.writes.some(([op, name]) => op === 'updateDeviceProfile' && name === 'OSI KIWI Sensor'));
  assert.equal(parseEnv(world.files.get(ENV_FILE)).CHIRPSTACK_PROFILE_KIWI, kiwiId);
});

test('full bootstrap keeps an existing Clover profile and its own codec', async () => {
  const tenantId = nextUuid();
  const legacyId = nextUuid();
  const ownCodec = 'function decodeUplink(input){return {data:{ambient_temperature:1}};}';
  const world = await runBootstrap(makeWorld({
    tenants: [{ id: tenantId, name: 'Open Smart Irrigation' }],
    profiles: [{ id: legacyId, name: 'OSI CLOVER Sensor', tenantId, runtime: JS_RUNTIME, script: ownCodec, autoDetect: true }],
  }));
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const env = parseEnv(world.files.get(ENV_FILE));
  assert.equal(env.CHIRPSTACK_PROFILE_CLOVER, legacyId, 'the existing Clover profile is reused');
  const legacy = world.profiles.find((p) => p.id === legacyId);
  assert.equal(legacy.script, ownCodec, 'a codec already on the Clover profile is left alone');
  assert.ok(!world.writes.some(([op, name]) => op === 'updateDeviceProfile' && name === 'OSI CLOVER Sensor'));
});

test('full bootstrap attaches the codec to an existing Clover profile that has none', async () => {
  const tenantId = nextUuid();
  const bareId = nextUuid();
  const world = await runBootstrap(makeWorld({
    tenants: [{ id: tenantId, name: 'Open Smart Irrigation' }],
    profiles: [{ id: bareId, name: 'OSI CLOVER Sensor', tenantId, runtime: 0, script: '', autoDetect: false }],
  }));
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const bare = world.profiles.find((p) => p.id === bareId);
  assert.equal(bare.runtime, JS_RUNTIME);
  assert.equal(bare.script.trim(), tektelicCodec().trim());
  assert.equal(parseEnv(world.files.get(ENV_FILE)).CHIRPSTACK_PROFILE_CLOVER, bareId);
});

test('--repair-soil-profiles: provisioned gateway gets the Kiwi codec, one new Clover profile, one UCI key and one env line', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  const profilesBefore = world.profiles.filter((p) => p.id !== gw.ids.kiwi).map((p) => ({ ...p }));
  const kiwiBefore = { ...world.profiles.find((p) => p.id === gw.ids.kiwi) };
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));

  const clover = profileByName(world, 'OSI CLOVER Sensor');
  assert.ok(clover, 'Clover profile created');
  assert.equal(clover.runtime, JS_RUNTIME);
  assert.equal(clover.script.trim(), tektelicCodec().trim());
  assert.notEqual(clover.id, gw.ids.rak);

  assert.deepEqual(world.writes, [['updateDeviceProfile', 'OSI KIWI Sensor'], ['createDeviceProfile', 'OSI CLOVER Sensor']],
    'no tenant, application or other profile is created or changed');
  const kiwi = world.profiles.find((p) => p.id === gw.ids.kiwi);
  assert.equal(kiwi.runtime, JS_RUNTIME, 'the codec-less Kiwi profile gets the codec');
  assert.equal(kiwi.script.trim(), tektelicCodec().trim());
  for (const field of ['name', 'description', 'uplinkInterval', 'deviceStatusReqInterval', 'tenantId']) {
    assert.equal(kiwi[field], kiwiBefore[field], `Kiwi profile keeps its ${field}`);
  }
  for (const before of profilesBefore) {
    assert.deepEqual(world.profiles.find((p) => p.id === before.id), before, `${before.name} untouched`);
  }
  assert.equal(world.cliApiKeyCalls, 0, 'no new API key is minted');

  const expectedEnv = gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${clover.id}`);
  assert.equal(world.files.get(ENV_FILE), expectedEnv, 'only the CLOVER line changes; order and other lines are kept');
  assert.deepEqual(world.uciCommands.filter((c) => c.startsWith('set')),
    [`set osi-server.cloud.chirpstack_profile_clover=${clover.id}`], 'only the Clover UCI key is set');
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_rak10701'), gw.ids.rak);
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_kiwi'), gw.ids.kiwi);
});

test('--repair-soil-profiles is idempotent: a second run makes zero writes', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const envAfterFirst = world.files.get(ENV_FILE);
  const writesAfterFirst = world.writes.length;
  const uciSetsAfterFirst = world.uciCommands.filter((c) => c.startsWith('set')).length;

  world.exitCode = null;
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.files.get(ENV_FILE), envAfterFirst);
  assert.equal(world.writes.length, writesAfterFirst, 'no ChirpStack write on the second run');
  assert.equal(world.uciCommands.filter((c) => c.startsWith('set')).length, uciSetsAfterFirst, 'no UCI write on the second run');
});

test('--repair-soil-profiles leaves a codec attached by hand to the Kiwi profile alone: zero writes when all is correct', async () => {
  const handCodec = 'function decodeUplink(input){return {data:{watermark1_frequency:1}};}';
  const gw = provisionedGatewaySeed({ kiwiCodec: handCodec });
  const world = makeWorld(gw.seed);
  const cloverId = nextUuid();
  world.profiles.push({ id: cloverId, name: 'OSI CLOVER Sensor', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: tektelicCodec(), autoDetect: true });
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${cloverId}`));
  world.uci.set('osi-server.cloud.chirpstack_profile_clover', cloverId);
  const envBefore = world.files.get(ENV_FILE);
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.writes, [], 'no ChirpStack write');
  assert.deepEqual(world.uciCommands.filter((c) => c.startsWith('set')), [], 'no UCI write');
  assert.equal(world.files.get(ENV_FILE), envBefore, 'env file unchanged');
  assert.equal(world.profiles.find((p) => p.id === gw.ids.kiwi).script, handCodec);
});

test('--repair-soil-profiles attaches the codec to a configured, distinct Clover profile that has none', async () => {
  const gw = provisionedGatewaySeed({ kiwiCodec: 'function decodeUplink(){return {data:{}};}' });
  const world = makeWorld(gw.seed);
  const handMade = nextUuid();
  world.profiles.push({ id: handMade, name: 'Clover by hand', tenantId: gw.ids.tenantId, runtime: 0, script: '', autoDetect: false });
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${handMade}`));
  world.uci.set('osi-server.cloud.chirpstack_profile_clover', handMade);
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.writes, [['updateDeviceProfile', 'Clover by hand']]);
  assert.equal(world.profiles.find((p) => p.id === handMade).runtime, JS_RUNTIME);
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_clover'), handMade, 'the configured id is kept');
});

test('--repair-soil-profiles replaces a configured Clover id whose profile no longer exists', async () => {
  const gw = provisionedGatewaySeed({ kiwiCodec: 'function decodeUplink(){return {data:{}};}' });
  const world = makeWorld(gw.seed);
  const gone = nextUuid();
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${gone}`));
  world.uci.set('osi-server.cloud.chirpstack_profile_clover', gone);
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const clover = profileByName(world, 'OSI CLOVER Sensor');
  assert.ok(clover);
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_clover'), clover.id);
  assert.equal(parseEnv(world.files.get(ENV_FILE)).CHIRPSTACK_PROFILE_CLOVER, clover.id);
});

test('--repair-soil-profiles keeps a distinct env id when only UCI holds the alias', async () => {
  const gw = provisionedGatewaySeed({ kiwiCodec: 'function decodeUplink(){return {data:{}};}' });
  const world = makeWorld(gw.seed);
  const chosen = nextUuid();
  world.profiles.push({ id: chosen, name: 'Clover chosen by hand', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: tektelicCodec(), autoDetect: true });
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${chosen}`));
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_clover'), chosen);
  assert.equal(profileByName(world, 'OSI CLOVER Sensor'), null, 'no second Clover profile');
  assert.deepEqual(world.writes, []);
});

test('--repair-soil-profiles never falls through to a full provisioning pass when the repair fails', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.failProfileReads = true;
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 1);
  assert.deepEqual(world.writes, [], 'nothing created or changed');
  assert.equal(world.cliApiKeyCalls, 0);
  assert.equal(world.files.get(ENV_FILE), gw.envText, 'env file not rewritten');
  assert.deepEqual(world.uciCommands.filter((c) => c.startsWith('set')), []);
});

test('--repoint-clover-device alone never falls through to a full provisioning pass either', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.failProfileReads = true;
  await runBootstrap(world, { args: ['--repoint-clover-device=A840410000000001'] });
  assert.equal(world.exitCode, 1);
  assert.deepEqual(world.writes, []);
  assert.equal(world.cliApiKeyCalls, 0);
  assert.equal(world.files.get(ENV_FILE), gw.envText);
});

test('--repair-soil-profiles also repairs a UCI key still aliased when the env line is already distinct', async () => {
  const gw = provisionedGatewaySeed({ kiwiCodec: 'function decodeUplink(){return {data:{}};}' });
  const world = makeWorld(gw.seed);
  const existingClover = nextUuid();
  world.profiles.push({ id: existingClover, name: 'OSI CLOVER Sensor', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: tektelicCodec(), autoDetect: true });
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}`, `CHIRPSTACK_PROFILE_CLOVER=${existingClover}`));
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.uci.get('osi-server.cloud.chirpstack_profile_clover'), existingClover);
  assert.deepEqual(world.writes, [], 'the existing Clover profile is reused, not recreated');
});

test('--repair-soil-profiles refuses to run without the existing API key', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_API_KEY=${API_KEY}\n`, ''));
  await runBootstrap(world, { args: ['--repair-soil-profiles'], env: { CHIRPSTACK_API_KEY: '' } });
  assert.equal(world.exitCode, 1);
  assert.equal(world.cliApiKeyCalls, 0, 'never mints a second API key');
  assert.deepEqual(world.writes, []);
  assert.equal(world.files.get(ENV_FILE), gw.envText.replace(`CHIRPSTACK_API_KEY=${API_KEY}\n`, ''));
});

test('--repair-soil-profiles refuses a gateway that was never provisioned', async () => {
  const world = makeWorld();
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 74, 'a required missing soil env file is a credential-filesystem failure');
  assert.deepEqual(world.writes, [], 'never creates a tenant or profile on an unprovisioned gateway');
  assert.equal(world.files.has(ENV_FILE), false);
});

test('--repoint-clover-device moves a Clover off the field-tester profile and refuses anything else', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  const otherProfile = nextUuid();
  world.devices.set('A840410000000001', { profileId: gw.ids.rak });
  world.devices.set('A840410000000002', { profileId: otherProfile });
  await runBootstrap(world, {
    args: ['--repair-soil-profiles', '--repoint-clover-device=a840410000000001', '--repoint-clover-device=A840410000000002', '--repoint-clover-device=A840410000000003', '--repoint-clover-device=A8-40-41-00-00-00-00-01'],
  });
  const clover = profileByName(world, 'OSI CLOVER Sensor');
  assert.equal(world.devices.get('A840410000000001').profileId, clover.id, 'Clover on the field-tester profile is repointed');
  assert.equal(world.devices.get('A840410000000002').profileId, otherProfile, 'a device on any other profile is left alone');
  assert.equal(world.exitCode, 1, 'a refused or unknown device makes the run fail visibly');
  assert.ok(world.logs.some((l) => /A840410000000002/.test(l)), 'the refused device is named');
  assert.ok(world.logs.some((l) => /A840410000000003/.test(l)), 'the unknown device is named');
  assert.ok(world.logs.some((l) => /A8-40-41-00-00-00-00-01: not a 16-hex DevEUI/.test(l)), 'a DevEUI with separators is refused, as production does');

  // Second run with only the repointed device: unchanged, success.
  world.exitCode = null;
  const writes = world.writes.length;
  await runBootstrap(world, { args: ['--repair-soil-profiles', '--repoint-clover-device=A840410000000001'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.writes.length, writes, 'repointing is idempotent');
});

test('an unknown option (also the unreleased --repair-clover-profile) fails instead of provisioning', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-clover-profile'] });
  assert.equal(world.exitCode, 2);
  assert.deepEqual(world.writes, []);
  assert.equal(world.files.get(ENV_FILE), gw.envText);
});

test('--repoint-clover-device without a DevEUI fails instead of being ignored', async () => {
  for (const args of [
    ['--repair-soil-profiles', '--repoint-clover-device'],
    ['--repoint-clover-device', '--repair-soil-profiles'],
    ['--repair-soil-profiles', '--repoint-clover-device='],
  ]) {
    const gw = provisionedGatewaySeed();
    const world = makeWorld(gw.seed);
    await runBootstrap(world, { args });
    assert.equal(world.exitCode, 2, args.join(' '));
    assert.deepEqual(world.writes, [], args.join(' '));
    assert.equal(world.files.get(ENV_FILE), gw.envText, args.join(' '));
  }
});

test('--repair-soil-profiles flushes the new env file to disk before it replaces the old one', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-soil-profiles'] });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  const stagedFlush = world.fsEvents.findIndex((event) => event[0] === 'fsync' && event[1] === 'file');
  const publish = world.fsEvents.findIndex((event) => event[0] === 'rename' || event[0] === 'link');
  const directoryFlush = world.fsEvents.findIndex((event) => event[0] === 'fsync' && event[1] === 'directory');
  assert.ok(stagedFlush >= 0 && publish > stagedFlush && directoryFlush > publish, 'staged file flush precedes publication and parent flush follows it');
  assert.equal(world.fileModes.get(ENV_FILE), 0o600, 'the env file is forced to exact mode 0600');
  assert.ok(![...world.files.keys()].some((f) => f.endsWith('.tmp')), 'no temp file left behind');
});

// A crash between link() and unlink() in a create-only publication leaves the
// published file with a second link inside its staging directory. Every later
// run refuses that entry; the diagnostic reports the link count and whether a
// staging directory remains, and removing only that leftover clears the
// refusal (the osi-live-ops-runbook recovery recipe).
function credentialDiagnostic(world) {
  const match = world.stderrLogs.join('\n').match(/Credential env-file operation failed (\{[^\n]*\})/);
  assert.ok(match, 'emits the safe credential diagnostic');
  return JSON.parse(match[1]);
}

for (const entry of ['.chirpstack.env', '.chirpstack.env.pre-gen2']) {
  test(`an interrupted link publication of ${entry} reports its link count and staging leftover`, async () => {
    const gw = provisionedGatewaySeed();
    const world = makeWorld(gw.seed);
    world.files.set(ENV_FILE, gw.envText);
    world.fileModes.set(ENV_FILE, 0o600);
    fs.writeFileSync(world.envFile, gw.envText, { mode: 0o600 });
    const target = path.join(world.tempDir, entry);
    if (entry !== '.chirpstack.env') fs.writeFileSync(target, gw.envText, { mode: 0o600 });
    const stagingDir = path.join(world.tempDir, `.${entry}.tmp-crash01`);
    fs.mkdirSync(stagingDir, { mode: 0o700 });
    fs.linkSync(target, path.join(stagingDir, 'env'));
    assert.equal(fs.statSync(target).nlink, 2);

    await runBootstrap(world, { args: ['--secure-env-file'] });
    assert.equal(world.exitCode, 74);
    const refused = credentialDiagnostic(world);
    assert.equal(refused.reason, 'UNSAFE_ENTRY');
    assert.equal(refused.phase, 'validate');
    assert.equal(refused.linkCount, 2);
    assert.equal(refused.stagingLeftover, true);
    assert.doesNotMatch(world.stderrLogs.join('\n'), /crash01|synthetic-api-key/, 'no staging name or key in the diagnostic');
    assert.equal(fs.statSync(target).nlink, 2, 'the refusal removes nothing');
    assert.equal(fs.statSync(path.join(stagingDir, 'env')).ino, fs.statSync(target).ino);

    fs.unlinkSync(path.join(stagingDir, 'env'));
    fs.rmdirSync(stagingDir);
    const repaired = makeWorld(gw.seed);
    repaired.files.set(ENV_FILE, gw.envText);
    repaired.fileModes.set(ENV_FILE, 0o600);
    repaired.envFile = world.envFile;
    await runBootstrap(repaired, { args: ['--secure-env-file'] });
    assert.equal(repaired.exitCode, 0, repaired.logs.join('\n'));
    assert.equal(fs.statSync(target).nlink, 1);
    assert.equal(fs.readFileSync(target, 'utf8'), gw.envText, 'the published bytes survive the recovery');
  });
}

test('a hard link outside a staging directory reports no staging leftover', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText);
  world.fileModes.set(ENV_FILE, 0o600);
  fs.writeFileSync(world.envFile, gw.envText, { mode: 0o600 });
  fs.mkdirSync(path.join(world.tempDir, 'elsewhere'));
  fs.linkSync(world.envFile, path.join(world.tempDir, 'elsewhere', 'env'));
  await runBootstrap(world, { args: ['--secure-env-file'] });
  assert.equal(world.exitCode, 74);
  const refused = credentialDiagnostic(world);
  assert.equal(refused.reason, 'UNSAFE_ENTRY');
  assert.equal(refused.linkCount, 2);
  assert.equal(refused.stagingLeftover, false);
});

test('a symlinked env file refuses without a link-count diagnostic', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText);
  world.fileModes.set(ENV_FILE, 0o600);
  const real = path.join(world.tempDir, 'real.env');
  fs.writeFileSync(real, gw.envText, { mode: 0o600 });
  // runBootstrap's pre-step writes through the symlink, so it stays in place.
  fs.symlinkSync(real, world.envFile);
  await runBootstrap(world, { args: ['--secure-env-file'] });
  assert.equal(world.exitCode, 74);
  const refused = credentialDiagnostic(world);
  assert.equal(refused.reason, 'UNSAFE_ENTRY');
  assert.equal('linkCount' in refused, false);
  assert.equal('stagingLeftover' in refused, false);
  assert.ok(fs.lstatSync(world.envFile).isSymbolicLink(), 'the refusal removes nothing');
});

// ---------------------------------------------------- LSN50 codec delivery --

const LSN50_CODEC = path.join(CODEC_DIR, 'dragino_lsn50_decoder.js');
const STALE_LSN50_SCRIPT = 'function decodeUplink(){return {data:{}};}';
const LSN50_CODEC_ENV = 'CHIRPSTACK_PROFILE_LSN50';
const LSN50_UCI = 'osi-server.cloud.chirpstack_profile_lsn50';

function lsn50Codec() {
  return fs.readFileSync(LSN50_CODEC, 'utf8');
}

// The helper writes each backup into its own attempt-* directory under the backup dir.
function backupFile(dir, id) {
  if (!fs.existsSync(dir)) return null;
  for (const entry of fs.readdirSync(dir)) {
    const candidate = path.join(dir, entry, `${id}-codec-previous.js`);
    if (/^attempt-/.test(entry) && fs.existsSync(candidate)) return candidate;
  }
  return null;
}

function backupDirFor(world, step) {
  return path.join(world.tempDir, 'codec-backups', step);
}

function lsn50Profile(world, id) {
  return world.profiles.find((p) => p.id === id);
}

test('--repair-lsn50-codec resolves a UCI-only profile id, backs up the old codec and updates it in place', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
  gw.seed.uci[LSN50_UCI] = gw.ids.lsn50;
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'repair');
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.writes, [['setDeviceProfileCodec', gw.ids.lsn50]], 'one in-place update, nothing else');
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script.trim(), lsn50Codec().trim());
  assert.equal(fs.readFileSync(backupFile(dir, gw.ids.lsn50), 'utf8'), STALE_LSN50_SCRIPT);
  assert.ok(world.logs.some((l) => l.includes(gw.ids.lsn50) && /UCI/.test(l)), 'the resolved id and its source are logged');
  assert.ok(world.logs.some((l) => /updated/i.test(l)));
  assert.deepEqual(world.uciCommands.filter((c) => /^(set|commit)/.test(c)), [], 'no UCI write');
  assert.equal(world.cliApiKeyCalls, 0);
});

test('--repair-lsn50-codec resolves an env-only profile id', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script.trim(), lsn50Codec().trim());
  assert.ok(world.logs.some((l) => l.includes(gw.ids.lsn50) && /env/i.test(l)), 'source logged as the env file');
  assert.equal(world.files.get(ENV_FILE), gw.envText, 'env file untouched');
});

test('--repair-lsn50-codec: UCI wins over a conflicting env id', async () => {
  const gw = provisionedGatewaySeed();
  const other = nextUuid();
  gw.seed.profiles.push({ id: other, name: 'Hand made LSN50', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: 'function decodeUplink(){return {data:{a:1}};}', autoDetect: true });
  gw.seed.uci[LSN50_UCI] = other;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.writes, [['setDeviceProfileCodec', other]]);
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT, 'the env-only profile is not touched');
  assert.equal(world.files.get(ENV_FILE), gw.envText);
});

test('--repair-lsn50-codec is a no-op with no backup directory once the codec is current', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.profiles.find((p) => p.id === gw.ids.lsn50).script = lsn50Codec();
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'repair');
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.writes, []);
  assert.equal(fs.existsSync(dir), false);
  assert.ok(!world.logs.some((l) => /updated/i.test(l)), 'never logs "updated" for an unchanged profile');
});

test('--repair-lsn50-codec prints a NOTE and exits 0 with no LSN50 profile id, or one ChirpStack does not know', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
  const none = makeWorld(gw.seed);
  await runBootstrap(none, { args: ['--repair-lsn50-codec'] });
  assert.equal(none.exitCode, 0, none.logs.join('\n'));
  assert.deepEqual(none.writes, []);
  assert.deepEqual(none.codecCalls, []);
  assert.ok(none.logs.some((l) => /NOTE/.test(l) && /LSN50/.test(l)));

  const gw2 = provisionedGatewaySeed();
  const unknown = makeWorld(gw2.seed);
  unknown.profiles = unknown.profiles.filter((p) => p.id !== gw2.ids.lsn50);
  await runBootstrap(unknown, { args: ['--repair-lsn50-codec'] });
  assert.equal(unknown.exitCode, 0, unknown.logs.join('\n'));
  assert.deepEqual(unknown.writes, []);
  assert.ok(unknown.logs.some((l) => /NOTE/.test(l) && l.includes(gw2.ids.lsn50)));
});

test('--repair-lsn50-codec with a secured env file holding neither a key nor an LSN50 id is the no-op NOTE, exit 0', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_API_KEY=${API_KEY}\n`, '').replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, ''));
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_KEY: '' } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(world.cliApiKeyCalls, 0);
  assert.deepEqual(world.writes, []);
  assert.ok(world.logs.some((l) => /NOTE/.test(l) && /LSN50/.test(l)));
});

for (const [label, where, key] of [
  ['UCI STREGA', 'uci', 'chirpstack_profile_strega'],
  ['env STREGA', 'env', 'CHIRPSTACK_PROFILE_STREGA'],
  ['UCI STREGA_GEN2', 'uci', 'chirpstack_profile_strega_gen2'],
  ['env UC512', 'env', 'CHIRPSTACK_PROFILE_UC512'],
  ['UCI SDI12', 'uci', 'chirpstack_profile_sdi12'],
]) {
  test(`--repair-lsn50-codec refuses an LSN50 id equal to the configured ${label} id (case-insensitive) before any codec write, exit 1`, async () => {
    const gw = provisionedGatewaySeed();
    const shared = gw.ids.lsn50.toUpperCase();
    assert.notEqual(shared, gw.ids.lsn50, 'the ids must differ in case');
    if (where === 'uci') gw.seed.uci[`osi-server.cloud.${key}`] = shared;
    else gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${shared}`) + `${key}=${gw.ids.lsn50}\n`;
    const world = makeWorld(gw.seed);
    await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
    assert.equal(world.exitCode, 1, world.logs.join('\n'));
    assert.deepEqual(world.codecCalls, []);
    assert.deepEqual(world.writes, []);
    assert.equal(fs.existsSync(backupDirFor(world, 'repair')), false);
  });
}

test('full bootstrap refuses an LSN50 id equal to the configured STREGA id and persists nothing', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.uci['osi-server.cloud.chirpstack_profile_strega'] = gw.ids.lsn50;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, []);
  assert.ok(!world.writes.some((w) => w[0] === 'setDeviceProfileCodec'));
  assert.equal(world.files.get(ENV_FILE), gw.envText, 'env file untouched');
  assert.equal(world.uci.get(LSN50_UCI), undefined, 'no UCI persisted');
});

test('--repair-lsn50-codec refuses a profile of another tenant before any backup or write, exit 1', async () => {
  const gw = provisionedGatewaySeed();
  const foreign = nextUuid();
  gw.seed.tenants.push({ id: nextUuid(), name: 'Other tenant' });
  gw.seed.profiles.push({ id: foreign, name: 'Foreign LSN50', tenantId: 'foreign-tenant', runtime: JS_RUNTIME, script: STALE_LSN50_SCRIPT, autoDetect: true });
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${foreign}`);
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'repair');
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, []);
  assert.deepEqual(world.writes, []);
  assert.equal(fs.existsSync(dir), false, 'no backup');
  assert.equal(lsn50Profile(world, foreign).script, STALE_LSN50_SCRIPT, 'codec untouched');
});

test('--repair-lsn50-codec refuses when the tenant cannot be established (list fails or is empty), exit 1', async () => {
  for (const mode of ['empty', 'fails']) {
    const gw = provisionedGatewaySeed();
    const world = makeWorld(gw.seed);
    if (mode === 'empty') world.tenants = [];
    const dir = backupDirFor(world, 'repair-' + mode);
    const failing = mode === 'fails';
    if (failing) world.failListTenants = true;
    await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir } });
    assert.equal(world.exitCode, 1, mode + ': ' + world.logs.join('\n'));
    assert.deepEqual(world.codecCalls, [], mode);
    assert.deepEqual(world.writes, [], mode);
    assert.equal(fs.existsSync(dir), false, mode + ': no backup');
    assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT, mode);
  }
});

test('--repair-lsn50-codec refuses to run without an API key and mints none', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_API_KEY=${API_KEY}\n`, ''));
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_KEY: '' } });
  assert.equal(world.exitCode, 1);
  assert.equal(world.cliApiKeyCalls, 0);
  assert.deepEqual(world.writes, []);
});

test('--repair-lsn50-codec uses the env file key and ignores a conflicting ambient key', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_KEY: 'ambient-conflicting-key', CS_API_KEY: 'ambient-cs-key', OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.clientApiKeys, [API_KEY], 'only the env file key reaches the client');
});

test('--repair-lsn50-codec binds to the env file endpoint and ignores a conflicting ambient URL', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace('CHIRPSTACK_API_URL=http://localhost:8080', 'CHIRPSTACK_API_URL=http://127.0.0.1:18080');
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_URL: 'http://attacker.invalid:8080', CS_URL: 'http://attacker2.invalid:8080', OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.clientApiUrls, ['http://127.0.0.1:18080'], 'only the env file endpoint reaches the client');
  assert.ok(world.logs.some((l) => /NOTE/.test(l) && /ambient/i.test(l) && /ignored/i.test(l)), 'the ignored ambient URL is logged');
  assert.ok(!world.logs.some((l) => l.includes(API_KEY)), 'the key is never logged');
});

test('--repair-lsn50-codec uses the local default when only an ambient URL is set', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace('CHIRPSTACK_API_URL=http://localhost:8080\n', '');
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_URL: 'http://attacker.invalid:8080', OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.clientApiUrls, ['http://localhost:8080'], 'the ambient URL never receives the saved key');
  assert.ok(world.logs.some((l) => /NOTE/.test(l) && /ignored/i.test(l)));
});

test('--repair-lsn50-codec with an ambient key but no file key exits 1 and creates no key', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.files.set(ENV_FILE, gw.envText.replace(`CHIRPSTACK_API_KEY=${API_KEY}\n`, ''));
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { CHIRPSTACK_API_KEY: 'ambient-only-key' } });
  assert.equal(world.exitCode, 1);
  assert.equal(world.cliApiKeyCalls, 0);
  assert.deepEqual(world.clientApiKeys, []);
  assert.deepEqual(world.writes, []);
});

test('--repair-lsn50-codec on a gateway without an env file is a credential error (74)', async () => {
  const world = makeWorld();
  await runBootstrap(world, { args: ['--repair-lsn50-codec'] });
  assert.equal(world.exitCode, 74);
  assert.deepEqual(world.writes, []);
});

test('--repair-lsn50-codec combined with another mode or an unknown option exits 2 and changes nothing', async () => {
  for (const args of [
    ['--repair-lsn50-codec', '--repair-soil-profiles'],
    ['--repair-soil-profiles', '--repair-lsn50-codec'],
    ['--repair-lsn50-codec', '--repoint-clover-device=A840410000000001'],
    ['--repair-lsn50-codec', '--bogus'],
  ]) {
    const gw = provisionedGatewaySeed();
    const world = makeWorld(gw.seed);
    await runBootstrap(world, { args });
    assert.equal(world.exitCode, 2, args.join(' '));
    assert.deepEqual(world.writes, [], args.join(' '));
    assert.deepEqual(world.codecCalls, [], args.join(' '));
    assert.equal(world.files.get(ENV_FILE), gw.envText, args.join(' '));
  }
});

test('--repair-lsn50-codec: a verification mismatch exits 1 and never logs "updated"', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.codecVerifyMismatch = true;
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'repair') } });
  assert.equal(world.exitCode, 1);
  assert.ok(world.logs.some((l) => /verification failed/.test(l)));
  assert.ok(!world.logs.some((l) => /updated/i.test(l)));
});

test('--repair-lsn50-codec without OSI_CODEC_BACKUP_DIR defaults to a timestamped directory under /data/db/backups', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.writeBackups = false;
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: '' } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.match(world.codecCalls[0].backupDir, /^\/data\/db\/backups\/chirpstack-codecs-\d{8}T\d{6}Z$/);
});

test('full bootstrap updates the configured LSN50 profile in place, backs up first, and leaves other profiles on the old path', async () => {
  const gw = provisionedGatewaySeed();
  const tenantId = gw.ids.tenantId;
  const sdi12 = nextUuid();
  gw.seed.profiles.push({ id: sdi12, name: 'OSI SDI-12 Soil Node', tenantId, runtime: JS_RUNTIME, script: 'function decodeUplink(){return {data:{old:1}};}', autoDetect: true });
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'gen2');
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, [{ id: gw.ids.lsn50, backupDir: dir }]);
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script.trim(), lsn50Codec().trim());
  assert.equal(fs.readFileSync(backupFile(dir, gw.ids.lsn50), 'utf8'), STALE_LSN50_SCRIPT);
  assert.ok(world.writes.some((w) => w[0] === 'setDeviceProfileCodec' && w[1] === gw.ids.lsn50));
  assert.ok(world.writes.some((w) => w[0] === 'updateDeviceProfile' && w[1] === 'OSI SDI-12 Soil Node'),
    'the SDI-12 profile still goes through updateDeviceProfile');
  assert.equal(backupFile(dir, sdi12), null, 'no backup for other profiles');
  assert.equal(parseEnv(world.files.get(ENV_FILE))[LSN50_CODEC_ENV], gw.ids.lsn50);
  assert.equal(world.uci.get(LSN50_UCI), gw.ids.lsn50);
});

test('full bootstrap keeps a UCI-only LSN50 id that differs from the name-matched profile, and names the unpatched one', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
  const custom = nextUuid();
  gw.seed.profiles.push({ id: custom, name: 'Hand made LSN50', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: 'function decodeUplink(){return {data:{a:1}};}', autoDetect: true });
  gw.seed.uci[LSN50_UCI] = custom;
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'gen2');
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls.map((c) => c.id), [custom]);
  assert.equal(lsn50Profile(world, custom).script.trim(), lsn50Codec().trim());
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT, 'the name-matched profile is not patched');
  assert.equal(parseEnv(world.files.get(ENV_FILE))[LSN50_CODEC_ENV], custom, 'the UCI id is written to env');
  assert.equal(world.uci.get(LSN50_UCI), custom, 'and kept in UCI');
  assert.ok(world.logs.some((l) => /NOTE/.test(l) && l.includes(gw.ids.lsn50) && /not patched/.test(l)));
});

test('full bootstrap refuses a configured LSN50 profile from another tenant and persists nothing', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
  const otherTenant = nextUuid();
  const foreign = nextUuid();
  gw.seed.profiles.push({ id: foreign, name: 'Foreign LSN50', tenantId: otherTenant, runtime: JS_RUNTIME, script: STALE_LSN50_SCRIPT, autoDetect: true });
  gw.seed.uci[LSN50_UCI] = foreign;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  const out = world.logs.join('\n');
  assert.ok(out.includes(otherTenant) && out.includes(gw.ids.tenantId), 'the message names both tenant ids');
  assert.deepEqual(world.codecCalls, [], 'no codec update');
  assert.equal(lsn50Profile(world, foreign).script, STALE_LSN50_SCRIPT);
  assert.equal(world.files.get(ENV_FILE), gw.seed.files[ENV_FILE], 'env file unchanged');
  assert.equal(world.uci.get(LSN50_UCI), foreign, 'UCI unchanged');
});

test('full bootstrap: UCI wins over a conflicting env LSN50 id and the persisted id is the UCI one', async () => {
  const gw = provisionedGatewaySeed();
  const custom = nextUuid();
  gw.seed.profiles.push({ id: custom, name: 'Hand made LSN50', tenantId: gw.ids.tenantId, runtime: JS_RUNTIME, script: STALE_LSN50_SCRIPT, autoDetect: true });
  gw.seed.uci[LSN50_UCI] = custom;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls.map((c) => c.id), [custom]);
  assert.equal(parseEnv(world.files.get(ENV_FILE))[LSN50_CODEC_ENV], custom);
  assert.equal(world.uci.get(LSN50_UCI), custom);
});

test('full bootstrap falls back to the name match when no configured LSN50 profile exists in ChirpStack', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${nextUuid()}`);
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls.map((c) => c.id), [gw.ids.lsn50]);
  assert.equal(parseEnv(world.files.get(ENV_FILE))[LSN50_CODEC_ENV], gw.ids.lsn50);
});

test('a Gen2 backup written before a failed update does not block the same deploy\'s repair', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  const gen2Dir = backupDirFor(world, 'gen2');
  const repairDir = backupDirFor(world, 'repair');
  world.failCodecUpdate = true;
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: gen2Dir } });
  assert.equal(world.exitCode, 1, 'the failed update fails the Gen2 bootstrap');
  assert.ok(fs.existsSync(backupFile(gen2Dir, gw.ids.lsn50)), 'the Gen2 backup was written');

  world.failCodecUpdate = false;
  world.exitCode = null;
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: repairDir } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.equal(fs.readFileSync(backupFile(repairDir, gw.ids.lsn50), 'utf8'), STALE_LSN50_SCRIPT);
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script.trim(), lsn50Codec().trim());
});

for (const [label, codecPath] of [['unreadable', () => '/nonexistent/lsn50_decoder.js'], ['empty', (world) => {
  const file = path.join(world.tempDir, 'empty-lsn50.js');
  fs.writeFileSync(file, '  \n');
  return file;
}]]) {
  test(`full bootstrap with an ${label} LSN50 codec fails before persisting any LSN50 id and rebuilds nothing`, async () => {
    for (const configured of [true, false]) {
      const gw = provisionedGatewaySeed();
      if (!configured) gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
      const world = makeWorld(gw.seed);
      await runBootstrap(world, { env: { LSN50_CODEC_PATH: codecPath(world), OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
      assert.equal(world.exitCode, 1, world.logs.join('\n'));
      assert.deepEqual(world.codecCalls, []);
      assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT, 'profile untouched');
      assert.ok(!world.writes.some((w) => w[0] === 'updateDeviceProfile' && w[1] === 'OSI Dragino LSN50'), 'no legacy rebuild');
      assert.ok(!world.profiles.some((p) => p.name === 'OSI Dragino LSN50' && p.id !== gw.ids.lsn50), 'no codec-less profile created');
      assert.equal(world.files.get(ENV_FILE), configured ? gw.envText : gw.seed.files[ENV_FILE], 'env file unchanged');
      assert.deepEqual(world.uciCommands.filter((c) => /^(set|commit)/.test(c)), [], 'no UCI write');
    }
  });
}

test('full bootstrap fails, without a legacy rebuild, when the configured LSN50 profile vanishes between the two fetches', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  world.codecMissingId = gw.ids.lsn50;
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.ok(world.logs.some((l) => /disappeared/.test(l)));
  assert.ok(!world.writes.some((w) => w[0] === 'updateDeviceProfile' && w[1] === 'OSI Dragino LSN50'), 'no legacy rebuild');
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT);
  assert.equal(world.files.get(ENV_FILE), gw.envText);
});

test('--repair-lsn50-codec with no LSN50 id exits 0 with a NOTE even when the codec file is unreadable', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}\n`, '');
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { LSN50_CODEC_PATH: '/nonexistent/lsn50_decoder.js' } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.ok(world.logs.some((l) => /NOTE/.test(l) && /LSN50/.test(l)));
  assert.deepEqual(world.writes, []);
});

test('the three chirpstack-bootstrap.js copies are byte-identical', () => {
  const copies = [
    path.join(ROOT, 'scripts', 'chirpstack-bootstrap.js'),
    path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/chirpstack-bootstrap.js'),
    path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/node-red/chirpstack-bootstrap.js'),
  ].map((file) => fs.readFileSync(file));
  assert.ok(copies[0].equals(copies[1]) && copies[0].equals(copies[2]));
});

// ------------------------------------- LSN50 target vs every other type --

// A gateway whose LSN50 mapping points at the field-tester profile, with no
// RAK10701/CLOVER mapping configured, so RAK is known only by its default name.
function lsn50OnRakSeed() {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText
    .replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${gw.ids.rak}`)
    .replace(`CHIRPSTACK_PROFILE_CLOVER=${gw.ids.rak}\n`, '')
    .replace(`CHIRPSTACK_PROFILE_RAK10701=${gw.ids.rak}\n`, '');
  delete gw.seed.uci['osi-server.cloud.chirpstack_profile_clover'];
  delete gw.seed.uci['osi-server.cloud.chirpstack_profile_rak10701'];
  return gw;
}

test('full bootstrap refuses an LSN50 id equal to the RAK profile that is resolved only by name, and persists nothing', async () => {
  const gw = lsn50OnRakSeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, [], 'no codec write');
  assert.equal(world.profiles.find((p) => p.id === gw.ids.rak).script, '', 'the RAK profile is untouched');
  assert.equal(world.files.get(ENV_FILE), gw.seed.files[ENV_FILE], 'env file untouched');
  assert.equal(world.uci.get(LSN50_UCI), undefined, 'no UCI persisted');
  assert.ok(world.logs.some((l) => /RAK10701/.test(l)), 'the message names the clashing type');
});

test('full bootstrap refuses the name-matched LSN50 profile when another type is configured with that id (stale LSN50 id)', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText
    .replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${nextUuid()}`)
    + `CHIRPSTACK_PROFILE_S2120=${gw.ids.lsn50}\n`;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'gen2') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, []);
  assert.equal(lsn50Profile(world, gw.ids.lsn50).script, STALE_LSN50_SCRIPT, 'the name-matched profile is untouched');
  assert.equal(world.files.get(ENV_FILE), gw.seed.files[ENV_FILE], 'env file untouched');
  assert.equal(world.uci.get(LSN50_UCI), undefined, 'no UCI persisted');
});

test('--repair-lsn50-codec refuses a configured LSN50 id whose profile carries another type\'s default name', async () => {
  const gw = lsn50OnRakSeed();
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'repair');
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, []);
  assert.equal(fs.existsSync(dir), false, 'no backup directory');
  assert.equal(world.profiles.find((p) => p.id === gw.ids.rak).script, '');
});

test('--repair-lsn50-codec refuses another type\'s profile when CS_PROFILE_LSN50_NAME equals that type\'s name', async () => {
  const gw = lsn50OnRakSeed();
  const world = makeWorld(gw.seed);
  const dir = backupDirFor(world, 'repair');
  await runBootstrap(world, { args: ['--repair-lsn50-codec'], env: { OSI_CODEC_BACKUP_DIR: dir, CS_PROFILE_LSN50_NAME: 'OSI RAK Field Tester' } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.codecCalls, []);
  assert.deepEqual(world.writes, []);
  assert.equal(fs.existsSync(dir), false, 'no backup directory');
  assert.equal(world.profiles.find((p) => p.id === gw.ids.rak).script, '');
});

// ------------------------- LSN50 collision preflight: before any write --

function assertNothingWritten(world, gw, label) {
  assert.equal(world.exitCode, 1, `${label}: ${world.logs.join('\n')}`);
  assert.deepEqual(world.writes, [], `${label}: no createApplication/createDeviceProfile/updateDeviceProfile/setDeviceProfileCodec`);
  assert.deepEqual(world.codecCalls, [], `${label}: no codec call`);
  const lsn50 = lsn50Profile(world, gw.ids.lsn50);
  assert.equal(lsn50.script, 'function decodeUplink(){return {data:{}};}', `${label}: LSN50 codec untouched`);
  assert.equal(lsn50.uplinkInterval, undefined, `${label}: uplink interval unchanged`);
  assert.equal(world.files.get(ENV_FILE), gw.seed.files[ENV_FILE], `${label}: env file untouched`);
  assert.deepEqual([...world.uci.entries()], Object.entries(gw.seed.uci), `${label}: UCI untouched`);
  assert.ok(world.logs.some((l) => /nothing written/.test(l)), `${label}: message says nothing written`);
}

for (const [label, where] of [['UCI', 'uci'], ['env', 'env']]) {
  test(`full bootstrap refuses an installed LSN50 profile whose id is also the ${label} S2120 id before any write`, async () => {
    const gw = provisionedGatewaySeed();
    if (where === 'uci') gw.seed.uci['osi-server.cloud.chirpstack_profile_s2120'] = gw.ids.lsn50.toUpperCase();
    else gw.seed.files[ENV_FILE] = `${gw.envText}CHIRPSTACK_PROFILE_S2120=${gw.ids.lsn50}\n`;
    const world = makeWorld(gw.seed);
    await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
    assertNothingWritten(world, gw, label);
    assert.ok(world.logs.some((l) => /CHIRPSTACK_PROFILE_S2120/.test(l) && /CHIRPSTACK_PROFILE_LSN50/.test(l)), 'names both keys');
    assert.equal(fs.existsSync(backupDirFor(world, 'pre')), false, 'no backup directory');
  });
}

test('full bootstrap refuses when the S2120 profile name resolves to the installed LSN50 profile, before any write', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { CS_PROFILE_S2120_NAME: 'OSI Dragino LSN50', OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
  assertNothingWritten(world, gw, 'name');
});

test('full bootstrap refuses when LSN50 and another type share one configured profile name, before any write', async () => {
  const gw = provisionedGatewaySeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { CS_PROFILE_LORAIN_NAME: 'OSI Dragino LSN50', OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
  assertNothingWritten(world, gw, 'name clash');
  assert.ok(world.logs.some((l) => /CS_PROFILE_LORAIN_NAME/.test(l) && /CS_PROFILE_LSN50_NAME/.test(l)), 'names both settings');
});

test('full bootstrap refuses the name-fallback LSN50 profile when another type is configured with its id, before any write', async () => {
  const gw = provisionedGatewaySeed();
  gw.seed.files[ENV_FILE] = gw.envText.replace(`CHIRPSTACK_PROFILE_LSN50=${gw.ids.lsn50}`, `CHIRPSTACK_PROFILE_LSN50=${nextUuid()}`)
    + `CHIRPSTACK_PROFILE_S2120=${gw.ids.lsn50}\n`;
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
  assertNothingWritten(world, gw, 'stale id');
});

test('full bootstrap refuses the RAK-by-name LSN50 target before any write', async () => {
  const gw = lsn50OnRakSeed();
  const world = makeWorld(gw.seed);
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
  assert.equal(world.exitCode, 1, world.logs.join('\n'));
  assert.deepEqual(world.writes, []);
  assert.deepEqual(world.codecCalls, []);
});

test('full bootstrap on a gateway with no profiles at all still provisions', async () => {
  const tenantId = nextUuid();
  const world = makeWorld({ tenants: [{ id: tenantId, name: 'Open Smart Irrigation' }] });
  await runBootstrap(world, { env: { OSI_CODEC_BACKUP_DIR: backupDirFor(world, 'pre') } });
  assert.equal(world.exitCode, 0, world.logs.join('\n'));
  assert.ok(world.profiles.some((p) => p.name === 'OSI Dragino LSN50'));
});

test('the LSN50 target is still checked immediately before its codec write', () => {
  const source = fs.readFileSync(SCRIPT, 'utf8');
  const call = source.indexOf('options.assertTarget(target, targetName)');
  const write = source.indexOf('client.setDeviceProfileCodec(target, desiredCodecScript');
  assert.ok(call > 0 && write > call, 'assertTarget runs before setDeviceProfileCodec');
  assert.ok(/assertTarget: \(targetId, targetName\) => assertLsn50TargetSafe\(/.test(source), 'main wires the final check');
});
