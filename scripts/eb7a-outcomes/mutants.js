#!/usr/bin/env node
'use strict';
// EB7a slice 1 mutation gate. One change at a time, in memory, at the projector, the
// producer, the recorded evidence or the adapter. A control run with identical inputs
// must pass first; every mutant must then fail at least one fixture, control or
// absent-field assertion. Nothing is written to disk.
const fs = require('node:fs');
const path = require('node:path');
const H = require('./harness');
const run = require('./run');
const gate = require('./ci-gate');

const one = (source, from, to) => {
  const parts = source.split(from);
  if (parts.length !== 2) throw new Error(`mutation anchor must occur exactly once (${parts.length - 1}): ${from}`);
  return parts.join(to);
};
const edit = (from, to) => (source) => one(source, from, to);

// target 'projector' edits index.js; 'producer' edits a producer file and re-drives every driver.
const MUTANTS = [
  // Admission accepted / refused and layer
  { id: 'admission-cloud-implies-edge', target: 'projector', edit: edit("state: 'accepted', layer: 'cloud'", "state: 'accepted', layer: 'edge'") },
  { id: 'admission-edge-owner-fabricates-device', target: 'projector', edit: edit("state: 'accepted', layer: 'edge', evidence: { basis: 'edge_owner_recorded'", "state: 'accepted', layer: 'device', evidence: { basis: 'edge_owner_recorded'") },
  // Transport classes
  { id: 'transport-reservation-as-queued', target: 'projector', edit: edit("classed('not_attempted', 'owner_reserved_no_transport_phase_or_attempt')", "classed('queued', 'owner_reserved_no_transport_phase_or_attempt')") },
  { id: 'transport-reservation-as-uncertain', target: 'projector', edit: edit("classed('not_attempted', 'owner_reserved_no_transport_phase_or_attempt')", "classed('uncertain', 'owner_reserved_no_transport_phase_or_attempt')") },
  { id: 'transport-reservation-owner-unbound', target: 'projector', edit: edit(" && reservationMatchesOwner &&", " &&") },
  { id: 'transport-attempt-as-not-attempted', target: 'projector', edit: edit("classed('uncertain', 'durable_attempt_without_receipt'", "classed('not_attempted', 'durable_attempt_without_receipt'") },
  { id: 'transport-cloud-receipt-as-queued', target: 'projector', edit: edit("classed('not_attempted', 'cloud_receipt_edge_owner_absent')", "classed('queued', 'cloud_receipt_edge_owner_absent')") },
  { id: 'transport-live-receipt-stripped', target: 'projector', edit: edit("if (live && live.accepted === true &&", "if (live && live.accepted === 'never' &&") },
  { id: 'transport-accepted-as-handed-off', target: 'projector', edit: edit("return classed('queued', 'persisted_accepted_with_queue_id'", "return classed('handed_off', 'persisted_accepted_with_queue_id'") },
  { id: 'transport-absence-as-queued', target: 'projector', edit: edit("return classed('handed_off', 'stored_queue_id_absent_from_later_same_device_read'", "return classed('queued', 'stored_queue_id_absent_from_later_same_device_read'") },
  { id: 'transport-absence-as-uncertain', target: 'projector', edit: edit("return classed('handed_off', 'stored_queue_id_absent_from_later_same_device_read'", "return classed('uncertain', 'stored_queue_id_absent_from_later_same_device_read'") },
  { id: 'transport-absence-ignores-queued-item', target: 'projector', edit: edit("\n        && !read.items.includes(queueId)) {", ") {") },
  { id: 'transport-absence-ignores-device', target: 'projector', edit: edit("        && outcomeSame(read.device_eui, identity.device_eui)\n", "") },
  { id: 'transport-absence-ignores-read-order', target: 'projector', edit: edit("        && outcomeInstant(read.read_at) > outcomeInstant(persisted.accepted_at)\n", "") },
  { id: 'transport-absence-accepts-attempt-without-id', target: 'projector', edit: edit("if (persisted.phase === 'ACCEPTED' && queueId) {", "if (['ACCEPTED', 'UNKNOWN'].includes(persisted.phase) && (queueId || hasAttemptEvidence)) {\n    if (!queueId) return classed('handed_off', 'mutant_absence_without_id');") },
  { id: 'transport-absence-accepts-object-items', target: 'projector', edit: edit(" && read.items.every((item) => typeof item === 'string')", "") },
  // Observation
  { id: 'observation-pending-as-running', target: 'projector', edit: edit("PENDING_OBSERVATION: 'unobserved'", "PENDING_OBSERVATION: 'observed_running'") },
  { id: 'observation-running-as-unobserved', target: 'projector', edit: edit("OBSERVED_RUNNING: 'observed_running'", "OBSERVED_RUNNING: 'unobserved'") },
  { id: 'observation-complete-as-closed', target: 'projector', edit: edit("OBSERVED_COMPLETE: 'observed_complete'", "OBSERVED_COMPLETE: 'observed_closed'") },
  { id: 'observation-closed-as-complete', target: 'projector', edit: edit("OBSERVED_CLOSED: 'observed_closed'", "OBSERVED_CLOSED: 'observed_complete'") },
  { id: 'observation-close-only-fabricates-open', target: 'projector', edit: edit("const openAt = ownTime('observed_open_at');", "const openAt = ownTime('observed_open_at') == null ? ownTime('observed_close_at') : ownTime('observed_open_at');") },
  { id: 'observation-stale-pending-as-open', target: 'projector', edit: edit("STALE_NO_OBSERVATION: 'stale_no_observation'", "STALE_NO_OBSERVATION: 'stale_open_observed'") },
  { id: 'observation-stale-open-as-pending', target: 'projector', edit: edit("STALE_OPEN_OBSERVED: 'stale_open_observed'", "STALE_OPEN_OBSERVED: 'stale_no_observation'") },
  { id: 'observation-running-without-report-time', target: 'projector', edit: edit("(needsOpen ? open != null : openAt == null)", "true") },
  { id: 'observation-closed-without-report-time', target: 'projector', edit: edit("(needsClose ? close != null : closeAt == null)", "true") },
  { id: 'observation-close-without-attribution', target: 'projector', edit: edit("rawState === 'OBSERVED_CLOSED' && !closeWriteCreditsOwner(evidence, closeAt)", "false") },
  { id: 'observation-normalizes-impossible-date', target: 'projector', edit: edit(" && new Date(instant).toISOString().slice(0, 19) === value.slice(0, 19)", "") },
  { id: 'observation-uses-inherited-state', target: 'projector', edit: edit("typeof rawState === 'string' && Object.hasOwn(OUTCOME_OBSERVATION_STATES, rawState) ? OUTCOME_OBSERVATION_STATES[rawState]", "typeof rawState === 'string' ? OUTCOME_OBSERVATION_STATES[rawState]") },
  { id: 'observation-fills-missing-state', target: 'projector', edit: edit("const state = rawState === null ?", "const state = rawState == null ?") },
  // Evidence rules added after review
  { id: 'row-and-cancellation-evidence-not-required', target: 'projector', edit: edit("if (!row || typeof row !== 'object' || !Object.hasOwn(row, 'cancel_reason') || !knownState || !Object.hasOwn(evidence, 'cancellation')) {", "if (false) {") },
  { id: 'row-accepts-undefined-cancel-reason', target: 'projector', edit: edit("row.cancel_reason !== null && !outcomeText(row.cancel_reason)", "row.cancel_reason != null && !outcomeText(row.cancel_reason)") },
  { id: 'cancellation-replaces-omission-with-null', target: 'projector', edit: edit("...(Object.hasOwn(evidence, 'cancellation') ? { cancellation: evidence.cancellation } : {})", "cancellation: evidence.cancellation ?? null") },
  { id: 'cloud-receipt-status-unchecked', target: 'projector', edit: edit("receipt.status !== 202 || receipt.status_text !== 'PENDING'", "false") },
  { id: 'cloud-receipt-command-unbound', target: 'projector', edit: edit(" && receipt.command_id === identity.command_id ? receipt : null", " ? receipt : null") },
  { id: 'cloud-read-command-unbound', target: 'projector', edit: edit("read.command_id === identity.command_id && ", "") },
  { id: 'cloud-read-device-unbound', target: 'projector', edit: edit(" && outcomeSame(read.device_eui, identity.device_eui)) {\n      return classed('not_attempted'", ") {\n      return classed('not_attempted'") },
  { id: 'cloud-read-found-unchecked', target: 'projector', edit: edit("read && read.found === false &&", "read &&") },
  { id: 'device-match-accepts-two-missing', target: 'projector', edit: edit("return Boolean(x && y && x.toUpperCase() === y.toUpperCase()); };", "return x === y || Boolean(x && y && x.toUpperCase() === y.toUpperCase()); };") },
  { id: 'edge-admission-owner-unbound', target: 'projector', edit: edit(" && owner.id === identity.expectation_id\n      && outcomeText(owner.command_id) && owner.command_id === identity.command_id)", ")") },
  { id: 'refusal-producer-unchecked', target: 'projector', edit: edit(" || !sources.includes(refusal.producer)", "") },
  { id: 'refusal-layer-unchecked', target: 'projector', edit: edit("admission.layer !== 'edge' || !sources", "!sources") },
  { id: 'refusal-held-reason-added', target: 'projector', edit: edit("version_conflict: ['osi-irrigation-policy'],", "version_conflict: ['osi-irrigation-policy'], capability_unavailable: ['live-authorize'],") },
  { id: 'refusal-inherited-name-accepted', target: 'projector', edit: edit("Object.hasOwn(OUTCOME_REFUSAL_SOURCES, reason)", "reason in OUTCOME_REFUSAL_SOURCES") },
  { id: 'owner-identity-unbound', target: 'projector', edit: edit(" || owner.id !== identity.expectation_id) return unclassified('owner_identity_missing_or_mismatched')", ") return unclassified('owner_identity_missing_or_mismatched')") },
  { id: 'row-accepts-inherited-cancel-reason', target: 'projector', edit: edit(" || !Object.hasOwn(row, 'cancel_reason')", "") },
  { id: 'raw-state-unknown-accepted', target: 'projector', edit: edit(" || !knownState", "") },
  { id: 'cancellation-statement-not-required', target: 'projector', edit: (source) => edit("evidence.cancellation !== null || row.cancel_reason", "evidence.cancellation != null || row.cancel_reason")(edit(" || !Object.hasOwn(evidence, 'cancellation')) {", ") {")(source)) },
  { id: 'cancelled-owner-gets-class', target: 'projector', edit: edit("if (evidence.cancellation !== null || row.cancel_reason != null || rawState === 'CANCELLED')", "if (false)") },
  { id: 'cancel-result-not-carried', target: 'projector', edit: edit("if (Object.hasOwn(evidence, 'cancellation') && evidence.cancellation != null) {", "if (false) {") },
  { id: 'reservation-fresh-result-not-required', target: 'projector', edit: edit("if (!live && reservation && reservationMatchesOwner && reservation.send === true && reservation.replayed === false", "if (!live && reservationMatchesOwner") },
  { id: 'reservation-allows-returned-phase', target: 'projector', edit: edit("if (!live && reservation", "if (reservation") },
  { id: 'reservation-replay-accepted', target: 'projector', edit: edit(" && reservation.replayed === false", "") },
  { id: 'unreadable-read-accepted', target: 'projector', edit: edit("read && read.readable === true && Array.isArray(read.items)", "read && Array.isArray(read.items)") },
  { id: 'observation-stale-open-needs-no-open-time', target: 'projector', edit: edit("['observed_running', 'observed_complete', 'stale_open_observed'].includes(state)", "['observed_running', 'observed_complete'].includes(state)") },
  { id: 'observation-time-not-utc-checked', target: 'projector', edit: edit("if (typeof value !== 'string' || !/^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?Z$/.test(value)) return NaN;", "if (typeof value !== 'string') return NaN;") },
  { id: 'observation-close-before-open-accepted', target: 'projector', edit: edit("\n    && !(needsOpen && needsClose && close < open)", "") },
  { id: 'observation-times-not-exact', target: 'projector', edit: edit("(needsOpen ? open != null : openAt == null) && (needsClose ? close != null : closeAt == null)", "(!needsOpen || open != null) && (!needsClose || close != null)") },
  { id: 'closure-claimed-for-unclassified', target: 'projector', edit: edit("if (observation && (observation.state || observation.unclassified === 'cancelled_row_observation_rule_unruled') && observation.observed_close_at == null)", "if (observation && observation.observed_close_at == null)") },
  // Checkpoint 3 blockers: T1 reservation result bound to the owner row and command
  { id: 'reservation-result-command-unbound', target: 'projector', edit: edit("outcomeText(reservation.command_id) && reservation.command_id === identity.command_id", "true") },
  { id: 'reservation-result-expectation-unbound', target: 'projector', edit: edit("outcomeText(reservationExpectationId) && reservationExpectationId === owner.id", "true") },
  { id: 'reservation-result-binding-not-required', target: 'projector', edit: edit("\n      && reservationIsForOwnerRow", "") },
  // O2: runtime receipts on the stored CLOSE observation and the returned credit
  { id: 'close-receipt-validity-not-required', target: 'projector', edit: (source) => edit("storedReceipt.uptime_ms !== returnedReceipt.uptime_ms", "storedReceipt?.uptime_ms !== returnedReceipt?.uptime_ms")(edit("storedReceipt.boot_id !== returnedReceipt.boot_id", "storedReceipt?.boot_id !== returnedReceipt?.boot_id")(edit("  if (!validReceipt(storedReceipt) || !validReceipt(returnedReceipt)) return false;\n", "")(source))) },
  { id: 'close-receipt-boot-id-not-matched', target: 'projector', edit: edit("  if (storedReceipt.boot_id !== returnedReceipt.boot_id) return false;\n", "") },
  { id: 'close-receipt-uptime-not-matched', target: 'projector', edit: edit("  if (storedReceipt.uptime_ms !== returnedReceipt.uptime_ms) return false;\n", "") },
  { id: 'close-receipt-inherited-accepted', target: 'projector', edit: edit("Object.hasOwn(value, 'receipt') ? value.receipt : undefined", "value.receipt") },
  { id: 'close-receipt-only-returned-checked', target: 'projector', edit: edit(
    '  if (!validReceipt(storedReceipt) || !validReceipt(returnedReceipt)) return false;\n' +
    '  if (storedReceipt.boot_id !== returnedReceipt.boot_id) return false;\n' +
    '  if (storedReceipt.uptime_ms !== returnedReceipt.uptime_ms) return false;\n',
    '  if (!validReceipt(returnedReceipt)) return false;\n') },
  // Own properties only
  { id: 'cancellation-statement-inherited-accepted', target: 'projector', edit: edit("!knownState || !Object.hasOwn(evidence, 'cancellation')", "!knownState || evidence.cancellation === undefined") },
  { id: 'cancel-result-inherited-carried', target: 'projector', edit: edit("if (Object.hasOwn(evidence, 'cancellation') && evidence.cancellation != null)", "if (evidence.cancellation != null)") },
  { id: 'observation-open-time-inherited-accepted', target: 'projector', edit: edit("const openAt = ownTime('observed_open_at');", "const openAt = observation.observed_open_at == null ? null : observation.observed_open_at;") },
  { id: 'observation-close-time-inherited-accepted', target: 'projector', edit: edit("const closeAt = ownTime('observed_close_at');", "const closeAt = observation.observed_close_at == null ? null : observation.observed_close_at;") },
  // Candidate rules: H5 flush timeout and H2 operator cancel before send
  { id: 'h5-owner-binding-unchecked', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === false && cancelField('error') === 'transport_uncertain'", "if (cancelField('ok') === false && cancelField('error') === 'transport_uncertain'") },
  { id: 'h5-error-unchecked', target: 'projector', edit: edit(" && cancelField('error') === 'transport_uncertain'", "") },
  { id: 'h5-outcome-unchecked', target: 'projector', edit: edit(" && cancelField('outcome') === 'uncertain'\n      && cancelField('pending')", "\n      && cancelField('pending')") },
  { id: 'h5-pending-unchecked', target: 'projector', edit: edit("cancelField('outcome') === 'uncertain'\n      && cancelField('pending') === true", "cancelField('outcome') === 'uncertain'") },
  { id: 'h5-queue-scope-unchecked', target: 'projector', edit: edit(" && cancelField('queueScope') === 'flush_uncertain'", "") },
  { id: 'h5-ok-unchecked', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === false && cancelField('error') === 'transport_uncertain'", "if (cancelIsForOwner && cancelField('error') === 'transport_uncertain'") },
  { id: 'h5-cancelled-row-accepted', target: 'projector', edit: edit("'flush_uncertain'\n      && row.cancel_reason === null && rawState !== 'CANCELLED'", "'flush_uncertain'") },
  { id: 'h5-attempt-evidence-unchecked', target: 'projector', edit: edit("\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    return classed('uncertain', 'cancel_flush", ") {\n    return classed('uncertain', 'cancel_flush") },
  { id: 'h2-live-result-not-required', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'", "if (true") },
  { id: 'h2-owner-binding-unchecked', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'", "if (cancelField('ok') === true && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'") },
  { id: 'h2-ok-unchecked', target: 'projector', edit: edit("cancelField('ok') === true && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'", "cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'") },
  { id: 'h2-outcome-unchecked', target: 'projector', edit: edit(" && cancelField('outcome') === 'cancelled' && cancelField('queueScope') === 'not_queued'", " && cancelField('queueScope') === 'not_queued'") },
  { id: 'h2-scope-unchecked', target: 'projector', edit: edit(" && cancelField('queueScope') === 'not_queued'", "") },
  { id: 'h2-cancelled-state-unchecked', target: 'projector', edit: edit("\n      && rawState === 'CANCELLED' && outcomeText(row.cancel_reason)", "\n      && outcomeText(row.cancel_reason)") },
  { id: 'h2-cancel-reason-unchecked', target: 'projector', edit: edit("      && rawState === 'CANCELLED' && outcomeText(row.cancel_reason)", "      && rawState === 'CANCELLED'") },
  { id: 'h2-phase-unchecked', target: 'projector', edit: edit("persisted.phase === 'enqueue_failed_before_acceptance' && Number.isFinite(outcomeInstant(persisted.cancelled_before_send_at))\n      && !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling", "Number.isFinite(outcomeInstant(persisted.cancelled_before_send_at))\n      && !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling") },
  { id: 'h2-stamp-time-unchecked', target: 'projector', edit: edit(" && Number.isFinite(outcomeInstant(persisted.cancelled_before_send_at))\n      && !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling", "\n      && !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling") },
  { id: 'h2-attempt-and-queue-unchecked', target: 'projector', edit: edit("\n      && !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling", ") {\n    // H2 provenance (CTO ruling") },
  { id: 'h2-queue-id-unchecked', target: 'projector', edit: edit("&& !hasAttemptEvidence && !queueId) {\n    // H2 provenance (CTO ruling", "&& !hasAttemptEvidence) {\n    // H2 provenance (CTO ruling") },
  { id: 'refusal-reason-inherited-accepted', target: 'projector', edit: edit("Object.hasOwn(refusal, 'reason') ? outcomeText(refusal.reason) : null", "outcomeText(refusal.reason)") },
  { id: 'refusal-producer-inherited-accepted', target: 'projector', edit: edit("!Object.hasOwn(refusal, 'producer') || ", "") },
  // Rulings of 3 December: H1 unproved attempts and rejection
  { id: 'h1-phaseless-attempt-unclassified', target: 'projector', edit: edit("\n    || (!persisted.phase && hasAttemptEvidence)", "") },
  { id: 'h1-intent-unclassified', target: 'projector', edit: edit(" || persisted.phase === 'INTENT'", "") },
  { id: 'h1-recovered-unknown-unclassified', target: 'projector', edit: edit("\n    || (persisted.phase === 'UNKNOWN' && Boolean(outcomeText(persisted.recovered_at)));", ";") },
  { id: 'h1-unknown-label-alone-classified', target: 'projector', edit: edit("(['ATTEMPTED', 'UNKNOWN'].includes(persisted.phase) && hasAttemptEvidence)", "(['ATTEMPTED', 'UNKNOWN'].includes(persisted.phase))") },
  { id: 'h1-attempt-with-queue-id-classified', target: 'projector', edit: edit("if (unprovedAttempt && !queueId && !persisted.accepted_at) {", "if (unprovedAttempt && !persisted.accepted_at) {") },
  { id: 'h1-attempt-with-accepted-time-classified', target: 'projector', edit: edit("if (unprovedAttempt && !queueId && !persisted.accepted_at) {", "if (unprovedAttempt && !queueId) {") },
  { id: 'h1-rejection-fact-dropped', target: 'projector', edit: edit("if (transport && transport.rejection) result.rejection = transport.rejection;", "") },
  { id: 'h1-rejection-as-uncertain', target: 'projector', edit: edit("return { state: null, unclassified: 'trusted_rejection_keeps_its_own_phase', rejection:", "return { state: 'uncertain', unclassified: 'trusted_rejection_keeps_its_own_phase', rejection:") },
  { id: 'h1-rejection-code-unchecked', target: 'projector', edit: edit(" && persisted.failure_code === persisted.phase", "") },
  { id: 'h1-rejection-time-unchecked', target: 'projector', edit: edit("\n      && Number.isFinite(outcomeInstant(persisted.failed_at)) && hasAttemptEvidence && !queueId", "\n      && hasAttemptEvidence && !queueId") },
  { id: 'h1-rejection-queue-id-unchecked', target: 'projector', edit: edit("&& hasAttemptEvidence && !queueId\n      && persisted.cancelled_before_send_at == null", "&& hasAttemptEvidence\n      && persisted.cancelled_before_send_at == null") },
  { id: 'h1-rejection-cancel-stamp-unchecked', target: 'projector', edit: edit("\n      && persisted.cancelled_before_send_at == null && persisted.cancelled_unsent_at == null) {", ") {") },
  // H2: gate expiry versus ambiguous legacy marker
  { id: 'h2-legacy-marker-as-not-attempted', target: 'projector', edit: edit("return classed('uncertain', 'legacy_never_sent_marker_indistinguishable'", "return classed('not_attempted', 'legacy_never_sent_marker_indistinguishable'") },
  { id: 'h2-legacy-marker-ignores-cancel-result', target: 'projector', edit: edit("if (cancel === null && rawState === 'CANCELLED' && outcomeText(row.cancel_reason)\n      && persisted.phase === 'enqueue_failed_before_acceptance'", "if (rawState === 'CANCELLED' && outcomeText(row.cancel_reason)\n      && persisted.phase === 'enqueue_failed_before_acceptance'") },
  // Ordinary cancel: uncertain transport, null proof, raw scope kept
  { id: 'ordinary-cancel-owner-unbound', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled'\n      && ['target_only'", "if (cancelField('ok') === true && cancelField('outcome') === 'cancelled'\n      && ['target_only'") },
  { id: 'ordinary-cancel-ok-unchecked', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled'\n      && ['target_only'", "if (cancelIsForOwner && cancelField('outcome') === 'cancelled'\n      && ['target_only'") },
  { id: 'ordinary-cancel-outcome-unchecked', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === true && cancelField('outcome') === 'cancelled'\n      && ['target_only'", "if (cancelIsForOwner && cancelField('ok') === true\n      && ['target_only'") },
  { id: 'ordinary-cancel-any-scope', target: 'projector', edit: edit("['target_only', 'not_queued', 'full_flush'].includes(cancelField('queueScope'))", "true") },
  { id: 'ordinary-cancel-target-only-scope-only', target: 'projector', edit: edit("['target_only', 'not_queued', 'full_flush'].includes(cancelField('queueScope'))", "['target_only'].includes(cancelField('queueScope'))") },
  { id: 'ordinary-cancel-reason-unchecked', target: 'projector', edit: edit("      && outcomeText(row.cancel_reason) && ['CANCELLED', 'OBSERVED_RUNNING', 'OBSERVED_COMPLETE'].includes(rawState)", "      && ['CANCELLED', 'OBSERVED_RUNNING', 'OBSERVED_COMPLETE'].includes(rawState)") },
  { id: 'ordinary-cancel-state-unchecked', target: 'projector', edit: edit("['CANCELLED', 'OBSERVED_RUNNING', 'OBSERVED_COMPLETE'].includes(rawState)", "true") },
  { id: 'ordinary-cancel-phase-unchecked', target: 'projector', edit: edit("      && persisted.phase === 'ACCEPTED' && queueId && hasAttemptEvidence\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS", "      && queueId && hasAttemptEvidence\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS") },
  { id: 'ordinary-cancel-queue-id-unchecked', target: 'projector', edit: edit("persisted.phase === 'ACCEPTED' && queueId && hasAttemptEvidence\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS", "persisted.phase === 'ACCEPTED' && hasAttemptEvidence\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS") },
  { id: 'ordinary-cancel-attempt-evidence-unchecked', target: 'projector', edit: edit("queueId && hasAttemptEvidence\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS", "queueId\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS") },
  { id: 'ordinary-cancel-marks-unchecked', target: 'projector', edit: edit("\n      && !OUTCOME_DISQUALIFYING_TRANSPORT_KEYS.some((key) => persisted[key] != null)) {\n    return classed('uncertain', 'ordinary_cancel", ") {\n    return classed('uncertain', 'ordinary_cancel") },
  { id: 'ordinary-cancel-as-handed-off', target: 'projector', edit: edit("return classed('uncertain', 'ordinary_cancel_result_hand_off_unproven'", "return classed('handed_off', 'ordinary_cancel_result_hand_off_unproven'") },
  { id: 'ordinary-cancel-claims-queue-only-proof', target: 'projector', edit: edit("      result.cancellation.proof = null;\n", "      result.cancellation.proof = 'queue_only';\n") },
  { id: 'ordinary-cancel-proof-omitted', target: 'projector', edit: edit("      result.cancellation.proof = null;\n", "") },
  { id: 'ordinary-cancel-scope-not-kept', target: 'projector', edit: edit("      result.cancellation.queue_scope = transport.evidence.queue_scope;\n", "") },
  // Handoff race: the owner's marks are raw evidence only
  { id: 'handoff-race-owner-unbound', target: 'projector', edit: edit("if (cancelIsForOwner && cancelField('ok') === false && cancelField('error') === 'actuation_handed_off'", "if (cancelField('ok') === false && cancelField('error') === 'actuation_handed_off'") },
  { id: 'handoff-race-error-unchecked', target: 'projector', edit: edit("cancelField('ok') === false && cancelField('error') === 'actuation_handed_off' && cancelField('outcome') === 'handed_off'", "cancelField('ok') === false && cancelField('outcome') === 'handed_off'") },
  { id: 'handoff-race-outcome-unchecked', target: 'projector', edit: edit(" && cancelField('outcome') === 'handed_off'\n      && cancelField('pending') === true && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))", "\n      && cancelField('pending') === true && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))") },
  { id: 'handoff-race-pending-unchecked', target: 'projector', edit: edit("\n      && cancelField('pending') === true && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence", "\n      && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence") },
  { id: 'handoff-race-scope-unchecked', target: 'projector', edit: edit(" && ['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence", "\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence") },
  { id: 'handoff-race-cancelled-row-accepted', target: 'projector', edit: edit("\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence", "\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED'].includes(persisted.phase) && hasAttemptEvidence) {\n    // The scope is raw evidence") },
  { id: 'handoff-race-attempt-evidence-unchecked', target: 'projector', edit: edit(" && hasAttemptEvidence) {\n    // The scope is raw evidence", ") {\n    // The scope is raw evidence") },
  { id: 'handoff-race-as-handed-off', target: 'projector', edit: edit("return classed('uncertain', 'handoff_cancel_result_uncertain'", "return classed('handed_off', 'handoff_cancel_result_uncertain'") },
  // H4: only attributed reports count beside a cancelled row
  { id: 'h4-attribution-not-required', target: 'projector', edit: edit("if (cancelledRow && ['observed_running', 'observed_complete'].includes(state)) {", "if (false) {") },
  { id: 'h4-report-source-unchecked', target: 'projector', edit: edit(" || saved.source !== 'explicit_report'", "") },
  { id: 'h4-report-only-unchecked', target: 'projector', edit: edit(" || saved.report_only !== false", "") },
  { id: 'h4-report-instant-unchecked', target: 'projector', edit: edit(" || saved.observed_at !== reportAt", "") },
  { id: 'h4-report-record-inherited-accepted', target: 'projector', edit: edit("Object.hasOwn(evidence.transport.persisted, 'observation') ? evidence.transport.persisted.observation : null", "evidence.transport.persisted.observation") },
  // may_water: true only on a handed-off or uncertain OPEN; never false
  { id: 'may-water-false-by-silence', target: 'projector', edit: edit("verdicts.may_water = openEvidence && !attributedClosed ? true : null;", "verdicts.may_water = openEvidence && !attributedClosed ? true : false;") },
  { id: 'may-water-true-after-close', target: 'projector', edit: edit("const attributedClosed = Boolean(observation && ['observed_complete', 'observed_closed'].includes(observation.state) && observation.observed_close_at != null);", "const attributedClosed = false;") },
  { id: 'may-water-true-for-queued', target: 'projector', edit: edit("const openEvidence = ['handed_off', 'uncertain'].includes(transport.state)", "const openEvidence = ['queued', 'handed_off', 'uncertain'].includes(transport.state)") },
  { id: 'may-water-ignores-observed-open', target: 'projector', edit: edit("\n      || Boolean(observation && ['observed_running', 'stale_open_observed'].includes(observation.state));", ";") },
  { id: 'may-water-never-null', target: 'projector', edit: edit("verdicts.may_water = openEvidence && !attributedClosed ? true : null;", "verdicts.may_water = true;") },
  { id: 'closure-unknown-dropped-for-cancelled-row', target: 'projector', edit: edit(" || observation.unclassified === 'cancelled_row_observation_rule_unruled'", "") },
  // Refusal pairs
  { id: 'refusal-pair-dispatch-unsupported-action', target: 'projector', edit: edit("unsupported_action: ['live-transport'],", "unsupported_action: ['live-transport', 'dispatch'],") },
  { id: 'refusal-pair-live-transport-unsupported-command', target: 'projector', edit: edit("unsupported_command: ['dispatch']", "unsupported_command: ['dispatch', 'live-transport']") },
  { id: 'refusal-pair-unsupported-command-missing', target: 'projector', edit: edit("  unsupported_command: ['dispatch'], ", "  ") },
  { id: 'refusal-pair-write-path-duration-missing', target: 'projector', edit: edit("  missing_or_invalid_expectation_duration: ['live-authorize'], ", "  ") },
  { id: 'refusal-pair-write-path-duration-wrong-producer', target: 'projector', edit: edit("missing_or_invalid_expectation_duration: ['live-authorize']", "missing_or_invalid_expectation_duration: ['live-authorize', 'dispatch']") },
  { id: 'refusal-pair-api-invalid-duration-missing', target: 'projector', edit: edit("invalid_duration: ['dispatch', 'plan', 'api']", "invalid_duration: ['dispatch', 'plan']") },
  { id: 'refusal-pair-live-authorize-invalid-duration', target: 'projector', edit: edit("invalid_duration: ['dispatch', 'plan', 'api']", "invalid_duration: ['dispatch', 'plan', 'api', 'live-authorize']") },
  // Derived verdicts
  { id: 'verdict-safe-to-resend-true', target: 'projector', edit: edit("verdicts.safe_to_resend = false", "verdicts.safe_to_resend = true") },
  { id: 'verdict-delivered-true', target: 'projector', edit: edit("verdicts.delivered = null", "verdicts.delivered = true") },
  { id: 'verdict-definitely-missed-true', target: 'projector', edit: edit("verdicts.definitely_missed = false", "verdicts.definitely_missed = true") },
  { id: 'verdict-closure-true', target: 'projector', edit: edit("result.closure = { physically_closed: null }", "result.closure = { physically_closed: true }") },
  { id: 'verdict-closure-for-credited-close', target: 'projector', edit: edit("if (observation && (observation.state || observation.unclassified === 'cancelled_row_observation_rule_unruled') && observation.observed_close_at == null) result.closure", "if (observation && observation.state) result.closure") },
  // Producer boundary
  { id: 'producer-stale-ages-out-at-equality', target: 'producer', file: 'workers.js', edit: edit("nowMs <= deadline + RECONCILIATION_GRACE_SEC * 1000", "nowMs < deadline + RECONCILIATION_GRACE_SEC * 1000") },
  { id: 'producer-missing-deadline-ages-out', target: 'producer', file: 'workers.js', edit: edit("if (!Number.isFinite(deadline) || nowMs <= deadline", "if (nowMs <= deadline") },
  // Recorded evidence
  { id: 'evidence-live-receipt-stripped', target: 'evidence', mutate: (id, step) => { if (!step.evidence) return step.evidence; if (!step.evidence.transport || !step.evidence.transport.live) return step.evidence; const t = { ...step.evidence.transport }; delete t.live; return { ...step.evidence, transport: t }; } },
  { id: 'evidence-queue-read-dropped', target: 'evidence', mutate: (id, step) => { if (!step.evidence) return step.evidence; if (!step.evidence.transport || !step.evidence.transport.queue_read) return step.evidence; const t = { ...step.evidence.transport }; delete t.queue_read; return { ...step.evidence, transport: t }; } },
  { id: 'evidence-attempt-timestamp-erased', target: 'evidence', mutate: (id, step) => { if (!step.evidence) return step.evidence; const t = step.evidence.transport; if (!t || !t.persisted || !t.persisted.attempted_at) return step.evidence; const { attempted_at, attempt_receipt, ...rest } = t.persisted; return { ...step.evidence, transport: { ...t, persisted: rest } }; } },
  // Council round 1 (B1, N3): H2 provenance. Nothing in the slice binds a never-enqueued reading to the owner.
  { id: 'h2-stamp-claims-not-attempted', target: 'projector', edit: edit("classed('uncertain', 'cancel_never_sent_stamp_provenance_unproven'", "classed('not_attempted', 'cancel_never_sent_stamp_provenance_unproven'") },
  { id: 'h2-absent-intent-at-grants-not-attempted', target: 'projector', edit: edit("return classed('uncertain', 'cancel_never_sent_stamp_provenance_unproven', { cancel_outcome: 'cancelled' });", "return classed(persisted.intent_at == null ? 'not_attempted' : 'uncertain', 'cancel_never_sent_stamp_provenance_unproven', { cancel_outcome: 'cancelled' });") },
  { id: 'h2-snapshot-presence-grants-not-attempted', target: 'projector', edit: edit("return classed('uncertain', 'cancel_never_sent_stamp_provenance_unproven', { cancel_outcome: 'cancelled' });", "return classed(persisted.effect_snapshot ? 'not_attempted' : 'uncertain', 'cancel_never_sent_stamp_provenance_unproven', { cancel_outcome: 'cancelled' });") },
  { id: 'h2-stamp-reply-proof-carried', target: 'projector', edit: edit("    // No never_enqueued proof is claimed from any cancel result: nothing in this slice binds one to the owner (H2).\n", "    if (transport && transport.evidence && transport.evidence.basis === 'cancel_never_sent_stamp_provenance_unproven') result.cancellation.proof = 'never_enqueued';\n") },
  { id: 'h2-paired-occurrence-grants-gate-expiry', target: 'projector', edit: edit("return classed('uncertain', 'legacy_never_sent_marker_indistinguishable', { marker_phase: persisted.phase });", "return classed(evidence.occurrence && evidence.occurrence.state === 'EXPIRED' && evidence.occurrence.decision_reason === 'command_expired' && evidence.occurrence.command_id === identity.command_id ? 'not_attempted' : 'uncertain', 'legacy_never_sent_marker_indistinguishable', { marker_phase: persisted.phase });") },
  // Fable review repair, item 1 (B1): only a classified, attributed CLOSED removes may_water.
  { id: 'may-water-removed-by-any-raw-close-time', target: 'projector', edit: edit("Boolean(observation && ['observed_complete', 'observed_closed'].includes(observation.state) && observation.observed_close_at != null)", "Boolean(observation && observation.observed_close_at != null)") },
  { id: 'may-water-complete-state-not-a-close', target: 'projector', edit: edit("['observed_complete', 'observed_closed'].includes(observation.state) && observation.observed_close_at != null);", "['observed_closed'].includes(observation.state) && observation.observed_close_at != null);") },
  { id: 'may-water-closed-state-not-a-close', target: 'projector', edit: edit("['observed_complete', 'observed_closed'].includes(observation.state) && observation.observed_close_at != null);", "['observed_complete'].includes(observation.state) && observation.observed_close_at != null);") },
  // Item 2 (B2): the expiry binding needs valid text on the identity side.
  // Item 3: handed_off with scope not_queued stays uncertain, the scope stays raw, and no scope other than the two is accepted.
  { id: 'handoff-not-queued-scope-dropped', target: 'projector', edit: edit("['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']", "['full_flush'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']") },
  { id: 'handoff-full-flush-scope-dropped', target: 'projector', edit: edit("['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']", "['not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']") },
  { id: 'handoff-target-only-scope-accepted', target: 'projector', edit: edit("['full_flush', 'not_queued'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']", "['full_flush', 'not_queued', 'target_only'].includes(cancelField('queueScope'))\n      && row.cancel_reason === null && rawState !== 'CANCELLED'\n      && ['ACCEPTED', 'UNKNOWN', 'ATTEMPTED']") },
  { id: 'handoff-not-queued-granted-not-attempted', target: 'projector', edit: edit("return classed('uncertain', 'handoff_cancel_result_uncertain', {", "return classed(cancelField('queueScope') === 'not_queued' ? 'not_attempted' : 'uncertain', 'handoff_cancel_result_uncertain', {") },
  { id: 'handoff-not-queued-granted-handed-off', target: 'projector', edit: edit("return classed('uncertain', 'handoff_cancel_result_uncertain', {", "return classed(cancelField('queueScope') === 'not_queued' ? 'handed_off' : 'uncertain', 'handoff_cancel_result_uncertain', {") },
  { id: 'handoff-queue-scope-not-kept', target: 'projector', edit: edit("{ cancel_outcome: 'handed_off', queue_scope: cancelField('queueScope') }", "{ cancel_outcome: 'handed_off' }") },
  // Item 4 (superseded by the council round 1 H2 successor): INTENT and snapshot-reservation cancels both stay uncertain.
];

// Adapter independence: constants for the derived verdicts and closure aliases, with the
// class fields passed through, fixture-admitting values wherever they agree.
const CONSTANT_ADAPTER = (result) => {
  const fields = {};
  if (result.admission && result.admission.state) { fields.admission = result.admission.state; fields.layer = result.admission.layer; }
  if (result.transport && result.transport.state) fields.transport = result.transport.state;
  if (result.observation && result.observation.state) {
    fields.observation = result.observation.state; fields.reconciliation_state = result.observation.raw_reconciliation_state;
    fields.observed_open_at = result.observation.observed_open_at; fields.observed_close_at = result.observation.observed_close_at;
    fields.measured_flow_liters = null;
  }
  Object.assign(fields, { safe_to_resend: false, delivered: null, definitely_missed: false, physical_closed: null, physically_closed: null });
  return { fields, sources: {} };
};

// Each failing step with how it failed. A throw (the projector or a check threw) is scored as a
// failed step by the runner; it is recorded as such and is not claimed to be a semantic detection.
function failureDetails(report) {
  const out = [];
  for (const [id, r] of Object.entries(report.fixtures)) for (const s of r.steps || []) if (s.status === 'FAIL') out.push({ label: `${id} / ${s.name}`, kind: gate.detectionKind(s.mismatch) });
  for (const [id, r] of Object.entries(report.formatter)) if (r.status === 'FAIL') out.push({ label: 'formatter:' + id, kind: gate.detectionKind(r.mismatch) });
  return out;
}
function failures(report) { return failureDetails(report).map((entry) => entry.label); }

async function main() {
  const profile = (process.argv.indexOf('--profile') >= 0 && process.argv[process.argv.indexOf('--profile') + 1]) || 'bcm2712';
  const expectIndex = process.argv.indexOf('--expect-entries');
  const expectEntries = expectIndex >= 0 ? Number(process.argv[expectIndex + 1]) : null;
  if (expectIndex >= 0 && !Number.isInteger(expectEntries)) throw new Error('--expect-entries needs an integer');
  const adapter = require('./adapter');
  const unmutated = H.loadValve(profile, 'index.js');
  if (typeof unmutated.projectValveOutcome !== 'function') throw new Error('projectValveOutcome is not exported by osi-valve-control/index.js at this revision');
  H.setMutations({});
  const collected = await run.collect(profile);
  const control = run.evaluate(collected, { projector: unmutated.projectValveOutcome, adapter });
  const controlFailures = failures(control);
  console.log(`${profile} control run: ${controlFailures.length ? 'FAIL ' + controlFailures.join('; ') : 'all PASS'}`);
  if (controlFailures.length) { process.exitCode = 1; return; }
  const rows = [];
  for (const m of MUTANTS) {
    let report;
    if (m.target === 'projector') {
      const mutated = H.loadValve(profile, 'index.js', m.edit);
      report = run.evaluate(collected, { projector: mutated.projectValveOutcome, adapter });
    } else if (m.target === 'evidence') {
      report = run.evaluate(collected, { projector: unmutated.projectValveOutcome, adapter, evidenceMutation: m.mutate });
    } else {
      const again = await run.collect(profile, { mutate: { [m.file]: m.edit } });
      H.setMutations({});
      report = run.evaluate(again, { projector: unmutated.projectValveOutcome, adapter });
    }
    if (m.id === 'close-receipt-only-returned-checked') {
      const step = report.fixtures['close-owner-observed'].steps.find((s) => s.name === 'stored CLOSE observation has no runtime receipt');
      if (!step?.mismatch?.endsWith('observation must be absent but is "observed_closed"')) {
        throw new Error(`${m.id}: expected observed_closed without a stored receipt; got ${step?.mismatch || 'no failure'}`);
      }
      console.log(`${profile} ${m.id}: missing stored receipt produced observed_closed`);
    }
    const failed = failureDetails(report);
    rows.push({ id: m.id, target: m.target, killed: failed.length > 0, by: failed[0] ? failed[0].label : null, count: failed.length, kinds: [...new Set(failed.map((entry) => entry.kind))] });
  }
  const constant = run.evaluate(collected, { projector: unmutated.projectValveOutcome, adapter: { adaptOutcome: CONSTANT_ADAPTER } });
  const constantFailed = failureDetails(constant);
  rows.push({ id: 'adapter-constant-verdicts-and-closure', target: 'adapter', killed: constantFailed.length > 0, by: constantFailed[0] ? constantFailed[0].label : null, count: constantFailed.length, kinds: [...new Set(constantFailed.map((entry) => entry.kind))] });
  // The adapter takes the projector result only: no fixture ID, no expected record.
  const adapterSource = fs.readFileSync(path.join(__dirname, 'adapter.js'), 'utf8');
  const adapterStatic = adapter.adaptOutcome.length === 1 && !/\bexpected\b|fixture_id|\.id\b|outcomes\.json/.test(adapterSource.replace(/\/\/.*$/gm, ''));
  rows.push({ id: 'adapter-api-has-no-fixture-id-or-expected', target: 'adapter', killed: adapterStatic, by: 'static check: arity 1, no expected/id reference', count: adapterStatic ? 1 : 0, kinds: ['static'] });
  const tag = (r) => (r.kinds.includes('static') ? 'static' : r.kinds.includes('throw') && r.kinds.includes('assertion') ? 'assertion+throw' : r.kinds.includes('throw') ? 'throw-only' : 'assertion');
  for (const r of rows) console.log(`${profile} ${r.killed ? 'KILLED  ' : 'SURVIVED'} ${r.target.padEnd(9)} ${r.id}${r.killed ? ' [' + tag(r) + ']' : ''}${r.by ? '  <- ' + r.by : ''}${r.count > 1 ? ` (+${r.count - 1})` : ''}`);
  const survivors = rows.filter((r) => !r.killed);
  console.log(`${profile} mutants: ${rows.length - survivors.length}/${rows.length} killed`);
  const verdict = gate.mutantVerdict(rows, { expectEntries });
  const t = verdict.tally;
  console.log(`${profile} detection kinds (audit only; a throw is scored as a failed step and is not claimed to be a semantic detection): ${t.assertion} assertion, ${t.assertionAndThrow} assertion and throw, ${t.throwOnly} throw only, ${t.static} static`);
  for (const line of verdict.problems) console.error(`CI GATE FAIL (${profile}): ${line}`);
  if (!verdict.ok) process.exitCode = 1;
}
if (require.main === module) main().catch((error) => { console.error(error); process.exitCode = 1; });
module.exports = { MUTANTS };
