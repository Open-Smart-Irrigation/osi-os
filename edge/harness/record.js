#!/usr/bin/env node
'use strict';
// T1 recorder and replayer.
//   node edge/harness/record.js --out DIR [--scoped] SCENARIO.json...
//       boots the Node-RED oracle, snapshots fixture.db, runs the scenarios in
//       order, writes DIR/cassette.json and DIR/fixture.db.
//   node edge/harness/record.js --replay CASSETTE_DIR --out DIR [--backend-cmd "BIN ARGS"]
//       runs the same scenarios against a fresh Node-RED (default) or against
//       a command-line backend (BACKEND-CONTRACT.md) started on a copy of the
//       cassette's fixture.db, then compares. --init-env gives the command
//       backend the osi-edge init's environment (lib/backend.js initEnv).
// A 2xx answer from /api/system/reboot, in either mode, kills the backend
// and writes nothing: no cassette, fixture or compare.json
// (lib/reboot-guard.js).
const fs = require('node:fs'), path = require('node:path'), crypto = require('node:crypto');
const { execSync } = require('node:child_process');
const { startNodeRed, startCommand } = require('./lib/backend');
const { runScenario, makeExpander, expandDeep } = require('./lib/run');
const { compare } = require('./lib/compare');
const { stagedFixture, discardStaged, commitRecording, checkReplayFixture } = require('./lib/fixture');
const cloudHttpServer = require('./lib/cloud-http');
const { refuseRebootStep, RebootAccepted } = require('./lib/reboot-guard');
const { checkDailyScheduleRecording } = require('./lib/daily-guard');
const { isUnlinkedCloudConnect } = require('./lib/cloud-unlinked');
const { checkScenario } = require('./lib/host-fs');
const ROOT = path.resolve(__dirname, '../..');
const sha = (f) => crypto.createHash('sha256').update(fs.readFileSync(f)).digest('hex');

function args(argv) {
  const o = { scenarios: [], scoped: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--out') o.out = path.resolve(argv[++i]);
    else if (a === '--replay') o.replay = path.resolve(argv[++i]);
    else if (a === '--backend-cmd') o.cmd = argv[++i].split(/\s+/).filter(Boolean);
    else if (a === '--scoped') o.scoped = true;
    else if (a === '--init-env') o.initEnv = true;
    else if (a === '--ignore') o.ignore = argv[++i].split(',');
    else o.scenarios.push(path.resolve(a));
  }
  if (!o.out) throw new Error('--out is required');
  return o;
}

