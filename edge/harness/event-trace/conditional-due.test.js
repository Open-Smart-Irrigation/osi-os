'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { comparisonEvents, orderControl, orderedEvidence, valveA, valveB } = require('./conditional-due');
const { firstTraceDifference } = require('./compare');

const root = path.resolve(__dirname, '../../..');
const goDir = path.join(root, 'edge/go/cmd/osi-edge');
const nodeDir = path.join(root, 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red');
const command = 'c0000000-0000-4000-8000-000000000001';
const occurrence = state => ({
  type: 'sql-effect', table: 'irrigation_occurrences', operation: 'UPDATE',
  row: { state, device_eui: valveA, command_id: command },
});
const radio = { type: 'radio-arrival', rpc: 'enqueue', eui: valveA };
const reserved = occurrence('RESERVED');
const attempted = occurrence('ATTEMPTED');
const sent = occurrence('SENT');
const checkpoint = id => ({ type: 'checkpoint', id });

// The oracle order the driver records, reduced to the events the checks read.
function oracleRaw() {
  return [
    reserved,
    checkpoint('reservation-committed'),
    checkpoint('manual-a-waiting'),
    { type: 'radio-arrival', rpc: 'enqueue', eui: valveB },
    { type: 'sql-effect', table: 'valve_actuation_expectations', operation: 'UPDATE',
      row: { device_eui: valveB, transport_json: JSON.stringify({ phase: 'ACCEPTED' }) } },
    { type: 'http-result', id: 'manual-b', status: 202, code: null },
    checkpoint('other-valve-committed-during-hold'),
    { type: 'backend-cut', id: 'after-committed-reservation', signal: 'SIGKILL' },
    attempted,
    radio,
    checkpoint('same-owner-replayed'),
    checkpoint('manual-a-waiting-on-replay'),
    { type: 'http-result', id: 'manual-a-during-replay', status: 409, code: 'valve_busy' },
    sent,
    checkpoint('both-receipts-committed'),
  ];
}
const withRaw = raw => ({ scenario: 'conditional-due', identities: {}, raw });
const move = (raw, from, to) => {
  const copy = [...raw];
  const [event] = copy.splice(from, 1);
  copy.splice(to, 0, event);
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
  assert.throws(() => orderedEvidence(withRaw(move(raw, 4, 8))), /B progress during the hold|pre-enqueue process cut/);
});

test('ordered evidence rejects an A send before the cut', () => {
  assert.throws(() => orderedEvidence(withRaw(move(oracleRaw(), 9, 6))), /A reached the radio before the cut/);
});

test('ordered evidence rejects an attempt committed after the radio arrival', () => {
  assert.throws(() => orderedEvidence(withRaw(move(oracleRaw(), 8, 9))), /A radio arrival/);
});

test('ordered evidence rejects a second A enqueue', () => {
  const raw = oracleRaw();
  raw.splice(13, 0, radio);
  assert.throws(() => orderedEvidence(withRaw(raw)), /exactly one enqueue/);
});

test('ordered evidence rejects a manual A that is admitted instead of refused', () => {
  const raw = oracleRaw();
  raw[12] = { type: 'http-result', id: 'manual-a-during-replay', status: 202, code: null };
  assert.throws(() => orderedEvidence(withRaw(raw)), /same-device refusal/);
});

test('ordered evidence rejects a replay under a new occurrence owner', () => {
  const raw = oracleRaw();
  raw[8] = { ...attempted, row: { ...attempted.row, command_id: 'c0000000-0000-4000-8000-000000000002' } };
  assert.throws(() => orderedEvidence(withRaw(raw)), /one occurrence owner/);
});

// Static negative controls on the landed source. They read files only.
const goSources = () => fs.readdirSync(goDir).filter(name => name.endsWith('.go') && !name.endsWith('_test.go'))
  .map(name => [name, fs.readFileSync(path.join(goDir, name), 'utf8')]);

test('the landed Go registers no conditional due timer', () => {
  const registrations = goSources().flatMap(([name, source]) =>
    [...source.matchAll(/register(?:Calendar)?Timer\("([^"]+)"/g)].map(match => match[1] + ' ' + name));
  assert.deepEqual(registrations.sort(), [
    'daily-schedule-0600 daily_schedule.go',
    'valve-clock-tick valve_timers.go',
    'valve-once-tick valve_timers.go',
  ]);
  assert(!goSources().some(([, source]) => source.includes('conditional-due')));
});

test('the landed Go never writes a RESERVED or ATTEMPTED occurrence', () => {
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
