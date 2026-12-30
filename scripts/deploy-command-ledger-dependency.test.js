'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFileSync, spawn, spawnSync } = require('node:child_process');
const http = require('node:http');

const ROOT = path.resolve(__dirname, '..');
const DEPLOY = fs.readFileSync(path.join(ROOT, 'deploy.sh'), 'utf8');
const HELPER_PATH = path.join(__dirname, 'deploy-command-ledger-dependency.js');
const PROFILE = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files');
const NODE_RED = path.join(PROFILE, 'usr/share/node-red');
const LEDGER = path.join(NODE_RED, 'osi-command-ledger');
const BINDING = path.join(NODE_RED, 'osi-watermark-binding');
// The ledger pair gateways run before this feature (main 90ea6e56c, see the
// fixture README) and a main commit whose seed predates migration 0068. Both are
// independent of the feature branch's history, so the test survives a squash merge.
const OLD_LEDGER_FIXTURE = path.join(__dirname, 'fixtures/command-ledger-pre-watermark/osi-command-ledger');
const PRE_0068_MAIN_COMMIT = '90ea6e56c';
const BINDING_INDEX = 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-binding/canonicalization.js';

function sha256(file) {
  return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}

function gitFile(revision, relative) {
  return execFileSync('git', ['show', `${revision}:${relative}`], { cwd: ROOT });
}

// database/seed-blank.sql at a main commit before migration 0068. The guard keeps
// the pre-migration probes meaningful: a seed that already carries 0068 objects
// would make them compare the new schema with itself.
function preMigrationSeed() {
  const seed = gitFile(PRE_0068_MAIN_COMMIT, 'database/seed-blank.sql').toString('utf8');
  assert.doesNotMatch(seed, /binding_hash|idx_applied_commands_protected_effect|trg_watermark_calibrations_outbox/,
    'the pre-migration seed must predate migration 0068');
  return seed;
}

function mkdirFor(file) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
}

function copyCandidate(stage) {
  fs.mkdirSync(path.join(stage, 'osi-command-ledger'), { recursive: true });
  fs.mkdirSync(path.join(stage, 'osi-watermark-binding'), { recursive: true });
  fs.copyFileSync(path.join(LEDGER, 'package.json'), path.join(stage, 'osi-command-ledger/package.json'));
  fs.copyFileSync(path.join(LEDGER, 'index.js'), path.join(stage, 'osi-command-ledger/index.js'));
  fs.copyFileSync(path.join(BINDING, 'canonicalization.js'), path.join(stage, 'osi-watermark-binding/canonicalization.js'));
}

function writeOldPair(root, { withBinding = false } = {}) {
  mkdirFor(path.join(root, 'osi-command-ledger/index.js'));
  fs.copyFileSync(path.join(OLD_LEDGER_FIXTURE, 'package.json'), path.join(root, 'osi-command-ledger/package.json'));
  fs.copyFileSync(path.join(OLD_LEDGER_FIXTURE, 'index.js'), path.join(root, 'osi-command-ledger/index.js'));
  if (withBinding) {
    mkdirFor(path.join(root, 'osi-watermark-binding/canonicalization.js'));
    fs.copyFileSync(path.join(BINDING, 'canonicalization.js'), path.join(root, 'osi-watermark-binding/canonicalization.js'));
  }
}

function writeCurrentPair(root) {
  mkdirFor(path.join(root, 'osi-command-ledger/index.js'));
  mkdirFor(path.join(root, 'osi-watermark-binding/canonicalization.js'));
  fs.copyFileSync(path.join(LEDGER, 'package.json'), path.join(root, 'osi-command-ledger/package.json'));
  fs.copyFileSync(path.join(LEDGER, 'index.js'), path.join(root, 'osi-command-ledger/index.js'));
  fs.copyFileSync(path.join(BINDING, 'canonicalization.js'), path.join(root, 'osi-watermark-binding/canonicalization.js'));
}

function expectedHashes() {
  return {
    packageJson: sha256(path.join(LEDGER, 'package.json')),
    ledgerIndex: sha256(path.join(LEDGER, 'index.js')),
    bindingCanonicalization: sha256(path.join(BINDING, 'canonicalization.js')),
  };
}

function indexOfDeploy(needle) {
  const index = DEPLOY.indexOf(needle);
  assert.notEqual(index, -1, `missing deploy.sh snippet: ${needle}`);
  return index;
}

function probeFreshLedger(root) {
  const probe = `
    const fs = require('node:fs');
    const assert = require('node:assert/strict');
    const { DatabaseSync } = require('node:sqlite');
    const ledger = require(${JSON.stringify(path.join(root, 'osi-command-ledger'))});
    const native = new DatabaseSync(':memory:');
    native.exec(fs.readFileSync(${JSON.stringify(path.join(ROOT, 'database/seed-blank.sql'))}, 'utf8'));
    const db = {
      get: (sql, params) => native.prepare(sql).get(...(params || [])),
      run: (sql, params) => native.prepare(sql).run(...(params || [])),
      transaction: async (fn) => { native.exec('BEGIN IMMEDIATE'); try { const result = await fn(db); native.exec('COMMIT'); return result; } catch (error) { native.exec('ROLLBACK'); throw error; } }
    };
    ledger.queueCommandAck(db, {
      commandId: 701,
      commandType: 'CONFIG_UPDATE',
      result: 'APPLIED',
      deviceEui: '0016C001F1000001',
      gatewayDeviceEui: '0016C001F1000001',
      effectKey: 'config:0016C001F1000001:probe:1'
    }, { gateway_device_eui: '0016C001F1000001' }).then((ack) => {
      if (!ack || ack.result !== 'APPLIED') throw new Error('legacy ACK probe did not apply');
      const durableBefore = {
        applied: db.get('SELECT COUNT(*) AS n FROM applied_commands').n,
        outbox: db.get('SELECT COUNT(*) AS n FROM command_ack_outbox').n,
        detail: db.get('SELECT result_detail FROM applied_commands WHERE command_id=?', ['701']).result_detail,
        payload: db.get('SELECT payload_json FROM command_ack_outbox WHERE command_id=?', ['701']).payload_json,
      };
      if (durableBefore.applied !== 1 || durableBefore.outbox !== 1) throw new Error('legacy ACK probe did not persist one ledger row and ACK');
      return ledger.deduplicatePendingCommand(db, {
        commandId: 701,
        commandType: 'CONFIG_UPDATE',
        payload: { malformed: true }
      }, { gateway_device_eui: '0016C001F1000001' }).then((replay) => ({ replay, durableBefore }));
    }).then(({ replay, durableBefore }) => {
      if (!replay || !replay.handled || replay.ack.result !== 'APPLIED') throw new Error('legacy dedupe probe did not replay');
      assert.deepEqual(replay.ack, JSON.parse(durableBefore.detail), 'legacy replay ACK differs from durable result_detail');
      const durableAfter = {
        applied: db.get('SELECT COUNT(*) AS n FROM applied_commands').n,
        outbox: db.get('SELECT COUNT(*) AS n FROM command_ack_outbox').n,
        detail: db.get('SELECT result_detail FROM applied_commands WHERE command_id=?', ['701']).result_detail,
        payload: db.get('SELECT payload_json FROM command_ack_outbox WHERE command_id=?', ['701']).payload_json,
      };
      if (durableAfter.applied !== durableBefore.applied || durableAfter.outbox !== durableBefore.outbox || durableAfter.detail !== durableBefore.detail || durableAfter.payload !== durableBefore.payload) throw new Error('legacy replay mutated durable ledger or ACK');
      native.close();
    }).catch((error) => { console.error(error.stack || error); process.exitCode = 1; });
  `;
  execFileSync(process.execPath, ['-e', probe], { cwd: ROOT, stdio: 'pipe' });
}

function probePreMigrationLegacyFlow(root, seedOverride, expectLegacyApply = false) {
  const seedFile = path.join(root, 'pre-migration-seed.sql');
  fs.writeFileSync(seedFile, seedOverride || preMigrationSeed());
  const probe = `
    const fs = require('node:fs');
    const assert = require('node:assert/strict');
    const { DatabaseSync } = require('node:sqlite');
    const ledger = require(${JSON.stringify(path.join(root, 'osi-command-ledger'))});
    const native = new DatabaseSync(':memory:');
    native.exec(fs.readFileSync(${JSON.stringify(seedFile)}, 'utf8'));
    const db = {
      get: (sql, params) => Promise.resolve(native.prepare(sql).get(...(params || []))),
      all: (sql, params) => Promise.resolve(native.prepare(sql).all(...(params || []))),
      run: (sql, params) => Promise.resolve(native.prepare(sql).run(...(params || []))),
      transaction: async (fn) => { native.exec('BEGIN IMMEDIATE'); try { const result = await fn(db); native.exec('COMMIT'); return result; } catch (error) { native.exec('ROLLBACK'); throw error; } }
    };
    if (${expectLegacyApply ? 'true' : 'false'}) {
      native.prepare('INSERT INTO devices(deveui,name,type_id,gateway_device_eui,sync_version,created_at,updated_at) VALUES (?,?,?,?,?,?,?)').run(
        'A84041A171000001', 'legacy-depth-probe', 'DRAGINO_LSN50', '0016C001F1000001', 0,
        '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z'
      );
    }
    const legacySoil = {
      commandId: 17,
      commandType: 'UPSERT_DEVICE_SOIL_DEPTHS',
      payload: {
        deviceEui: 'A84041A171000001',
        gatewayDeviceEui: '0016C001F1000001',
        soilMoistureProbeDepthsJson: { probe_1: 30 },
        soilMoistureProbeDepthsConfigured: true,
        syncVersion: 1
      }
    };
    ledger.deduplicatePendingCommand(db, legacySoil, {
      gateway_device_eui: '0016C001F1000001'
    }).then(async (result) => {
      assert.equal(result.handled, ${expectLegacyApply ? 'true' : 'false'},
        ${expectLegacyApply ? "'new ledger must atomically consume the legacy soil command'" : "'old ledger must leave the legacy soil command for its existing route'"});
      if (${expectLegacyApply ? 'true' : 'false'}) {
        const row = await db.get('SELECT result_detail FROM applied_commands WHERE command_id=?', ['17']);
        assert.match(row.result_detail, /legacyPayloadHash/);
        const device = await db.get('SELECT soil_moisture_probe_depths_json,sync_version FROM devices WHERE deveui=?', ['A84041A171000001']);
        assert.equal(device.soil_moisture_probe_depths_json, JSON.stringify({ probe_1: 30 }));
        assert.equal(device.sync_version, 1);
      }
      return ledger.queueCommandAck(db, {
        commandId: 18,
        commandType: 'CONFIG_UPDATE',
        result: 'APPLIED',
        deviceEui: '0016C001F1000001',
        effectKey: 'config:0016C001F1000001:probe:1'
      });
    }).then(async (ack) => {
      assert.equal(ack.result, 'APPLIED');
      assert.equal(native.prepare('SELECT COUNT(*) AS n FROM applied_commands').get().n, ${expectLegacyApply ? '2' : '1'});
      if (${expectLegacyApply ? 'true' : 'false'}) {
            const before = (await db.get('SELECT result_detail FROM applied_commands WHERE command_id=?', ['17'])).result_detail;
        const changed = JSON.parse(JSON.stringify(legacySoil));
        changed.payload.soilMoistureProbeDepthsJson.probe_1 = 31;
        return ledger.deduplicatePendingCommand(db, changed, {
          gateway_device_eui: '0016C001F1000001'
        }).then(async (conflict) => {
          assert.equal(conflict.handled, true);
          assert.equal(conflict.ack.result, 'CONFLICT');
          assert.equal((await db.get('SELECT result_detail FROM applied_commands WHERE command_id=?', ['17'])).result_detail, before);
          if (native.prepare('PRAGMA table_info(applied_commands)').all().some((column) => column.name === 'binding_hash')) {
          native.prepare(
            'INSERT INTO applied_commands (' +
              'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,' +
              'binding_hash,intent_hash,resource_type,resource_id,gateway_device_eui,actor_user_uuid,base_sync_version,operation' +
            ') VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)'
          ).run(
            '19', 'watermark_calibration:set:0016C001F1000001:A84041A171000001:4',
            'A84041A171000001', 'SET_WATERMARK_CALIBRATION', 'APPLIED',
            '2026-10-01T00:00:00.000Z', JSON.stringify({ commandId: 19, result: 'APPLIED' }), 'edge',
            'a'.repeat(64), 'b'.repeat(64), 'WATERMARK_CALIBRATION', 'A84041A171000001',
            '0016C001F1000001', '12345678-1234-4234-8234-123456789abc', 4, 'set'
          );
          const collision = await ledger.deduplicatePendingCommand(db, { ...legacySoil, commandId: 19 }, {
            gateway_device_eui: '0016C001F1000001'
          });
          assert.equal(collision.handled, true);
          assert.equal(collision.ack.result, 'CONFLICT');
          assert.equal((await db.get('SELECT command_type,result FROM applied_commands WHERE command_id=?', ['19'])).command_type, 'SET_WATERMARK_CALIBRATION');
          await db.run('UPDATE devices SET gateway_device_eui=? WHERE deveui=?', ['0016C001F1000002', 'A84041A171000001']);
          const rebound = await ledger.deduplicatePendingCommand(db, legacySoil, {
            gateway_device_eui: '0016C001F1000001'
          });
          assert.equal(rebound.handled, true);
          assert.equal(rebound.ack.result, 'CONFLICT');
          }
        }).then(() => native.close());
      }
      native.close();
    }).catch((error) => { console.error(error.stack || error); process.exitCode = 1; });
  `;
  execFileSync(process.execPath, ['-e', probe], { cwd: ROOT, stdio: 'pipe' });
}

