#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const net = require('node:net');
const path = require('node:path');
const { execFileSync, spawn } = require('node:child_process');
const { once } = require('node:events');
const { createHmac } = require('node:crypto');
const { DatabaseSync } = require('node:sqlite');
const { setTimeout: sleep } = require('node:timers/promises');
const { startNodeRed, oracleExecutable, request, runBootRunner, SHARED_ENV } = require('../lib/backend');
const { sha256File } = require('../lib/fixture');
const { observeSql } = require('./sql-trace');
const { startRadio } = require('./radio');
const { firstTraceDifference } = require('./compare');

const root = path.resolve(__dirname, '../../..');
const oracleRef = '7f6fd15b9257faf396e1a50ef006e90b20a284d3';
// The landed writer merge. The missing-worker binary must carry this
// revision. Earlier pins stay recorded for the evidence measured on them.
const base = 'c34d2c9cd0cb5d82eda2e356e71ec6275fdd807a';
const goTree = 'aa535125d1ebb92ac80ba6d0f035444a9bb305a6';
const writerBlob = 'c0266a9dc68195d964c5bd1c77c834ab3944e9fb';
const priorPins = {
  prepBase: '2ca4b2e95364c3dd54744038815fe13fb6f35d04',
  prep: '588b1aaefae9a587736f226eb6c2d3a6adfee003',
  eventHarness: '87e6fc07e76b88a35274d747ade4401d750a359a',
};
const payload = 'conf/full_raspberrypi_bcm27xx_bcm2712/files';
// The only payload drift from the oracle. The Node-RED smoke runtime never
// loads it: no harness, preload or release-smoke file names it.
const oracleDriftAllowed = [payload + '/usr/libexec/osi-identityd.sh'];
// worker.js recoverExistingOwner and dispatch.js select the durable owner
// this way. Go must select the same row.
const OWNER_SQL = `SELECT * FROM valve_actuation_expectations
  WHERE command_id=? AND UPPER(device_eui)=UPPER(?) ORDER BY rowid DESC LIMIT 1`;
const valveA = 'A840410000000001';
const valveB = 'A840410000000003';
const tokenBody = Buffer.from(JSON.stringify({
  userId: 110, username: 'trace-operator', iat: 1700000000000, exp: 4102444800000,
})).toString('base64url');
const token = 'Bearer ' + tokenBody + '.' +
  createHmac('sha256', SHARED_ENV.AUTH_TOKEN_SECRET).update(tokenBody).digest('base64url');

const git = (...args) => execFileSync('git', args, { cwd: root, encoding: 'utf8' }).trim();
const write = (file, value) => fs.writeFileSync(file, JSON.stringify(value, null, 2) + '\n');
const dbFile = run => path.join(run, 'data/db/farming.db');
const shellQuote = value => "'" + value.replaceAll("'", "'\\''") + "'";

async function until(description, probe, timeout = 5000) {
  const end = performance.now() + timeout;
  do {
    const result = await probe();
    if (result) return result;
    await sleep(15);
  } while (performance.now() < end);
  throw new Error('timed out waiting for ' + description);
}

function oracleDrift() {
  const drift = git('diff', '--name-only', oracleRef, '--', payload, 'database', 'scripts/build-seed-db.js',
    'scripts/fixtures/release-smoke', '.github/workflows/release-smoke.yml',
    'feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js').split('\n').filter(Boolean);
  assert.deepEqual(drift, oracleDriftAllowed, 'oracle inputs drifted beyond the named exception');
  git('diff', '--exit-code', '--quiet', 'HEAD', '--', payload, 'database', 'edge/go', 'edge/harness');
  assert.equal(git('rev-parse', 'HEAD:edge/go'), goTree, 'Go tree differs from the landed writer merge');
  assert.equal(git('rev-parse', base + ':edge/go'), goTree);
  assert.equal(git('rev-parse', 'HEAD:edge/go/cmd/osi-edge/valve_writer.go'), writerBlob);
  return Object.fromEntries(drift.map(file => [file, git('rev-parse', 'HEAD:' + file)]));
}

