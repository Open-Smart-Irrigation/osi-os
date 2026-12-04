'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { requireScenarioEvidence } = require('./verdict');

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