async function main() {
  const o = args(process.argv.slice(2));
  fs.mkdirSync(o.out, { recursive: true });
  const run = path.join(o.out, 'run');
  fs.rmSync(run, { recursive: true, force: true }); fs.mkdirSync(run, { recursive: true });
  let scenarios, expected = null, fixtureDb = null;
  if (o.replay) {
    expected = JSON.parse(fs.readFileSync(path.join(o.replay, 'cassette.json'), 'utf8'));
    scenarios = expected.scenarios;
    o.scoped = expected.meta.scoped;
    fixtureDb = path.join(o.replay, 'fixture.db');
    const integrity = checkReplayFixture(o.replay, expected.meta);
    if (!integrity.ok) {
      console.error('REFUSED replay:', integrity.reason);
      process.exitCode = 2;
      return;
    }
    if (integrity.warning) console.warn('WARNING', integrity.warning);
    const dailyCheck = checkDailyScheduleRecording(expected);
    if (!dailyCheck.ok) {
      console.error('REFUSED replay:', dailyCheck.reason);
      process.exitCode = 2;
      return;
    }
  } else scenarios = o.scenarios.map((f) => ({ file: path.relative(ROOT, f), ...JSON.parse(fs.readFileSync(f, 'utf8')) }));
  scenarios.forEach(checkScenario);
  const started = Date.now();
  // Anchor for scenario date tokens and date normalisation: the run's start
  // instant, or the faked day set for a day-independence replay.
  const anchorMs = process.env.OSI_T1_ANCHOR_DAY
    ? (Number.isFinite(Date.parse(process.env.OSI_T1_ANCHOR_DAY + 'T00:00:00Z'))
      ? Date.parse(process.env.OSI_T1_ANCHOR_DAY + 'T00:00:00Z')
      : (() => { throw new Error('bad OSI_T1_ANCHOR_DAY: ' + process.env.OSI_T1_ANCHOR_DAY); })())
    : started;
  const anchorDay = new Date(Math.floor(anchorMs / 86400000) * 86400000).toISOString().slice(0, 10);
  const cloud = scenarios.some((s) => s.cloud === true);
  const cloudConnect = scenarios.find((s) => s.cloudConnect)?.cloudConnect;
  const cloudUnlinked = isUnlinkedCloudConnect(cloudConnect);
  if (cloudConnect && (!cloud || scenarios.length !== 1)) throw new Error('cloudConnect requires one cloud scenario');
  // One process boots on one host state (lib/host-fs.js).
  const host = scenarios.find((s) => s.host !== undefined)?.host;
  if (host && scenarios.length !== 1) throw new Error('a scenario with a "host" object runs alone');
  cloudHttpServer.checkScenarios(scenarios, (v) => expandDeep(v, makeExpander(anchorMs)));
  // A replay listens on the recording's port: the URL sits in compared rows.
  const wantsCloudHttp = scenarios.some((s) => s.cloudHttp === true);
  if (wantsCloudHttp && o.cmd) cloudHttpServer.requireLoopbackOnly();
  // Read before the stand-in listens: a missing counter must not leave it open.
  const outbound = wantsCloudHttp && o.cmd ? cloudHttpServer.outboundCounters() : null;
  const cloudHttp = wantsCloudHttp ? await cloudHttpServer.start({ port: expected?.meta.cloudHttpPort }) : undefined;
  const extraEnv = cloudHttp ? cloudHttpServer.env(cloudHttp.url) : {};
  const start = (reuseDb) => (o.cmd ? startCommand({ run, command: o.cmd, fixtureDb, scoped: o.scoped, cloud, cloudConnect, host, useInitEnv: o.initEnv, extraEnv, reuseDb })
    : startNodeRed({ run, scoped: o.scoped, cloud, cloudConnect, host, extraEnv, reuseDb }));
  let backend;
  try {
    backend = await start(false);
  } catch (error) {
    await cloudHttp?.stop();
    throw error;
  }
  const out = { meta: {}, scenarios, steps: [] };
  // The oracle's fixture is staged and only replaces fixture.db when the
  // cassette is written, so a refused recording keeps the old pair.
  const staged = backend.name === 'node-red' ? stagedFixture(o.out).staged : null;
  let refused = null;
  // The oracle's log ends with its process, so it is read before each stop.
  const collectLogs = async () => {
    if (!backend.control.logs) return;
    const logs = await backend.control.logs();
    out.errors = [...(out.errors || []), ...logs.filter((l) => l.level === 'error')];
    if (cloudHttp) out.netRefused = [...(out.netRefused || []), ...logs.filter((l) => l.level === 'NET_REFUSED').map((l) => l.msg)];
  };
  const restart = async () => {
    await collectLogs();
    const old = backend;
    backend = null; // nothing left to stop if the new process does not start
    await old.stop();
    for (const f of ['oracle.log', 'backend.log']) if (fs.existsSync(path.join(run, f))) fs.renameSync(path.join(run, f), path.join(run, 'before-restart-' + f));
    // The oracle links its modules here at every start and stops on a leftover.
    fs.rmSync(path.join(run, 'node_modules'), { recursive: true, force: true });
    backend = await start(true);
    return backend;
  };
  try {
    if (cloud) await backend.control.cloud(cloudUnlinked ? 'unlinked' : 'connected');
    if (staged) {
      await backend.control.settle();
      discardStaged(o.out);
      await backend.control.backup(staged);
    }
    let cloudSeen = 0;
    for (const sc of scenarios) {
      const steps = sc.steps.map((s) => ({ ...s, id: sc.name + '/' + s.id }));
      const onRadio = armRadioFaults(run, steps);
      const onStep = (record) => {
        refuseRebootStep(record, () => backend.child.kill('SIGKILL'));
        onRadio?.(record);
      };
      const r = await runScenario(backend, { ...sc, steps }, { cloudSeen, onStep, anchorMs, cloudHttp, restart });
      cloudSeen = r.cloudSeen;
      out.steps.push(...r.steps); out.finalSchema = r.finalSchema;
    }
    if (cloud && cloudUnlinked) await backend.control.cloud('no-dial');
    await collectLogs();
  } catch (error) {
    if (!(error instanceof RebootAccepted)) throw error;
    refused = error.message;
  } finally {
    if (refused) await new Promise((r) => backend.child.exitCode !== null || backend.child.signalCode !== null ? r() : backend.child.once('exit', r));
    try { await backend?.stop(); } finally {
      // Judged only now: a request or a dial during shutdown counts too.
      const problems = [...(await cloudHttp?.stop() || []), ...(outbound ? cloudHttpServer.outboundSince(outbound) : [])];
      if (problems.length) out.cloudHttpProblems = problems;
    }
  }
  if (refused) {
    discardStaged(o.out);
    console.error('REFUSED', refused + '; backend killed, nothing written');
    process.exitCode = 2;
    return;
  }
  // The oracle reached for a host outside loopback, or a recording's cloud
  // script did not match what 0.9 asked for: neither is a usable run.
  const badCloud = [...(out.netRefused || []).map((m) => 'non-loopback destination ' + m),
    ...(expected ? [] : out.cloudHttpProblems || [])];
  if (badCloud.length) {
    for (const m of badCloud) console.error('REFUSED cloudHttp:', m);
    discardStaged(o.out);
    process.exitCode = 2;
    return;
  }
  const flows = path.join(ROOT, 'conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json');
  out.meta = { backend: backend.name, recordedAt: new Date().toISOString(), anchorDay, anchorMs, ...(cloudHttp && { cloudHttpPort: cloudHttp.port }), seconds: (Date.now() - started) / 1000, scoped: o.scoped,
    gitHead: execSync('git rev-parse HEAD', { cwd: ROOT, encoding: 'utf8' }).trim(), flowsSha256: sha(flows),
    fixtureSha256: staged && fs.existsSync(staged) ? sha(staged) : (fixtureDb ? sha(fixtureDb) : null),
    node: process.versions.node, nodeRed: backend.info ? backend.info.metadata.nodeRed : undefined,
    oracleNode: backend.info ? backend.info.nodeVersion : undefined, oracleSqlite: backend.info ? backend.info.sqliteVersion : undefined };
  // A setup SQL step that fails on the oracle tests nothing (both sides would
  // fail alike); refuse the recording unless the step says it expects that.
  const badSetup = expected ? [] : out.steps.filter((st, i) => st.kind === 'sql' && st.error
    && !scenarios.flatMap((sc) => sc.steps)[i]?.expectSqlError);
  if (badSetup.length) {
    for (const st of badSetup) console.error('REFUSED setup SQL failed:', st.id, st.error);
    discardStaged(o.out);
    process.exitCode = 2;
    return;
  }
  if (!expected) {
    const dailyCheck = checkDailyScheduleRecording(out);
    if (!dailyCheck.ok) {
      console.error('REFUSED', dailyCheck.reason);
      discardStaged(o.out);
      process.exitCode = 2;
      return;
    }
  }
  commitRecording(o.out, JSON.stringify(out, null, 1) + '\n');
  console.log('RECORDED', out.steps.length, 'steps in', out.meta.seconds.toFixed(1), 's ->', o.out);
  if (expected) {
    const c = compare(expected, out, { ignore: o.ignore || [] });
    fs.writeFileSync(path.join(o.out, 'compare.json'), JSON.stringify(c, null, 1) + '\n');
    for (const r of c.results) console.log(r.pass ? 'PASS' : 'FAIL', r.id, r.pass ? '' : JSON.stringify(r.failures).slice(0, 600));
    console.log(`T1 ${c.pass ? 'GREEN' : 'RED'} ${c.passed}/${c.total}`);
    process.exitCode = c.pass ? 0 : 1;
  }
}