function prepareFixture(out) {
  const file = path.join(out, 'fixture.db');
  execFileSync(process.execPath, ['scripts/build-seed-db.js', '--out', file], { cwd: root });
  const db = new DatabaseSync(file);
  try {
    // Seed the real schedule and evidence rows, using the same DENDRO case
    // as scripts/test-conditional-irrigation-tick.js.
    const due = new Date(Math.floor(Date.now() / 60000) * 60000);
    const at = new Date(due.getTime() - 60000).toISOString();
    const day = due.toISOString().slice(0, 10);
    const atTime = due.toISOString().slice(11, 16);
    const evidence = JSON.stringify({
      raw_evidence: { version: 1, analysis: { computed_at: at, stress: 'mild', action: 'maintain', usable_tree_count: 1 } },
      raw_decision: { version: 1, computed_at: at },
    });
    db.exec('PRAGMA foreign_keys=ON; BEGIN; ' + fs.readFileSync(path.join(__dirname, 'fixture.sql'), 'utf8'));
    db.prepare(`INSERT INTO devices(deveui,name,type_id,user_id,irrigation_zone_id,current_state,strega_model,created_at,updated_at,claimed_at)
      VALUES (?,'Independent trace valve','STREGA_VALVE',110,110,'CLOSED','MOTORIZED',?,?,?)`).run(valveB, at, at, at);
    db.prepare(`INSERT INTO irrigation_policies(policy_uuid,zone_uuid,condition_json,timezone,enabled,observation_window_minutes,
      min_interval_minutes,max_daily_minutes,delivery_settings_json,effective_from,sync_version)
      VALUES ('due-trace-policy','trace-zone',?,'UTC',1,60,60,240,'{}',?,1)`)
      .run(JSON.stringify({ kind: 'DENDRO', minimum_stress: 'mild', response_mode: 'fixed' }), at);
    db.prepare(`INSERT INTO valve_schedules(schedule_uuid,device_eui,kind,weekdays_mask,start_time,duration_minutes,timezone,
      enabled,sync_version,condition_policy_uuid,effective_from)
      VALUES ('due-trace-schedule',?,'WEEKLY',?,?,5,'UTC',1,1,'due-trace-policy',?)`)
      .run(valveA, 1 << due.getUTCDay(), atTime, at);
    db.prepare(`INSERT INTO zone_daily_recommendations(zone_id,date,zone_stress_summary,irrigation_action,recommendation_json,computed_at,usable_tree_count)
      VALUES (110,?,'mild','maintain',?,?,1)`).run(day, evidence, at);
    db.prepare(`INSERT INTO valve_settings(device_eui,conditional_control_json) VALUES (?,?)`).run(valveA,
      JSON.stringify({ desired_revision: 'trace-rev', required_push_ids: ['trace-clear'], readiness: { state: 'READY' } }));
    db.prepare(`INSERT INTO valve_schedule_pushes(push_id,device_eui,purpose,weekday,fport,payload_hex,state)
      VALUES ('trace-clear',?,'WEEKDAY_PLAN',1,14,'00','ACKED')`).run(valveA);
    db.exec('COMMIT; PRAGMA wal_checkpoint(TRUNCATE)');
  } finally {
    db.close();
  }
  return file;
}

function observe(run, fixture) {
  fs.mkdirSync(path.dirname(dbFile(run)), { recursive: true });
  fs.copyFileSync(fixture, dbFile(run));
  // The landed concurrent journal records every irrigation_occurrences and
  // valve_actuation_expectations column with its commit sequence, and has no
  // synthetic acceptance fault to clear.
  const sql = observeSql(dbFile(run), { concurrent: true });
  const db = new DatabaseSync(dbFile(run));
  const occurrences = db.prepare('SELECT * FROM irrigation_occurrences ORDER BY rowid');
  const owner = db.prepare(OWNER_SQL);
  const owners = db.prepare('SELECT count(*) AS n FROM valve_actuation_expectations WHERE command_id=?');
  const acceptedB = db.prepare(`SELECT json_extract(transport_json,'$.queue_id') AS queue_id
    FROM valve_actuation_expectations WHERE device_eui=? AND json_extract(transport_json,'$.phase')='ACCEPTED'`);
  const trace = { scenario: 'conditional-due', identities: {}, raw: [] };
  return {
    trace,
    occurrences: () => occurrences.all(),
    // The on-disk owner a resumed worker selects, and proof it is the only one.
    expectation(command) {
      assert.equal(owners.get(command).n, 1, 'conditional command needs exactly one durable owner');
      return owner.get(command, valveA);
    },
    acceptedB: () => acceptedB.get(valveB)?.queue_id,
    emit(event) {
      sql.drain(trace.raw);
      trace.raw.push(event);
    },
    close() {
      sql.drain(trace.raw);
      sql.close();
      db.close();
    },
  };
}

