'use strict';

const { isDeepStrictEqual } = require('node:util');
const { make } = require('../lib/normalize');
const { VALVE } = require('./scenarios');

// Keep arrays in observation order, including arrays stored as JSON text.
function orderedKeys(value) {
  if (Array.isArray(value)) return value.map(orderedKeys);
  if (typeof value === 'string' && ((value.startsWith('{') && value.endsWith('}')) ||
      (value.startsWith('[') && value.endsWith(']')))) {
    try { return JSON.stringify(orderedKeys(JSON.parse(value))); } catch { return value; }
  }
  if (value === null || typeof value !== 'object') return value;
  return Object.fromEntries(Object.keys(value).sort().map((key) => [key, orderedKeys(value[key])]));
}

function traceNormalizer(identities) {
  const byValue = new Map();
  for (const [role, value] of Object.entries(identities)) {
    if (!role || typeof value !== 'string' || !value) throw new TypeError('trace identity needs a role and value');
    const key = value.toLowerCase();
    if (byValue.has(key)) throw new TypeError('trace identity has more than one role: ' + role);
    byValue.set(key, role);
  }
  return make(undefined, { opaqueId(kind, value) {
    const role = byValue.get(value.toLowerCase());
    if (!role) return value;
    const casing = kind === 'uuid' && value !== value.toLowerCase() ? ':upper' : '';
    return `<trace-id:${kind}:${role}>${casing}`;
  } });
}

function normalizeEvent(event, normalizer) {
  if (event?.type === 'mqtt-input') return event;
  const normalized = normalizer.value(orderedKeys(event));
  if (event?.type === 'sql-effect' && event.table === 'device_data') {
    // These timestamps came from the input fixture, not from the edge clock.
    normalized.row.recorded_at = event.row.recorded_at;
  }
  return normalized;
}

function firstDifference(expected, actual, expectedIDs = {}, actualIDs = {}) {
  if (!Array.isArray(expected) || !Array.isArray(actual)) throw new TypeError('expected two event arrays');
  const left = traceNormalizer(expectedIDs), right = traceNormalizer(actualIDs);
  for (let index = 0; index < Math.max(expected.length, actual.length); index++) {
    const a = index < expected.length ? normalizeEvent(expected[index], left) : null;
    const b = index < actual.length ? normalizeEvent(actual[index], right) : null;
    if (index >= expected.length || index >= actual.length || !isDeepStrictEqual(a, b)) {
      return { index, expected: a, actual: b };
    }
  }
  return null;
}

function isIndependentValveEffect(event, history) {
  if (event.type === 'http-response') return event.id === history.request;
  if (event.type !== 'sql-effect') return false;
  switch (event.table) {
    case 'valve_actuation_expectations':
    case 'applied_commands':
      return event.row.device_eui === history.valve;
    case 'actuator_log':
    case 'devices':
      return event.row.deveui === history.valve;
    default:
      return false;
  }
}

function firstTraceDifference(expected, actual) {
  if (expected.scenario !== actual.scenario) throw new Error('trace scenarios differ');
  return firstDifference(expected.events, actual.events, expected.identities, actual.identities);
}

function provenUnlinked(trace) {
  return trace.fixture?.unlinkedBefore === true && trace.fixture?.unlinkedAfter === true &&
    !trace.events.some(e => e.table === 'sync_history_dirty_keys' ||
      (e.table === 'sync_link_state' && e.row.linked !== 0));
}

function rollbackControl(trace) {
  const proof = trace.snapshotAbort;
  return ['node-red', 'go'].every(side => proof?.[side]?.length >= 3 &&
    proof[side].every(run => run.faultOp === (side === 'go' ? 'INSERT' : 'UPDATE') &&
      run.expectations === 0 && run.journalWrites === 0 && run.radioArrivals === 0 &&
      run.status >= 400 && run.traceFile));
}

