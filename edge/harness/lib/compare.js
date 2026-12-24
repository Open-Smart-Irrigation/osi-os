'use strict';
// Compares two cassettes step by step after normalisation. Each step is
// judged on: status, contract headers, body, database diff, radio calls,
// MQTT publications and cloud HTTP requests. A difference anywhere fails the step.
const { make, clockPayload, anchorDayOf, anchorInstantOf, localDay } = require('./normalize');
const { isDeepStrictEqual } = require('node:util');

function firstDiff(a, b, p = '$') {
  if (isDeepStrictEqual(a, b)) return null;
  if (a && b && typeof a === 'object' && typeof b === 'object' && Array.isArray(a) === Array.isArray(b)) {
    const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
    for (const k of keys) {
      if (!(k in a)) return { path: p + '.' + k, expected: '<absent>', actual: b[k] };
      if (!(k in b)) return { path: p + '.' + k, expected: a[k], actual: '<absent>' };
      const d = firstDiff(a[k], b[k], p + '.' + k);
      if (d) return d;
    }
  }
  return { path: p, expected: a, actual: b };
}

// A changed column whose old and new value normalise to the same placeholder
// (for example a seconds-granularity timestamp rewritten in the same form) is
// clock noise: whether it changed depends on second boundaries. Known blind
// spot: "timestamp bumped" versus "not bumped" is not compared.
function dropVolatileChanges(db) {
  const out = {};
  for (const [table, d] of Object.entries(db || {})) {
    const changed = d.changed.map((r) => {
      const cols = {};
      for (const [c, v] of Object.entries(r.cols)) if (!isDeepStrictEqual(v.from, v.to)) cols[c] = v;
      return { ...r, cols };
    }).filter((r) => Object.keys(r.cols).length);
    if (d.added.length || d.removed.length || changed.length) out[table] = { ...d, changed };
  }
  return out;
}

// A cloud publish payload that is canonical JSON text (UTF-8 that survives the
// base64 round trip, and JSON.stringify(JSON.parse(text)) === text) is
// normalised inside like any other JSON text: same-form instants, UUIDs and
// epochs become placeholders, numbered with the rest of the cassette. The
// result is re-stringified, so key order, spacing, number spelling and every
// other byte still count. Anything else (binary, non-canonical JSON, a JSON
// scalar) stays the literal base64.
function cloudPayload(payload, n) {
  if (!n || typeof payload !== 'string') return payload;
  const raw = Buffer.from(payload, 'base64');
  if (raw.toString('base64') !== payload) return payload;
  const text = raw.toString('utf8');
  if (Buffer.from(text, 'utf8').toString('base64') !== payload) return payload;
  let parsed;
  try { parsed = JSON.parse(text); } catch { return payload; }
  if (!parsed || typeof parsed !== 'object' || JSON.stringify(parsed) !== text) return payload;
  return '<json-payload>' + JSON.stringify(n.value(parsed));
}

function cloudView() {
  const pending = { client: new Map(), broker: new Map() };
  let next = 1;
  return (packets, n) => (packets || []).map((packet) => {
    const p = { ...packet };
    if (p.cmd === 'publish' && p.payload !== undefined) p.payload = cloudPayload(p.payload, n);
    if (p.messageId !== undefined) {
      const ack = /^(puback|pubrec|pubcomp|suback|unsuback)$/.test(p.cmd);
      const origin = ack ? (p.direction === 'client' ? 'broker' : 'client') : p.direction;
      const ids = pending[origin];
      const id = p.messageId;
      if (!ids.has(id)) ids.set(id, next++);
      p.messageId = ids.get(id);
      if (ack && p.cmd !== 'pubrec' && p.forwarded !== false) ids.delete(id);
    }
    if (p.properties?.messageExpiryInterval !== undefined) {
      p.properties = { ...p.properties, messageExpiryInterval: '<seconds>' };
    }
    return p;
  });
}

