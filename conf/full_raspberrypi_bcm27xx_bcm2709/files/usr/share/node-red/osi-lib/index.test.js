'use strict';
// Co-located tests for osi-lib (refactor-program 1.A1, spec §B).
// Env overrides MUST be set before the module is first required —
// BASE/COOLDOWN_MS are read once at load.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const assert = require('node:assert/strict');

const FIXTURE_BASE = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-lib-test-'));
process.env.OSI_LIB_BASE = FIXTURE_BASE;
process.env.OSI_LIB_COOLDOWN_MS = '80';

test.after(() => {
  fs.rmSync(FIXTURE_BASE, { recursive: true, force: true });
});

const osiLib = require('./index');

const sleep = (ms) => new Promise((res) => setTimeout(res, ms));

test('NAME_TO_PATH is exported and lists all launch entries', () => {
  assert.deepEqual(Object.keys(osiLib.NAME_TO_PATH).sort(), [
    'agronomy-daily',
    'agroscope-uplink-transform',
    'chirpstack',
    'clover-soil',
    'command-ingress',
    'crop-kc',
    'daily-scheduler',
    'dendro-analytics',
    'device-commands',
    'device-writer',
    'entity-name',
    'health-helper',
    'history-helper',
    'history-router',
    'history-sync',
    'installation',
    'installation-location',
    'journal-replication',
    'local-password-reset',
    'lsn50-normalize',
    'network-api',
    'osi-command-ledger',
    'osi-db-helper',
    'osi-irrigation-policy',
    'osi-journal',
    'osi-system-settings',
    'osi-valve-control',
    'radio',
    'rain',
    'rejection-recovery',
    'scheduler-mean-query',
    'scope',
    'scoped-access-commands',
    'sdi12-archive',
    'sdi12-commissioning',
    'sdi12-normalize',
    'sdi12-reassemble',
    'sdi12-recipe',
    'station-hours',
    'tektelic-ingest',
    'uc512-normalize',
    'uplink-dedup',
    'watermark-helper',
    'weather-provider',
    'zone-commands',
    'zone-env',
  ]);
  assert.equal(osiLib.NAME_TO_PATH['uplink-dedup'], 'osi-uplink-dedup-guard');
  assert.equal(osiLib.NAME_TO_PATH['history-sync'], 'osi-history-sync-helper');
  assert.equal(osiLib.NAME_TO_PATH['chirpstack'], 'osi-chirpstack-helper');
  assert.equal(osiLib.NAME_TO_PATH['clover-soil'], 'osi-clover-soil');
  assert.equal(osiLib.NAME_TO_PATH['tektelic-ingest'], 'osi-tektelic-ingest');
  assert.equal(osiLib.NAME_TO_PATH['dendro-analytics'], 'osi-dendro-analytics');
  assert.equal(osiLib.NAME_TO_PATH['zone-env'], 'osi-zone-env');
  assert.equal(osiLib.NAME_TO_PATH['weather-provider'], 'osi-weather-provider');
  assert.equal(osiLib.NAME_TO_PATH['crop-kc'], 'osi-crop-kc');
  assert.equal(osiLib.NAME_TO_PATH['device-writer'], 'osi-device-writer');
  assert.equal(osiLib.NAME_TO_PATH['entity-name'], 'osi-entity-name');
  assert.equal(osiLib.NAME_TO_PATH['uc512-normalize'], 'osi-uc512-normalize');
  assert.equal(osiLib.NAME_TO_PATH['command-ingress'], 'osi-command-ingress');
  assert.equal(osiLib.NAME_TO_PATH['osi-valve-control'], 'osi-valve-control');
  assert.equal(osiLib.NAME_TO_PATH['watermark-helper'], 'osi-watermark-helper');
  assert.equal(osiLib.NAME_TO_PATH['rejection-recovery'], 'osi-rejection-recovery');
  assert.equal(osiLib.NAME_TO_PATH['scope'], 'osi-scope-helper');
  assert.equal(osiLib.NAME_TO_PATH['local-password-reset'], 'osi-local-password-reset');
  assert.equal(osiLib.NAME_TO_PATH['scheduler-mean-query'], 'osi-scheduler-mean-query');
  assert.equal(osiLib.NAME_TO_PATH['daily-scheduler'], 'osi-daily-scheduler');
  assert.equal(osiLib.NAME_TO_PATH['scoped-access-commands'], 'osi-scoped-access-commands');
  assert.equal(osiLib.NAME_TO_PATH['osi-system-settings'], 'osi-system-settings');
  assert.equal(osiLib.NAME_TO_PATH['lsn50-normalize'], 'osi-lsn50-normalize');
  assert.equal(osiLib.NAME_TO_PATH['sdi12-recipe'], 'osi-sdi12-recipe');
  assert.equal(osiLib.NAME_TO_PATH['station-hours'], 'osi-station-hours');
  assert.equal(osiLib.NAME_TO_PATH.rain, 'osi-rain');
  assert.equal(osiLib.NAME_TO_PATH['agronomy-daily'], 'osi-agronomy-daily');
  assert.equal(osiLib.NAME_TO_PATH['sdi12-commissioning'], 'osi-sdi12-commissioning');
  assert.equal(osiLib.NAME_TO_PATH['agroscope-uplink-transform'], 'codecs/agroscope_uplink_transform');
  assert.equal(osiLib.NAME_TO_PATH['health-helper'], 'osi-health-helper');
  assert.equal(osiLib.NAME_TO_PATH['history-helper'], 'osi-history-helper');
  assert.equal(osiLib.NAME_TO_PATH['history-router'], 'osi-history-router');
  assert.equal(osiLib.NAME_TO_PATH['osi-db-helper'], 'osi-db-helper');
  assert.equal(osiLib.NAME_TO_PATH['osi-command-ledger'], 'osi-command-ledger');
  assert.equal(osiLib.NAME_TO_PATH['osi-irrigation-policy'], 'osi-irrigation-policy');
  assert.equal(osiLib.NAME_TO_PATH['zone-commands'], 'osi-zone-commands');
  assert.equal(osiLib.NAME_TO_PATH['osi-journal'], 'osi-journal');
  assert.equal(osiLib.NAME_TO_PATH['journal-replication'], 'osi-journal-replication');
});

