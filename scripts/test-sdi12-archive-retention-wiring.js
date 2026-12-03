'use strict';

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { scanFunctionNodes } = require('./flows-bare-require-scan');

const root = path.join(__dirname, '..');
const flowsPaths = ['bcm2712', 'bcm2709'].map(profile =>
  path.join(root, `conf/full_raspberrypi_bcm27xx_${profile}/files/usr/share/flows.json`));
const handlerId = 'sdi12-archive-retention-fn';
const timerId = 'sdi12-archive-retention-tick';
const pollId = 'sdi12-recipe-poll-fn';

test('the shipped SDI-12 archive retention adapter runs only from its own timer', async () => {
  const [canonical, mirror] = flowsPaths.map(filename => fs.readFileSync(filename, 'utf8'));
  assert.equal(canonical, mirror, 'maintained flow copies match');
  const flows = JSON.parse(canonical);
  assert.equal(JSON.stringify(flows, null, 2) + '\n', canonical);
  const singleNode = id => {
    const matches = flows.filter(node => node.id === id);
    assert.equal(matches.length, 1, `expected a single ${id}`);
    return matches[0];
  };
  const timer = singleNode(timerId);
  const handler = singleNode(handlerId);
  const poll = singleNode(pollId);
  const tab = singleNode('sdi12-tab');
  assert.equal(tab.type, 'tab');
  assert.ok(!tab.disabled, 'SDI-12 tab is enabled');
  assert.ok(!timer.d && !handler.d, 'retention nodes are enabled');
  assert.equal(timer.type, 'inject');
  assert.equal(timer.z, tab.id);
  assert.equal(timer.repeat, '60');
  assert.equal(timer.crontab, '');
  assert.equal(timer.once, true);
  assert.equal(timer.onceDelay, 45);
  assert.deepEqual(timer.wires, [[handlerId]]);
  assert.equal(handler.z, tab.id);
  assert.equal(handler.type, 'function');
  assert.equal(handler.outputs, 0);
  assert.equal(handler.initialize, '', 'retention handler has no On Start code');
  assert.equal(handler.finalize, '', 'retention handler has no On Stop code');
  assert.deepEqual(handler.libs, [{ var: 'osiLib', module: 'osi-lib' }]);
  assert.deepEqual(handler.wires, []);
  const inbound = id => flows.filter(node => (node.wires || []).flat().includes(id)).map(node => node.id);
  assert.deepEqual(inbound(timerId), [], 'no flow can trigger the retention timer');
  assert.deepEqual(inbound(handlerId), [timerId], 'only the retention timer can invoke maintenance');
  assert.match(poll.func, /if \(!await commissioningLoad\.value\.recipePollHasDevices\(\{ db, flow, node \}\)\) return null;/);
  assert.deepEqual(scanFunctionNodes(flows), []);

  const run = new Function('msg', 'node', 'osiLib', handler.func);
  const msg = {};
  const errors = [];
  let runs = 0;
  const node = { error(message, source) { errors.push({ message, source }); } };
  const loader = {
    require(name) {
      assert.equal(name, 'sdi12-archive');
      return { ok: true, value: { liveMaintain(scope) {
        assert.deepEqual(scope, { node, osiLib: loader });
        runs++;
        return Promise.resolve(null);
      } } };
    },
  };
  assert.equal(await run(msg, node, loader), null);
  assert.equal(runs, 1);
  assert.deepEqual(errors, []);
  assert.equal(run(msg, node, { require: () => ({ ok: false, error: 'unavailable' }) }), null);
  assert.equal(errors.length, 1);
  assert.equal(errors[0].source, msg);
  assert.match(errors[0].message, /retention unavailable/);
});

test('paired flow guards and recipe polling pass with the retention adapter installed', t => {
  function check(script, ...args) {
    const env = { ...process.env };
    delete env.NODE_TEST_CONTEXT;
    const result = execFileSync(process.execPath, [script, ...args], { cwd: root, encoding: 'utf8', env });
    t.diagnostic(result.trim().split('\n').at(-1));
  }
  check('scripts/verify-flows-size-ratchet.js');
  check('scripts/verify-no-stray-ddl.js');
  check('scripts/verify-flows-fn-parse.js');
  check('scripts/verify-no-new-silent-catch.js');
  check('scripts/test-flows-wiring.js');
  check('--test-name-pattern=recipe poller', 'scripts/test-sdi12-recipe-flow.js');
});
