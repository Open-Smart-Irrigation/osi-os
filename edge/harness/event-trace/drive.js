#!/usr/bin/env node
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { createHmac } = require('node:crypto');
const { DatabaseSync } = require('node:sqlite');
const { setTimeout: sleep } = require('node:timers/promises');
const { startNodeRed, startCommand, oracleExecutable, SHARED_ENV } = require('../lib/backend');
const { sha256File } = require('../lib/fixture');
const { observeSql } = require('./sql-trace');
const { startIngress } = require('./http-ingress');
const { startRadio } = require('./radio');
const { firstTraceDifference } = require('./compare');

const ROOT = path.resolve(__dirname, '../../..');
const PIN = '7f6fd15b9257faf396e1a50ef006e90b20a284d3';
const PAYLOAD = 'conf/full_raspberrypi_bcm27xx_bcm2712/files';
const FLOWS = PAYLOAD + '/usr/share/flows.json';
const FIXTURE = path.join(__dirname, 'fixture.sql');
const EUI = 'A840410000000001';
const CANCEL = '/api/v1/valves/' + EUI + '/cancel';
const OPEN = { id: 'timed-open', path: '/api/valve/' + EUI, body: { action: 'OPEN_FOR_DURATION', duration_minutes: 2 } };
const DURING = { id: 'concurrent-cancel', path: CANCEL, body: {} };
const AFTER = { id: 'cancel-after-recovery', path: CANCEL, body: {} };
const HELD = 'timed-open/enqueue-reply';

const git = (...args) => execFileSync('git', args, { cwd: ROOT, encoding: 'utf8' }).trim();
const write = (file, value) => fs.writeFileSync(file, JSON.stringify(value, null, 2) + '\n');
const shellQuote = value => "'" + value.replaceAll("'", "'\\''") + "'";

function prepare(out, oracleNode) {
  git('diff', '--exit-code', PIN, '--', PAYLOAD, 'database', 'scripts/build-seed-db.js',
    'scripts/fixtures/release-smoke', '.github/workflows/release-smoke.yml',
    'feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js');
  const fixtureDb = path.join(out, 'fixture.db');
  execFileSync(process.execPath, ['scripts/build-seed-db.js', '--out', fixtureDb], { cwd: ROOT });
  const db = new DatabaseSync(fixtureDb);
  try { db.exec('PRAGMA foreign_keys=ON; BEGIN; ' + fs.readFileSync(FIXTURE, 'utf8') + ' COMMIT;'); }
  finally { db.close(); }
  const oracleWrapper = path.join(out, 'oracle-node');
  const preload = path.join(__dirname, 'oracle-preload.js');
  fs.writeFileSync(oracleWrapper, `#!/bin/sh\nexec ${shellQuote(oracleNode)} --require ${shellQuote(preload)} "$@"\n`, { mode: 0o700 });
  return { fixtureDb, oracleWrapper };
}

function authorization() {
  const payload = Buffer.from(JSON.stringify({
    userId: 110, username: 'trace-operator', iat: 1700000000000, exp: 4102444800000,
  })).toString('base64url');
  const signature = createHmac('sha256', SHARED_ENV.AUTH_TOKEN_SECRET).update(payload).digest('base64url');
  return 'Bearer ' + payload + '.' + signature;
}

async function until(label, predicate, timeout = 5000) {
  const deadline = performance.now() + timeout;
  do {
    if (predicate()) return;
    await sleep(10);
  } while (performance.now() < deadline);
  throw new Error('timed out waiting for ' + label);
}

