#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { cases, ONCE_GRACE_CASES, DAILY_WRITE_CASES, SCHEDULER_CASES, ONCE_FOLLOWING_CASE } = require('./scenarios');
const { onceSwapControls } = require('./controls');

const crossValve = [
  'two-valves-cancel-first', 'two-valves-open-first',
  'two-valves-close-cancel-first', 'two-valves-close-open-first', 'two-valves-once-cancel',
];
const blocked = 'two-valves-blocking-control';
const parentC = "79e1aefc1a00324de93bdd88ee78734fcf1f1f54";
const abort = 'snapshot-abort';
const profiles = {
  full: Object.keys(cases),
  a8: [abort, ...crossValve, blocked],
  'parent-c': [abort, ...ONCE_GRACE_CASES, ONCE_FOLLOWING_CASE, ...DAILY_WRITE_CASES],
  'global-control': [abort, ...crossValve],
};
const crossFailures = ['B completed within 1000 ms before releasing A', 'B settled its own requested effect during the hold'];

const expectedControls = {
  'timer-cancel': ['snapshot-after-radio-arrival'],
  'ack-history': [
    'history-commutes-with-valve-effect',
    'history-does-not-reorder-device-writes',
    'history-before-writer-release',
    'mutant-history-may-cross-release-fence',
    'receipt-after-http-202',
    'attempt-receipt-zero-uptime',
    'audit-order-after-durable-acceptance',
    'audit-missing-pre-reply-witness',
    'audit-wrong-receipt-owner',
    'audit-target-not-visible-at-reply',
    'audit-target-committed-late',
    'snapshot-after-radio-arrival',
  ],
  'uplink-behind-held-a': [
    'uplink-observation-host-uptime-varies',
    'uplink-observation-zero-uptime',
    'uplink-observation-before-attempt',
    'uplink-observation-wrong-proof-clock',
  ],
  'restart-open-young': ['restart-substituted-queue-receipt'],
  'restart-open-old': ['restart-missing-unknown'],
  'scheduler-tie': [
    'tie-missing-next-due',
    'tie-wrong-calendar-rearm',
    'tie-wrong-next-valve-run',
    'tie-changed-irrigation-decision',
    'tie-changed-frame-confirmation',
  ],
};

class Incomplete extends Error {}

function requireEvidence(value, label) {
  if (!value) throw new Incomplete(label);
}

function requireScenarioEvidence(name, scenario) {
  for (const side of ['node-red', 'go']) {
    const repeats = scenario.repeat?.[side];
    requireEvidence(Array.isArray(repeats) && repeats.length === 2 &&
      repeats.every((entry, index) => entry?.pass === index + 2 && Array.isArray(entry.comparison?.differences)),
    name + '/' + side + ' missing repeat comparisons for passes 2 and 3');
  }
  requireEvidence(Array.isArray(scenario.controls), name + ' missing trace controls');
  const names = new Set(scenario.controls.map(control => control?.name));
  const missing = (expectedControls[name] ?? []).filter(control => !names.has(control));
  requireEvidence(missing.length === 0, name + ' missing trace controls: ' + missing.join(', '));
}