// Both stand-ins receive the run directory as TMPDIR. Arm the next request
// only after the previous step has settled and its radio calls were captured.
function armRadioFaults(run, steps) {
  if (!steps.some((step) => step.radioFault)) return undefined;
  const file = path.join(run, 'radio-fault.json');
  let index = 0;
  function arm() {
    const step = steps[index];
    if (step?.radioFault) {
      if (!(step.http || step.timer || step.uplink) || !Array.isArray(step.radioFault) || !step.radioFault.length) {
        throw new Error('radioFault requires an HTTP, timer or uplink step and a nonempty fault array: ' + step.id);
      }
      fs.writeFileSync(file + '.next', JSON.stringify({ id: step.id, faults: step.radioFault }), { mode: 0o600 });
      fs.renameSync(file + '.next', file);
    } else {
      fs.rmSync(file, { force: true });
    }
  }
  arm();
  return (record) => {
    const calls = (record.radio || []).filter((call) => call.injectedFault);
    for (const fault of steps[index].radioFault || []) {
      const fn = fault.rpc === 'flushQueue' ? 'flush' : fault.rpc;
      const index = calls.findIndex((call) => call.fn === fn && call.eui === fault.eui);
      if (index === -1) {
        // Capture the missing RPC as a step difference during replay.
        record.error = 'expected radio fault was not consumed: ' + fault.rpc + ' ' + fault.eui;
      }
      else calls.splice(index, 1);
    }
    index++;
    arm();
  };
}

main().catch((e) => { console.error(e && e.stack || e); process.exitCode = 2; });
