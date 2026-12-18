'use strict';
const plan = require('./plan');
const ack = require('./ack');
const store = require('./store');
const push = require('./push');
const api = require('./api');
const workers = require('./workers');
const cloudCommands = require('./cloud-commands');
const cancel = require('./cancel');
const unclaim = require('./unclaim');
const runtime = require('./runtime');
const dispatch = require('./dispatch');
const live = require('./live-wrappers');
const claim = require('./claim');
module.exports = { ...plan, ...ack, ...api, ...workers, ...cloudCommands, ...cancel, ...unclaim, ...runtime, ...dispatch, ...live, store, push, dispatch, claim };

// X2 compatibility calls are lazy: an absent optional ingress package must not
// disable any existing transport, cancellation or worker export.
const ingressFiles = {
  routeCommand: './command-ingress',
  authenticateValveCommand: './manual-ingress',
  checkValveOwnership: './manual-ingress',
  buildValveCommand: './manual-ingress',
  cancelValveRequest: './cancel-ingress',
  parseStregaIntervalRequest: './service-interval-ingress',
  parseStregaModelRequest: './service-model-ingress',
  parseStregaTimedRequest: './service-timed-ingress',
  parseStregaMagnetRequest: './service-magnet-ingress',
  parseStregaPartialRequest: './service-partial-ingress',
  parseStregaFlushRequest: './service-flush-ingress',
  formatStregaResponse: './run-log-adapters',
  buildActuatorLog: './run-log-adapters',
};
for (const [entry, file] of Object.entries(ingressFiles)) {
  module.exports[entry] = (...args) => require(file)[entry](...args);
}

// EB7a slice 1 (proposed, unsigned): in-process outcome projection for K3 S1.
// `projectValveOutcome(evidence)` is synchronous and pure. It maps raw producer
// evidence (the persisted owner transport, the producer's own returned result, a
// same-device queue read, the raw reconciliation state and report times, and the
// caller's cancel result or an explicit null) to K3's independent facts. It grants
// no send permission and reads no clock, database or request JSON. A shape that no
// listed rule covers, or whose fields are not well formed, gets no class: the raw
// evidence stays on the result and `unclassified` names why. Unset means "no ruling
// yet", never "not applicable". Wire encoding, evidence levels and reason
// vocabulary are not standardized here.
const OUTCOME_DISQUALIFYING_TRANSPORT_KEYS = ['cancelled_before_send_at', 'cancelled_unsent_at', 'invalidated_by_flush', 'invalidated_at',
  'first_invalidated_by_flush', 'unsent_in_snapshot', 'failure_code', 'failed_at'];
const OUTCOME_OBSERVATION_STATES = {
  PENDING_OBSERVATION: 'unobserved', OBSERVED_RUNNING: 'observed_running', OBSERVED_COMPLETE: 'observed_complete',
  OBSERVED_CLOSED: 'observed_closed', STALE_NO_OBSERVATION: 'stale_no_observation', STALE_OPEN_OBSERVED: 'stale_open_observed',
};
// Pinned (producer, raw code) pairs for edge refusals (3 December CTO ruling). Each coded producer is
// bound to the code it actually emits: dispatch emits unsupported_command, live-transport emits
// unsupported_action, the live write path emits missing_or_invalid_expectation_duration. A producer
// that answers with text only has no pair. capability_unavailable is held and has no entry.
const OUTCOME_REFUSAL_SOURCES = {
  scope_denied: ['live-authorize'], scope_actor_required: ['live-authorize'], invalid_duration: ['dispatch', 'plan', 'api'],
  missing_or_invalid_expectation_duration: ['live-authorize'], not_found: ['api'], unsupported_action: ['live-transport'],
  unsupported_command: ['dispatch'], version_conflict: ['osi-irrigation-policy'],
};
const outcomeText = (value) => (typeof value === 'string' && value.trim() ? value : null);
function outcomeInstant(value) {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/.test(value)) return NaN;
  const instant = Date.parse(value);
  // Date.parse normalizes some impossible calendar values instead of rejecting them.
  return Number.isFinite(instant) && new Date(instant).toISOString().slice(0, 19) === value.slice(0, 19) ? instant : NaN;
}
const outcomeSame = (a, b) => { const x = outcomeText(a); const y = outcomeText(b); return Boolean(x && y && x.toUpperCase() === y.toUpperCase()); };