// Path-scoped only: valve_settings.conditional_control_json, in an added row
// and in a changed column's from and to. In each opaque[] entry an owner_id in
// the local STREGA settings form is numbered (normalize.js stregaOwner) before
// the usual normalisation. The JSON text is rewritten only when it round-trips
// byte for byte; otherwise it stays as recorded. A value of the same form
// anywhere else (another field, array, column, table, a removed row, a body)
// stays exact.
function stregaOwners(db, n) {
  const settings = db?.valve_settings;
  if (!settings) return db;
  const owners = (text) => {
    if (typeof text !== 'string') return text;
    let control;
    try { control = JSON.parse(text); } catch { return text; }
    if (!control || typeof control !== 'object' || Array.isArray(control) || !Array.isArray(control.opaque) || JSON.stringify(control) !== text) return text;
    const opaque = control.opaque.map((e) => (e && typeof e === 'object' && !Array.isArray(e) && 'owner_id' in e ? { ...e, owner_id: n.stregaOwner(e.owner_id) } : e));
    return JSON.stringify({ ...control, opaque });
  };
  return { ...db, valve_settings: { ...settings,
    added: (settings.added || []).map((r) => ('conditional_control_json' in r ? { ...r, conditional_control_json: owners(r.conditional_control_json) } : r)),
    changed: (settings.changed || []).map((r) => {
      const col = r.cols?.conditional_control_json;
      return col ? { ...r, cols: { ...r.cols, conditional_control_json: { ...col, from: owners(col.from), to: owners(col.to) } } } : r;
    }) } };
}

// Path-scoped only: body.batchId of a history batch request, and last_batch_id
// of sync_history_cursors in an added row and in a changed column's from and
// to, are numbered (normalize.js historyBatch). A field of either name anywhere
// else stays exact.
const HISTORY_BATCHES = '/api/v1/sync/edge/history/batches';
function historyBatchIds(db, n) {
  const cursors = db?.sync_history_cursors;
  if (!cursors) return db;
  return { ...db, sync_history_cursors: { ...cursors,
    added: (cursors.added || []).map((r) => ('last_batch_id' in r ? { ...r, last_batch_id: n.historyBatch(r.last_batch_id) } : r)),
    changed: (cursors.changed || []).map((r) => {
      const col = r.cols?.last_batch_id;
      return col ? { ...r, cols: { ...r.cols, last_batch_id: { ...col, from: n.historyBatch(col.from), to: n.historyBatch(col.to) } } } : r;
    }) } };
}
const historyRequest = (r, n) => (r.path === HISTORY_BATCHES && r.body && typeof r.body === 'object' && 'batchId' in r.body
  ? { ...r, body: { ...r.body, batchId: n.historyBatch(r.body.batchId) } } : r);

