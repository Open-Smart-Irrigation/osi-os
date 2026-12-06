#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { once } = require('node:events');
const { DatabaseSync } = require('node:sqlite');
const { createRequire } = require('node:module');
const { promisify } = require('node:util');
const { startNodeRed, startCommand, oracleExecutable, request } = require('../lib/backend');
const { startLocalBroker } = require('../lib/local-broker');
const { sha256File } = require('../lib/fixture');
const { ROOT, PIN, FLOWS, FIXTURE, git, write, prepare, authorization, until } = require('./inputs');
const { observeSql } = require('./sql-trace');
const { startIngress } = require('./http-ingress');
const { startRadio } = require('./radio');
const { auditEvidence, compareTraces } = require('./compare');
const { measuredControls, auditOrder } = require('./controls');
const { compareSchedulerOutcome } = require('./scheduler-outcome');
const { cases, seedScenario, historyUplink, historyWindow, heldTieWorker, heldAdmissions, SCHEDULER_CASES, UPLINK_REPLAY_CASES,
  SENSOR_TOPIC, VALVE } = require('./scenarios');
const { clockNow, setClock, fixedAnchor, schedulerBoot } = require('./clock');

const load = createRequire(path.join(ROOT, 'scripts/fixtures/release-smoke/package.json'));
const UPLINK_SUBSCRIPTION = 'application/+/device/+/event/up';

