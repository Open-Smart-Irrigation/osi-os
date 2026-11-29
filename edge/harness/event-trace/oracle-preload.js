'use strict';

// startNodeRed starts the version-pinned executable in a clean environment.
// Only the actual oracle launch has a scratch directory and readiness path.
if (process.env.OSI_ORACLE_READY_FILE) {
  const fs = require('node:fs');
  const path = require('node:path');
  const run = process.env.OSI_SMOKE_RUN;
  const standin = require('../chirpstack-standin');
  const { url } = JSON.parse(fs.readFileSync(path.join(run, 'trace-radio.json'), 'utf8'));
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(url)) throw new Error('expected a loopback radio boundary');
  // Repoint only the outer stand-in. The test still starts the normal oracle,
  // actual RED flow runtime and its native SQLite addon.
  standin.start = async () => ({ url, env: standin.ENV, stop: async () => {} });

  const observation = require('../../../scripts/fixtures/release-smoke/observation');
  const observe = observation.observe;
  const injections = [];
  observation.observe = (RED, state) => {
    RED.hooks.add('onSend.eventTraceBoot', sends => {
      const source = sends[0]?.source;
      if (source?.node.type === 'inject') injections.push(source.id);
    });
    return observe(RED, state);
  };
  const pauseInjectTimers = observation.pauseInjectTimers;
  observation.pauseInjectTimers = (RED, flows) => {
    pauseInjectTimers(RED, flows);
    fs.writeFileSync(path.join(run, 'startup-injects.json'), JSON.stringify(injections) + '\n');
  };
}