function snapshotPair(left, right) {
  if (!left || !right || left.type !== 'sql-effect' || right.type !== 'sql-effect' ||
      left.table !== 'valve_actuation_expectations' || right.table !== left.table ||
      left.operation !== 'INSERT' || right.operation !== 'UPDATE' ||
      right.journalSeq !== left.journalSeq + 1) return false;
  const { transport_json: before, ...original } = left.row;
  const { transport_json: after, ...updated } = right.row;
  if (before !== null || typeof after !== 'string' || !isDeepStrictEqual(original, updated)) return false;
  let snapshot;
  try { snapshot = JSON.parse(after); } catch { return false; }
  return snapshot?.effect_snapshot !== null && typeof snapshot?.effect_snapshot === 'object' &&
    !Array.isArray(snapshot.effect_snapshot) && Object.keys(snapshot).length === 1;
}

function committedReservation(trace, id) {
  return trace.reservationTransactions?.find(tx => tx.expectation === id &&
    Number.isInteger(tx.begin) && tx.begin < tx.insert && tx.insert < tx.snapshot && tx.snapshot < tx.commit &&
    Number.isInteger(tx.commit) && tx.generation > 0);
}

function historyInsert(e, history) {
  return e.type === 'sql-effect' && e.operation === 'INSERT' &&
    e.table === 'device_data' && e.row.deveui === history.sensor;
}

function verifiedHistory(trace) {
  const history = trace.fixture?.history;
  const eui = /^[0-9A-F]{16}$/;
  if (history?.verifiedBefore !== true || history.verifiedAfter !== true ||
      !eui.test(history.sensor) || !eui.test(history.valve) || history.sensor === history.valve ||
      typeof history.topic !== 'string' || !(history.request && history.release && history.settled) ||
      history.release === history.settled) return null;
  const stimuli = trace.events.filter(e => e.type === 'http-arrival');
  const mqtt = trace.events.filter(e => e.type === 'mqtt-input');
  if (stimuli.length !== 1 || stimuli[0].id !== history.request || stimuli[0].method !== 'POST' ||
      stimuli[0].path !== '/api/valve/' + history.valve || stimuli[0].body?.action !== 'OPEN_FOR_DURATION' ||
      !mqtt.length || !history.topic.endsWith('/device/' + history.sensor.toLowerCase() + '/event/up') ||
      mqtt.some(e => e.topic !== history.topic)) return null;
  return history;
}

function point(entry) {
  return { events: entry.raw, journalSeq: entry.event.journalSeq, sqliteMs: entry.event.sqliteMs };
}

