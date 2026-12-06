'use strict';

// Adapt the real inject and writer observations from oracle-preload.js and
// oracle-observe.js, first qualified at 87e6fc07 and landed in c34d2c9c, to
// the pinned due history. The preload behaviour is unchanged by the rebind.
if (process.env.OSI_ORACLE_READY_FILE) {
  const assert = require('node:assert/strict');
  const fs = require('node:fs');
  const path = require('node:path');
  const Module = require('node:module');
  const { AsyncLocalStorage } = require('node:async_hooks');
  const standin = require('../chirpstack-standin');
  const observation = require('../../../scripts/fixtures/release-smoke/observation');
  const run = process.env.OSI_SMOKE_RUN;
  const { url, valve, hold } = JSON.parse(fs.readFileSync(path.join(run, 'conditional-due.json')));
  assert.match(url, /^http:\/\/127\.0\.0\.1:\d+$/);
  standin.start = async () => ({ url, env: standin.ENV, stop: async () => {} });

  const context = new AsyncLocalStorage();
  const log = path.join(run, 'conditional-runtime.jsonl');
  const record = (kind, id, fields) =>
    fs.appendFileSync(log, JSON.stringify({ kind, id, ...fields }) + '\n');
  const observe = observation.observe;
  observation.observe = (RED, state) => {
    RED.hooks.add('onSend.conditionalDue', sends => {
      if (sends[0]?.source?.id === 'conditional-due-tick') record('timer-send', 'conditional-due-tick');
    });
    return observe(RED, state);
  };
  const pause = observation.pauseInjectTimers;
  observation.pauseInjectTimers = (RED, flows) => {
    pause(RED, flows.filter(flow => flow.id !== 'conditional-due-tick'));
  };

  // The pinned queueWriter is private. Observe real admission on the
  // disposable module copy with the accepted single-match source probe.
  const dispatchPath = path.join(run, 'osi-valve-control/dispatch.js');
  const compile = Module._extensions['.js'];
  Module._extensions['.js'] = function (module, file) {
    if (file !== dispatchPath) return compile(module, file);
    const source = fs.readFileSync(file, 'utf8');
    const needle = 'const scheduled = previous.then(callback);';
    assert.equal(source.split(needle).length, 2, 'pinned queueWriter seam changed');
    module._compile(source.replace(needle, `
      const observe = globalThis[Symbol.for('osi.test.conditionalDueWriter')];
      const stimulus = observe('writer-wait', key);
      const scheduled = previous.then(() => {
        observe('writer-enter', key, stimulus);
        return callback();
      });
    `), file);
  };
  globalThis[Symbol.for('osi.test.conditionalDueWriter')] = (kind, valveKey, id = context.getStore()) => {
    if (id) record(kind, id, { valve: valveKey });
    return id;
  };

  const load = Module._load;
  const installed = new WeakSet();
  Module._load = function (name, parent, isMain) {
    const value = load.call(this, name, parent, isMain);
    if (!value || typeof value !== 'object' || installed.has(value)) return value;
    if (name.endsWith('/apps/node-red/files/settings.js')) {
      const middleware = value.httpNodeMiddleware;
      value.httpNodeMiddleware = function (req, res, next) {
        const id = req.headers['x-osi-trace-stimulus'];
        if (!id) return middleware.call(this, req, res, next);
        record('http-entry', id);
        if (id === 'manual-b') {
          // The landed audit-visibility read, at the same pre-header
          // boundary the Go eventtrace hook uses.
          const writeHead = res.writeHead;
          res.writeHead = function (status, ...rest) {
            if (status === 202) {
              const result = require('node:child_process').spawnSync('sqlite3',
                ['-readonly', '-json', path.join(run, 'data/db/farming.db')],
                { input: fs.readFileSync(path.join(__dirname, 'audit-visibility.sql')), timeout: 1000, encoding: 'utf8' });
              if (result.status === 0 && result.stdout) record('http-202-visible', id, { evidence: JSON.parse(result.stdout) });
              else record('http-202-visibility-failed', id);
            }
            return writeHead.call(this, status, ...rest);
          };
        }
        return context.run(id, () => middleware.call(this, req, res, next));
      };
    } else if (['runDue', 'discoverCandidates', 'reconcileProjections'].every(key => Object.hasOwn(value, key))) {
      const runDue = value.runDue;
      value.runDue = options => context.run('due-worker', async () => {
        record('due-entry', 'due-worker');
        const result = await runDue({
          ...options,
          qualificationProvider: input => input.device_eui === valve
            ? { qualified: true, identity: 'synthetic-conditional-trace', margin_seconds: 0 }
            : { qualified: false },
        });
        record('due-complete', 'due-worker', { result });
        return result;
      });
    } else if (Object.hasOwn(value, 'enqueueValveCommand') && Object.hasOwn(value, 'withValveWriters')) {
      const enqueue = value.enqueueValveCommand;
      value.enqueueValveCommand = async function (options) {
        const due = context.getStore() === 'due-worker' && options.deviceEui === valve;
        if (due && (hold === true || hold === 'before-attempt')) {
          record('before-attempt-hold', 'due-worker', { owner: options.owner.id });
          // The driver stops this process after witnessing the commit on
          // a detached connection. No radio attempt can start here.
          return new Promise(() => {});
        }
        const result = await enqueue.call(this, options);
        // Still inside the worker's writer: acceptance and SENT are durable.
        if (due) record('enqueue-returned', 'due-worker', { accepted: result && result.accepted === true });
        return result;
      };
      const capture = value.captureEffectSnapshotTx;
      value.captureEffectSnapshotTx = function (...args) {
        if (hold === 'before-reservation-commit' && context.getStore() === 'due-worker') {
          record('before-reservation-commit-hold', 'due-worker');
          // The reservation transaction never commits. The driver kills the
          // process, and SQLite rolls the open transaction back.
          return new Promise(() => {});
        }
        return capture.apply(this, args);
      };
    } else {
      return value;
    }
    installed.add(value);
    return value;
  };
}
