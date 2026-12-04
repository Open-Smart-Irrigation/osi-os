'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { auditEvidence, uplinkObservationProof, compareTraces, expiredOnceSwap, EXPIRED_ONCE_SWAP,
  historyInsert, isIndependentValveEffect } = require('./compare');
const { compareSchedulerOutcome } = require('./scheduler-outcome');

const accepted = e => e.table === 'valve_actuation_expectations' && e.operation === 'UPDATE' &&
  e.row.transport_json && JSON.parse(e.row.transport_json).phase === 'ACCEPTED';
const reply = e => e.type === 'http-response' && e.id === 'history-open' && e.status === 202;
const marker = id => e => e.type === 'checkpoint' && e.id === id;
const unknown = e => e.table === 'valve_once_dispatch_intents' && e.row.state === 'UNKNOWN';
const onceSwapControls = [
  'expired-once-allows-adjacent-observation-swap',
  'expired-once-rejects-late-open',
  'expired-once-rejects-changed-terminal-schedule',
  'expired-once-rejects-substituted-close-owner',
  'expired-once-rejects-substituted-close-receipt',
];

function auditOrder(events) {
  const positions = {
    acceptedReceipt: events.findIndex(accepted),
    targetOpen: events.findIndex(e => e.table === 'devices' && e.row.target_state === 'OPEN'),
    reply202: events.findIndex(reply),
    actuatorLog: events.findIndex(e => e.table === 'actuator_log' && e.operation === 'INSERT'),
  };
  const { reply202, actuatorLog } = positions;
  return { positions, order: reply202 < 0 || actuatorLog < 0 ? 'missing' :
    reply202 < actuatorLog ? 'reply-before-log-observed' : 'log-before-reply-observed' };
}

function copy(trace, events) {
  return { ...trace, events };
}

function move(trace, from, to) {
  const events = trace.events.slice();
  const [event] = events.splice(from, 1);
  events.splice(to, 0, event);
  return copy(trace, events);
}

function at(differences, side, index) {
  return differences.some(d => d[side]?.at.events.includes(index));
}

