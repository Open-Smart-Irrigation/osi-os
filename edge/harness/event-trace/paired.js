#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { once } = require('node:events');
const { DatabaseSync } = require('node:sqlite');
const { createRequire } = require('node:module');
const { promisify } = require('node:util');
const { startNodeRed, startCommand, oracleExecutable } = require('../lib/backend');
const { startLocalBroker } = require('../lib/local-broker');
const { sha256File } = require('../lib/fixture');
const { ROOT, PIN, FLOWS, FIXTURE, git, write, prepare, authorization, until } = require('./inputs');
const { observeSql } = require('./sql-trace');
const { startIngress } = require('./http-ingress');
const { startRadio } = require('./radio');
const { firstTraceDifference, reorderEnqueue } = require('./compare');
const { cases, seedScenario, historyUplink, SENSOR_TOPIC, VALVE } = require('./scenarios');

const load = createRequire(path.join(ROOT, 'scripts/fixtures/release-smoke/package.json'));
const UPLINK_SUBSCRIPTION = 'application/+/device/+/event/up';

async function runSide(side, run, scenario, inputs) {
  fs.mkdirSync(run);
  const startTime = performance.now();
  const trace = { version: 1, side, scenario, anchor: inputs.anchor, startUnixMs: performance.timeOrigin + startTime,
    identities: {}, events: [],
    timeline: [], generations: [], assertions: [] };
  const { events } = trace;
  const token = authorization();
  let radio, backend, sql, ingress, local, publisher;
  let generation, subscriptions = 0;
  let diagnostics;

  function emit(event) {
    const first = events.length;
    sql?.drain(events);
    events.push(event);
    trace.timeline.push({ first, last: events.length - 1, elapsedMs: performance.now() - startTime });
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
  const runtimeCount = (kind, key) => runtimeEvents(diagnostics)
    .filter(event => event.kind === kind && event.key === key).length;

  async function start() {
    const nextSubscription = subscriptions + 1;
    generation = path.join(run, 'generation-' + (trace.generations.length + 1));
    fs.mkdirSync(generation);
    fs.symlinkSync('..' + path.sep + 'data', path.join(generation, 'data'), 'dir');
    diagnostics = path.join(generation, 'runtime.jsonl');
    trace.generations.push({ runtimeFile: path.relative(run, diagnostics) });
    const info = trace.generations.at(-1);
    const common = { run: generation, scoped: true, reuseDb: true, brokers: { local: local.port } };
    if (side === 'node-red') {
      write(path.join(generation, 'trace-radio.json'), { url: radio.url, liveTimers: true });
      backend = await startNodeRed({ ...common, threadpoolSize: 2 });
      const { nodeVersion, sqliteVersion, metadata } = backend.info;
      assert.equal(nodeVersion, '20.18.3');
      // The disposable copy uses a different loopback broker port. Check the
      // remaining flow config against the pinned source after undoing that edit.
      const source = JSON.parse(fs.readFileSync(path.join(ROOT, FLOWS)));
      const broker = source.find(node => node.type === 'mqtt-broker' && node.clientid === 'nodered');
      broker.port = String(local.port);
      assert.deepEqual(JSON.parse(fs.readFileSync(path.join(generation, 'flows.json'))), source);
      Object.assign(info, { nodeVersion, nodeRedVersion: metadata.nodeRed, sqliteVersion,
        nativeSqliteSha256: sha256File(metadata.nativePaths[0]) });
    } else {
      backend = await startCommand({ ...common, command: [inputs.binary], bootRunner: true,
        extraEnv: { CHIRPSTACK_API_URL: radio.url, OSI_EDGE_EVENT_TRACE: diagnostics, GOMAXPROCS: '2' } });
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
    sql = observeSql(db, { concurrent: true });
    local = await startLocalBroker();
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
    radio = await startRadio(run, emit, { recordReplies: true });
    await start();

    const harness = {
      side, radio, sql, start, checkpoint, identities: trace.identities,
      send: stimulus => ingress.send(stimulus, token),
      async finish(call) {
        await call.done;
        assert.ifError(call.error);
        assert(call.responded, 'product HTTP reply missing');
      },
      runtime: runtimeCount,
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
    harness.check('one open reached ChirpStack',
      events.filter(e => e.type === 'radio-arrival' && e.rpc === 'enqueue').length === 1);
  } catch (error) {
    trace.error = error.stack;
  } finally {
    const cleanupErrors = [];
    for (const close of [
      () => { if (radio?.held()) radio.cancelled() ? radio.abandon() : radio.release(); },
      () => backend?.stop(),
      () => ingress?.stop(),
      () => publisher && new Promise(resolve => publisher.end(true, resolve)),
      () => local?.close(),
      () => radio?.stop(),
      () => { sql?.drain(events); sql?.close(); },
    ]) {
      try { await close(); } catch (error) { cleanupErrors.push(error.stack); }
    }
    if (cleanupErrors.length) trace.cleanupError = cleanupErrors;
    write(path.join(run, 'trace.json'), trace);
  }
  return trace;
}

function compareRuns(traces, out) {
  const [oracle, oracleRepeat, candidate, candidateRepeat] = traces;
  const complete = trace => !trace.error && !trace.cleanupError;
  const diff = (a, b) => complete(a) && complete(b) ? firstTraceDifference(a, b) : null;
  const wire = trace => ({ ...trace, events: trace.events.filter(e => /^(radio|http|mqtt)-/.test(e.type)) });
  const results = {
    runs: traces.map(({ side, error, cleanupError, assertions, fixtureSha256, generations }) =>
      ({ side, error, cleanupError, assertions, fixtureSha256, generations })),
    difference: diff(oracle, candidate),
    wireDifference: diff(wire(oracle), wire(candidate)),
    repeat: { oracle: diff(oracle, oracleRepeat), candidate: diff(candidate, candidateRepeat) },
  };
  // Use a measured Go trace, so an unrelated oracle discrepancy cannot
  // satisfy the control. The cut case has no enqueue acknowledgement by design.
  if (candidate.scenario !== 'restart-open' && complete(candidate)) {
    const control = reorderEnqueue(candidate);
    if (control) {
      write(path.join(out, 'go-reordered.json'), control);
      results.negativeControl = firstTraceDifference(candidate, control);
    }
  }
  const controlRequired = candidate.scenario !== 'restart-open';
  const sameFixture = new Set(traces.map(trace => trace.fixtureSha256)).size === 1;
  if (!traces.every(complete) || !sameFixture || (controlRequired && !results.negativeControl)) results.exitCode = 2;
  else if (results.difference || Object.values(results.repeat).some(Boolean) ||
      traces.some(trace => trace.assertions.some(assertion => !assertion.pass))) results.exitCode = 1;
  else results.exitCode = 0;
  return results;
}

async function main() {
  const [destination, binary, ...selected] = process.argv.slice(2);
  const names = selected.length ? selected : Object.keys(cases);
  if (!destination || !binary || names.some(name => !Object.hasOwn(cases, name)) || new Set(names).size !== names.length) {
    throw new Error('usage: node paired.js NEW_OUTPUT_DIR GO_EVENTTRACE_BINARY [timer-cancel ack-history restart-open]');
  }
  const out = path.resolve(destination);
  fs.mkdirSync(out);
  const receipt = { version: 1, oracleRef: PIN, head: git('rev-parse', 'HEAD'),
    command: process.argv, exitCode: 2, scenarios: {} };
  try {
    const { oracleNode } = oracleExecutable();
    const inputs = { ...prepare(out, oracleNode), binary: path.resolve(binary), anchor: Date.now() };
    const files = fs.readdirSync(__dirname).filter(name => name.endsWith('.js'));
    Object.assign(receipt, {
      anchor: inputs.anchor, fixtureSqlSha256: sha256File(FIXTURE),
      fixtureDbSha256: sha256File(inputs.fixtureDb), flowsSha256: sha256File(path.join(ROOT, FLOWS)),
      binarySha256: sha256File(inputs.binary), nodeSha256: sha256File(oracleNode),
      driverSha256: Object.fromEntries(files.map(name => [name, sha256File(path.join(__dirname, name))])),
    });
    process.env.OSI_ORACLE_NODE = inputs.oracleWrapper;
    process.env.OSI_ORACLE_NODE_REAL = oracleNode;
    for (const name of names) {
      const dir = path.join(out, name);
      fs.mkdirSync(dir);
      const caseFixture = path.join(dir, 'fixture.db');
      fs.copyFileSync(inputs.fixtureDb, caseFixture);
      const seed = new DatabaseSync(caseFixture);
      try { seedScenario(seed, name, inputs.anchor); }
      finally { seed.close(); }
      const traces = [];
      for (const side of ['node-red', 'go']) {
        for (const pass of ['first', 'repeat']) {
          traces.push(await runSide(side, path.join(dir, side + '-' + pass), name, { ...inputs, caseFixture }));
        }
      }
      const result = compareRuns(traces, dir);
      receipt.scenarios[name] = result;
      write(path.join(out, 'receipt.json'), receipt);
      console.log(name + ' exit=' + result.exitCode +
        ' pair=' + (result.difference?.index ?? 'none') +
        ' repeats=' + JSON.stringify(Object.fromEntries(Object.entries(result.repeat).map(([side, diff]) => [side, diff?.index ?? null]))) +
        ' control=' + (result.negativeControl?.index ?? 'none'));
    }
    receipt.exitCode = Math.max(...Object.values(receipt.scenarios).map(result => result.exitCode));
  } catch (error) {
    receipt.error = error.stack;
    console.error(error.stack);
  } finally {
    write(path.join(out, 'receipt.json'), receipt);
  }
  process.exitCode = receipt.exitCode;
}

main().catch(error => { console.error(error.stack); process.exitCode = 2; });
