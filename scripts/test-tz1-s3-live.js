#!/usr/bin/env node
'use strict';
// F-TZ-1 r6 S3: T2, T3, T3b and T7 on the shipped inject in a real runtime.
// Each case runs in its own process; see scripts/lib/tz1-s3-live.js.
//
//   OSI_X1_NODE_RED=<node-red package> node scripts/test-tz1-s3-live.js [case]
//
// OSI_TZ1_ONLY filters cases; OSI_X1_PROFILE picks the profile. Exit 1 on a
// failed assertion, 2 on rig trouble.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const { boot, ID, shareDir, shippedFlows } = require('./lib/tz1-s3-live');

const PROFILES = ['full_raspberrypi_bcm27xx_bcm2712', 'full_raspberrypi_bcm27xx_bcm2709'];
const MARKER = { p: 'dailyTick', v: { job: 'scheduler' }, vt: 'marker' };
const ARMED = 'F-TZ-1: armed, next check ';
const at = (s) => `2026-${s}:00.000Z`;
const rename = (name) => (flow) => flow.map((n) => (n.id === ID.inject ? { ...n, name } : n));

// Task state and poll count, read when the inject's close() returns.
function watchClose(live) {
  const node = live.inject();
  const task = live.running()[0];
  const close = node.close;
  const seen = {};
  node.close = function (removed) {
    const result = close.call(this, removed);
    Object.assign(seen, { isRunning: task.isRunning, nextRun: task.nextRun, polls: live.clock.intervals() });
    return result;
  };
  return seen;
}
const STOPPED = { isRunning: false, nextRun: undefined, polls: 0 };

function assertArmedOnce(live, next = at('07-01T06:00')) {
  assert.deepEqual(live.armedLines(), [ARMED + next], 'one armed line, naming the next check');
  assert.equal(live.running().length, 1, 'one running task');
  assert.equal(live.clock.intervals(), 1, 'one poll');
}

const decisions = (live) => live.state.decisions.map((d) => [d.at, d.zone, d.flag]).sort((a, b) => a[0].localeCompare(b[0]) || a[1] - b[1]);
const each = (when, flag, zones) => zones.map((id) => [when, id, flag]);
const outcome = (zones, action, reason) => zones.map((zone) => ({ zone, action, ...(reason ? { reason } : {}) }));
const events = (live) => live.events().map((e) => (e.action === 'SKIP' ? e : { zone: e.zone, action: e.action }));

const MORNING = { now: '2026-07-01T05:00:00Z' };