function installOptions(root, stage, extra = {}) {
  return {
    liveRoot: root,
    stageDir: stage,
    expectedHashes: expectedHashes(),
    ...extra,
  };
}

function runChild(root, stage, marker, signalAt) {
  const child = spawn(process.execPath, [HELPER_PATH, '--install', JSON.stringify(installOptions(root, stage, {
    checkpoint: signalAt,
    checkpointMarker: marker,
  }))], { cwd: ROOT, stdio: ['ignore', 'pipe', 'pipe'] });
  return new Promise((resolve, reject) => {
    let output = '';
    const onData = (chunk) => {
      output += chunk.toString();
      if (output.includes(`CHECKPOINT ${signalAt}`)) child.kill('SIGKILL');
    };
    child.stdout.on('data', onData);
    child.stderr.on('data', (chunk) => { output += chunk.toString(); });
    child.once('error', reject);
    child.once('close', (code, signal) => resolve({ code, signal, output }));
  });
}

function runProcess(command, args) {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, { stdio: ['ignore', 'pipe', 'pipe'] });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (chunk) => { stdout += chunk.toString(); });
    child.stderr.on('data', (chunk) => { stderr += chunk.toString(); });
    child.once('error', reject);
    child.once('close', (code, signal) => resolve({ code, signal, stdout, stderr }));
  });
}