function comparisonEvents(trace) {
  return trace.raw.flatMap(event => {
    if (event.type === 'sql-effect' && event.table === 'irrigation_occurrences') {
      const { state, command_id, queue_id, due_at, expires_at, decision_reason: reason, schedule_uuid, device_eui } = event.row;
      return [{ type: 'occurrence-write', operation: event.operation, state, command_id, queue_id,
        due_at, reason, schedule_uuid, device_eui,
        expiryOffsetMs: expires_at == null ? null : Date.parse(expires_at) - Date.parse(due_at) }];
    }
    if (event.type === 'radio-effect' && event.effect.fn === 'enqueue') {
      const { eui, hex, port, id, expiresAt } = event.effect;
      return [{ type: 'enqueue', eui, hex, port, id, hasExpiry: expiresAt !== null }];
    }
    if (['checkpoint', 'http-result', 'radio-arrival', 'backend-cut'].includes(event.type)) return [event];
    return [];
  });
}

function orderControl(trace) {
  const attempted = trace.events.findIndex(event => event.type === 'occurrence-write' && event.state === 'ATTEMPTED');
  const rpc = trace.events.findIndex(event => event.type === 'radio-arrival' &&
    event.rpc === 'enqueue' && event.eui === valveA);
  assert(attempted >= 0 && rpc > attempted, 'committed ATTEMPTED must precede A radio arrival');
  const mutated = structuredClone(trace);
  [mutated.events[attempted], mutated.events[rpc]] = [mutated.events[rpc], mutated.events[attempted]];
  const difference = firstTraceDifference(trace, mutated);
  assert.equal(difference?.index, attempted, 'wrong order must diverge at the committed attempt');
  return { mutated, difference };
}

// Ordered receipts over the raw journal. Each step must follow the previous
// one, and the final rows alone cannot satisfy it.
function orderedEvidence(trace) {
  const raw = trace.raw;
  const { command, expectation = command, receiptA, receiptB } = trace.identities;
  assert(command && expectation && receiptA && receiptB, 'ordered evidence needs owner and receipt identities');
  const readTransport = row => {
    try { return JSON.parse(row.transport_json); }
    catch { return null; }
  };
  const find = (label, from, predicate) => {
    const index = raw.findIndex((event, i) => i > from && predicate(event));
    assert(index > from, 'ordered evidence missing: ' + label);
    return index;
  };
  const occurrence = state => event => event.type === 'sql-effect' &&
    event.table === 'irrigation_occurrences' && event.row.device_eui === valveA && event.row.state === state;
  const isExpectation = event => event.type === 'sql-effect' && event.table === 'valve_actuation_expectations';
  const transportA = phase => event => isExpectation(event) && event.row.device_eui === valveA &&
    event.row.command_id === command && event.row.expectation_id === expectation &&
    readTransport(event.row)?.phase === phase;
  const checkpoint = id => event => event.type === 'checkpoint' && event.id === id;
  const arrivalA = event => event.type === 'radio-arrival' && event.rpc === 'enqueue' && event.eui === valveA;
  const steps = {};
  steps.reserved = find('A RESERVED commit', -1, occurrence('RESERVED'));
  steps.heldA = find('A held before enqueue', steps.reserved, checkpoint('reservation-committed'));
  steps.manualAWaiting = find('manual A waits on the held writer', steps.heldA, checkpoint('manual-a-waiting'));
  steps.acceptedB = find('B acceptance commit', steps.manualAWaiting, event => {
    if (!isExpectation(event) || event.row.device_eui !== valveB) return false;
    const transport = readTransport(event.row);
    return transport?.phase === 'ACCEPTED' && transport.queue_id === receiptB;
  });
  steps.receiptB = find('B HTTP receipt', steps.acceptedB, event =>
    event.type === 'http-result' && event.id === 'manual-b' && event.status === 202);
  steps.progressB = find('B progress during the hold', steps.receiptB,
    checkpoint('other-valve-committed-during-hold'));
  steps.cut = find('pre-enqueue process cut', steps.progressB, event => event.type === 'backend-cut');
  const beforeCut = raw.slice(0, steps.cut);
  assert(!beforeCut.some(arrivalA), 'A reached the radio before the cut');
  assert(!beforeCut.some(occurrence('ATTEMPTED')), 'A was attempted before the cut');
  assert(!beforeCut.some(transportA('INTENT')) && !beforeCut.some(transportA('ATTEMPTED')),
    'A transport was claimed before the cut');
  steps.intentA = find('A transport INTENT commit', steps.cut, transportA('INTENT'));
  steps.attempted = find('replayed A ATTEMPTED commit', steps.intentA, occurrence('ATTEMPTED'));
  steps.attemptA = find('A transport ATTEMPTED commit', steps.attempted, transportA('ATTEMPTED'));
  steps.arrivalA = find('A radio arrival', steps.attemptA, arrivalA);
  steps.ownerReplay = find('same owner replayed', steps.arrivalA, checkpoint('same-owner-replayed'));
  steps.manualAReplay = find('manual A waits on the replay', steps.ownerReplay, checkpoint('manual-a-waiting-on-replay'));
  steps.acceptedA = find('A acceptance commit', steps.manualAReplay, event =>
    transportA('ACCEPTED')(event) && readTransport(event.row).queue_id === receiptA);
  steps.sent = find('A SENT commit', steps.acceptedA, event =>
    occurrence('SENT')(event) && event.row.queue_id === receiptA);
  steps.refusal = find('same-device refusal', steps.sent, event => event.type === 'http-result' &&
    event.id === 'manual-a-during-replay' && event.status === 409 && event.code === 'valve_busy');
  steps.receipts = find('both receipts committed', steps.refusal, checkpoint('both-receipts-committed'));
  assert.equal(raw.filter(arrivalA).length, 1, 'A needs exactly one enqueue');
  const commands = new Set(raw.filter(event => event.type === 'sql-effect' && event.table === 'irrigation_occurrences')
    .map(event => event.row.command_id).filter(id => id != null));
  assert.deepEqual([...commands], [command], 'one occurrence owner across both processes');
  return steps;
}