// [options, body]
const cases = {
  T2_START_ARMS_AND_FIRE_EVALUATES_ONCE: [MORNING, async (live) => {
    assert.equal(live.state.markers.length, 1, 'the inject emitted its start-up message');
    assert.equal(live.state.markers[0].dailyTick, live.inject().props[1].v, 'the message carries the instance marker');
    assert.deepEqual(live.state.evaluations, [], 'start-up must not evaluate');
    assert.deepEqual([live.state.commands.length, live.events().length], [0, 0]);
    assertArmedOnce(live);
    live.inject().receive(); // a second marker from the same owner
    await live.settle();
    assertArmedOnce(live);
    await live.check(at('07-01T06:00'));
    assert.deepEqual(live.state.evaluations, [at('07-01T06:00')], 'the scheduled fire evaluates once');
    assert.deepEqual(decisions(live), each(at('07-01T06:00'), false, [1]));
    assert.equal(live.state.commands.length, 1);
    // "Manual test" is unmarked: main's path, so the same UTC date suppresses it.
    live.manual().receive();
    await live.settle();
    assert.equal(live.state.evaluations.length, 2);
    assert.deepEqual(events(live), [...outcome([1], 'IRRIGATE'), ...outcome([1], 'SKIP', 'clock_jump_backward_suppressed')]);
    assert.equal(live.state.commands.length, 1);
    assertArmedOnce(live);
    assert.deepEqual(live.state.errors, []);
  }],

  T2_STRINGIFIED_SHIPPED_PROP_NEVER_ARMS: [{
    ...MORNING,
    flow: (flow) => flow.map((n) => (n.id !== ID.inject ? n : {
      ...n, props: n.props.map((p) => (p.p === 'dailyTick' ? { ...p, v: JSON.stringify(p.v) } : p)),
    })),
  }, async (live) => {
    await live.check(at('07-01T06:00'));
    assert.equal(live.counts.starts, 0, 'zero arms');
    assert.deepEqual([live.armedLines(), live.state.evaluations, live.state.commands], [[], [], []]);
    assert.equal(live.state.errors.length, 1);
    assert.match(live.state.errors[0], /invalid dailyTick marker \(own=true type=string\)/);
  }],

  ...Object.fromEntries(['full', 'nodes'].map((type) => [`T3_REDEPLOY_${type.toUpperCase()}_LEAVES_ONE_TASK`, [MORNING, async (live) => {
    assertArmedOnce(live);
    const old = live.inject();
    const closed = watchClose(live);
    await live.redeploy(type, rename('changed ' + type));
    assert.deepEqual(closed, STOPPED, 'state when close() returned');
    await live.clock.advance(200);
    assert.notEqual(live.inject(), old, 'the instance was replaced');
    assert.deepEqual(live.armedLines(), [ARMED + at('07-01T06:00'), ARMED + at('07-01T06:00')], 'one line per arm');
    assert.equal(live.running().length, 1);
    assert.equal(live.clock.intervals(), 1);
    assert.deepEqual(live.state.evaluations, []);
    await live.check(at('07-01T06:00'));
    assert.deepEqual(live.state.evaluations, [at('07-01T06:00')]);
    assert.deepEqual(live.state.errors, []);
  }]])),

  T3_MODIFIED_REDEPLOY_OF_THE_RECEIVER_KEEPS_THE_TASK: [MORNING, async (live) => {
    const owner = live.inject();
    const task = live.running()[0];
    const receiver = live.receiver();
    await live.redeploy('nodes', (flow) => flow.map((n) => (n.id === ID.zonesQuery ? { ...n, name: 'changed' } : n)));
    await live.clock.advance(200);
    assert.notEqual(live.receiver(), receiver, 'the receiver was replaced');
    assert.equal(live.inject(), owner);
    assert.equal(live.running()[0], task);
    assertArmedOnce(live);
    await live.check(at('07-01T06:00'));
    assert.deepEqual(live.state.evaluations, [at('07-01T06:00')]);
    assert.deepEqual(live.state.errors, []);
  }],

  T3_REMOVE_ONLY_THE_INJECT_THEN_RESTORE: [MORNING, async (live) => {
    const receiver = live.receiver();
    const closed = watchClose(live);
    await live.redeploy('nodes', (flow) => flow.filter((n) => n.id !== ID.inject));
    assert.deepEqual(closed, STOPPED, 'state when close() returned');
    assert.equal(live.receiver(), receiver, 'the receiver was not restarted');
    await live.check(at('07-01T06:00'));
    assert.deepEqual(live.state.evaluations, [], 'no check without the inject');
    await live.redeploy('nodes');
    await live.clock.advance(200);
    await live.check(at('07-02T06:00'));
    assert.deepEqual(live.state.evaluations, ['2026-07-01T06:30:05.100Z', at('07-02T06:00')], 'made up 30 minutes after the start');
  }],

  T3_FLOW_STOP_TEARS_DOWN_AND_START_ARMS_AGAIN: [MORNING, async (live) => {
    const closed = watchClose(live);
    await live.flows.stopFlows();
    await live.settle();
    assert.deepEqual(closed, STOPPED, 'state when close() returned');
    await live.flows.startFlows();
    await live.settle();
    await live.clock.advance(200);
    assert.equal(live.running().length, 1);
    assert.equal(live.armedLines().length, 2);
  }],

  T3_ARM_RELEASED_AFTER_CLOSE_STARTS_NOTHING: [{ ...MORNING, holdReads: true }, async (live) => {
    assert.equal(live.counts.starts, 0, 'the arm is suspended in its row read');
    assert.equal(live.clock.intervals(), 1);
    await live.flows.stopFlows();
    await live.settle();
    live.io.release();
    await live.settle();
    assert.equal(live.counts.starts, 0);
    assert.equal(live.clock.intervals(), 0);
    assert.deepEqual(live.armedLines(), []);
  }],

  T3B_QUEUED_STALE_MARKER_IS_IGNORED: [{ ...MORNING, hold: true }, async (live) => {
    const [stale] = live.state.held;
    assert.ok(stale, 'the first instance emitted');
    await live.redeploy('nodes', rename('replacement'));
    await live.clock.advance(200);
    assert.equal(live.state.held.length, 2, 'the replacement emitted');
    live.receiver().receive(stale);
    await live.settle();
    assert.equal(live.counts.starts, 0, 'a marker of the closed instance does not arm');
    assert.deepEqual(live.armedLines(), []);
    assert.equal(live.state.errors.length, 1);
    assert.match(live.state.errors[0], /inject not found by marker identity/);
    live.receiver().receive(live.state.held[1]);
    await live.settle();
    assert.equal(live.counts.starts, 1);
    assertArmedOnce(live);
    assert.deepEqual(live.state.evaluations, []);
  }],

  // Kampala -> Zurich (A 03:00Z, B 04:00Z), with UTC saved between A and B, so
  // B's run adopts again and C is the next zone change. D is an ordinary day.
  T7_FLAG_REACHES_DECIDE_ON_EVERY_SPLIT_ZONE: [{
    now: '2026-07-01T02:00:00Z', zones: [1, 2, 3], row: 'Africa/Kampala', zone: 'Europe/Zurich',
  }, async (live) => {
    const zones = [1, 2, 3];
    await live.check(at('07-01T03:00'));
    live.setting('gateway_timezone', 'UTC');
    await live.check(at('07-01T04:00'));
    await live.check(at('07-01T06:00'));
    await live.check(at('07-02T06:00'));
    assert.deepEqual(decisions(live), [
      ...each(at('07-01T03:00'), false, zones), ...each(at('07-01T04:00'), true, zones),
      ...each(at('07-01T06:00'), true, zones), ...each(at('07-02T06:00'), false, zones),
    ]);
    assert.deepEqual(events(live), [
      ...outcome(zones, 'IRRIGATE'), ...outcome(zones, 'SKIP', 'zone_change_recent_watering'),
      ...outcome(zones, 'SKIP', 'zone_change_recent_watering'), ...outcome(zones, 'IRRIGATE'),
    ]);
    assert.equal(live.state.evaluations.length, 4);
    assert.equal(live.state.commands.length, 6);
    assert.equal(live.armedLines().length, 1);
    assert.deepEqual(live.state.errors, []);
  }],

  // No zone change: a manual watering 8 h before the check does not hold it.
  T7_ORDINARY_DAY_IS_UNFLAGGED: [{
    now: '2026-07-01T02:00:00Z', zones: [1, 2], row: 'Europe/Zurich', zone: 'Europe/Zurich',
  }, async (live) => {
    live.lastTriggered(2, '2026-06-30T20:00:00.000Z');
    await live.check(at('07-01T04:00'));
    assert.deepEqual(decisions(live), each(at('07-01T04:00'), false, [1, 2]));
    assert.deepEqual(events(live), outcome([1, 2], 'IRRIGATE'));
  }],

  // The last check in the old zone compares dates in the old zone, although the
  // new one is adopted before its queries are back. Watered at 02:00 in Honolulu,
  // checked at 06:00 there; in Tokyo that is already the next date.
  CHANGE_DAY_SAME_DATE_IN_THE_OLD_ZONE_IS_SKIPPED: [{
    now: '2026-07-01T15:00:00Z', row: 'Pacific/Honolulu', zone: 'Asia/Tokyo',
  }, async (live) => {
    live.lastTriggered(1, '2026-07-01T12:00:00.000Z');
    await live.check(at('07-01T16:00'));
    assert.deepEqual(events(live), outcome([1], 'SKIP', 'clock_jump_backward_suppressed'));
    assert.equal(live.state.commands.length, 0);
    assert.deepEqual(live.state.errors, []);
  }],

  // Watered at 16:00 in Tokyo, checked at 06:00 the next day there; in New York
  // both are the same date.
  CHANGE_DAY_NEXT_DATE_IN_THE_OLD_ZONE_WATERS: [{
    now: '2026-07-01T20:00:00Z', row: 'Asia/Tokyo', zone: 'America/New_York',
  }, async (live) => {
    live.lastTriggered(1, '2026-07-01T07:00:00.000Z');
    await live.check(at('07-01T21:00'));
    assert.deepEqual(events(live), outcome([1], 'IRRIGATE'));
    assert.equal(live.state.commands.length, 1);
    assert.deepEqual(live.state.errors, []);
  }],

  // #890: a check that ran late at 06:00:15 waters. The clock is then set back to
  // 05:50 and confirmed, so 06:00 comes again with that watering in its future.
  CLOCK_SET_BACK_AFTER_WATERING_WATERS_ONCE: [MORNING, async (live) => {
    await live.clock.advanceTo(at('07-01T05:59'));
    live.reading(at('07-01T05:50'));
    live.clock.stall(75000);
    await live.clock.advance(1000);
    assert.equal(live.state.commands.length, 1);
    assert.equal(live.state.commands[0].msg.payload.data.action, 'OPEN_FOR_DURATION');
    const watered = live.triggered(1);
    assert.equal(watered, '2026-07-01T06:00:15.000Z');

    live.clock.set(at('07-01T05:50'));
    live.confirmClock();
    await live.clock.advance(60000);
    assert.deepEqual(live.armedLines(), [ARMED + at('07-01T06:00'), ARMED + at('07-01T06:00')], 'armed again for today');
    assert.equal(live.running().length, 1);
    await live.check(at('07-01T06:00'));
    assert.deepEqual(live.state.evaluations, ['2026-07-01T06:00:15.000Z', at('07-01T06:00')]);
    assert.deepEqual(events(live), [...outcome([1], 'IRRIGATE'), ...outcome([1], 'SKIP', 'clock_jump_backward_suppressed')]);
    assert.equal(live.state.commands.length, 1, 'one command in total');
    assert.equal(live.triggered(1), watered);
    assert.ok(!live.state.warnings.some((w) => /ignored a future/.test(w)));
    await live.check(at('07-02T06:00'));
    assert.equal(live.state.commands.length, 2, 'the next day is an ordinary check');
    assert.deepEqual(live.state.errors, []);
  }],

  // #890: a last watering on a later UTC date is ignored once the clock is confirmed.
  CLOCK_CONFIRMED_IGNORES_A_WATERING_ON_A_LATER_DATE: [MORNING, async (live) => {
    live.confirmClock();
    live.lastTriggered(1, '2026-07-02T03:00:00.000Z');
    await live.check(at('07-01T06:00'));
    assert.equal(live.state.commands.length, 1);
    assert.equal(live.triggered(1), at('07-01T06:00'));
    assert.equal(live.state.warnings.filter((w) => /ignored a future last watering/.test(w)).length, 1);
    await live.check(at('07-02T06:00'));
    assert.equal(live.triggered(1), at('07-02T06:00'));
    live.manual().receive();
    await live.settle();
    assert.deepEqual(events(live), [
      ...outcome([1], 'IRRIGATE'), ...outcome([1], 'IRRIGATE'), ...outcome([1], 'SKIP', 'clock_jump_backward_suppressed'),
    ]);
    assert.equal(live.state.commands.length, 2);
    assert.deepEqual(live.state.errors, []);
  }],

  CLOCK_UNCONFIRMED_STOPS_ON_A_WATERING_ON_A_LATER_DATE: [MORNING, async (live) => {
    live.lastTriggered(1, '2026-07-02T03:00:00.000Z');
    await live.check(at('07-01T06:00'));
    assert.deepEqual(events(live), outcome([1], 'SKIP', 'clock_behind_last_watering'));
    assert.equal(live.state.commands.length, 0);
    assert.equal(live.triggered(1), '2026-07-02T03:00:00.000Z');
  }],

  // ── The make-up check until 08:00 ─────────────────────────────────────────
  // The watering of one zone could not be saved at 06:00. It gets one second
  // try, and the zone that was watered gets no second watering. The three days
  // that the clock was corrected before do not make yesterday's watering count.
  MAKE_UP_AFTER_A_FAILED_SAVE: [{ now: '2026-06-28T04:00:00Z', zones: [1, 2] }, async (live) => {
    live.clock.set(at('07-01T05:00'));
    for (const id of [1, 2]) live.opened(id, at('06-30T06:00'), 1200, at('06-30T06:20'));
    live.io.failSaves = 1;
    await live.check(at('07-01T06:00'));
    assert.equal(live.state.commands.length, 1);
    assert.equal(live.state.errors.length, 1);
    assert.match(live.state.errors[0], /not watered, the watering could not be saved/);
    const failed = [1, 2].filter((id) => live.triggered(id) === null);
    assert.equal(failed.length, 1);
    await live.clock.advanceTo(at('07-01T06:25'));
    live.reading(at('07-01T06:24'));
    await live.clock.advanceTo(at('07-01T12:00'));
    const [, made, ...rest] = live.state.evaluations;
    assert.deepEqual([made > at('07-01T06:30'), made < at('07-01T06:33'), rest], [true, true, []], made);
    assert.equal(live.state.commands.length, 2);
    assert.equal(live.triggered(failed[0]), made);
    assert.equal(live.triggered(3 - failed[0]), at('07-01T06:00'));
    assert.equal(live.state.errors.length, 1);
  }],

  MAKE_UP_AFTER_A_FAILED_SAVE_TRIES_ONCE: [MORNING, async (live) => {
    live.io.failSaves = 2;
    await live.check(at('07-01T06:00'));
    live.reading(at('07-01T06:00'));
    await live.clock.advanceTo(at('07-01T12:00'));
    assert.deepEqual([live.state.evaluations.length, live.state.commands.length, live.state.errors.length], [2, 0, 2]);
    await live.check(at('07-02T06:00'));
    assert.equal(live.state.commands.length, 1, 'the next day is an ordinary check');
  }],

  // Zone 1 was watered at 06:00, zone 2 was wet and has become dry since.
  MAKE_UP_AFTER_A_RESTART_AT_0650: [{ ...MORNING, zones: [1, 2] }, async (live) => {
    live.reading(at('07-01T05:50'), 50, [1]);
    live.reading(at('07-01T05:50'), 10, [2]);
    await live.clock.advanceTo(at('07-01T06:50'));
    assert.deepEqual([live.triggered(1), live.triggered(2)], [at('07-01T06:00'), null]);
    await live.redeploy('full');
    live.reading(at('07-01T07:00'));
    await live.clock.advanceTo(at('07-01T12:00'));
    const made = live.state.evaluations[1];
    assert.deepEqual([live.state.evaluations.length, made.slice(11, 16)], [2, '07:20']);
    assert.equal(live.state.commands.length, 2);
    assert.deepEqual([live.triggered(1), live.triggered(2)], [at('07-01T06:00'), made]);
    assert.deepEqual(live.state.errors, []);
  }],
};

