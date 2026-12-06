'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { comparisonEvents, orderControl, orderedEvidence, cutEvidence, nodeRuntime, goRuntime, stockRed,
  stockGoUnchanged, observe, prepareGoSelection, valveA, valveB } = require('./conditional-due');
const os = require('node:os');
const { firstTraceDifference } = require('./compare');
const { sha256File } = require('../lib/fixture');

const root = path.resolve(__dirname, '../../..');
const goDir = path.join(root, 'edge/go/cmd/osi-edge');
const nodeDir = path.join(root, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const command = 'c0000000-0000-4000-8000-000000000001';
const owner = 'e0000000-0000-4000-8000-000000000001';
const receiptA = 'queue-a';
const receiptB = 'queue-b';
const occurrence = (state, queue_id = null) => ({
  type: 'sql-effect', table: 'irrigation_occurrences', operation: 'UPDATE',
  row: { state, device_eui: valveA, command_id: command, queue_id },
});
const radio = { type: 'radio-arrival', rpc: 'enqueue', eui: valveA };
const reserved = occurrence('RESERVED');
const attempted = occurrence('ATTEMPTED');
const sent = occurrence('SENT', receiptA);
const checkpoint = id => ({ type: 'checkpoint', id });
const transport = (device_eui, phase, queue_id = null) => ({
  type: 'sql-effect', table: 'valve_actuation_expectations', operation: 'UPDATE',
  row: { device_eui, command_id: command, expectation_id: owner,
    transport_json: JSON.stringify({ phase, queue_id }) },
});
const intentA = transport(valveA, 'INTENT');
const attemptA = transport(valveA, 'ATTEMPTED');
const acceptA = transport(valveA, 'ACCEPTED', receiptA);
const acceptB = transport(valveB, 'ACCEPTED', receiptB);
const replyB = { type: 'http-result', id: 'manual-b', status: 202, code: null };
const cut = { type: 'backend-cut', id: 'after-committed-reservation', signal: 'SIGKILL' };
const refuseA = { type: 'http-result', id: 'manual-a-during-replay', status: 409, code: 'valve_busy' };

// The oracle order the driver records, reduced to the events the checks read.
function oracleRaw() {
  return [
    reserved,
    checkpoint('reservation-committed'),
    checkpoint('manual-a-waiting'),
    { type: 'radio-arrival', rpc: 'enqueue', eui: valveB },
    acceptB,
    replyB,
    checkpoint('other-valve-committed-during-hold'),
    cut,
    intentA,
    attempted,
    attemptA,
    radio,
    checkpoint('same-owner-replayed'),
    checkpoint('manual-a-waiting-on-replay'),
    acceptA,
    sent,
    refuseA,
    checkpoint('both-receipts-committed'),
  ];
}
const withRaw = raw => ({ scenario: 'conditional-due', identities: { command, expectation: owner, receiptA, receiptB }, raw });
const moveBefore = (raw, event, anchor) => {
  const copy = raw.filter(item => item !== event);
  copy.splice(copy.indexOf(anchor), 0, event);
  return copy;
};

test('wrong order diverges while the terminal state is identical', () => {
  const trace = withRaw([reserved, attempted, radio, sent]);
  trace.events = comparisonEvents(trace);
  const { mutated, difference } = orderControl(trace);
  assert.equal(difference.index, 1);
  assert.equal(difference.expected.state, 'ATTEMPTED');
  assert.deepEqual(difference.actual, radio);
  assert.deepEqual(mutated.events.at(-1), trace.events.at(-1));
  assert.equal(firstTraceDifference(trace, trace), null);
});

test('the occurrence reason is read from decision_reason', () => {
  const [event] = comparisonEvents(withRaw([{ ...reserved, row: { ...reserved.row, decision_reason: 'condition_met' } }]));
  assert.equal(event.reason, 'condition_met');
});

test('a missing worker diverges at the first event, before the later manual enqueue', () => {
  const oracle = { scenario: 'conditional-due', events: comparisonEvents(withRaw([reserved, attempted, radio, sent])) };
  const missing = { scenario: 'conditional-due', events: comparisonEvents(withRaw([
    checkpoint('due-owner-missing-after-boot-window'),
    radio,
    { type: 'http-result', status: 202 },
  ])) };
  const difference = firstTraceDifference(oracle, missing);
  assert.equal(difference?.index, 0);
  assert.equal(difference.actual.id, 'due-owner-missing-after-boot-window');
  assert.throws(() => orderControl(missing), /committed ATTEMPTED must precede/);
});

test('the landed comparator refuses traces from different scenarios', () => {
  assert.throws(() => firstTraceDifference({ scenario: 'conditional-due', events: [] }, { events: [] }),
    /trace scenarios differ/);
});

test('ordered evidence accepts the oracle order', () => {
  const steps = orderedEvidence(withRaw(oracleRaw()));
  assert(steps.heldA < steps.acceptedB && steps.acceptedB < steps.cut);
  assert(steps.cut < steps.attempted && steps.attempted < steps.arrivalA);
  assert(steps.ownerReplay < steps.refusal && steps.refusal < steps.receipts);
});

test('ordered evidence rejects B progress that commits only after the cut', () => {
  const raw = oracleRaw();
  assert.throws(() => orderedEvidence(withRaw(moveBefore(raw, acceptB, attempted))), /B HTTP receipt/);
});

test('ordered evidence rejects an HTTP 202 before the B acceptance commit', () => {
  assert.throws(() => orderedEvidence(withRaw(moveBefore(oracleRaw(), replyB, acceptB))), /B HTTP receipt/);
});

test('ordered evidence rejects an A send before the cut', () => {
  assert.throws(() => orderedEvidence(withRaw(moveBefore(oracleRaw(), radio, cut))), /A reached the radio before the cut/);
});

test('ordered evidence rejects an attempt committed after the radio arrival', () => {
  assert.throws(() => orderedEvidence(withRaw(moveBefore(oracleRaw(), radio, attempted))), /A radio arrival/);
});

test('ordered evidence requires both A transport phases before the enqueue', () => {
  const raw = oracleRaw();
  for (const phase of [intentA, attemptA]) {
    assert.throws(() => orderedEvidence(withRaw(raw.filter(event => event !== phase))), /A transport/);
    assert.throws(() => orderedEvidence(withRaw(moveBefore(raw, phase, cut))), /A transport/);
  }
  assert.throws(() => orderedEvidence(withRaw(moveBefore(raw, radio, attemptA))), /A radio arrival/);
});

test('ordered evidence requires the matching acceptance and SENT before the refusal', () => {
  const raw = oracleRaw();
  const wrongReceipt = raw.map(event => event === acceptA ? transport(valveA, 'ACCEPTED', receiptB) : event);
  assert.throws(() => orderedEvidence(withRaw(wrongReceipt)), /A acceptance commit/);
  assert.throws(() => orderedEvidence(withRaw(moveBefore(raw, refuseA, sent))), /same-device refusal/);
});

test('ordered evidence rejects a second A enqueue', () => {
  const raw = oracleRaw();
  raw.splice(raw.indexOf(sent), 0, radio);
  assert.throws(() => orderedEvidence(withRaw(raw)), /exactly one enqueue/);
});

test('ordered evidence rejects a manual A that is admitted instead of refused', () => {
  const raw = oracleRaw();
  raw[raw.indexOf(refuseA)] = { ...refuseA, status: 202, code: null };
  assert.throws(() => orderedEvidence(withRaw(raw)), /same-device refusal/);
});

test('ordered evidence rejects a replay under a new occurrence owner', () => {
  const raw = oracleRaw();
  raw[raw.indexOf(attempted)] = { ...attempted, row: { ...attempted.row, command_id: 'c0000000-0000-4000-8000-000000000002' } };
  assert.throws(() => orderedEvidence(withRaw(raw)), /one occurrence owner/);
});

// Static negative controls on the stock source: every file a default
// (untagged) build compiles. They read files only and hold before and after
// the eventtrace-only worker lands.
const buildTag = source => /^\/\/go:build (.+)$/m.exec(source.split('\n\n')[0])?.[1] ?? null;
const allGoSources = () => fs.readdirSync(goDir).filter(name => name.endsWith('.go') && !name.endsWith('_test.go'))
  .map(name => [name, fs.readFileSync(path.join(goDir, name), 'utf8')]);
const goSources = () => allGoSources().filter(([, source]) => buildTag(source) !== 'eventtrace');

test('the stock Go registers no conditional due timer', () => {
  const registrations = goSources().flatMap(([name, source]) =>
    [...source.matchAll(/register(?:Calendar)?Timer\("([^"]+)"/g)].map(match => match[1] + ' ' + name));
  assert.deepEqual(registrations.sort(), [
    'daily-schedule-0600 daily_schedule.go',
    'valve-clock-tick valve_timers.go',
    'valve-once-tick valve_timers.go',
  ]);
  assert(!goSources().some(([, source]) => source.includes('conditional-due')));
});

test('the stock Go never writes a RESERVED or ATTEMPTED occurrence', () => {
  const writes = goSources().flatMap(([name, source]) =>
    [...source.matchAll(/UPDATE irrigation_occurrences SET state='([A-Z]+)'/g)].map(match => match[1] + ' ' + name));
  assert.deepEqual(writes.sort(), ['SENT valve_transport.go', 'SKIPPED daily_schedule_managed.go', 'UNKNOWN valve_plan_flush.go']);
  assert(!goSources().some(([, source]) => /INSERT INTO irrigation_occurrences/.test(source)));
});

test('the writer seam is the context-aware per-device lock', () => {
  const writer = fs.readFileSync(path.join(goDir, 'valve_writer.go'), 'utf8');
  assert.equal(writer.split('func (w *valveWriters) lock(ctx context.Context, eui, stimulus string) (func(), error) {').length, 2);
  const timers = fs.readFileSync(path.join(goDir, 'timers.go'), 'utf8');
  assert.match(timers, /b\.writes\.RLock\(\)\n\tdefer b\.writes\.RUnlock\(\)\n\treturn timer\.fn\(b, ctx\)/);
});

test('the ordinary enqueue carries no expiry, so the conditional send needs its own', () => {
  const transport = fs.readFileSync(path.join(goDir, 'valve_transport.go'), 'utf8');
  const body = transport.slice(transport.indexOf('func (radio *valveRadio) enqueueValveFrame('));
  const call = body.slice(0, body.indexOf('eventTrace("enqueue-continuation"'));
  assert.match(call, /QueueItem: &api\.DeviceQueueItem\{DevEui: eui, FPort: port, Data: frame\}/);
  assert.doesNotMatch(call, /ExpiresAt/);
});

test('the pinned Node writer probe and policy writer set are unchanged', () => {
  const dispatch = fs.readFileSync(path.join(nodeDir, 'osi-valve-control/dispatch.js'), 'utf8');
  assert.equal(dispatch.split('const scheduled = previous.then(callback);').length, 2);
  const worker = fs.readFileSync(path.join(nodeDir, 'osi-irrigation-policy/worker.js'), 'utf8');
  assert.equal(worker.split('return dispatch.withValveWriters(candidate.valve_euis, async () => {').length, 2);
});

test('stock Go is the base plus eventtrace-only additions', () => {
  const { added } = stockGoUnchanged();
  for (const file of added) assert.equal(buildTag(fs.readFileSync(path.join(root, file), 'utf8')), 'eventtrace');
});

test('the eventtrace worker registers only on opt-in and reuses the context-aware writer', () => {
  const worker = allGoSources().find(([name]) => name === 'conditional_due_eventtrace.go');
  if (!worker) return; // the plan/harness commit precedes the source commit
  const source = worker[1];
  assert.equal(source.split('\n')[0], '//go:build eventtrace');
  assert.match(source, /if os\.Getenv\("OSI_TRACE_CONDITIONAL_DUE"\) != "1" \{\n\t\treturn\n\t\}\n\tregisterTimer\("conditional-due-tick"/);
  assert.equal(source.split('b.valves.lock(ctx, c.device, "conditional-due")').length, 2, 'one writer acquisition');
  assert.doesNotMatch(source, /lockPolicy\(|b\.writes\.R?Lock\(|recoverValveAcceptance\(/, 'no second gate or writer reentry');
  assert.match(source, /ExpiresAt: timestamppb\.New\(owner\.expires\)/);
});

const runtimeDir = rows => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-runtime-'));
  fs.writeFileSync(path.join(dir, rows.file), rows.lines.map(line => JSON.stringify(line)).join('\n') + '\n');
  return dir;
};

test('Node and Go runtime streams map to the same events in file order', () => {
  const node = nodeRuntime(runtimeDir({ file: 'conditional-runtime.jsonl', lines: [
    { kind: 'timer-send', id: 'conditional-due-tick' }, { kind: 'before-attempt-hold', id: 'due-worker', owner },
    { kind: 'writer-wait', id: 'manual-a', valve: valveA }, { kind: 'enqueue-returned', id: 'due-worker', accepted: true },
    { kind: 'writer-enter', id: 'manual-a', valve: valveA }] }));
  const go = goRuntime(runtimeDir({ file: 'runtime.jsonl', lines: [
    { kind: 'timer-admitted', key: 'conditional-due-tick' }, { kind: 'conditional-before-attempt-wait', key: valveA },
    { kind: 'valve-writer-wait', key: 'manual-a' }, { kind: 'conditional-due-sent', key: valveA },
    { kind: 'valve-writer-enter', key: 'manual-a' }] }));
  assert.deepEqual(node.map(event => event.kind), ['timer', 'hold', 'writer-wait', 'due-sent', 'writer-enter']);
  assert.deepEqual(go.map(event => event.kind), node.map(event => event.kind));
  assert.equal(node[1].owner, owner);
  assert.equal(go[1].owner, undefined);
});

test('a Node enqueue that was not accepted is no SENT evidence', () => {
  const events = nodeRuntime(runtimeDir({ file: 'conditional-runtime.jsonl', lines: [
    { kind: 'enqueue-returned', id: 'due-worker', accepted: false }] }));
  assert.deepEqual(events, []);
});

const cutTrace = extra => {
  const due = '2026-12-07T08:00:00.000Z';
  const row = (state, fields = {}) => ({ type: 'sql-effect', table: 'irrigation_occurrences', operation: 'UPDATE',
    row: { state, device_eui: valveA, command_id: command, due_at: due, ...fields } });
  return { fixtureDue: due, identities: { command }, raw: [
    row('RESERVED'),
    { type: 'sql-effect', table: 'valve_actuation_expectations', operation: 'INSERT', row: { device_eui: valveA, expectation_id: owner } },
    { type: 'backend-cut', id: 'cut' }, row('ATTEMPTED'),
    { type: 'radio-arrival', rpc: 'enqueue', eui: valveA }, row('SENT'), ...extra] };
};

test('cut evidence accepts one owner and one send', () => {
  assert.deepEqual(cutEvidence(cutTrace([])), { arrivals: 1, owners: 1 });
});

test('cut evidence rejects a duplicate send after recovery', () => {
  assert.throws(() => cutEvidence(cutTrace([{ type: 'radio-arrival', rpc: 'enqueue', eui: valveA }])), /exactly one enqueue/);
});

test('cut evidence rejects a second durable owner', () => {
  assert.throws(() => cutEvidence(cutTrace([{ type: 'sql-effect', table: 'valve_actuation_expectations', operation: 'INSERT',
    row: { device_eui: valveA, expectation_id: 'e0000000-0000-4000-8000-000000000002' } }])), /one expectation owner/);
});

test('cut evidence rejects an occurrence outside the fixture due time', () => {
  const trace = cutTrace([]);
  trace.raw[0].row.due_at = '2026-12-07T08:01:00.000Z';
  assert.throws(() => cutEvidence(trace), /fixture due time/);
});

test('both copied databases record the same source fixture hash and due time', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-fixture-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const fixture = { file: path.join(root, 'database/farming.db'), dueAt: '2026-12-07T08:00:00.000Z' };
  const expectedHash = sha256File(fixture.file);
  for (const side of ['node-red', 'go']) {
    const capture = observe(path.join(dir, side), fixture);
    try {
      assert.equal(capture.trace.fixtureSha256, expectedHash);
      assert.equal(capture.trace.fixtureDue, fixture.dueAt);
    } finally {
      capture.close();
    }
  }
  assert.equal(sha256File(fixture.file), expectedHash);
});

test('Go selection uses an empty private process directory and an explicit edge file', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-selection-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const { proc, evidence } = prepareGoSelection(dir);
  assert.equal(proc, path.join(dir, 'proc'));
  assert.deepEqual(fs.readdirSync(proc), []);
  assert.equal(fs.readFileSync(path.join(dir, 'etc/osi-backend'), 'utf8'), 'edge\n');
  assert.deepEqual(evidence, { file: 'edge\n', procEntries: [] });
});

const redReceipt = patch => {
  const receipt = { exitCode: 1, base: 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a', missingWorkerRun: 'go-missing/trace.json',
    missingWorker: { index: 0, actual: { type: 'checkpoint', id: 'due-owner-missing-after-boot-window' } },
    missingWorkerBinary: { sha256: 'x', revision: 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a', modified: 'false', tags: [] },
    missingWorkerControl: 'manual-a-202-one-enqueue', ...patch };
  const file = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'due-red-')), 'receipt.json');
  fs.writeFileSync(file, JSON.stringify(receipt));
  return file;
};

test('candidate mode accepts only the exact stock red', () => {
  assert.equal(stockRed(redReceipt({})).binary.revision, 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a');
  assert.throws(() => stockRed(redReceipt({ missingWorkerRun: 'exact-base binary not supplied' })), /missing-worker run/);
  assert.throws(() => stockRed(redReceipt({ missingWorker: { index: 3, actual: { id: 'x' } } })), /index 0/);
  assert.throws(() => stockRed(redReceipt({ missingWorkerBinary: { revision: 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a',
    modified: 'false', tags: ['eventtrace'] } })), /untagged/);
  assert.throws(() => stockRed(redReceipt({ missingWorkerBinary: { revision: '1cf2dc8ed87c2b677219669d5e0a0b7438bc0161',
    modified: 'false', tags: [] } })), /base revision/);
  assert.throws(() => stockRed(redReceipt({ missingWorkerControl: undefined })), /manual A control/);
  assert.throws(() => stockRed(redReceipt({ exitCode: 2 })), /fail-first/);
});
