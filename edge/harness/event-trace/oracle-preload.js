'use strict';

// startNodeRed starts the version-pinned executable in a clean environment.
// Only the actual oracle launch has a scratch directory and readiness path.
if (process.env.OSI_ORACLE_READY_FILE) {
  const fs = require('node:fs');
  const path = require('node:path');
  const Module = require('node:module');
  const run = process.env.OSI_SMOKE_RUN;
  const standin = require('../chirpstack-standin');
  const { url, liveTimers } = JSON.parse(fs.readFileSync(path.join(run, 'trace-radio.json'), 'utf8'));
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(url)) throw new Error('expected a loopback radio boundary');
  // Repoint only the outer stand-in. The test still starts the normal oracle,
  // actual RED flow runtime and its native SQLite addon.
  standin.start = async () => ({ url, env: standin.ENV, stop: async () => {} });

  const observation = require('../../../scripts/fixtures/release-smoke/observation');
  const observe = observation.observe;
  const injections = [];
  const diagnostics = path.join(run, 'runtime.jsonl');
  const record = (kind, key) => {
    if (liveTimers) fs.appendFileSync(diagnostics, JSON.stringify({ kind, key, unixUs: Date.now() * 1000 }) + '\n');
  };
  if (liveTimers) {
    // Observe native ingress and the gRPC callback without replacing the
    // middleware, promisifier, client or any shipped function body.
    const load = Module._load;
    const wrapped = new WeakSet();
    Module._load = function (name, ...args) {
      const value = load.call(this, name, ...args);
      if (name.endsWith('/apps/node-red/files/settings.js') && !wrapped.has(value)) {
        const ingress = value.httpNodeMiddleware;
        value.httpNodeMiddleware = function (req, res, next) {
          const id = req.headers['x-osi-trace-stimulus'];
          if (id) record('http-entry', id);
          return ingress.call(this, req, res, next);
        };
        wrapped.add(value);
      }
      if (name.endsWith('/device_grpc_pb') && value.DeviceServiceClient) {
        const methods = value.DeviceServiceClient.prototype;
        if (!wrapped.has(methods)) {
          const enqueue = methods.enqueue;
          methods.enqueue = function (...params) {
            const index = params.length - 1;
            const callback = params[index];
            if (typeof callback === 'function') {
              params[index] = function (...reply) {
                record('enqueue-continuation', params[0].getQueueItem().getDevEui().toUpperCase());
                return callback.apply(this, reply);
              };
            }
            return enqueue.apply(this, params);
          };
          wrapped.add(methods);
        }
      }
      return value;
    };
  }
  observation.observe = (RED, state) => {
    RED.hooks.add('onSend.eventTraceBoot', sends => {
      const source = sends[0]?.source;
      if (source?.node.type === 'inject') {
        if (liveTimers) record('timer-send', source.id);
        else injections.push(source.id);
      }
      const msg = sends[0]?.msg;
      if (liveTimers && source?.node.type === 'mqtt in' && msg?.topic) {
        record('mqtt-receipt', msg.topic);
      }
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