test('the deploy script uses a pinned staged dependency installer and seed installs binding first', () => {
  assert.ok(fs.existsSync(HELPER_PATH), 'expected a checked-in installer helper');
  assert.match(DEPLOY, /scripts\/deploy-command-ledger-dependency\.js/);
  assert.match(DEPLOY, /osi-command-ledger package\.json/);
  assert.match(DEPLOY, /osi-command-ledger index\.js/);
  assert.match(DEPLOY, /osi-watermark-binding canonicalization\.js/);
  for (const [label, livePath] of [
    ['package', '/srv/node-red/osi-command-ledger/package.json'],
    ['index', '/srv/node-red/osi-command-ledger/index.js'],
    ['binding', '/srv/node-red/osi-watermark-binding/canonicalization.js'],
  ]) {
    assert.doesNotMatch(DEPLOY, new RegExp(`fetch_required[\\s\\S]{0,300}\\"${livePath.replaceAll('/', '\\\\/')}\\"`),
      `${label} must not be fetched directly over its live pathname`);
  }
  assert.match(DEPLOY, /sha256/);
  assert.match(DEPLOY, /atomic|rename|install-command-ledger/i);
  for (const [name, file] of [
    ['COMMAND_LEDGER_HELPER_SHA256', HELPER_PATH],
    ['COMMAND_LEDGER_PACKAGE_SHA256', path.join(LEDGER, 'package.json')],
    ['COMMAND_LEDGER_INDEX_SHA256', path.join(LEDGER, 'index.js')],
    ['TAILSCALE_INIT_SHA256', path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/tailscale')],
    ['TAILSCALE_PACKAGE_INIT_SHA256', path.join(ROOT, 'scripts/fixtures/tailscale-package-init/1.80.3-r1.init')],
    ['COMMAND_LEDGER_BINDING_SHA256', path.join(BINDING, 'canonicalization.js')],
    ['DEPLOY_GUI_ARCHIVE_SHA256', path.join(ROOT, 'scripts/deploy-archive.js')],
  ]) {
    const match = new RegExp(`${name}="([0-9a-f]{64})"`).exec(DEPLOY);
    assert.ok(match, `missing independent ${name} pin`);
    assert.equal(match[1], sha256(file), `${name} must match the checked-in source`);
  }
  for (const profile of ['bcm2712', 'bcm2709']) {
    const seed = fs.readFileSync(path.join(ROOT, `conf/full_raspberrypi_bcm27xx_${profile}/files/etc/uci-defaults/98_osi_node_red_seed`), 'utf8');
    const bindingIndex = seed.indexOf('osi-watermark-binding');
    const ledgerIndex = seed.indexOf('osi-command-ledger');
    assert.ok(bindingIndex >= 0, `${profile} seed must install the binding`);
    assert.ok(bindingIndex < ledgerIndex, `${profile} seed must install binding before ledger`);
  }
});

test('stages and activates a new pair while retaining a runnable old pair on every injected failure', () => {
  const { install } = require(HELPER_PATH);
  const scenarios = [
    ['missing binding fetch', (stage) => fs.rmSync(path.join(stage, 'osi-watermark-binding/canonicalization.js'))],
    ['failed fetch', (stage) => fs.rmSync(path.join(stage, 'osi-command-ledger/index.js'))],
    ['checksum failure', (stage) => fs.appendFileSync(path.join(stage, 'osi-watermark-binding/canonicalization.js'), '\n')],
    ['binding rename failure', null],
    ['ledger package rename failure', null],
    ['ledger index rename failure', null],
  ];
  for (const withBinding of [false, true]) {
    for (const [label, mutate] of scenarios) {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-'));
      const stage = path.join(root, '.stage');
      try {
        if (withBinding) writeCurrentPair(root);
        else writeOldPair(root);
        copyCandidate(stage);
        if (mutate) mutate(stage);
        const failAt = label === 'binding rename failure' ? 'binding' :
          label === 'ledger package rename failure' ? 'ledger-package' :
            label === 'ledger index rename failure' ? 'ledger-index' : null;
        assert.throws(() => install(installOptions(root, stage, failAt ? {
          rename: (from, to) => { if (to.endsWith(failAt === 'binding' ? 'canonicalization.js' : `${failAt === 'ledger-package' ? 'package.json' : 'index.js'}`)) throw new Error(`injected ${label}`); fs.renameSync(from, to); },
        } : {})), label === 'missing binding fetch' ? /bindingCanonicalization missing/ :
          label === 'failed fetch' ? /ledgerIndex missing/ :
            label === 'checksum failure' ? /checksum mismatch/ : new RegExp(label));
        probeFreshLedger(root);
      } finally {
        fs.rmSync(root, { recursive: true, force: true });
      }
    }
  }
});

test('defers activation so pre-0068 database and legacy flows keep the old ledger', () => {
  const { install } = require(HELPER_PATH);
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-'));
  const stage = path.join(root, '.stage');
  try {
    writeOldPair(root);
    copyCandidate(stage);
    const oldIndexHash = sha256(path.join(root, 'osi-command-ledger/index.js'));
    const result = install(installOptions(root, stage, { deferActivation: true }));
    assert.deepEqual(result, { activated: false, staged: true });
    assert.equal(sha256(path.join(root, 'osi-command-ledger/index.js')), oldIndexHash,
      'staging must not replace the old ledger before migration');
    assert.ok(fs.existsSync(path.join(stage, 'osi-command-ledger/index.js')),
      'candidate ledger must remain available for post-migration activation');
    probePreMigrationLegacyFlow(root);

    install(installOptions(root, stage));
    probeFreshLedger(root);
    probePreMigrationLegacyFlow(root, preMigrationSeed(), true);
    probePreMigrationLegacyFlow(root, fs.readFileSync(path.join(ROOT, 'database/seed-blank.sql'), 'utf8'), true);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('deploy stages the ledger pair before migration and activates it only after migration', () => {
  const stageIdx = indexOfDeploy('stage_command_ledger_dependency');
  const migrationIdx = indexOfDeploy('run_schema_migration || exit 1');
  const activationIdx = DEPLOY.indexOf('activate_command_ledger_dependency || exit 1', migrationIdx);
  assert.ok(stageIdx < migrationIdx, 'ledger candidate must be staged before schema migration');
  assert.notEqual(activationIdx, -1, 'post-migration ledger activation must be explicit');
  assert.ok(migrationIdx < activationIdx, 'ledger activation must follow schema migration');
});

test('an aborted local fetch leaves a partial candidate unactivated and the retained pair runnable', async () => {
  const { install } = require(HELPER_PATH);
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-'));
  const stage = path.join(root, '.stage');
  let emittedBytes = 0;
  const server = http.createServer((_request, response) => {
    const bytes = fs.readFileSync(path.join(BINDING, 'canonicalization.js'));
    const partial = bytes.subarray(0, 19);
    emittedBytes = partial.length;
    response.writeHead(200, { 'content-length': bytes.length, connection: 'close' });
    response.end(partial);
  });
  try {
    writeCurrentPair(root);
    copyCandidate(stage);
    await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
    const destination = path.join(stage, 'osi-watermark-binding/canonicalization.js');
    const result = await runProcess('curl', ['--max-time', '2', '-fsSLo', destination, `http://127.0.0.1:${server.address().port}/binding`]);
    assert.notEqual(result.code, 0, 'the injected fetch must fail at the transport boundary');
    assert.equal(emittedBytes, 19, 'the fixture server must emit a partial response');
    assert.equal(fs.statSync(destination).size, emittedBytes, 'the failed fetch must leave exactly the emitted partial file');
    assert.throws(() => install(installOptions(root, stage)), /checksum mismatch/);
    probeFreshLedger(root);
  } finally {
    await new Promise((resolve) => server.close(resolve));
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('refuses symlinked layouts and cross-filesystem staging', () => {
  const { install } = require(HELPER_PATH);
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-'));
  try {
    writeCurrentPair(root);
    const stage = path.join(root, '.stage');
    copyCandidate(stage);
    const outside = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-outside-'));
    fs.rmSync(path.join(root, 'osi-command-ledger/package.json'));
    fs.symlinkSync(path.join(outside, 'package.json'), path.join(root, 'osi-command-ledger/package.json'));
    assert.throws(() => install(installOptions(root, stage)), /must not be a symlink/);
    fs.rmSync(path.join(root, 'osi-command-ledger/package.json'));
    fs.copyFileSync(path.join(LEDGER, 'package.json'), path.join(root, 'osi-command-ledger/package.json'));
    if (fs.existsSync('/dev/shm') && fs.statSync('/dev/shm').dev !== fs.statSync(root).dev) {
      const foreignStage = fs.mkdtempSync('/dev/shm/osi-ledger-stage-');
      try {
        copyCandidate(foreignStage);
        assert.throws(() => install(installOptions(root, foreignStage)), /same filesystem/);
      } finally {
        fs.rmSync(foreignStage, { recursive: true, force: true });
      }
    }
    fs.rmSync(outside, { recursive: true, force: true });
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('validates old-ledger plus candidate-binding compatibility and preserves it across SIGKILL checkpoints', async () => {
  const { install } = require(HELPER_PATH);
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-'));
  try {
    writeOldPair(root);
    const stage = path.join(root, '.stage');
    copyCandidate(stage);
    const marker = path.join(root, 'marker-staged');
    const staged = await runChild(root, stage, marker, 'after-staging');
    assert.equal(staged.signal, 'SIGKILL');
    assert.equal(fs.readFileSync(marker, 'utf8'), 'after-staging');
    probeFreshLedger(root);

    copyCandidate(stage);
    const activatedMarker = path.join(root, 'marker-binding');
    const activated = await runChild(root, stage, activatedMarker, 'after-binding');
    assert.equal(activated.signal, 'SIGKILL');
    assert.equal(fs.readFileSync(activatedMarker, 'utf8'), 'after-binding');
    probeFreshLedger(root);

    // A fresh process must also load the fully activated, binding-aware ledger.
    copyCandidate(stage);
    install(installOptions(root, stage));
    probeFreshLedger(root);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// A killed deploy (SIGKILL skips the EXIT trap) leaves its PID-named stage
// directory behind, and the next deploy has another PID. Staging starts by
// removing every earlier stage directory, so they do not accumulate.
test('staging removes stage directories left by earlier killed deploys', () => {
  const match = /^stage_command_ledger_dependency\(\) \{\n[\s\S]*?\n\}\n/m.exec(DEPLOY);
  assert.ok(match, 'stage_command_ledger_dependency must be defined in deploy.sh');
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-stage-root-'));
  const liveRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-live-root-'));
  try {
    for (const leftover of ['.osi-command-ledger-stage.111', '.osi-command-ledger-stage.222']) {
      fs.mkdirSync(path.join(root, leftover, 'osi-command-ledger'), { recursive: true });
      fs.writeFileSync(path.join(root, leftover, 'osi-command-ledger', 'index.js'), 'stale');
    }
    fs.mkdirSync(path.join(root, 'osi-command-ledger'));
    fs.writeFileSync(path.join(root, '.osi-command-ledger-stage-notes'), 'not a stage directory');
    const script = [
      'set -e',
      `COMMAND_LEDGER_STAGE_ROOT='${root}'`,
      `COMMAND_LEDGER_STAGE='${root}/.osi-command-ledger-stage.333'`,
      `COMMAND_LEDGER_INSTALLER='${root}/installer.js'`,
      `COMMAND_LEDGER_HELPER_SHA256='${'c'.repeat(64)}'`,
      `NODE_RED_ROOT='${liveRoot}'`,
      'DEPLOY_STAMP=333',
      'fetch_required() { :; }',
      'node() { printf %s "$COMMAND_LEDGER_HELPER_SHA256"; }',
      optionalShellFunction('keep_command_ledger_copy'),
      match[0],
      'stage_command_ledger_dependency',
    ].join('\n');
    execFileSync('sh', ['-c', script], { stdio: ['ignore', 'pipe', 'pipe'] });
    const entries = fs.readdirSync(root).sort();
    assert.deepEqual(entries, ['.osi-command-ledger-stage-notes', '.osi-command-ledger-stage.333', 'osi-command-ledger']);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
    fs.rmSync(liveRoot, { recursive: true, force: true });
  }
});

// --- Failure paths of staging and activation under a suspended set -e --------
//
// deploy.sh calls run_schema_migration and activate_command_ledger_dependency
// as `f || exit 1`, and run_schema_migration calls the activation inside
// `if !`. A shell does not apply set -e inside a function called from such a
// condition, so every step of these functions must check its own status. The
// harness below runs the shipped text of the staging and activation functions,
// run_schema_migration, restart_node_red, fetch_required, swap_call, the
// payload and identityd lifecycles (including the real EXIT handler) and the
// deploy.sh call sequence from install_deploy_exit_trap to the explicit
// post-migration activation. Stubbed: fetch (copies from the working tree),
// the Node-RED and identityd services, migrate-cli and verify-head-cli (a
// one-row schema_migrations table stands in for the database), and the
// migration-runner fetch.

const SWAP_JS = path.join(__dirname, 'deploy-payload-swap.js');
const ACTIVATED_LINE = 'OK: command-ledger dependency pair activated after schema migration';
const STAGED_LINE = 'OK: command-ledger dependency pair staged; activation deferred until schema migration';

// The ledger helpers added after the first fix; absent ones are left out so
// the same harness also runs against older deploy.sh text.
function optionalShellFunction(name) {
  return new RegExp(`^${name}\\(\\) \\{$`, 'm').test(DEPLOY) ? shellFunction(name) : '';
}

function shellFunction(name, endNeedle = '\n}\n') {
  const open = new RegExp(`^${name}\\(\\) \\{$`, 'm').exec(DEPLOY);
  assert.ok(open, `deploy.sh must define ${name}()`);
  const close = DEPLOY.indexOf(endNeedle, open.index);
  assert.notEqual(close, -1, `deploy.sh's ${name}() has no closing brace`);
  return DEPLOY.slice(open.index, close + 3);
}

function deployFragment(begin, end) {
  const start = DEPLOY.indexOf(begin);
  const finish = DEPLOY.indexOf(end, start);
  assert.ok(start >= 0 && finish > start, `deploy.sh fragment markers missing: ${begin} -> ${end}`);
  return DEPLOY.slice(start + begin.length, finish);
}

// The deploy.sh call sequence from the EXIT trap through the explicit
// post-migration activation, verbatim.
function postMigrationCallSequence() {
  const start = DEPLOY.indexOf('\ninstall_deploy_exit_trap\n');
  const last = 'activate_command_ledger_dependency || exit 1\n';
  const end = DEPLOY.indexOf(last, start);
  assert.ok(start >= 0 && end > start, 'deploy.sh must run the exit trap, migration and activation in sequence');
  const sequence = DEPLOY.slice(start + 1, end + last.length);
  assert.match(sequence, /^run_schema_migration \|\| exit 1$/m);
  return sequence;
}

function commandLedgerPins() {
  const pins = DEPLOY.match(/^COMMAND_LEDGER_(?:HELPER|PACKAGE|INDEX|BINDING)_SHA256="[0-9a-f]{64}"$/gm) || [];
  assert.equal(pins.length, 4, 'deploy.sh must pin the installer, ledger package, ledger index and binding');
  return pins.join('\n');
}

function shellQuote(value) {
  return `'${String(value).replace(/'/g, "'\\''")}'`;
}

function activationHarness(root, inject, options = {}) {
  const initPath = '/etc/init.d/node-red';
  const identity = deployFragment('# identityd deploy lifecycle begin\n', '# identityd deploy lifecycle end')
    .replace('deploy_exit_handler() {', 'deploy_exit_handler_under_test() {');
  const payload = deployFragment('# deploy payload lifecycle begin\n', '# deploy payload lifecycle end');
  const migration = shellFunction('run_schema_migration', '\n}\n\necho "=== OSI OS Deploy ==="')
    .replaceAll(initPath, '"$NODE_RED_INIT"');
  assert.match(migration, /if ! activate_command_ledger_dependency; then/);
  return `set -eu
REPO_ROOT=${shellQuote(ROOT)}
ROOT_DIR=${shellQuote(root)}
TMP_DIR="$ROOT_DIR/tmp"
DB_DIR="$ROOT_DIR"
DB_PATH="$ROOT_DIR/farming.db"
SWAP_ROOT="$ROOT_DIR"
SWAP_JS=${shellQuote(SWAP_JS)}
export SWAP_ROOT SWAP_JS
PAYLOADS_ROOT="$ROOT_DIR/payloads"
GUI_ROOT="$ROOT_DIR/gui"
NODE_RED_INIT="$ROOT_DIR/node-red-init"
NODE_RED_STATE_FILE="$ROOT_DIR/node-red.state"
NODE_RED_LOG="$ROOT_DIR/node-red.log"
NODE_RED_BOOT_FILE="$ROOT_DIR/node-red.boot"
export NODE_RED_STATE_FILE NODE_RED_LOG NODE_RED_BOOT_FILE
IDENTITYD_LOCK_PATH="$ROOT_DIR/identityd.lock"
IDENTITYD_STATE_FILE="$ROOT_DIR/identityd.state"
HARNESS_STATE="$ROOT_DIR/exit-state"
NODE_RED_ROOT="$ROOT_DIR/node-red"
COMMAND_LEDGER_STAGE_ROOT="$NODE_RED_ROOT"
COMMAND_LEDGER_STAGE="$COMMAND_LEDGER_STAGE_ROOT/.osi-command-ledger-stage.harness"
COMMAND_LEDGER_INSTALLER="$TMP_DIR/deploy-command-ledger-dependency.js"
COMMAND_LEDGER_ACTIVATED=0
${commandLedgerPins()}
MIGRATE_BACKUP_DIR="$TMP_DIR/backups"
DEPLOY_STAMP=new
PREV_STAMP=prev
PREV_CAPTURED=0
PAYLOAD_FLIPPED=0
ROLLBACK_RESTORED=0
DB_MIGRATION_COMMITTED=0
DEPLOY_HOLD_SERVICES=0
MIGRATION_RUNNER_AVAILABLE=0
NODE_RED_LOG_MARK=""
node_red_restart_needed=0
mkdir -p "$TMP_DIR" "$PAYLOADS_ROOT" "$GUI_ROOT"

# HARNESS_FETCH_PATH names one repo path whose download fails: "missing" is
# a 404 (curl -f writes nothing and exits 22); "truncated" and "empty" are a
# server that answers 200 with half of the file or with no bytes at all;
# "unwritten" reports success but leaves no file, so the file is absent from
# the directory although CHECKSUMS.json names it. "prefix" answers 200 with the
# first HARNESS_FETCH_PREFIX_BYTES bytes.
fetch() {
    mkdir -p "$(dirname "$2")"
    if [ -n "\${HARNESS_FETCH_PATH:-}" ] && [ "$1" = "$HARNESS_FETCH_PATH" ]; then
        case "\${HARNESS_FETCH_FAULT:-missing}" in
            missing) return 22 ;;
            unwritten) return 0 ;;
            empty) : > "$2"; return 0 ;;
            truncated) head -c "$(( $(wc -c < "$REPO_ROOT/$1") / 2 ))" "$REPO_ROOT/$1" > "$2"; return 0 ;;
            prefix) head -c "\${HARNESS_FETCH_PREFIX_BYTES}" "$REPO_ROOT/$1" > "$2"; return 0 ;;
        esac
    fi
    cp "$REPO_ROOT/$1" "$2"
}
${shellFunction('fetch_required')}
${shellFunction('swap_call')}
${shellFunction('stage_command_ledger_dependency')}
${shellFunction('activate_command_ledger_dependency')}
${['command_ledger_live_hashes', 'report_command_ledger_activation_failure', 'keep_command_ledger_copy',
  'restore_command_ledger_copy', 'command_ledger_live_pair_loads', 'release_command_ledger_boot_hold',
  'hold_for_unloadable_command_ledger', 'clear_command_ledger_hold', 'check_command_ledger_hold',
  'command_ledger_none_live'].map(optionalShellFunction).join('\n')}
${shellFunction('check_fetched_manifest')}
${shellFunction('check_fetched_js_files')}
${shellFunction('check_fetched_runner_checksums')}
${deployFragment('# deploy outcome begin\n', '# deploy outcome end')}
${identity}
${payload}
DAMAGED_DB_DOC=docs/operations/damaged-farm-database.md
${shellFunction('check_live_db_readonly')}
${shellFunction('checkpoint_live_db')}
${shellFunction('ensure_sqlite3_cli')}
${shellFunction('restart_node_red').replaceAll(initPath, '"$NODE_RED_INIT"')}
${shellFunction('fetch_reconciliation_assets')}
${options.realRunner ? shellFunction('fetch_migration_runner') : `fetch_migration_runner() {
    migrations_dir="$REPO_ROOT/database/migrations/ordered"
    # The reconcile probe requires the loader from the deploy staging root,
    # where the real fetch_migration_runner places it.
    mkdir -p "$TMP_DIR/lib/osi-migrate" "$TMP_DIR/scripts" || return 1
    cp "$REPO_ROOT/lib/osi-migrate/migration-manifest.js" "$REPO_ROOT/lib/osi-migrate/migrations-loader.js" "$TMP_DIR/lib/osi-migrate/" || return 1
    cp "$REPO_ROOT/scripts/deploy-runner-checksums.json" "$TMP_DIR/scripts/" || return 1
    MIGRATION_RUNNER_AVAILABLE=1
}`}
${migration}

deploy_exit_handler() {
    printf 'activated=%s flipped=%s committed=%s\\n' "$COMMAND_LEDGER_ACTIVATED" "$PAYLOAD_FLIPPED" "$DB_MIGRATION_COMMITTED" > "$HARNESS_STATE"
    deploy_exit_handler_under_test "$1"
}
cleanup() { :; }
wait_for_node_red_stop() { return 0; }
wait_for_node_red_health() { return 0; }
identityd_service() {
    case "$1" in
        running) [ "$(cat "$IDENTITYD_STATE_FILE" 2>/dev/null || echo 0)" = 1 ] ;;
        stop) echo 0 > "$IDENTITYD_STATE_FILE"; rm -f "$IDENTITYD_LOCK_PATH" ;;
        start) echo 1 > "$IDENTITYD_STATE_FILE" ;;
        ready) [ "$(cat "$IDENTITYD_STATE_FILE" 2>/dev/null || echo 0)" = 1 ] ;;
        *) return 0 ;;
    esac
}
identityd_sleep() { :; }

cat > "$NODE_RED_INIT" <<'NODEINIT'
#!/bin/sh
printf '%s\\n' "$1" >> "$NODE_RED_LOG"
case "$1" in
    stop) echo 0 > "$NODE_RED_STATE_FILE" ;;
    start|restart) echo 1 > "$NODE_RED_STATE_FILE" ;;
    enable) echo 1 > "$NODE_RED_BOOT_FILE" ;;
    disable) echo 0 > "$NODE_RED_BOOT_FILE" ;;
esac
NODEINIT
chmod 755 "$NODE_RED_INIT"
# HARNESS_RERUN=1 runs the deploy again on the state the previous run left.
if [ "\${HARNESS_RERUN:-0}" != 1 ]; then
echo 1 > "$NODE_RED_STATE_FILE"
echo 1 > "$IDENTITYD_STATE_FILE"
if [ -n "\${HARNESS_DB_SOURCE:-}" ]; then
    cp "$HARNESS_DB_SOURCE" "$DB_PATH"
else
    sqlite3 "$DB_PATH" "CREATE TABLE schema_migrations(version INTEGER, checksum TEXT, status TEXT); INSERT INTO schema_migrations VALUES (12, 'old', 'applied');"
    if [ "\${HARNESS_FOREIGN_ROW:-0}" = 1 ]; then
        # A ledger row above 0021 whose checksum is not main's: the probe
        # sends the deploy into ledger numbering reconciliation.
        sqlite3 "$DB_PATH" "INSERT INTO schema_migrations VALUES (22, 'feedface', 'applied');"
    fi
fi
for stamp in prev new; do
    mkdir -p "$ROOT_DIR/src-gui-$stamp"
    printf '%s\\n' "[{\\"id\\":\\"$stamp\\"}]" > "$ROOT_DIR/src-flows-$stamp.json"
    printf '%s\\n' "$stamp" > "$ROOT_DIR/src-gui-$stamp/index.html"
done
swap_call stagePayload prev "$ROOT_DIR/src-flows-prev.json" "$ROOT_DIR/src-gui-prev" >/dev/null
write_payload_compatibility prev
swap_call flipTo prev "$GUI_ROOT" >/dev/null
fi
swap_call stagePayload new "$ROOT_DIR/src-flows-new.json" "$ROOT_DIR/src-gui-new" >/dev/null

# --- injected before staging ---
${options.preStage || ':'}
# deploy.sh checks for an earlier command-ledger hold before its first fetch.
if command -v check_command_ledger_hold >/dev/null 2>&1; then
    check_command_ledger_hold
fi
stage_command_ledger_dependency
# --- injected failure ---
${inject}
# --- deploy.sh call sequence ---
${postMigrationCallSequence()}
echo "REACHED: post-migration deploy steps"
`;
}

// Stands in for migrate-cli.js and verify-head-cli.js; every other node call
// runs the real node.
function writeNodeShim(root) {
  const bin = path.join(root, 'bin');
  fs.mkdirSync(bin);
  fs.writeFileSync(path.join(bin, 'node'), `#!/bin/sh
if [ "\${HARNESS_REAL_MIGRATE:-0}" = 1 ]; then
  exec ${shellQuote(process.execPath)} "$@"
fi
case "$1" in
  *migrate-cli.js)
    case " $* " in *" --prune-only "*) exit 0 ;; esac
    if [ -n "\${HARNESS_MIGRATION_RC:-}" ]; then
      echo '[migrate] injected failure'
      exit "$HARNESS_MIGRATION_RC"
    fi
    if [ "\${HARNESS_MIGRATION_COMMITS:-0}" = 1 ]; then
      sqlite3 "$2" "INSERT INTO schema_migrations VALUES (13, 'new', 'applied');" || exit 1
      echo '[migrate] applied: [13]'
    else
      echo '[migrate] applied: []'
    fi
    exit 0 ;;
  *reconcile-ledger-numbering.js)
    if [ -n "\${HARNESS_RECONCILE_RC:-}" ]; then
      if [ "\${HARNESS_RECONCILE_PLANNED:-0}" = 1 ]; then
        db="$2"
        planned=""
        prev=""
        for arg in "$@"; do
          if [ "$prev" = "--planned-schema-out" ]; then planned="$arg"; break; fi
          prev="$arg"
        done
        sqlite3 "$db" "UPDATE schema_migrations SET version = 24, checksum = 'renumbered' WHERE version = 22;" || exit 1
        [ -z "$planned" ] || printf '%s\\n' "24|12:old,24:renumbered" > "$planned"
      fi
      echo "[reconcile] injected failure rc=$HARNESS_RECONCILE_RC" >&2
      exit "$HARNESS_RECONCILE_RC"
    fi
    exec ${shellQuote(process.execPath)} "$@" ;;
  *verify-head-cli.js) exit 0 ;;
  *) exec ${shellQuote(process.execPath)} "$@" ;;
esac
`, { mode: 0o755 });
  return bin;
}

function runActivationHarness(root, inject, env = {}, options = {}) {
  let bin = path.join(root, 'bin');
  if (!options.rerun) {
    if (options.noLedger) fs.mkdirSync(path.join(root, 'node-red'), { recursive: true });
    else writeOldPair(path.join(root, 'node-red'));
    bin = writeNodeShim(root);
  }
  const result = spawnSync('sh', ['-c', activationHarness(root, inject, options)], {
    encoding: 'utf8',
    env: { ...process.env, PATH: `${bin}:${process.env.PATH}`, ...(options.rerun ? { HARNESS_RERUN: '1' } : {}), ...env },
    timeout: 120000,
  });
  const read = (name) => (fs.existsSync(path.join(root, name)) ? fs.readFileSync(path.join(root, name), 'utf8').trim() : null);
  return {
    ...result,
    exitState: read('exit-state'),
    nodeRed: read('node-red.state'),
    identityd: read('identityd.state'),
    nodeRedLog: read('node-red.log') || '',
    nodeRedBoot: read('node-red.boot'),
    deployHeld: read('DEPLOY-HELD'),
    payloadState: require(SWAP_JS).readPayloadState(root),
    bootHold: fs.existsSync(path.join(root, 'node-red', '.osi-command-ledger-boot-hold')),
    holdMarker: read('node-red/.osi-command-ledger-hold'),
    restoreLeftovers: ['osi-command-ledger', 'osi-watermark-binding'].flatMap((dir) => {
      const full = path.join(root, 'node-red', dir);
      return fs.existsSync(full) ? fs.readdirSync(full).filter((name) => name.endsWith('.osi-restore')) : [];
    }),
    ledgerCopies: fs.readdirSync(path.join(root, 'node-red')).filter((name) => name.startsWith('.osi-command-ledger-previous.')),
    activeFlows: swapStamp(root),
    newPayloadKept: fs.existsSync(path.join(root, 'payloads', 'new')),
    liveLedger: Object.fromEntries(['osi-command-ledger/package.json', 'osi-command-ledger/index.js', 'osi-watermark-binding/canonicalization.js']
      .map((file) => {
        const live = path.join(root, 'node-red', file);
        return [file, fs.existsSync(live) ? sha256(live) : null];
      })),
  };
}

function swapStamp(root) {
  const swap = require(SWAP_JS);
  return swap.currentStamp(root);
}

function oldPairHashes() {
  return {
    'osi-command-ledger/package.json': sha256(path.join(OLD_LEDGER_FIXTURE, 'package.json')),
    'osi-command-ledger/index.js': sha256(path.join(OLD_LEDGER_FIXTURE, 'index.js')),
    'osi-watermark-binding/canonicalization.js': null,
  };
}

function candidateHashes() {
  return {
    'osi-command-ledger/package.json': sha256(path.join(LEDGER, 'package.json')),
    'osi-command-ledger/index.js': sha256(path.join(LEDGER, 'index.js')),
    'osi-watermark-binding/canonicalization.js': sha256(path.join(BINDING, 'canonicalization.js')),
  };
}

function withActivationRoot(fn) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-ledger-activation-'));
  try {
    return fn(root);
  } finally {
    for (const dir of ['osi-watermark-binding', 'osi-command-ledger']) {
      const blocked = path.join(root, 'node-red', dir);
      if (fs.existsSync(blocked)) fs.chmodSync(blocked, 0o755);
    }
    fs.rmSync(root, { recursive: true, force: true });
  }
}

function harnessOutput(result) {
  return `status=${result.status}\nstdout:\n${result.stdout}\nstderr:\n${result.stderr}`;
}

test('the activation harness completes a deploy when nothing fails', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, ':');
    assert.equal(result.status, 0, harnessOutput(result));
    assert.equal(result.stdout.split(ACTIVATED_LINE).length - 1, 1, harnessOutput(result));
    assert.match(result.stdout, /REACHED: post-migration deploy steps/);
    assert.equal(result.exitState, 'activated=1 flipped=1 committed=0');
    assert.equal(result.activeFlows, 'new');
    assert.deepEqual(result.liveLedger, candidateHashes());
    assert.equal(result.identityd, '1');
    assert.deepEqual(result.ledgerCopies, [], 'a successful deploy removes the copy of the previous ledger files');
    assert.equal(result.nodeRedBoot, null, 'a successful deploy does not change Node-RED start at boot');
    assert.equal(result.holdMarker, null);
  });
});

// Each step that can fail during activation, injected after a successful
// staging run. The live ledger files each scenario must leave behind: before
// any rename the previous pair; the post-activation check runs after all three
// renames, and the installer does not undo them. With the candidate pair in
// place but failing its load, the previous payload must not be restarted
// beside it: Node-RED and identityd stay stopped and the error says so.
// The pre-WATERMARK package.json is byte-identical to the candidate's, so it
// reads as the previous file whether or not it was moved.
const PREVIOUS_FILES = [/osi-command-ledger\/package\.json: previous/, /osi-command-ledger\/index\.js: previous$/m, /osi-watermark-binding\/canonicalization\.js: absent/];
const CANDIDATE_FILES = [/osi-command-ledger\/package\.json: (candidate|previous, identical to the candidate)$/m, /osi-command-ledger\/index\.js: candidate$/m, /osi-watermark-binding\/canonicalization\.js: candidate$/m];
const ACTIVATION_FAILURES = [
  ['digest verification', 'printf "\\n" >> "$COMMAND_LEDGER_STAGE/osi-watermark-binding/canonicalization.js"', {}, oldPairHashes, PREVIOUS_FILES],
  ['the installer', 'printf "%s\\n" "console.error(\\"injected installer failure\\"); process.exit(1);" > "$COMMAND_LEDGER_INSTALLER"', {}, oldPairHashes, PREVIOUS_FILES],
  ['the move into place', 'mkdir -p "$NODE_RED_ROOT/osi-watermark-binding" && chmod 555 "$NODE_RED_ROOT/osi-watermark-binding"', { skipAsRoot: true }, oldPairHashes, PREVIOUS_FILES],
  ['the post-activation check', 'NODE_OPTIONS="--require $ROOT_DIR/fail-live-ledger-load.js"; export NODE_OPTIONS', { preload: true, held: true }, restoredHashes, CANDIDATE_FILES],
];

// Fails every fresh-process load of the LIVE ledger, whatever files are there:
// the installer's post-activation check and deploy.sh's own load probe.
function writeLiveLoadFailure(root) {
  fs.writeFileSync(path.join(root, 'fail-live-ledger-load.js'),
    `if (process.argv.includes(${JSON.stringify(path.join(root, 'node-red', 'osi-command-ledger'))})) {\n` +
    "  console.error('injected post-activation load failure');\n  process.exit(42);\n}\n");
}

// Fails a live load only while the candidate index.js is in place.
function writeCandidateLoadFailure(root) {
  fs.writeFileSync(path.join(root, 'fail-live-ledger-load.js'),
    `const live = ${JSON.stringify(path.join(root, 'node-red', 'osi-command-ledger'))};\n` +
    `if (process.argv.includes(live) && require('crypto').createHash('sha256').update(require('fs').readFileSync(live + '/index.js')).digest('hex') === ${JSON.stringify(sha256(path.join(LEDGER, 'index.js')))}) {\n` +
    "  console.error('injected candidate load failure');\n  process.exit(42);\n}\n");
}

// Fails only the first live load: the installer's post-activation check.
function writeTransientLoadFailure(root) {
  const marker = path.join(root, 'transient-load-failure-used');
  fs.writeFileSync(path.join(root, 'fail-live-ledger-load.js'),
    `if (process.argv.includes(${JSON.stringify(path.join(root, 'node-red', 'osi-command-ledger'))}) && !require('fs').existsSync(${JSON.stringify(marker)})) {\n` +
    `  require('fs').writeFileSync(${JSON.stringify(marker)}, '1');\n` +
    "  console.error('injected transient load failure');\n  process.exit(42);\n}\n");
}

const LIVE_LOAD_FAILURE = 'NODE_OPTIONS="--require $ROOT_DIR/fail-live-ledger-load.js"; export NODE_OPTIONS';

// The state restored from the kept copy: the previous index.js and
// package.json, and no binding, because the previous gateway had none.
function restoredHashes() {
  return oldPairHashes();
}

function assertHeldWithoutDisable(result) {
  assert.match(result.stderr, /the previous payload is held stopped/, harnessOutput(result));
  assert.match(result.stderr, /re-run the deploy/);
  assert.equal(result.nodeRed, '0', harnessOutput(result));
  assert.equal(result.nodeRedBoot, null, 'a hold must not change Node-RED start at boot');
  assert.doesNotMatch(result.nodeRedLog, /disable/);
  assert.match(result.holdMarker || '', /^reason=.+\ntime=\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/m, 'the hold marker records its reason and time');
}

for (const [step, inject, options, expectedLedger, expectedFileLines] of ACTIVATION_FAILURES) {
  test(`a failing activation step (${step}) aborts the deploy before the payload flip`, (t) => {
    if (options.skipAsRoot && typeof process.getuid === 'function' && process.getuid() === 0) {
      t.skip('root ignores directory permissions');
      return;
    }
    withActivationRoot((root) => {
      if (options.preload) writeLiveLoadFailure(root);
      const result = runActivationHarness(root, inject);
      assert.notEqual(result.status, 0, `deploy must fail when ${step} fails\n${harnessOutput(result)}`);
      assert.doesNotMatch(result.stdout, new RegExp(ACTIVATED_LINE), harnessOutput(result));
      assert.doesNotMatch(result.stdout, /REACHED: post-migration deploy steps/);
      assert.doesNotMatch(result.stdout, /OK: activated flows\+GUI payloads\/new/);
      assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
      // The existing failure path of the schema phase: the staged payload is
      // discarded and the previous, schema-compatible payload restarted, or
      // held stopped when the candidate pair is in place but failed to load.
      assert.equal(result.activeFlows, 'prev');
      assert.equal(result.newPayloadKept, false);
      assert.equal(result.nodeRed, options.held ? '0' : '1', harnessOutput(result));
      assert.equal(result.identityd, options.held ? '0' : '1', harnessOutput(result));
      assert.deepEqual(result.liveLedger, expectedLedger());
      for (const line of expectedFileLines) assert.match(result.stderr, line, harnessOutput(result));
      if (options.held) {
        assert.match(result.stderr, /restored the state from before this activation from \S*\.osi-command-ledger-previous\.new; it does not load either/, harnessOutput(result));
        assertHeldWithoutDisable(result);
      } else {
        assert.doesNotMatch(result.stderr, /held stopped/);
        assert.match(result.stderr, /the live command-ledger files load in a fresh process/, harnessOutput(result));
        assert.equal(result.nodeRedBoot, null);
        assert.equal(result.holdMarker, null);
      }
      assert.deepEqual(result.ledgerCopies, ['.osi-command-ledger-previous.new'], 'a failed deploy keeps the copy');
    });
  });
}

test('a failing activation after a committed migration holds services on the previous payload', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root,
      'printf "%s\\n" "process.exit(1);" > "$COMMAND_LEDGER_INSTALLER"',
      { HARNESS_MIGRATION_COMMITS: '1' });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.doesNotMatch(result.stdout, new RegExp(ACTIVATED_LINE), harnessOutput(result));
    assert.equal(result.exitState, 'activated=0 flipped=0 committed=1', harnessOutput(result));
    // The previous payload was recorded for the pre-migration head, so the
    // existing path refuses to restart it and holds both services stopped.
    assert.match(result.stderr, /migrated database has no proven compatible active payload; keeping Node-RED stopped/);
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.newPayloadKept, false);
    assert.equal(result.nodeRed, '0');
    assert.equal(result.identityd, '0');
    assert.deepEqual(result.liveLedger, oldPairHashes());
  });
});

// Round-three N1: these two holds stop both services before they are
// declared, so the receipt says `hold` and points at DEPLOY-HELD.
function readOutcome(root) {
  const file = path.join(root, 'outcome');
  return fs.existsSync(file) ? fs.readFileSync(file, 'utf8') : '';
}

test('an unloadable command-ledger hold proves both stops and reports hold', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    const result = runActivationHarness(root, LIVE_LOAD_FAILURE, { DEPLOY_OUTCOME_FILE: path.join(root, 'outcome') });
    assertHeldWithoutDisable(result);
    assert.equal(result.identityd, '0');
    const outcome = readOutcome(root);
    assert.match(outcome, /^verdict=hold$/m, harnessOutput(result) + outcome);
    assert.match(outcome, /^reason_code=services_held$/m);
    assert.match(outcome, /^service_state=stopped$/m);
    assert.match(outcome, /^identityd_state=stopped$/m);
  });
});