// The detached read ran in the response writer before it emitted headers.
// Match it to the receipt the caller saw and to the committed journal rows.
function auditEvidence(trace) {
  if (trace.scenario !== 'ack-history') return null;
  if (!['node-red', 'go'].every(side => trace.auditHoldProof?.[side]?.length === 3 &&
      trace.auditHoldProof[side].every(run => run.traceFile && run.before.accepted && run.before.target === 'OPEN' &&
        run.before.audits === 0 && run.before.device === VALVE && run.before.receipt &&
        run.before.replyReceived === (side === 'node-red') && run.after.status === 202 && run.after.audits === 1 &&
        Number.isFinite(run.replyMs) && Number.isFinite(run.releasedMs) &&
        (run.replyMs < run.releasedMs) === run.before.replyReceived))) return null;
  const events = trace.events;
  const reply = events.findIndex(e => e.type === 'http-response' && e.id === 'history-open' && e.status === 202);
  const body = events[reply]?.json;
  if (body?.deveui !== VALVE || body.action !== 'OPEN_FOR_DURATION' ||
      body.transportPhase !== 'ACCEPTED' || !body.command_id || !body.queue_id) return null;
  if (events.filter(e => e.type === 'http-response' && e.id === 'history-open').length !== 1 ||
      trace.replyVisibility?.length !== 1) return null;
  const witness = trace.replyVisibility[0];
  const row = witness.evidence?.[0];
  if (witness.key !== 'history-open' || !witness.runtimeFile || !Number.isInteger(witness.line) ||
      witness.evidence?.length !== 1 || row.device_eui !== VALVE || row.command_id !== body.command_id ||
      row.queue_id !== body.queue_id || row.phase !== 'ACCEPTED' || row.target_state !== 'OPEN' ||
      !Number.isInteger(row.journal_seq)) return null;
  const receipt = events.findLastIndex((e, i) => i < reply && e.type === 'sql-effect' &&
    e.table === 'valve_actuation_expectations' && e.row.expectation_id === row.expectation_id);
  const target = events.findLastIndex((e, i) => i < reply && e.type === 'sql-effect' &&
    e.table === 'devices' && e.row.deveui === VALVE);
  if (receipt < 0 || target <= receipt || events[target].operation !== 'UPDATE' ||
      events[target].row.target_state !== 'OPEN' || events[target].journalSeq > row.journal_seq ||
      events[receipt].operation !== 'UPDATE' || events[receipt].journalSeq >= events[target].journalSeq ||
      events[receipt].row.device_eui !== VALVE || events[receipt].row.command_id !== body.command_id) return null;
  let accepted;
  try { accepted = JSON.parse(events[receipt].row.transport_json); } catch { return null; }
  if (accepted?.phase !== 'ACCEPTED' || accepted.queue_id !== body.queue_id) return null;
  const radio = events.findIndex(e => e.type === 'radio-reply' && e.rpc === 'enqueue' && e.eui === VALVE &&
    e.code === 0 && e.receipt === body.queue_id);
  if (radio < 0 || radio >= receipt || events.filter(e => e.type === 'radio-arrival' && e.rpc === 'enqueue' && e.eui === VALVE).length !== 1) return null;
  const audits = events.flatMap((e, i) => e.type === 'sql-effect' && e.table === 'actuator_log' &&
    e.operation === 'INSERT' && e.row.deveui === VALVE && e.row.action === body.action &&
    e.row.duration_minutes === body.duration_minutes ? [i] : []);
  if (audits.length !== 1 || audits[0] <= target) return null;
  return { receipt, target, reply, audit: audits[0], radio, commandId: body.command_id, queueId: body.queue_id, witness,
    auditHoldControls: Object.values(trace.auditHoldProof).flat().map(run => run.traceFile) };
}

function orderAcceptedAudit(entries, exemptions, proof) {
  if (!proof) return;
  const reply = entries.findIndex(e => e.raw.length === 1 && e.raw[0] === proof.reply);
  const audit = entries.findIndex(e => e.raw.length === 1 && e.raw[0] === proof.audit);
  if (reply < 0 || audit < 0 || Math.abs(reply - audit) !== 1) return;
  exemptions.push({ rule: 'history-202-audit-after-visible-acceptance-and-open-target',
    reply: point(entries[reply]), audit: point(entries[audit]), proof,
    observedOrder: reply < audit ? 'reply-before-audit' : 'audit-before-reply' });
  if (audit < reply) [entries[reply], entries[audit]] = [entries[audit], entries[reply]];
}

function preparedTrace(trace, policy) {
  const exemptions = [];
  const raw = trace.events.map((event, index) => ({ event, raw: [trace.rawLocations?.[index] ?? index] }));
  const folded = [];
  for (let i = 0; i < raw.length; i++) {
    const current = raw[i];
    const next = raw[i + 1];
    const proof = policy.snapshot && trace.side === 'node-red' && snapshotPair(current.event, next?.event) &&
      committedReservation(trace, current.event.row.expectation_id);
    if (!proof) {
      folded.push(current);
      continue;
    }
    folded.push({ event: { ...current.event, row: next.event.row }, raw: [...current.raw, ...next.raw] });
    exemptions.push({ rule: 'unlinked-snapshot-in-one-transaction', insert: point(current), snapshot: point(next), proof,
      rollbackControls: Object.values(trace.snapshotAbort).flat().map(control => control.traceFile) });
    i++;
  }
  const window = policy.history;
  if (!window) return { entries: folded, exemptions };
  const release = policy.mutant ? 'enqueue-ack-during-history' : window.release;
  const start = folded.findIndex(({ event }) => event.type === 'checkpoint' && event.id === release);
  const end = folded.findIndex(({ event }) => event.type === 'checkpoint' && event.id === window.settled);
  if (start < 0 || end <= start) return { entries: folded, exemptions };
  const ordered = folded.slice(0, start + 1);
  const history = [];
  for (const entry of folded.slice(start + 1, end)) {
    const e = entry.event;
    if (historyInsert(e, window)) {
      history.push(entry);
      continue;
    }
    if (!isIndependentValveEffect(e, window) && !(policy.mutant && e.id === window.release)) {
      ordered.push(...history.splice(0));
    }
    ordered.push(entry);
  }
  ordered.push(...history, ...folded.slice(end));
  for (const [index, entry] of ordered.entries()) {
    if (historyInsert(entry.event, window) && entry !== folded[index]) {
      exemptions.push({ rule: 'independent-unlinked-sensor-in-writer-release-window',
        from: point(entry), comparedIndex: index, fence: folded[start].raw, fixture: window });
    }
  }
  orderAcceptedAudit(ordered, exemptions, policy.audit && auditEvidence(trace));
  return { entries: ordered, exemptions };
}

