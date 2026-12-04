'use strict';

const fs = require('node:fs');
const path = require('node:path');
const Module = require('node:module');
const { AsyncLocalStorage } = require('node:async_hooks');
const { spawnSync } = require('node:child_process');
const { hostNow, installDate } = require('./clock');

function observeOracle(run, record, options) {
  const request = new AsyncLocalStorage();
  const clock = process.env.OSI_TRACE_CLOCK_FILE;
  const nativeSetTimeout = globalThis.setTimeout;
  const observedDrivers = new WeakSet();
  const observedExports = new WeakSet();
  const transactions = new WeakMap();
  let txNumber = 0;

  if (clock) installDate(clock);
  const scheduler = options.schedulerTie ? require('./oracle-scheduler').oracleScheduler(run, clock, record) : null;
  if (options.schedulerTie) {
    globalThis.setTimeout = function (callback, delay, ...args) {
      if (delay === 2500 && new Error().stack.split('\n')[2]?.includes('release-smoke/runtime.js')) {
        record('smoke-start-delay', 'armed');
      }
      if (delay >= 89000 && delay <= 91000) {
        const caller = new Error().stack.split('\n')[2];
        const timer = caller.includes('20-inject.js') ? 'valve-clock-tick' :
          caller.includes('cronosjs') ? 'daily-schedule-0600' : null;
        if (timer) record('timer-registration', timer, {
          delay, dueMs: Date.now() + delay, virtualMonoMs: scheduler.mono(),
        });
      }
      return nativeSetTimeout(callback, delay, ...args);
    };
  }

  // Observe confirmed BEGIN and COMMIT callbacks on the very same sqlite3
  // handle as the two writes. Never infer a transaction from adjacent rows.
  function observeDatabase(driver) {
    if (observedDrivers.has(driver)) return;
    observedDrivers.add(driver);
    for (const method of ['exec', 'run', 'all']) {
      const original = driver.Database.prototype[method];
      driver.Database.prototype[method] = function (sql, ...params) {
        const db = this;
        const callback = params.at(-1);
        if (typeof sql !== 'string' || typeof callback !== 'function') return original.call(db, sql, ...params);
        const statement = sql.trim();
        const begin = isBegin(statement);
        const ending = /^(COMMIT|ROLLBACK);?$/i.exec(statement)?.[1]?.toLowerCase();
        const insert = /^INSERT INTO valve_actuation_expectations\(/i.test(statement);
        const update = /^UPDATE valve_actuation_expectations SET transport_json=\? WHERE expectation_id=\?$/i.test(statement);
        const audit = /^INSERT INTO actuator_log\s*\(/i.test(statement);
        if (!begin && !ending && !insert && !update && !audit) return original.call(db, sql, ...params);
        const bind = params[0];
        params[params.length - 1] = function (error, ...rest) {
          if (!error && begin) {
            const tx = String(++txNumber);
            transactions.set(db, tx);
            record('transaction-begin', tx);
          }
          const tx = transactions.get(db);
          if (tx && !error && ending) {
            transactions.delete(db);
            record('transaction-' + ending, tx);
          }
          if (options.uplinkProof && tx && ending === 'commit' && error) {
            record('transaction-commit-error', tx, { error: error.message });
          }
          if (error?.message?.includes('trace snapshot abort')) record('snapshot-abort', insert ? 'INSERT' : 'UPDATE');
          if (tx && !error && (insert || update)) {
            record('transaction-expectation', insert ? bind[0] : bind[1], { tx, op: insert ? 'INSERT' : 'UPDATE' });
          }
          if (audit && !error) record('actuator-log-result', 'committed');
          return callback.call(this, error, ...rest);
        };
        const perform = () => original.call(db, sql, ...params);
        const gate = audit && options.holdAudit ? 'audit' : insert && options.holdReservation ? 'reservation' : null;
        if (gate) {
          record(gate + '-wait', gate === 'audit' ? 'manual' : bind[1]);
          const deadline = hostNow() + 10000;
          const poll = () => {
            if (fs.existsSync(path.join(run, 'release-' + gate))) perform();
            else if (hostNow() >= deadline) params.at(-1)(new Error('event trace gate timed out: ' + gate));
            else nativeSetTimeout(poll, 5);
          };
          poll();
          return db;
        }
        return perform();
      };
    }
  }

  // queueWriter is local to the pinned dispatch module. Add two diagnostics
  // at its actual promise queue boundary on the disposable oracle copy.
  const compile = Module._extensions['.js'];
  Module._extensions['.js'] = function (module, file) {
    if (file !== path.join(run, 'osi-valve-control/dispatch.js')) return compile(module, file);
    const source = fs.readFileSync(file, 'utf8');
    const needle = 'const scheduled = previous.then(callback);';
    if (source.split(needle).length !== 2) throw new Error('pinned queueWriter seam changed');
    module._compile(source.replace(needle, `
  const observed = globalThis[Symbol.for('osi.event-trace.writer')];
  const stimulus = observed.wait(key);
  const scheduled = previous.then(() => {
    const held = observed.enter(key, stimulus);
    return held ? held.then(callback) : callback();
  });
`), file);
  };
  globalThis[Symbol.for('osi.event-trace.writer')] = {
    wait(eui) {
      const key = request.getStore() || '';
      record('valve-writer-wait', key, { eui });
      return key;
    },
    enter(eui, key) {
      record('valve-writer-enter', key, { eui });
      if (!options.heldAdmissions?.includes(key)) return;
      record('writer-gate-wait', key, { eui });
      const deadline = hostNow() + 10000;
      return new Promise((resolve, reject) => {
        const poll = () => {
          if (fs.existsSync(path.join(run, 'release-writer-' + key))) resolve();
          else if (hostNow() >= deadline) reject(new Error('event trace writer gate timed out: ' + key));
          else nativeSetTimeout(poll, 5);
        };
        poll();
      });
    },
  };

  const load = Module._load;
  Module._load = function (name, ...args) {
    const value = load.call(this, name, ...args);
    if (name === 'sqlite3' && value.Database) observeDatabase(value);
    if (options.schedulerTie && name === 'cronosjs' && !observedExports.has(value)) {
      const proto = value.CronosTask.prototype;
      const update = proto._updateTimestamp;
      proto._updateTimestamp = function (...args) {
        const result = update.apply(this, args);
        if (this._sequence?.cronString === '00 06 * * *' && this.nextRun) {
          record('calendar-next-due', 'daily-schedule-0600', { dueMs: this.nextRun.getTime() });
        }
        return result;
      };
      observedExports.add(value);
    }
    if (name.endsWith('/apps/node-red/files/settings.js') && !observedExports.has(value)) {
      const ingress = value.httpNodeMiddleware;
      value.httpNodeMiddleware = function (req, res, next) {
        const key = req.headers['x-osi-trace-stimulus'];
        if (!key) return ingress.call(this, req, res, next);
        record('http-entry', key);
        const writeHead = res.writeHead;
        res.writeHead = function (status, ...rest) {
          if (status === 202 && key === 'history-open' && options.auditVisibility) {
            const query = fs.readFileSync(path.join(run, 'audit-visibility.sql'));
            const result = spawnSync('sqlite3', ['-readonly', '-json', path.join(run, 'data/db/farming.db')],
              { input: query, timeout: 1000, encoding: 'utf8' });
            if (result.status === 0 && result.stdout) {
              record('http-202-visible', key, { evidence: JSON.parse(result.stdout) });
            } else record('http-202-visibility-failed', key);
          }
          record('http-send', key, { status });
          return writeHead.call(this, status, ...rest);
        };
        return request.run(key, () => ingress.call(this, req, res, next));
      };
      observedExports.add(value);
    }
    if (name.endsWith('/device_grpc_pb') && value.DeviceServiceClient) {
      const methods = value.DeviceServiceClient.prototype;
      if (!observedExports.has(methods)) {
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
        observedExports.add(methods);
      }
    }
    return value;
  };

  return {
    schedulerBoot() {
      scheduler?.start();
    },
    observation(file) {
      // The smoke watchdog's quiet window and timeout measure elapsed host
      // time. Its hooks still observe the same RED functions and SQL callbacks.
      const observer = new Module(file, module);
      const localDate = 'const Date = { now: () => Number(process.hrtime.bigint() / 1000000n) };\n';
      observer._compile(localDate + fs.readFileSync(file, 'utf8'), file);
      if (!scheduler) return observer.exports.observe;
      const waitBuffer = new Int32Array(new SharedArrayBuffer(4));
      const hostSleep = ms => Atomics.waitAsync(waitBuffer, 0, 0, ms).value;
      return (RED, state) => {
        const observed = observer.exports.observe(RED, state);
        return { ...observed, settle: (_sleep, timeout) => observed.settle(hostSleep, timeout) };
      };
    },
  };
}

const isBegin = statement => /^BEGIN IMMEDIATE;?$/i.test(statement);

module.exports = { observeOracle };
