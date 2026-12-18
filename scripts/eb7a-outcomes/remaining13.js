'use strict';
// The 13 scenarios that had no driver at checkpoint 2: six cancel scenarios, the flush
// collateral scenario and six edge refusals. Each driver calls the real producer the plan
// names (cancelActuation, liveWriteExpectation + liveEncoder, reserveValveCommand,
// validateScheduleInput, the valve API route, the policy API and store), records what it
// did, and hands the projector only raw producer results. Rules for this file:
//   - a fixture's expected value never reaches a producer or the projector; the fixture is
//     read after the producer has answered, to decide which fields are comparable;
//   - a fixture field with no signed mapping is listed under `withheld` with its blocker
//     and is never compared;
//   - a producer that answers differently from the fixture is recorded (`recordOnly`), not
//     hidden and not counted as a pass;
//   - nothing here edits a producer, dispatch.js, flows or a fixture.
const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const path = require('node:path');
const H = require('./harness');

const EUI = H.FIXTURE_EUI;
const T = (s) => Date.parse(s);
const T0 = T('2026-11-20T06:00:00Z');
const types = (c) => c.input.events.map((e) => e.type);
const hexOf = (b64) => Buffer.from(String(b64 || ''), 'base64').toString('hex');
const nodeRed = (profile) => path.join(H.valveDir(profile), '..');

// ChirpStack double that records every call by phase: reads with what they returned,
// flushes with the queue they emptied, enqueues with the frame.
function recordingTransport({ failFlush = () => false, onFirstRead } = {}) {
  const items = []; const log = []; let n = 0; let reads = 0;
  const t = { items, log, phase: 'setup', failFlush,
    async getDeviceQueue(eui) {
      const snapshot = items.map((x) => ({ ...x }));
      log.push({ phase: t.phase, call: 'getDeviceQueue', eui, returned: snapshot.map((x) => ({ id: x.id, fPort: x.fPort, hex: hexOf(x.data) })) });
      reads += 1;
      if (onFirstRead && reads === 1 && t.phase === 'cancel') onFirstRead(items);
      return snapshot;
    },
    async flushDeviceQueue(eui) {
      const fails = Boolean(t.failFlush(t));
      log.push({ phase: t.phase, call: 'flushDeviceQueue', eui, fails });
      if (fails) throw Object.assign(new Error('flush rpc timed out'), { code: 'deadline_exceeded' });
      items.length = 0; return {};
    },
    async enqueueDownlink(item) {
      n += 1; const id = 'queue-' + n;
      log.push({ phase: t.phase, call: 'enqueueDownlink', fPort: Number(item.fPort), hex: hexOf(item.data) });
      items.push({ id, fPort: Number(item.fPort), data: item.data, isPending: false });
      return { id };
    },
  };
  return t;
}
const count = (t, phase, call) => t.log.filter((x) => x.phase === phase && x.call === call).length;
const closeFrames = (t, phase) => t.log.filter((x) => x.phase === phase && x.call === 'enqueueDownlink' && x.fPort === 1 && x.hex === '30').length;

async function newCtx(profile, boot) {
  const valve = H.loadValve(profile, 'index.js');
  const workers = H.loadValve(profile, 'workers.js');
  const cancel = H.loadValve(profile, 'cancel.js');
  const store = H.loadValve(profile, 'store.js');
  const f = await H.openFixture(profile);
  return { profile, valve, workers, cancel, store, f, db: f.db, clock: H.runtimeClock(T0, boot), warns: [] };
}
const warnTo = (ctx) => (m) => ctx.warns.push(typeof m === 'string' ? m : JSON.stringify(m));
const done = (ctx) => ctx.f.cleanup();
const rowOf = (ctx, commandId) => H.readOwnerRow(ctx.db, commandId);
async function openOwner(ctx, tr, { commandId, expectationId, at }) {
  return ctx.valve.executeValveAttempt({ db: ctx.db, deviceEui: EUI, command: { device_eui: EUI, command_id: commandId, expectation_id: expectationId, action: 'OPEN_FOR_DURATION', duration_minutes: 2, timezone: 'UTC' },
    frame: H.FRAME_TIMED(2), transport: tr, now: H.iso(at), trustedContext: ctx.clock.at(at), enqueueNow: () => at + 1000, warn: warnTo(ctx) });
}
const observe = (ctx, state, at) => ctx.workers.recordValveObservation({ db: ctx.db, deviceEui: EUI, observedState: state, observedAt: H.iso(at), runtimeContext: ctx.clock.at(at + 1000) });
// The hand-seeded occurrence that routes a cancel to the whole-queue flush (as cancel.test.js).
const conditionalOccurrence = (db) => db.run("INSERT INTO irrigation_occurrences(schedule_uuid, local_date, local_time, device_eui, due_at, state, command_id) VALUES ('cancel-test-conditional','2026-11-20','07:00',?,?,'SENT','cancel-test-conditional-command')", [EUI, '2026-11-20T07:00:00.000Z']);

async function cancelOnce(ctx, tr, args, atMs) {
  tr.phase = 'cancel';
  let raw = null; let thrown = null;
  try { raw = await ctx.cancel.cancelActuation({ db: ctx.db, deviceEui: EUI, transport: tr, now: new Date(atMs), warn: warnTo(ctx), ...args }); }
  catch (error) { thrown = { code: error.code, message: String(error.message).slice(0, 200) }; }
  tr.phase = 'after';
  return { raw, thrown };
}
// The cancel result as the caller would hand it to the projector: as the producer returned it.
const own = (obj) => JSON.parse(JSON.stringify(obj));
const ownerEvidenceWith = (row, cancel, extra) => ({ ...H.ownerEvidence(row, extra), cancellation: cancel });
// Values the producers take from the host (random flush ids, SQLite's own clock) are replaced by a
// placeholder so two runs compare byte for byte. Nothing else is rewritten.
const baselineRaw = (obj) => JSON.parse(JSON.stringify(obj, (k, v) => {
  if (['flush_id', 'invalidated_by_flush', 'first_invalidated_by_flush'].includes(k) && typeof v === 'string') return '<flush id>';
  if (k === 'last_plan_queued_at' && typeof v === 'string') return '<sqlite now>';
  return v;
}));