// [name, start, clock at the correction, corrected to, internet time, made up]
for (const [name, start, wrong, right, internet, madeUp] of [
  ['WITH_POWER_BACK_AT_0630', '06:30', null, null, true, '07:00'],
  ['WITHOUT_INTERNET', '06:30', null, null, false, '07:00'],
  ['NOT_AFTER_0800', '03:40', '05:40', '07:40', false, null],
]) {
  cases['MAKE_UP_' + name] = [{ now: `2026-07-01T${start}:00Z` }, async (live) => {
    if (internet) live.confirmClock();
    if (wrong) {
      await live.clock.advanceTo(at('07-01T' + wrong));
      live.clock.set(at('07-01T' + right));
    }
    live.reading(at('07-01T' + (madeUp || '07:59')));
    await live.clock.advanceTo(at('07-01T12:00'));
    assert.deepEqual(live.state.evaluations.map((when) => when.slice(11, 16)), madeUp ? [madeUp] : []);
    assert.equal(live.state.commands.length, madeUp ? 1 : 0);
    assert.equal(live.triggered(1), madeUp ? live.state.evaluations[0] : null);
    assert.equal(live.state.warnings.filter((w) => w.includes('waters by the saved time')).length, madeUp && !internet ? 1 : 0);
    assert.deepEqual(live.state.errors, []);
  }];
}