async function runSide(side, run, inputs) {
  fs.mkdirSync(run);
  const events = [];
  const trace = {
    side,
    evidence: {
      productionScheduledValveTimersDuringHistory: false,
      productionAcceptanceRetry: 'unobserved',
      internalTimerWakeOrder: 'absent',
      internalContinuationOrder: 'absent',
      internalAdmissionOrder: 'absent',
    },
    forwarderOverlap: false,
    identities: {},
    events,
  };
  let radio, backend, sql, ingress;
  function emit(event) {
    sql?.drain(events);
    events.push(event);
  }
  function checkpoint(id, facts = {}) {
    emit({ id, type: 'checkpoint', source: 'driver', state: sql.state(), queue: radio.queue(EUI), ...facts });
  }
  try {
    radio = await startRadio(run, emit);
    if (side === 'node-red') {
      fs.mkdirSync(path.join(run, 'data/db'), { recursive: true });
      fs.copyFileSync(inputs.fixtureDb, path.join(run, 'data/db/farming.db'));
      write(path.join(run, 'trace-radio.json'), { url: radio.url });
      backend = await startNodeRed({ run, scoped: true, reuseDb: true });
      const { nodeVersion, sqliteVersion, metadata } = backend.info;
      assert.equal(nodeVersion, '20.18.3');
      assert.equal(sha256File(path.join(run, 'flows.json')), inputs.flowsSha256);
      Object.assign(trace.evidence, {
        nodeVersion, nodeRedVersion: metadata.nodeRed, sqliteVersion,
        nativeSqliteSha256: sha256File(metadata.nativePaths[0]),
        startupInjects: JSON.parse(fs.readFileSync(path.join(run, 'startup-injects.json'), 'utf8')),
        timerMode: 'release-smoke pauses inject timers after startup',
      });
    } else {
      backend = await startCommand({ run, command: [inputs.binary], fixtureDb: inputs.fixtureDb,
        scoped: true, bootRunner: true, extraEnv: { CHIRPSTACK_API_URL: radio.url } });
      trace.evidence.timerMode = 'OSI_EDGE_TEST_HOOKS disables production periodic workers';
    }
    sql = observeSql(backend.db);
    ingress = await startIngress(backend.http, emit);
    const token = authorization();
    const send = stimulus => ingress.send(stimulus, token);
    const finish = async call => {
      await call.done;
      if (call.error) throw call.error;
      assert(call.responded, 'missing product response');
    };

    checkpoint('before-stimuli');
    // The existing stand-in injects a single failed flush while leaving the
    // accepted frame queued. The later cancel retries against the same frame.
    write(path.join(run, 'radio-fault.json'), {
      id: DURING.id, faults: [{ rpc: 'flushQueue', eui: EUI, code: 14, details: 'synthetic flush unavailable' }],
    });
    radio.arm(HELD, 'enqueue', EUI);
    const open = send(OPEN);
    await until(HELD, () => radio.held() || open.responded || open.error);
    assert(radio.held(), 'timed open must reach the held enqueue reply');
    const expectations = sql.state();
    assert.equal(expectations.length, 1);
    const [expectation] = expectations;
    const queue = radio.queue(EUI);
    assert.equal(expectation?.phase, 'ATTEMPTED');
    assert.equal(queue.length, 1);
    trace.identities[`${OPEN.id}/expectation`] = expectation.expectation_id;
    trace.identities[`${OPEN.id}/receipt`] = queue[0];
    checkpoint('open-held');

    const cancel = send(DURING);
    await until(DURING.id + ' forwarding', () => cancel.forwarded || cancel.error);
    assert(open.arrived && cancel.arrived && open.forwarded && cancel.forwarded &&
      !open.responded && !cancel.responded && radio.held(),
      'both HTTP exchanges must be in flight at the forwarder with the enqueue reply still held');
    assert.ifError(open.error);
    assert.ifError(cancel.error);
    trace.forwarderOverlap = true;
    checkpoint('forwarder-overlap', { inFlight: [OPEN.id, DURING.id], heldReply: HELD });
    radio.release();

    await Promise.all([finish(open), finish(cancel)]);
    assert(events.some(event => event.type === 'radio-effect' && event.effect.fn === 'flush' &&
      event.effect.injectedFault?.code === 14), 'concurrent cancel must exercise the failed flush');
    assert.equal(sql.state()[0]?.phase, 'ATTEMPTED');
    assert.equal(radio.queue(EUI).length, 1);
    checkpoint('acceptance-blocked');
    emit({ id: 'remove-acceptance-write-fault', type: 'stimulus', source: 'driver' });
    sql.clearFault();
    await until('committed acceptance recovery', () => sql.state()[0]?.phase === 'ACCEPTED');
    assert.equal(sql.state()[0].queue_id, radio.queue(EUI)[0], 'recovery must persist the held enqueue receipt');
    trace.evidence.productionAcceptanceRetry = 'observed via committed ATTEMPTED → ACCEPTED after both HTTP responses';
    checkpoint('acceptance-recovered');

    await finish(send(AFTER));
    await backend.control.settle();
    checkpoint('settled');
    assert.equal(sql.state()[0]?.reconciliation_state, 'CANCELLED');
    assert.deepEqual(radio.queue(EUI), []);
    assert.equal(events.filter(event => event.type === 'radio-arrival' && event.rpc === 'enqueue').length, 1,
      'acceptance recovery must not enqueue a second frame');
  } catch (error) {
    trace.error = error.stack;
  } finally {
    const cleanupErrors = [];
    for (const close of [
      () => { if (radio?.held()) radio.release(); },
      () => backend?.stop(),
      () => ingress?.stop(),
      () => radio?.stop(),
      () => sql?.close(),
    ]) {
      try { await close(); } catch (error) { cleanupErrors.push(error.stack); }
    }
    if (cleanupErrors.length) trace.cleanupError = cleanupErrors;
    write(path.join(run, 'trace.json'), trace);
  }
  return trace;
}