function measuredControls(oracle, candidate, directory) {
  const results = [];
  function trial(name, original, mutation, targets, expectedEqual = false, options) {
    const comparison = compareTraces(original, mutation, options);
    const raw = compareTraces(original, mutation, { raw: true });
    const proper = options?.mutant ? compareTraces(original, mutation) : undefined;
    const pass = expectedEqual
      ? comparison.differences.length === 0 &&
        targets.every(([side, index]) => at((proper || raw).differences, side, index))
      : comparison.differences.length > 0 && targets.every(([side, index]) => at(comparison.differences, side, index));
    const traceFile = name + '.json';
    fs.writeFileSync(path.join(directory, traceFile), JSON.stringify(mutation, null, 2) + '\n');
    results.push({ name, traceFile, targets, expectedEqual, pass, comparison, raw, proper });
  }

  if (candidate.scenario === 'ack-history') {
    const { events } = candidate;
    const history = candidate.fixture.history;
    const sensor = event => historyInsert(event, history);
    const valve = event => isIndependentValveEffect(event, history);
    const release = events.findIndex(marker(history.release));
    const end = events.findIndex(marker(history.settled));
    const first = events.findIndex(sensor);
    const second = events.findIndex((e, i) => i > first && sensor(e));
    const receipt = events.findIndex(accepted);
    const response = events.findIndex(reply);
    const pair = events.findIndex((e, i) => i > release && i + 1 < end &&
      ((sensor(e) && valve(events[i + 1])) || (valve(e) && sensor(events[i + 1]))));
    if (release < 0 || first <= release || second <= first || receipt <= release || response <= receipt || pair < 0) {
      throw new Error('missing measured events for history controls');
    }
    trial('history-commutes-with-valve-effect', candidate, move(candidate, pair, pair + 1),
      [['expected', pair]], true);
    trial('history-does-not-reorder-device-writes', candidate, move(candidate, first, second), [['expected', first]]);
    const early = move(candidate, first, release);
    trial('history-before-writer-release', candidate, early, [['actual', release]]);
    // The intentionally permissive rule ignores this fence. Its false match
    // is necessary to show the negative control exercises the policy itself.
    trial('mutant-history-may-cross-release-fence', candidate, early, [['actual', release]], true, { mutant: true });
    trial('receipt-after-http-202', candidate, move(candidate, receipt, response), [['actual', response]]);

    const attempted = events.findIndex(e => e.table === 'valve_actuation_expectations' && e.row.transport_json &&
      JSON.parse(e.row.transport_json).attempt_receipt?.uptime_ms > 0);
    if (attempted < 0) throw new Error('missing measured attempt uptime');
    const invalidUptime = structuredClone(candidate);
    const transport = JSON.parse(invalidUptime.events[attempted].row.transport_json);
    transport.attempt_receipt.uptime_ms = 0;
    invalidUptime.events[attempted].row.transport_json = JSON.stringify(transport);
    trial('attempt-receipt-zero-uptime', candidate, invalidUptime, [['actual', attempted]]);

    const proof = auditEvidence(candidate);
    if (!proof || proof.audit >= response) throw new Error('missing Go audit durability evidence');
    const reordered = move(candidate, proof.audit, response);
    trial('audit-order-after-durable-acceptance', candidate, reordered, [['actual', response]], true);
    for (const [name, mutate] of [
      ['audit-missing-pre-reply-witness', t => { t.replyVisibility = []; }],
      ['audit-wrong-receipt-owner', t => { t.replyVisibility[0].evidence[0].device_eui = 'A840410000000003'; }],
      ['audit-target-not-visible-at-reply', t => { t.replyVisibility[0].evidence[0].target_state = 'CLOSED'; }],
      ['audit-target-committed-late', t => { t.replyVisibility[0].evidence[0].journal_seq = events[proof.target].journalSeq - 1; }],
    ]) {
      const mutation = structuredClone(reordered);
      mutate(mutation);
      trial(name, candidate, mutation, [['actual', response]]);
    }
  }

  if (candidate.scenario === 'restart-open-old') {
    const index = candidate.events.findIndex(unknown);
    if (index < 0) throw new Error('older restart omitted UNKNOWN control target');
    trial('restart-missing-unknown', candidate, copy(candidate, candidate.events.filter((_, i) => i !== index)),
      [['expected', index]]);
  }

  if (candidate.scenario === 'restart-open-young') {
    const index = candidate.events.findIndex(e => e.table === 'valve_actuation_expectations' &&
      e.row.transport_json && JSON.parse(e.row.transport_json).proof === 'queue');
    if (index < 0) throw new Error('younger restart omitted original queue proof control target');
    const events = structuredClone(candidate.events);
    const transport = JSON.parse(events[index].row.transport_json);
    transport.queue_id = 'a2200000-0000-4000-8000-000000000001';
    events[index].row.transport_json = JSON.stringify(transport);
    trial('restart-substituted-queue-receipt', candidate, copy(candidate, events), [['actual', index]]);
  }

  if (candidate.scenario === 'uplink-behind-held-a') {
    const index = candidate.events.findIndex(event => uplinkObservationProof(candidate, event));
    if (index < 0) throw new Error('missing measured uptime proof for A valve observation');
    function withProof(fields) {
      const events = structuredClone(candidate.events);
      const transport = JSON.parse(events[index].row.transport_json);
      Object.assign(transport.observation.proof, fields);
      events[index].row.transport_json = JSON.stringify(transport);
      return copy(candidate, events);
    }
    const transport = uplinkObservationProof(candidate, candidate.events[index]);
    const proof = transport.observation.proof;
    trial('uplink-observation-host-uptime-varies', candidate, withProof({ uptime_ms: proof.uptime_ms + 1 }),
      [['actual', index]], true);
    trial('uplink-observation-zero-uptime', candidate, withProof({ uptime_ms: 0 }), [['actual', index]]);
    trial('uplink-observation-before-attempt', candidate,
      withProof({ uptime_ms: transport.attempt_receipt.uptime_ms - 1 }), [['actual', index]]);
    trial('uplink-observation-wrong-proof-clock', candidate,
      withProof({ checked_at: new Date(candidate.anchor + 1000).toISOString() }), [['actual', index]]);
  }

  if (candidate.scenario === 'scheduler-tie') {
    const check = (name, change, verdict, field) => {
      const mutation = structuredClone(candidate);
      change(mutation.findings.schedulerTie.outcome, mutation);
      const comparison = compareSchedulerOutcome(candidate, mutation);
      const traceFile = name + '.json';
      fs.writeFileSync(path.join(directory, traceFile), JSON.stringify(mutation, null, 2) + '\n');
      const pass = comparison.verdict === verdict && !comparison.exemption &&
        (field ? comparison.differences.some(d => d.field === field) : comparison.missing[1]);
      results.push({ name, traceFile, field, verdict, comparison, pass });
    };
    check('tie-missing-next-due', outcome => { delete outcome.nextDaily; }, 'incomplete');
    check('tie-wrong-calendar-rearm', outcome => {
      outcome.nextDaily.due += 86400000;
      outcome.nextDaily.event.key = 'daily-schedule-0600=' + new Date(outcome.nextDaily.due).toISOString().replace('.000Z', 'Z');
    }, 'different', 'nextDaily');
    check('tie-wrong-next-valve-run', outcome => { outcome.nextValve = null; }, 'different', 'nextValve');
    check('tie-changed-irrigation-decision', outcome => { outcome.durable.decision[0].action = 'SKIP'; }, 'different', 'decision');
    check('tie-changed-frame-confirmation', (_, trace) => {
      const frame = trace.events.find(event => event.type === 'radio-arrival' && event.frame?.port === 2).frame;
      frame.confirmed = !frame.confirmed;
    }, 'different', 'radio');
  }

  if (candidate.scenario === 'once-grace-expired-in-writer' && candidate.findings.onceGrace?.missed) {
    const proof = expiredOnceSwap(candidate);
    if (!proof) throw new Error('missing expired ONCE outcome or CLOSE writer chronology');
    const swapped = move(candidate, proof.pending, proof.reply);
    trial(onceSwapControls[0], candidate, swapped, [], true);
    const equivalent = results.at(-1);
    equivalent.pass &&= equivalent.raw.differences.length === 2 &&
      ['expected', 'actual'].every(side => equivalent.comparison.exemptions[side].some(e => e.rule === EXPIRED_ONCE_SWAP));

    function reject(name, mutate, index) {
      const trace = structuredClone(swapped);
      mutate(trace.events);
      trial(name, candidate, trace, [['actual', index]]);
      const rejected = results.at(-1);
      rejected.pass &&= ['expected', 'actual'].every(side =>
        !rejected.comparison.exemptions[side].some(e => e.rule === EXPIRED_ONCE_SWAP));
    }
    const late = swapped.events.findIndex(e => e.type === 'checkpoint' && e.id === 'settled');
    const close = swapped.events.find(e => e.type === 'radio-effect' && e.effect?.fn === 'enqueue');
    reject(onceSwapControls[1], events => events.splice(late, 0, { ...close,
      effect: { ...close.effect, id: 'late-once-control', port: 2, hex: '4102' } }), late);
    reject(onceSwapControls[2], events => { events[proof.schedule].row.once_state = 'FIRED'; }, proof.schedule);
    reject(onceSwapControls[3], events => { events[proof.pending].json.command_id = 'substituted-owner'; }, proof.pending);
    reject(onceSwapControls[4], events => { events[proof.pending].json.queue_id = 'substituted-receipt'; }, proof.pending);
  }

  if (['timer-cancel', 'ack-history'].includes(oracle.scenario)) {
    const exemption = compareTraces(oracle, oracle).exemptions.expected.find(e => e.proof);
    const arrival = oracle.events.findIndex(e => e.type === 'radio-arrival' && e.rpc === 'enqueue');
    const snapshot = exemption?.snapshot.events[0];
    if (!Number.isInteger(snapshot) || snapshot >= arrival) throw new Error('missing transaction-backed snapshot control target');
    trial('snapshot-after-radio-arrival', oracle, move(oracle, snapshot, arrival), [['actual', arrival]]);
  }
  return results;
}

module.exports = { measuredControls, auditOrder, onceSwapControls };