function runtimeFile(run) {
  const file = path.join(run, 'conditional-runtime.jsonl');
  return fs.existsSync(file) ? fs.readFileSync(file, 'utf8').split('\n').slice(0, -1).map(line => JSON.parse(line)) : [];
}

function manual(port, eui, id) {
  return request(port, 'POST', '/api/valve/' + eui, { action: 'OPEN_FOR_DURATION', duration_minutes: 2 },
    { authorization: token, 'x-osi-trace-stimulus': id });
}

async function stopChild(child, signal) {
  if (child.exitCode !== null || child.signalCode !== null) return;
  const exit = once(child, 'exit');
  child.kill(signal);
  await exit;
}

async function runOracle(run, fixture, wrapper, oracleNode) {
  const capture = observe(run, fixture);
  const { trace, emit } = capture;
  const previous = process.env.OSI_ORACLE_NODE;
  process.env.OSI_ORACLE_NODE = wrapper;
  let radio, backend, generation;
  const wait = (kind, id, timeout) => until(kind + ' ' + id,
    () => runtimeFile(generation).find(event => event.kind === kind && event.id === id), timeout);
  const checkpoint = (id, fields) => emit({ type: 'checkpoint', id, ...fields });
  const result = (id, received) => emit({ type: 'http-result', id, status: received.status,
    code: JSON.parse(received.raw).error ?? null });
  async function start(number, hold) {
    generation = path.join(run, 'generation-' + number);
    fs.mkdirSync(generation);
    fs.symlinkSync('../data', path.join(generation, 'data'), 'dir');
    write(path.join(generation, 'conditional-due.json'), { url: radio.url, valve: valveA, hold });
    backend = await startNodeRed({ run: generation, scoped: true, reuseDb: true });
    assert.equal(backend.info.nodeVersion, '20.18.3');
    assert.equal(backend.info.sqliteVersion, '3.44.2');
    assert.equal(backend.info.metadata.nodeRed, '3.1.15');
    assert.equal(sha256File(path.join(generation, 'flows.json')), sha256File(path.join(root, payload, 'usr/share/flows.json')));
    assert.equal(sha256File(backend.info.metadata.nativePaths[0]),
      'c9bd0419f77efb3b5d3a691fda04e265f740ad8dc195f0b56003cdeac92e9a34');
    trace.oracleNodeSha256 = sha256File(oracleNode);
  }
  try {
    radio = await startRadio(run, emit);
    await start(1, true);
    const hold = await wait('before-attempt-hold', 'due-worker', 35000);
    assert(runtimeFile(generation).some(event => event.kind === 'timer-send' && event.id === 'conditional-due-tick'));
    const [reserved] = capture.occurrences();
    assert.equal(reserved?.state, 'RESERVED');
    const command = reserved.command_id;
    const expected = capture.expectation(command);
    const snapshot = JSON.parse(expected.transport_json).effect_snapshot;
    assert.equal(expected.expectation_id, hold.owner);
    assert.equal(snapshot.device_eui, valveA);
    assert.deepEqual(radio.queue(valveA), []);
    trace.identities.command = command;
    if (expected.expectation_id !== command) trace.identities.expectation = expected.expectation_id;
    checkpoint('reservation-committed', { command, owner: hold.owner });

    let early;
    const interrupted = manual(backend.http, valveA, 'manual-a-before-cut')
      .then(response => (early = { response }), error => (early = { error }));
    const arrived = await until('manual A writer-wait', () => {
      assert(!early, 'manual A returned before writer wait: ' + (early?.response?.raw ?? early?.error));
      return runtimeFile(generation).find(event => event.kind === 'writer-wait' && event.id === 'manual-a-before-cut');
    });
    assert.equal(arrived.valve, valveA);
    checkpoint('manual-a-waiting');
    const b = await manual(backend.http, valveB, 'manual-b');
    assert.equal(b.status, 202, b.raw.toString());
    result('manual-b', b);
    const [receiptB] = radio.queue(valveB);
    assert(receiptB);
    assert.equal(capture.acceptedB(), receiptB);
    assert.equal(early, undefined, 'manual A finished while the due worker held its writer');
    assert.equal((await wait('writer-enter', 'manual-b')).valve, valveB);
    assert(!runtimeFile(generation).some(event => event.kind === 'writer-enter' && event.id === 'manual-a-before-cut'));
    assert.deepEqual(radio.queue(valveA), []);
    trace.identities.receiptB = receiptB;
    checkpoint('other-valve-committed-during-hold', { receipt: receiptB });
    await stopChild(backend.child, 'SIGKILL');
    assert((await interrupted).error, 'cut must interrupt the admitted manual A request');
    emit({ type: 'backend-cut', id: 'after-committed-reservation', signal: backend.child.signalCode });

    radio.arm('due-replay-reply', 'enqueue', valveA);
    await start(2, false);
    await until('replayed due RPC', radio.held, 35000);
    assert(runtimeFile(generation).some(event => event.kind === 'timer-send' && event.id === 'conditional-due-tick'));
    const [attempt] = capture.occurrences();
    assert.equal(attempt.state, 'ATTEMPTED');
    assert.equal(attempt.command_id, command);
    assert.equal(capture.expectation(command).expectation_id, hold.owner);
    assert.deepEqual(JSON.parse(capture.expectation(command).transport_json).effect_snapshot, snapshot);
    const [receiptA] = radio.queue(valveA);
    assert(receiptA);
    const wireA = trace.raw.find(event => event.type === 'radio-effect' &&
      event.effect.fn === 'enqueue' && event.effect.eui === valveA)?.effect;
    assert.equal(wireA.port, snapshot.fPort);
    assert.equal(wireA.hex, Buffer.from(snapshot.data, 'base64').toString('hex'));
    assert.equal(wireA.expiresAt, reserved.expires_at);
    trace.identities.receiptA = receiptA;
    checkpoint('same-owner-replayed', { command, owner: hold.owner });

    const blocked = manual(backend.http, valveA, 'manual-a-during-replay');
    blocked.catch(() => {}); // Cleanup can close the socket before the wait completes.
    assert.equal((await wait('writer-wait', 'manual-a-during-replay')).valve, valveA);
    assert(!runtimeFile(generation).some(event => event.kind === 'writer-enter' && event.id === 'manual-a-during-replay'));
    checkpoint('manual-a-waiting-on-replay');
    radio.release();
    const denied = await blocked;
    assert.equal(denied.status, 409, denied.raw.toString());
    assert.equal(JSON.parse(denied.raw).error, 'valve_busy');
    result('manual-a-during-replay', denied);
    const done = await wait('due-complete', 'due-worker');
    assert.deepEqual(done.result.errors, []);
    const occurrences = capture.occurrences();
    assert.equal(occurrences.length, 1);
    assert.equal(occurrences[0].state, 'SENT');
    assert.equal(occurrences[0].queue_id, receiptA);
    assert.equal(JSON.parse(capture.expectation(command).transport_json).queue_id, receiptA);
    assert.deepEqual(radio.queue(valveA), [receiptA]);
    assert.deepEqual(radio.queue(valveB), [receiptB]);
    assert.equal(trace.raw.filter(event => event.type === 'radio-arrival' && event.rpc === 'enqueue' && event.eui === valveA).length, 1);
    checkpoint('both-receipts-committed', { command, receiptA, receiptB });
  } finally {
    try { if (backend) await stopChild(backend.child, 'SIGKILL'); }
    finally {
      try { await radio?.stop(); }
      finally {
        capture.close();
        if (previous === undefined) delete process.env.OSI_ORACLE_NODE;
        else process.env.OSI_ORACLE_NODE = previous;
        trace.events = comparisonEvents(trace);
        write(path.join(run, 'trace.json'), trace);
      }
    }
  }
  return trace;
}