async function runSide(side, run, scenario, inputs) {
  fs.mkdirSync(run);
  const startTime = performance.now();
  const schedulerTie = SCHEDULER_CASES.includes(scenario);
  const holdTieWorker = heldTieWorker(scenario);
  const admissions = heldAdmissions(scenario);
  const uplinkProof = UPLINK_REPLAY_CASES.includes(scenario);
  const clock = path.join(run, schedulerTie ? 'scheduler.clock' : 'wall.clock');
  setClock(clock, inputs.anchor);
  const trace = { version: 2, side, scenario, anchor: inputs.anchor, startUnixMs: performance.timeOrigin + startTime,
    pass: inputs.pass, file: inputs.file, identities: {}, events: [], findings: {}, fixture: {},
    snapshotAbort: inputs.snapshotAbort, auditHoldProof: inputs.auditHoldProof,
    timeline: [], generations: [], assertions: [] };
  const { events } = trace;
  const token = authorization();
  let radio, backend, sql, ingress, local, publisher;
  let generation, subscriptions = 0;
  let diagnostics;
  let holdConnect = false;
  let resumeConnect;
  const connections = new Map();

  const elapsed = () => performance.now() - startTime;

  function drainSql() {
    if (!sql) return undefined;
    const first = events.length;
    const startedMs = elapsed();
    sql.drain(events);
    return { first, end: events.length, startedMs, completedMs: elapsed() };
  }

  function emit(event) {
    const eventObservedMs = elapsed();
    const first = events.length;
    const sqlRead = drainSql();
    events.push(event);
    trace.timeline.push({ first, last: events.length - 1, elapsedMs: elapsed(), eventObservedMs, sqlRead });
  }

  function drainWithoutEvent() {
    const sqlRead = drainSql();
    if (sqlRead && sqlRead.end > sqlRead.first) {
      trace.timeline.push({ first: sqlRead.first, last: sqlRead.end - 1, elapsedMs: elapsed(), sqlRead });
    }
  }
  function mark(type, id, fields) {
    emit({ type, id, source: 'driver', ...fields });
  }
  function checkpoint(id, fields) {
    mark('checkpoint', id, { state: sql.state(), queue: radio.queue(VALVE), ...fields });
  }
  function runtimeEvents(file) {
    if (!file || !fs.existsSync(file)) return [];
    // A concurrent append may be between the read and the terminating newline.
    return fs.readFileSync(file, 'utf8').split('\n').slice(0, -1).map(line => JSON.parse(line));
  }

  function reservationTransactions() {
    return trace.generations.flatMap(({ runtimeFile }, i) => {
      const txs = new Map();
      for (const [index, e] of runtimeEvents(path.join(run, runtimeFile)).entries()) {
        if (e.kind === 'transaction-begin') txs.set(e.key, { begin: index, operations: [] });
        if (e.kind === 'transaction-expectation') txs.get(e.tx)?.operations.push({ ...e, index });
        if (e.kind === 'transaction-commit' && txs.has(e.key)) txs.get(e.key).commit = index;
      }
      return [...txs].flatMap(([tx, item]) => {
        const [insert, snapshot] = item.operations;
        if (!item.commit || item.operations.length !== 2 || insert.op !== 'INSERT' ||
            snapshot.op !== 'UPDATE' || insert.key !== snapshot.key) return [];
        return [{ expectation: insert.key, generation: i + 1, runtimeFile, tx, begin: item.begin,
          insert: insert.index, snapshot: snapshot.index, commit: item.commit }];
      });
    });
  }
  const runtimeCount = (kind, key) => runtimeEvents(diagnostics)
    .filter(event => event.kind === kind && event.key === key).length;

  async function advanceScheduler(target) {
    if (side === 'go') {
      setClock(clock, inputs.anchor + target);
      return;
    }
    const command = path.join(generation, 'advance-request');
    const receipt = path.join(generation, 'advance-complete');
    fs.writeFileSync(command + '.new', String(target));
    fs.renameSync(command + '.new', command);
    await until('Node native timers advance to ' + target, () => {
      if (!fs.existsSync(receipt)) return false;
      const ack = JSON.parse(fs.readFileSync(receipt, 'utf8'));
      if (ack.error) throw new Error(ack.error);
      return ack.target === target;
    });
    assert.equal(clockNow(clock), inputs.anchor + target);
  }

  async function start() {
    const nextSubscription = subscriptions + 1;
    generation = path.join(run, 'generation-' + (trace.generations.length + 1));
    fs.mkdirSync(generation);
    fs.symlinkSync('..' + path.sep + 'data', path.join(generation, 'data'), 'dir');
    diagnostics = path.join(generation, 'runtime.jsonl');
    trace.generations.push({ runtimeFile: path.relative(run, diagnostics) });
    const info = trace.generations.at(-1);
    const common = { run: generation, scoped: true, reuseDb: true, brokers: { local: local.port } };
    const holdAudit = scenario === 'audit-hold';
    const holdReservation = scenario === 'pre-reservation';
    const auditVisibility = scenario === 'ack-history' || holdAudit;
    if (auditVisibility) fs.copyFileSync(path.join(__dirname, 'audit-visibility.sql'), path.join(generation, 'audit-visibility.sql'));
    if (side === 'node-red') {
      const holdOracleAudit = holdAudit || (admissions.length > 0 && scenario !== 'two-valves-cancel-first');
      write(path.join(generation, 'trace-radio.json'), { url: radio.url, liveTimers: true, schedulerTie, holdTieWorker,
        holdAudit: holdOracleAudit, holdReservation, auditVisibility, heldAdmissions: admissions, uplinkProof });
      let child;
      const pending = startNodeRed({ ...common, threadpoolSize: 2, onSpawn: process => { child = process; },
        extraEnv: { LD_PRELOAD: inputs.oracleClockLib, OSI_TRACE_CLOCK_FILE: clock } });
      if (schedulerTie) {
        let startError;
        pending.catch(error => { startError = error; });
        try {
          await until('oracle smoke delay and production timer registrations', () => {
            if (startError) throw startError;
            return runtimeCount('smoke-start-delay', 'armed') &&
              runtimeCount('timer-registration', 'valve-clock-tick') &&
              runtimeCount('timer-registration', 'daily-schedule-0600');
          }, 10000);
          await advanceScheduler(2500);
        } catch (error) {
          child?.kill('SIGTERM');
          throw error;
        }
      }
      backend = await pending;
      const { nodeVersion, sqliteVersion, metadata } = backend.info;
      assert.equal(nodeVersion, '20.18.3');
      assert.equal(sqliteVersion, '3.44.2');
      assert.equal(metadata.nodeRed, '3.1.15');
      // The disposable copy uses a different loopback broker port. Check the
      // remaining flow config against the pinned source after undoing that edit.
      const source = JSON.parse(fs.readFileSync(path.join(ROOT, FLOWS)));
      const broker = source.find(node => node.type === 'mqtt-broker' && node.clientid === 'nodered');
      broker.port = String(local.port);
      assert.deepEqual(JSON.parse(fs.readFileSync(path.join(generation, 'flows.json'))), source);
      Object.assign(info, { nodeVersion, nodeRedVersion: metadata.nodeRed, sqliteVersion,
        nativeSqliteSha256: sha256File(metadata.nativePaths[0]) });
    } else {
      if (holdAudit) fs.writeFileSync(path.join(generation, 'hold-audit'), '');
      if (holdReservation) fs.writeFileSync(path.join(generation, 'hold-reservation'), '');
      if (holdTieWorker) fs.writeFileSync(path.join(generation, 'hold-tie-' + holdTieWorker), '');
      backend = await startCommand({ ...common, command: [inputs.binary], bootRunner: true,
        extraEnv: { CHIRPSTACK_API_URL: radio.url, OSI_EDGE_EVENT_TRACE: diagnostics,
          OSI_TRACE_CLOCK_FILE: clock, GOMAXPROCS: '2' } });
      assert(fs.existsSync(diagnostics), 'Go binary needs the eventtrace build tag');
    }
    await until('backend MQTT subscription', () => subscriptions >= nextSubscription);
    ingress = await startIngress(backend.http, emit);
    mark('backend-ready', String(trace.generations.length));
  }

  try {
    const db = path.join(run, 'data/db/farming.db');
    fs.mkdirSync(path.dirname(db), { recursive: true });
    fs.copyFileSync(inputs.caseFixture, db);
    trace.fixtureSha256 = sha256File(db);
    sql = observeSql(db, { concurrent: true, abortSnapshot: scenario === 'snapshot-abort' });
    trace.fixture.unlinkedBefore = sql.unlinked();
    if (scenario === 'ack-history') trace.fixture.history = { ...historyWindow,
      verifiedBefore: sql.historyFixtures(historyWindow.sensor, historyWindow.valve) };
    local = await startLocalBroker(uplinkProof ? {
      preConnect(_client, packet, done) {
        if (packet.clientId === 'nodered' && holdConnect) {
          assert(!resumeConnect, 'unexpected second reconnect while held');
          resumeConnect = () => done(null, true);
        } else done(null, true);
      },
    } : undefined);
    if (uplinkProof) {
      local.broker.on('connackSent', (packet, client) => {
        if (client.id !== 'nodered') return;
        const connection = connections.size + 1;
        connections.set(client, connection);
        // Give each connection a separate deterministic range for fresh IDs.
        // Aedes keeps the old IDs for outstanding packets across reconnect.
        client._nextId = 100 * connection;
        emit({ type: 'mqtt-session', id: 'connect', source: 'loopback-mqtt-broker', connection, sessionPresent: packet.sessionPresent });
      });
      local.broker.on('clientDisconnect', client => {
        if (connections.has(client)) {
          emit({ type: 'mqtt-session', id: 'disconnect', source: 'loopback-mqtt-broker', connection: connections.get(client) });
        }
      });
      const originalForward = local.broker.authorizeForward;
      const forwarded = new Set();
      local.broker.authorizeForward = function (client, packet) {
        const result = originalForward.call(this, client, packet);
        if (result && connections.has(client) && result.topic?.startsWith('application/synthetic-actuators-app/')) {
          // Aedes reconstructs retained packets with their original flags.
          // Set MQTT's DUP bit when it is actually retransmitting a packet.
          const key = result.brokerId + '/' + result.brokerCounter;
          const brokerDup = !!result.dup;
          if (result.messageId && forwarded.has(key)) result.dup = true;
          forwarded.add(key);
          recordDelivery('mqtt-forward', result, client, { brokerDup });
        }
        return result;
      };
      local.broker.on('ack', (packet, client) => recordDelivery('mqtt-puback', packet, client));
    }
    function recordDelivery(type, packet, client, extra) {
      if (!connections.has(client) || !packet?.topic?.startsWith('application/synthetic-actuators-app/')) return;
      const payload = JSON.parse(packet.payload.toString('utf8'));
      const id = payload.deduplicationId;
      if (typeof id !== 'string' || !id.startsWith('trace-valve-report-')) return;
      if (scenario === 'uplink-commit-exhaustion' && side === 'go' && type === 'mqtt-puback' && id === 'trace-valve-report-401') {
        const log = fs.readFileSync(path.join(generation, 'backend.log'), 'utf8');
        extra = { deadLetterVisible: log.includes('ERROR STREGA report dead letter') && log.includes('strega_report_dead_letters_total=1') };
      }
      emit({ type, id, source: 'loopback-mqtt-broker', connection: connections.get(client), topic: packet.topic,
        packetId: packet.messageId ?? null, dup: !!packet.dup, bytes: packet.payload.toString('base64'), ...extra });
    }
    local.broker.on('subscribe', (entries, client) => {
      if (client?.id === 'nodered' && entries.some(entry => entry.topic === UPLINK_SUBSCRIPTION)) subscriptions++;
    });
    // Aedes emits `publish` after fan-out. Record admission before sending
    // to any subscriber so the input can be ordered before its effects.
    const authorizePublish = local.broker.authorizePublish;
    local.broker.authorizePublish = function (client, packet, done) {
      return authorizePublish.call(this, client, packet, error => {
        if (!error) recordPacket(packet, client);
        done(error);
      });
    };
    function recordPacket(packet, client) {
      const payload = packet.payload.toString('utf8');
      emit({ type: client?.id === 'event-trace-driver' ? 'mqtt-input' : 'mqtt-publish',
        source: 'loopback-mqtt-broker', topic: packet.topic, payload,
        bytes: packet.payload.toString('base64'), qos: packet.qos, retain: packet.retain });
    }
    publisher = load('mqtt').connect('mqtt://127.0.0.1:' + local.port, {
      clientId: 'event-trace-driver', reconnectPeriod: 0, connectTimeout: 3000,
    });
    await once(publisher, 'connect');
    const publish = promisify(publisher.publish.bind(publisher));
    radio = await startRadio(run, emit, { recordReplies: true, recordFrames: schedulerTie });
    await start();

    const harness = {
      side, radio, sql, start, checkpoint, identities: trace.identities,
      advanceScheduler,
      clock: () => clockNow(clock),
      mqttEvents: () => events.filter(event => ['mqtt-forward', 'mqtt-puback', 'mqtt-session'].includes(event.type)),
      holdReconnect() { holdConnect = true; },
      allowReconnect() {
        holdConnect = false;
        resumeConnect?.();
        resumeConnect = undefined;
      },
      dropMQTT() { local.broker.clients.nodered.conn.destroy(); },
      publish: (topic, payload) => publish(topic, JSON.stringify(payload), { qos: 1 }),
      setClock(at) { setClock(clock, at); assert.equal(clockNow(clock), at); },
      releaseGate(gate) { fs.writeFileSync(path.join(generation, 'release-' + gate), ''); },
      logIncludes: marker => fs.readFileSync(path.join(generation, side === 'go' ? 'backend.log' : 'oracle.log'), 'utf8').includes(marker),
      backendLog: () => fs.readFileSync(path.join(generation, side === 'go' ? 'backend.log' : 'oracle.log'), 'utf8'),
      enqueues(device) {
        return events.filter(e => e.type === 'radio-effect' && e.effect.fn === 'enqueue' && e.effect.eui === device);
      },
      eventsAfter(marker) {
        drainWithoutEvent();
        const index = events.findLastIndex(e => e.id === marker || e.type === marker);
        assert(index >= 0, 'missing marker ' + marker);
        return events.slice(index + 1);
      },
      finding(name, data) { trace.findings[name] = data; },
      send: (stimulus, actor) => ingress.send(stimulus, actor ? authorization(actor) : token),
      async inspect(url) {
        const response = await request(backend.http, 'GET', url, undefined, { authorization: token });
        assert.equal(response.status, 200, url);
        return JSON.parse(response.raw.toString());
      },
      async finish(call) {
        await call.done;
        assert.ifError(call.error);
        assert(call.responded, 'product HTTP reply missing');
      },
      runtime: runtimeCount,
      runtimeEvents: () => runtimeEvents(diagnostics),
      waitRuntime: (kind, key, count = 1) => until(kind + ' ' + key,
        () => runtimeCount(kind, key) >= count, 3000),
      settle: () => backend.control.settle(),
      async tick(name) {
        mark('stimulus', 'timer-control', { name });
        try { await backend.control.timer(name); return {}; }
        catch (error) { return { error }; }
      },
      async publishHistory(first, last) {
        mark('stimulus', 'history-burst', { first, last });
        for (let index = first; index <= last; index++) {
          await publish(SENSOR_TOPIC, JSON.stringify(historyUplink(index, inputs.anchor)), { qos: 1 });
        }
      },
      async cut() {
        mark('stimulus', 'cut-open-process');
        const exited = once(backend.child, 'exit');
        assert(backend.child.kill('SIGKILL'), 'backend did not receive the cut');
        const [, signal] = await exited;
        assert.equal(signal, 'SIGKILL');
        await backend.stop();
        backend = null;
        await ingress.stop();
        ingress = null;
        mark('backend-exit', 'cut-open-process');
      },
      check(label, pass) { trace.assertions.push({ label, pass }); },
    };
    await cases[scenario](harness);
  } catch (error) {
    trace.error = error.stack;
  } finally {
    const cleanupErrors = [];
    for (const close of [
      () => { holdConnect = false; resumeConnect?.(); },
      () => {
        if (generation) {
          for (const gate of ['audit', 'reservation', ...admissions.map(id => 'writer-' + id), ...(holdTieWorker ? ['tie-' + holdTieWorker] : [])]) {
            fs.writeFileSync(path.join(generation, 'release-' + gate), '');
          }
        }
      },
      () => { if (radio?.held()) radio.cancelled() ? radio.abandon() : radio.release(); },
      () => backend?.stop(),
      () => ingress?.stop(),
      () => publisher && new Promise(resolve => publisher.end(true, resolve)),
      () => local?.close(),
      () => radio?.stop(),
      () => {
        drainWithoutEvent();
        trace.fixture.unlinkedAfter = sql?.unlinked();
        if (trace.fixture.history) trace.fixture.history.verifiedAfter = sql?.historyFixtures(historyWindow.sensor, historyWindow.valve);
        sql?.close();
      },
    ]) {
      try { await close(); } catch (error) { cleanupErrors.push(error.stack); }
    }
    trace.elapsedMs = Math.round(performance.now() - startTime);
    trace.reservationTransactions = side === 'node-red' ? reservationTransactions() : [];
    trace.replyVisibility = trace.generations.flatMap(({ runtimeFile }, index) =>
      runtimeEvents(path.join(run, runtimeFile)).flatMap((event, line) => event.kind === 'http-202-visible' ?
        [{ ...event, runtimeFile, generation: index + 1, line }] : []));
    if (cleanupErrors.length) trace.cleanupError = cleanupErrors;
    write(path.join(run, 'trace.json'), trace);
  }
  return trace;
}