// The K3 fixture says queue_only; the CTO ruling for an ordinary target_only cancel is a null proof with an
// uncertain transport. The fixture file is a contract and is not edited here: its value is listed as a conflict
// and the ruled value is compared instead.
const CONFLICT_PROOF = { cancellation_proof: 'B-FIXTURE-RULING-CONFLICT' };
const drivers = {
  async 'ordinary-cancel-can-still-water'(c, profile) {
    assert.deepEqual(types(c), ['queue_read', 'radio_fetch', 'flush_success', 'cancel_reply', 'report']);
    const ctx = await newCtx(profile, 'r13-ord'); const tr = recordingTransport({ onFirstRead: (items) => { items.length = 0; } });
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      const afterCancel = await rowOf(ctx, 'cmd-1');
      const reportAt = T0 + 90000;
      const report = await observe(ctx, 'OPEN', reportAt);
      const afterReport = await rowOf(ctx, 'cmd-1');
      const closeAt = reportAt + 120000;
      const closed = await observe(ctx, 'CLOSED', closeAt);
      const afterClosed = await rowOf(ctx, 'cmd-1');
      const raw = { cancel_outcome: out.raw && out.raw.outcome };
      const counters = { new_close_frames: closeFrames(tr, 'cancel') };
      return { steps: [
        { name: 'cancel result as returned (target_only), row CANCELLED', evidence: ownerEvidenceWith(afterCancel, own(out.raw)), raw, counters,
          withheld: CONFLICT_PROOF, also: { cancellation_proof: null, transport: 'uncertain', may_water: true, physically_closed: null }, absent: ['observation'],
          check: (p) => (p.cancellation && p.cancellation.queue_scope === 'target_only' && p.cancellation.raw.queueScope === 'target_only' && p.cancellation.proof === null ? null : 'raw queue scope must stay on the result with a null proof') },
        { name: 'H4: attributed OPEN after the cancel, same owner, cancel reason kept', control: { observation: 'observed_running', reconciliation_state: 'OBSERVED_RUNNING', observed_open_at: H.iso(reportAt), observed_close_at: null, transport: 'uncertain', may_water: true, physically_closed: null, cancellation_proof: null },
          evidence: ownerEvidenceWith(afterReport, own(out.raw)),
          check: (p) => (p.cancellation && p.cancellation.raw && p.cancellation.raw.outcome === 'cancelled' ? null : 'cancel result must stay beside the observation') },
        { name: 'H4: attributed OPEN then attributed CLOSED after the cancel, both times kept', control: { observation: 'observed_complete', reconciliation_state: 'OBSERVED_COMPLETE', observed_open_at: H.iso(reportAt), observed_close_at: H.iso(closeAt), transport: 'uncertain', may_water: null }, absent: ['physical_closed', 'physically_closed'],
          evidence: ownerEvidenceWith(afterClosed, own(out.raw)) }],
        seeds: { owner: 'producer (executeValveAttempt)', radio_fetch: 'harness: queue emptied after the first read', open_report: 'producer (recordValveObservation kind ' + report.kind + ')', occurrence: 'none' },
        raw: baselineRaw({ result: out.raw, thrown: out.thrown, calls: tr.log.filter((x) => x.phase === 'cancel'), row_after_cancel: H.stableRow(afterCancel, new Map()), row_after_report: H.stableRow(afterReport, new Map()), warns: ctx.warns }) };
    } finally { done(ctx); }
  },

  async 'conditional-cancel-handoff-race'(c, profile) {
    assert.deepEqual(types(c), ['queue_read', 'radio_fetch', 'flush_success']);
    const ctx = await newCtx(profile, 'r13-race'); const tr = recordingTransport({ onFirstRead: (items) => { items.length = 0; } });
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      await conditionalOccurrence(ctx.db);
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      const row = await rowOf(ctx, 'cmd-1');
      return { steps: [
        { name: 'handed_off cancel result, owner rewritten UNKNOWN with a flush mark, row still pending', evidence: ownerEvidenceWith(row, own(out.raw)),
          raw: { cancel_outcome: out.raw && out.raw.outcome, pending: out.raw && out.raw.pending, reconciliation_state: row.reconciliation_state }, counters: { new_close_frames: closeFrames(tr, 'cancel') },
          also: { transport: 'uncertain', may_water: true }, absent: ['cancellation_proof'] }],
        seeds: { owner: 'producer (executeValveAttempt)', occurrence: 'hand-seeded (SENT)', radio_fetch: 'harness' },
        raw: baselineRaw({ result: out.raw, thrown: out.thrown, calls: tr.log.filter((x) => x.phase === 'cancel'), row_after: H.stableRow(row, new Map()), warns: ctx.warns }) };
    } finally { done(ctx); }
  },

  async 'conditional-cancel-never-sent'(c, profile) {
    assert.deepEqual(types(c), ['cancel']);
    const steps = []; const rawAll = {};
    for (const variant of ['intent_only_hand_seeded', 'reservation_with_snapshot_producer', 'bare_reservation_producer']) {
      const ctx = await newCtx(profile, 'r13-never-' + variant); const tr = recordingTransport();
      try {
        await ctx.valve.reserveValveCommand({ db: ctx.db, command: { device_eui: EUI, command_id: 'cmd-1', expectation_id: 'exp-1', action: 'OPEN_FOR_DURATION', duration_minutes: 2, timezone: 'UTC' }, now: H.iso(T0) });
        if (variant === 'intent_only_hand_seeded') await ctx.db.run('UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?', [JSON.stringify({ phase: 'INTENT', intent_at: H.iso(T0) }), 'exp-1']);
        if (variant === 'reservation_with_snapshot_producer') await ctx.valve.captureEffectSnapshot({ db: ctx.db, deviceEui: EUI, owner: { type: 'expectation', id: 'exp-1' }, frame: H.FRAME_TIMED(2), now: H.iso(T0) });
        await conditionalOccurrence(ctx.db);
        const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
        const row = await rowOf(ctx, 'cmd-1');
        const raw = { cancel_outcome: out.raw && out.raw.outcome, pending: out.raw ? out.raw.pending : undefined, reconciliation_state: row.reconciliation_state };
        const bare = variant === 'bare_reservation_producer';
        steps.push({ name: variant + ': cancel result and stamped owner',
          evidence: ownerEvidenceWith(row, own(out.raw)), raw, counters: { new_close_frames: closeFrames(tr, 'cancel') },
          // Both stamped variants (the fixture's INTENT context and a genuine snapshot reservation) take the same
          // local cancel path with no queue read, and the post-cancel evidence cannot tell their histories apart (H2,
          // CTO ruling at council round 1). The transport stays uncertain and the fixture's never_enqueued proof is
          // withheld for both and listed (L13). negatives.js drives the pair under the same snapshot, with and without the reply.
          also: bare ? undefined : { transport: 'uncertain', may_water: true },
          withheld: bare ? undefined : { cancellation_proof: 'B-NEVER-ENQUEUED-PROVENANCE' },
          check: bare ? undefined : ((p) => (p.transport && p.transport.evidence && p.transport.evidence.basis === 'cancel_never_sent_stamp_provenance_unproven' && !p.cancellation.proof ? null : 'a stamped never-sent cancel must stay uncertain with no proof')),
          recordOnly: bare ? 'a bare reservation (transport_json NULL) keeps today\'s conservative handed_off with a whole-queue flush, not a never-sent cancel; reachability stays open (CTO ruling, B-BARE-RESERVATION)' : undefined,
          absent: bare ? ['transport', 'cancellation_proof'] : ['cancellation_proof'] });
        rawAll[variant] = baselineRaw({ result: out.raw, thrown: out.thrown, calls: tr.log.filter((x) => x.phase === 'cancel'), row_after: H.stableRow(row, new Map()) });
      } finally { done(ctx); }
    }
    return { steps, seeds: { owner: 'producer (reserveValveCommand; captureEffectSnapshot for the second variant); INTENT variant hand-set as the fixture context says', occurrence: 'hand-seeded (SENT)' }, raw: rawAll };
  },

  async 'conditional-cancel-running'(c, profile) {
    assert.deepEqual(types(c), ['cancel']);
    const ctx = await newCtx(profile, 'r13-run'); const tr = recordingTransport();
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      const rep = await observe(ctx, 'OPEN', T0 + 60000);
      await conditionalOccurrence(ctx.db);
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 120000);
      const row = await rowOf(ctx, 'cmd-1');
      return { steps: [
        { name: 'already_running cancel result, row OBSERVED_RUNNING', evidence: ownerEvidenceWith(row, own(out.raw)),
          raw: { cancel_outcome: out.raw && out.raw.outcome, pending: out.raw && out.raw.pending }, counters: { flush_calls: count(tr, 'cancel', 'flushDeviceQueue'), new_close_frames: closeFrames(tr, 'cancel') }, also: { observation: 'observed_running', may_water: true }, absent: ['transport', 'cancellation_proof'] }],
        seeds: { owner: 'producer (executeValveAttempt)', open_report: 'producer (recordValveObservation kind ' + rep.kind + ')', occurrence: 'hand-seeded (SENT)' },
        raw: baselineRaw({ result: out.raw, thrown: out.thrown, calls: tr.log.filter((x) => x.phase === 'cancel'), row_after: H.stableRow(row, new Map()) }) };
    } finally { done(ctx); }
  },

  async 'conditional-cancel-flush-unknown'(c, profile) {
    assert.deepEqual(types(c), ['flush_timeout']);
    const ctx = await newCtx(profile, 'r13-fu'); const tr = recordingTransport({ failFlush: (t) => t.phase === 'cancel' });
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      await conditionalOccurrence(ctx.db);
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      const row = await rowOf(ctx, 'cmd-1');
      return { steps: [
        { name: 'H5: flush timeout, uncertain cancel result, row still pending', evidence: ownerEvidenceWith(row, own(out.raw)), also: { transport: 'uncertain' },
          raw: { cancel_outcome: out.raw && out.raw.outcome, pending: out.raw && out.raw.pending, reconciliation_state: row.reconciliation_state }, counters: { new_close_frames: closeFrames(tr, 'cancel') }, absent: ['cancellation_proof'] }],
        seeds: { owner: 'producer (executeValveAttempt)', occurrence: 'hand-seeded (SENT)', flush_timeout: 'harness-injected RPC fault' },
        raw: baselineRaw({ result: out.raw, thrown: out.thrown, calls: tr.log.filter((x) => x.phase === 'cancel'), row_after: H.stableRow(row, new Map()) }) };
    } finally { done(ctx); }
  },

  async 'cancel-target-must-not-change-on-retry'(c, profile) {
    assert.deepEqual(types(c), ['cancel', 'new_command', 'retry_cancel']);
    const steps = []; const rawAll = {};
    { const ctx = await newCtx(profile, 'r13-retry-a'); const tr = recordingTransport();
      try {
        await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
        const first = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
        tr.phase = 'setup2'; await openOwner(ctx, tr, { commandId: 'cmd-2', expectationId: 'exp-2', at: T0 + 90000 });
        const retry = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 120000);
        const rows = Object.fromEntries((await H.ownerRows(ctx.db)).map((r) => [r.expectation_id, r.reconciliation_state]));
        steps.push({ name: 'first cancel succeeds, a new command arrives, the retry names exp-1 again', evidence: null,
          raw: { target_expectation_id: first.raw && first.raw.expectationId, exp_2_cancelled: rows['exp-2'] === 'CANCELLED' }, counters: { retry_flush_calls: count(tr, 'cancel', 'flushDeviceQueue') } });
        rawAll.first_cancel_succeeds = baselineRaw({ first: first.raw, retry: retry.raw, retry_thrown: retry.thrown, retry_calls: tr.log.filter((x) => x.phase === 'cancel').slice(-3), rows });
      } finally { done(ctx); } }
    { const ctx = await newCtx(profile, 'r13-retry-b'); const tr = recordingTransport({ failFlush: (t) => t.failing === true });
      try {
        await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
        tr.failing = true;
        const first = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
        tr.phase = 'setup2'; await openOwner(ctx, tr, { commandId: 'cmd-2', expectationId: 'exp-2', at: T0 + 90000 });
        tr.failing = false;
        const retry = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 120000);
        const rows = Object.fromEntries((await H.ownerRows(ctx.db)).map((r) => [r.expectation_id, r.reconciliation_state]));
        steps.push({ name: 'first flush times out (cancel throws), exp-2 queued, the retry names exp-1', evidence: null,
          raw: { target_expectation_id: retry.raw && retry.raw.expectationId, exp_2_cancelled: rows['exp-2'] === 'CANCELLED' } });
        rawAll.first_flush_times_out = baselineRaw({ first_thrown: first.thrown, retry: retry.raw, rows, dropped: retry.raw && retry.raw.droppedOpens });
      } finally { done(ctx); } }
    return { steps, seeds: { owners: 'producer (executeValveAttempt exp-1, exp-2); no conditional occurrence', flush_timeout: 'harness-injected RPC fault (branch B)' }, raw: rawAll };
  },

  async 'conditional-flush-collateral'(c, profile) {
    assert.deepEqual(types(c), ['flush_success']);
    const ctx = await newCtx(profile, 'r13-coll'); const tr = recordingTransport();
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      await openOwner(ctx, tr, { commandId: 'cmd-2', expectationId: 'exp-2', at: T0 + 30000 });
      tr.items.push({ id: 'queue-plan', fPort: 15, data: 'AA==', isPending: false });
      await ctx.db.run("INSERT INTO valve_schedule_pushes(push_id, device_eui, purpose, weekday, fport, payload_hex, plan_hash, state, transport_json) VALUES ('plan-1', ?, 'WEEKDAY_PLAN', 1, 15, '00', 'h-mon', 'QUEUED', ?)",
        [EUI, JSON.stringify({ phase: 'ACCEPTED', queue_id: 'queue-plan', attempted_at: H.iso(T0 + 40000) })]);
      await conditionalOccurrence(ctx.db);
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      const surfaced = await ctx.store.pushSummary(ctx.db, EUI);
      const row = await rowOf(ctx, 'cmd-1');
      const ids = out.raw && Array.isArray(out.raw.collateral) ? out.raw.collateral.map((x) => x.owner_id) : null;
      return { steps: [
        { name: 'handed_off whole-queue flush with collateral', evidence: ownerEvidenceWith(row, own(out.raw)),
          raw: { cancel_outcome: out.raw && out.raw.outcome, collateral_owner_ids: ids, plan_state: surfaced.lost > 0 ? 'LOST' : 'not lost (producer summary)' }, counters: { replayed_frames: count(tr, 'cancel', 'enqueueDownlink') }, also: { transport: 'uncertain' }, absent: ['cancellation_proof'] }],
        seeds: { owners: 'producer (executeValveAttempt exp-1, exp-2)', plan_push: 'hand-seeded (plan-1 ACCEPTED/QUEUED)', occurrence: 'hand-seeded (SENT)', plan_state: 'producer-surfaced count (store.pushSummary lost); the stored row is FAILED' },
        raw: baselineRaw({ result: out.raw, calls: tr.log.filter((x) => x.phase === 'cancel'), push_summary: surfaced }) };
    } finally { done(ctx); }
  },
};

