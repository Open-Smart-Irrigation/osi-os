'use strict';

const { isDeepStrictEqual } = require('node:util');
const { schedulerBoot } = require('./clock');
const { heldTieWorker, SCHEDULER_CASES, VALVE } = require('./scenarios');

const RULE = 'same-valve-0600-clock-and-daily-open-outcome';
const TIE = schedulerBoot + 90000;
const BUCKETS = ['dailySchedule', 'valveSchedules', 'decision', 'deviceState', 'clockSettings',
  'clockPushes', 'expectations', 'onceIntents', 'actuatorLog'];

function sqliteUTC(value) {
  if (typeof value !== 'string') return NaN;
  return Date.parse(/^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)?$/.test(value) ? value.replace(' ', 'T') + 'Z' : value);
}

function observedOutcome(trace) {
  const finding = trace.findings?.schedulerTie;
  const raw = finding?.outcome;
  if (!SCHEDULER_CASES.includes(trace.scenario) || trace.anchor !== schedulerBoot || !raw ||
      !trace.fixture?.unlinkedBefore || !trace.fixture?.unlinkedAfter ||
      trace.events.some(e => e.table === 'sync_history_dirty_keys' || e.table === 'sync_link_state') ||
      !finding.sqliteMs?.length || finding.sqliteMs.some(at => at !== TIE) ||
      finding.wakes?.length !== 2 || finding.wakes.some(wake => wake.wallMs !== TIE) ||
      !finding.registrations?.length || Date.parse(finding.boot?.key) !== schedulerBoot ||
      !Object.hasOwn(raw, 'nextValve') || !BUCKETS.every(key => Array.isArray(raw.durable?.[key]))) return null;

  const rearm = raw.nextDaily;
  const rearmDue = trace.side === 'go' && rearm?.event?.kind === 'timer-registration' &&
    rearm.event.key.startsWith('daily-schedule-0600=') ? Date.parse(rearm.event.key.split('=')[1]) :
    trace.side === 'node-red' && rearm?.event?.kind === 'calendar-next-due' && rearm.event.key === 'daily-schedule-0600'
      ? rearm.event.dueMs : NaN;
  if (!Number.isInteger(rearm?.line) || rearm.due !== rearmDue || !Number.isFinite(rearmDue) || rearmDue <= TIE ||
      rearm.event.wallMs !== TIE) return null;

  const wire = trace.events.flatMap((event, index) => event.type.startsWith('radio-') ? [{ event, index }] : []);
  if (wire.length !== 6 || wire.some(({ event }) => (event.effect?.eui ?? event.eui) !== VALVE)) return null;
  const sent = wire.filter(({ event }) => event.type === 'radio-effect').map(({ event }) => event.effect);
  if (sent.length !== 2 || !isDeepStrictEqual(sent, raw.radio) ||
      !sent.some(e => e.port === 2) || !sent.some(e => e.port === 12) || !Array.isArray(raw.queue) ||
      raw.queue.length !== 2 || raw.queue[0] === raw.queue[1]) return null;
  const held = heldTieWorker(trace.scenario);
  if (held) {
    const first = held === 'valve-clock-tick' ? 2 : 12;
    const release = trace.events.findIndex(e => e.id === 'first-worker-committed' && e.heldWorker === held && e.firstPort === first);
    if (sent[0].port !== first || release <= wire[2].index || release >= wire[3].index) return null;
  }
  const roles = new Map();
  const radio = [];
  for (const [i, { id, ...sentEffect }] of sent.entries()) {
    const { fn, port, hex } = sentEffect;
    const [arrive, effect, reply] = wire.slice(i * 3, i * 3 + 3).map(item => item.event);
    if (!id || roles.has(id) || fn !== 'enqueue' || arrive.type !== 'radio-arrival' || arrive.rpc !== 'enqueue' ||
        effect.type !== 'radio-effect' || reply.type !== 'radio-reply' || reply.rpc !== 'enqueue' ||
        reply.code !== 0 || reply.receipt !== id || !raw.queue.includes(id) ||
        arrive.frame?.port !== port || arrive.frame?.hex !== hex ||
        !['confirmed', 'encrypted', 'pending', 'flush'].every(key => typeof arrive.frame[key] === 'boolean')) return null;
    roles.set(id, port === 2 ? 'timed-open' : 'clock-sync');
    radio.push({ ...sentEffect, ...arrive.frame, receipt: roles.get(id) });
  }

  const { durable } = raw;
  const clockPushes = durable.clockPushes.map(row => ({ ...row,
    queued_at: sqliteUTC(row.queued_at), queue_id: roles.get(row.queue_id) ?? row.queue_id }));
  if (clockPushes.some(row => !Number.isFinite(row.queued_at))) return null;
  const expectations = durable.expectations.map(row => ({ ...row, queue_id: roles.get(row.queue_id) ?? row.queue_id }));
  const [later] = durable.valveSchedules;
  const complete = durable.dailySchedule.length === 1 && durable.decision.length === 1 &&
    durable.decision[0].action === 'IRRIGATE' && durable.deviceState.length === 1 &&
    durable.deviceState[0].target_state === 'OPEN' && clockPushes.length === 1 &&
    clockPushes[0].phase === 'ACCEPTED' && clockPushes[0].queue_id === 'clock-sync' &&
    expectations.length === 1 && expectations[0].phase === 'ACCEPTED' && expectations[0].queue_id === 'timed-open' &&
    durable.valveSchedules.length === 1 && later.once_state === 'PENDING' &&
    Date.parse(later.fire_at) > TIE && raw.nextValve?.at === later.fire_at &&
    raw.nextValve?.scheduleUuid === later.schedule_uuid;
  return {
    complete,
    outcome: { ...durable, clockPushes, expectations, radio: radio.sort((a, b) => a.port - b.port),
      queueContents: raw.queue.map(id => roles.get(id)).sort(),
      nextDaily: rearmDue, nextValve: raw.nextValve },
    order: { callback: finding.wakes.map(wake => wake.key), radioPorts: sent.map(e => e.port), radioLocations: wire.map(e => e.index),
      sqlite: trace.events.flatMap((event, index) => event.type === 'sql-effect' ?
        [{ index, journalSeq: event.journalSeq, table: event.table, operation: event.operation }] : []) },
  };
}

function compareSchedulerOutcome(oracle, candidate) {
  if (!oracle.fixtureSha256 || oracle.fixtureSha256 !== candidate.fixtureSha256) {
    return { verdict: 'incomplete', fixtureHashes: [oracle.fixtureSha256, candidate.fixtureSha256] };
  }
  const sides = [observedOutcome(oracle), observedOutcome(candidate)];
  if (sides.some(side => !side)) return { verdict: 'incomplete', missing: sides.map(side => !side) };
  const [a, b] = sides;
  const differences = Object.keys(a.outcome).flatMap(field => isDeepStrictEqual(a.outcome[field], b.outcome[field]) ? [] :
    [{ field, oracle: a.outcome[field], candidate: b.outcome[field] }]);
  if (!differences.length && (!a.complete || !b.complete)) return { verdict: 'incomplete', missing: [!a.complete, !b.complete] };
  return { verdict: differences.length ? 'different' : 'equivalent', differences, oracle: a, candidate: b,
    exemption: differences.length ? undefined : { rule: RULE, bootMs: schedulerBoot, tieMs: TIE, effects: ['timed-open', 'clock-sync'],
      preserves: 'raw callbacks, radio order and SQLite sequence remain in the primary comparison' } };
}

module.exports = { compareSchedulerOutcome };
