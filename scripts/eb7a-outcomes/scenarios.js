'use strict';
// Producer-driven drivers for the EB7a slice 1 outcome fixtures. Each driver reads the
// fixture's event list only to check its own sequence (fixture drift fails loudly) and
// to take counts; it never copies `context` or `expected` into evidence. Evidence comes
// from real producers (reserveValveCommand, executeValveAttempt, recordValveObservation,
// observeClosedEvidence, recoverValveCommand, runReconciliationTick) and durable readback.
const assert = require('node:assert/strict');
const H = require('./harness');

const EUI = H.FIXTURE_EUI;
const T = (s) => Date.parse(s);
const types = (c) => c.input.events.map((e) => e.type);
const cmd = (id, extra) => ({ device_eui: EUI, command_id: id, action: 'OPEN_FOR_DURATION', duration_minutes: 2, timezone: 'UTC', ...(extra || {}) });

async function attempt(ctx, { db, command, frame, transport, at, enqueueAt, warn }) {
  const warnings = [];
  const result = await ctx.valve.executeValveAttempt({ db: db || ctx.f.db, deviceEui: EUI, command, frame: frame || H.FRAME_TIMED(2),
    transport, now: H.iso(at), trustedContext: ctx.clock.at(at), enqueueNow: () => (enqueueAt == null ? at + 1000 : enqueueAt),
    warn: warn || ((m) => warnings.push(String(m))) });
  return { result, warnings };
}

async function newCtx(profile, startMs, boot) {
  const valve = H.loadValve(profile, 'index.js');
  const workers = H.loadValve(profile, 'workers.js');
  const f = await H.openFixture(profile);
  return { profile, valve, workers, f, clock: H.runtimeClock(startMs, boot || 'eb7a-boot'), idMap: new Map() };
}
const done = (ctx) => ctx.f.cleanup();
async function rowOf(ctx, commandId) { return H.readOwnerRow(ctx.f.db, commandId); }
const live = (r) => ({ accepted: r.accepted, phase: r.phase, queue_id: r.queue_id || null, replayed: r.replayed === true, owner: r.owner || null });

async function observe(ctx, state, at) {
  return ctx.workers.recordValveObservation({ db: ctx.f.db, deviceEui: EUI, observedState: state, observedAt: H.iso(at),
    runtimeContext: ctx.clock.at(at + 1000) });
}