const opaqueId = /[\da-f]{8}-[\da-f]{4}-[\da-f]{4}-[\da-f]{4}-[\da-f]{12}|(?<![\da-f])[\da-f]{32}(?![\da-f])/gi;

function normalizeControlled(value, identities, observeUptime, key = '', parent = '') {
  if (parent === 'attempt_receipt' && key === 'uptime_ms' && Number.isSafeInteger(value) && value > 0) {
    observeUptime();
    return '<host-uptime-ms>';
  }
  if (Array.isArray(value)) return value.map(item => normalizeControlled(item, identities, observeUptime, '', key));
  if (value && typeof value === 'object') {
    return Object.fromEntries(Object.keys(value).sort().map(name =>
      [name, normalizeControlled(value[name], identities, observeUptime, name, key)]));
  }
  if (typeof value !== 'string') return value;
  if (value.startsWith('{') || value.startsWith('[')) {
    let parsed;
    try { parsed = JSON.parse(value); } catch { /* The original string is evidence. */ }
    if (parsed) return { '<json-text>': normalizeControlled(parsed, identities, observeUptime, key) };
  }
  return value.replace(opaqueId, known => {
    const role = identities.get(known.toLowerCase());
    return role ? '<trace-id:' + role + '>' + (known !== known.toLowerCase() ? ':upper' : '') : known;
  });
}

// This explicit observation proof also records the host kernel's uptime.
// The fixture controls wall time and observes the same accepted open on A.
function uplinkObservationProof(trace, event) {
  if (trace.scenario !== 'uplink-behind-held-a' || event.type !== 'sql-effect' ||
      event.table !== 'valve_actuation_expectations' || event.operation !== 'UPDATE') return null;
  const row = event.row;
  const id = trace.identities?.['open/expectation'];
  const command = trace.identities?.['open/command'] || id;
  const receipt = trace.identities?.['open/receipt'];
  if (!id || !receipt || row.expectation_id !== id || row.command_id !== command ||
      row.device_eui !== VALVE || row.reconciliation_state !== 'OBSERVED_RUNNING') return null;
  let transport;
  try { transport = JSON.parse(row.transport_json); } catch { return null; }
  const observation = transport?.observation;
  const proof = observation?.proof;
  if (transport?.phase !== 'ACCEPTED' || transport.queue_id !== receipt ||
      observation?.source !== 'explicit_report' || observation.report_only !== false ||
      Date.parse(observation.observed_at) !== trace.anchor || Date.parse(proof?.checked_at) !== trace.anchor ||
      !proof?.boot_id || proof.boot_id !== transport.attempt_receipt?.boot_id ||
      !Number.isSafeInteger(transport.attempt_receipt.uptime_ms) || transport.attempt_receipt.uptime_ms <= 0 ||
      !Number.isSafeInteger(proof.uptime_ms) || proof.uptime_ms < transport.attempt_receipt.uptime_ms) return null;
  return transport;
}

