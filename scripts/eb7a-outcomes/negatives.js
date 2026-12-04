'use strict';
// Negative controls for the projector's own evidence rules. Each step derives its evidence
// from a row a real producer wrote, then edits one field by hand (labelled in the step
// name), and asserts only that NO class is emitted. "No class" is the absence of a ruling,
// not a disposition: nothing here says what a held shape means. The only positive step is
// the refusal gate unit, built from hand-supplied evidence and given no fixture credit.
const assert = require('node:assert/strict');
const H = require('./harness');
const S = require('./scenarios');

const EUI = H.FIXTURE_EUI;
const none = (name, evidence, absent, check) => ({ name: 'no class: ' + name, control: {}, absent, evidence, check });
const pos = (name, evidence, control, absent, check) => ({ name: 'class: ' + name, control, absent, evidence, check });
const keeps = (phase, extra) => (p) => (p.transport && p.transport.evidence && p.transport.evidence.original_phase === phase && (!extra || extra(p)) ? null : 'the original phase and attempt fields were not kept on the result');
const edit = (evidence, patch) => ({ ...evidence, ...patch });
const withPersisted = (evidence, persisted, extra) => edit(evidence, { transport: { ...evidence.transport, persisted, ...(extra || {}) } });

async function negativeSteps(profile) {
  const at = S.T('2026-11-20T05:00:00Z');
  const steps = [];
  const ctx = await S.newCtx(profile, at, 'eb7a-boot-neg');
  try {
    const tr = H.transportDouble({ enqueue: async (item, n, items) => { items.push({ id: 'queue-1' }); return { id: 'queue-1' }; } });
    const accepted = await S.attempt(ctx, { command: S.cmd('neg-accepted'), transport: tr, at });
    const acceptedRow = await S.rowOf(ctx, 'neg-accepted');
    const ctxL = await S.newCtx(profile, at, 'eb7a-boot-neg-l');
    let lost; let lostRow;
    try {
      lost = await S.attempt(ctxL, { command: S.cmd('neg-lost'), transport: H.transportDouble({ enqueue: async () => { throw new Error('reply lost'); } }), at });
      lostRow = await S.rowOf(ctxL, 'neg-lost');
    } finally { S.done(ctxL); }
    // An ordinary reservation conflicts with an active owner on the same valve, so it gets its own database.
    const ctxR = await S.newCtx(profile, at, 'eb7a-boot-neg-r');
    let reserved; let reservedRow;
    try {
      reserved = await ctxR.valve.reserveValveCommand({ db: ctxR.f.db, command: S.cmd('neg-reserved', { duration_minutes: 2 }), now: H.iso(at) });
      reservedRow = await S.rowOf(ctxR, 'neg-reserved');
    } finally { S.done(ctxR); }
    // A genuine reservation result for a different command (B), from its own database.
    const ctxB = await S.newCtx(profile, at, 'eb7a-boot-neg-b');
    let reservedB;
    try { reservedB = await ctxB.valve.reserveValveCommand({ db: ctxB.f.db, command: S.cmd('neg-reserved-b', { duration_minutes: 2 }), now: H.iso(at) }); } finally { S.done(ctxB); }
    assert.notEqual(reservedB.command_id, reserved.command_id);
    assert.notEqual(reservedB.expectation.expectation_id, reserved.expectation.expectation_id);
    const base = H.ownerEvidence(acceptedRow, { live: S.live(accepted.result) });
    const lostBase = H.ownerEvidence(lostRow, { live: S.live(lost.result) });
    const resBase = H.ownerEvidence(reservedRow, { admission: { layer: 'edge', owner: { type: 'expectation', id: reservedRow.expectation_id, command_id: 'neg-reserved' }, reservation: reserved } });
    const T0 = H.parseTransport(acceptedRow);
    const bare = H.parseTransport(reservedRow);
    const noTr = ['transport'];

    // H1: phase-less owner carrying attempt evidence; returned UNKNOWN over an empty record.
    const H1 = { transport: 'uncertain', may_water: true };
    steps.push(pos('H1 phase-less owner with a bare attempted_at is uncertain (hand-edited)', withPersisted(resBase, { ...bare, attempted_at: H.iso(at) }), H1, [], keeps(null, (p) => p.transport.evidence.attempted_at === H.iso(at))));
    steps.push(pos('H1 phase-less owner with an attempt receipt is uncertain (hand-edited)', withPersisted(resBase, { ...bare, attempt_receipt: { boot_id: 'b', uptime_ms: 1 } }), H1, [], keeps(null, (p) => p.transport.evidence.attempt_receipt.boot_id === 'b')));
    steps.push(none('returned UNKNOWN over an empty persisted record (hand-edited live result)', edit(resBase, { transport: { ...resBase.transport, live: { accepted: false, phase: 'UNKNOWN', queue_id: null } } }), noTr));
    const attached = (patch) => edit(resBase, { admission: { ...resBase.admission, reservation: { ...reserved, ...patch } } });
    steps.push(none('reservation without the producer\'s fresh-reservation result', edit(resBase, { admission: { layer: 'edge', owner: resBase.admission.owner } }), noTr));
    steps.push(none('reservation read back as a replay (ids kept)', attached({ replayed: true, send: false }), noTr));
    steps.push(none('reservation result marked both replayed and sendable (ids kept, hand-edited)', attached({ replayed: true, send: true }), noTr));
    // T1: the reservation result must name this owner row and this command, not only sit beside it.
    steps.push(none('genuine fresh reservation result for another command attached to this owner', edit(resBase, { admission: { ...resBase.admission, reservation: reservedB } }), noTr,
      (projected) => (projected.admission && projected.admission.state === 'accepted' && projected.admission.layer === 'edge' ? null : 'the correctly bound owner lost its edge admission')));
    steps.push(none('reservation result names this owner row but another command (hand-edited)', attached({ command_id: reservedB.command_id }), noTr));
    steps.push(none('reservation result names this command but another owner row (hand-edited)', attached({ expectation: { ...reserved.expectation, expectation_id: reservedB.expectation.expectation_id } }), noTr));
    steps.push(none('reservation result with no command ID', attached({ command_id: undefined }), noTr));
    steps.push(none('reservation result with no nested expectation ID', attached({ expectation: undefined, expectation_id: reservedRow.expectation_id }), noTr));
    steps.push(none('fresh reservation for a different owner', edit(resBase, { admission: { ...resBase.admission,
      owner: { ...resBase.admission.owner, id: 'other-owner' } } }), ['transport', 'admission']));
    steps.push(none('fresh reservation for a different command', edit(resBase, { admission: { ...resBase.admission,
      owner: { ...resBase.admission.owner, command_id: 'other-command' } } }), ['transport', 'admission']));
    // INTENT-only, recovered UNKNOWN without attempt evidence, rejection phases.
    const { attempted_at, attempt_receipt, attempt_trusted_at, enqueue_timeout_ms, ...pre } = H.parseTransport(lostRow);
    steps.push(pos('H1 legacy INTENT-only owner is uncertain, not not_attempted (hand-edited)', withPersisted(lostBase, { ...pre, phase: 'INTENT', intent_at: H.iso(at) }), H1, [], keeps('INTENT')));
    steps.push(pos('H1 recovered UNKNOWN without attempt evidence is uncertain (hand-edited)', withPersisted(lostBase, { ...pre, phase: 'UNKNOWN', recovered_at: H.iso(at) }), H1, [], keeps('UNKNOWN')));
    steps.push(none('H1 UNKNOWN with neither attempt evidence nor a recovery stamp (the label alone proves nothing)', withPersisted(lostBase, { ...pre, phase: 'UNKNOWN' }), noTr));
    steps.push(none('H1 ATTEMPTED that has a queue ID is not an unproved attempt (hand-edited)', withPersisted(lostBase, { ...H.parseTransport(lostRow), phase: 'ATTEMPTED', queue_id: 'queue-1' }), noTr));
    steps.push(none('H1 unproved attempt that also has an accepted time (hand-edited)', withPersisted(lostBase, { ...H.parseTransport(lostRow), accepted_at: H.iso(at) }), noTr));
    const rejected = (phase, patch) => withPersisted(lostBase, { ...H.parseTransport(lostRow), phase, failure_code: phase, failed_at: H.iso(at), ...(patch || {}) });
    const rejectionKept = (phase) => (p) => (p.rejection && p.rejection.phase === phase && p.rejection.failure_code === phase && !p.transport.state ? null : 'the trusted rejection phase and reason were not kept as their own fact');
    steps.push(none('H1 trusted rejection enqueue_rejected keeps its own phase and reason, no transport class (hand-edited)', rejected('enqueue_rejected'), noTr, rejectionKept('enqueue_rejected')));
    steps.push(none('H1 trusted pre-acceptance failure keeps its own phase and reason, no transport class (hand-edited)', rejected('enqueue_failed_before_acceptance'), noTr, rejectionKept('enqueue_failed_before_acceptance')));
    for (const [label, patch] of [['failure code differs from the phase', { failure_code: 'other' }], ['no failure time', { failed_at: undefined }], ['carries a cancel stamp', { cancelled_before_send_at: H.iso(at) }], ['carries a queue ID', { queue_id: 'queue-1' }]]) {
      steps.push(none('H1 rejection fact withheld: ' + label + ' (hand-edited)', rejected('enqueue_rejected', patch), noTr, (p) => (p.rejection ? 'a rejection fact was claimed without the full trusted record' : null)));
    }
    // Cancel shapes: stamps, a cancelled row, a flush mark, a supplied cancel result, a missing statement.
    steps.push(none('H2 never-enqueued stamp on a cancelled row (hand-edited)', edit(withPersisted(lostBase, { ...H.parseTransport(lostRow), phase: 'enqueue_failed_before_acceptance', cancelled_before_send_at: H.iso(at) }),
      { observation: { raw_reconciliation_state: 'CANCELLED', observed_open_at: null, observed_close_at: null }, transport: { ...lostBase.transport, persisted: { ...H.parseTransport(lostRow), phase: 'enqueue_failed_before_acceptance', cancelled_before_send_at: H.iso(at) }, row: { cancel_reason: 'cancelled_by_operator' } } }), noTr));
    steps.push(none('H3 ordinary-cancelled accepted owner with an absent-ID read (hand-edited row)', edit(base, {
      observation: { raw_reconciliation_state: 'CANCELLED', observed_open_at: null, observed_close_at: null },
      transport: { ...base.transport, row: { cancel_reason: 'cancelled_by_operator' }, queue_read: { device_eui: EUI, readable: true, items: [], read_at: H.iso(at + 60000) } } }), noTr));
    steps.push(none('H4 CANCELLED row that kept an OPEN time (hand-edited)', edit(base, { observation: { raw_reconciliation_state: 'CANCELLED', observed_open_at: H.iso(at + 120000), observed_close_at: null } }), ['observation', 'observed_open_at']));
    steps.push(none('flush-invalidated owner (hand-edited)', withPersisted(lostBase, { ...H.parseTransport(lostRow), queue_id: 'queue-1', invalidated_by_flush: 'f1', invalidated_at: H.iso(at) }), noTr));
    const cancelResult = { ok: false, error: 'transport_uncertain', outcome: 'uncertain', pending: true };
    steps.push(none('H5 supplied cancel result: transport unclassified, raw result carried', edit(base, { cancellation: cancelResult }), noTr,
      (projected) => (JSON.stringify(projected.cancellation && projected.cancellation.raw) === JSON.stringify(cancelResult) ? null : 'supplied cancel result was not carried on the projection')));
    const noStatement = { ...base }; delete noStatement.cancellation;
    steps.push(none('H5 caller makes no statement about a cancel result', noStatement, noTr,
      (projected) => !Object.hasOwn(projected.transport.raw, 'cancellation') ? null : 'missing cancellation was replaced'));
    steps.push(none('owner row evidence is an empty object', edit(base, { transport: { ...base.transport, row: {} } }), noTr));
    // Own properties only: an inherited cancellation statement or report time is not evidence.
    const inheriting = (proto, own) => Object.assign(Object.create(proto), own);
    const { cancellation: dropped, ...baseNoCancel } = base;
    steps.push(none('cancellation null inherited from a prototype', inheriting({ cancellation: null }, baseNoCancel), noTr,
      (projected) => (!Object.hasOwn(projected.transport.raw, 'cancellation') ? null : 'inherited cancellation was copied into the raw evidence')));
    steps.push(none('cancellation result inherited from a prototype', inheriting({ cancellation: { outcome: 'uncertain' } }, baseNoCancel), noTr,
      (projected) => (!Object.hasOwn(projected, 'cancellation') && !Object.hasOwn(projected.transport.raw, 'cancellation') ? null : 'inherited cancellation was carried as evidence')));
    steps.push(none('owner row inherits its cancellation reason', edit(base, {
      transport: { ...base.transport, row: Object.create({ cancel_reason: null }) } }), noTr));
    steps.push(none('owner row has undefined cancellation reason', edit(base, {
      transport: { ...base.transport, row: { cancel_reason: undefined } } }), noTr));
    steps.push(none('raw reconciliation state is not a known state', edit(base, { observation: { raw_reconciliation_state: 'SOMETHING_ELSE', observed_open_at: null, observed_close_at: null } }), noTr));
    steps.push(none('owner identity does not match the evidence identity', edit(base, { identity: { ...base.identity, expectation_id: 'another-owner' } }), ['transport', 'admission', 'layer']));

    // Report times and observation shapes.
    const obs = (state, open, close) => edit(base, { observation: { raw_reconciliation_state: state, observed_open_at: open, observed_close_at: close } });
    const O = H.iso(at + 120000); const C = H.iso(at + 600000);
    const obsInherit = (state, inherited) => edit(base, { observation: inheriting(inherited, { raw_reconciliation_state: state }) });
    const OPEN_AT = H.iso(at + 120000); const CLOSE_AT = H.iso(at + 600000);
    steps.push(none('OBSERVED_RUNNING with an OPEN time inherited from a prototype', obsInherit('OBSERVED_RUNNING', { observed_open_at: OPEN_AT, observed_close_at: null }), ['observation']));
    steps.push(none('STALE_OPEN_OBSERVED with an OPEN time inherited from a prototype', obsInherit('STALE_OPEN_OBSERVED', { observed_open_at: OPEN_AT, observed_close_at: null }), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with both times inherited from a prototype', obsInherit('OBSERVED_COMPLETE', { observed_open_at: OPEN_AT, observed_close_at: CLOSE_AT }), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with an own OPEN time and an inherited CLOSED time', edit(base, { observation: inheriting({ observed_close_at: CLOSE_AT },
      { raw_reconciliation_state: 'OBSERVED_COMPLETE', observed_open_at: OPEN_AT }) }), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with an inherited OPEN time and an own CLOSED time', edit(base, { observation: inheriting({ observed_open_at: OPEN_AT },
      { raw_reconciliation_state: 'OBSERVED_COMPLETE', observed_close_at: CLOSE_AT }) }), ['observation']));
    steps.push(none('OBSERVED_CLOSED with a CLOSED time inherited from a prototype', obsInherit('OBSERVED_CLOSED', { observed_open_at: null, observed_close_at: CLOSE_AT }), ['observation']));
    steps.push(none('empty observation carries no report state', edit(base, { observation: {} }), ['observation']));
    steps.push(none('inherited observation state key', obs('constructor', null, null), ['observation']));
    steps.push(none('OPEN on an impossible calendar date', obs('OBSERVED_RUNNING', '2026-02-30T05:02:00Z', null), ['observation']));
    steps.push(none('STALE_OPEN_OBSERVED without an OPEN time', obs('STALE_OPEN_OBSERVED', null, null), ['observation']));
    steps.push(none('OBSERVED_RUNNING with a malformed OPEN time', obs('OBSERVED_RUNNING', 'yesterday', null), ['observation']));
    steps.push(none('OBSERVED_RUNNING that already has a CLOSED time', obs('OBSERVED_RUNNING', O, C), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with CLOSED before OPEN', obs('OBSERVED_COMPLETE', C, O), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with no CLOSED time', obs('OBSERVED_COMPLETE', O, null), ['observation']));
    steps.push(none('OBSERVED_CLOSED that also carries an OPEN time', obs('OBSERVED_CLOSED', O, C), ['observation']));
    steps.push(none('pending owner that carries a report time', obs('PENDING_OBSERVATION', O, null), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with a non-UTC time', obs('OBSERVED_COMPLETE', '2026-11-20 05:02:00', C), ['observation']));
    steps.push(none('OBSERVED_COMPLETE with a UTC offset instead of a Z suffix', obs('OBSERVED_COMPLETE', O.replace(/Z$/, '+00:00'), C), ['observation']));
    steps.push(none('closure is not claimed for an unclassified observation', obs('OBSERVED_RUNNING', 'yesterday', null), ['observation', 'physical_closed', 'physically_closed']));

    // Cloud receipt binding.
    const cloud = (receipt, read, identity) => ({ identity: identity || { device_eui: EUI, command_id: 'cmd-1' },
      admission: { layer: 'cloud', receipt }, transport: { edge_owner_read: read },
      observation: { raw_reconciliation_state: null, observed_open_at: null, observed_close_at: null } });
    const okReceipt = { status: 202, status_text: 'PENDING', command_id: 'cmd-1' };
    const okRead = { found: false, command_id: 'cmd-1', device_eui: EUI };
    steps.push({ name: 'positive: bound cloud receipt and negative read (hand-supplied cloud receipt)', control: { admission: 'accepted', layer: 'cloud', transport: 'not_attempted' }, evidence: cloud(okReceipt, okRead) });
    for (const [label, receipt, read, identity] of [
      ['receipt status 200', { ...okReceipt, status: 200 }, okRead],
      ['receipt text not PENDING', { ...okReceipt, status_text: 'OK' }, okRead],
      ['receipt for another command', { ...okReceipt, command_id: 'cmd-2' }, okRead],
      ['read for another command', okReceipt, { ...okRead, command_id: 'cmd-2' }],
      ['read for another device', okReceipt, { ...okRead, device_eui: 'A840410000000001' }],
      ['read without a device', okReceipt, { found: false, command_id: 'cmd-1' }],
      ['read that found an owner', okReceipt, { ...okRead, found: true }],
      ['identity without a device', okReceipt, okRead, { command_id: 'cmd-1' }],
    ]) steps.push(none('cloud ' + label, cloud(receipt, read, identity), noTr));
    steps.push(none('cloud receipt for another command gives no admission', cloud({ ...okReceipt, command_id: 'cmd-2' }, okRead), ['admission', 'layer']));

    // Admission source gate. The positive step is a projector unit with hand-built evidence.
    const refusal = (reason, producer, layer = 'edge') => ({ identity: { device_eui: EUI, command_id: 'cmd-9' }, admission: { layer, refusal: { reason, producer } } });
    steps.push({ name: 'positive (projector unit, hand-built, no fixture credit): reviewed refusal source', control: { admission: 'refused', layer: 'edge', reason: 'scope_denied' }, evidence: refusal('scope_denied', 'live-authorize') });
    for (const [label, evidence] of [
      ['held capability_unavailable reason from the nominated guard', refusal('capability_unavailable', 'live-authorize')],
      ['reviewed reason from the wrong producer', refusal('scope_denied', 'api')],
      ['reviewed reason without a producer', refusal('scope_denied', undefined)],
      ['reviewed reason at the device layer', refusal('scope_denied', 'live-authorize', 'device')],
      ['reviewed reason at the cloud layer', refusal('scope_denied', 'live-authorize', 'cloud')],
      ['unreviewed reason', refusal('made_up_reason', 'live-authorize')],
      ['inherited property name as reason', refusal('constructor', 'live-authorize')],
    ]) steps.push(none('refusal ' + label, evidence, ['admission', 'layer', 'reason']));
    const refusalWith = (refusal) => ({ identity: { device_eui: EUI, command_id: 'cmd-9' }, admission: { layer: 'edge', refusal } });
    steps.push(none('refusal reason inherited from a prototype', refusalWith(Object.assign(Object.create({ reason: 'scope_denied' }), { producer: 'live-authorize' })), ['admission', 'layer', 'reason']));
    steps.push(none('refusal producer inherited from a prototype', refusalWith(Object.assign(Object.create({ producer: 'live-authorize' }), { reason: 'scope_denied' })), ['admission', 'layer', 'reason']));

    // The two cancel readings that rulings H2 (operator cancel of an open that never left the
    // gateway) and H5 (a flush that timed out) allow. Evidence comes from real cancelActuation
    // runs through the candidate drivers; each negative changes one fact.
    const R13 = require('./remaining13');
    const outcomesJson = require('../../docs/contracts/valve-command/fixtures/outcomes.json');
    const caseOf = (id) => outcomesJson.cases.find((x) => x.id === id);
    const never = await R13.drivers['conditional-cancel-never-sent'](caseOf('conditional-cancel-never-sent'), profile);
    const h2 = never.steps[1].evidence;
    const timedOut = await R13.drivers['conditional-cancel-flush-unknown'](caseOf('conditional-cancel-flush-unknown'), profile);
    const h5 = timedOut.steps[0].evidence;
    const noProof = ['transport', 'cancellation_proof'];
    const withCancel = (ev, patch) => ({ ...ev, cancellation: { ...ev.cancellation, ...patch } });
    const withRow = (ev, patch) => ({ ...ev, transport: { ...ev.transport, row: { ...ev.transport.row, ...patch } } });
    const withPers = (ev, fn) => ({ ...ev, transport: { ...ev.transport, persisted: fn({ ...ev.transport.persisted }) } });
    const withState = (ev, state) => ({ ...ev, observation: { ...ev.observation, raw_reconciliation_state: state } });
    const inheritedCancel = (ev) => { const { cancellation, ...rest } = ev; return Object.assign(Object.create({ cancellation }), rest); };
    const unproven = (p) => (p.transport.evidence.basis === 'cancel_never_sent_stamp_provenance_unproven' && p.cancellation.raw.outcome === 'cancelled' && !p.cancellation.proof ? null : 'the unproven-provenance basis and the raw cancel result must be kept with no proof');
    steps.push(pos('H2: operator cancel result with the durable stamp is uncertain, no never_enqueued proof (the history is not provable)', h2, { transport: 'uncertain', may_water: true }, ['cancellation_proof'], unproven));
    steps.push(pos('H2: the stamped row without the live cancel result (legacy marker alone) is uncertain', { ...h2, cancellation: null }, { transport: 'uncertain', may_water: true }, ['cancellation_proof']));
    const gate = (patch) => ({ ...h2, cancellation: null, occurrence: { state: 'EXPIRED', decision_reason: 'command_expired', command_id: h2.identity.command_id, ...patch } });
    // N3: the tuple EXPIRED / command_expired / command ID is written by the resume gate, the dispatch-time expiry and the dispatcher, and a
    // hand-paired record is no provenance, so a stamped row beside it is uncertain and no gate expiry is claimed.
    steps.push(pos('H2: a hand-paired EXPIRED / command_expired occurrence beside the stamped row is no provenance: uncertain, no gate claim', gate({}), { transport: 'uncertain', may_water: true }, ['cancellation_proof'],
      (p) => (p.transport.evidence.basis === 'legacy_never_sent_marker_indistinguishable' && p.transport.evidence.gate_reason === undefined && !p.cancellation ? null : 'no gate expiry may be claimed from the paired occurrence')));
    for (const [label, patch] of [['occurrence not EXPIRED', { state: 'RESERVED' }], ['decision reason is not command_expired', { decision_reason: 'other' }], ['occurrence is for another command', { command_id: 'other-command' }]]) {
      steps.push(pos('H2: stamped row, ' + label + ', stays uncertain', gate(patch), { transport: 'uncertain' }, ['cancellation_proof']));
    }
    steps.push(none('H2: occurrence record inherited from a prototype does not prove a gate expiry', { ...h2, cancellation: null, occurrence: Object.create({ state: 'EXPIRED', decision_reason: 'command_expired', command_id: h2.identity.command_id }) }, ['cancellation_proof'], (p) => (p.transport.state === 'uncertain' ? null : 'an inherited occurrence record proved a gate expiry')));
    steps.push(none('H2: a cancel result for another owner beside an expired occurrence gets no gate or proof claim', { ...gate({}), cancellation: { ...h2.cancellation, expectationId: 'other-owner' } }, noProof));
    steps.push(none('H2: cancel result for another owner', withCancel(h2, { expectationId: 'other-owner' }), noProof));
    steps.push(none('H2: cancel result with a full flush', withCancel(h2, { queueScope: 'full_flush' }), noProof));
    steps.push(none('H2: cancel result that is a handed_off refusal', withCancel(h2, { ok: false, outcome: 'handed_off' }), noProof));
    steps.push(none('H2: successful-looking cancel result with another outcome', withCancel(h2, { outcome: 'handed_off' }), noProof));
    steps.push(none('H2: cancel result that did not succeed', withCancel(h2, { ok: false }), noProof));
    steps.push(none('H2: row is not CANCELLED', withState(h2, 'PENDING_OBSERVATION'), noProof));
    steps.push(none('H2: row has no cancel reason', withRow(h2, { cancel_reason: null }), noProof));
    steps.push(none('H2: owner is not in the never-enqueued phase', withPers(h2, (p) => ({ ...p, phase: 'INTENT' })), noProof));
    steps.push(none('H2: owner carries an attempt time', withPers(h2, (p) => ({ ...p, attempted_at: H.iso(at) })), noProof));
    steps.push(none('H2: owner carries a queue ID', withPers(h2, (p) => ({ ...p, queue_id: 'queue-1' })), noProof));
    steps.push(none('H2: owner stamp is not a UTC instant', withPers(h2, (p) => ({ ...p, cancelled_before_send_at: 'yesterday' })), noProof));
    steps.push(none('H2: cancel result inherited from a prototype', inheritedCancel(h2), noProof));
    steps.push({ name: 'H5: flush timeout result gives uncertain transport', control: { transport: 'uncertain' }, evidence: h5, absent: ['cancellation_proof'] });
    steps.push(none('H5: timeout shape without a cancel result', { ...h5, cancellation: null }, noProof));
    steps.push(none('H5: cancel result for another owner', withCancel(h5, { expectationId: 'other-owner' }), noProof));
    steps.push(none('H5: cancel result that succeeded', withCancel(h5, { ok: true }), noProof));
    steps.push(none('H5: cancel result with another error', withCancel(h5, { error: 'actuation_handed_off' }), noProof));
    steps.push(none('H5: cancel result with another outcome', withCancel(h5, { outcome: 'handed_off' }), noProof));
    steps.push(none('H5: cancel result that is not pending', withCancel(h5, { pending: false }), noProof));
    steps.push(none('H5: cancel result with another queue scope', withCancel(h5, { queueScope: 'full_flush' }), noProof));
    steps.push(none('H5: row carries a cancel reason', withRow(h5, { cancel_reason: 'operator' }), noProof));
    steps.push(none('H5: row is CANCELLED', withState(h5, 'CANCELLED'), noProof));
    steps.push(none('H5: owner has no attempt evidence', withPers(h5, (p) => { const { attempted_at, attempt_receipt, attempt_trusted_at, ...rest } = p; return rest; }), noProof));
    steps.push(none('H5: owner phase is INTENT', withPers(h5, (p) => ({ ...p, phase: 'INTENT' })), noProof));
    steps.push(none('H5: cancel result inherited from a prototype', inheritedCancel(h5), noProof));

    // Ordinary cancel (CTO ruling): uncertain transport, null proof, raw queue scope kept, may_water by evidence.
    const ord = await R13.drivers['ordinary-cancel-can-still-water'](caseOf('ordinary-cancel-can-still-water'), profile);
    const o1 = ord.steps[0].evidence; const o2 = ord.steps[1].evidence; const o3 = ord.steps[2].evidence;
    const ordOk = { transport: 'uncertain', cancellation_proof: null, may_water: true, physically_closed: null };
    for (const scope of ['target_only', 'not_queued', 'full_flush']) {
      steps.push(pos('ordinary cancel with queue scope ' + scope + ' is uncertain with a null proof, scope kept', withCancel(o1, { queueScope: scope }), ordOk, [],
        (p) => (p.cancellation.queue_scope === scope && p.cancellation.proof === null ? null : 'queue scope or null proof lost')));
    }
    steps.push(none('ordinary cancel result missing (the row alone)', { ...o1, cancellation: null }, noTr));
    steps.push(none('ordinary cancel result for another owner', withCancel(o1, { expectationId: 'other-owner' }), noTr));
    steps.push(none('ordinary cancel result that did not succeed', withCancel(o1, { ok: false }), noTr));
    steps.push(none('ordinary cancel result with another outcome', withCancel(o1, { outcome: 'handed_off' }), noTr));
    steps.push(none('ordinary cancel result with a flush_uncertain scope', withCancel(o1, { queueScope: 'flush_uncertain' }), noTr));
    steps.push(none('ordinary cancel row without a cancel reason', withRow(o1, { cancel_reason: null }), noTr));
    steps.push(none('ordinary cancel owner without a queue ID', withPers(o1, (p) => { const { queue_id, ...rest } = p; return rest; }), noTr));
    steps.push(none('ordinary cancel owner without attempt evidence', withPers(o1, (p) => { const { attempted_at, attempt_receipt, attempt_trusted_at, ...rest } = p; return rest; }), noTr));
    steps.push(none('ordinary cancel owner with a flush mark', withPers(o1, (p) => ({ ...p, invalidated_by_flush: 'f1' })), noTr));
    steps.push(none('ordinary cancel owner phase is not ACCEPTED', withPers(o1, (p) => ({ ...p, phase: 'UNKNOWN' })), noTr));
    steps.push(none('ordinary cancel result inherited from a prototype', inheritedCancel(o1), noTr));
    steps.push(none('ordinary cancel on a pending (not cancelled) row', withState(o1, 'PENDING_OBSERVATION'), noTr));
    // Handoff race and flush timeout: the owner's marks are raw evidence only.
    const race = await R13.drivers['conditional-cancel-handoff-race'](caseOf('conditional-cancel-handoff-race'), profile);
    const r1 = race.steps[0].evidence;
    steps.push(pos('handoff race result gives uncertain transport (flush marks are raw evidence)', r1, { transport: 'uncertain', may_water: true }, ['cancellation_proof']));
    steps.push(none('handoff race owner marks without the cancel result prove nothing', { ...r1, cancellation: null }, noTr));
    steps.push(none('handoff race result for another owner', withCancel(r1, { expectationId: 'other-owner' }), noTr));
    steps.push(none('handoff race result that succeeded', withCancel(r1, { ok: true }), noTr));
    steps.push(none('handoff race result with another error', withCancel(r1, { error: 'transport_uncertain' }), noTr));
    steps.push(none('handoff race result with another outcome', withCancel(r1, { outcome: 'uncertain' }), noTr));
    steps.push(none('handoff race result that is not pending', withCancel(r1, { pending: false }), noTr));
    steps.push(none('handoff race result with a target-only scope', withCancel(r1, { queueScope: 'target_only' }), noTr));
    steps.push(none('handoff race on a cancelled row', withRow(r1, { cancel_reason: 'operator' }), noTr));
    steps.push(none('handoff race owner without attempt evidence', withPers(r1, (p) => { const { attempted_at, attempt_receipt, attempt_trusted_at, ...rest } = p; return rest; }), noTr));
    steps.push(none('handoff race result inherited from a prototype', inheritedCancel(r1), noTr));
    // A bare reservation keeps today's conservative handed_off in the raw result and gets no class.
    const bareNever = await R13.drivers['conditional-cancel-never-sent'](caseOf('conditional-cancel-never-sent'), profile);
    steps.push(none('bare reservation cancelled as handed_off: raw result kept, no class (reachability open)', bareNever.steps[2].evidence, noTr,
      (p) => (p.cancellation && p.cancellation.raw.outcome === 'handed_off' && p.cancellation.raw.queueScope === 'full_flush' ? null : 'the raw conservative handed_off result was not kept')));
    // Item 3 (Fable review): handed_off with scope not_queued, from real producer runs, is uncertain like the full_flush race.
    const noQid = await R13.controls.handoffNoQueueId(profile); const retry = await R13.controls.handoffRetryAfterFlush(profile);
    for (const [label, ev] of [['no-queue-ID attempt (lost enqueue reply)', noQid.evidence], ['retry after a completed flush', retry.evidence]]) {
      steps.push(pos('handed_off with scope not_queued, ' + label + ', is uncertain: scope kept, may_water true, safe_to_resend false, never an H3 not_queued class',
        ev, { transport: 'uncertain', may_water: true, safe_to_resend: false }, ['cancellation_proof'],
        (p) => (p.transport.evidence.queue_scope === 'not_queued' && p.cancellation.raw.queueScope === 'not_queued' && p.cancellation.raw.outcome === 'handed_off' ? null : 'the raw queue scope and handed_off result must stay on the projection')));
      steps.push(none('handed_off ' + label + ' with a target-only scope', withCancel(ev, { queueScope: 'target_only' }), noTr));
      steps.push(none('handed_off ' + label + ' with a flush_uncertain scope', withCancel(ev, { queueScope: 'flush_uncertain' }), noTr));
      steps.push(none('handed_off ' + label + ' that succeeded', withCancel(ev, { ok: true }), noTr));
      steps.push(none('handed_off ' + label + ' for another owner', withCancel(ev, { expectationId: 'other-owner' }), noTr));
      steps.push(none('handed_off ' + label + ' that is not pending', withCancel(ev, { pending: false }), noTr));
      steps.push(none('handed_off ' + label + ' on a cancelled row', withRow(ev, { cancel_reason: 'operator' }), noTr));
      steps.push(none('handed_off ' + label + ' without attempt evidence', withPers(ev, (p) => { const { attempted_at, attempt_receipt, attempt_trusted_at, ...rest } = p; return rest; }), noTr));
      if (ev === noQid.evidence) {
        // Lost enqueue reply, cancel result absent: the owner is still an unproved attempt (H1), so the transport stays uncertain on that
        // basis. The hand-off basis and the raw scope belong to the cancel result and must not appear without it.
        steps.push(pos('lost enqueue reply (no queue ID), cancel result absent, stays uncertain on the attempt basis alone', { ...ev, cancellation: null }, { transport: 'uncertain', may_water: true }, ['cancellation_proof'],
          (p) => (p.transport.evidence.basis === 'durable_attempt_without_receipt' && p.transport.evidence.queue_scope === undefined && !p.cancellation ? null : 'without the cancel result only the attempt basis may be claimed, with no scope and no cancellation fact')));
      } else steps.push(none('handed_off ' + label + ' without the cancel result', { ...ev, cancellation: null }, noTr));
      steps.push(none('handed_off ' + label + ' with the result inherited from a prototype', inheritedCancel(ev), noTr));
    }
    // H2 (council round 1): a stamped never-sent cancel stays uncertain whatever its history; no positive discriminator exists in the slice.
    const h2Intent = never.steps[0].evidence;
    steps.push(pos('H2 INTENT-origin owner (fixture driver, with intent_at), cancelled with no queue read, is uncertain with no never_enqueued proof', h2Intent, { transport: 'uncertain', may_water: true }, ['cancellation_proof'], unproven));
    steps.push(pos('H2 reservation with a producer snapshot and no INTENT is uncertain too: its history cannot be told from an INTENT owner after the cancel', h2, { transport: 'uncertain', may_water: true }, ['cancellation_proof'],
      (p) => (h2.transport.persisted.intent_at == null ? unproven(p) : 'this control needs a row without intent_at')));
    steps.push(pos('H2 the same reservation row with an intent_at added by hand is uncertain', withPers(h2, (p) => ({ ...p, intent_at: H.iso(at) })), { transport: 'uncertain' }, ['cancellation_proof']));
    steps.push(none('H2 INTENT-origin row with the cancel result missing', { ...h2Intent, cancellation: null }, ['cancellation_proof'], (p) => (p.transport.state === 'uncertain' ? null : 'the marker alone must stay uncertain')));
    steps.push(none('H2 INTENT-origin row, cancel result for another owner', withCancel(h2Intent, { expectationId: 'other-owner' }), noProof));
    steps.push(pos('H2 a hand-paired expiry occurrence on an INTENT-origin row is no provenance: uncertain',
      { ...h2Intent, cancellation: null, occurrence: { state: 'EXPIRED', decision_reason: 'command_expired', command_id: h2Intent.identity.command_id } }, { transport: 'uncertain', may_water: true }, ['cancellation_proof']));
    // Council round 1 (B1): one owner and one snapshot, three histories, each through the real cancel path; with and without the transient reply.
    const pairs = await R13.controls.neverSentPairs(profile);
    const genuine = pairs.genuine_snapshot_reservation; const bareIntent = pairs.intent_without_timestamp_with_snapshot; const stamped = pairs.intent_with_timestamp_with_snapshot;
    const sameHistoryTrail = (p) => {
      try { assert.deepEqual(genuine.persisted, bareIntent.persisted); assert.deepEqual(genuine.result, bareIntent.result); assert.deepEqual(H.stableRow(genuine.row, new Map()), H.stableRow(bareIntent.row, new Map())); return null; }
      catch (error) { return 'premise: the genuine reservation and the timestamp-less INTENT owner are no longer indistinguishable after the cancel: ' + String(error.message).split('\n')[0]; }
    };
    for (const [label, pair] of [['genuine snapshot reservation', genuine], ['timestamp-less INTENT owner with the same snapshot', bareIntent], ['timestamped INTENT owner with the same snapshot', stamped]]) {
      steps.push(pos('H2 pair: ' + label + ', cancelled, with the transient reply: uncertain, no never_enqueued proof, raw reply kept', pair.withReply, { transport: 'uncertain', may_water: true, safe_to_resend: false }, ['cancellation_proof'],
        (p) => (unproven(p) || (label.startsWith('genuine') ? sameHistoryTrail(p) : null))));
      steps.push(pos('H2 pair: ' + label + ', cancelled, reply absent: uncertain on the marker alone', pair.withoutReply, { transport: 'uncertain', may_water: true }, ['cancellation_proof'],
        (p) => (p.transport.evidence.basis === 'legacy_never_sent_marker_indistinguishable' && !p.cancellation ? null : 'only the marker basis may be claimed without the reply')));
    }
    steps.push(pos('H2 pair: the genuine reservation and the timestamp-less INTENT owner give the same projection (premise: identical post-cancel evidence)', genuine.withReply, { transport: 'uncertain' }, ['cancellation_proof'], (p) => sameHistoryTrail(p)));
    // Hand-paired expiry occurrences (N3): none of them is provenance, with or without the reply.
    for (const [label, ev] of [['genuine reservation, reply absent', genuine.withoutReply], ['timestamp-less INTENT owner, reply absent', bareIntent.withoutReply]]) {
      steps.push(pos('H2 hand-paired EXPIRED / command_expired occurrence, ' + label + ': uncertain, no gate expiry claimed', { ...ev, occurrence: { state: 'EXPIRED', decision_reason: 'command_expired', command_id: ev.identity.command_id } }, { transport: 'uncertain', may_water: true }, ['cancellation_proof'],
        (p) => (p.transport.evidence.basis === 'legacy_never_sent_marker_indistinguishable' && p.transport.evidence.gate_reason === undefined ? null : 'a hand-paired occurrence must not become a gate expiry')));
    }
    // Item 2 (Fable review, now moot for the verdict): hand-paired occurrences with absent or blank command IDs stay uncertain too.
    for (const [label, idCommand, occCommand] of [['both absent', undefined, undefined], ['both null', null, null], ['both empty', '', ''], ['both blank', '  ', '  '], ['identity absent, occurrence set', undefined, 'cmd-1'], ['identity set, occurrence null', 'cmd-1', null]]) {
      const ev = { ...h2, cancellation: null, identity: { ...h2.identity, command_id: idCommand }, occurrence: { state: 'EXPIRED', decision_reason: 'command_expired', command_id: occCommand } };
      if (idCommand === undefined) delete ev.identity.command_id;
      if (occCommand === undefined) delete ev.occurrence.command_id;
      steps.push(pos('H2 hand-paired occurrence (no provenance), command IDs ' + label + ', stays uncertain', ev, { transport: 'uncertain' }, ['cancellation_proof'],
        (p) => (p.transport.evidence.basis === 'legacy_never_sent_marker_indistinguishable' ? null : 'expected the legacy marker basis, not a gate expiry')));
    }
    // H4: only attributed reports count beside a cancelled row.
    const attributed = { ...o2.transport.persisted.observation };
    const withObs = (ev, patch) => withPers(ev, (p) => ({ ...p, observation: patch === null ? undefined : { ...p.observation, ...patch } }));
    steps.push(pos('H4 attributed OPEN beside a cancelled row is observed_running', o2, { observation: 'observed_running', may_water: true, physically_closed: null }, []));
    steps.push(pos('H4 attributed OPEN and CLOSED beside a cancelled row is observed_complete', o3, { observation: 'observed_complete', may_water: null }, ['physically_closed', 'physical_closed']));
    steps.push(none('H4 cancelled row with no report record', withObs(o2, null), ['observation']));
    steps.push(none('H4 report record from another source', withObs(o2, { source: 'device_poll' }), ['observation']));
    steps.push(none('H4 report record that is report-only', withObs(o2, { report_only: true }), ['observation']));
    steps.push(none('H4 report record at another instant', withObs(o2, { observed_at: H.iso(at + 1) }), ['observation']));
    steps.push(none('H4 report record inherited from a prototype', { ...o2, transport: { ...o2.transport, persisted: Object.assign(Object.create({ observation: attributed }), Object.fromEntries(Object.entries(o2.transport.persisted).filter(([k]) => k !== 'observation'))) } }, ['observation']));
    steps.push(none('H4 raw CANCELLED row with only a CLOSED time keeps the raw report and claims no prior watering', edit(o1, { observation: { raw_reconciliation_state: 'CANCELLED', observed_open_at: null, observed_close_at: H.iso(at + 600000) } }), ['observation', 'physically_closed', 'physical_closed']));
    steps.push(pos('H4 cancel then no report: no confirmed outcome, closure unknown', o1, { physically_closed: null }, ['observation']));
    // may_water: true only on a handed-off or uncertain OPEN, never false, null without OPEN evidence.
    steps.push(pos('may_water is null for a fresh reservation (no OPEN evidence)', resBase, { transport: 'not_attempted', may_water: null }));
    steps.push(pos('may_water is null for a queued receipt (not handed off, not ruled)', base, { transport: 'queued', may_water: null }));
    steps.push(pos('may_water is null once an attributed CLOSED exists', o3, { may_water: null }));
    steps.push(pos('may_water is true for an uncertain attempt', lostBase, { transport: 'uncertain', may_water: true }));
    // Item 1 (Fable review): only a classified, attributed CLOSED removes may_water. A raw or malformed close instant cannot.
    const closeOwner = await S.drivers['close-owner-observed'](caseOf('close-owner-observed'), profile);
    const creditedClose = closeOwner.steps[0].evidence; const uncreditedClose = closeOwner.steps[1].evidence;
    const asUncertainAttempt = (ev) => withPers(ev, (p) => { const { queue_id, accepted_at, ...rest } = p; return { ...rest, phase: 'UNKNOWN' }; });
    // A credited CLOSED needs its CLOSE owner ACCEPTED (closeWriteCreditsOwner), so the open-side transport comes from a later same-device
    // read that no longer holds the queue ID (handed_off), not from rewriting the owner's phase.
    const creditedHandedOff = { ...creditedClose, transport: { ...creditedClose.transport, queue_read: { device_eui: creditedClose.identity.device_eui, readable: true, items: [], read_at: H.iso(Date.parse(creditedClose.transport.persisted.accepted_at) + 1000) } } };
    steps.push(pos('may_water is null for a handed_off transport with a credited observed_closed (ACCEPTED CLOSE owner, attributed write)', creditedHandedOff, { transport: 'handed_off', observation: 'observed_closed', may_water: null }));
    steps.push(pos('may_water stays true: uncertain transport, uncredited OBSERVED_CLOSED row time (no attributed write)', asUncertainAttempt(uncreditedClose), { transport: 'uncertain', may_water: true }, ['observation'],
      (p) => (p.observation && p.observation.observed_close_at != null ? null : 'the raw close time must stay on the result')));
    const lostWith = (observation) => edit(lostBase, { observation: { raw_reconciliation_state: 'OBSERVED_COMPLETE', observed_open_at: H.iso(at), ...observation } });
    steps.push(pos('may_water stays true: malformed close instant on OBSERVED_COMPLETE', lostWith({ observed_close_at: 'tomorrow' }), { transport: 'uncertain', may_water: true }, ['observation']));
    steps.push(pos('may_water stays true: close instant before the open on OBSERVED_COMPLETE', lostWith({ observed_close_at: H.iso(at - 1000) }), { transport: 'uncertain', may_water: true }, ['observation']));
    // An unknown raw reconciliation state is not evidence for any transport class either (the row evidence is incomplete), so nothing is
    // claimed and may_water is never set; the raw close time is retained on the result.
    steps.push(none('unknown raw state with a close time keeps the raw evidence and claims no transport', edit(lostBase, { observation: { raw_reconciliation_state: 'SOMETHING_ELSE', observed_open_at: null, observed_close_at: H.iso(at + 1000) } }), ['transport', 'observation'],
      (p) => (p.observation && p.observation.observed_close_at === H.iso(at + 1000) && p.transport && p.transport.state === null && !(p.verdicts && p.verdicts.may_water === true) ? null : 'the raw close time must be retained with no transport class and no may_water true')));
    steps.push(pos('may_water stays true: cancelled row with an unattributed CLOSED time only', edit(o1, { observation: { raw_reconciliation_state: 'CANCELLED', observed_open_at: null, observed_close_at: H.iso(at + 600000) } }), { transport: 'uncertain', may_water: true }, ['observation']));
    steps.push(pos('may_water stays true: cancelled row, OBSERVED_COMPLETE report with no attributable record', withObs(o3, null), { transport: 'uncertain', may_water: true }, ['observation']));
    steps.push(none('no OPEN evidence group: no may_water claim at all', { identity: { device_eui: EUI, command_id: 'cmd-9' }, admission: { layer: 'edge', refusal: { reason: 'scope_denied', producer: 'live-authorize' } } }, ['may_water']));
    // Refusal pairs: each coded producer is bound to its own raw code only.
    for (const [reason, producer] of [['unsupported_action', 'dispatch'], ['unsupported_command', 'live-transport'], ['missing_or_invalid_expectation_duration', 'dispatch'], ['invalid_duration', 'live-authorize'], ['not_found', 'dispatch']]) {
      steps.push(none('refusal pair ' + producer + '/' + reason + ' is not pinned', refusal(reason, producer), ['admission', 'layer', 'reason']));
    }
    for (const [reason, producer] of [['unsupported_command', 'dispatch'], ['unsupported_action', 'live-transport'], ['missing_or_invalid_expectation_duration', 'live-authorize'], ['invalid_duration', 'api']]) {
      steps.push({ name: 'class: refusal pair ' + producer + '/' + reason + ' is pinned (projector unit, hand-built)', control: { admission: 'refused', layer: 'edge', reason }, evidence: refusal(reason, producer) });
    }
  } finally { S.done(ctx); }
  return { steps, seeds: { rows: 'producer (executeValveAttempt, reserveValveCommand); each negative edits one field by hand', cloud_and_refusal: 'hand-supplied evidence' }, raw: { steps: steps.length } };
}
module.exports = { negativeSteps };