// Power back at 05:40 with the clock one hour behind, corrected at 06:10.
// Someone opened the valve of zone 1 at 06:05, stored as 05:05. Zone 2 had its
// last opening the day before. A restart after that must not lose it.
for (const [name, restart, madeUp] of [['', null, '06:4'], ['_BEFORE_A_RESTART', '06:15', '06:45']]) {
  cases['MAKE_UP_LEAVES_OUT_A_VALVE_OPENED_AT_0605' + name] = [{ now: '2026-07-01T04:40:00Z', zones: [1, 2] }, async (live) => {
    live.opened(2, at('06-30T08:00'), 1200, at('06-30T08:20'));
    await live.clock.advanceTo(at('07-01T05:10'));
    live.opened(1, at('07-01T05:05'));
    live.clock.set(at('07-01T06:10'));
    if (restart) {
      await live.clock.advanceTo(at('07-01T' + restart));
      await live.redeploy('full');
    }
    await live.clock.advanceTo(at('07-01T06:35'));
    live.reading(at('07-01T06:34'));
    await live.clock.advanceTo(at('07-01T12:00'));
    assert.deepEqual(live.state.evaluations.map((when) => when.slice(11, 11 + madeUp.length)), [madeUp]);
    assert.equal(live.state.commands.length, 1);
    assert.deepEqual([live.triggered(1), live.triggered(2)], [null, live.state.evaluations[0]]);
    assert.equal(live.state.warnings.filter((w) => /zone 1 not watered.*the valve was opened after 2026-06-30T09:00/.test(w)).length, 1);
    assert.deepEqual(live.state.errors, []);
  }];
}