test('a failed migration whose restore also failed proves both stops and reports hold', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, ':', { HARNESS_MIGRATION_RC: '3', DEPLOY_OUTCOME_FILE: path.join(root, 'outcome') });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /migration failed and backup restore was refused or failed its integrity check or publication; leaving Node-RED and identityd stopped/, harnessOutput(result));
    assert.equal(result.nodeRed, '0');
    assert.equal(result.identityd, '0');
    assert.equal(result.payloadState && result.payloadState.state, 'held');
    assert.match(result.deployHeld || '', /The migration failed and the restore of its pre-migration copy was refused or failed its integrity check or publication\./);
    const outcome = readOutcome(root);
    assert.match(outcome, /^verdict=hold$/m, harnessOutput(result) + outcome);
    assert.match(outcome, /^reason_code=services_held$/m);
    assert.match(outcome, /^service_state=stopped$/m);
    assert.match(outcome, /^identityd_state=stopped$/m);
  });
});

test('a hold whose Node-RED stop cannot be proven again reports incomplete-recovery', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, // The migration's stop wait succeeds; the proof at the hold does not.
      'wait_for_node_red_stop() { [ -z "${HARNESS_STOPPED_ONCE:-}" ] || return 1; HARNESS_STOPPED_ONCE=1; }',
      { HARNESS_MIGRATION_RC: '3', DEPLOY_OUTCOME_FILE: path.join(root, 'outcome') });
    assert.notEqual(result.status, 0, harnessOutput(result));
    const outcome = readOutcome(root);
    assert.match(outcome, /^verdict=incomplete-recovery$/m, harnessOutput(result) + outcome);
    assert.match(outcome, /^service_state=unknown$/m);
  });
});