// A cloud 202 PENDING receipt for this command, as the caller identifies it.
function outcomeCloudReceipt(evidence) {
  const admission = evidence.admission;
  const receipt = admission && admission.layer === 'cloud' ? admission.receipt : null;
  if (!receipt || typeof receipt !== 'object' || receipt.status !== 202 || receipt.status_text !== 'PENDING') return null;
  const identity = evidence.identity || {};
  return outcomeText(receipt.command_id) && receipt.command_id === identity.command_id ? receipt : null;
}

function projectOutcomeAdmission(evidence) {
  const admission = evidence.admission;
  if (!admission || typeof admission !== 'object') return null;
  const identity = evidence.identity || {};
  const none = (reason) => ({ state: null, unclassified: reason, raw: { admission } });
  if (admission.refusal != null) {
    const refusal = admission.refusal;
    const reason = refusal && typeof refusal === 'object' && Object.hasOwn(refusal, 'reason') ? outcomeText(refusal.reason) : null;
    const sources = reason && Object.hasOwn(OUTCOME_REFUSAL_SOURCES, reason) ? OUTCOME_REFUSAL_SOURCES[reason] : null;
    if (admission.layer !== 'edge' || !sources || !Object.hasOwn(refusal, 'producer') || !sources.includes(refusal.producer)) return none('refusal_source_not_reviewed');
    return { state: 'refused', layer: 'edge', reason, evidence: { producer: refusal.producer, raw: { refusal } } };
  }
  if (admission.layer === 'cloud') {
    const receipt = outcomeCloudReceipt(evidence);
    return receipt ? { state: 'accepted', layer: 'cloud', evidence: { basis: 'cloud_receipt', raw: { receipt } } } : none('cloud_receipt_not_202_pending_for_this_command');
  }
  const owner = admission.owner;
  if (admission.layer === 'edge' && owner && outcomeText(owner.id) && owner.id === identity.expectation_id
      && outcomeText(owner.command_id) && owner.command_id === identity.command_id) {
    return { state: 'accepted', layer: 'edge', evidence: { basis: 'edge_owner_recorded', raw: { owner, reservation: admission.reservation || null } } };
  }
  return none('admission_shape_has_no_rule');
}