// step: { name, evidence, counters?, raw? }. `final` step is compared with fixture `expected`.
const drivers = {
  async 'cloud-accepted-is-pending'(c, profile) {
    assert.deepEqual(types(c), ['cloud_receipt']);
    const ev = c.input.events[0];
    const ctx = await newCtx(profile, T('2026-11-20T05:00:00Z'));
    try {
      // The cloud is not part of this repository: the receipt is hand-supplied. The edge
      // side is a real readback of the gateway database for that command id.
      const row = await rowOf(ctx, ev.command_id);
      const all = await H.ownerRows(ctx.f.db);
      assert.equal(row, null); assert.equal(all.length, 0);
      const evidence = { identity: { device_eui: EUI, command_id: ev.command_id },
        admission: { layer: 'cloud', receipt: { status: ev.status, status_text: ev.status_text, command_id: ev.command_id } },
        transport: { edge_owner_read: { found: false, command_id: ev.command_id, device_eui: EUI, owners_on_device: all.length } },
        observation: { raw_reconciliation_state: null, observed_open_at: null, observed_close_at: null } };
      return { steps: [{ name: 'cloud receipt, no edge owner', evidence, absent: ['safe_to_resend', 'delivered', 'definitely_missed'] }], seeds: { cloud_receipt: 'hand-supplied', edge_owner_read: 'producer readback' }, raw: { owners: 0 } };
    } finally { done(ctx); }
  },

  async 'edge-reservation-is-not-queue'(c, profile) {
    assert.deepEqual(types(c), ['reserve']);
    const ctx = await newCtx(profile, T('2026-11-20T05:00:00Z'));
    try {
      const at = T('2026-11-20T05:00:00Z');
      const reserved = await ctx.valve.reserveValveCommand({ db: ctx.f.db, command: cmd('cmd-1', { expectation_id: c.input.events[0].expectation_id }), now: H.iso(at) });
      const row = await rowOf(ctx, 'cmd-1');
      assert.equal(row.expectation_id, reserved.expectation.expectation_id);
      const evidence = H.ownerEvidence(row, { admission: { layer: 'edge', owner: { type: 'expectation', id: row.expectation_id, command_id: 'cmd-1' },
        reservation: reserved } });
      assert.equal(evidence.admission.reservation, reserved);
      assert.equal(evidence.admission.reservation.command_id, 'cmd-1');
      const steps = [{ name: 'reservation', evidence, absent: ['safe_to_resend', 'delivered', 'definitely_missed'] }];
      // Control: a saved effect snapshot without an attempt is still no attempt.
      await ctx.valve.captureEffectSnapshot({ db: ctx.f.db, deviceEui: EUI, owner: { type: 'expectation', id: row.expectation_id }, frame: H.FRAME_TIMED(2), now: H.iso(at) });
      const withSnapshot = await rowOf(ctx, 'cmd-1');
      steps.push({ name: 'control: reservation with immutable snapshot, no attempt', control: { transport: 'not_attempted', observation: 'unobserved' }, absent: ['safe_to_resend', 'delivered', 'definitely_missed'],
        evidence: H.ownerEvidence(withSnapshot, { admission: evidence.admission }) });
      return { steps, seeds: { reservation: 'producer (reserveValveCommand)', snapshot_control: 'producer (captureEffectSnapshot)' },
        raw: { reserved: H.stableRow(row, ctx.idMap), with_snapshot: H.stableRow(withSnapshot, ctx.idMap) } };
    } finally { done(ctx); }
  },

  async 'enqueue-receipt-is-not-open'(c, profile) {
    assert.deepEqual(types(c), ['enqueue_accepted']);
    const ctx = await newCtx(profile, T('2026-11-20T05:00:00Z'));
    try {
      const at = T('2026-11-20T05:00:00Z');
      const tr = H.transportDouble({ enqueue: async () => ({ id: c.input.events[0].queue_id }) });
      const { result } = await attempt(ctx, { command: cmd('cmd-1'), transport: tr, at });
      assert.equal(tr.counters.enqueues, 1);
      const row = await rowOf(ctx, 'cmd-1');
      const steps = [{ name: 'positive receipt', evidence: H.ownerEvidence(row, { live: live(result) }), counters: { enqueues: tr.counters.enqueues }, absent: ['safe_to_resend', 'definitely_missed'] }];
      steps.push({ name: 'control: without owner row evidence the persisted owner gets no class', control: {}, absent: ['transport'],
        evidence: { ...H.ownerEvidence(row, { live: live(result) }), transport: { owner: { type: 'expectation', id: row.expectation_id }, persisted: H.parseTransport(row) } } });
      // T2: local bookkeeping fails after a positive receipt. Live view, then reopened view.
      const ctx2 = await newCtx(profile, at, 'eb7a-boot-2');
      try {
        const failing = H.failingPhaseDb(ctx2.f.db, 'ACCEPTED');
        const tr2 = H.transportDouble({ enqueue: async () => ({ id: 'queue-9' }) });
        const scheduled = [];
        const r2 = await ctx2.valve.executeValveAttempt({ db: failing, deviceEui: EUI, command: cmd('cmd-2'), frame: H.FRAME_TIMED(2), transport: tr2,
          now: H.iso(at), trustedContext: ctx2.clock.at(at), enqueueNow: () => at + 1000, warn() {}, scheduleRecovery: (cb, delay) => scheduled.push(delay) });
        assert.equal(r2.accepted, true); assert.equal(failing.failures > 0, true);
        const row2 = await rowOf(ctx2, 'cmd-2');
        assert.equal(H.parseTransport(row2).phase, 'ATTEMPTED');
        steps.push({ name: 'control: receipt, bookkeeping failed, live view', control: { transport: 'queued', observation: 'unobserved' },
          evidence: H.ownerEvidence(row2, { live: live(r2) }), counters: { enqueues: tr2.counters.enqueues }, absent: ['safe_to_resend', 'definitely_missed'] });
        H.reopen(ctx2.f, profile);
        const reopened = await rowOf(ctx2, 'cmd-2');
        steps.push({ name: 'control: same owner after reopen (live receipt gone)', control: { transport: 'uncertain', observation: 'unobserved' },
          evidence: H.ownerEvidence(reopened), absent: ['definitely_missed'] });
      } finally { done(ctx2); }
      return { steps, seeds: { enqueue: 'producer (executeValveAttempt, transport double)', bookkeeping_failure: 'harness-injected fault' }, raw: { accepted: H.stableRow(row, ctx.idMap), result: { accepted: result.accepted, phase: result.phase, queue_id: result.queue_id } } };
    } finally { done(ctx); }
  },

  async 'lost-enqueue-reply'(c, profile) {
    assert.deepEqual(types(c), ['enqueue_attempt', 'timeout']);
    const ctx = await newCtx(profile, T('2026-11-20T05:00:00Z'));
    try {
      const at = T('2026-11-20T05:00:00Z');
      const tr = H.transportDouble({ enqueue: async () => { throw new Error('rpc deadline exceeded'); } });
      const { result } = await attempt(ctx, { command: cmd('cmd-1'), transport: tr, at });
      assert.equal(result.accepted, false); assert.equal(result.phase, 'UNKNOWN');
      const row = await rowOf(ctx, 'cmd-1');
      // Same-owner restart replay: no new send.
      H.reopen(ctx.f, profile);
      const tr2 = H.transportDouble();
      const replay = await attempt(ctx, { command: cmd('cmd-1'), transport: tr2, at: at + 5000 });
      assert.equal(replay.result.replayed, true); assert.equal(tr2.counters.enqueues, 0);
      const row2 = await rowOf(ctx, 'cmd-1');
      const steps = [{ name: 'timeout after claim', evidence: H.ownerEvidence(row, { live: live(result) }), counters: { enqueues: tr.counters.enqueues }, absent: ['definitely_missed'] },
        { name: 'control: restart replay of the same owner sends nothing', control: { transport: 'uncertain', observation: 'unobserved', safe_to_resend: false },
          evidence: H.ownerEvidence(row2), counters: { new_enqueues: tr2.counters.enqueues } }];
      // Variant: the RPC accepted the frame, then the reply was lost.
      const ctx3 = await newCtx(profile, at, 'eb7a-boot-3');
      try {
        const tr3 = H.transportDouble({ enqueue: async (item, n, items) => { items.push({ id: 'queue-lost', fPort: item.fPort, data: item.data }); throw new Error('reply lost'); } });
        const r3 = await attempt(ctx3, { command: cmd('cmd-3'), transport: tr3, at });
        const row3 = await rowOf(ctx3, 'cmd-3');
        steps.push({ name: 'control: RPC accepted, reply lost', control: { transport: 'uncertain', observation: 'unobserved', safe_to_resend: false },
          evidence: H.ownerEvidence(row3, { live: live(r3.result) }) });
      } finally { done(ctx3); }
      return { steps, seeds: { attempt: 'producer (executeValveAttempt, throwing transport double)', replay: 'producer after SQLite reopen' }, raw: { after_timeout: H.stableRow(row, ctx.idMap), after_replay: H.stableRow(row2, ctx.idMap) } };
    } finally { done(ctx); }
  },

  async 'crash-after-possible-enqueue'(c, profile) {
    assert.deepEqual(types(c), ['enqueue_attempt', 'restart', 'queue_unreadable']);
    const steps = []; const raw = {};
    for (const path of ['ordinary', 'conditional']) {
      const ctx = await newCtx(profile, T('2026-11-20T05:00:00Z'), 'eb7a-boot-' + path);
      try {
        const at = T('2026-11-20T05:00:00Z');
        const killable = H.killableDb(ctx.f.db);
        const tr = H.transportDouble({ enqueue: async () => { killable.kill(); throw new Error('process killed inside rpc'); } });
        await assert.rejects(ctx.valve.executeValveAttempt({ db: killable, deviceEui: EUI, command: cmd('cmd-1'), frame: H.FRAME_TIMED(2), transport: tr,
          now: H.iso(at), trustedContext: ctx.clock.at(at), enqueueNow: () => at + 1000, warn() {} }), /process killed/);
        H.reopen(ctx.f, profile);
        const before = await rowOf(ctx, 'cmd-1');
        assert.equal(H.parseTransport(before).phase, 'ATTEMPTED');
        const owner = { type: 'expectation', id: before.expectation_id };
        const tr2 = H.transportDouble({ readable: false });
        let after; let replayResult;
        if (path === 'ordinary') {
          replayResult = await attempt(ctx, { command: cmd('cmd-1'), transport: tr2, at: at + 60000 });
          assert.equal(replayResult.result.replayed, true);
        } else {
          replayResult = { result: await ctx.valve.recoverValveCommand({ db: ctx.f.db, deviceEui: EUI, owner, now: H.iso(at + 60000) }) };
          assert.equal(replayResult.result.phase, 'UNKNOWN');
        }
        after = await rowOf(ctx, 'cmd-1');
        assert.equal(tr2.counters.enqueues, 0);
        steps.push({ name: path + ' restart', evidence: H.ownerEvidence(after), counters: { new_physical_enqueues: tr2.counters.enqueues + 0 },
          rawPhase: H.parseTransport(after).phase, path });
        raw[path] = { before_restart: H.stableRow(before, ctx.idMap), after: H.stableRow(after, ctx.idMap) };
      } finally { done(ctx); }
    }
    return { steps, seeds: { crash: 'harness-injected kill inside the RPC; durable rows from the producer', conditional_recovery: 'producer (recoverValveCommand), not the policy worker' }, raw };
  },

  async 'queue-absence-is-not-delivery'(c, profile) {
    assert.deepEqual(types(c), ['queue_snapshot']);
    assert.deepEqual(c.input.events[0].items, []);
    const at = T('2026-11-20T05:00:00Z');
    const ctx = await newCtx(profile, at);
    try {
      const tr = H.transportDouble({ enqueue: async (item, n, items) => { items.push({ id: 'queue-1', fPort: item.fPort, data: item.data }); return { id: 'queue-1' }; } });
      const { result } = await attempt(ctx, { command: cmd('cmd-1'), transport: tr, at });
      assert.equal(result.queue_id, 'queue-1');
      const row = await rowOf(ctx, 'cmd-1');
      const queueRead = async (readAt, device) => {
        try { const items = await tr.getDeviceQueue(); return { device_eui: device || EUI, readable: true, items: items.map((i) => i.id), read_at: H.iso(readAt) }; }
        catch (error) { return { device_eui: device || EUI, readable: false, items: null, read_at: H.iso(readAt), error: error.code || 'queue_unreadable' }; }
      };
      const steps = [];
      const present = await queueRead(at + 30000);                       // control: the ID is still queued
      steps.push({ name: 'control: stored ID still in a readable queue', control: { transport: 'queued', observation: 'unobserved' }, evidence: H.ownerEvidence(row, { queueRead: present }) });
      const unreadableTr = H.transportDouble({ readable: false });
      const unreadable = await (async () => { try { await unreadableTr.getDeviceQueue(); } catch (error) { return { device_eui: EUI, readable: false, items: null, read_at: H.iso(at + 40000), error: error.code }; } })();
      steps.push({ name: 'control: unreadable queue', control: { transport: 'queued', observation: 'unobserved' }, evidence: H.ownerEvidence(row, { queueRead: unreadable }) });
      tr.items.length = 0;                                                // the valve fetched the frame
      const absent = await queueRead(at + 60000);
      assert.deepEqual(absent.items, []);
      steps.push({ name: 'control: readable queue of another device', control: { transport: 'queued', observation: 'unobserved' },
        evidence: H.ownerEvidence(row, { queueRead: { ...absent, device_eui: 'A840410000000001' } }) });
      steps.push({ name: 'control: read older than the acceptance', control: { transport: 'queued', observation: 'unobserved' },
        evidence: H.ownerEvidence(row, { queueRead: { ...absent, read_at: H.iso(at - 1000) } }) });
      steps.push({ name: 'control: unreadable read that still carries an item array', control: { transport: 'queued', observation: 'unobserved' },
        evidence: H.ownerEvidence(row, { queueRead: { ...absent, readable: false } }) });
      steps.push({ name: 'control: neither the read nor the owner carries a device identity', control: { transport: 'queued', observation: 'unobserved' },
        evidence: { ...H.ownerEvidence(row, { queueRead: { ...absent, device_eui: null } }), identity: { command_id: row.command_id, expectation_id: row.expectation_id } } });
      steps.push({ name: 'control: read items that are not queue IDs', control: { transport: 'queued', observation: 'unobserved' },
        evidence: H.ownerEvidence(row, { queueRead: { ...absent, items: [{ id: 'queue-other' }] } }) });
      steps.push({ name: 'stored ID absent from a later readable same-device read', evidence: H.ownerEvidence(row, { queueRead: absent }), absent: ['safe_to_resend', 'definitely_missed'] });
      // Attempted owner without a stored ID: absence alone leaves it uncertain.
      const ctx2 = await newCtx(profile, at, 'eb7a-boot-b');
      try {
        const lost = H.transportDouble({ enqueue: async () => { throw new Error('reply lost'); } });
        await attempt(ctx2, { command: cmd('cmd-2'), transport: lost, at });
        const row2 = await rowOf(ctx2, 'cmd-2');
        steps.push({ name: 'control: attempted owner without a stored ID, readable empty queue', control: { transport: 'uncertain', observation: 'unobserved' },
          evidence: H.ownerEvidence(row2, { queueRead: absent }) });
      } finally { done(ctx2); }
      return { steps, seeds: { accepted_owner: 'producer (executeValveAttempt, queue-1)', queue_read: 'transport double read; queue contents test-supplied' }, raw: { accepted: H.stableRow(row, ctx.idMap), read: absent } };
    } finally { done(ctx); }
  },

  async 'open-then-closed'(c, profile) {
    assert.deepEqual(types(c), ['attributed_report', 'attributed_report']);
    const [open, close] = c.input.events;
    const t0 = T('2026-11-20T06:00:00Z');
    const ctx = await newCtx(profile, t0);
    try {
      const tr = H.transportDouble();
      await attempt(ctx, { command: cmd('cmd-1', { expectation_id: c.input.context.expectation_id, duration_minutes: 10 }), frame: H.FRAME_TIMED(10), transport: tr, at: t0 });
      const accepted = await rowOf(ctx, 'cmd-1');
      const r1 = await observe(ctx, open.position, T(open.at));
      assert.equal(r1.kind, 'owner');
      const running = await rowOf(ctx, 'cmd-1');
      const r2 = await observe(ctx, close.position, T(close.at));
      assert.equal(r2.kind, 'closed');
      const complete = await rowOf(ctx, 'cmd-1');
      return { steps: [
        { name: 'receipt only, before any report', control: { observation: 'unobserved', observed_open_at: null }, evidence: H.ownerEvidence(accepted) },
        { name: 'O1: after the attributed OPEN', control: { observation: 'observed_running', reconciliation_state: 'OBSERVED_RUNNING', observed_open_at: open.at, observed_close_at: null }, evidence: H.ownerEvidence(running) },
        { name: 'control: a running row with no OPEN time is not classified as observed', control: {}, absent: ['observation', 'observed_open_at'],
          evidence: { ...H.ownerEvidence(running), observation: { raw_reconciliation_state: 'OBSERVED_RUNNING', observed_open_at: null, observed_close_at: null } } },
        { name: 'after the attributed CLOSED', evidence: H.ownerEvidence(complete), absent: ['physical_closed', 'physically_closed', 'safe_to_resend', 'definitely_missed'] }],
        seeds: { owner: 'producer (executeValveAttempt)', reports: 'producer (recordValveObservation, trusted runtime clock double)' },
        raw: { running: H.stableRow(running, ctx.idMap), complete: H.stableRow(complete, ctx.idMap), report_kinds: [r1.kind, r2.kind] } };
    } finally { done(ctx); }
  },

  async 'close-owner-observed'(c, profile) {
    assert.deepEqual(types(c), ['attributed_report']);
    assert.equal(c.input.context.action, 'CLOSE');
    const t0 = T('2026-11-20T06:00:00Z');
    const ctx = await newCtx(profile, t0);
    try {
      const tr = H.transportDouble();
      await attempt(ctx, { command: cmd('cmd-1', { action: 'CLOSE', duration_minutes: undefined }), frame: H.FRAME_CLOSE, transport: tr, at: t0 });
      const before = await rowOf(ctx, 'cmd-1');
      const reportAt = H.iso(t0 + 60000);
      const reportId = 'report-close-1';
      const res = await ctx.valve.observeClosedEvidence({ db: ctx.f.db, deviceEui: EUI, observedState: c.input.events[0].position, observedAt: reportAt,
        event_identity: reportId, runtimeContext: ctx.clock.at(t0 + 61000) });
      assert.equal(res.quiesced.length, 1);
      const after = await rowOf(ctx, 'cmd-1');
      const credit = res.quiesced[0];
      assert.equal(credit.expectation_id, before.expectation_id);
      assert.equal(credit.observation.event_identity, reportId);
      assert.equal(credit.observation.observed_at, reportAt);
      assert.equal(after.observed_close_at, reportAt);
      assert.deepEqual(H.parseTransport(after).closed_observation, credit.observation);
      // The clean evidence carries one valid runtime receipt on both the stored observation and the returned credit.
      const clean = credit.observation.receipt;
      assert.ok(clean && typeof clean.boot_id === 'string' && clean.boot_id && Number.isInteger(clean.uptime_ms));
      assert.deepEqual(H.parseTransport(after).closed_observation.receipt, clean);
      const evidence = H.ownerEvidence(after);
      const write = { device_eui: EUI, previous_close_at: before.observed_close_at, result: res };
      const credited = { ...evidence, observation: { ...evidence.observation, close_write: write } };
      const withWrite = (value) => ({ ...evidence, observation: { ...evidence.observation, close_write: value } });
      const withStored = (patch) => ({ ...credited, transport: { ...evidence.transport, persisted: { ...evidence.transport.persisted,
        closed_observation: patch(evidence.transport.persisted.closed_observation) } } });
      const withReturned = (patch) => withWrite({ ...write, result: { ...res, quiesced: [{ ...credit, observation: patch(credit.observation) }] } });
      const dropReceipt = ({ receipt, ...rest }) => rest;
      const withheld = (name, input) => ({ name, evidence: input, control: {}, absent: ['observation', 'physically_closed'],
        check: (projected) => projected.observation?.observed_close_at === reportAt ? null : 'raw CLOSED time was lost' });
      return { steps: [
          { name: 'CLOSE owner, trusted CLOSED after its claim', evidence: credited, control: { ...c.expected, observed_close_at: reportAt }, absent: ['physical_closed', 'physically_closed', 'safe_to_resend', 'definitely_missed'] },
          withheld('a row timestamp without the attributed write', evidence),
          withheld('definitively rejected CLOSE with a recorded CLOSED write', { ...credited, transport: { ...evidence.transport, persisted: { ...evidence.transport.persisted, phase: 'enqueue_rejected' } } }),
          withheld('one CLOSED report credited to two owners', withWrite({ ...write, result: { ...res, quiesced: [credit, { ...credit, expectation_id: 'other-owner' }] } })),
          withheld('a CLOSED report older than the prior credit', withWrite({ ...write, previous_close_at: H.iso(Date.parse(reportAt) + 1000) })),
          withheld('neither the stored observation nor the returned credit has a runtime receipt', { ...withStored(dropReceipt), observation: withReturned(dropReceipt).observation }),
          withheld('stored and returned receipts are equal but the uptime is negative', { ...withStored((o) => ({ ...o, receipt: { ...clean, uptime_ms: -1 } })), observation: withReturned((o) => ({ ...o, receipt: { ...clean, uptime_ms: -1 } })).observation }),
          withheld('stored and returned receipts are equal but the boot ID is empty', { ...withStored((o) => ({ ...o, receipt: { ...clean, boot_id: '' } })), observation: withReturned((o) => ({ ...o, receipt: { ...clean, boot_id: '' } })).observation }),
          withheld('stored CLOSE observation has no runtime receipt', withStored(dropReceipt)),
          withheld('returned CLOSE credit has no runtime receipt', withReturned(dropReceipt)),
          withheld('stored runtime receipt has no boot ID', withStored((o) => ({ ...o, receipt: { uptime_ms: clean.uptime_ms } }))),
          withheld('returned runtime receipt has a negative uptime', withReturned((o) => ({ ...o, receipt: { ...clean, uptime_ms: -1 } }))),
          withheld('returned runtime receipt has a fractional uptime', withReturned((o) => ({ ...o, receipt: { ...clean, uptime_ms: clean.uptime_ms + 0.5 } }))),
          withheld('boot ID differs between the stored and returned receipts (uptime equal)', withReturned((o) => ({ ...o, receipt: { boot_id: clean.boot_id + '-other', uptime_ms: clean.uptime_ms } }))),
          withheld('uptime differs between the stored and returned receipts (boot ID equal)', withReturned((o) => ({ ...o, receipt: { boot_id: clean.boot_id, uptime_ms: clean.uptime_ms + 1 } }))),
          withheld('stored receipt inherited from a prototype', withStored((o) => Object.assign(Object.create({ receipt: clean }), dropReceipt(o)))),
          withheld('CLOSED report identity differs from the persisted report', withWrite({ ...write, result: { ...res, quiesced: [{ ...credit, observation: { ...credit.observation, event_identity: 'other-report' } }] } })),
          { name: 'control: a closed row with no CLOSED time is not classified as observed', control: {}, absent: ['observation'],
            evidence: { ...H.ownerEvidence(after), observation: { raw_reconciliation_state: 'OBSERVED_CLOSED', observed_open_at: null, observed_close_at: null } } }],
        seeds: { owner: 'producer (executeValveAttempt, CLOSE frame)', report: 'producer (observeClosedEvidence)' },
        raw: { before: H.stableRow(before, ctx.idMap), after: H.stableRow(after, ctx.idMap), quiesced: res.quiesced.length } };
    } finally { done(ctx); }
  },
};