// Accepted difference D3 (edge/DELTAS.md): for a failed ACK delivery 0.9 keeps
// part of the cloud's answer in command_ack_outbox.last_error, Go only the
// kind and the HTTP status. Where Go's text is exactly that short form of the
// 0.9 text, same kind and same status, the 0.9 side is read as the short form.
// Any other text on either side, and every other column, is compared as is.
function shortAckError(text) {
  const m = /^(?:(transport): \{"statusCode":(\d+),"payload":|(dead_letter): http (\d+) \{"payload":)/.exec(text);
  return m && `${m[1] || m[3]}: http ${m[2] || m[4]}`;
}
function ackErrors(expected, actual) {
  const theirs = expected?.command_ack_outbox, ours = actual?.command_ack_outbox;
  if (!theirs?.changed || !ours?.changed) return expected;
  const changed = theirs.changed.map((r) => {
    const go = ours.changed.find((o) => o.__rowid === r.__rowid)?.cols.last_error, was = r.cols.last_error;
    if (!was || !go) return r;
    const read = (side) => {
      const short = typeof was[side] === 'string' ? shortAckError(was[side]) : null;
      return short !== null && short === go[side] ? short : was[side];
    };
    return { ...r, cols: { ...r.cols, last_error: { ...was, from: read('from'), to: read('to') } } };
  });
  return { ...expected, command_ack_outbox: { ...theirs, changed } };
}

// Accepted difference (edge/DELTAS.md): when the cloud gives no answer to a
// history batch, or a status other than 2xx, 0.9 keeps its client's error text
// in sync_history_cursors.last_error and Go one fixed text. The 0.9 text is read
// as Go's where Go holds exactly that text and, on both sides, the row's new
// last_batch_id is the batch that failed in this step. As the old value of a
// later change it is read only if it is the very text that was read when it was
// written. A cursor that is removed or gets another identity loses that text,
// and a text still held then is compared as it is. Any other text, NULL and
// every other column are compared as they are. seen keeps, per row, Go's text
// (a column that keeps its text is not in the diff) and the 0.9 text read.
const BATCH_FAILED = 'History batch delivery failed';
function failedBatches(step, answers) {
  const refused = (a) => a?.route === 'batches' && !(a.status >= 200 && a.status < 300);
  return (step.cloudHttp || []).filter((r, i) => r.path === HISTORY_BATCHES && refused(answers?.[i])).map((r) => r.body?.batchId).filter(Boolean);
}
function batchErrors(expected, actual, answers, seen) {
  const theirs = expected.db?.sync_history_cursors, ours = actual.db?.sync_history_cursors;
  const failed = [failedBatches(expected, answers), failedBatches(actual, answers)];
  const moved = (r) => !!r && ('peer_node' in r.cols || 'table_name' in r.cols);
  const changed = theirs?.changed?.map((r) => {
    const id = r.__rowid, row = ours?.changed?.find((o) => o.__rowid === id), was = r.cols.last_error, text = seen.read.get(id);
    if (moved(r) || moved(row)) {
      seen.read.delete(id);
      return was || text === undefined ? r : { ...r, cols: { ...r.cols, last_error: { from: BATCH_FAILED, to: text } } };
    }
    if (!was) return r;
    seen.read.delete(id);
    if (!row) return r;
    const go = row.cols.last_error || { from: seen.go.get(id), to: seen.go.get(id) };
    const from = text !== undefined && was.from === text && go.from === BATCH_FAILED;
    const to = typeof was.to === 'string' && was.to !== '' && go.to === BATCH_FAILED
      && failed[0].includes(r.cols.last_batch_id?.to) && failed[1].includes(row.cols.last_batch_id?.to);
    if (to) seen.read.set(id, was.to);
    return { ...r, cols: { ...r.cols, last_error: { from: from ? BATCH_FAILED : was.from, to: to ? BATCH_FAILED : was.to } } };
  });
  for (const side of [theirs, ours]) for (const r of [...(side?.removed || []), ...(side?.added || [])]) seen.read.delete(r.__rowid);
  for (const r of ours?.removed || []) seen.go.delete(r.__rowid);
  for (const r of ours?.added || []) seen.go.set(r.__rowid, r.last_error);
  for (const r of ours?.changed || []) if (r.cols.last_error) seen.go.set(r.__rowid, r.cols.last_error.to);
  return changed ? { ...expected.db, sync_history_cursors: { ...theirs, changed } } : expected.db;
}

// Accepted difference (edge/DELTAS.md): the JSON state in the value column of an
// app_settings row whose key starts with history_repair_segment: may leave out
// its top-level budgetFailures, which reads as the number 0. Every other value of
// it, every other key and every other row are compared as they are. rows holds
// one side's key and recorded value per row, because the diff names only the
// rowid and the changed columns: a row whose key was not seen stays as recorded,
// and a value that moves to another key without a change is compared again under
// that key. If it was not seen, leaving the prefix is a difference by itself.
const isRepair = (key) => typeof key === 'string' && key.startsWith('history_repair_segment:');
function repairStates(db, rows, side) {
  const settings = db?.app_settings;
  if (!settings) return db;
  const read = (key, text) => {
    if (!isRepair(key) || typeof text !== 'string' || !/^\{[^]*\}$/.test(text)) return text;
    let state;
    try { state = JSON.parse(text); } catch { return text; }
    return Object.hasOwn(state, 'budgetFailures') ? text : JSON.stringify({ ...state, budgetFailures: 0 });
  };
  const whole = (r) => ({ ...r, value: read(r.key, r.value) });
  const changed = (settings.changed || []).map((r) => {
    const { key, value } = r.cols, known = rows.get(r.__rowid) || {};
    const was = key ? key.from : known.key, now = key ? key.to : known.key;
    rows.set(r.__rowid, { key: now, value: value ? value.to : known.value });
    const pair = value || (key && known.value !== undefined ? { from: known.value, to: known.value }
      : isRepair(was) && !isRepair(now) ? { from: null, to: `<not seen in this scenario: ${side}>` } : null);
    return pair ? { ...r, cols: { ...r.cols, value: { from: read(was, pair.from), to: read(now, pair.to) } } } : r;
  });
  for (const r of settings.removed || []) rows.delete(r.__rowid);
  for (const r of settings.added || []) rows.set(r.__rowid, { key: r.key, value: r.value });
  return { ...db, app_settings: { ...settings, added: (settings.added || []).map(whole), removed: (settings.removed || []).map(whole), changed } };
}

// Accepted difference (edge/DELTAS.md): Go sends occurred_at with every irrigation
// event of a bootstrap whose created_at it can read, 0.9 sends no time. The field
// is left out of the comparison only where 0.9 has none on that event and Go's is
// exactly the row's created_at as ISO UTC with milliseconds and Z. created_at is
// read from Go's own run (its dates are relative to that run's start), as the
// scenario's SQL left it before this step: a row that the backend added or changed
// in any column is not known here, and then the field is a difference. The row
// and both events must have the same event_id and the same event_uuid.
const BOOTSTRAPS = ['/api/v1/sync/edge/bootstrap', '/api/v1/sync/edge/bootstrap/conditional-irrigation-v1'];
function instantOf(created) {
  const m = typeof created === 'string'
    && /^(\d{4}-\d\d-\d\d)[ T](\d\d:\d\d:\d\d)(?:\.(\d+))?(?:[Zz]|([+-])([01]\d|2[0-3]):?([0-5]\d))?$/.exec(created.trim());
  if (!m) return null;
  const written = `${m[1]}T${m[2]}.${((m[3] || '') + '000').slice(0, 3)}Z`, ms = Date.parse(written);
  // Date.parse moves February 30 into March.
  if (Number.isNaN(ms) || new Date(ms).toISOString() !== written) return null;
  const utc = new Date(ms - Number((m[4] || '+') + (Number(m[5] || 0) * 60 + Number(m[6] || 0))) * 60000).toISOString();
  return /^\d{4}-/.test(utc) ? utc : null;
}
// The bootstrap names an event by the event_uuid of its payload, else by the
// gateway and the row number in 12 digits, where the column has 15.
function sentUuid(row) {
  let payload = null;
  try { payload = JSON.parse(row.payload_json ?? 'null'); } catch { return undefined; }
  return payload?.event_uuid ?? payload?.eventUuid ?? (typeof row.event_uuid === 'string' ? row.event_uuid.replace(/-000(\d{12})$/, '-$1') : undefined);
}
function eventTimes(expected, actual, seeded) {
  const eventsOf = (r) => (r?.method === 'POST' && BOOTSTRAPS.includes(r.path) && Array.isArray(r.body?.irrigationEvents) ? r.body.irrigationEvents : null);
  const isEvent = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
  return actual.cloudHttp?.map((r, i) => {
    const request = expected.cloudHttp?.[i], theirs = eventsOf(request), ours = eventsOf(r);
    if (!theirs || !ours || request.path !== r.path) return r;
    const irrigationEvents = ours.map((event, n) => {
      if (!isEvent(event) || !isEvent(theirs[n]) || !Object.hasOwn(event, 'occurred_at') || Object.hasOwn(theirs[n], 'occurred_at')) return event;
      const same = (s, id = s.id, uuid = sentUuid(s)) => Number.isInteger(id) && typeof uuid === 'string' && uuid !== ''
        && [event, theirs[n]].every((e) => e.event_id === id && e.event_uuid === uuid);
      const row = [...seeded.values()].find((s) => same(s));
      const at = row ? instantOf(row.created_at) : null;
      if (at === null || event.occurred_at !== at) return event;
      const { occurred_at, ...rest } = event;
      return rest;
    });
    return { ...r, body: { ...r.body, irrigationEvents } };
  });
}
function seedEvents(step, seeded) {
  const events = step.db?.irrigation_events, sql = step.kind === 'sql';
  for (const r of events?.removed || []) seeded.delete(r.__rowid);
  for (const r of (sql && events?.added) || []) seeded.set(r.__rowid, r);
  for (const r of events?.changed || []) {
    const row = seeded.get(r.__rowid);
    if (!sql) seeded.delete(r.__rowid);
    else if (row) seeded.set(r.__rowid, { ...row, ...Object.fromEntries(Object.entries(r.cols).map(([c, v]) => [c, v.to])) });
  }
}

// clocks holds one side's Gen1 clock push rows from earlier steps. A radio
// frame re-sent in a later step (a queue flush restores it) is normalised
// against that backend's own latest earlier CLOCK_SYNC row for the device,
// only when the frame equals that row byte for byte, with the same 5 s bound
// against the row's intent_at. A frame equal only to an older, superseded row
// stays literal, so a backend that re-sends a stale frame cannot pass by
// matching its own older row (confirm-B2 S3).
function view(step, n, cloud = cloudView(), clocks = []) {
  const v = { kind: step.kind };
  if (step.response) {
    v.status = step.response.status;
    v.headers = n.value(step.response.headers);
    v.body = n.value(step.response.json !== null ? step.response.json : step.response.text);
    v.bomUtf8 = step.response.bomUtf8;
  }
  const pushes = step.db?.valve_schedule_pushes;
  const clockPushes = (pushes?.added || []).filter((p) => p.purpose === 'CLOCK_SYNC' && p.fport === 12);
  const db = stregaOwners(clockPushes.length ? { ...step.db, valve_schedule_pushes: { ...pushes,
    added: pushes.added.map((p) => clockPushes.includes(p) ? { ...p, payload_hex: clockPayload(p.payload_hex, p.transport_json, p.queued_at) } : p) } } : step.db, n);
  v.db = dropVolatileChanges(n.value(historyBatchIds(db, n)));
  v.radio = n.value((step.radio || []).map(({ id, ...r }) => {
    const same = (p) => p.device_eui === r.eui && p.payload_hex === r.hex;
    const latest = clocks.findLast((p) => p.device_eui === r.eui);
    const push = r.fn === 'enqueue' && r.port === 12 && (clockPushes.find(same) || (latest && same(latest) ? latest : null));
    return push ? { ...r, hex: clockPayload(r.hex, push.transport_json) } : r;
  }));
  clocks.push(...clockPushes);
  v.mqtt = n.value((step.mqtt || []).map((m) => { let p; try { p = JSON.parse(m.payload); } catch { p = m.payload; } return { topic: m.topic, payload: p }; }));
  // The broker's acknowledgements interleave with the client's publishes by
  // timing alone: the shipped Node-RED backend was recorded both waiting for
  // each PUBACK and publishing the next message first. Compare each direction's
  // packets in its own order (client publishes stay strictly ordered, and every
  // broker packet must still appear, in order), not their interleaving.
  const packets = cloud(step.cloud, n);
  v.cloud = { client: packets.filter((p) => p.direction !== 'broker'), broker: packets.filter((p) => p.direction === 'broker') };
  // In arrival order: these requests are not reordered or paired up.
  v.cloudHttp = n.value((step.cloudHttp || []).map((r) => historyRequest(r, n)));
  return v;
}

function compare(expected, actual, { ignore = [] } = {}) {
  const ne = make(anchorDayOf(expected)), na = make(anchorDayOf(actual));
  const ce = cloudView(), ca = cloudView();
  const ke = [], ka = [];
  const results = [];
  const byId = new Map(actual.steps.map((s) => [s.id, s]));
  // Both sides ran the recording's script, so its answers are theirs too.
  const script = new Map((expected.scenarios || []).flatMap((s) => (s.steps || []).map((st) => [s.name + '/' + st.id, { scenario: s, answers: st.cloudHttp }])));
  // A scenario starts from a new snapshot (run.js): nothing seen before it counts.
  let scenario, seen, settings, seeded;
  for (const recorded of expected.steps) {
    const ran = byId.get(recorded.id);
    if (!ran) { results.push({ id: recorded.id, pass: false, failures: [{ area: 'missing-step' }] }); continue; }
    const source = script.get(recorded.id);
    if (!seen || source?.scenario !== scenario) { scenario = source?.scenario; seen = { go: new Map(), read: new Map() }; settings = [new Map(), new Map()]; seeded = new Map(); }
    const read = batchErrors(recorded, ran, source?.answers, seen);
    const e = { ...recorded, db: repairStates(ackErrors(read, ran.db), settings[0], 'expected') };
    const a = { ...ran, db: repairStates(ran.db, settings[1], 'actual'), cloudHttp: eventTimes(recorded, ran, seeded) };
    seedEvents(ran, seeded);
    // A step marked anchorTimeZone computes "today" in that zone: each side's
    // dates are relative to its own local day there, so the result does not
    // depend on the hour of either run.
    const zone = e.anchorTimeZone || a.anchorTimeZone;
    const ve = zone ? ne.withAnchorDay(localDay(anchorInstantOf(expected), zone), () => view(e, ne, ce, ke)) : view(e, ne, ce, ke);
    const va = zone ? na.withAnchorDay(localDay(anchorInstantOf(actual), zone), () => view(a, na, ca, ka)) : view(a, na, ca, ka);
    const failures = [];
    if (a.error || e.error) failures.push({ area: 'step-error', expected: e.error || null, actual: a.error || null });
    for (const area of ['status', 'headers', 'body', 'bomUtf8', 'db', 'radio', 'mqtt', 'cloud', 'cloudHttp']) {
      if (ignore.includes(area) || ignore.includes(e.id + ':' + area)) continue;
      const d = firstDiff(ve[area], va[area]);
      if (d) failures.push({ area, ...d });
    }
    // Every /sys and /proc entry of a synthetic host, exactly as recorded.
    const host = firstDiff(e.host, a.host);
    if (host) failures.push({ area: 'host', ...host });
    const warnings = [];
    if (!failures.length && JSON.stringify(ve.body) !== JSON.stringify(va.body)) warnings.push({ area: 'body-key-order' });
    results.push({ id: e.id, pass: failures.length === 0, failures, warnings });
  }
  // Found over the whole run, some of it only after the backend stopped.
  if (expected.cloudHttpProblems?.length || actual.cloudHttpProblems?.length) {
    results.push({ id: 'cloud-http-run', pass: false, failures: [{ area: 'cloud-http-script', expected: expected.cloudHttpProblems || [], actual: actual.cloudHttpProblems || [] }], warnings: [] });
  }
  return { pass: results.every((r) => r.pass), passed: results.filter((r) => r.pass).length, total: results.length, results };
}
module.exports = { compare, firstDiff, view, cloudPayload };