const sides = ['node-red', 'go'];
const repetitions = 3;
const complete = trace => !trace.error && !trace.cleanupError;
const diff = (a, b, options) => complete(a) && complete(b) ? compareTraces(a, b, options) : null;

function onWire(trace) {
  const indices = trace.events.flatMap((e, i) => /^(radio|http|mqtt)-/.test(e.type) ? [i] : []);
  return { ...trace, events: indices.map(index => trace.events[index]), rawLocations: indices };
}

function auditComparison(oracle, candidate) {
  const positions = [oracle, candidate].map(trace => auditOrder(trace.events));
  const pair = [oracle, candidate].map((trace, index) => {
    const { reply202, actuatorLog } = positions[index].positions;
    const rawLocations = [reply202, actuatorLog].filter(i => i >= 0).sort((a, b) => a - b);
    return { ...trace, events: rawLocations.map(i => trace.events[i]), rawLocations };
  });
  return { oracle: positions[0], candidate: positions[1], comparison: diff(...pair, { raw: true }),
    visibleBeforeReply: [auditEvidence(oracle), auditEvidence(candidate)],
    ruling: 'allow the audit/reply ordering when both detached reads prove the accepted receipt and OPEN target',
    backfill: 'A Node-RED backfill pass between the reply and the audit insert may miss the row until a later pass' };
}