// The shipped flows themselves: one inject changed, identically in both profiles.
function shippedShape() {
  const bytes = PROFILES.map((p) => fs.readFileSync(path.join(shareDir(p), 'flows.json')));
  assert.ok(bytes[0].equals(bytes[1]), 'profiles identical');
  const flows = shippedFlows(PROFILES[0]);
  const inject = flows.find((n) => n.id === ID.inject);
  assert.deepEqual(
    { crontab: inject.crontab, repeat: inject.repeat, once: inject.once, onceDelay: inject.onceDelay, props: inject.props, wires: inject.wires },
    { crontab: '', repeat: '', once: true, onceDelay: 0.1, props: [{ p: 'payload' }, MARKER], wires: [[ID.zonesQuery]] },
  );
  const marked = flows.filter((n) => n.type === 'inject' && (n.props || []).some((p) => p.p === 'dailyTick'));
  assert.deepEqual(marked.map((n) => n.id), [ID.inject]);
  assert.deepEqual(flows.filter((n) => n.type === 'inject' && n.crontab).map((n) => n.crontab).sort(),
    ['0 2 * * *', '0 2 * * *', '0 8 * * *', '10 2 * * *'], 'the other four injects keep their crontabs');
}

// Negative controls on the scratch flow (test-tz1-s3-controls.js).
const flowControls = {
  'strip-flag-zone-2': (flow) => flow.map((n) => (n.id !== ID.meanQuery ? n : {
    ...n, func: 'if (msg.payload && msg.payload.zone_id === 2) delete msg._zoneChangeCheck;\n' + n.func,
  })),
};

