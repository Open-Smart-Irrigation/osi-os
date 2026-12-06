'use strict';

const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { test } = require('node:test');
const { proof, requireScenarioEvidence } = require('./verdict');

function repeats() {
  return [2, 3].map(pass => ({ pass, comparison: { differences: [] } }));
}

test('scenario receipt needs both self-repeat passes on each backend', () => {
  const name = 'pre-reservation';
  const receipt = { repeat: { 'node-red': repeats(), go: repeats() }, controls: [] };
  assert.doesNotThrow(() => requireScenarioEvidence(name, receipt));
  receipt.repeat['node-red'] = [];
  assert.throws(() => requireScenarioEvidence(name, receipt), /pre-reservation\/node-red missing repeat comparisons/);
  receipt.repeat['node-red'] = repeats();
  receipt.repeat.go[1].pass = 2;
  assert.throws(() => requireScenarioEvidence(name, receipt), /pre-reservation\/go missing repeat comparisons/);
});

test('scenario receipt needs the named controls even when other controls pass', () => {
  const name = 'scheduler-tie';
  const controls = [
    'tie-missing-next-due', 'tie-wrong-calendar-rearm', 'tie-wrong-next-valve-run',
    'tie-changed-irrigation-decision', 'tie-changed-frame-confirmation',
  ].map(control => ({ name: control, pass: true }));
  const receipt = { repeat: { 'node-red': repeats(), go: repeats() }, controls };
  assert.doesNotThrow(() => requireScenarioEvidence(name, receipt));
  receipt.controls = [
    ...controls.slice(2),
    { name: 'history-commutes-with-valve-effect', pass: true },
    controls[4],
  ];
  assert.throws(() => requireScenarioEvidence(name, receipt),
    /scheduler-tie missing trace controls: tie-missing-next-due, tie-wrong-calendar-rearm/);
});

test('the whole checker rejects missing scenario evidence and invalid control results', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-event-trace-verdict-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'receipt.json');
  const head = '1'.repeat(40);
  const name = 'snapshot-abort';
  const scenario = {
    runs: [],
    pair: [1, 2, 3].map(pass => ({ pass, comparison: { differences: [] } })),
    repeat: { 'node-red': repeats(), go: repeats() },
    controls: [],
    exitCode: 0,
  };
  for (const side of ['node-red', 'go']) {
    for (const pass of [1, 2, 3]) {
      const rawName = side + '-' + pass + '.json';
      const assertions = [];
      const findings = { snapshotRollback: { expectations: 0, journalWrites: 0, radioArrivals: 0, status: 500 } };
      const raw = { scenario: name, side, pass, assertions, findings, events: [{ type: 'checkpoint', id: 'settled' }] };
      fs.writeFileSync(path.join(dir, rawName), JSON.stringify(raw));
      scenario.runs.push({ side, pass, file: rawName, assertions, findings });
    }
  }
  const receipt = { g2: 'open', repetitions: 3, head, candidateRef: head, candidateControl: 'shared-writer', exitCode: 1 };
  const check = () => {
    fs.writeFileSync(file, JSON.stringify(receipt));
    return proof(file, 'global-control', head);
  };
  assert.throws(check, /receipt missing scenarios/);
  receipt.scenarios = { [name]: scenario };
  delete scenario.repeat.go;
  assert.throws(check, /snapshot-abort\/go missing repeat comparisons for passes 2 and 3/);
  scenario.repeat.go = repeats();
  for (const pass of [false, 'true']) {
    scenario.controls = [{ name: 'test-control', pass }];
    assert.throws(check, /snapshot-abort mutation failed/);
  }
});