function normalizedEntries(trace, { entries, exemptions }, raw) {
  const legacy = traceNormalizer(trace.identities || {});
  const identities = new Map(Object.entries(trace.identities || {}).map(([role, id]) => [id.toLowerCase(), role]));
  return entries.map(entry => {
    const { journalSeq, sqliteMs, ...event } = entry.event;
    const transport = !raw && uplinkObservationProof(trace, event);
    if (transport) {
      const proof = transport.observation.proof;
      exemptions.push({ rule: 'held-valve-uplink-observation-host-uptime', at: point(entry), uptimeMs: proof.uptime_ms });
      proof.uptime_ms = '<host-uptime-ms>';
      event.row = { ...event.row, transport_json: JSON.stringify(transport) };
    }
    const value = trace.version !== 2 ? normalizeEvent(event, legacy) :
      event.type === 'mqtt-input' ? event : normalizeControlled(event, identities, () => {
        exemptions.push({ rule: 'host-kernel-uptime-stamp', at: point(entry) });
      });
    return { at: point(entry), value };
  });
}

// Resynchronise on equal events. Each gap is a positional comparison, so a
// moved effect remains an insertion/removal or replacement with raw addresses.
// No event is sorted or discarded by alignment.
function allDifferences(left, right) {
  const same = (i, j) => isDeepStrictEqual(left[i].value, right[j].value);
  const size = (left.length + 1) * (right.length + 1);
  if (size > 4_000_000) throw new RangeError('trace exceeds alignment budget');
  const width = right.length + 1;
  const lcs = new Uint16Array(size);
  for (let i = left.length - 1; i >= 0; i--) {
    for (let j = right.length - 1; j >= 0; j--) {
      const cell = i * width + j;
      lcs[cell] = same(i, j) ? 1 + lcs[cell + width + 1] : Math.max(lcs[cell + width], lcs[cell + 1]);
    }
  }
  const differences = [];
  function gap(i, j, endI, endJ) {
    while (i < endI || j < endJ) {
      const a = i < endI ? i++ : null;
      const b = j < endJ ? j++ : null;
      differences.push({
        expected: a === null ? null : { index: a, ...left[a] },
        actual: b === null ? null : { index: b, ...right[b] },
      });
    }
  }
  let i = 0, j = 0, fromI = 0, fromJ = 0;
  while (i < left.length && j < right.length) {
    if (same(i, j)) {
      gap(fromI, fromJ, i, j);
      fromI = ++i;
      fromJ = ++j;
    } else if (lcs[(i + 1) * width + j] >= lcs[i * width + j + 1]) i++;
    else j++;
  }
  gap(fromI, fromJ, left.length, right.length);
  return differences;
}

const EXPIRED_ONCE_SWAP = 'expired-once-pending-vs-close-202-observation';