for (const operation of ['migration', 'reconciliation']) {
  test(`#872: TERM during ${operation} restore hold keeps both services stopped`, () => {
    withActivationRoot((root) => {
      const result = runActivationHarness(root,
        'prove_hold_stops() { echo interrupted-in-hold >&2; kill -TERM "$$"; }',
        operation === 'migration' ? { HARNESS_MIGRATION_RC: '3' } : {
          HARNESS_FOREIGN_ROW: '1',
          HARNESS_RECONCILE_RC: '3',
          HARNESS_RECONCILE_PLANNED: '1',
        });
      assert.match(result.stderr, /interrupted-in-hold/, harnessOutput(result));
      assert.equal(result.status, 143, harnessOutput(result));
      assert.doesNotMatch(result.stderr, /runs again as this deploy found it/, harnessOutput(result));
      assert.doesNotMatch(result.nodeRedLog, /\b(start|restart)\b/, harnessOutput(result));
      assert.equal(result.nodeRed, '0', harnessOutput(result));
      assert.equal(result.identityd, '0', harnessOutput(result));
      assert.equal(result.payloadState && result.payloadState.state, 'held', harnessOutput(result));
    });
  });
}

test('#872: reconcile exit 3 under planned ledger holds Node-RED and identityd stopped without restore_as_found restart', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, ':', {
      HARNESS_FOREIGN_ROW: '1',
      HARNESS_RECONCILE_RC: '3',
      HARNESS_RECONCILE_PLANNED: '1',
      DEPLOY_OUTCOME_FILE: path.join(root, 'outcome'),
    });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stdout, /Foreign-numbered schema_migrations ledger detected/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /renumbered ledger rows only/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /runs again as this deploy found it/, harnessOutput(result));
    assert.match(result.stderr, /ledger numbering reconciliation failed and backup restore was refused or failed its integrity check or publication; leaving Node-RED and identityd stopped/, harnessOutput(result));
    assert.equal(result.nodeRed, '0', harnessOutput(result));
    assert.match(result.nodeRedLog, /\bstop\b/, harnessOutput(result));
    assert.doesNotMatch(result.nodeRedLog, /\b(start|restart)\b/, harnessOutput(result));
    assert.equal(result.identityd, '0', harnessOutput(result));
    assert.equal(result.payloadState && result.payloadState.state, 'held', harnessOutput(result));
    assert.match(result.payloadState.reason || '', /ledger numbering reconciliation failed and the restore of its pre-migration copy was refused or failed its integrity check or publication/);
    assert.match(result.deployHeld || '', /HELD: Node-RED stopped\. The ledger numbering reconciliation failed and the restore of its pre-migration copy was refused or failed its integrity check or publication\. Check the database, and restore the pre-migration copy kept in /);
    assert.doesNotMatch(result.deployHeld || '', /run the deploy again/);
    const outcome = readOutcome(root);
    assert.match(outcome, /^verdict=hold$/m, harnessOutput(result) + outcome);
    assert.match(outcome, /^reason_code=services_held$/m);
    assert.match(outcome, /^service_state=stopped$/m);
    assert.match(outcome, /^identityd_state=stopped$/m);
  });
});