test('A8 checks the focused cases and keeps same-valve order and strict repeats', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'osi-a8-verdict-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'receipt.json');
  const head = '2'.repeat(40);
  const candidate = '3'.repeat(40);
  const names = ['snapshot-abort', 'two-valves-cancel-first', 'two-valves-open-first',
    'two-valves-close-cancel-first', 'two-valves-close-open-first', 'two-valves-once-cancel',
    'two-valves-blocking-control'];
  const receipt = { g2: 'open', repetitions: 3, head, candidateRef: candidate, candidateControl: 'none', exitCode: 1,
    scenarios: {} };

  function writeRaw(raw) {
    fs.writeFileSync(path.join(dir, raw.file), JSON.stringify({ ...raw, events: [{ type: 'checkpoint' }] }));
  }
  for (const name of names) {
    const blocked = name.endsWith('blocking-control');
    const close = blocked || name.includes('-close-');
    const order = name.endsWith('open-first') ? ['second-open-a', 'cancel-a'] : ['cancel-a', 'second-open-a'];
    const scenario = { runs: [], controls: [], exitCode: 0, repeat: { 'node-red': repeats(), go: repeats() },
      pair: [1, 2, 3].map(pass => ({ pass, comparison: { differences: [] } })) };
    receipt.scenarios[name] = scenario;
    for (const side of ['go', 'node-red']) {
      for (const pass of [1, 2, 3]) {
        const findings = name === 'snapshot-abort'
          ? { snapshotRollback: { expectations: 0, journalWrites: 0, radioArrivals: 0, status: 500 } }
          : { sameValveAdmission: { requested: order, admitted: [...order], beforeRelease: { entered: [], replied: [] } },
              secondValveProgress: { operation: close ? 'close' : 'cancel', once: name === 'two-valves-once-cancel', blockB: blocked,
                heldMs: 1, sentMs: 2, arrivedMs: 3, writerObservedMs: 4,
                releaseMs: 10, receivedMs: blocked ? 13 : 5, elapsedMs: blocked ? 11 : 3, arrivalToReplyMs: 2,
                bResponded: !blocked, correctB: !blocked, bStatus: close ? 202 : 200, bReported: 'OPEN', boundMs: 1000,
                heldReceipt: 'held-a', aQueue: ['held-a'], blockingGate: { heldMs: 8, releaseMs: 12 } } };
        const raw = { scenario: name, side, pass, file: name + '-' + side + '-' + pass + '.json', findings, assertions: [] };
        writeRaw(raw);
        scenario.runs.push(raw);
      }
    }
  }

  const check = () => {
    fs.writeFileSync(file, JSON.stringify(receipt));
    return proof(file, 'a8', head, candidate);
  };
  assert.equal(check().crossValve.length, 15);
  const close = receipt.scenarios['two-valves-close-cancel-first'];
  close.pair[1].comparison = null;
  assert.throws(check, /missing paired comparisons/);
  close.pair[1].comparison = { differences: [] };
  close.repeat.go[0].comparison.differences.push({});
  assert.throws(check, /retained a strict self-repeat difference/);
  close.repeat.go[0].comparison.differences.length = 0;
  close.runs[0].findings.sameValveAdmission.beforeRelease.entered.push('cancel-a');
  writeRaw(close.runs[0]);
  assert.throws(check, /two-valves-close-cancel-first\/go\/1/);
  close.runs[0].findings.sameValveAdmission.beforeRelease.entered.length = 0;
  close.runs[0].findings.sameValveAdmission.admitted.reverse();
  writeRaw(close.runs[0]);
  assert.throws(check, /two-valves-close-cancel-first\/go\/1/);
  close.runs[0].findings.sameValveAdmission.admitted.reverse();

  receipt.candidateRef = head;
  receipt.candidateControl = 'shared-writer';
  for (const name of names.slice(1, -1)) {
    for (const run of receipt.scenarios[name].runs.filter(run => run.side === 'go')) {
      run.assertions = [
        { label: 'B completed within 1000 ms before releasing A', pass: false },
        { label: 'B settled its own requested effect during the hold', pass: false },
      ];
      Object.assign(run.findings.secondValveProgress, { bResponded: false, correctB: false, receivedMs: 13, elapsedMs: 11 });
      writeRaw(run);
    }
  }
  fs.writeFileSync(file, JSON.stringify(receipt));
  assert.equal(proof(file, 'global-control', head).verdict, 'confirmed-red');
  receipt.scenarios['two-valves-cancel-first'].pair[1].comparison = null;
  fs.writeFileSync(file, JSON.stringify(receipt));
  const cli = spawnSync(process.execPath, [require.resolve('./verdict'), file, 'global-control', head], { encoding: 'utf8' });
  assert.equal(cli.status, 2, cli.stdout || cli.stderr);
  assert.match(cli.stderr, /incomplete two-valves-cancel-first missing paired comparisons/);
});