function proof(file, profile, expectedHead, expectedCandidate = expectedHead) {
  requireEvidence(Object.hasOwn(profiles, profile), 'expected one of ' + Object.keys(profiles).join(', '));
  const load = name => JSON.parse(fs.readFileSync(name, 'utf8'));
  const receipt = load(file);
  requireEvidence(receipt.g2 === 'open' && receipt.repetitions === 3 && receipt.head === expectedHead &&
    receipt.exitCode !== 2 && !receipt.error, 'receipt is incomplete or source commit differs');
  requireEvidence(receipt.scenarios && typeof receipt.scenarios === 'object' && !Array.isArray(receipt.scenarios),
    'receipt missing scenarios');

  const candidateRef = profile === 'parent-c' ? parentC : profile === 'a8' ? expectedCandidate : expectedHead;
  requireEvidence(receipt.candidateRef === candidateRef &&
    receipt.candidateControl === (profile === 'global-control' ? 'shared-writer' : 'none'), 'candidate pin or control differs');
  const summary = { profile, head: receipt.head, candidateRef: receipt.candidateRef, binarySha256: receipt.binarySha256, strictExit: receipt.exitCode,
    runs: 0, pairs: 0, traceControls: 0, crossValve: [], onceGrace: [], dailyWrites: [] };
  for (const name of profiles[profile]) {
    const test = receipt.scenarios[name];
    requireEvidence(test?.runs?.length === 6 && test.pair?.length === 3 && test.exitCode !== 2 && !test.controlError,
      'missing complete paired runs for ' + name);
    requireScenarioEvidence(name, test);
    if (profile === 'a8' || profile === 'global-control') {
      requireEvidence(test.pair.every((pair, index) =>
        pair?.pass === index + 1 && Array.isArray(pair.comparison?.differences)), name + ' missing paired comparisons');
    }
    if (profile === 'full' && name === ONCE_GRACE_CASES[0]) {
      requireEvidence(onceSwapControls.every(control => test.controls.some(item => item.name === control)),
        name + ' missing expired ONCE observation swap controls');
    }
    assert(test.controls.every(control => control?.pass === true), name + ' mutation failed');
    summary.traceControls += test.controls.length;
    summary.runs += test.runs.length;
    summary.pairs += test.pair.length;

    for (const side of ['node-red', 'go']) {
      assert.deepEqual(test.runs.filter(run => run.side === side).map(run => run.pass), [1, 2, 3], name + ' repetitions');
    }
    for (const run of test.runs) {
      const location = name + '/' + run.side + '/' + run.pass;
      requireEvidence(!run.error && !run.cleanupError && run.file, location + ' incomplete');
      const raw = load(path.resolve(path.dirname(file), run.file));
      requireEvidence(!raw.error && !raw.cleanupError && raw.scenario === name && raw.side === run.side &&
        raw.pass === run.pass && raw.events?.length > 0, location + ' missing raw trace');
      assert.deepEqual(run.assertions, raw.assertions, location);
      assert.deepEqual(run.findings, raw.findings, location);
      const failures = run.assertions.filter(check => !check.pass).map(check => check.label);
      const go = run.side === 'go';
      const cross = crossValve.includes(name);
      const grace = ONCE_GRACE_CASES.includes(name);
      const daily = DAILY_WRITE_CASES.includes(name);
      if (cross && go && profile === 'global-control') assert.deepEqual(failures, crossFailures, location);
      else if (go && profile === 'parent-c' && grace && name === ONCE_GRACE_CASES[0]) {
        assert.deepEqual(failures, ['ONCE respects the grace boundary under writer ownership'], location);
      } else if (go && profile === 'parent-c' && name === ONCE_FOLLOWING_CASE) {
        assert.deepEqual(failures, ['following ONCE resampled grace after the preceding enqueue'], location);
      } else if (go && profile === 'parent-c' && daily) {
        assert.deepEqual(failures, ['daily schedule mutation waited for the zone writer'], location);
      } else assert.deepEqual(failures, [], location);
      if (name === abort) {
        const fault = run.findings.snapshotRollback;
        requireEvidence(fault, location + ' missing rollback observation');
        assert(fault.expectations === 0 && fault.journalWrites === 0 && fault.radioArrivals === 0 && fault.status >= 400, location);
      }
      if (name === 'uplink-behind-held-a') {
        const f = run.findings.uplinkProgress;
        requireEvidence(f && Number.isFinite(f.latencyMs), location + ' missing B report observation');
        assert(f.heldMs < f.sentMs && f.sentMs <= f.reportedMs && (f.reportedMs < f.releaseMs) === f.during.observed, location);
        assert(f.during.observed && f.during.state === 'CLOSED' && f.during.history === 1 &&
          f.boundMs === 1000 && f.latencyMs === f.reportedMs - f.sentMs && f.latencyMs <= f.boundMs,
        location + ' B CLOSED report and history missed the held-A deadline');
        summary.uplinks ??= [];
        summary.uplinks.push({ side: run.side, pass: run.pass, observedBeforeRelease: f.during.observed, latencyMs: f.latencyMs });
      }
      if (cross || name === blocked) {
        const p = run.findings.secondValveProgress;
        const admission = run.findings.sameValveAdmission;
        requireEvidence(p && admission, location + ' missing writer or timing observation');
        const timely = name !== blocked && !(go && profile === 'global-control');
        assert.equal(p.bResponded, timely, location);
        assert.equal(p.correctB, timely, location);
        assert(p.heldMs < p.sentMs && p.sentMs <= p.arrivedMs && p.arrivedMs <= p.writerObservedMs &&
          p.writerObservedMs < p.releaseMs && p.arrivalToReplyMs >= 0, location);
        assert.equal(p.bStatus, p.operation === 'cancel' ? 200 : 202, location);
        assert.equal(p.bReported, 'OPEN', location);
        assert.deepEqual(p.aQueue, [p.heldReceipt], location);
        assert.deepEqual(admission.admitted, admission.requested, location);
        if (profile === 'a8') {
          const expectClose = name === blocked || name.includes('-close-');
          const openFirst = name.endsWith('open-first');
          assert.equal(p.operation, expectClose ? 'close' : 'cancel', location);
          assert.equal(p.once, name === 'two-valves-once-cancel', location);
          assert.equal(p.blockB, name === blocked, location);
          assert.deepEqual(admission.requested, openFirst ? ['second-open-a', 'cancel-a'] : ['cancel-a', 'second-open-a'], location);
          assert.deepEqual(admission.beforeRelease, { entered: [], replied: [] }, location);
        }
        if (timely) assert(p.receivedMs < p.releaseMs && p.elapsedMs <= p.boundMs && p.boundMs === 1000, location);
        else if (name === blocked) {
          const gate = p.blockingGate;
          requireEvidence(gate, location + ' missing blocking hold');
          assert(gate.heldMs < p.releaseMs && p.releaseMs < gate.releaseMs && gate.releaseMs < p.receivedMs, location);
        } else assert(p.receivedMs > p.releaseMs, location);
        if (go && cross) summary.crossValve.push({ name, pass: run.pass, operation: p.operation, timely, elapsedMs: p.elapsedMs });
      }
      if (grace) {
        const f = run.findings.onceGrace;
        requireEvidence(f, location + ' missing ONCE timing and settlement');
        assert.equal(f.queued.wallMs + (f.crossed ? 6000 : 4000), f.entered.wallMs, location);
        assert.equal(f.entered.wallMs, f.releaseAt, location);
        assert.equal(f.releaseAgeMs, f.boundaryMs + (f.crossed ? 1000 : -1000), location);
        if (go) assert.equal(f.missed, f.crossed && profile !== 'parent-c', location);
        assert.equal(f.opens.length, f.missed ? 0 : 1, location);
        assert.equal(f.fired, !f.missed, location);
        summary.onceGrace.push({ name, side: run.side, pass: run.pass, missed: f.missed, opens: f.opens.length });
      }
      if (name === ONCE_FOLLOWING_CASE) {
        const f = run.findings.followingOnceGrace;
        requireEvidence(f, location + ' missing consecutive ONCE settlement');
        assert.equal(f.before - Date.parse(f.fireAt), f.boundaryMs - 5000, location);
        assert.equal(f.releaseAt - Date.parse(f.fireAt), f.boundaryMs + 1000, location);
        if (go) assert.equal(f.missed, profile !== 'parent-c', location);
        assert.equal(f.frames.length, f.missed ? 1 : 2, location);
        assert.equal(f.fired, !f.missed, location);
        summary.onceGrace.push({ name, side: run.side, pass: run.pass, missed: f.missed, opens: f.frames.length - 1 });
      }
      if (daily) {
        const f = run.findings.dailyWriter;
        requireEvidence(f, location + ' missing daily writer observation');
        assert.equal(f.respondedWhileHeld, go && profile === 'parent-c', location);
        assert.equal(f.receivedMs < f.releaseMs, f.respondedWhileHeld, location);
        assert.equal(f.status, 200, location);
        assert.equal(f.unrelated.status, 202, location);
        assert(f.unrelated.receivedMs < f.releaseMs && f.unrelated.receivedMs - f.unrelated.sentMs <= 1000 &&
          f.unrelated.frame.port === 1, location);
        summary.dailyWrites.push({ name, side: run.side, pass: run.pass, respondedWhileHeld: f.respondedWhileHeld });
      }
    }
  }

  if (profile === 'full' || profile === 'a8') {
    const { scenarios } = receipt;
    for (const name of profiles[profile]) {
      // Scheduler repeats use the outcome rule below. All other cases are strict.
      if (SCHEDULER_CASES.includes(name)) continue;
      for (const side of ['node-red', 'go']) {
        assert(scenarios[name].repeat[side].every(item => item.comparison.differences.length === 0),
          name + '/' + side + ' retained a strict self-repeat difference');
      }
    }
  }
  if (profile === 'full') {
    const { scenarios } = receipt;
    const ack = scenarios['ack-history'];
    assert.equal(ack.exitCode, 0);
    for (const pair of ack.pair) {
      assert.equal(pair.comparison.differences.length, 0);
      assert.equal(pair.auditOrder.comparison.differences.length, 2);
      assert(pair.auditOrder.visibleBeforeReply.every(p => p && p.receipt < p.target && p.target < p.reply));
      for (const side of ['expected', 'actual']) assert(pair.comparison.exemptions[side].some(e =>
        e.rule === 'history-202-audit-after-visible-acceptance-and-open-target'));
    }
    assert.equal(scenarios['audit-hold'].exitCode, 0);
    for (const run of scenarios['audit-hold'].runs) {
      const { before, after } = run.findings.auditChronology;
      assert.equal(before.replyReceived, run.side === 'node-red');
      assert.equal(before.audits, 0);
      assert.equal(before.target, 'OPEN');
      assert.equal(after.audits, 1);
    }
    for (const name of SCHEDULER_CASES) {
      const scenario = scenarios[name];
      for (const item of [...scenario.pair, ...Object.values(scenario.repeat).flat()]) {
        requireEvidence(item.schedulerOutcome, name + ' missing scheduler outcome');
        assert.equal(item.schedulerOutcome.verdict, 'equivalent', name);
        assert.equal(item.schedulerOutcome.exemption.rule, 'same-valve-0600-clock-and-daily-open-outcome', name);
      }
      const forced = name === 'scheduler-tie-open-first' ? [2, 12] : name === 'scheduler-tie-clock-first' ? [12, 2] : null;
      if (forced) assert(scenario.runs.every(run => run.findings.schedulerTie.ports.join(',') === forced.join(',')), name);
    }
    requireEvidence(receipt.schedulerAcrossOrders?.length === 17, 'missing comparisons across both forced orders');
    assert(receipt.schedulerAcrossOrders.every(item => item.outcome.verdict === 'equivalent'));
  }
  const verdict = profile === 'full' || profile === 'a8' ? 'qualified' : 'confirmed-red';
  return { ...summary, verdict, g2: 'open' };
}

if (require.main === module) {
  const [file, profile, expectedHead, expectedCandidate] = process.argv.slice(2);
  try {
    requireEvidence(file && profile && expectedHead, 'usage: node verdict.js RECEIPT PROFILE EXPECTED_HARNESS_HEAD [EXPECTED_CANDIDATE]');
    console.log(JSON.stringify(proof(file, profile, expectedHead, expectedCandidate), null, 2));
  } catch (error) {
    const red = error instanceof assert.AssertionError;
    console.error((red ? 'red' : 'incomplete') + ' ' + error.message);
    process.exitCode = red ? 1 : 2;
  }
}

module.exports = { proof, requireScenarioEvidence };