// ---- refusals ---------------------------------------------------------------------------
function nodeFor(ctx) { return { warn(v) { ctx.warns.push(typeof v === 'string' ? v : JSON.stringify(v)); }, error(v) { ctx.warns.push('ERROR ' + (typeof v === 'string' ? v : JSON.stringify(v))); }, status() {}, log() {} }; }
function libFor(ctx) {
  // osi-lib resolves its modules from OSI_LIB_BASE, read once when it loads. One profile per process.
  const base = nodeRed(ctx.profile);
  if (process.env.OSI_LIB_BASE && process.env.OSI_LIB_BASE !== base) throw new Error('OSI_LIB_BASE is already set for another profile');
  process.env.OSI_LIB_BASE = base;
  const real = require(path.join(base, 'osi-lib/index.js'));
  const runtimeDb = { get: ctx.db.get.bind(ctx.db), all: ctx.db.all.bind(ctx.db), run: ctx.db.run.bind(ctx.db), transaction: ctx.db.transaction.bind(ctx.db), close(cb) { if (cb) cb(); } };
  class Database { constructor() { return runtimeDb; } }
  return { osiLib: { require(name) { return name === 'osi-db-helper' ? { ok: true, value: { Database } } : real.require(name); } }, Database };
}
const actionMsg = (data, extra) => ({ payload: { type: 'actuator_command', device: { devEui: EUI }, data: { action: 'OPEN_FOR_DURATION', duration_minutes: 2, commandId: 'cmd-1', commandType: 'OPEN_FOR_DURATION', reason: 'manual_gui', ...data } }, _stregaHttpResponse: { statusCode: 202, payload: null }, ...(extra || {}) });
async function writeThenEncode(ctx, tr, msg, envMap) {
  const { osiLib, Database } = libFor(ctx); const node = nodeFor(ctx);
  const written = await ctx.valve.liveWriteExpectation({ msg, node, env: { get: (n) => (n in envMap ? envMap[n] : '') }, flow: { get() { return undefined; } }, osiDb: { Database }, crypto, osiLib });
  const encoded = await ctx.valve.liveEncoder({ msg: written, node, env: { get: (n) => (n === 'CHIRPSTACK_APP_ACTUATORS' ? 'actuators' : '') }, osiLib, chirpstack: { createProvisioningClientFromEnv() { return tr; } } });
  return { dispatch_error: written._stregaDispatchError || null, encoder_outputs: encoded.map((o) => (o ? { payload: o.payload === undefined ? o : o.payload, statusCode: o.statusCode } : null)) };
}
async function apiCall(ctx, method, url, body) {
  const secret = 'r13-secret';
  const payload = Buffer.from(JSON.stringify({ userId: 1, username: 'u', exp: Date.now() + 60000 })).toString('base64url');
  const token = 'Bearer ' + payload + '.' + crypto.createHmac('sha256', secret).update(payload).digest('base64url');
  const api = require(path.join(H.valveDir(ctx.profile), 'api.js')); const { Database } = libFor(ctx);
  const out = await api.handleHttpRequest({ msg: { req: { method, url, headers: { authorization: token }, body, params: {} }, payload: body }, Database, environment: { authTokenSecret: secret, dbPath: ':r13:' }, warn: warnTo(ctx), flushQueue: async () => {}, appId: 'app' });
  return { statusCode: out.statusCode, payload: out.payload };
}
async function manualIngress(ctx, body) {
  const secret = 'r13-secret';
  const payload = Buffer.from(JSON.stringify({ userId: 1, username: 'u', exp: Date.now() + 60000 })).toString('base64url');
  const token = 'Bearer ' + payload + '.' + crypto.createHmac('sha256', secret).update(payload).digest('base64url');
  const { osiLib, Database } = libFor(ctx);
  const out = await ctx.valve.authenticateValveCommand({ _msgid: 'r13-msg', req: { headers: { authorization: token }, params: { deveui: EUI }, query: {} }, payload: body },
    { env: { get: (n) => (n === 'AUTH_TOKEN_SECRET' ? secret : '') }, global: { get: () => undefined }, node: nodeFor(ctx), Date, Buffer, setTimeout, crypto, osiLib, osiDb: { Database } });
  return { outputs: out.map((o) => (o ? { statusCode: o.statusCode, payload: o.payload } : null)) };
}
// The stable code a producer answered with. Read from the producer's own result only.
function emittedCode(raw, thrown) {
  if (thrown && thrown.code) return thrown.code;
  if (!raw) return null;
  if (raw.dispatch_error && raw.dispatch_error.code) return raw.dispatch_error.code;
  if (Array.isArray(raw.encoder_outputs)) { const o = raw.encoder_outputs.find((x) => x && x.payload && x.payload.error); if (o) return o.payload.error; }
  if (typeof raw.error === 'string') return raw.error;
  if (raw.payload && typeof raw.payload.error === 'string') return raw.payload.error;
  return null;
}
// `pinned` is the raw code the pinned producer is known to emit (CTO ruling, 3 December), or null for a producer
// that answers with text only. It is the expectation; the evidence carries the code the producer really returned.
async function refusalProbe(ctx, tr, label, producer, pinned, fn) {
  tr.phase = label; let raw = null; let thrown = null;
  try { raw = await fn(); } catch (error) { thrown = { code: error.code, statusCode: error.statusCode, message: String(error.message).slice(0, 160) }; }
  return { label, producer, pinned, raw, thrown, code: emittedCode(raw, thrown), enqueues: count(tr, label, 'enqueueDownlink') };
}
// One refusal scenario: every probe is a step. A coded producer is compared to its own pinned raw code (the
// fixture's single reason string names only one of them; that field is replaced by the pinned code and said so).
// A text-only producer is listed outside the mapping with its raw receipt: no code is derived from text.
function refusalSteps(c, probes) {
  const steps = [];
  for (const p of probes) {
    if (!p.pinned) { steps.push({ name: `${p.label} [${p.producer}]`, evidence: null, outsideMapping: 'answers with text only; no stable code, so no pair; raw receipt kept, nothing derived from the text' }); continue; }
    const evidence = { identity: { device_eui: EUI, command_id: 'cmd-1' }, admission: { layer: 'edge', refusal: p.code ? { reason: p.code, producer: p.producer } : {} } };
    const step = { name: `${p.label} [${p.producer}, pinned ${p.pinned}]`, evidence, also: { layer: 'edge', reason: p.pinned }, counters: { new_physical_enqueues: p.enqueues } };
    if (p.pinned !== c.expected.reason) step.replaced = { reason: `fixture names ${c.expected.reason}; this producer emits ${p.pinned}, compared to its own pinned code` };
    steps.push(step);
  }
  return steps;
}
const refusalRaw = (probes) => baselineRaw(probes.map((p) => ({ label: p.label, producer: p.producer, code: p.code, thrown: p.thrown, raw: p.raw, enqueues: p.enqueues })));