// Stale monitor fixtures: anchor chosen so the producer's own snapshot yields the
// fixture's future_effect_end (10-minute default interval + 2 minute frame).
function staleDriver(withOpen) {
  return async (c, profile) => {
    assert.equal(c.input.events.length, 1); assert.equal(c.input.events[0].type, 'tick');
    const end = T(c.input.context.future_effect_end);
    const anchor = end - (31 + 2) * 60000;
    const ctx = await newCtx(profile, anchor);
    try {
      const tr = H.transportDouble();
      await attempt(ctx, { command: cmd('cmd-1'), transport: tr, at: anchor });
      if (withOpen) assert.equal((await observe(ctx, 'OPEN', anchor + 8 * 60000)).kind, 'owner');
      const before = await rowOf(ctx, 'cmd-1');
      // Seed check against the fixture context: the producer produced the context.
      assert.equal(before.reconciliation_state, c.input.context.reconciliation_state);
      assert.equal(H.parseTransport(before).effect_snapshot.future_effect_end, c.input.context.future_effect_end);
      await ctx.workers.runReconciliationTick({ db: ctx.f.db, now: new Date(T(c.input.events[0].at)), warn() {} });
      const after = await rowOf(ctx, 'cmd-1');
      return { steps: [{ name: 'after the monitor tick', evidence: H.ownerEvidence(after), absent: ['safe_to_resend'] }],
        seeds: { owner: 'producer (executeValveAttempt' + (withOpen ? ' + recordValveObservation OPEN' : '') + '); anchor chosen so the snapshot deadline equals the fixture context', monitor: 'producer (runReconciliationTick)' },
        raw: { before: H.stableRow(before, ctx.idMap), after: H.stableRow(after, ctx.idMap) } };
    } finally { done(ctx); }
  };
}
drivers['stale-pending-observation'] = staleDriver(false);
drivers['stale-observed-running'] = staleDriver(true);
drivers['stale-boundary-inclusive'] = staleDriver(false);

