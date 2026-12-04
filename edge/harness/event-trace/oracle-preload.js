'use strict';

// startNodeRed starts the version-pinned executable in a clean environment.
// Only the actual oracle launch has a scratch directory and readiness path.
if (process.env.OSI_ORACLE_READY_FILE) {
  const fs = require('node:fs');
  const path = require('node:path');
  const run = process.env.OSI_SMOKE_RUN;
  const standin = require('../chirpstack-standin');
  const options = JSON.parse(fs.readFileSync(path.join(run, 'trace-radio.json'), 'utf8'));
  const { url, liveTimers } = options;
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(url)) throw new Error('expected a loopback radio boundary');
  // Repoint only the outer stand-in. The test still starts the normal oracle,
  // actual RED flow runtime and its native SQLite addon.
  standin.start = async () => ({ url, env: standin.ENV, stop: async () => {} });

  const observationFile = require.resolve('../../../scripts/fixtures/release-smoke/observation');
  const observation = require(observationFile);
  const injections = [];
  const diagnostics = path.join(run, 'runtime.jsonl');
  const record = (kind, key, fields) => {
    if (liveTimers) {
      const monoMs = Number(process.hrtime.bigint() / 1000000n);
      fs.appendFileSync(diagnostics, JSON.stringify({ kind, key, wallMs: Date.now(), monoMs, ...fields }) + '\n');
    }
  };
  const probes = liveTimers ? require('./oracle-observe').observeOracle(run, record, options) : null;
  const observe = probes ? probes.observation(observationFile) : observation.observe;
  observation.observe = (RED, state) => {
    probes?.schedulerBoot();
    RED.hooks.add('onSend.eventTraceBoot', (sends, next) => {
      const source = sends[0]?.source;
      if (source?.node.type === 'inject') {
        if (liveTimers) record('timer-send', source.id);
        else injections.push(source.id);
      }
      const msg = sends[0]?.msg;
      if (liveTimers && source?.node.type === 'mqtt in' && msg?.topic) {
        record('mqtt-receipt', msg.topic);
      }
      const held = options.holdTieWorker;
      const heldInject = held === 'daily-schedule-0600' ? '4b7b6d3b8d1f0d31' : held;
      if (held && source?.node.type === 'inject' && source.id === heldInject) {
        const release = path.join(run, 'release-tie-' + held);
        const { hostNow } = require('./clock');
        const buffer = new Int32Array(new SharedArrayBuffer(4));
        const deadline = hostNow() + 10000;
        record('tie-' + held + '-wait', held);
        void (async () => {
          while (!fs.existsSync(release)) {
            if (hostNow() >= deadline) {
              next(new Error('event trace timer gate timed out: ' + held));
              return;
            }
            await Atomics.waitAsync(buffer, 0, 0, 5).value;
          }
          next();
        })();
        return;
      }
      next();
    });
    if (liveTimers) {
      RED.hooks.add('onReceive.eventTrace', event => {
        if (event.destination.node.type === 'function') record('flow-receive', event.destination.node.id);
      });
      RED.hooks.add('onComplete.eventTrace', event => {
        if (event.node.node.type === 'function') record('flow-complete', event.node.node.id);
      });
    }
    return observe(RED, state);
  };
  const pauseInjectTimers = observation.pauseInjectTimers;
  observation.pauseInjectTimers = (RED, flows) => {
    if (liveTimers) return;
    pauseInjectTimers(RED, flows);
    fs.writeFileSync(path.join(run, 'startup-injects.json'), JSON.stringify(injections) + '\n');
  };
}