function compareRuns(traces, out) {
  const [oracle, candidate] = sides.map(side => traces.filter(trace => trace.side === side));
  const result = {
    runs: traces.map(({ side, pass, file, error, cleanupError, assertions, fixtureSha256, generations, findings, elapsedMs }) =>
      ({ side, pass, file, error, cleanupError, assertions, fixtureSha256, generations, findings, elapsedMs })),
    pair: oracle.map((expected, i) => ({
      pass: i + 1,
      raw: diff(expected, candidate[i], { raw: true }),
      comparison: diff(expected, candidate[i]),
      wire: diff(onWire(expected), onWire(candidate[i]), { raw: true }),
      auditOrder: expected.scenario === 'ack-history' ? auditComparison(expected, candidate[i]) : undefined,
      schedulerOutcome: SCHEDULER_CASES.includes(expected.scenario) && complete(expected) && complete(candidate[i])
        ? compareSchedulerOutcome(expected, candidate[i]) : undefined,
    })),
    repeat: Object.fromEntries([oracle, candidate].map(runs => [runs[0].side, runs.slice(1).map(run =>
      ({ pass: run.pass, raw: diff(runs[0], run, { raw: true }), comparison: diff(runs[0], run),
        schedulerOutcome: SCHEDULER_CASES.includes(run.scenario) && complete(runs[0]) && complete(run)
          ? compareSchedulerOutcome(runs[0], run) : undefined }))])),
    controls: [],
  };
  if (traces.every(complete)) {
    try { result.controls = measuredControls(oracle[0], candidate[0], out); }
    catch (error) { result.controlError = error.stack; }
  }
  const sameFixture = new Set(traces.map(trace => trace.fixtureSha256)).size === 1;
  const missingAuditProof = result.pair.some(pair => pair.auditOrder?.visibleBeforeReply.some(proof => !proof));
  const schedulerOutcomes = [...result.pair, ...Object.values(result.repeat).flat()].flatMap(item =>
    item.schedulerOutcome ? [item.schedulerOutcome.verdict] : []);
  if (!traces.every(complete) || !sameFixture || missingAuditProof || schedulerOutcomes.includes('incomplete') ||
      result.controlError || result.controls.some(control => !control.pass)) {
    result.exitCode = 2;
  } else if (traces[0].scenario === 'audit-hold') {
    result.exitCode = traces.every(trace => trace.assertions.length && trace.assertions.every(assertion => assertion.pass)) ? 0 : 1;
  } else if (schedulerOutcomes.includes('different') || result.pair.some(pair => pair.comparison.differences.length) ||
      Object.values(result.repeat).flat().some(repeat => repeat.comparison.differences.length) ||
      traces.some(trace => trace.assertions.some(assertion => !assertion.pass))) result.exitCode = 1;
  else result.exitCode = 0;
  return result;
}