async function runCase(name) {
  const [options, body] = cases[name];
  const control = process.env.OSI_TZ1_FLOW_CONTROL;
  let live;
  try {
    live = await boot(control ? { ...options, flow: flowControls[control] } : options);
    await body(live);
    assert.deepEqual(live.clock.escaped.map(String), [], 'an error escaped into a timer callback');
    console.log(`[PASS] ${name} node-red ${live.version}`);
  } catch (error) {
    console.log(`[FAIL] ${name}: ${(error && error.code === 'ERR_ASSERTION' ? error.message : (error && error.stack) || error)}`);
    process.exitCode = error && error.code === 'ERR_ASSERTION' ? 1 : 2;
  } finally {
    if (live) await live.close();
    // The fake clock holds Node-RED's own timers, so end the process here.
    process.exit();
  }
}

function main() {
  const only = process.env.OSI_TZ1_ONLY ? new RegExp(process.env.OSI_TZ1_ONLY) : null;
  const wanted = (name) => !only || only.test(name);
  let passed = 0;
  let failed = 0;
  let status = 0;
  if (wanted('S3_SHIPPED_INJECT_SHAPE')) {
    try { shippedShape(); console.log('[PASS] S3_SHIPPED_INJECT_SHAPE'); passed++; }
    catch (error) { console.log('[FAIL] S3_SHIPPED_INJECT_SHAPE: ' + error.message); failed++; status = 1; }
  }
  for (const name of Object.keys(cases).filter(wanted)) {
    const run = spawnSync(process.execPath, [__filename, name], { env: process.env, encoding: 'utf8', timeout: 180000 });
    process.stdout.write(run.stdout || '');
    process.stderr.write(run.stderr || '');
    if (run.status === 0 && /^\[PASS\]/m.test(run.stdout)) passed++;
    else { failed++; status = Math.max(status, run.status === 1 ? 1 : 2); if (run.status !== 1) console.log(`[FAIL] ${name}: exit ${run.status} ${run.signal || ''}`); }
  }
  console.log(`${path.basename(__filename)} ${process.env.OSI_X1_PROFILE || PROFILES[0]}: ${passed} passed, ${failed} failed`);
  process.exitCode = status || (passed ? 0 : 2);
}

if (process.argv[2]) runCase(process.argv[2]);
else main();
