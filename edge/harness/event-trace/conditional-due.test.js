'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { comparisonEvents, orderControl, orderedEvidence, cutEvidence, driftEvidence, nodeRuntime, goRuntime, stockRed,
  stockGoUnchanged, observe, prepareGoSelection, prepareDriftFixture, headerVisibility, compareScenario,
  valveA, valveB } = require('./conditional-due');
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
const headerB = { type: 'checkpoint', id: 'b-header-visibility', accepted: true, queueId: receiptB };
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
    headerB,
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
    { kind: 'writer-enter', id: 'manual-a', valve: valveA }, { kind: 'due-complete', id: 'due-worker', result: { errors: [] } }] }));
  const go = goRuntime(runtimeDir({ file: 'runtime.jsonl', lines: [
    { kind: 'timer-admitted', key: 'conditional-due-tick' }, { kind: 'conditional-before-attempt-wait', key: valveA },
    { kind: 'valve-writer-wait', key: 'manual-a' }, { kind: 'conditional-due-sent', key: valveA },
    { kind: 'valve-writer-enter', key: 'manual-a' }, { kind: 'conditional-due-complete', key: 'checkpoint-committed' }] }));
  assert.deepEqual(node.map(event => event.kind), ['timer', 'hold', 'writer-wait', 'due-sent', 'writer-enter', 'due-complete']);
  assert.deepEqual(go.map(event => event.kind), node.map(event => event.kind));
  assert.equal(go.at(-1).id, 'checkpoint-committed');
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

test('B evidence rejects acceptance that was not visible at the 202 header boundary', () => {
  const raw = oracleRaw();
  raw[raw.indexOf(headerB)] = { ...headerB, accepted: false };
  assert.throws(() => orderedEvidence(withRaw(raw)), /visible before its 202 headers/);
  const missing = oracleRaw().filter(event => event !== headerB);
  assert.throws(() => orderedEvidence(withRaw(missing)), /visible before its 202 headers/);
});

test('header visibility distinguishes an early 202 followed by a commit', () => {
  const row = { device_eui: valveB, phase: 'ACCEPTED', queue_id: receiptB, journal_seq: 41,
    expectation_id: owner, command_id: command };
  const acceptance = { ...acceptB, journalSeq: 40 };
  assert.deepEqual(headerVisibility([row], receiptB, acceptance), { accepted: true, journalSeq: 41, acceptedSeq: 40, journalOrdered: true });
  // The read at the header saw B still ATTEMPTED: the commit came after the 202.
  assert.equal(headerVisibility([{ ...row, phase: 'ATTEMPTED', queue_id: null }], receiptB, acceptance).accepted, false);
  // The acceptance row in the journal is newer than the pre-header read.
  assert.equal(headerVisibility([row], receiptB, { ...acceptance, journalSeq: 45 }).journalOrdered, false);
  assert.equal(headerVisibility(null, receiptB, acceptance).accepted, false);
  assert.equal(headerVisibility([{ ...row, command_id: 'another-command' }], receiptB, acceptance).accepted, false);
  assert.equal(headerVisibility([{ ...row, expectation_id: 'another-expectation' }], receiptB, acceptance).accepted, false);
});

test('the ambiguous-reply difference is matched exactly once and named', () => {
  const ambiguous = (states, extra) => ({ scenario: 'conditional-due-ambiguous-reply', identities: { command },
    ambiguousOccurrenceState: states, events: comparisonEvents({ raw: [attempted, radio, ...extra,
      { type: 'checkpoint', id: 'no-resend-after-restart' }] }) });
  const unknown = occurrence('UNKNOWN');
  const result = compareScenario('ambiguous-reply', ambiguous('ATTEMPTED', []), ambiguous('UNKNOWN', [unknown]));
  assert.equal(result.difference, null);
  assert.match(result.known.reason, /Node leaves it ATTEMPTED/);
  assert.throws(() => compareScenario('ambiguous-reply', ambiguous('ATTEMPTED', []), ambiguous('UNKNOWN', [])), /exactly once/);
  assert.throws(() => compareScenario('ambiguous-reply', ambiguous('ATTEMPTED', []), ambiguous('UNKNOWN', [unknown, unknown])), /exactly once/);
  assert.throws(() => compareScenario('ambiguous-reply', ambiguous('UNKNOWN', [unknown]), ambiguous('UNKNOWN', [unknown])), /oracle must not/);
  const resent = compareScenario('ambiguous-reply', ambiguous('ATTEMPTED', []), ambiguous('UNKNOWN', [unknown, radio]));
  assert.notEqual(resent.difference, null, 'a second enqueue still diverges');
});