function expiredOnceSwap(trace) {
  if (trace.version !== 2 || trace.side !== 'go' || trace.scenario !== 'once-grace-expired-in-writer' ||
      !trace.fixtureSha256 || !provenUnlinked(trace)) return null;
  const f = trace.findings?.onceGrace;
  const send = f?.closeSend;
  const settlement = f?.settlement;
  const manual = f?.manual;
  const identities = trace.identities;
  if (!f?.crossed || !f.missed || f.fired || f.owner || f.opens?.length !== 0 ||
      f.boundaryMs !== 600000 || f.releaseAgeMs !== f.boundaryMs + 1000 || f.entered?.wallMs !== f.releaseAt ||
      f.releaseAt - Date.parse(settlement?.fire_at) !== f.releaseAgeMs ||
      f.queued?.kind !== 'valve-writer-wait' || f.queued.key !== 'once' || f.queued.wallMs + 6000 !== f.releaseAt ||
      f.entered?.kind !== 'valve-writer-enter' || f.entered.key !== 'once' ||
      !Number.isSafeInteger(send?.sentAt) || !Number.isSafeInteger(send?.writerEntry) || send.sentAt < 0 || send.writerEntry <= send.sentAt ||
      send.event?.kind !== 'http-send' || send.event.key !== 'close-holding-once' ||
      send.event.wallMs !== f.releaseAt || !(send.event.monoMs <= f.entered.monoMs) ||
      settlement?.once_state !== 'SKIPPED' || settlement.intent_state !== 'SKIPPED' || settlement.missed !== 1 ||
      !settlement.command_id || settlement.command_id !== identities?.['once/command'] ||
      manual?.device_eui !== VALVE || manual.phase !== 'ACCEPTED' || !manual.queue_id ||
      manual.queue_id !== identities?.['open/receipt'] || manual.expectation_id !== identities?.['open/expectation'] ||
      !manual.command_id || manual.command_id !== (identities?.['open/command'] || manual.expectation_id) ||
      manual.command_id === settlement.command_id) return null;

  const events = trace.events;
  const positions = predicate => events.flatMap((e, i) => predicate(e) ? [i] : []);
  const sql = (e, table, op) => e.type === 'sql-effect' && e.source === 'sqlite-committed-trigger' &&
    e.table === table && (!op || e.operation === op);
  const replies = positions(e => e.type === 'http-response' && e.id === 'close-holding-once');
  const intents = positions(e => sql(e, 'valve_once_dispatch_intents'));
  const schedules = positions(e => sql(e, 'valve_schedules'));
  const frames = positions(e => e.type === 'radio-effect' && e.effect?.fn === 'enqueue');
  const missed = positions(e => sql(e, 'irrigation_events') && e.row.reason === 'one_time_missed');
  if (replies.length !== 1 || intents.length !== 2 || schedules.length !== 1 || frames.length !== 1 || missed.length !== 2) return null;
  const [reply] = replies;
  const [pending, skipped] = intents;
  const [schedule] = schedules;
  const [frame] = frames;
  const [missedUpdate, missedInsert] = missed;
  const a = events[pending], b = events[skipped], c = events[schedule], d = events[missedInsert], u = events[missedUpdate];
  const body = events[reply].json;
  const accepted = positions(e => {
    if (!sql(e, 'valve_actuation_expectations', 'UPDATE') || e.row.device_eui !== VALVE ||
        e.row.command_id !== manual.command_id || e.row.expectation_id !== manual.expectation_id) return false;
    const transport = objectText(e.row.transport_json);
    return transport?.phase === 'ACCEPTED' && transport.queue_id === manual.queue_id;
  });
  const settled = positions(e => e.type === 'checkpoint' && e.id === 'settled');
  const terminal = events[settled[0]];
  const tickRelease = positions(e => e.type === 'barrier-release' && e.id === 'same-valve-close/enqueue-reply');
  const payload = objectText(d.row.payload_json);
  if (accepted.length !== 1 || settled.length !== 1 || tickRelease.length !== 1 ||
      !(frame < tickRelease[0] && tickRelease[0] < accepted[0] && accepted[0] < Math.min(reply, pending)) ||
      Math.abs(pending - reply) !== 1 || !(Math.max(reply, pending) < skipped && skipped < schedule &&
        schedule < missedUpdate && missedUpdate < missedInsert && missedInsert < settled[0]) ||
      !isDeepStrictEqual(terminal.state, [manual]) || !isDeepStrictEqual(terminal.queue, [manual.queue_id]) ||
      events[frame].effect.eui !== VALVE || events[frame].effect.port !== 1 || events[frame].effect.id !== manual.queue_id ||
      events[reply].status !== 202 || body?.action !== 'CLOSE' || body.deveui !== VALVE || body.transportPhase !== 'ACCEPTED' ||
      body.queue_id !== manual.queue_id || body.command_id !== manual.command_id ||
      a.operation !== 'INSERT' || a.row.state !== 'PENDING' || b.operation !== 'UPDATE' || b.row.state !== 'SKIPPED' ||
      !a.row.schedule_uuid || ![a, b].every(e => e.row.device_eui === VALVE && e.row.schedule_uuid === a.row.schedule_uuid &&
        e.row.command_id === settlement.command_id && e.row.attempted_at === null) ||
      c.operation !== 'UPDATE' || c.row.device_eui !== VALVE || c.row.schedule_uuid !== a.row.schedule_uuid ||
      c.row.once_state !== 'SKIPPED' || c.row.once_fired_at !== null ||
      u.operation !== 'UPDATE' || d.operation !== 'INSERT' || !d.row.id || u.row.id !== d.row.id ||
      ![u, d].every(e => e.row.valve_deveui === VALVE && e.row.action === 'SKIP' && e.row.payload_json === d.row.payload_json) ||
      payload?.schedule_uuid !== a.row.schedule_uuid || payload.fire_at !== settlement.fire_at) return null;
  return { pending, reply, accepted: accepted[0], skipped, schedule, missedUpdate, missedInsert,
    closeSendLine: send.sentAt, writerEntryLine: send.writerEntry };
}

