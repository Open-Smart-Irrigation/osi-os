'use strict';
// The mutation pass's probe environment (lib/probe-env.js).
const test = require('node:test'), assert = require('node:assert/strict');
const fs = require('node:fs'), path = require('node:path');
const { probeEnv, PROFILES, DUAL } = require('../lib/probe-env');

const SCENARIOS = path.join(__dirname, '../scenarios');

function scenarioNames() {
  const out = new Map();
  const walk = (dir) => {
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      const f = path.join(dir, e.name);
      if (e.isDirectory()) walk(f);
      else if (e.name.endsWith('.json')) {
        try { const s = JSON.parse(fs.readFileSync(f, 'utf8')); if (s && typeof s.name === 'string' && Array.isArray(s.steps)) out.set(s.name, f); } catch { /* not a scenario */ }
      }
    }
  };
  walk(SCENARIOS);
  return out;
}

test('every profile has its oracle wrapper, and the wrapper preloads the variable the Go side changes', () => {
  for (const [name, p] of Object.entries(PROFILES)) {
    const wrapper = path.join(SCENARIOS, 'dispatch', p.oracle);
    assert.ok(fs.statSync(wrapper).mode & 0o111, name + ': wrapper not executable');
    const preload = /-r "\$here\/([^"]+)"/.exec(fs.readFileSync(wrapper, 'utf8'))[1];
    const text = fs.readFileSync(path.join(SCENARIOS, 'dispatch', preload), 'utf8');
    for (const variable of Object.keys(p.go)) assert.match(text, new RegExp(variable), name + ': preload does not change ' + variable);
  }
});

test('probe scenarios get their profile and mode; others run as recorded by default', () => {
  const names = scenarioNames();
  const expect = {
    'rd-noapp-manual': ['noapp', false], 'dc-noapp-daily': ['noapp', false], 'r1-dispatch-noapp-manual-scoped': ['noapp', true],
    'cb2-nokey-cancel': ['nokey', false], 'r4-dispatch-nokey-timer-states': ['nokey', false], 'cb2-nourl-cancel': ['nourl', false],
    'r3-dispatch-blank-device-eui': ['blank-eui', false], 'r3-q3-claim-empty-device-eui': ['empty-eui', false, ['legacy', 'scoped']],
    'r4-dispatch-uplink-field-tester': ['fieldtester', false],
    'item8c-sensor-downlinks-nosensors': ['nosensors', false, ['legacy']], 'item8c-sensor-downlinks': [null, false, ['legacy', 'scoped']],
    'devices-scoped': [null, true, ['scoped']], 'r7-auth-utf8-scoped': [null, true], 'r5-conn-snapshot-key': [null, false, ['legacy', 'scoped']],
    'timed-open': [null, false, ['legacy']], 'connect-blank-eui-fresh': [null, false],
  };
  for (const [name, [profile, scoped, modes]] of Object.entries(expect)) {
    assert.ok(names.has(name), 'no scenario named ' + name);
    const e = probeEnv(name);
    assert.equal(e.profile, profile, name);
    assert.equal(e.scoped, scoped, name);
    if (modes) assert.deepEqual(e.modes, modes, name);
    assert.equal(Boolean(e.oracleNode), Boolean(profile), name);
  }
  for (const name of DUAL) assert.ok(names.has(name), 'DUAL lists a missing scenario: ' + name);
  // noapp unsets the variable (Node's spawn drops undefined values).
  assert.ok('CHIRPSTACK_APP_ACTUATORS' in probeEnv('rd-noapp-manual').goEnv);
  assert.equal(probeEnv('rd-noapp-manual').goEnv.CHIRPSTACK_APP_ACTUATORS, undefined);
});

test('Go staging uses both pinned release inputs without selecting a backend or creating a live database', (t) => {
  const { stageGoRoot } = require('../lib/backend');
  const root = fs.mkdtempSync(path.join(require('node:os').tmpdir(), 'stage-go-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  stageGoRoot(root);
  for (const [staged, source] of [
    ['usr/share/db/farming.db', 'database/farming.db'],
    ['usr/share/osi-edge/CHECKSUMS.json', 'database/migrations/ordered/CHECKSUMS.json'],
  ]) {
    assert.ok(fs.readFileSync(path.join(root, staged)).equals(fs.readFileSync(path.resolve(__dirname, '../../..', source))), staged);
  }
  for (const dir of ['tmp/lock', 'tmp/run']) assert.deepEqual(fs.readdirSync(path.join(root, dir)), []);
  for (const file of ['etc/osi-backend', 'data/db/farming.db']) assert.equal(fs.existsSync(path.join(root, file)), false);
});