test('the drift fixture stores a valid sendable owner under a non-UTC policy', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-drift-'));
  const fixture = prepareDriftFixture(dir);
  const { DatabaseSync } = require('node:sqlite');
  const db = new DatabaseSync(fixture.file, { readOnly: true });
  try {
    const occ = db.prepare('SELECT * FROM irrigation_occurrences').get();
    const exp = db.prepare('SELECT * FROM valve_actuation_expectations WHERE command_id=?').get(occ.command_id);
    const policy = db.prepare("SELECT timezone FROM irrigation_policies WHERE policy_uuid='due-trace-policy'").get();
    const schedule = db.prepare("SELECT timezone FROM valve_schedules WHERE schedule_uuid='due-trace-schedule'").get();
    assert.equal(occ.state, 'RESERVED');
    assert.equal(occ.due_at, fixture.dueAt);
    assert(Date.parse(occ.expires_at) > Date.now(), 'the stored owner must still be sendable');
    assert.equal(policy.timezone, 'Europe/Zurich');
    assert.equal(schedule.timezone, 'Europe/Zurich');
    const transport = JSON.parse(exp.transport_json);
    assert.equal(transport.phase, undefined, 'never attempted');
    // The pinned Node validator accepts the stored snapshot, so only the
    // timezone admission can stop a send.
    const effects = require(path.join(nodeDir, 'osi-valve-control/effects'));
    effects.validateEffectSnapshot(transport.effect_snapshot, { device_eui: valveA });
    assert.equal(transport.effect_snapshot.queue_expires_at, occ.expires_at);
  } finally {
    db.close();
  }
});

test('the drift verdict accepts an absent checkpoint and rejects any durable owner write', t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-drift-evidence-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const fixture = prepareDriftFixture(dir);
  const run = path.join(dir, 'go');
  const capture = observe(run, fixture);
  const beforeRuntime = capture.runtimeState();
  assert.deepEqual(beforeRuntime, {});
  const [stored] = capture.occurrences();
  capture.trace.driftOutcome = { state: stored.state, phase: null, beforeRuntime, runtime: capture.runtimeState(), arrivals: 0 };
  try {
    driftEvidence(capture.trace);
    const { DatabaseSync } = require('node:sqlite');
    const db = new DatabaseSync(path.join(run, 'data/db/farming.db'));
    try {
      db.exec('UPDATE irrigation_occurrences SET updated_at=updated_at');
    } finally {
      db.close();
    }
  } finally {
    capture.close();
  }
  assert.throws(() => driftEvidence(capture.trace), /must not write an occurrence or expectation/);
  capture.trace.raw.push(radio);
  assert.throws(() => driftEvidence(capture.trace), /must not reach the radio/);
  capture.trace.raw.length = 0;
  capture.trace.driftOutcome.runtime = { last_trusted_tick_at: null, last_decided_due_at: null };
  assert.throws(() => driftEvidence(capture.trace), /checkpoint unchanged/);
});