function objectText(text) {
  try { return JSON.parse(text); } catch { return null; }
}

function allowExpiredOnceSwap(expected, actual, left, right, exemptions) {
  if (expected.anchor !== actual.anchor || expected.fixtureSha256 !== actual.fixtureSha256) return;
  const a = expiredOnceSwap(expected);
  const b = expiredOnceSwap(actual);
  if (!a || !b || a.pending !== b.reply || a.reply !== b.pending) return;
  const compared = ['pending', 'reply', 'accepted', 'skipped', 'schedule', 'missedUpdate', 'missedInsert'];
  if (!compared.every(name => isDeepStrictEqual(left[a[name]].value, right[b[name]].value))) return;
  // Preserve all rows and compare the observed pair in the same order as the
  // first run. The exemption identifies both raw positions and the witnesses.
  [right[b.pending], right[b.reply]] = [right[b.reply], right[b.pending]];
  for (const [side, proof] of [['expected', a], ['actual', b]]) {
    exemptions[side].push({ rule: EXPIRED_ONCE_SWAP, ...proof });
  }
}

function compareTraces(expected, actual, { raw = false, mutant = false } = {}) {
  if (expected.scenario !== actual.scenario) throw new Error('trace scenarios differ');
  const unlinked = provenUnlinked(expected) && provenUnlinked(actual);
  const history = unlinked && !raw && verifiedHistory(expected);
  const policy = { history: history && isDeepStrictEqual(history, verifiedHistory(actual)) ? history : null,
    snapshot: unlinked && !raw &&
    rollbackControl(expected) && rollbackControl(actual),
    audit: unlinked && !raw && Boolean(auditEvidence(expected) && auditEvidence(actual)), mutant };
  const a = preparedTrace(expected, policy);
  const b = preparedTrace(actual, policy);
  const left = normalizedEntries(expected, a, raw);
  const right = normalizedEntries(actual, b, raw);
  const exemptions = { expected: a.exemptions, actual: b.exemptions };
  if (!raw) allowExpiredOnceSwap(expected, actual, left, right, exemptions);
  return { differences: allDifferences(left, right), exemptions };
}

function reorderEnqueue(trace) {
  const effect = trace.events.findIndex(event => event.type === 'radio-effect' && event.effect.fn === 'enqueue');
  const ack = trace.events.findIndex(event => event.type === 'radio-reply' && event.rpc === 'enqueue');
  if (effect < 0 || ack <= effect) return null;
  const events = trace.events.slice();
  [events[effect], events[ack]] = [events[ack], events[effect]];
  return { scenario: trace.scenario, events, identities: trace.identities };
}

module.exports = { auditEvidence, uplinkObservationProof, compareTraces, expiredOnceSwap, EXPIRED_ONCE_SWAP,
  firstDifference, firstTraceDifference, historyInsert, isIndependentValveEffect, reorderEnqueue };

if (require.main === module) {
  try {
    const { readFileSync } = require('node:fs');
    const files = process.argv.slice(2);
    if (files.length !== 2) throw new Error('usage: node compare.js EXPECTED.json ACTUAL.json');
    const traces = files.map(file => {
      const trace = JSON.parse(readFileSync(file, 'utf8'));
      if (trace.error || trace.cleanupError) throw new Error('incomplete trace: ' + file);
      return trace;
    });
    const comparison = compareTraces(...traces);
    console.log(JSON.stringify(comparison, null, 2));
    process.exitCode = comparison.differences.length ? 1 : 0;
  } catch (error) {
    console.error(error.message);
    process.exitCode = 2;
  }
}
