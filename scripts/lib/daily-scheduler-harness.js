'use strict';
const vm = require('node:vm');
const crypto = require('node:crypto');
const path = require('node:path');
const { NOW } = require('./daily-scheduler-cases');
process.env.TZ = 'UTC'; // the zone of a check when none is stored
const ROOT = path.resolve(__dirname, '../..');
const PROFILES = ['full_raspberrypi_bcm27xx_bcm2712', 'full_raspberrypi_bcm27xx_bcm2709'];
// The scheduler waits 12 hours of uptime after a watering, the frozen nodes do
// not. So a day of uptime passes between two cases for the same zone.
// test-daily-check-claim.js covers the wait.
const uptime = performance.now.bind(performance);
let daysUp = 0;
performance.now = () => uptime() + daysUp * 86400000;
function passDay() { daysUp++; }
function normalize(value) {
  if (value === undefined) return { $undefined: true };
  if (typeof value === 'number' && !Number.isFinite(value)) return { $number: String(value) };
  if (Array.isArray(value)) return Array.from(value, normalize);
  if (value && typeof value === 'object') return Object.fromEntries(Object.keys(value).map(k => [k, normalize(value[k])]));
  return value;
}
// #890: the scheduler gives a soil decision its query time and reading times,
// and gives the query an upper bound. The legacy nodes and their frozen oracles
// have none of these. completeSoil() adds what the query node and SQL supply;
// legacyView() takes the additions out of an output, so that everything else
// still has to equal the legacy output. The refusals themselves are covered by
// scripts/test-daily-soil-clock.js.
const TRUSTED_CLOCK_CASES = ['utc-2026-05-11T00:00:00Z', 'extra-spring']; // future watering, ignored as legacy did
const meanQuery = profile => require(path.join(ROOT, 'conf', profile, 'files/usr/share/node-red/osi-scheduler-mean-query')).buildSwtMeanQuery;
const readingTime = c => new Date((c.now ?? NOW) - 600321).toISOString();
function completeSoil(c, msg) {
  if (!msg.zone || msg.zone.trigger_metric === 'DENDRO') return;
  const row = Array.isArray(msg.payload) ? msg.payload[0] : null;
  if (row) for (const key of ['min_recorded_at', 'max_recorded_at']) if (!(key in row)) row[key] = readingTime(c);
  msg._soilClock = { wallMs: c.now ?? NOW, uptimeMs: performance.now() };
}
function legacyView(value, c, profile, trace) {
  const call = trace.find(t => t[0] === 'mean-query' && t.length === 5);
  let bounded, unbounded;
  if (call) {
    const [, metric, zoneId, cutoff, last] = call;
    if (Date.parse(last) - Date.parse(cutoff) !== 3605000) throw new Error('soil query bounds ' + cutoff + ' to ' + last);
    bounded = meanQuery(profile)(metric, zoneId, cutoff, last);
    unbounded = meanQuery(profile)(metric, zoneId, cutoff);
  }
  // Also inside the JSON of an event row, where the quotes are escaped.
  const time = new RegExp('(\\\\*)"' + readingTime(c).replace(/\./g, '\\.') + '\\1"', 'g');
  const view = v => {
    if (typeof v === 'string') return v === bounded ? unbounded : v === readingTime(c) ? null : v.replace(time, 'null');
    if (Array.isArray(v)) {
      if (v[0] === 'mean-query' && v.length === 5) return v.slice(0, 4);
      return v.filter(item => !(item && item[0] === 'require' && item[1] === 'osi-irrigation-policy')
        && !/^scheduler: zone \d+ ignored a future last watering|time not confirmed by the internet$/.test(item && (item[0] === 'warn' ? item[1] : item.message))).map(view);
    }
    if (!v || typeof v !== 'object') return v;
    // Only a result row has n_points beside its reading times.
    return Object.fromEntries(Object.entries(v)
      .filter(([key, item]) => key !== '_soilClock' && !('n_points' in v && item === readingTime(c)))
      .map(([key, item]) => [key, view(item)]));
  };
  return view(value);
}
function dependencies(c, profile) {
  const trace = [];
  class Clock extends Date {
    constructor(...args) { super(...(args.length ? args : [c.now ?? NOW])); }
    static now() { return c.now ?? NOW; }
  }
  const fail = name => { if (c.failure === name) throw new Error('synthetic ' + name); };
  const env = { get(key) { fail('env'); return ({ AUTH_TOKEN_SECRET: 'synthetic-x1-secret', OSI_SCOPED_ACCESS: '0', DEVICE_EUI: '0016C001F1000001', ...c.env })[key]; } };
  let reads = 0, writes = 0;
  const fs = {
    readFileSync(file) { trace.push(['read', file]); reads++; fail('fs-read'); if (c.failure === 'fs-empty' || (c.failure === 'fs-empty-first' && reads === 1)) return ''; if (c.failure === 'first-write') throw Object.assign(new Error('absent'), { code: 'ENOENT' }); if(c.failure === 'fs-generate' || c.failure === 'fs-write') throw Object.assign(new Error('absent'), { code: 'ENOENT' }); return 'synthetic-x1-secret\n'; },
    writeFileSync(...args) { trace.push(['write', ...args]); writes++; if (c.failure === 'first-write' && writes === 1) throw new Error('synthetic first-write'); fail('fs-write'); },
  };
  const scope = {
    resolveAuthSecret(options) { trace.push(['resolve-secret', options.configuredSecret]); fail('scope-secret'); if (c.failure === 'scope-warning') options.warn('synthetic scope warning'); return options.configuredSecret; },
    async resolveZoneUuidById(db, id) { trace.push(['resolve-zone', id]); return c.failure === 'zone' ? null : 'synthetic-zone'; },
    async assertFreshZoneAccess(db, actor, zone, options) { trace.push(['access', actor, zone, options]); if(c.failure === 'access') throw Object.assign(new Error('synthetic access'), { statusCode: 403 }); return { role: 'owner' }; },
    canMutate(role) { trace.push(['can-mutate', role]); return c.failure !== 'role'; },
  };
  let scopeLoads = 0;
  const osiLib = { require(name) {
    trace.push(['require', name]);
    if (name === 'daily-scheduler' && ['daily-load', 'daily-quarantined'].includes(c.failure)) return { ok: false, error: 'synthetic ' + c.failure, quarantined: c.failure === 'daily-quarantined' };
    if (name === 'daily-scheduler') return { ok: true, value: require(path.join(ROOT, 'conf', profile, 'files/usr/share/node-red/osi-daily-scheduler')) };
    if (name === 'scope') return (c.failure === 'scope-load' || (c.failure === 'scope-load-second' && ++scopeLoads === 2)) ? { ok: false, error: 'synthetic scope-load' } : { ok: true, value: scope };
    // The watering is saved before the command leaves; legacyOutputs() shows it
    // as the third output again.
    if (name === 'osi-db-helper') return { ok: true, value: { isolatedFarmingTransaction: executor => executor({
      get: async () => ({ last_triggered_at: c.msg.zone.last_triggered_at }), run: async sql => {
        if (c.boundaryFault && c.boundaryFault.label === 'last-trigger-update') throw new Error('synthetic SQL last-trigger-update');
        trace.push(['claim', sql]);
      } }) } };
    if (name === 'osi-irrigation-policy') return { ok: true, value: { readRuntimeClock: () => ({}), clockStatus: () => ({ trusted: TRUSTED_CLOCK_CASES.includes(c.name), reason: 'synthetic' }) } };
    if (name !== 'scheduler-mean-query') throw new Error('unexpected module ' + name);
    if (c.failure === 'mean-load') return { ok: false, error: 'synthetic mean-load' };
    return { ok: true, value: { buildSwtMeanQuery(...args) { trace.push(['mean-query', ...args]); fail('mean-build'); return require(path.join(ROOT, 'conf', profile, 'files/usr/share/node-red/osi-scheduler-mean-query')).buildSwtMeanQuery(...args); } } };
  } };
  class Database {
    constructor(file) { trace.push(['db-open', file]); fail('db-open'); }
    async get(...args) { trace.push(['db-get', ...args]); fail('db-get'); return c.failure === 'actor' ? null : { user_uuid: 'synthetic-actor', role: 'owner' }; }
    close(cb) { trace.push(['db-close']); fail('db-close'); cb(c.failure === 'db-close-callback' ? new Error('synthetic callback close') : undefined); }
  }
  const node = { warn: (...args) => trace.push(['warn', ...args]), error: (...args) => trace.push(['error', ...args]), status: (...args) => trace.push(['status', ...args]), send: (...args) => trace.push(['send', ...args]) };
  const globals = { get(key) { trace.push(['global-get', key]); return c.failure === 'fs-missing' ? undefined : fs; } };
  const fakeCrypto = { ...crypto, randomBytes(n) { trace.push(['random-bytes', n]); return Buffer.alloc(n, 3); } };
  return { env, node, osiLib, osiDb: { Database }, crypto: fakeCrypto, global: globals, Date: Clock, Buffer, trace };
}
function legacyOutputs(result, trace) {
  const claim = trace.find(t => t[0] === 'claim');
  return claim && result ? [result[0], result[1], { topic: claim[1] }] : result;
}
async function execute(source, c, profile, invoke, overrides = {}) {
  passDay();
  const msg = structuredClone(c.msg);
  const deps = Object.assign(dependencies(c, profile), overrides);
  completeSoil(c, msg);
  let result, error;
  try {
    if (invoke) result = await invoke(msg, deps);
    else result = await new vm.Script('(async function(msg) {\n' + source + '\n})(msg)').runInNewContext({ ...deps, msg });
  } catch (e) { error = { name: e.name, message: e.message, ...e }; }
  result = legacyOutputs(result, deps.trace);
  // The extra daily-scheduler load belongs to the adapter, rather than to legacy logic.
  const trace = deps.trace.filter(t => t[0] !== 'claim' && !(t[0] === 'require' && ['daily-scheduler', 'osi-db-helper'].includes(t[1])));
  const downstream = [];
  if (c.dispatchRefused && Array.isArray(result)) {
    // Independent output wires: refusal on port 0 cannot retract SQL already
    // emitted on ports 1/2. These local sinks deliberately refuse every open.
    const sinks = [
      command => downstream.push(['dispatch', { accepted: false, reason: 'synthetic refusal' }, command]),
      event => downstream.push(['event-write', event.topic]),
      update => downstream.push(['schedule-write', update.topic]),
    ];
    result.forEach((message, port) => { if (message) sinks[port](message); });
  }
  return legacyView(normalize({ result, msg, trace, error, ...(c.dispatchRefused ? { downstream } : {}) }), c, profile, trace);
}
module.exports = { ROOT, PROFILES, passDay, normalize, dependencies, execute, completeSoil, legacyView };