async function freePort() {
  const listener = net.createServer();
  listener.listen(0, '127.0.0.1');
  await once(listener, 'listening');
  const { port } = listener.address();
  await new Promise(resolve => listener.close(resolve));
  return port;
}

async function runMissingGo(run, fixture, binary, oracleNode) {
  const metadata = execFileSync('go', ['version', '-m', binary], { encoding: 'utf8' });
  const setting = name => metadata.split('\n').map(line => line.trim().split(/\s+/))
    .filter(([kind, value]) => kind === 'build' && value?.startsWith(name + '='))
    .map(([, value]) => value.slice(name.length + 1));
  assert.deepEqual(setting('vcs.revision'), [base], 'missing-worker binary needs the exact base revision');
  assert.deepEqual(setting('vcs.modified'), ['false'], 'missing-worker binary needs a clean source build');
  // The control runs production timers. The eventtrace build adds
  // scheduler gates and does not qualify as the production negative.
  assert(!setting('-tags').some(tags => tags.split(',').includes('eventtrace')), 'missing-worker binary must be a production build');
  const capture = observe(run, fixture);
  const { trace, emit } = capture;
  const proc = path.join(run, 'proc');
  fs.mkdirSync(proc);
  fs.mkdirSync(path.join(run, 'etc'));
  // backend_selection.go reads OSI_EDGE_DATA_ROOT/etc/osi-backend and scans
  // OSI_EDGE_PROC_ROOT. Record the selection exactly as Go reads it.
  const selection = path.join(run, 'etc/osi-backend');
  fs.writeFileSync(selection, 'edge\n');
  trace.selection = { file: fs.readFileSync(selection, 'utf8'), procEntries: fs.readdirSync(proc) };
  trace.buildSettings = metadata;
  let radio, child;
  const start = performance.now();
  try {
    process.env.OSI_ORACLE_NODE_REAL = oracleNode;
    runBootRunner(run, dbFile(run), SHARED_ENV.DEVICE_EUI);
    radio = await startRadio(run, emit);
    const port = await freePort();
    const log = fs.openSync(path.join(run, 'go.log'), 'w');
    try {
      child = spawn(binary, [], {
        cwd: run, stdio: ['ignore', log, log],
        env: { ...SHARED_ENV, PATH: process.env.PATH, HOME: run, OSI_EDGE_DB: dbFile(run),
          OSI_EDGE_HTTP_ADDR: '127.0.0.1:' + port, OSI_EDGE_DATA_ROOT: run, OSI_EDGE_PROC_ROOT: proc,
          OSI_SCOPED_ACCESS: '1', CHIRPSTACK_API_URL: radio.url, GOMAXPROCS: '2' },
      });
    } finally {
      fs.closeSync(log);
    }
    await until('Go product readiness', async () => {
      assert.equal(child.exitCode, null);
      try {
        return (await request(port, 'GET', '/api/system/features', undefined, { authorization: token }, 250)).status === 200;
      } catch { return false; }
    }, 30000);
    // A deselected or blocked Go process idles instead of serving. That is
    // incomplete evidence, never a missing-worker result.
    const idle = () => /edge idle:/.test(fs.readFileSync(path.join(run, 'go.log'), 'utf8'));
    assert(!idle(), 'Go reported idle before the boot window');
    await sleep(30000);
    assert.equal(child.exitCode, null);
    assert(!idle(), 'Go went idle during the boot window');
    assert.equal(capture.occurrences().length, 0);
    assert.deepEqual(radio.queue(valveA), []);
    emit({ type: 'checkpoint', id: 'due-owner-missing-after-boot-window' });
    const open = await manual(port, valveA, 'manual-a-missing-worker');
    assert.equal(open.status, 202, open.raw.toString());
    assert.equal(radio.queue(valveA).length, 1);
    assert.equal(capture.occurrences().length, 0);
    emit({ type: 'http-result', id: 'manual-a-missing-worker', status: open.status });
    trace.elapsedMs = performance.now() - start;
    trace.binarySha256 = sha256File(binary);
  } finally {
    try { if (child) await stopChild(child, 'SIGKILL'); }
    finally {
      try { await radio?.stop(); }
      finally {
        capture.close();
        trace.events = comparisonEvents(trace);
        write(path.join(run, 'trace.json'), trace);
      }
    }
  }
  return trace;
}