function projectOutcomeTransport(evidence) {
  const transport = evidence.transport;
  if (!transport || typeof transport !== 'object') return null;
  const identity = evidence.identity || {};
  const persisted = transport.persisted && typeof transport.persisted === 'object' ? transport.persisted : null;
  const raw = () => ({ owner: transport.owner || null, persisted, live: transport.live || null, queue_read: transport.queue_read || null,
    ...(Object.hasOwn(evidence, 'cancellation') ? { cancellation: evidence.cancellation } : {}) });
  const unclassified = (reason) => ({ state: null, unclassified: reason, raw: raw() });
  const classed = (state, basis, extra) => ({ state, evidence: { basis, owner: transport.owner || null, raw_phase: persisted ? persisted.phase || null : null, ...(extra || {}) } });
  if (!persisted) {
    // The durable read must be for the same command and device as the receipt.
    const read = transport.edge_owner_read;
    if (outcomeCloudReceipt(evidence) && read && read.found === false && read.command_id === identity.command_id && outcomeSame(read.device_eui, identity.device_eui)) {
      return classed('not_attempted', 'cloud_receipt_edge_owner_absent');
    }
    return unclassified('no_persisted_owner');
  }
  const owner = transport.owner;
  if (!owner || !outcomeText(owner.id) || owner.id !== identity.expectation_id) return unclassified('owner_identity_missing_or_mismatched');
  // The cancel path keeps the owner's phase and queue ID and records the cancellation in the
  // row's own columns, and a flush timeout or an already-running answer leaves no owner mark
  // at all. A persisted class therefore needs the row's cancel_reason, a known raw
  // reconciliation state, and the caller's explicit statement about a cancel result: null for
  // none, or the result itself. A cancelled owner, or one with a cancel result, gets no class.
  const row = transport.row;
  const observation = evidence.observation;
  const rawState = observation && Object.hasOwn(observation, 'raw_reconciliation_state') ? observation.raw_reconciliation_state : undefined;
  const knownState = typeof rawState === 'string' && (rawState === 'CANCELLED' || Object.hasOwn(OUTCOME_OBSERVATION_STATES, rawState));
  if (!row || typeof row !== 'object' || !Object.hasOwn(row, 'cancel_reason') || !knownState || !Object.hasOwn(evidence, 'cancellation')) {
    return unclassified('owner_row_or_cancellation_evidence_missing');
  }
  if (row.cancel_reason !== null && !outcomeText(row.cancel_reason)) return unclassified('cancel_reason_not_well_formed');
  const hasAttemptEvidence = Boolean(persisted.attempted_at || persisted.attempt_receipt);
  const queueId = outcomeText(persisted.queue_id);
  // A supplied cancel result is the caller's own raw result for this owner. Signed readings
  // only: a flush that timed out leaves the open's transport uncertain (H5), and a local
  // never-sent cancel is uncertain unless owner-bound provenance says otherwise (H2, see below).
  // Every other cancel result, and every cancelled row without a matching result, gets no class here.
  const cancel = evidence.cancellation;
  const cancelField = (key) => (cancel && typeof cancel === 'object' && Object.hasOwn(cancel, key) ? cancel[key] : undefined);
  const cancelIsForOwner = cancel !== null && typeof cancel === 'object' && cancelField('expectationId') === owner.id;
  if (cancelIsForOwner && cancelField('ok') === false && cancelField('error') === 'transport_uncertain' && cancelField('outcome') === 'uncertain'
      && cancelField('pending') === true && cancelField('queueScope') === 'flush_uncertain'
      && row.cancel_reason === null && rawState !== 'CANCELLED'
      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {
    return classed('uncertain', 'cancel_flush_result_uncertain', { cancel_outcome: 'uncertain' });
  }
  if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'
      && rawState === 'CANCELLED' && outcomeText(row.cancel_reason)
      && persisted.phase === 'enqueue_failed_before_acceptance' && Number.isFinite(outcomeInstant(persisted.cancelled_before_send_at))
      && !hasAttemptEvidence && !queueId) {
    // H2 provenance (CTO ruling, council round 1): cancel.js takes this local path with no queue read for a
    // genuine snapshot reservation and for a legacy INTENT owner alike (with or without intent_at), then
    // overwrites the phase with the same terminal stamp, and its reply carries no prior phase. The post-cancel
    // evidence cannot tell the histories apart, and nothing in this slice binds a never-enqueued reading to
    // the owner, so the transport stays uncertain and no never_enqueued proof is claimed, with or without the reply.
    return classed('uncertain', 'cancel_never_sent_stamp_provenance_unproven', { cancel_outcome: 'cancelled' });
  }
  // Ordinary cancel that succeeded (CTO ruling, H3 and S2): the open may already have been
  // fetched, and no signed live read says otherwise, so the transport stays uncertain whatever the
  // queue scope. The scope stays raw evidence; no cancellation proof is claimed.
  if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled'
      && ['target_only', 'not_queued', 'full_flush'].includes(cancelField('queueScope'))
      && outcomeText(row.cancel_reason) && ['CANCELLED', 'OBSERVED_RUNNING', 'OBSERVED_COMPLETE'].includes(rawState)
      && persisted.phase === 'ACCEPTED' && queueId && hasAttemptEvidence
      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS.some((key) => persisted[key] != null)) {
    return classed('uncertain', 'ordinary_cancel_result_hand_off_unproven', { queue_scope: cancelField('queueScope'), queue_id: queueId });
  }
  // A whole-queue flush answered handed_off, pending (the race with a fetch): transport uncertain.
  // The owner's own flush marks are raw evidence only; without this cancel result they prove nothing.
  if (cancelIsForOwner && cancelField('ok') === false && cancelField('error') === 'actuation_handed_off' && cancelField('outcome') === 'handed_off'
      && cancelField('pending') === true && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))
      && row.cancel_reason === null && rawState !== 'CANCELLED'
      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {
    // The scope is raw evidence: a not_queued hand-off (a no-queue-ID attempt that was read, or the retry
    // after a completed flush) proves no more than a full_flush one. No live read says the open was not sent.
    return classed('uncertain', 'handoff_cancel_result_uncertain', { cancel_outcome: 'handed_off', queue_scope: cancelField('queueScope') });
  }
  // A never-sent stamp on a cancelled row, with no cancel result for it, stays uncertain (H2). An
  // occurrence record (EXPIRED, command_expired, this command) is not read: the resume gate, the dispatch-time
  // expiry and the dispatcher's pre-acceptance failure share that tuple, and a hand-paired record is no
  // provenance. A positive reading needs evidence captured from the actual gate, which this slice does not drive.
  if (cancel === null && rawState === 'CANCELLED' && outcomeText(row.cancel_reason)
      && persisted.phase === 'enqueue_failed_before_acceptance' && Number.isFinite(outcomeInstant(persisted.cancelled_before_send_at))
      && !hasAttemptEvidence && !queueId) {
    return classed('uncertain', 'legacy_never_sent_marker_indistinguishable', { marker_phase: persisted.phase });
  }
  // A trusted pre-acceptance rejection keeps its own phase and reason. It has no transport class: it
  // is neither uncertain nor never attempted (H1).
  if (cancel === null && row.cancel_reason === null && rawState !== 'CANCELLED'
      && ['enqueue_rejected', 'enqueue_failed_before_acceptance'].includes(persisted.phase) && persisted.failure_code === persisted.phase
      && Number.isFinite(outcomeInstant(persisted.failed_at)) && hasAttemptEvidence && !queueId
      && persisted.cancelled_before_send_at == null && persisted.cancelled_unsent_at == null) {
    return { state: null, unclassified: 'trusted_rejection_keeps_its_own_phase', rejection: { phase: persisted.phase, failure_code: persisted.failure_code, failed_at: persisted.failed_at }, raw: raw() };
  }
  if (evidence.cancellation !== null || row.cancel_reason != null || rawState === 'CANCELLED') return unclassified('cancelled_owner_transport_unruled');
  if (OUTCOME_DISQUALIFYING_TRANSPORT_KEYS.some((key) => persisted[key] != null)) return unclassified('cancel_flush_or_failure_marker_present');
  if (persisted.phase === 'ACCEPTED' && queueId) {
    const read = transport.queue_read;
    if (read && read.readable === true && Array.isArray(read.items) && read.items.every((item) => typeof item === 'string')
        && outcomeSame(read.device_eui, identity.device_eui)
        && outcomeInstant(read.read_at) > outcomeInstant(persisted.accepted_at)
        && !read.items.includes(queueId)) {
      return classed('handed_off', 'stored_queue_id_absent_from_later_same_device_read', { queue_id: queueId, read_at: read.read_at });
    }
    return classed('queued', 'persisted_accepted_with_queue_id', { queue_id: queueId });
  }
  const live = transport.live;
  if (live && live.accepted === true && live.phase === 'ACCEPTED' && outcomeText(live.queue_id) && live.owner && live.owner.id === owner.id
      && ['ATTEMPTED', 'UNKNOWN'].includes(persisted.phase) && hasAttemptEvidence && !queueId) {
    return classed('queued', 'live_positive_receipt_for_owner', { queue_id: live.queue_id });
  }
  // An attempt that is not proved to have failed stays uncertain (H1): a durable ATTEMPTED or UNKNOWN
  // with attempt evidence, a phase-less owner that carries an attempt time or receipt, a legacy INTENT,
  // and an UNKNOWN that recovery relabelled. The original phase and attempt fields stay on the result.
  const unprovedAttempt = (['ATTEMPTED', 'UNKNOWN'].includes(persisted.phase) && hasAttemptEvidence)
    || (!persisted.phase && hasAttemptEvidence) || persisted.phase === 'INTENT'
    || (persisted.phase === 'UNKNOWN' && Boolean(outcomeText(persisted.recovered_at)));
  if (unprovedAttempt && !queueId && !persisted.accepted_at) {
    return classed('uncertain', 'durable_attempt_without_receipt', { attempted_at: persisted.attempted_at || null, attempt_receipt: persisted.attempt_receipt || null, original_phase: persisted.phase || null });
  }
  // A fresh reservation: the producer's own result says so, no producer returned a phase for
  // it, and the persisted owner has no phase, attempt or queue proof.
  const admission = evidence.admission;
  const reservation = admission && admission.reservation;
  const reservedOwner = admission && admission.owner;
  const reservationMatchesOwner = admission && admission.layer === 'edge' && admission.refusal == null
    && reservedOwner && reservedOwner.id === owner.id
    && outcomeText(identity.command_id) && reservedOwner.command_id === identity.command_id;
  // The reservation result itself must name this command and this owner: a genuine result for
  // another command, attached to this owner, is not evidence that this owner was reserved.
  const reservationExpectationId = reservation?.expectation?.expectation_id;
  const reservationIsForOwnerRow = Boolean(reservation && typeof reservation === 'object'
    && outcomeText(reservation.command_id) && reservation.command_id === identity.command_id
    && outcomeText(reservationExpectationId) && reservationExpectationId === owner.id);
  if (!live && reservation && reservationMatchesOwner && reservation.send === true && reservation.replayed === false
      && reservationIsForOwnerRow
      && !persisted.phase && !persisted.attempted_at && !persisted.attempt_receipt && !queueId) {
    return classed('not_attempted', 'owner_reserved_no_transport_phase_or_attempt');
  }
  return unclassified('transport_shape_has_no_rule');
}