test('#872: reconcile exit 3 whose Node-RED stop cannot be proven again reports incomplete-recovery', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root,
      'wait_for_node_red_stop() { [ -z "${HARNESS_STOPPED_ONCE:-}" ] || return 1; HARNESS_STOPPED_ONCE=1; }',
      {
        HARNESS_FOREIGN_ROW: '1',
        HARNESS_RECONCILE_RC: '3',
        HARNESS_RECONCILE_PLANNED: '1',
        DEPLOY_OUTCOME_FILE: path.join(root, 'outcome'),
      });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.doesNotMatch(result.nodeRedLog, /\b(start|restart)\b/, harnessOutput(result));
    const outcome = readOutcome(root);
    assert.match(outcome, /^verdict=incomplete-recovery$/m, harnessOutput(result) + outcome);
    assert.match(outcome, /^service_state=unknown$/m);
  });
});

test('#872: ordinary reconcile exit 2 and non-3 exits preserve restore_as_found and restart services', () => {
  for (const [rc, planned, label] of [
    ['2', '0', 'exit 2 after clean restore'],
    ['2', '1', 'exit 2 under planned ledger'],
    ['1', '0', 'exit 1 refusal'],
  ]) {
    withActivationRoot((root) => {
      const result = runActivationHarness(root, ':', {
        HARNESS_FOREIGN_ROW: '1',
        HARNESS_RECONCILE_RC: rc,
        HARNESS_RECONCILE_PLANNED: planned,
        DEPLOY_OUTCOME_FILE: path.join(root, 'outcome'),
      });
      assert.notEqual(result.status, 0, `${label}\n${harnessOutput(result)}`);
      assert.match(result.stderr, /ERROR: ledger numbering reconciliation refused or failed; aborting schema migration/, `${label}\n${harnessOutput(result)}`);
      assert.match(result.stderr, /runs again as this deploy found it/, `${label}\n${harnessOutput(result)}`);
      assert.equal(result.nodeRed, '1', `${label}\n${harnessOutput(result)}`);
      assert.match(result.nodeRedLog, /\brestart\b/, `${label}\n${harnessOutput(result)}`);
      assert.equal(result.identityd, '1', `${label}\n${harnessOutput(result)}`);
      assert.equal(result.deployHeld, null, `${label}\n${harnessOutput(result)}`);
      assert.notEqual(result.payloadState && result.payloadState.state, 'held', `${label}\n${harnessOutput(result)}`);
      const outcome = readOutcome(root);
      assert.match(outcome, /^verdict=refused$/m, `${label}\n${harnessOutput(result)}${outcome}`);
    });
  }
});

test('staging returns failure from inside a condition when a fetch fails', () => {
  withActivationRoot((root) => {
    const tmp = path.join(root, 'tmp');
    const stage = path.join(root, 'node-red', '.osi-command-ledger-stage.harness');
    fs.mkdirSync(tmp, { recursive: true });
    const script = `set -eu
REPO_ROOT=${shellQuote(ROOT)}
TMP_DIR=${shellQuote(tmp)}
NODE_RED_ROOT=${shellQuote(path.join(root, 'node-red'))}
COMMAND_LEDGER_STAGE_ROOT="$NODE_RED_ROOT"
COMMAND_LEDGER_STAGE=${shellQuote(stage)}
COMMAND_LEDGER_INSTALLER="$TMP_DIR/deploy-command-ledger-dependency.js"
${commandLedgerPins()}
mkdir -p "$NODE_RED_ROOT"
fetch() {
    mkdir -p "$(dirname "$2")"
    if [ "$1" = "$HARNESS_FAIL_FETCH" ]; then
        return 22
    fi
    cp "$REPO_ROOT/$1" "$2"
}
${shellFunction('fetch_required')}
${shellFunction('stage_command_ledger_dependency')}
if stage_command_ledger_dependency; then
    echo "STAGE-RC=0"
else
    echo "STAGE-RC=$?"
fi
`;
    const result = spawnSync('sh', ['-c', script], {
      encoding: 'utf8',
      env: { ...process.env, HARNESS_FAIL_FETCH: 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ledger/index.js' },
      timeout: 60000,
    });
    assert.equal(result.status, 0, harnessOutput(result));
    assert.doesNotMatch(result.stdout, /STAGE-RC=0/, harnessOutput(result));
    assert.match(result.stdout, /STAGE-RC=[1-9]/);
    assert.doesNotMatch(result.stdout, new RegExp(STAGED_LINE));
    assert.doesNotMatch(result.stdout, /--- osi-command-ledger index\.js ---\nOK\n/,
      'fetch_required must not report OK for a failed fetch');
    assert.doesNotMatch(result.stdout, /--- osi-watermark-binding canonicalization\.js ---/,
      'staging must stop at the failed fetch');
  });
});

test('a post-activation load failure after a committed migration also reports the files and holds services', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    const result = runActivationHarness(root, LIVE_LOAD_FAILURE, { HARNESS_MIGRATION_COMMITS: '1' });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.equal(result.exitState, 'activated=0 flipped=0 committed=1', harnessOutput(result));
    for (const line of CANDIDATE_FILES) assert.match(result.stderr, line, harnessOutput(result));
    assert.match(result.stderr, /the previous payload is held stopped/);
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.nodeRed, '0');
    assert.equal(result.identityd, '0');
    assertHeldWithoutDisable(result);
    assert.deepEqual(result.liveLedger, restoredHashes());
  });
});