async function seedActor(db) { await db.run("INSERT INTO users(id, username, password_hash, created_at, user_uuid, role) VALUES (2,'actor','x',datetime('now'),'actor-uuid','researcher')"); }
const refusalDrivers = {
  async 'refuse-scope-denied'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-sd'); const tr = recordingTransport();
    try { await seedActor(ctx.db);
      const probes = [await refusalProbe(ctx, tr, 'write-expectation and encoder, actor without a grant', 'live-authorize', 'scope_denied', () => writeThenEncode(ctx, tr, actionMsg({}, { _actorUserUuid: 'actor-uuid' }), { OSI_SCOPED_ACCESS: '1' }))];
      return { steps: refusalSteps(c, probes), seeds: { actor: 'hand-seeded user without a zone grant', producer: 'real live-authorize + live-transport' }, raw: refusalRaw(probes) };
    } finally { done(ctx); }
  },
  async 'refuse-scope-actor-required'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-sa'); const tr = recordingTransport();
    try {
      const probes = [await refusalProbe(ctx, tr, 'write-expectation and encoder, no actor', 'live-authorize', 'scope_actor_required', () => writeThenEncode(ctx, tr, actionMsg({}), { OSI_SCOPED_ACCESS: '1' }))];
      const control = await refusalProbe(ctx, tr, 'control: authorized scheduler actuation', 'live-authorize', null, () => writeThenEncode(ctx, tr, actionMsg({ commandId: 'cmd-2' }, { _systemActuation: true, _stregaInternalSource: 'scheduler' }), { OSI_SCOPED_ACCESS: '1' }));
      const steps = refusalSteps(c, probes);
      steps.push({ name: 'control: the authorized scheduler path is not refused and sends exactly one frame', control: { control_frames_sent: 1 }, evidence: null, counters: { control_frames_sent: control.enqueues } });
      return { steps, seeds: { producer: 'real live-authorize + live-transport' }, raw: { ...refusalRaw(probes), control: { code: control.code, enqueues: control.enqueues } } };
    } finally { done(ctx); }
  },
  async 'refuse-invalid-duration'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-id'); const tr = recordingTransport();
    try {
      const P = [];
      P.push(await refusalProbe(ctx, tr, 'reserveValveCommand duration 300', 'dispatch', 'invalid_duration', () => ctx.valve.reserveValveCommand({ db: ctx.db, command: { device_eui: EUI, command_id: 'cmd-a', action: 'OPEN_FOR_DURATION', duration_minutes: 300, timezone: 'UTC' }, now: H.iso(T0) })));
      P.push(await refusalProbe(ctx, tr, 'executeValveAttempt duration 300', 'dispatch', 'invalid_duration', () => ctx.valve.executeValveAttempt({ db: ctx.db, deviceEui: EUI, command: { device_eui: EUI, command_id: 'cmd-b', action: 'OPEN_FOR_DURATION', duration_minutes: 300, timezone: 'UTC' }, frame: H.FRAME_TIMED(2), transport: tr, now: H.iso(T0), trustedContext: ctx.clock.at(T0), enqueueNow: () => T0, warn: warnTo(ctx) })));
      P.push(await refusalProbe(ctx, tr, 'validateScheduleInput WEEKLY 2000 min', 'plan', 'invalid_duration', async () => ctx.valve.validateScheduleInput({ kind: 'WEEKLY', weekdays_mask: 1, start_time: '06:00', duration_minutes: 2000 })));
      P.push(await refusalProbe(ctx, tr, 'validateScheduleInput ONCE 300 min', 'plan', 'invalid_duration', async () => ctx.valve.validateScheduleInput({ kind: 'ONCE', fire_at: '2026-12-01T06:00:00Z', duration_minutes: 300 })));
      P.push(await refusalProbe(ctx, tr, 'valve API route POST schedules WEEKLY 2000 min', 'api', 'invalid_duration', () => apiCall(ctx, 'POST', `/api/valves/${EUI}/schedules`, { kind: 'WEEKLY', weekdays_mask: 1, start_time: '06:00', duration_minutes: 2000 })));
      P.push(await refusalProbe(ctx, tr, 'write-expectation and encoder, duration 0', 'live-authorize', 'missing_or_invalid_expectation_duration', () => writeThenEncode(ctx, tr, actionMsg({ duration_minutes: 0, commandId: 'cmd-c' }), { OSI_SCOPED_ACCESS: '' })));
      P.push(await refusalProbe(ctx, tr, 'manual ingress duration 0', 'osi-command-ingress', null, () => manualIngress(ctx, { action: 'OPEN_FOR_DURATION', duration_minutes: 0 })));
      return { steps: refusalSteps(c, P), seeds: { producers: 'real dispatch, plan, valve API, live-authorize, manual ingress' }, raw: refusalRaw(P) };
    } finally { done(ctx); }
  },
  async 'refuse-not-found'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-nf'); const tr = recordingTransport();
    try {
      const P = [];
      P.push(await refusalProbe(ctx, tr, 'valve API route GET schedules of an unknown valve', 'api', 'not_found', () => apiCall(ctx, 'GET', '/api/valves/A840410000000001/schedules')));
      P.push(await refusalProbe(ctx, tr, 'buildValveCommand with no device row', 'osi-command-ingress', null, async () => ({ outputs: ctx.valve.buildValveCommand({ payload: [], osi: { request: { v: 1, kind: 'valve_command', requestId: 'r', actorId: 1, targetEui: EUI, action: 'OPEN_FOR_DURATION', durationMinutes: 2 } } }, { env: { get: () => '' }, global: { get: () => undefined }, node: nodeFor(ctx), Date, Buffer, setTimeout, crypto }).map((o) => (o ? { statusCode: o.statusCode, payload: o.payload } : null)) })));
      P.push(await refusalProbe(ctx, tr, 'liveAdvancedAuthorize with no valve row', 'live-authorize', null, async () => ({ outputs: ctx.valve.liveAdvancedAuthorize({ msg: { payload: [] } }).map((o) => (o ? { statusCode: o.statusCode, payload: o.payload } : null)) })));
      return { steps: refusalSteps(c, P), seeds: { producers: 'real valve API, manual ingress, live-authorize' }, raw: refusalRaw(P) };
    } finally { done(ctx); }
  },
  async 'refuse-unsupported-action'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-ua'); const tr = recordingTransport();
    try {
      const { osiLib } = libFor(ctx); const P = [];
      const encode = (data) => async () => { const msg = { payload: { type: 'actuator_command', device: { devEui: EUI }, data }, _stregaHttpResponse: { statusCode: 202, payload: null } };
        const out = await ctx.valve.liveEncoder({ msg, node: nodeFor(ctx), env: { get: (n) => (n === 'CHIRPSTACK_APP_ACTUATORS' ? 'actuators' : '') }, osiLib, chirpstack: { createProvisioningClientFromEnv() { return tr; } } });
        return { encoder_outputs: out.map((o) => (o ? { payload: o.payload === undefined ? o : o.payload, statusCode: o.statusCode } : null)) }; };
      P.push(await refusalProbe(ctx, tr, 'liveEncoder action EXPLODE', 'live-transport', 'unsupported_action', encode({ action: 'EXPLODE', commandId: 'cmd-1' })));
      P.push(await refusalProbe(ctx, tr, 'reserveValveCommand action EXPLODE', 'dispatch', 'unsupported_command', () => ctx.valve.reserveValveCommand({ db: ctx.db, command: { device_eui: EUI, command_id: 'cmd-a', action: 'EXPLODE', duration_minutes: 2, timezone: 'UTC' }, now: H.iso(T0) })));
      P.push(await refusalProbe(ctx, tr, 'manual ingress action EXPLODE', 'osi-command-ingress', null, () => manualIngress(ctx, { action: 'EXPLODE' })));
      return { steps: refusalSteps(c, P), seeds: { producers: 'real live-transport, dispatch, manual ingress' }, raw: refusalRaw(P) };
    } finally { done(ctx); }
  },
  async 'refuse-version-conflict'(c, profile) {
    assert.deepEqual(types(c), ['pre_enqueue_refusal']);
    const ctx = await newCtx(profile, 'r13-vc'); const tr = recordingTransport();
    try {
      const policyApi = require(path.join(nodeRed(profile), 'osi-irrigation-policy/api.js'));
      const policyStore = require(path.join(nodeRed(profile), 'osi-irrigation-policy/store.js'));
      await ctx.db.run("UPDATE users SET role='researcher', user_uuid='user-policy-test' WHERE id=1");
      await ctx.db.run("INSERT INTO irrigation_zones(id,name,user_id,created_at,updated_at,timezone,zone_uuid) VALUES (1,'Policy zone',1,datetime('now'),datetime('now'),'UTC','zone-policy-test')");
      await ctx.db.run('UPDATE devices SET irrigation_zone_id=1 WHERE deveui=?', [EUI]);
      const request = () => ({ zone_uuid: 'zone-policy-test', expected_policy_version: null, condition: { kind: 'DENDRO', minimum_stress: 'moderate', response_mode: 'fixed' }, timezone: 'UTC', enabled: false, observation_window_minutes: 60, min_interval_minutes: 60, max_daily_minutes: 240,
        schedules: [{ device_eui: EUI, weekdays_mask: 127, start_time: '06:00', duration_minutes: 10, enabled: true, execution: 'conditional', expected_sync_version: null }] });
      const edit = (req) => policyApi.applyPolicyEdit({ db: ctx.db, actor: { user_id: 1 }, request: req, now: '2026-11-20T06:00:00Z', runtimeClockStatus: () => ({ trusted: false }) });
      const created = await edit(request());
      const current = await ctx.db.get('SELECT * FROM valve_schedules WHERE device_eui=?', [EUI]);
      await ctx.db.run("INSERT INTO irrigation_occurrences(schedule_uuid, local_date, local_time, device_eui, due_at, state, policy_sync_version, schedule_sync_version) VALUES ('occ-schedule','2026-11-20','06:00',?,?,'PENDING',3,4)", [EUI, '2026-11-20T06:00:00.000Z']);
      const P = [];
      P.push(await refusalProbe(ctx, tr, 'applyPolicyEdit stale schedule version', 'osi-irrigation-policy', 'version_conflict', async () => { const u = request(); u.expected_policy_version = created.policy.sync_version; u.schedules = [{ schedule_uuid: current.schedule_uuid, expected_sync_version: Number(current.sync_version) + 1, start_time: '07:00', execution: 'conditional' }]; return edit(u); }));
      P.push(await refusalProbe(ctx, tr, 'applyPolicyEdit stale policy version', 'osi-irrigation-policy', 'version_conflict', async () => { const u = request(); u.expected_policy_version = created.policy.sync_version + 1; return edit(u); }));
      P.push(await refusalProbe(ctx, tr, 'store claimOccurrence stale policy version', 'osi-irrigation-policy', 'version_conflict', () => policyStore.claimOccurrence(ctx.db, { schedule_uuid: 'occ-schedule', local_date: '2026-11-20', local_time: '06:00' }, { policySyncVersion: 99, now: '2026-11-20T06:00:00.000Z' })));
      return { steps: refusalSteps(c, P), seeds: { policy: 'producer (applyPolicyEdit); occurrence row hand-seeded' }, raw: refusalRaw(P) };
    } finally { done(ctx); }
  },
};
Object.assign(drivers, refusalDrivers);