function closeWriteCreditsOwner(evidence, closeAt) {
  const write = evidence.observation.close_write;
  const transport = evidence.transport;
  const identity = evidence.identity || {};
  const persisted = transport && transport.persisted;
  const owner = transport && transport.owner;
  if (!write || !outcomeSame(write.device_eui, identity.device_eui)
      || !owner || !outcomeText(owner.id) || owner.id !== identity.expectation_id
      || !persisted || persisted.phase !== 'ACCEPTED'
      || persisted.effect_snapshot?.effect_class !== 'CLOSE_ONLY') return false;
  const previous = write.previous_close_at;
  if (previous !== null && !(outcomeInstant(previous) < outcomeInstant(closeAt))) return false;
  const { result } = write;
  if (!result || result.observed !== true || !Array.isArray(result.quiesced) || result.quiesced.length !== 1) return false;
  const credit = result.quiesced[0];
  const saved = persisted.closed_observation;
  const report = credit && credit.observation;
  // Both the stored observation and the returned credit carry the runtime receipt that
  // trusted the CLOSED report; the two must be valid and the same receipt.
  const receiptOf = (value) => (value && typeof value === 'object' && Object.hasOwn(value, 'receipt') ? value.receipt : undefined);
  const validReceipt = (value) => Boolean(value && typeof value === 'object' && outcomeText(value.boot_id)
    && Number.isInteger(value.uptime_ms) && value.uptime_ms >= 0);
  const storedReceipt = receiptOf(saved);
  const returnedReceipt = receiptOf(report);
  if (!validReceipt(storedReceipt) || !validReceipt(returnedReceipt)) return false;
  if (storedReceipt.boot_id !== returnedReceipt.boot_id) return false;
  if (storedReceipt.uptime_ms !== returnedReceipt.uptime_ms) return false;
  return Boolean(credit && credit.expectation_id === owner.id && saved && report
    && saved.observed_state === 'CLOSED' && report.observed_state === 'CLOSED'
    && saved.observed_at === closeAt && report.observed_at === closeAt
    && outcomeText(saved.event_identity) && report.event_identity === saved.event_identity);
}

