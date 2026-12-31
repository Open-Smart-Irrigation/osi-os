#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S1: ownership of the daily task. T2 gates, T3, T3b, T3c, T10a.
// Real Node-RED and shipped scheduler nodes; see scripts/lib/tz1-s1-rig.js.
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s1-ownership.js

const assert = require('node:assert/strict');
const { run, INJECT_ID } = require('./lib/tz1-s1-rig');

const BEFORE = '2026-07-01T05:00:00Z';
const PAST_0600 = '2026-07-01T06:00:05Z';

run(__filename, { once: true }, (test) => {
  // Count what survives a close: task state and poll, read when close() returns.
  function watchClose(rig, patch) {
    const node = rig.inject();
    const task = rig.task();
    const seen = {};
    const close = node.close;
    patch(node, 'close', function (removed) {
      const result = close.call(this, removed);
      Object.assign(seen, { isRunning: task.isRunning, nextRun: task.nextRun, polls: rig.clock.intervals() });
      return result;
    });
    return seen;
  }
  const stopped = { isRunning: false, nextRun: undefined, polls: 0 };

  async function armed(rig) {
    rig.clock.set(BEFORE);
    await rig.arm();
    assert.equal(rig.armedLines().length, 1, 'one armed line per arm');
    assert.equal(rig.running(), 1, 'one running task');
  }

  // A same-ID replacement that the registry hands out although no close ran.
  function swapRegistry(rig, patch) {
    const real = rig.inject();
    const replacement = Object.create(real);
    replacement.props = [{ p: 'payload' }, { p: 'dailyTick', v: { job: 'scheduler' }, vt: 'marker' }];
    const getNode = rig.RED.nodes.getNode;
    patch(rig.RED.nodes, 'getNode', (id) => (id === INJECT_ID ? replacement : getNode.call(rig.RED.nodes, id)));
    return replacement;
  }

  test('T2_START_UP_ARMS_WITHOUT_EVALUATING', async (rig) => {
    rig.clock.set(BEFORE);
    // Start a fresh inject with the task observer already attached.
    await rig.redeploy('full');
    await rig.clock.advance(200);
    assert.equal(rig.counts.starts, 1);
    assert.equal(rig.armedLines().length, 1);
    assert.equal(rig.nextRun(), '2026-07-01T06:00:00.000Z');
    assert.ok(rig.armedLines()[0].endsWith(rig.nextRun()), 'armed line names the next check');
    assert.deepEqual(rig.times(), [], 'start-up must not evaluate');
    await rig.arm(); // a second marker from the same owner does nothing
    assert.equal(rig.armedLines().length, 1);
    assert.equal(rig.running(), 1);
    await rig.clock.advanceTo(PAST_0600);
    assert.deepEqual(rig.times(), ['2026-07-01T06:00:00.000Z']);
  });

  test('T2_STRINGIFIED_MARKER_NEVER_ARMS', async (rig) => {
    rig.clock.set(BEFORE);
    await rig.redeploy('full', (flow) => flow.map((n) => (n.id !== INJECT_ID ? n : {
      ...n, props: [{ p: 'payload' }, { p: 'dailyTick', v: '{"job":"scheduler"}', vt: 'str' }],
    })));
    await rig.clock.advance(200);
    await rig.clock.advanceTo(PAST_0600);
    assert.equal(rig.counts.starts, 0, 'no arm');
    assert.equal(rig.armedLines().length, 0);
    assert.deepEqual(rig.times(), []);
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /invalid dailyTick marker \(own=true type=string\)/);
  });

  for (const type of ['full', 'nodes']) {
    test(`T3_REDEPLOY_${type.toUpperCase()}_LEAVES_ONE_TASK`, async (rig, patch) => {
      await armed(rig);
      const closed = watchClose(rig, patch);
      // The modified-nodes case changes the inject, so the instance is replaced.
      await rig.redeploy(type, (flow) => flow.map((n) => (n.id === INJECT_ID ? { ...n, name: 'changed ' + type } : n)));
      assert.deepEqual(closed, stopped, 'state when close() returned');
      await rig.clock.advance(200);
      assert.equal(rig.running(), 1);
      assert.equal(rig.clock.intervals(), 1);
      await rig.clock.advanceTo(PAST_0600);
      assert.equal(rig.times().length, 1);
    });
  }

  test('T3_REMOVE_ONLY_THE_INJECT_THEN_RESTORE', async (rig, patch) => {
    await armed(rig);
    const receiver = rig.evaluator();
    const closed = watchClose(rig, patch);
    await rig.redeploy('nodes', (flow) => flow.filter((n) => n.id !== INJECT_ID));
    assert.deepEqual(closed, stopped, 'state when close() returned');
    assert.equal(rig.evaluator(), receiver, 'the receiver was not restarted');
    await rig.clock.advanceTo(PAST_0600);
    assert.deepEqual(rig.times(), [], 'no check without the inject');
    await rig.redeploy('nodes');
    await rig.clock.advance(200);
    await rig.clock.advanceTo('2026-07-02T06:00:05Z');
    assert.deepEqual(rig.times(), ['2026-07-02T06:00:00.000Z']);
    assert.deepEqual(rig.madeUp(), ['2026-07-01T06:30:05.100Z']);
  });

  test('T3_FLOW_STOP_AND_CRONJOB_STOP_TEAR_DOWN', async (rig, patch) => {
    await armed(rig);
    const closed = watchClose(rig, patch);
    await rig.flows.stopFlows();
    await rig.clock.drain(30);
    assert.deepEqual(closed, stopped, 'state when close() returned');
    await rig.flows.startFlows();
    await rig.clock.drain(30);
    await rig.clock.advance(200);
    assert.equal(rig.running(), 1);
    const task = rig.task();
    rig.inject().cronjob.stop();
    assert.equal(task.isRunning, false);
    assert.equal(task.nextRun, undefined);
    assert.equal(rig.clock.intervals(), 0);
  });

  test('T3_ARM_RELEASED_AFTER_CLOSE_STARTS_NOTHING', async (rig) => {
    let release;
    rig.db.onRead = () => new Promise((resolve) => { release = resolve; });
    rig.clock.set(BEFORE);
    await rig.arm();
    assert.equal(typeof release, 'function', 'the arm is suspended in its first read');
    await rig.redeploy('nodes', (flow) => flow.filter((n) => n.id !== INJECT_ID));
    rig.db.onRead = null;
    release();
    await rig.clock.advanceTo(PAST_0600);
    assert.equal(rig.counts.starts, 0);
    assert.equal(rig.armedLines().length, 0);
    assert.deepEqual(rig.times(), []);
    assert.equal(rig.clock.intervals(), 0);
  });

  test('T3B_QUEUED_STALE_MARKER_NEVER_ARMS_THE_REPLACEMENT', async (rig, patch) => {
    rig.clock.set(BEFORE);
    const old = rig.inject();
    const receiver = rig.evaluator();
    const held = [];
    const undo = patch(receiver, 'receive', (msg) => held.push(msg));
    old.receive();
    await rig.clock.drain(30);
    assert.equal(held.length, 1, 'the old instance emitted');
    await rig.redeploy('nodes', (flow) => flow.map((n) => (n.id === INJECT_ID ? { ...n, name: 'replacement' } : n)));
    assert.notEqual(rig.inject(), old);
    assert.equal(rig.evaluator(), receiver, 'the receiver was not restarted');
    await rig.clock.advance(200);
    assert.equal(held.length, 2, 'the replacement marker is held too');
    undo();
    receiver.receive(held[0]);
    await rig.clock.drain(30);
    assert.equal(rig.counts.starts, 0, 'the stale marker starts nothing');
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /inject not found by marker identity/);
    receiver.receive(held[1]);
    await rig.clock.drain(30);
    assert.equal(rig.counts.starts, 1);
    assert.equal(rig.armedLines().length, 1);
  });

  test('T3C_REGISTRY_SWAP_WHILE_A_RETRY_IS_PENDING', async (rig, patch) => {
    const restore = patch(rig.cronos, 'CronosTask', undefined);
    rig.clock.set(BEFORE);
    await rig.arm();
    assert.equal(rig.counts.starts, 0, 'the arm failed');
    assert.equal(rig.clock.intervals(), 1, 'a retry is pending');
    restore();
    const replacement = swapRegistry(rig, patch);
    await rig.clock.advance(61000);
    assert.equal(rig.counts.starts, 0, 'the old owner must not arm');
    assert.equal(rig.clock.intervals(), 0, 'its poll is cleared');
    replacement.receive();
    await rig.clock.drain(30);
    assert.equal(rig.counts.starts, 1);
    assert.equal(rig.running(), 1);
    replacement.cronjob.stop();
  });

  test('T3C_REGISTRY_SWAP_WHILE_THE_TASK_RUNS', async (rig, patch) => {
    await armed(rig);
    const task = rig.task();
    swapRegistry(rig, patch);
    // Emit the task's run event directly, before any poll tick could be the
    // one that cancels.
    task._runTask();
    await rig.clock.drain(30);
    assert.deepEqual(rig.times(), [], 'the fire emits nothing');
    assert.equal(task.isRunning, false, 'and cancels');
    assert.equal(rig.clock.intervals(), 0);
  });

  test('T10A_FAILED_LOOKUP_STARTS_NOTHING_AND_DOES_NOT_POLL', async (rig, patch) => {
    const undo = patch(rig.RED.nodes, 'eachNode', () => {});
    rig.clock.set(BEFORE);
    await rig.arm();
    undo();
    assert.equal(rig.state.errors.length, 1);
    assert.match(rig.state.errors[0], /inject not found by marker identity/);
    assert.equal(rig.clock.intervals(), 0, 'no poll');
    await rig.clock.advance(5 * 60000);
    assert.equal(rig.counts.starts, 0);
    const old = rig.inject();
    await rig.redeploy('nodes', (flow) => flow.map((n) => (n.id === INJECT_ID ? { ...n, name: 'same id' } : n)));
    assert.notEqual(rig.inject(), old);
    assert.equal(rig.counts.starts, 0, 'replacement marker not yet emitted');
    await rig.clock.advance(200);
    assert.equal(rig.counts.starts, 1);
    assert.equal(rig.armedLines().length, 1);
    assert.deepEqual(rig.times(), []);
    assert.equal(rig.state.errors.length, 1);
  });
});