test('the Go slice checks the live timezone and policy set before resuming a stored owner', () => {
  const source = fs.readFileSync(path.join(goDir, 'conditional_due_eventtrace.go'), 'utf8');
  const admit = source.slice(source.indexOf('func (b *backend) admitDueCandidate('));
  const body = admit.slice(0, admit.indexOf('\nfunc ', 1));
  const recover = body.indexOf('dueRecoverAttempt(');
  const timezone = body.indexOf('dueDefer("timezone_not_ported")');
  const set = body.indexOf('dueDefer("policy_valve_set_not_single")');
  const resume = body.indexOf('dueResume(');
  const reserve = body.indexOf('dueReserve(');
  assert(recover >= 0 && recover < timezone, 'recovery (never a send) may precede the shape check');
  assert(timezone < set && set < resume && resume < reserve, 'shape check must precede resume and reservation');
});

test('the Go slice settles an ambiguous enqueue as UNKNOWN on both rows', () => {
  const source = fs.readFileSync(path.join(goDir, 'conditional_due_eventtrace.go'), 'utf8');
  const settle = source.slice(source.indexOf('settle := func() error {'));
  const unknown = settle.slice(settle.indexOf('case "UNKNOWN":'), settle.indexOf('dueRuntimeState(ctx, tx, "last_decided_due_at"'));
  assert.match(unknown, /UPDATE irrigation_occurrences SET state='UNKNOWN'/);
  const recovery = source.slice(source.indexOf('func dueRecoverAttempt('));
  assert.match(recovery.slice(0, recovery.indexOf('\nfunc ', 1)), /case phase == "UNKNOWN":[\s\S]*SET state='UNKNOWN'/);
});

// Stock-red artifacts: two raw traces, a binary, and the receipt that binds them.
function stockArtifacts(mutate = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'due-red-'));
  const fixtureSha256 = 'f'.repeat(64);
  const fixtureDue = '2026-12-07T08:00:00.000Z';
  const pending = { ...occurrence('PENDING'), operation: 'INSERT' };
  const ownerInsert = { ...transport(valveA, null), operation: 'INSERT' };
  const raw = [pending, ownerInsert, ...oracleRaw()].map(event => event.table === 'irrigation_occurrences'
    ? { ...event, row: { ...event.row, due_at: fixtureDue } } : event);
  const oracle = { ...withRaw(raw), scenario: 'conditional-due-replay', fixtureSha256, fixtureDue };
  const binaryFile = path.join(dir, 'osi-edge');
  fs.writeFileSync(binaryFile, 'stock binary bytes');
  const binary = { path: binaryFile, sha256: sha256File(binaryFile), revision: 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a', modified: 'false', tags: [] };
  const missing = { scenario: 'conditional-due-replay', identities: {}, fixtureSha256, fixtureDue, binary, raw: [
    { type: 'checkpoint', id: 'due-owner-missing-after-boot-window' },
    { type: 'radio-arrival', rpc: 'enqueue', eui: valveA },
    { type: 'radio-effect', effect: { fn: 'enqueue', eui: valveA, port: 2, hex: '4102', id: 'q', expiresAt: null } },
    { type: 'http-result', id: 'manual-a-missing-worker', status: 202 },
  ] };
  if (mutate.oracle) mutate.oracle(oracle);
  if (mutate.missing) mutate.missing(missing);
  for (const [name, trace] of [['node-red', oracle], ['go-missing', missing]]) {
    fs.mkdirSync(path.join(dir, name));
    fs.writeFileSync(path.join(dir, name, 'trace.json'), JSON.stringify(trace));
  }
  const project = trace => ({ ...trace, events: comparisonEvents(trace) });
  const receipt = { exitCode: 1, base: 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a', missingWorkerRun: 'go-missing/trace.json',
    missingWorkerControl: 'manual-a-202-one-enqueue', missingWorkerBinary: binary,
    missingWorker: JSON.parse(JSON.stringify(firstTraceDifference(project(oracle), project(missing)))),
    stockRedTraces: {
      oracle: { path: 'node-red/trace.json', sha256: sha256File(path.join(dir, 'node-red/trace.json')) },
      missing: { path: 'go-missing/trace.json', sha256: sha256File(path.join(dir, 'go-missing/trace.json')) },
    } };
  if (mutate.receipt) mutate.receipt(receipt);
  fs.writeFileSync(path.join(dir, 'receipt.json'), JSON.stringify(receipt));
  const build = { sha256: binary.sha256, revision: [binary.revision], modified: ['false'], tags: [], ...(mutate.build ?? {}) };
  return { file: path.join(dir, 'receipt.json'), dir, readBuild: () => build };
}

