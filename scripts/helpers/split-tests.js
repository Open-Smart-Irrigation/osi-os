'use strict';

// Runs one part of a long test file, so that several processes share its
// tests. `node --test` runs files in parallel, never the tests of one file.
//
// The long file wraps its `test` with splitTests(). Run directly, it runs
// every test. A part file next to it, <name>.part<k>of<n>.test.js, calls
// runPart(__filename) with the long file's name: every n-th registered test
// runs, starting at the k-th. Each registration belongs to exactly one part,
// so parts 1 to n run each test once. split-tests.test.js fails when a part file
// is missing, and verify-test-inventory.js when no workflow runs one.
const path = require('node:path');

const PART_FILE = /^(.+)\.part([1-9]\d*)of([1-9]\d*)\.test\.js$/;
let selected = null;

function parsePartFile(file) {
  const match = PART_FILE.exec(path.basename(file));
  if (!match) return null;
  const [, name, part, of] = match;
  return { source: `${name}.test.js`, part: Number(part), of: Number(of) };
}

function runPart(file, source) {
  const parsed = parsePartFile(file);
  if (!parsed || parsed.part > parsed.of) throw new Error(`${path.basename(file)}: not named <name>.part<k>of<n>.test.js with k <= n`);
  if (source !== `./${parsed.source}`) throw new Error(`${path.basename(file)}: must name ./${parsed.source}, not ${source}`);
  if (selected) throw new Error(`${path.basename(file)}: part ${selected.part} of ${selected.of} is already selected in this process`);
  selected = parsed;
  require(path.join(path.dirname(file), source));
  if (!selected.registered) throw new Error(`${parsed.source}: registered no test for part ${parsed.part} of ${parsed.of}`);
}

function splitTests(test) {
  const mine = selected;
  let index = 0;
  return function testOfThisPart(...args) {
    const belongs = !mine || index % mine.of === mine.part - 1;
    index += 1;
    if (!belongs) return undefined;
    if (mine) mine.registered = (mine.registered || 0) + 1;
    return test(...args);
  };
}

module.exports = { parsePartFile, runPart, splitTests };