function projectOutcomeObservation(evidence) {
  const observation = evidence.observation;
  if (!observation || typeof observation !== 'object') return null;
  const rawState = Object.hasOwn(observation, 'raw_reconciliation_state') ? observation.raw_reconciliation_state : undefined;
  // Report times count only as the evidence object's own properties; an inherited value is
  // not evidence, and an absent one is the producer's null.
  const ownTime = (key) => (Object.hasOwn(observation, key) && observation[key] != null ? observation[key] : null);
  const openAt = ownTime('observed_open_at');
  const closeAt = ownTime('observed_close_at');
  const raw = { raw_reconciliation_state: rawState, observed_open_at: openAt, observed_close_at: closeAt };
  if (Object.hasOwn(observation, 'close_write')) raw.close_write = observation.close_write;
  const state = rawState === null ? 'unobserved'
    : typeof rawState === 'string' && Object.hasOwn(OUTCOME_OBSERVATION_STATES, rawState) ? OUTCOME_OBSERVATION_STATES[rawState] : null;
  if (!state) return { state: null, unclassified: rawState === 'CANCELLED' ? 'cancelled_row_observation_rule_unruled' : 'reconciliation_state_has_no_rule', ...raw };
  // Report times must be valid UTC instants, and each state needs exactly the times it
  // names: no OPEN time on a CLOSE owner, no CLOSED time on a running one.
  const open = openAt == null ? null : outcomeInstant(openAt);
  const close = closeAt == null ? null : outcomeInstant(closeAt);
  const needsOpen = ['observed_running', 'observed_complete', 'stale_open_observed'].includes(state);
  const needsClose = ['observed_complete', 'observed_closed'].includes(state);
  const wellFormed = (openAt == null || Number.isFinite(open)) && (closeAt == null || Number.isFinite(close))
    && (needsOpen ? open != null : openAt == null) && (needsClose ? close != null : closeAt == null)
    && !(needsOpen && needsClose && close < open);
  if (!wellFormed) return { state: null, unclassified: 'observed_state_times_not_well_formed', ...raw };
  // Beside a cancelled row only an attributed report counts (H4): the producer's own explicit-report
  // record must carry the same instant. Elapsed time never turns silence into a report.
  const cancelledRow = Boolean(evidence.transport && evidence.transport.row && Object.hasOwn(evidence.transport.row, 'cancel_reason') && evidence.transport.row.cancel_reason != null);
  if (cancelledRow && ['observed_running', 'observed_complete'].includes(state)) {
    const saved = evidence.transport.persisted && Object.hasOwn(evidence.transport.persisted, 'observation') ? evidence.transport.persisted.observation : null;
    const reportAt = state === 'observed_complete' ? closeAt : openAt;
    if (!saved || typeof saved !== 'object' || saved.source !== 'explicit_report' || saved.report_only !== false || saved.observed_at !== reportAt) {
      return { state: null, unclassified: 'cancelled_row_report_not_attributable', ...raw };
    }
  }
  if (rawState === 'OBSERVED_CLOSED' && !closeWriteCreditsOwner(evidence, closeAt)) {
    return { state: null, unclassified: 'close_attribution_unresolved', ...raw };
  }
  return { state, ...raw, measured_flow_liters: null };
}