test('candidate mode accepts the stock red only from its own artifacts', () => {
  const ok = stockArtifacts();
  assert.equal(stockRed(ok.file, { readBuild: ok.readBuild }).binary.revision, 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a');
});

test('a label-only stock red receipt is rejected', () => {
  const art = stockArtifacts({ receipt: receipt => { delete receipt.stockRedTraces; } });
  assert.throws(() => stockRed(art.file, { readBuild: art.readBuild }), /does not bind its raw traces/);
});

test('stock red requires the same identified fixture on both sides', () => {
  const removeHash = trace => { delete trace.fixtureSha256; };
  const noHashes = stockArtifacts({ oracle: removeHash, missing: removeHash });
  assert.throws(() => stockRed(noHashes.file, { readBuild: noHashes.readBuild }), /fixture SHA-256/);
  const wrongDue = stockArtifacts({ missing: trace => { trace.fixtureDue = '2026-12-07T08:01:00.000Z'; } });
  assert.throws(() => stockRed(wrongDue.file, { readBuild: wrongDue.readBuild }), /share one due time/);
});

test('stock red requires the oracle reservation and a completed cut', () => {
  const empty = stockArtifacts({ oracle: trace => { trace.raw = []; } });
  assert.throws(() => stockRed(empty.file, { readBuild: empty.readBuild }), /oracle must start with the due occurrence insert/);
  const incomplete = stockArtifacts({ oracle: trace => { trace.raw.pop(); } });
  assert.throws(() => stockRed(incomplete.file, { readBuild: incomplete.readBuild }), /both receipts committed/);
});

test('a stock red trace changed after the receipt is rejected', () => {
  const art = stockArtifacts();
  const file = path.join(art.dir, 'go-missing/trace.json');
  const trace = JSON.parse(fs.readFileSync(file, 'utf8'));
  trace.raw.push({ type: 'radio-arrival', rpc: 'enqueue', eui: valveA });
  fs.writeFileSync(file, JSON.stringify(trace));
  assert.throws(() => stockRed(art.file, { readBuild: art.readBuild }), /trace changed after the receipt/);
});

test('a stock red difference that does not reproduce is rejected', () => {
  const art = stockArtifacts({ receipt: receipt => { receipt.missingWorker.actual = { ...receipt.missingWorker.actual, extra: 1 }; } });
  assert.throws(() => stockRed(art.file, { readBuild: art.readBuild }), /does not reproduce/);
});

test('the stock red manual control needs one 202 and exactly one matching enqueue', () => {
  const twice = stockArtifacts({ missing: trace => trace.raw.splice(2, 0, { type: 'radio-arrival', rpc: 'enqueue', eui: valveA }) });
  assert.throws(() => stockRed(twice.file, { readBuild: twice.readBuild }), /exactly one A enqueue/);
  const refused = stockArtifacts({ missing: trace => { trace.raw[3].status = 409; } });
  assert.throws(() => stockRed(refused.file, { readBuild: refused.readBuild }), /202/);
  const wrongFrame = stockArtifacts({ missing: trace => { trace.raw[2].effect.hex = '4105'; } });
  assert.throws(() => stockRed(wrongFrame.file, { readBuild: wrongFrame.readBuild }), /manual two-minute open/);
});

test('the stock red binary must match its recorded digest and untagged base metadata', () => {
  const changed = stockArtifacts();
  fs.appendFileSync(path.join(changed.dir, 'osi-edge'), 'tampered');
  assert.throws(() => stockRed(changed.file, { readBuild: changed.readBuild }), /binary changed/);
  const tagged = stockArtifacts({ build: { tags: ['eventtrace'] } });
  assert.throws(() => stockRed(tagged.file, { readBuild: tagged.readBuild }), /untagged/);
  const other = stockArtifacts({ build: { revision: ['1cf2dc8ed87c2b677219669d5e0a0b7438bc0161'] } });
  assert.throws(() => stockRed(other.file, { readBuild: other.readBuild }), /base revision/);
  const relabelled = stockArtifacts({ receipt: receipt => { receipt.missingWorkerBinary = { ...receipt.missingWorkerBinary, sha256: '0'.repeat(64) }; } });
  assert.throws(() => stockRed(relabelled.file, { readBuild: relabelled.readBuild }), /differs from the trace binary/);
});

test('stock red rejects a receipt without the manual control or a fail-first exit', () => {
  const noControl = stockArtifacts({ receipt: receipt => { delete receipt.missingWorkerControl; } });
  assert.throws(() => stockRed(noControl.file, { readBuild: noControl.readBuild }), /manual A control/);
  const exit2 = stockArtifacts({ receipt: receipt => { receipt.exitCode = 2; } });
  assert.throws(() => stockRed(exit2.file, { readBuild: exit2.readBuild }), /fail-first/);
});

// Scratch commits on top of HEAD in a temporary object directory, with the
// repository's objects as alternates: no ref or repository object changes.
function withScratchCommit(edits, check) {
  const { execFileSync } = require('node:child_process');
  const git = (args, env = {}, input) => execFileSync('git', args, { cwd: root, encoding: 'utf8', input,
    env: { ...process.env, ...env } }).trim();
  const objects = fs.mkdtempSync(path.join(os.tmpdir(), 'due-objects-'));
  const common = path.resolve(root, git(['rev-parse', '--git-common-dir']), 'objects');
  const saved = { dir: process.env.GIT_OBJECT_DIRECTORY, alt: process.env.GIT_ALTERNATE_OBJECT_DIRECTORIES };
  process.env.GIT_OBJECT_DIRECTORY = objects;
  process.env.GIT_ALTERNATE_OBJECT_DIRECTORIES = common;
  try {
    const index = { GIT_INDEX_FILE: path.join(objects, 'index') };
    git(['read-tree', 'HEAD'], index);
    for (const [file, edit] of Object.entries(edits)) {
      const blob = git(['hash-object', '-w', '--stdin'], {}, edit(git(['show', 'HEAD:' + file]) + '\n'));
      git(['update-index', '--cacheinfo', '100644,' + blob + ',' + file], index);
    }
    const tree = git(['write-tree'], index);
    return check(git(['commit-tree', tree, '-p', 'HEAD', '-m', 'scratch']));
  } finally {
    if (saved.dir === undefined) delete process.env.GIT_OBJECT_DIRECTORY; else process.env.GIT_OBJECT_DIRECTORY = saved.dir;
    if (saved.alt === undefined) delete process.env.GIT_ALTERNATE_OBJECT_DIRECTORIES;
    else process.env.GIT_ALTERNATE_OBJECT_DIRECTORIES = saved.alt;
  }
}

test('the stock guard admits only the pinned env parity test change', () => {
  const head = stockGoUnchanged();
  assert(head.tests.every(file => file === 'edge/go/cmd/osi-edge/env_parity_test.go'));
  const comment = text => text + '// scratch\n';
  withScratchCommit({ 'edge/go/cmd/osi-edge/valve_writer_test.go': comment }, commit =>
    assert.throws(() => stockGoUnchanged(commit), /test file changed under edge\/go/));
  withScratchCommit({ 'edge/go/cmd/osi-edge/env_parity_test.go': comment }, commit =>
    assert.throws(() => stockGoUnchanged(commit), /test file changed under edge\/go/));
});