async function main() {
  const [destination, binary, ...selected] = process.argv.slice(2);
  const requested = selected.length ? selected : Object.keys(cases);
  if (!destination || !binary || requested.some(name => !Object.hasOwn(cases, name)) ||
      new Set(requested).size !== requested.length) {
    throw new Error('usage: node paired.js NEW_OUTPUT_DIR GO_EVENTTRACE_BINARY [CASE ...]');
  }
  const auditHold = requested.includes('ack-history') || requested.includes('audit-hold');
  const names = ['snapshot-abort', ...(auditHold ? ['audit-hold'] : []),
    ...requested.filter(name => name !== 'snapshot-abort' && name !== 'audit-hold')];
  const out = path.resolve(destination);
  fs.mkdirSync(out);
  const receipt = { version: 2, oracleRef: PIN, head: git('rev-parse', 'HEAD'),
    candidateRef: process.env.OSI_TRACE_CANDIDATE_COMMIT, candidateControl: process.env.OSI_TRACE_CANDIDATE_CONTROL,
    command: process.argv, exitCode: 2, scenarios: {}, repetitions, parallelSides: 1, g2: 'open',
    openGates: ['independent rerun and review of the pinned evidence and successor changes',
      'linked dirty-key writes and selection; the fold is restricted to the unlinked fixture',
      'calendar/interval timer ordering on the frozen oracle and more boot histories',
      'valve uplink behind a linked history backlog, other crash points and lifecycle races',
      'remaining auth, policy, pending/cloud commands, sync workers, and full candidate G2 verification'] };
  const started = performance.now();
  try {
    const { oracleNode } = oracleExecutable();
    const oracleClockLib = process.env.OSI_TRACE_CLOCK_LIB;
    const inputManifest = process.env.OSI_TRACE_INPUTS;
    assert(oracleClockLib && inputManifest, 'use verify.sh to supply the native clock and offline input manifest');
    const inputs = { ...prepare(out, oracleNode, { nativeTimerProbe: names.some(name => SCHEDULER_CASES.includes(name)) }),
      binary: path.resolve(binary), oracleClockLib };
    const files = fs.readdirSync(__dirname).filter(name => /\.(js|sh|c|sql)$/.test(name));
    Object.assign(receipt, {
      fixtureSqlSha256: sha256File(FIXTURE),
      fixtureDbSha256: sha256File(inputs.fixtureDb), flowsSha256: sha256File(path.join(ROOT, FLOWS)),
      binarySha256: sha256File(inputs.binary), nodeSha256: sha256File(oracleNode),
      nativeClockSha256: sha256File(oracleClockLib), inputManifestSha256: sha256File(inputManifest),
      driverSha256: Object.fromEntries(files.map(name => [name, sha256File(path.join(__dirname, name))])),
    });
    process.env.OSI_ORACLE_NODE = inputs.oracleWrapper;
    process.env.OSI_ORACLE_NODE_REAL = oracleNode;
    const schedulerRuns = [];
    for (const name of names) {
      const dir = path.join(out, name);
      fs.mkdirSync(dir);
      const caseFixture = path.join(dir, 'fixture.db');
      const anchor = SCHEDULER_CASES.includes(name) ? schedulerBoot : fixedAnchor;
      fs.copyFileSync(inputs.fixtureDb, caseFixture);
      const seed = new DatabaseSync(caseFixture);
      try { seedScenario(seed, name, anchor); }
      finally { seed.close(); }
      const traces = [];
      for (let pass = 1; pass <= repetitions; pass++) {
        const order = pass % 2 ? sides : [...sides].reverse();
        for (const side of order) {
          const run = path.join(dir, side + '-' + pass);
          const trace = await runSide(side, run, name, { ...inputs, anchor, caseFixture,
            snapshotAbort: receipt.snapshotAbort, auditHoldProof: receipt.auditHoldProof,
            pass, file: path.relative(out, path.join(run, 'trace.json')) });
          traces.push(trace);
        }
      }
      const result = compareRuns(traces, dir);
      if (name === 'snapshot-abort') {
        if (traces.every(complete) && traces.every(trace => trace.findings.snapshotRollback)) {
          receipt.snapshotAbort = Object.fromEntries(sides.map(side => [side, traces.filter(trace => trace.side === side)
            .map(trace => ({ ...trace.findings.snapshotRollback, traceFile: trace.file }))]));
        } else {
          result.exitCode = 2;
        }
      }
      if (name === 'audit-hold' && result.exitCode === 0) {
        receipt.auditHoldProof = Object.fromEntries(sides.map(side => [side, traces.filter(trace => trace.side === side)
          .map(trace => ({ ...trace.findings.auditChronology, traceFile: trace.file }))]));
      }
      if (SCHEDULER_CASES.includes(name)) schedulerRuns.push(...traces);
      receipt.scenarios[name] = result;
      write(path.join(out, 'receipt.json'), receipt);
      console.log(name + ' exit=' + result.exitCode +
        ' pair-differences=' + JSON.stringify(result.pair.map(pair => pair.comparison?.differences.length)) +
        ' repeats=' + JSON.stringify(Object.fromEntries(Object.entries(result.repeat).map(([side, values]) =>
          [side, values.map(item => item.comparison?.differences.length)]))) +
        ' controls=' + JSON.stringify(result.controls.map(({ name, pass }) => ({ name, pass }))));
    }
    receipt.exitCode = Math.max(...Object.values(receipt.scenarios).map(result => result.exitCode));
    const reference = schedulerRuns.find(trace => trace.scenario === 'scheduler-tie-open-first' && trace.side === 'node-red');
    if (reference) {
      receipt.schedulerAcrossOrders = schedulerRuns.filter(trace => trace !== reference).map(trace => ({
        expected: reference.file, actual: trace.file,
        outcome: complete(reference) && complete(trace) ? compareSchedulerOutcome(reference, trace) : { verdict: 'incomplete' },
      }));
      if (receipt.schedulerAcrossOrders.some(pair => pair.outcome.verdict === 'incomplete')) receipt.exitCode = 2;
      else if (receipt.schedulerAcrossOrders.some(pair => pair.outcome.verdict === 'different')) receipt.exitCode = Math.max(receipt.exitCode, 1);
    }
  } catch (error) {
    receipt.error = error.stack;
    console.error(error.stack);
  } finally {
    receipt.elapsedMs = Math.round(performance.now() - started);
    write(path.join(out, 'receipt.json'), receipt);
  }
  process.exitCode = receipt.exitCode;
}

main().catch(error => { console.error(error.stack); process.exitCode = 2; });