test('an activation that stops between renames reports the mixed ledger files', (t) => {
  if (typeof process.getuid === 'function' && process.getuid() === 0) {
    t.skip('root ignores directory permissions');
    return;
  }
  withActivationRoot((root) => {
    // The binding is renamed into place first; the ledger directory then
    // refuses the package.json rename.
    const result = runActivationHarness(root, 'chmod 555 "$NODE_RED_ROOT/osi-command-ledger"');
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
    assert.match(result.stderr, /osi-watermark-binding\/canonicalization\.js: candidate/, harnessOutput(result));
    assert.match(result.stderr, /osi-command-ledger\/package\.json: previous/);
    assert.match(result.stderr, /osi-command-ledger\/index\.js: previous/);
    assert.match(result.stderr, /stopped part-way: the old ledger index with the candidate binding/);
    assert.match(result.stderr, /the live command-ledger files load in a fresh process/);
    // The installer proved this mix loads before it moved anything, so the
    // existing failure path restarts the previous payload on it.
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.nodeRed, '1');
    assert.equal(result.identityd, '1');
  });
});

// --- Migration runner fetch -------------------------------------------------
//
// The bundled seed of a main commit before migration 0068 is a real database
// stamped at 0067. These tests run the shipped fetch_migration_runner and the
// real migrate-cli.js and verify-head-cli.js against a copy of it.

let preMigrationDb = null;
function preMigrationDbFile() {
  if (!preMigrationDb) {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-pre-0068-db-'));
    preMigrationDb = path.join(dir, 'farming.db');
    fs.writeFileSync(preMigrationDb, execFileSync('git', ['show', `${PRE_0068_MAIN_COMMIT}:conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db`],
      { cwd: ROOT, maxBuffer: 64 * 1024 * 1024 }));
    process.on('exit', () => fs.rmSync(dir, { recursive: true, force: true }));
  }
  return preMigrationDb;
}

function dbHead(root) {
  return execFileSync('sqlite3', [path.join(root, 'farming.db'), "SELECT MAX(version) FROM schema_migrations WHERE status='applied'"], { encoding: 'utf8' }).trim();
}

const MIGRATION_NAMES = Object.keys(JSON.parse(fs.readFileSync(path.join(ROOT, 'database/migrations/ordered/CHECKSUMS.json'), 'utf8'))).sort();
const LAST_MIGRATION = MIGRATION_NAMES[MIGRATION_NAMES.length - 1];
const LAST_VERSION = String(Number(LAST_MIGRATION.slice(0, 4)));

function runRunnerHarness(root, env = {}, inject = ':') {
  return runActivationHarness(root, inject, { HARNESS_REAL_MIGRATE: '1', HARNESS_DB_SOURCE: preMigrationDbFile(), ...env }, { realRunner: true });
}

test('the real migration runner takes a pre-0068 database to head and activates the ledger', () => {
  // The starting database is stamped at 0067; the deploy under test must carry
  // 0068 (the migration the ledger activation waits for) and may carry later ones.
  assert.ok(Number(LAST_VERSION) >= 68, 'these tests need 0068 or a later migration as the newest one on this line');
  withActivationRoot((root) => {
    const result = runRunnerHarness(root);
    assert.equal(result.status, 0, harnessOutput(result));
    assert.equal(dbHead(root), LAST_VERSION);
    assert.equal(result.exitState, 'activated=1 flipped=1 committed=1');
    assert.equal(result.activeFlows, 'new');
  });
});

const RUNNER_FETCH_TARGETS = [
  [`database/migrations/ordered/${LAST_MIGRATION}`, LAST_MIGRATION],
  ['database/migrations/ordered/CHECKSUMS.json', 'CHECKSUMS.json'],
  ['lib/osi-migrate/runner.js', 'runner.js'],
  ['lib/osi-migrate/migration-manifest.js', 'migration-manifest.js'],
  ['lib/osi-migrate/migrations-loader.js', 'migrations-loader.js'],
  ['scripts/deploy-runner-checksums.json', 'deploy-runner-checksums.json'],
];

for (const [target, name] of RUNNER_FETCH_TARGETS) {
  for (const fault of ['missing', 'truncated', 'empty', 'unwritten']) {
    test(`a ${fault} download of ${name} stops the deploy before the migration`, () => {
      withActivationRoot((root) => {
        const result = runRunnerHarness(root, { HARNESS_FETCH_PATH: target, HARNESS_FETCH_FAULT: fault });
        assert.notEqual(result.status, 0, harnessOutput(result));
        const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
        assert.match(result.stderr, new RegExp(`ERROR: [^\\n]*${escaped}`), harnessOutput(result));
        assert.doesNotMatch(result.stdout, /\[migrate\] applied/, harnessOutput(result));
        assert.doesNotMatch(result.stdout, /--- Stop Node-RED for schema migration ---/);
        assert.equal(dbHead(root), '67', 'nothing may be migrated');
        assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
        assert.equal(result.activeFlows, 'prev');
        assert.equal(result.newPayloadKept, false);
        // The fetch runs before Node-RED is stopped for the migration: it was
        // never stopped and identityd is restored.
        assert.doesNotMatch(result.nodeRedLog, /stop/);
        assert.equal(result.nodeRed, '1');
        assert.equal(result.identityd, '1');
        assert.deepEqual(result.liveLedger, oldPairHashes());
      });
    });
  }
}

// A download cut between two statements still parses: the syntax check
// passes, and the file has lost its exports or its CLI block (#762). The
// checksum check stops the deploy before the migration all the same.
for (const [target, name, marker] of [
  ['lib/osi-migrate/runner.js', 'runner.js', /^module\.exports = /m],
  ['scripts/verify-devices-rebuild-fence.js', 'verify-devices-rebuild-fence.js', /^if \(require\.main === module\)/m],
  ['scripts/migrate-cli.js', 'migrate-cli.js', /^if \(require\.main === module\)/m],
]) {
  test(`a download of ${name} cut at a statement boundary (valid JavaScript) stops the deploy before the migration`, () => {
    const source = fs.readFileSync(path.join(ROOT, target), 'utf8');
    const cut = source.search(marker);
    assert.ok(cut > 0, `${name} has the marker`);
    const prefix = source.slice(0, cut);
    // The premise: the prefix parses, so a syntax check alone would let it through.
    new (require('node:vm').Script)(`(function (exports, require, module, __filename, __dirname) {${prefix.replace(/^#!.*/, '')}\n})`);
    withActivationRoot((root) => {
      const result = runRunnerHarness(root, { HARNESS_FETCH_PATH: target, HARNESS_FETCH_FAULT: 'prefix', HARNESS_FETCH_PREFIX_BYTES: String(Buffer.byteLength(prefix)) });
      assert.notEqual(result.status, 0, harnessOutput(result));
      const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      assert.match(result.stderr, new RegExp(`ERROR: [^\\n]*${escaped} does not match its checksum`), harnessOutput(result));
      assert.doesNotMatch(result.stdout, /--- Stop Node-RED for schema migration ---/);
      assert.equal(dbHead(root), '67', 'nothing may be migrated');
      assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
      assert.equal(result.nodeRed, '1');
    });
  });
}

// --- Other steps of the schema phase that ran without set -e ------------------

function assertSchemaPhaseStopped(result, message, { nodeRedStopped }) {
  assert.notEqual(result.status, 0, harnessOutput(result));
  assert.match(result.stderr, message, harnessOutput(result));
  assert.doesNotMatch(result.stdout, /\[migrate\] applied/, harnessOutput(result));
  assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
  assert.equal(result.activeFlows, 'prev');
  assert.equal(result.newPayloadKept, false);
  assert.equal(/stop/.test(result.nodeRedLog), nodeRedStopped, harnessOutput(result));
  // Never stopped, or restarted on the previous payload: running either way.
  assert.equal(result.nodeRed, '1');
  assert.equal(result.identityd, '1');
}

test('a failed fetch of the reconciliation assets stops the deploy at that step', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, ':', {
      HARNESS_FOREIGN_ROW: '1',
      HARNESS_FETCH_PATH: 'scripts/reconcile-ledger-numbering.js',
    });
    assert.match(result.stdout, /Foreign-numbered schema_migrations ledger detected/, harnessOutput(result));
    assertSchemaPhaseStopped(result, /ERROR: could not fetch scripts\/reconcile-ledger-numbering\.js/, { nodeRedStopped: true });
    assert.match(result.stderr, /ERROR: could not fetch the ledger numbering reconciliation assets/);
    assert.doesNotMatch(result.stderr, /Cannot find module/, 'the reconciliation tool must not be started');
  });
});

test('a migration backup directory that cannot be created stops the deploy at that step', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, 'printf x > "$TMP_DIR/blocker"; MIGRATE_BACKUP_DIR="$TMP_DIR/blocker/backups"');
    assertSchemaPhaseStopped(result, /ERROR: could not create the migration backup directory/, { nodeRedStopped: false });
  });
});

test('a failed ledger read in the reconciliation probe stops the deploy at that step', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root,
      'sqlite3() { case "$*" in *"version > 21"*) return 1 ;; esac; command sqlite3 "$@"; }');
    assertSchemaPhaseStopped(result, /ERROR: could not read the schema_migrations ledger for the reconciliation probe/, { nodeRedStopped: true });
  });
});

test('a failed comparison in the reconciliation probe stops the deploy at that step', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root,
      'node() { case "$2" in *ledgerChecksum*) return 1 ;; esac; command node "$@"; }');
    assertSchemaPhaseStopped(result, /ERROR: the reconciliation probe could not compare the ledger with CHECKSUMS\.json/, { nodeRedStopped: true });
  });
});

// --- Fix round 1: decide the hold by loading the live pair ------------------