test('unknown name returns a typed failure, never throws', () => {
  const r = osiLib.require('no-such-module');
  assert.equal(r.ok, false);
  assert.match(r.error, /unknown osi-lib module: no-such-module/);
});

test('load success returns the module and caches it', () => {
  fs.writeFileSync(path.join(FIXTURE_BASE, 'osi-history-sync-helper.js'),
    "module.exports = { marker: 'v1' };\n");
  const first = osiLib.require('history-sync');
  assert.equal(first.ok, true);
  assert.equal(first.value.marker, 'v1');
  // Overwrite on disk; the cached module must keep serving (success is cached).
  fs.writeFileSync(path.join(FIXTURE_BASE, 'osi-history-sync-helper.js'),
    "module.exports = { marker: 'v2' };\n");
  const second = osiLib.require('history-sync');
  assert.equal(second.ok, true);
  assert.equal(second.value.marker, 'v1');
});

test('command flow helpers load from OSI_LIB_BASE and cache successful modules', () => {
  for (const [name, directory] of [
    ['osi-db-helper', 'osi-db-helper'],
    ['osi-command-ledger', 'osi-command-ledger'],
    ['zone-commands', 'osi-zone-commands'],
    ['sdi12-recipe', 'osi-sdi12-recipe'],
    ['sdi12-commissioning', 'osi-sdi12-commissioning'],
    ['journal-replication', 'osi-journal-replication'],
    ['history-helper', 'osi-history-helper'],
    ['health-helper', 'osi-health-helper'],
  ]) {
    const helperDirectory = path.join(FIXTURE_BASE, directory);
    const helperPath = path.join(helperDirectory, 'index.js');
    fs.mkdirSync(helperDirectory, { recursive: true });
    fs.writeFileSync(helperPath, `module.exports = { marker: '${name}-v1' };\n`);

    const first = osiLib.require(name);
    assert.equal(first.ok, true);
    assert.equal(first.value.marker, `${name}-v1`);

    fs.writeFileSync(helperPath, `module.exports = { marker: '${name}-v2' };\n`);
    const second = osiLib.require(name);
    assert.equal(second.ok, true);
    assert.equal(second.value, first.value);
    assert.equal(second.value.marker, `${name}-v1`);
  }
});

test('load failure -> cooldown quarantine -> retry succeeds after expiry', async () => {
  // codecs/agroscope_uplink_transform does not exist yet in the fixture base.
  const first = osiLib.require('agroscope-uplink-transform');
  assert.equal(first.ok, false);
  assert.equal(first.quarantined, undefined); // a real load attempt, not a cooldown skip
  assert.match(first.error, /Cannot find module/);
  // Immediately again: cooldown must answer without re-attempting the fs load.
  const during = osiLib.require('agroscope-uplink-transform');
  assert.equal(during.ok, false);
  assert.equal(during.quarantined, true);
  assert.match(during.error, /quarantined, retry after cooldown/);
  // Fix the underlying cause, wait out the 80 ms test cooldown, retry succeeds.
  fs.mkdirSync(path.join(FIXTURE_BASE, 'codecs'), { recursive: true });
  fs.writeFileSync(path.join(FIXTURE_BASE, 'codecs', 'agroscope_uplink_transform.js'),
    "module.exports = { toAgroscopeUplink: () => null };\n");
  await sleep(120);
  const after = osiLib.require('agroscope-uplink-transform');
  assert.equal(after.ok, true);
  assert.equal(typeof after.value.toAgroscopeUplink, 'function');
});

test('result-object shape: success has ok+value only; failure has ok+error', () => {
  const ok = osiLib.require('history-sync');
  assert.deepEqual(Object.keys(ok).sort(), ['ok', 'value']);
  const bad = osiLib.require('no-such-module');
  assert.deepEqual(Object.keys(bad).sort(), ['error', 'ok']);
});
