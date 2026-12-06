'use strict';

const assert = require('node:assert/strict');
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
    pair: [{}, {}, {}],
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