test('a candidate pair that does not load is replaced by the kept previous files, and the previous payload restarts', () => {
  withActivationRoot((root) => {
    writeCandidateLoadFailure(root);
    const result = runActivationHarness(root, LIVE_LOAD_FAILURE);
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.equal(result.exitState, 'activated=0 flipped=0 committed=0', harnessOutput(result));
    assert.match(result.stderr, /restored the state from before this activation from \S*\.osi-command-ledger-previous\.new, and it loads/, harnessOutput(result));
    assert.equal(result.holdMarker, null);
    assert.doesNotMatch(result.stderr, /held stopped/);
    assert.deepEqual(result.liveLedger, restoredHashes());
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.nodeRed, '1', 'the previous payload must be restarted and confirmed');
    assert.equal(result.identityd, '1');
    assert.equal(result.nodeRedBoot, null);
    assert.deepEqual(result.ledgerCopies, ['.osi-command-ledger-previous.new']);
  });
});

test('a transient failure of the installer load check does not hold a gateway whose live pair loads', () => {
  withActivationRoot((root) => {
    writeTransientLoadFailure(root);
    const result = runActivationHarness(root, LIVE_LOAD_FAILURE);
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /injected transient load failure/, harnessOutput(result));
    assert.match(result.stderr, /the live command-ledger files load in a fresh process/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /held stopped/);
    assert.deepEqual(result.liveLedger, candidateHashes());
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.nodeRed, '1');
    assert.equal(result.identityd, '1');
    assert.equal(result.nodeRedBoot, null);
  });
});

test('a re-run after a hold holds again while the live pair does not load, and a good run releases it', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    const first = runActivationHarness(root, LIVE_LOAD_FAILURE);
    assertHeldWithoutDisable(first);

    // The fault persists, so it is present from the start of the re-run.
    const second = runActivationHarness(root, LIVE_LOAD_FAILURE, {}, { rerun: true, preStage: LIVE_LOAD_FAILURE });
    assert.notEqual(second.status, 0, harnessOutput(second));
    assert.match(second.stderr, /WARNING: this gateway has been in a command-ledger hold since \S+ \(.+\); the live pair still does not load/, harnessOutput(second));
    assert.doesNotMatch(second.stderr, /load in a fresh process/);
    assert.equal(second.activeFlows, 'prev');
    assert.equal(second.nodeRed, '0', 'a re-run must not restart the previous payload beside a ledger that does not load');
    assertHeldWithoutDisable(second);

    fs.rmSync(path.join(root, 'fail-live-ledger-load.js'));
    fs.writeFileSync(path.join(root, 'fail-live-ledger-load.js'), '');
    const third = runActivationHarness(root, ':', {}, { rerun: true });
    assert.equal(third.status, 0, harnessOutput(third));
    // The early check finds the restored pair loading and clears the hold
    // before staging.
    assert.match(third.stdout, /OK: the live command-ledger pair loads again; cleared the command-ledger hold recorded at/, harnessOutput(third));
    assert.equal(third.exitState, 'activated=1 flipped=1 committed=0');
    assert.equal(third.nodeRedBoot, null);
    assert.equal(third.holdMarker, null);
    assert.deepEqual(third.ledgerCopies, []);
    assert.deepEqual(third.liveLedger, candidateHashes());
  });
});

test('an unreadable live ledger file is reported as undetermined, not as a proven mix', () => {
  withActivationRoot((root) => {
    const nodeRedRoot = path.join(root, 'node-red');
    writeOldPair(nodeRedRoot);
    const before = [
      `osi-command-ledger/package.json ${sha256(path.join(OLD_LEDGER_FIXTURE, 'package.json'))}`,
      `osi-command-ledger/index.js ${sha256(path.join(OLD_LEDGER_FIXTURE, 'index.js'))}`,
      'osi-watermark-binding/canonicalization.js absent',
    ].join('\n');
    const script = `set -eu
NODE_RED_ROOT=${shellQuote(nodeRedRoot)}
NODE_RED_INIT=:
node_red_restart_needed=0
identityd_deploy_state=restore_running
${commandLedgerPins()}
${['report_command_ledger_activation_failure', 'command_ledger_live_pair_loads', 'restore_command_ledger_copy',
  'release_command_ledger_boot_hold', 'hold_for_unloadable_command_ledger', 'clear_command_ledger_hold',
  'command_ledger_none_live'].map(optionalShellFunction).join('\n')}
# The producer reads package.json, then fails on index.js (EACCES, EIO).
command_ledger_live_hashes() {
    printf 'osi-command-ledger/package.json %s\\n' "$COMMAND_LEDGER_PACKAGE_SHA256"
    return 1
}
report_command_ledger_activation_failure ${shellQuote(before)} ${shellQuote(path.join(nodeRedRoot, '.osi-command-ledger-previous.none'))} || true
`;
    const result = spawnSync('sh', ['-c', script], { encoding: 'utf8', timeout: 60000 });
    assert.equal(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /could not determine which command-ledger files are in place/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /proved loadable/, harnessOutput(result));
  });
});

for (const [label, inject] of [
  ['database', 'ls() { case "$*" in *farming.db) return 2 ;; esac; command ls "$@"; }'],
  ['WAL', 'printf x > "$DB_PATH-wal"; ls() { case "$*" in *farming.db-wal) return 2 ;; esac; command ls "$@"; }'],
]) {
  test(`an unreadable ${label} size fails the disk preflight instead of reading as zero`, () => {
    withActivationRoot((root) => {
      const result = runActivationHarness(root, inject);
      assert.notEqual(result.status, 0, harnessOutput(result));
      assert.match(result.stderr, /ERROR: could not read the size of \S*farming\.db\S* for the disk preflight/, harnessOutput(result));
      assert.doesNotMatch(result.stdout, /\[migrate\] applied/);
      assert.doesNotMatch(result.nodeRedLog, /stop/, 'the disk preflight runs before Node-RED is stopped');
      assert.equal(result.activeFlows, 'prev');
      assert.equal(result.nodeRed, '1');
    });
  });
}

// --- Fix round 2: stop-only hold, marker checked by every deploy -------------

test('a gateway without a command ledger whose installer fails is left as it was, without a hold', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, 'printf "%s\\n" "process.exit(1);" > "$COMMAND_LEDGER_INSTALLER"', {}, { noLedger: true });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /no command-ledger files are in place, as before this activation/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /held stopped/);
    assert.equal(result.holdMarker, null);
    assert.equal(result.activeFlows, 'prev');
    assert.equal(result.nodeRed, '1', 'the previous payload, which ran without a ledger, must be restarted');
    assert.equal(result.identityd, '1');
    assert.equal(result.nodeRedBoot, null);
    assert.deepEqual(Object.values(result.liveLedger), [null, null, null]);
  });
});

test('a gateway without a command ledger gets its absence back when the activated pair does not load', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    const result = runActivationHarness(root, LIVE_LOAD_FAILURE, {}, { noLedger: true });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /no command-ledger files are in place, as before this activation/, harnessOutput(result));
    assert.doesNotMatch(result.stderr, /held stopped/);
    assert.equal(result.holdMarker, null);
    assert.deepEqual(Object.values(result.liveLedger), [null, null, null], 'the candidate files must be moved out of the live tree');
    assert.ok(fs.existsSync(path.join(root, 'node-red', '.osi-command-ledger-previous.new', 'failed', 'osi-command-ledger', 'index.js')),
      'the moved candidate files are kept beside the copy');
    assert.equal(result.nodeRed, '1');
    assert.equal(result.nodeRedBoot, null);
  });
});

test('a deploy that fails before activation reports and clears an earlier hold once the pair loads', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    assertHeldWithoutDisable(runActivationHarness(root, LIVE_LOAD_FAILURE));
    fs.writeFileSync(path.join(root, 'fail-live-ledger-load.js'), '');
    const later = runActivationHarness(root, 'printf x > "$TMP_DIR/blocker"; MIGRATE_BACKUP_DIR="$TMP_DIR/blocker/backups"', {}, { rerun: true });
    assert.notEqual(later.status, 0, harnessOutput(later));
    assert.match(later.stdout, /OK: the live command-ledger pair loads again; cleared the command-ledger hold recorded at \d{4}-/, harnessOutput(later));
    assert.match(later.stderr, /could not create the migration backup directory/);
    assert.equal(later.holdMarker, null);
    assert.equal(later.nodeRedBoot, null);
  });
});

test('a deploy that fails before activation reports a hold that still applies', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    assertHeldWithoutDisable(runActivationHarness(root, LIVE_LOAD_FAILURE));
    const later = runActivationHarness(root, `${LIVE_LOAD_FAILURE}; printf x > "$TMP_DIR/blocker"; MIGRATE_BACKUP_DIR="$TMP_DIR/blocker/backups"`, {},
      { rerun: true, preStage: LIVE_LOAD_FAILURE });
    assert.notEqual(later.status, 0, harnessOutput(later));
    assert.match(later.stderr, /WARNING: this gateway has been in a command-ledger hold since \S+ \(.+\); the live pair still does not load; the deploy continues/, harnessOutput(later));
    assert.match(later.holdMarker || '', /^reason=/m, 'the marker stays until a pair loads');
  });
});

test('the copy of the previous ledger files is taken at staging, before anything is stopped', () => {
  withActivationRoot((root) => {
    const result = runActivationHarness(root, ':', {}, {
      preStage: 'cp() { case "$*" in *.osi-command-ledger-previous*) return 1 ;; esac; command cp "$@"; }',
    });
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /could not copy the live command-ledger files to \S*\.osi-command-ledger-previous\.new/, harnessOutput(result));
    assert.doesNotMatch(result.stdout, /Stop Node-RED for schema migration/);
    assert.doesNotMatch(result.nodeRedLog, /stop/);
    assert.deepEqual(result.ledgerCopies, [], 'a partial copy is removed');
    assert.equal(result.activeFlows, 'prev');
    assert.deepEqual(result.liveLedger, oldPairHashes());
  });
});

test('a failed restore leaves no temporary file beside the live ledger', () => {
  withActivationRoot((root) => {
    writeLiveLoadFailure(root);
    const result = runActivationHarness(root,
      `${LIVE_LOAD_FAILURE}; mv() { case "$*" in *.osi-restore*) return 1 ;; esac; command mv "$@"; }`);
    assert.notEqual(result.status, 0, harnessOutput(result));
    assert.match(result.stderr, /restoring the state from before this activation from \S* failed/, harnessOutput(result));
    assert.deepEqual(result.restoreLeftovers, []);
    assertHeldWithoutDisable(result);
  });
});

test('deploy.sh checks for a command-ledger hold before its first fetch and never disables a service at boot', () => {
  const check = DEPLOY.indexOf('\ncheck_command_ledger_hold\n');
  const firstFetch = DEPLOY.indexOf('\nrun_communication_preflight\n');
  assert.ok(check > 0 && check < firstFetch, 'check_command_ledger_hold must run before run_communication_preflight');
  assert.doesNotMatch(DEPLOY, /node-red"?\s+disable|NODE_RED_INIT"?\s+disable/, 'deploy.sh must not disable Node-RED at boot');
  assert.doesNotMatch(DEPLOY, /\$NODE_RED_INIT"? enable/, 'with nothing disabled there is nothing to re-enable');
});