function projectValveOutcome(evidence) {
  if (!evidence || typeof evidence !== 'object' || Array.isArray(evidence)) throw new TypeError('projectValveOutcome requires an evidence object');
  const result = { projection: 'eb7a-s1-proposed', identity: { ...(evidence.identity || {}) } };
  const admission = projectOutcomeAdmission(evidence);
  if (admission) result.admission = admission;
  const transport = projectOutcomeTransport(evidence);
  if (transport) result.transport = transport;
  const observation = projectOutcomeObservation(evidence);
  if (observation) result.observation = observation;
  // A supplied cancel result is raw evidence and is carried whatever the facts say.
  if (Object.hasOwn(evidence, 'cancellation') && evidence.cancellation != null) {
    result.cancellation = { raw: evidence.cancellation };
    // No never_enqueued proof is claimed from any cancel result: nothing in this slice binds one to the owner (H2).
    // An ordinary cancel result: no proof is claimed (explicit null) and the raw queue scope stays visible.
    if (transport && transport.evidence && transport.evidence.basis === 'ordinary_cancel_result_hand_off_unproven') {
      result.cancellation.proof = null;
      result.cancellation.queue_scope = transport.evidence.queue_scope;
    }
  }
  if (transport && transport.rejection) result.rejection = transport.rejection;
  const verdicts = {};
  if (transport && transport.state === 'uncertain') verdicts.safe_to_resend = false;
  if (transport && ['queued', 'handed_off', 'uncertain'].includes(transport.state)) verdicts.delivered = null;
  if (observation && ['stale_no_observation', 'stale_open_observed'].includes(observation.state)) verdicts.definitely_missed = false;
  // may_water (CTO ruling): true when an OPEN was handed off or the hand-off is uncertain and there is
  // no classified, attributed CLOSED (observed_complete or observed_closed); null when the evidence holds no OPEN. Silence
  // never gives false. Evidence about the OPEN and the verdict stay separate: the basis is on the result.
  if (transport) {
    const openEvidence = ['handed_off', 'uncertain'].includes(transport.state)
      || Boolean(observation && ['observed_running', 'stale_open_observed'].includes(observation.state));
    const attributedClosed = Boolean(observation && ['observed_complete', 'observed_closed'].includes(observation.state) && observation.observed_close_at != null);
    verdicts.may_water = openEvidence && !attributedClosed ? true : null;
  }
  if (Object.keys(verdicts).length) result.verdicts = verdicts;
  // Physical closure stays unknown while no CLOSED time exists on a classified observation.
  // The value for a credited CLOSED is not signed, and a time alone does not prove credit,
  // so the field is omitted then.
  if (observation && (observation.state || observation.unclassified === 'cancelled_row_observation_rule_unruled') && observation.observed_close_at == null) result.closure = { physically_closed: null };
  return result;
}
module.exports.projectValveOutcome = projectValveOutcome;