async function main() {
  const args = process.argv.slice(2);
  if (args.length !== 2) throw new Error('usage: node drive.js NEW_OUTPUT_DIR GO_BINARY');
  const [out, binary] = args.map(arg => path.resolve(arg));
  fs.mkdirSync(out);
  const receipt = { oracleRef: PIN, head: git('rev-parse', 'HEAD'), exitCode: 2, command: process.argv };
  try {
    const { oracleNode } = oracleExecutable();
    const driverFiles = fs.readdirSync(__dirname).filter(name => name.endsWith('.js'));
    Object.assign(receipt, {
      flowsSha256: sha256File(path.join(ROOT, FLOWS)),
      fixtureSqlSha256: sha256File(FIXTURE),
      driverSha256: Object.fromEntries(driverFiles.map(name => [name, sha256File(path.join(__dirname, name))])),
      binarySha256: sha256File(binary),
      nodeSha256: sha256File(oracleNode),
    });
    const inputs = { ...prepare(out, oracleNode), binary, flowsSha256: receipt.flowsSha256 };
    receipt.fixtureDbSha256 = sha256File(inputs.fixtureDb);
    process.env.OSI_ORACLE_NODE = inputs.oracleWrapper;
    process.env.OSI_ORACLE_NODE_REAL = oracleNode;
    const traces = [];
    for (const side of ['node-red', 'go']) {
      for (const pass of ['first', 'repeat']) {
        traces.push(await runSide(side, path.join(out, side + '-' + pass), inputs));
      }
    }
    const [oracle, oracleRepeat, candidate, candidateRepeat] = traces;
    receipt.evidence = traces.map(({ side, forwarderOverlap, evidence, error, cleanupError }) =>
      ({ side, forwarderOverlap, evidence, error, cleanupError }));
    receipt.difference = firstTraceDifference(oracle, candidate);
    receipt.repeat = {
      oracle: firstTraceDifference(oracle, oracleRepeat),
      candidate: firstTraceDifference(candidate, candidateRepeat),
    };
    const swapped = structuredClone(oracle.events);
    const enqueue = swapped.findIndex(event => event.type === 'radio-arrival' && event.rpc === 'enqueue');
    const flush = swapped.findIndex(event => event.type === 'radio-arrival' && event.rpc === 'flushQueue');
    if (enqueue >= 0 && flush > enqueue) {
      [swapped[enqueue], swapped[flush]] = [swapped[flush], swapped[enqueue]];
      const control = { events: swapped, identities: oracle.identities };
      write(path.join(out, 'swapped.json'), control);
      receipt.negativeControl = firstTraceDifference(oracle, control);
    }
    if (traces.some(trace => trace.error || trace.cleanupError || !trace.forwarderOverlap) ||
        receipt.negativeControl?.index !== enqueue) return;
    receipt.exitCode = receipt.difference || receipt.repeat.oracle || receipt.repeat.candidate ? 1 : 0;
  } catch (error) {
    receipt.error = error.stack;
  } finally {
    write(path.join(out, 'receipt.json'), receipt);
    console.log(JSON.stringify(receipt, null, 2));
    process.exitCode = receipt.exitCode;
  }
}

main().catch(error => { console.error(error); process.exitCode = 2; });