// Real-producer evidence for cancels that answer handed_off without a flush (queueScope not_queued).
// Used by negatives.js only: no fixture, no golden entry. Each one asserts the producer's own shape first.
const controls = {
  // The same owner and the same snapshot, three histories, each through the real cancelActuation never-sent path
  // (cancel.js neverSent clause, no queue read): a genuine snapshot reservation, a timestamp-less INTENT owner with
  // that snapshot, and a timestamped INTENT owner with it. Used by negatives.js only: no fixture, no golden entry.
  // Each result holds the post-cancel row, the cancel reply, and the evidence with and without the transient reply.
  async neverSentPairs(profile) {
    const out = {};
    for (const variant of ['genuine_snapshot_reservation', 'intent_without_timestamp_with_snapshot', 'intent_with_timestamp_with_snapshot']) {
      const ctx = await newCtx(profile, 'ctl-never-' + variant); const tr = recordingTransport();
      try {
        await ctx.valve.reserveValveCommand({ db: ctx.db, command: { device_eui: EUI, command_id: 'cmd-1', expectation_id: 'exp-1', action: 'OPEN_FOR_DURATION', duration_minutes: 2, timezone: 'UTC' }, now: H.iso(T0) });
        await ctx.valve.captureEffectSnapshot({ db: ctx.db, deviceEui: EUI, owner: { type: 'expectation', id: 'exp-1' }, frame: H.FRAME_TIMED(2), now: H.iso(T0) });
        if (variant !== 'genuine_snapshot_reservation') {
          const before = H.parseTransport(await rowOf(ctx, 'cmd-1'));
          assert.ok(before.effect_snapshot && !before.phase, 'the snapshot reservation has a snapshot and no phase');
          await ctx.db.run('UPDATE valve_actuation_expectations SET transport_json=? WHERE expectation_id=?',
            [JSON.stringify({ ...before, phase: 'INTENT', ...(variant === 'intent_with_timestamp_with_snapshot' ? { intent_at: H.iso(T0) } : {}) }), 'exp-1']);
        }
        await conditionalOccurrence(ctx.db);
        const res = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
        const row = await rowOf(ctx, 'cmd-1');
        const persisted = H.parseTransport(row);
        assert.ok(res.raw && res.raw.ok === true && res.raw.outcome === 'cancelled' && res.raw.queueScope === 'not_queued', 'producer shape: ' + JSON.stringify(res));
        assert.equal(row.reconciliation_state, 'CANCELLED'); assert.equal(count(tr, 'cancel', 'getDeviceQueue'), 0); assert.equal(count(tr, 'cancel', 'flushDeviceQueue'), 0);
        assert.equal(persisted.phase, 'enqueue_failed_before_acceptance'); assert.ok(persisted.cancelled_before_send_at && !persisted.attempted_at && !persisted.queue_id);
        out[variant] = { result: res.raw, row, persisted, withReply: ownerEvidenceWith(row, own(res.raw)), withoutReply: ownerEvidenceWith(row, null) };
      } finally { done(ctx); }
    }
    return out;
  },
  // The enqueue reply was lost, so the owner has no queue ID. cancelActuation reads the queue, finds nothing
  // of this open to flush and answers handed_off with scope not_queued (cancel.js R3-M4b).
  async handoffNoQueueId(profile) {
    const ctx = await newCtx(profile, 'ctl-noqid'); const tr = recordingTransport();
    try {
      const real = tr.enqueueDownlink;
      tr.enqueueDownlink = async () => { throw new Error('rpc deadline exceeded'); };
      try { await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 }); } catch (_) { /* the reply is lost on purpose */ }
      tr.enqueueDownlink = real;
      await conditionalOccurrence(ctx.db);
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      const row = await rowOf(ctx, 'cmd-1');
      const persisted = H.parseTransport(row);
      assert.ok(out.raw && out.raw.ok === false && out.raw.error === 'actuation_handed_off' && out.raw.outcome === 'handed_off' && out.raw.pending === true && out.raw.queueScope === 'not_queued', 'producer shape: ' + JSON.stringify(out));
      assert.ok(!persisted.queue_id && persisted.attempted_at, 'the owner has attempt evidence and no queue ID');
      assert.equal(row.reconciliation_state, 'PENDING_OBSERVATION'); assert.equal(count(tr, 'cancel', 'flushDeviceQueue'), 0);
      return { evidence: ownerEvidenceWith(row, own(out.raw)), result: out.raw };
    } finally { done(ctx); }
  },
  // A second cancel after a completed whole-queue flush: the owner carries the flush mark, nothing is flushed
  // again, and the producer answers handed_off with scope not_queued (cancel.js, first_invalidated_by_flush).
  async handoffRetryAfterFlush(profile) {
    const ctx = await newCtx(profile, 'ctl-retry'); const tr = recordingTransport({ onFirstRead: (items) => { items.length = 0; } });
    try {
      await openOwner(ctx, tr, { commandId: 'cmd-1', expectationId: 'exp-1', at: T0 });
      await conditionalOccurrence(ctx.db);
      const first = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 60000);
      assert.ok(first.raw && first.raw.outcome === 'handed_off' && first.raw.queueScope === 'full_flush');
      const out = await cancelOnce(ctx, tr, { expectationId: 'exp-1', reason: 'operator' }, T0 + 120000);
      const row = await rowOf(ctx, 'cmd-1');
      assert.ok(out.raw && out.raw.ok === false && out.raw.error === 'actuation_handed_off' && out.raw.outcome === 'handed_off' && out.raw.pending === true && out.raw.queueScope === 'not_queued', 'producer shape: ' + JSON.stringify(out));
      assert.equal(row.reconciliation_state, 'PENDING_OBSERVATION'); assert.equal(count(tr, 'cancel', 'flushDeviceQueue'), 1);
      return { evidence: ownerEvidenceWith(row, own(out.raw)), result: out.raw };
    } finally { done(ctx); }
  },
};
module.exports = { drivers, controls };