async function main() {
  const [destination, flag, file] = process.argv.slice(2);
  assert(destination && (!flag || flag === '--missing-go' && file),
    'usage: conditional-due.js NEW_OUTPUT_DIR [--missing-go EXACT_BASE_BINARY]');
  const out = path.resolve(destination);
  fs.mkdirSync(out);
  const receipt = { oracleRef, base, goTree, writerBlob, priorPins, head: git('rev-parse', 'HEAD'), exitCode: 2 };
  try {
    receipt.oracleDrift = oracleDrift();
    const { oracleNode } = oracleExecutable();
    const fixture = prepareFixture(out);
    receipt.fixtureSha256 = sha256File(fixture);
    receipt.inputs = Object.fromEntries(['fixture.sql', 'sql-trace.js', 'compare.js', 'radio.js',
      'conditional-due-oracle.js', 'conditional-due.js'].map(name => [name, sha256File(path.join(__dirname, name))]));
    const wrapper = path.join(out, 'oracle-node');
    fs.writeFileSync(wrapper, '#!/bin/sh\nexec ' + shellQuote(oracleNode) + ' --require ' +
      shellQuote(path.join(__dirname, 'conditional-due-oracle.js')) + ' "$@"\n', { mode: 0o700 });
    const oracle = await runOracle(path.join(out, 'node-red'), fixture, wrapper, oracleNode);
    receipt.orderedEvidence = orderedEvidence(oracle);
    const { mutated, difference } = orderControl(oracle);
    write(path.join(out, 'wrong-order.json'), mutated);
    receipt.oracleTrace = 'node-red/trace.json';
    receipt.wrongOrder = difference;
    receipt.comparison = 'candidate due worker pending';
    receipt.missingWorkerRun = 'exact-base binary not supplied';
    if (file) {
      const missing = await runMissingGo(path.join(out, 'go-missing'), fixture, path.resolve(file), oracleNode);
      receipt.missingWorker = firstTraceDifference(oracle, missing);
      // The red is a missing due owner at the first event, before the
      // later manual enqueue. Any other first difference is not this red.
      assert.equal(receipt.missingWorker?.index, 0);
      assert.equal(receipt.missingWorker.actual?.id, 'due-owner-missing-after-boot-window');
      receipt.missingWorkerRun = 'go-missing/trace.json';
    }
    // This command captures fail-first evidence. A successful capture is
    // never a positive paired worker verdict.
    receipt.exitCode = 1;
  } catch (error) {
    receipt.error = error.stack;
  } finally {
    write(path.join(out, 'receipt.json'), receipt);
    console.log(JSON.stringify(receipt, null, 2));
    process.exitCode = receipt.exitCode;
  }
}

module.exports = { comparisonEvents, orderControl, orderedEvidence, oracleDrift, valveA, valveB };
if (require.main === module) {
  main().catch(error => {
    console.error(error.stack);
    process.exitCode = 2;
  });
}