drivers['no-deadline-does-not-age-out'] = async (c, profile) => {
  assert.equal(c.input.events.length, 1); assert.equal(c.input.context.future_effect_end, null);
  const at = T('2026-11-20T05:00:00Z');
  const ctx = await newCtx(profile, at);
  try {
    // A CLOSE reservation carries no snapshot and no timed duration: the real producer
    // of a row with no usable deadline.
    await ctx.valve.reserveValveCommand({ db: ctx.f.db, command: cmd('cmd-1', { action: 'CLOSE', duration_minutes: undefined }), now: H.iso(at) });
    const before = await rowOf(ctx, 'cmd-1');
    assert.equal(before.reconciliation_state, c.input.context.reconciliation_state);
    assert.equal(H.parseTransport(before).effect_snapshot, undefined);
    await ctx.workers.runReconciliationTick({ db: ctx.f.db, now: new Date(T(c.input.events[0].at)), warn() {} });
    const after = await rowOf(ctx, 'cmd-1');
    const steps = [{ name: 'a week later, no usable deadline', evidence: H.ownerEvidence(after), absent: ['safe_to_resend', 'definitely_missed'] }];
    // Control: a legacy timed row without a snapshot or phase ages out from expected_close_at.
    const ctx2 = await newCtx(profile, at, 'eb7a-boot-b');
    try {
      await ctx2.valve.reserveValveCommand({ db: ctx2.f.db, command: cmd('cmd-2'), now: H.iso(at) });
      const legacy = await rowOf(ctx2, 'cmd-2');
      await ctx2.workers.runReconciliationTick({ db: ctx2.f.db, now: new Date(at + 2 * 60000 + 1800000 + 1), warn() {} });
      const aged = await rowOf(ctx2, 'cmd-2');
      steps.push({ name: 'control: legacy timed reservation ages out after expected close + 1800 s', control: { observation: 'stale_no_observation', reconciliation_state: 'STALE_NO_OBSERVATION' }, evidence: H.ownerEvidence(aged) });
      return { steps, seeds: { owner: 'producer (reserveValveCommand CLOSE; legacy control: reserveValveCommand)', monitor: 'producer (runReconciliationTick)' },
        raw: { before: H.stableRow(before, ctx.idMap), after: H.stableRow(after, ctx.idMap), legacy_aged: H.stableRow(aged, ctx2.idMap), legacy_before: H.stableRow(legacy, ctx2.idMap) } };
    } finally { done(ctx2); }
  } finally { done(ctx); }
};

// Evidence-only baseline for the held fixture. Nothing here is compared with `expected`.
async function heldDuplicateReordered(c, profile) {
  const ctx = await newCtx(profile, T('2026-11-20T06:00:00Z'));
  try {
    const log = [];
    for (const e of c.input.events) {
      const r = await observe(ctx, e.position, T(e.at));
      log.push({ id: e.id, position: e.position, kind: r.kind });
    }
    const rows = await H.ownerRows(ctx.f.db);
    return { raw: { reports: log, owner_rows: rows.length, rows: rows.map((r) => H.stableRow(r, ctx.idMap)) } };
  } finally { done(ctx); }
}

module.exports = { drivers, heldDuplicateReordered, newCtx, attempt, done, rowOf, live, T, cmd };
