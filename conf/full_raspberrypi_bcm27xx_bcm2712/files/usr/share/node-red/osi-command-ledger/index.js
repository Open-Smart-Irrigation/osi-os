'use strict';
const crypto = require('node:crypto');
const protectedBindingCanonicalization = require('../osi-watermark-binding/canonicalization');
// osi-command-ledger — the fleet-wide pending-command dedupe/ACK pipeline.
//
// Extracted from osi-journal/commands.js (2026-07-14): this pipeline (exact
// command-ID replay, effect-key duplicate detection, ACK classification and
// queueing) fails closed for EVERY command family (journal, irrigation
// scheduler/manual, config), not just journal commands, so it must not live
// inside — or depend on — the journal feature module. Any command family
// (UC512, MClimate, ...) can now depend on this module alone.
//
// Journal-specific knowledge (identity/effect-key binding rules for
// UPSERT_JOURNAL_ENTRY etc., and the intent-hash used to recognize a
// "compatible effect" duplicate under a different delivery command_id) stays
// in osi-journal and is injected here through the `opts` hook object accepted
// by deduplicatePendingCommand/validEffectBinding:
//   - opts.extraEffectBindingValidator(db, envelope, opts, type) — called only
//     when the command type looks like a journal type (see
//     isJournalCommandType below) and must return true/false.
//   - opts.extraSubmittedIntentHash(type, payload) — called only for journal
//     types, to compute the intent hash used for the identity-based duplicate
//     scan. When omitted, journal-type duplicate-by-effect-key detection is
//     skipped (falls through to "not a duplicate"); exact command-ID replay
//     (the primary/most common replay path) is unaffected either way.
// Non-journal command families never hit either hook: their effect-key
// grammar lives in validNonJournalEffectBinding below and their duplicate
// lookup is a plain effect_key+command_type match.

function commandError(code, message) {
  const error = new Error(message);
  error.code = code;
  return error;
}

function object(value, field) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw commandError('malformed_command', field + ' must be an object');
  }
  return value;
}

function deliveryCommandId(envelope) {
  const value = envelope.commandId;
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw commandError('malformed_command', 'Pending delivery commandId must be a positive integer');
  }
  return value;
}

function commandType(envelope) {
  const value = String(envelope.commandType || '').trim().toUpperCase();
  if (!value) throw commandError('malformed_command', 'Pending command type is required');
  return value;
}

function isJournalCommandType(type) {
  return /(?:^|_)JOURNAL(?:_|$)/.test(type);
}

// UPSERT_ZONE_CONFIG is deliberately excluded: that command type is owned
// end-to-end by the pre-existing Terra apply path (its own effect-key
// grammar and duplicate-detection, see osi-zone-commands' `validate`/
// `applyOnce`), which never routes through this generic dedupe pipeline.
function isZoneCommandType(type) {
  return [
    'UPSERT_ZONE',
    'DELETE_ZONE',
    'UPSERT_ZONE_LOCATION',
  ].includes(type);
}

const PROTECTED_CONFIGURATION_COMMANDS = new Set([
  'SET_WATERMARK_CALIBRATION',
  'DELETE_WATERMARK_CALIBRATION',
  'SET_CHAMELEON_CONFIG',
  'UPSERT_DEVICE_SOIL_DEPTHS',
]);

const LEGACY_SOIL_DEPTH_KEYS = new Set([
  'deviceEui', 'gatewayDeviceEui', 'soilMoistureProbeDepthsJson',
  'soilMoistureProbeDepthsConfigured', 'syncVersion', 'commandType'
]);

function canonicalLegacy(value) {
  if (Array.isArray(value)) return value.map(canonicalLegacy);
  if (value && typeof value === 'object') {
    return Object.keys(value).sort().reduce((out, key) => {
      out[key] = canonicalLegacy(value[key]);
      return out;
    }, {});
  }
  return value;
}

function legacyPayloadHash(payload, effectiveVersion, ackVersion) {
  return crypto.createHash('sha256').update(JSON.stringify({ payload: canonicalLegacy(payload), effectiveVersion, ackVersion })).digest('hex');
}

function isExactLegacySoilDepthsPayload(envelope, runtime = {}) {
  if (!envelope || String(envelope.commandType || '').trim().toUpperCase() !== 'UPSERT_DEVICE_SOIL_DEPTHS') return false;
  if ((envelope.effectKey !== undefined && envelope.effectKey !== null && envelope.effectKey !== '') ||
      (envelope.effect_key !== undefined && envelope.effect_key !== null && envelope.effect_key !== '') ||
      Object.prototype.hasOwnProperty.call(envelope, 'protected_context') ||
      Object.prototype.hasOwnProperty.call(envelope, 'protectedContext')) return false;
  const payload = envelope.payload;
  if (!payload || typeof payload !== 'object' || Array.isArray(payload)) return false;
  const keys = Object.keys(payload);
  if (keys.some((key) => !LEGACY_SOIL_DEPTH_KEYS.has(key)) ||
      !['deviceEui', 'gatewayDeviceEui', 'soilMoistureProbeDepthsJson', 'soilMoistureProbeDepthsConfigured', 'syncVersion']
        .every((key) => Object.prototype.hasOwnProperty.call(payload, key))) return false;
  if (Object.prototype.hasOwnProperty.call(payload, 'commandType') && payload.commandType !== 'UPSERT_DEVICE_SOIL_DEPTHS') return false;
  const gateway = String(runtime.gateway_device_eui || '').trim().toUpperCase();
  const device = String(payload.deviceEui || '').trim().toUpperCase();
  const payloadGateway = String(payload.gatewayDeviceEui || '').trim().toUpperCase();
  if (!/^[0-9A-F]{16}$/.test(gateway) || payloadGateway !== gateway || !/^[0-9A-F]{16}$/.test(device)) return false;
  if (!payload.soilMoistureProbeDepthsJson || typeof payload.soilMoistureProbeDepthsJson !== 'object' || Array.isArray(payload.soilMoistureProbeDepthsJson)) return false;
  if (typeof payload.soilMoistureProbeDepthsConfigured !== 'boolean') return false;
  const syncVersion = payload.syncVersion;
  const applied = envelope.appliedSyncVersion;
  if (!Number.isSafeInteger(syncVersion) || syncVersion < 0) return false;
  if (applied !== undefined && applied !== null && (!Number.isSafeInteger(applied) || applied < 0)) return false;
  return true;
}

function legacyEffectiveVersion(envelope) {
  const payload = envelope.payload;
  return Number(envelope.appliedSyncVersion || payload.syncVersion || 1);
}

const PROTECTED_CONFIGURATION_SPECS = {
  SET_WATERMARK_CALIBRATION: { resourceType: 'WATERMARK_CALIBRATION', operation: 'set', prefix: 'watermark_calibration:set' },
  DELETE_WATERMARK_CALIBRATION: { resourceType: 'WATERMARK_CALIBRATION', operation: 'delete', prefix: 'watermark_calibration:delete' },
  SET_CHAMELEON_CONFIG: { resourceType: 'DEVICE', operation: 'set', prefix: 'chameleon_config:set' },
  UPSERT_DEVICE_SOIL_DEPTHS: { resourceType: 'DEVICE', operation: 'set', prefix: 'device_soil_depths:set' },
};

function isProtectedConfigurationCommand(type) {
  return PROTECTED_CONFIGURATION_COMMANDS.has(type);
}

function hasOwn(value, key) {
  return Object.prototype.hasOwnProperty.call(value, key);
}

function replayStatus(result) {
  if (result === 'APPLIED') return 'ACKED';
  if (result === 'CONFLICT') return 'CONFLICT';
  if (result === 'FAILED_RETRYABLE') return 'FAILED_RETRYABLE';
  if (result === 'UNKNOWN') return 'UNKNOWN';
  return 'NACKED';
}

// F117/F120 (2026-09-17): a writer-level JSON cap on applied_commands.result_detail for
// OPEN_FOR_DURATION was tried here (#278/F96) and reverted (#279-follow-up/F120): it
// truncated the serialized ack JSON at 255 chars, and the ack envelope's OWN structural
// skeleton (commandId, eventUuid, aggregateType, aggregateKey, commandType, status,
// result, appliedAt, requestedSyncVersion, appliedSyncVersion, duplicate) already
// serializes to ~284-319 chars with reason/detail both null -- so EVERY OPEN_FOR_DURATION
// ack was truncated into invalid JSON, breaking `node --test
// scripts/test-scoped-access-writes.js` (SyntaxError: Unterminated string in JSON) and
// degrading replay (replayAck's JSON.parse-failure fallback loses eventUuid/
// aggregateType/aggregateKey/reason/detail on every replay of a capped row). The cloud's
// varchar(255) mirror column is already protected at the payload boundary
// (sync-bootstrap-build/sync-outbox-build/sync-force-build's capFreeTextFields(), see
// flows.json and scripts/test-valve-actuation-text-caps.js) and by the cloud's own
// EdgeStrings.fitFreeText (#136) -- this writer never needs to duplicate that cap, and
// doing so only corrupted the one column every command family's replay/dedup logic reads
// as JSON. applied_commands.result_detail is written as the full, untruncated
// JSON.stringify(initial) below, unconditionally, for every command type.

function parsedResultDetail(row) {
  let facts = {};
  if (typeof row.result_detail === 'string' && row.result_detail) {
    try {
      const parsed = JSON.parse(row.result_detail);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) facts = parsed;
      else facts = { storedResultDetail: parsed };
    } catch (_) {
      facts = { storedResultDetail: row.result_detail };
    }
  }
  return facts;
}

function replayAck(row, deliveryId, exactDelivery) {
  const facts = parsedResultDetail(row);
  const completeTerminalAck = hasOwn(facts, 'commandId') && hasOwn(facts, 'status') &&
    hasOwn(facts, 'result') && hasOwn(facts, 'duplicate');
  if (exactDelivery && completeTerminalAck) return Object.assign({}, facts);
  return Object.assign({}, facts, {
    commandId: deliveryId,
    commandType: facts.commandType || row.command_type,
    effectKey: facts.effectKey == null ? row.effect_key : facts.effectKey,
    appliedAt: facts.appliedAt || row.applied_at,
    status: replayStatus(row.result),
    result: row.result,
    duplicate: true,
  });
}

async function persistReplayAck(tx, row, deliveryId, exactDelivery) {
  const ack = replayAck(row, deliveryId, exactDelivery);
  const createdAt = new Date().toISOString();
  await tx.run(
    'DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL',
    [String(deliveryId)]
  );
  await tx.run(
    'INSERT INTO command_ack_outbox (command_id,payload_json,created_at) VALUES (?,?,?)',
    [String(deliveryId), JSON.stringify(ack), createdAt]
  );
  return ack;
}

// A delivery number can survive a change of issuer. Never answer for a
// different reservation, even if the other valve was definitely rejected.
async function requireTransportOwner(tx, row, envelope) {
  // Older VALVE_COMMAND reservations lost the issuance key before dispatch.
  // The incoming lease cannot establish which issuance made that reservation.
  if (row.effect_key == null) {
    throw commandError('command_owner_mismatch',
      'Valve reservation ' + deliveryCommandId(envelope) + ' has no stored effect key. Check valve state and reconcile manually before retrying.');
  }
  const type = commandType(envelope);
  const payload = envelope.payload || {};
  const device = String(row.device_eui || '').trim().toUpperCase();
  const targets = [payload.deviceEui, payload.device_eui, payload.devEui].filter(v => v != null);
  const action = PHYSICAL_ACTION_SETTINGS[type];
  const manual = ['OPEN_FOR_DURATION', 'VALVE_COMMAND', 'CLOSE', 'CANCEL_VALVE_ACTUATION'].includes(type);
  const key = action ? 'action:' + device + ':' + action + ':' + envelope.eventUuid
    : 'irrigation:manual:' + device + ':cloud:' + envelope.eventUuid;
  if ((!manual && !action) || row.command_type !== type ||
      !/^[0-9A-F]{16}$/.test(device) || !targets.length ||
      targets.some(v => typeof v !== 'string' || v.trim().toUpperCase() !== device) ||
      typeof envelope.eventUuid !== 'string' ||
      !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(envelope.eventUuid) ||
      row.effect_key !== key || envelope.effectKey !== key ||
      [payload.effect_key, payload.effectKey].some(v => v != null && v !== key)) {
    throw commandError('command_owner_mismatch', 'Cannot bind pending valve command to this delivery');
  }
  // Protect the outbox slot we will replace, including on a second number.
  // Older recovered answers without eventUuid or effectKey cannot prove
  // ownership, so leave those pending answers intact too.
  const pending = await tx.all(
    'SELECT payload_json FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL',
    [String(envelope.commandId)]
  );
  for (const entry of pending) {
    const ack = parsedResultDetail({ result_detail: entry.payload_json });
    if (ack.commandId !== envelope.commandId || ack.eventUuid !== envelope.eventUuid ||
        ack.effectKey !== key || (ack.commandType != null && ack.commandType !== type)) {
      throw commandError('command_owner_mismatch', 'Pending valve answer belongs to another delivery');
    }
  }
}

// Multiple records cannot prove which attempt failed. Only a single matching
// pre-acceptance rejection without contrary evidence can settle as rejected.
async function provenRejection(tx, row) {
  let records;
  try {
    records = await tx.all(
      'SELECT device_eui,effect_key,observed_open_at,observed_close_at,reconciliation_state,transport_json ' +
        'FROM valve_actuation_expectations WHERE command_id=? LIMIT 2',
      [String(row.command_id)]
    );
  } catch (error) {
    if (/no such (table|column)/i.test(String(error.message))) return null;
    throw error;
  }
  const record = records[0];
  if (records.length !== 1 || String(record.device_eui).toUpperCase() !== row.device_eui.toUpperCase() ||
      record.effect_key !== row.effect_key || record.reconciliation_state !== 'PENDING_OBSERVATION' ||
      record.observed_open_at != null || record.observed_close_at != null) return null;
  let transport;
  try {
    transport = JSON.parse(record.transport_json);
  } catch (error) {
    if (error instanceof SyntaxError) return null;
    throw error;
  }
  if (!transport || typeof transport.phase !== 'string' ||
      (transport.accepted != null && transport.accepted !== false) ||
      transport.queue_id != null || transport.accepted_at != null || transport.unknown_at != null) return null;
  const phase = transport.phase;
  // persistAttempt writes nowIso(). Round-trip to reject normalized invalid dates.
  const failedAt = transport.failed_at;
  if (transport.failure_code !== phase || typeof failedAt !== 'string' ||
      !Number.isFinite(Date.parse(failedAt)) || new Date(failedAt).toISOString() !== failedAt) return null;
  if (transport.effect_snapshot != null && transport.effect_snapshot.device_eui !== row.device_eui) return null;
  return ['enqueue_rejected', 'enqueue_failed_before_acceptance'].includes(phase) ? phase : null;
}

async function recoverPendingTransportReplay(tx, row, envelope) {
  const phase = await provenRejection(tx, row);
  const result = phase ? 'REJECTED_PERMANENT' : 'FAILED_RETRYABLE';
  const transportPhase = phase || 'UNKNOWN';
  const appliedAt = row.applied_at || new Date().toISOString();
  const ack = {
    // The stored answer always belongs to the original reservation.
    commandId: queueCommandId({ commandId: row.command_id }).ack,
    eventUuid: envelope.eventUuid,
    aggregateType: envelope.aggregateType ?? null,
    aggregateKey: envelope.aggregateKey ?? null,
    commandType: row.command_type,
    effectKey: row.effect_key == null ? null : row.effect_key,
    status: replayStatus(result),
    result,
    appliedAt,
    appliedSyncVersion: null,
    duplicate: false,
    reason: 'transport_pending',
    detail: phase ? 'STREGA enqueue failed before acceptance' : 'STREGA transport owner is unresolved',
    transportPhase,
  };
  const resultDetail = JSON.stringify(ack);
  await tx.run(
    'UPDATE applied_commands SET result=?, result_detail=?, last_error=? WHERE command_id=?',
    [result, resultDetail, 'transport_pending', String(row.command_id)]
  );
  return Object.assign({}, row, { result, result_detail: resultDetail });
}

async function replayDelivery(tx, row, envelope, exactDelivery) {
  if (row.result === 'IN_PROGRESS' || row.last_error === 'transport_pending') {
    await requireTransportOwner(tx, row, envelope);
    if (row.result === 'IN_PROGRESS') row = await recoverPendingTransportReplay(tx, row, envelope);
  }
  return { handled: true, ack: await persistReplayAck(tx, row, envelope.commandId, exactDelivery) };
}

function canonicalIntentHash(value) {
  function canonical(item) {
    if (Array.isArray(item)) return item.map(canonical);
    if (item && typeof item === 'object') {
      return Object.keys(item).sort().reduce(function(out, key) {
        if (key !== 'command_id') out[key] = canonical(item[key]);
        return out;
      }, {});
    }
    return item;
  }
  return crypto
    .createHash('sha256')
    .update(JSON.stringify(canonical(value)))
    .digest('hex');
}

function protectedContext(envelope, runtime, type) {
  if (!isProtectedConfigurationCommand(type)) return null;
  const payload = envelope && envelope.payload;
  const runtimeGateway = String(runtime && (runtime.gateway_device_eui || runtime.gatewayDeviceEui) || '');
  if (!/^[0-9A-F]{16}$/.test(runtimeGateway)) {
    throw commandError('protected_command_conflict', 'trusted gateway binding is required');
  }
  const suppliedContext = (runtime && (runtime.protected_context || runtime.protectedContext)) ||
    (envelope && (envelope.protected_context || envelope.protectedContext));
  const context = suppliedContext && typeof suppliedContext === 'object' && !Array.isArray(suppliedContext)
    ? suppliedContext : {};
  const payloadIntent = payload && payload.values && typeof payload.values === 'object' && !Array.isArray(payload.values)
    ? payload.values : {};
  const payloadClaim = payload && payload.normalized_intent && typeof payload.normalized_intent === 'object' &&
    !Array.isArray(payload.normalized_intent) ? payload.normalized_intent : null;
  const contextClaim = context.normalized_intent && typeof context.normalized_intent === 'object' &&
    !Array.isArray(context.normalized_intent) ? context.normalized_intent
    : (context.normalizedIntent && typeof context.normalizedIntent === 'object' &&
      !Array.isArray(context.normalizedIntent) ? context.normalizedIntent : null);
  if ((payloadClaim && protectedBindingCanonicalization.canonicalize(payloadIntent) !==
      protectedBindingCanonicalization.canonicalize(payloadClaim)) ||
      (contextClaim && protectedBindingCanonicalization.canonicalize(payloadIntent) !==
      protectedBindingCanonicalization.canonicalize(contextClaim))) {
    throw commandError('protected_command_conflict', 'WATERMARK command intent differs from trusted runtime context');
  }
  const trustedIntent = payloadIntent;
  const spec = PROTECTED_CONFIGURATION_SPECS[type];
  const values = {
    resource_type: context.resource_type || context.resourceType || spec.resourceType,
    resource_id: context.resource_id || context.resourceId || (payload && (payload.device_eui || payload.deviceEui)),
    gateway_device_eui: context.gateway_device_eui || context.gatewayDeviceEui || (payload && (payload.gateway_device_eui || payload.gatewayDeviceEui)),
    actor_user_uuid: context.actor_user_uuid || context.actorUserUuid || (payload && (payload.actor_user_uuid || payload.actorUserUuid)),
    base_sync_version: context.base_sync_version == null
      ? (context.baseSyncVersion == null ? payload && payload.base_sync_version : context.baseSyncVersion)
      : context.base_sync_version,
    operation: context.operation || (payload && payload.operation) || spec.operation,
  };
  if (values.resource_type !== spec.resourceType ||
      !/^[0-9A-F]{16}$/.test(String(values.resource_id || '')) ||
      !/^[0-9A-F]{16}$/.test(String(values.gateway_device_eui || '')) ||
      values.gateway_device_eui !== runtimeGateway ||
      !/^[0-9a-f]{32}$|^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(String(values.actor_user_uuid || '')) ||
      !Number.isSafeInteger(values.base_sync_version) || values.base_sync_version < 0 ||
      !['set', 'delete'].includes(values.operation) ||
      values.operation !== spec.operation) {
    throw commandError('protected_command_conflict', 'trusted WATERMARK command binding is invalid');
  }
  const effectKey = String((payload && (payload.effect_key || payload.effectKey)) || envelope.effectKey || '').trim();
  const expectedEffect = `${spec.prefix}:${values.gateway_device_eui}:${values.resource_id}:${values.base_sync_version}`;
  if (effectKey !== expectedEffect || !payload ||
      String(payload.device_eui || payload.deviceEui || '').trim() !== values.resource_id ||
      String(payload.gateway_device_eui || payload.gatewayDeviceEui || '').trim() !== values.gateway_device_eui ||
      String(payload.actor_user_uuid || payload.actorUserUuid || '').trim() !== values.actor_user_uuid ||
      payload.base_sync_version !== values.base_sync_version ||
      payload.operation !== values.operation) {
    throw commandError('protected_command_conflict', 'WATERMARK command semantic key does not match trusted binding');
  }
  const binding = {
    command_type: type,
    resource: values.resource_type,
    device_eui: values.resource_id,
    gateway_device_eui: values.gateway_device_eui,
    actor_user_uuid: values.actor_user_uuid,
    base_sync_version: values.base_sync_version,
    operation: values.operation,
    normalized_intent: trustedIntent,
  };
  values.intent_hash = protectedBindingCanonicalization.sha256(trustedIntent);
  values.binding_hash = protectedBindingCanonicalization.sha256(binding);
  if (context.command_type && context.command_type !== type ||
      context.commandType && context.commandType !== type ||
      context.resource && context.resource !== values.resource_type) {
    throw commandError('protected_command_conflict', 'trusted WATERMARK command type or resource conflicts');
  }
  return values;
}

function protectedBindingMatches(row, context) {
  return row && context &&
    row.binding_hash === context.binding_hash &&
    row.intent_hash === context.intent_hash &&
    row.resource_type === context.resource_type &&
    row.resource_id === context.resource_id &&
    row.gateway_device_eui === context.gateway_device_eui &&
    row.actor_user_uuid === context.actor_user_uuid &&
    Number(row.base_sync_version) === context.base_sync_version &&
    row.operation === context.operation;
}

const PHYSICAL_ACTION_SETTINGS = {
  SET_STREGA_TIMED_ACTION: 'timed_action',
  SET_STREGA_PARTIAL_OPENING: 'partial_opening',
  SET_STREGA_FLUSHING: 'flushing',
};

function validNonJournalEffectBinding(envelope, runtime) {
  if (!runtime || runtime.command_type_recognized !== true) return false;
  const payload = envelope.payload;
  if (!payload || typeof payload !== 'object' || Array.isArray(payload)) return false;
  const effectKey = String(payload.effect_key || payload.effectKey || envelope.effectKey || '').trim();
  const type = commandType(envelope);
  if (isProtectedConfigurationCommand(type)) {
    try {
      protectedContext(envelope, runtime, type);
      return true;
    } catch (_) {
      return false;
    }
  }
  const policyMatch = /^irrigation_policy:(upsert_irrigation_policy|pause_irrigation_policy|retry_irrigation_valve):([0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}):([0-9A-F]{16}):([0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}):([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$/.exec(effectKey);
  if (policyMatch) {
    const expectedType = policyMatch[1].toUpperCase();
    const runtimeGateway = String(
      runtime.gateway_device_eui || runtime.gatewayDeviceEui || ''
    ).trim().toUpperCase();
    const payloadGateway = String(payload.gateway_device_eui || payload.gatewayDeviceEui || '').trim().toUpperCase();
    const payloadZone = String(payload.zone_uuid || payload.zoneUuid || '').trim().toLowerCase();
    const payloadRequest = String(payload.request_id || payload.requestId || '').trim().toLowerCase();
    const actorUserUuid = String(payload.actor_user_uuid || payload.actorUserUuid || '').trim().toLowerCase();
    return type === expectedType
      && /^[0-9A-F]{16}$/.test(runtimeGateway)
      && runtimeGateway === policyMatch[3]
      && payloadGateway === policyMatch[3]
      && payloadZone === policyMatch[4].toLowerCase()
      && payloadRequest === policyMatch[5].toLowerCase()
      && actorUserUuid === policyMatch[2].toLowerCase();
  }
  let match = /^irrigation:scheduler:(0|[1-9]\d*):(0|[1-9]\d*):(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z)$/.exec(effectKey);
  if (match) {
    const zoneId = payload.zone_id == null ? payload.zoneId : payload.zone_id;
    const scheduledFor = new Date(match[3]);
    return Number.isSafeInteger(Number(zoneId)) && String(Number(zoneId)) === match[1] &&
      Number.isFinite(scheduledFor.getTime()) && scheduledFor.toISOString() === match[3];
  }
  match = /^irrigation:manual:([0-9A-F]{16}):(cloud|edge):([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/.exec(effectKey);
  if (match) {
    const deviceEui = String(payload.device_eui || payload.deviceEui || payload.devEui || '')
      .trim().toUpperCase();
    return deviceEui === match[1];
  }
  match = /^config:([0-9A-F]{16}):([a-z0-9_.-]+):(0|[1-9]\d*)$/.exec(effectKey);
  if (match) {
    const deviceEui = String(payload.device_eui || payload.deviceEui || payload.devEui || '')
      .trim().toUpperCase();
    return deviceEui === match[1];
  }
  // STREGA physical actions: one key per cloud issuance, bound to the valve
  // the payload names and to the action its command type performs.
  match = /^action:([0-9A-F]{16}):(timed_action|partial_opening|flushing):([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/.exec(effectKey);
  if (match) {
    const deviceEui = String(payload.device_eui || payload.deviceEui || payload.devEui || '')
      .trim().toUpperCase();
    return deviceEui === match[1] && PHYSICAL_ACTION_SETTINGS[type] === match[2];
  }
  if (isZoneCommandType(type)) {
    const zoneUuid = String(payload.zone_uuid || '').trim().toLowerCase();
    const base = payload.base_sync_version;
    const target = payload.target_sync_version;
    const zone = payload.zone;
    const runtimeGateway = String(
      runtime.gateway_device_eui || ''
    ).trim().toUpperCase();
    const payloadGateway = String(
      payload.gateway_device_eui || ''
    ).trim().toUpperCase();
    const zoneGateway = String(
      zone && zone.gateway_device_eui || ''
    ).trim().toUpperCase();
    if (!/^[0-9a-f]{32}$|^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(zoneUuid) ||
        !/^[0-9A-F]{16}$/.test(runtimeGateway) ||
        payloadGateway !== runtimeGateway ||
        zoneGateway !== runtimeGateway ||
        !Number.isSafeInteger(base) ||
        base < 0 ||
        !Number.isSafeInteger(target) ||
        target !== base + 1 ||
        !zone ||
        typeof zone !== 'object' ||
        Array.isArray(zone) ||
        String(zone.zone_uuid || '').trim().toLowerCase() !== zoneUuid ||
        zone.sync_version !== target) {
      return false;
    }
    const prefix = type === 'DELETE_ZONE' ? 'zone_delete' : 'zone';
    return effectKey === prefix + ':' + zoneUuid + ':' + base;
  }
  const scopedBindings = {
    UPSERT_SCOPED_USER: ['scoped_user', payload.user, 'user_uuid'],
    RESET_SCOPED_USER_PASSWORD: ['scoped_user_password', payload, 'user_uuid'],
    UPSERT_USER_ZONE_ASSIGNMENT: [
      'scoped_zone_assignment', payload.zone_assignment, 'assignment_uuid'
    ],
    DELETE_USER_ZONE_ASSIGNMENT: ['scoped_zone_assignment', payload, 'assignment_uuid'],
    UPSERT_USER_PLOT_ASSIGNMENT: [
      'scoped_plot_assignment', payload.plot_assignment, 'assignment_uuid'
    ],
    DELETE_USER_PLOT_ASSIGNMENT: ['scoped_plot_assignment', payload, 'assignment_uuid'],
  };
  const scoped = scopedBindings[commandType(envelope)];
  if (scoped) {
    const resource = scoped[1];
    if (!resource || typeof resource !== 'object' || Array.isArray(resource)) return false;
    const resourceUuid = String(resource[scoped[2]] || '').trim().toLowerCase();
    const base = resource.base_sync_version;
    return /^[0-9a-f]{32}$|^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(resourceUuid) &&
      Number.isSafeInteger(base) && base >= 0 &&
      effectKey === scoped[0] + ':' + resourceUuid + ':' + base;
  }
  return false;
}

function journalEffectProvenanceMatches(row, payload, gatewayDeviceEui, type, intentHash) {
  const facts = parsedResultDetail(row);
  return facts && typeof facts === 'object' && !Array.isArray(facts) &&
    typeof intentHash === 'string' && facts.submittedIntentHash === intentHash &&
    facts.commandType === type &&
    facts.ownerUserUuid === payload.owner_user_uuid &&
    facts.authorPrincipalUuid === payload.author_principal_uuid &&
    facts.authorLabel === (payload.author_label == null ? null : payload.author_label) &&
    facts.gatewayDeviceEui === gatewayDeviceEui &&
    String(row.device_eui || '').trim().toUpperCase() === gatewayDeviceEui;
}

// validEffectBinding(envelope, opts): the generic effect-key/identity binding
// gate shared by every command family. For a type that looks like a journal
// type it defers entirely to opts.extraEffectBindingValidator (osi-journal's
// validJournalEffectBinding, injected by the caller); every other type is
// validated against the built-in irrigation:scheduler / irrigation:manual /
// config: / action: grammar.
async function validEffectBinding(envelope, opts) {
  opts = opts || {};
  const type = commandType(envelope);
  if (isJournalCommandType(type)) {
    if (typeof opts.extraEffectBindingValidator !== 'function') return false;
    return opts.extraEffectBindingValidator(opts.db, envelope, opts, type);
  }
  return validNonJournalEffectBinding(envelope, opts);
}

// Commands that can start or extend water flow. The cloud gives each of them
// a short expires_at (five minutes) and stops handing them out once it has
// passed (osi-server CommandService: PHYSICAL_ACTION_EFFECTS plus
// VALVE_ACTUATIONS). The edge enforces the same instant before dispatch, so a
// command that reaches it late is answered EXPIRED and never opens a valve.
//
// The cloud gives the two stop commands, CLOSE and CANCEL_VALVE_ACTUATION,
// the same expiry, but they are deliberately absent here: their only effect
// is to end or prevent an actuation. Refusing one on a gateway clock that runs
// ahead would leave a valve open, so they are dispatched whatever their expiry
// says, exactly as before this fence existed. With the same skew an open is
// refused, which fails safe.
const VALVE_EXPIRY_COMMANDS = new Set([
  'SET_STREGA_TIMED_ACTION',
  'SET_STREGA_PARTIAL_OPENING',
  'SET_STREGA_FLUSHING',
  'OPEN_FOR_DURATION',
  'UC512_OPEN_FOR_DURATION',
  'VALVE_COMMAND',
]);

function valveCommandExpiry(envelope, type, runtime) {
  if (!VALVE_EXPIRY_COMMANDS.has(type)) return null;
  const payload = envelope.payload && typeof envelope.payload === 'object' &&
    !Array.isArray(envelope.payload)
    ? envelope.payload
    : {};
  const supplied = [
    envelope.expiresAt,
    envelope.expires_at,
    payload.expiresAt,
    payload.expires_at,
  ].filter((value) => value != null && String(value).trim() !== '');
  // No expiry anywhere means an issuer that predates the field, not a
  // malformed command: such commands are dispatched as before.
  if (supplied.length === 0) return null;
  const parsed = supplied.map((value) => Date.parse(String(value).trim()));
  if (parsed.some((millis) => !Number.isFinite(millis)) ||
      parsed.some((millis) => millis !== parsed[0])) {
    return { result: 'REJECTED_PERMANENT', reason: 'invalid_expires_at', expiresAt: null, terminal: true };
  }
  const runtimeNow = runtime && runtime.now;
  const nowMillis = runtimeNow == null
    ? Date.now()
    : Date.parse(runtimeNow instanceof Date ? runtimeNow.toISOString() : String(runtimeNow));
  if (!Number.isFinite(nowMillis)) {
    throw commandError('invalid_runtime_clock', 'Command ledger runtime clock is invalid');
  }
  return {
    result: 'EXPIRED',
    reason: 'effect_expired',
    expiresAt: new Date(parsed[0]).toISOString(),
    terminal: parsed[0] <= nowMillis,
  };
}

// Records the edge's own terminal answer for a command that is not
// dispatched, in the same transaction as its ACK, so a replay of the same
// delivery returns this answer through the exact command-ID path.
async function persistPreDispatchTerminalAck(tx, envelope, runtime, type, decision) {
  const commandId = queueCommandId(envelope);
  const payload = envelope.payload && typeof envelope.payload === 'object' &&
    !Array.isArray(envelope.payload)
    ? envelope.payload
    : {};
  const effectKey = String(payload.effect_key || payload.effectKey || envelope.effectKey || '').trim() || null;
  const deviceEui = String(payload.device_eui || payload.deviceEui || payload.devEui || '').trim().toUpperCase() ||
    String(runtime.gateway_device_eui || '').trim().toUpperCase() || 'UNKNOWN';
  const runtimeNow = runtime && runtime.now;
  const appliedAt = runtimeNow == null
    ? new Date().toISOString()
    : new Date(Date.parse(runtimeNow instanceof Date ? runtimeNow.toISOString() : String(runtimeNow))).toISOString();
  const ack = {
    commandId: commandId.ack,
    eventUuid: envelope.eventUuid == null ? null : envelope.eventUuid,
    aggregateType: envelope.aggregateType == null ? null : envelope.aggregateType,
    aggregateKey: envelope.aggregateKey == null ? null : envelope.aggregateKey,
    commandType: type,
    effectKey,
    status: replayStatus(decision.result),
    result: decision.result,
    appliedAt,
    appliedSyncVersion: null,
    duplicate: false,
    reason: decision.reason,
    detail: decision.reason,
  };
  await tx.run(
    'INSERT INTO applied_commands (' +
      'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,expires_at' +
    ') VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING',
    [commandId.stored, effectKey, deviceEui, type, decision.result, appliedAt,
      JSON.stringify(ack), 'edge', decision.expiresAt]
  );
  const hooks = runtime.lifecycle_hooks;
  if (hooks && typeof hooks.afterCommandLedger === 'function') {
    await hooks.afterCommandLedger(ack);
  }
  await tx.run(
    'DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL',
    [commandId.stored]
  );
  await tx.run(
    'INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
    [commandId.stored, JSON.stringify(ack), appliedAt]
  );
  return ack;
}

async function deduplicatePendingCommandInTransaction(tx, envelope, runtime) {
  envelope = object(envelope, 'Pending command envelope');
  const deliveryId = deliveryCommandId(envelope);
  const opts = runtime || {};
  return (async function() {
    const type = commandType(envelope);
    const protectedType = isProtectedConfigurationCommand(type);
    const trusted = protectedType ? protectedContext(envelope, opts, type) : null;
    let row = await tx.get(
      'SELECT * FROM applied_commands WHERE command_id=? LIMIT 1',
      [String(deliveryId)]
    );
    if (row) {
      const storedProtected = isProtectedConfigurationCommand(String(row.command_type || '').toUpperCase()) ||
        row.binding_hash != null || row.intent_hash != null;
      if ((storedProtected || protectedType) && (!storedProtected || !protectedType ||
          row.command_type !== type || !trusted ||
          !protectedBindingMatches(row, trusted))) {
        throw commandError('protected_command_conflict', 'WATERMARK command replay binding conflicts with the terminal ledger');
      }
      return replayDelivery(tx, row, envelope, true);
    }
    // The expiry check answers in place of every dispatch below, after both
    // replay lookups: a command, or an effect, that already ran keeps its
    // stored answer.
    const expiry = valveCommandExpiry(envelope, type, opts);
    const notHandled = async () => (expiry && expiry.terminal
      ? { handled: true, ack: await persistPreDispatchTerminalAck(tx, envelope, opts, type, expiry) }
      : { handled: false });
    const journalType = isJournalCommandType(type);
    const zoneType = isZoneCommandType(type);
    const validEffect = await validEffectBinding(envelope, Object.assign({}, opts, { db: tx }));
    if (!validEffect) {
      return notHandled();
    }
    if (!envelope.payload || typeof envelope.payload !== 'object' ||
        Array.isArray(envelope.payload)) {
      return notHandled();
    }
    const effectKey = String(
      envelope.payload.effect_key || envelope.payload.effectKey || envelope.effectKey || ''
    ).trim();
    const gateway = String(opts.gateway_device_eui || '').trim().toUpperCase();
    if (journalType) {
      const intentHash = typeof opts.extraSubmittedIntentHash === 'function'
        ? opts.extraSubmittedIntentHash(type, envelope.payload)
        : null;
      const candidates = await tx.all(
        'SELECT * FROM applied_commands WHERE effect_key=? AND command_type=? AND device_eui=? ' +
          'ORDER BY applied_at,command_id',
        [effectKey, type, gateway]
      );
      row = candidates.find(function(candidate) {
        return journalEffectProvenanceMatches(candidate, envelope.payload, gateway, type, intentHash);
      });
    } else if (zoneType) {
      const candidates = await tx.all(
        'SELECT * FROM applied_commands WHERE effect_key=? AND command_type=? AND device_eui=? ' +
          'ORDER BY applied_at,command_id',
        [effectKey, type, gateway]
      );
      const intentHash = canonicalIntentHash(envelope.payload);
      row = candidates.find(function(candidate) {
        const facts = parsedResultDetail(candidate);
        return facts && facts.payloadHash === intentHash;
      });
    } else if (protectedType) {
      // Only an applied row proves that this exact-base effect happened. A
      // rejection or conflict leaves the device at the same base, so the
      // cloud's successor carries the same key and must be evaluated afresh.
      // Exact command-id replay above still returns any stored decision.
      const candidates = await tx.all(
        "SELECT * FROM applied_commands WHERE effect_key=? AND command_type=? AND result='APPLIED' " +
          'ORDER BY applied_at,command_id',
        [effectKey, type]
      );
      if (candidates.length) {
        row = candidates.find((candidate) => protectedBindingMatches(candidate, trusted));
        if (!row) {
          throw commandError('protected_command_conflict', 'WATERMARK command effect binding conflicts with the terminal ledger');
        }
        const replay = replayAck(row, deliveryId, false);
        await tx.run(
          'INSERT INTO applied_commands (' +
            'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,' +
            'binding_hash,intent_hash,resource_type,resource_id,gateway_device_eui,actor_user_uuid,base_sync_version,operation' +
          ') VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING',
          [String(deliveryId), row.effect_key, row.device_eui, row.command_type, row.result,
            new Date().toISOString(), JSON.stringify(replay), 'edge', trusted.binding_hash,
            trusted.intent_hash, trusted.resource_type, trusted.resource_id,
            trusted.gateway_device_eui, trusted.actor_user_uuid, trusted.base_sync_version,
            trusted.operation]
        );
        await persistReplayAck(tx, row, deliveryId, false);
        return { handled: true, ack: replay };
      }
    } else {
      row = await tx.get(
        'SELECT * FROM applied_commands WHERE effect_key=? AND command_type=? ' +
          'ORDER BY applied_at,command_id LIMIT 1',
        [effectKey, type]
      );
    }
    if (!row) return notHandled();
    return replayDelivery(tx, row, envelope, false);
  })();
}

async function deduplicatePendingCommand(db, envelope, runtime) {
  const type = commandType(envelope);
  // A pre-WATERMARK payload used this generic node for soil-depth commands.
  // Consume that exact legacy shape through the same binding/hash-checked
  // transaction as the dedicated route, so a crash after the new module is
  // activated but before the new flows switch on cannot re-run the old raw
  // SQL path or bypass its replay protection.
  if (isExactLegacySoilDepthsPayload(envelope, runtime || {})) {
    return applyLegacySoilDepthsCommand(db, envelope, runtime || {});
  }
  if (isProtectedConfigurationCommand(type)) {
    throw commandError('protected_command_route_required',
      'WATERMARK protected commands must use the protected command route');
  }
  return db.transaction((tx) => deduplicatePendingCommandInTransaction(tx, envelope, runtime));
}

async function withProtectedCommandTransaction(db, envelope, runtime, mutation) {
  if (typeof mutation !== 'function') {
    throw commandError('malformed_command', 'protected command mutation callback is required');
  }
  return db.transaction(async (tx) => {
    const type = commandType(envelope);
    if (!isProtectedConfigurationCommand(type)) {
      throw commandError('malformed_command', 'protected transaction requires a WATERMARK command');
    }
    const context = protectedContext(envelope, runtime || {}, type);
    const duplicate = await deduplicatePendingCommandInTransaction(tx, envelope, runtime || {});
    if (duplicate.handled) return duplicate;
    const scoped = {
      tx,
      get: tx.get && tx.get.bind(tx),
      all: tx.all && tx.all.bind(tx),
      run: tx.run && tx.run.bind(tx),
      exec: tx.exec && tx.exec.bind(tx),
      context,
      terminalAck: (ack) => queueCommandAckInTransaction(tx, Object.assign({
        commandType: type,
        deviceEui: context.resource_id,
        gatewayDeviceEui: context.gateway_device_eui,
        actorUserUuid: context.actor_user_uuid,
        baseSyncVersion: context.base_sync_version,
        operation: context.operation,
        effectKey: envelope.payload.effect_key || envelope.payload.effectKey,
        payload: Object.assign({}, envelope.payload),
      }, ack || {}), Object.assign({}, runtime, { protected_context: context })),
    };
    return mutation(scoped);
  });
}

// Lifecycle adapters run the canonical membership/policy mutation and the
// terminal cloud ACK under one SQLite transaction.  Dedupe remains the first
// operation in the transaction; an adapter may therefore return a replay
// without reacquiring a writer or touching the resource.
async function withLifecycleCommandTransaction(db, envelope, runtime, mutation) {
  if (typeof mutation !== 'function') throw commandError('malformed_command', 'lifecycle command mutation callback is required');
  return db.transaction(async (tx) => {
    const duplicate = await deduplicatePendingCommandInTransaction(tx, envelope, runtime || {});
    if (duplicate.handled) return duplicate;
    const commandTypeValue = commandType(envelope);
    const payload = envelope.payload && typeof envelope.payload === 'object' ? envelope.payload : {};
    const scoped = {
      tx,
      get: tx.get && tx.get.bind(tx),
      all: tx.all && tx.all.bind(tx),
      run: tx.run && tx.run.bind(tx),
      exec: tx.exec && tx.exec.bind(tx),
      terminalAck: (ack) => queueCommandAckInTransaction(tx, Object.assign({
        commandId: envelope.commandId,
        eventUuid: envelope.eventUuid == null ? null : envelope.eventUuid,
        aggregateType: envelope.aggregateType == null ? null : envelope.aggregateType,
        aggregateKey: envelope.aggregateKey == null ? null : envelope.aggregateKey,
        commandType: commandTypeValue,
        effectKey: payload.effect_key || payload.effectKey || envelope.effectKey || null,
        deviceEui: payload.device_eui || payload.deviceEui || payload.devEui || runtime && runtime.gateway_device_eui || 'UNKNOWN',
        gatewayDeviceEui: runtime && runtime.gateway_device_eui || null,
      }, ack || {}), runtime || {}),
    };
    return mutation(scoped);
  });
}

// CONFLICT is a terminal wire result only for the four protected exact-base
// commands. Every other command type keeps main's mapping to
// FAILED_RETRYABLE, which the cloud treats as retryable.
function classifyAckResult(result, errorText, commandType) {
  if (['SUCCESS', 'APPLIED', 'ACKED'].includes(result)) return 'APPLIED';
  if (result === 'EXPIRED') return 'EXPIRED';
  if (['FAILED_RETRYABLE', 'RETRYABLE_ERROR'].includes(result)) return 'FAILED_RETRYABLE';
  if (['REJECTED_PERMANENT', 'NACKED'].includes(result)) return result;
  if (result === 'CONFLICT' && isProtectedConfigurationCommand(String(commandType || '').trim().toUpperCase())) {
    return 'CONFLICT';
  }
  if (result === 'FAILED') {
    const detail = String(errorText || '').toLowerCase();
    if (detail.includes('invalid') || detail.includes('unsupported') ||
        detail.includes('missing valve deveui') || detail.includes('missing sensor deveui')) {
      return 'REJECTED_PERMANENT';
    }
  }
  return 'FAILED_RETRYABLE';
}

function queueCommandId(raw) {
  const value = raw && raw.commandId;
  if (Number.isSafeInteger(value) && value > 0) return { stored: String(value), ack: value };
  const text = String(value == null ? '' : value).trim();
  if (!text) throw commandError('invalid_command_id', 'Command ACK requires commandId');
  if (/^\d+$/.test(text)) {
    const numeric = Number(text);
    if (Number.isSafeInteger(numeric) && numeric > 0) return { stored: text, ack: numeric };
  }
  return { stored: text, ack: text };
}

// F93 (2026-09-17): the cloud's CommandAckEntry.commandId is a Long -- a
// command that never came from the cloud (a manual GUI/harness valve action,
// queued through this same pipeline for its local ledger bookkeeping) mints
// its commandId as a UUID on the edge (write-strega-expectation's
// crypto.randomUUID() fallback / the manual-valve command builders), never a
// cloud-issued integer. queueCommandId() already tells the two apart: `.ack`
// is a number only when the raw commandId was itself numeric or an all-digit
// string (i.e. cloud-issued). Silvan's command_ack_outbox row 1 carried a
// UUID commandId, so the cloud answered every delivery attempt with HTTP 400
// (Cannot deserialize a String into java.lang.Long) and
// command-ack-mark-delivered classified every non-2xx as a transport
// failure, retrying the SAME batch every 30s forever and blocking every
// later ack behind it.
function isCloudOriginatedCommandId(queuedCommandId) {
  return typeof queuedCommandId.ack === 'number';
}

async function queueCommandAckInTransaction(tx, rawAck, runtime) {
  const ack = object(rawAck, 'Command ACK');
  const commandId = queueCommandId(ack);
  const cloudOriginated = isCloudOriginatedCommandId(commandId);
  const incomingResult = String(ack.result || ack.status || '').trim().toUpperCase();
  const errorText = ack.error == null ? '' : String(ack.error);
  const ackType = String(ack.commandType || '').trim().toUpperCase();
  const result = classifyAckResult(incomingResult, errorText, ackType);
  const terminal = ['APPLIED', 'REJECTED_PERMANENT', 'NACKED', 'EXPIRED'].includes(result) ||
    (result === 'CONFLICT' && isProtectedConfigurationCommand(ackType));
  const appliedAt = String(ack.timestamp || ack.appliedAt || new Date().toISOString());
  const duplicate = ack.duplicate === true || String(ack.duplicate || '').toLowerCase() === 'true';
  const syncVersionCandidate = ack.appliedSyncVersion == null
    ? null
    : Number(ack.appliedSyncVersion);
  const appliedSyncVersion = Number.isSafeInteger(syncVersionCandidate) && syncVersionCandidate >= 0
    ? syncVersionCandidate
    : null;
  const requestedSyncVersionCandidate = ack.requestedSyncVersion == null
    ? ack.requested_sync_version
    : ack.requestedSyncVersion;
  const requestedSyncVersionNumber = Number(requestedSyncVersionCandidate);
  const requestedSyncVersion = Number.isSafeInteger(requestedSyncVersionNumber) && requestedSyncVersionNumber >= 0
    ? requestedSyncVersionNumber
    : appliedSyncVersion;
  const protectedAck = isProtectedConfigurationCommand(ackType);
  let trusted = null;
  if (protectedAck) {
    const suppliedContext = (runtime && (runtime.protected_context || runtime.protectedContext)) || ack.protected_context || {};
    const payload = ack.payload && typeof ack.payload === 'object' ? { ...ack.payload } : {
      effect_key: ack.effectKey || ack.effect_key,
      device_eui: ack.deviceEui || ack.devEui,
      gateway_device_eui: ack.gatewayDeviceEui || ack.gateway_device_eui,
      actor_user_uuid: ack.actorUserUuid || ack.actor_user_uuid,
      base_sync_version: ack.baseSyncVersion == null ? ack.base_sync_version : ack.baseSyncVersion,
      operation: ack.operation,
    };
    trusted = protectedContext({
      commandId: commandId.ack,
      commandType: ackType,
      effectKey: payload.effect_key,
      payload,
      protected_context: suppliedContext,
    }, runtime || {}, ackType);
  }
  const initial = {
    commandId: commandId.ack,
    eventUuid: ack.eventUuid == null ? null : ack.eventUuid,
    aggregateType: ack.aggregateType == null ? null : ack.aggregateType,
    aggregateKey: ack.aggregateKey == null ? null : ack.aggregateKey,
    commandType: String(ack.commandType || '').trim().toUpperCase() || null,
    status: replayStatus(result),
    result,
    appliedAt,
    requestedSyncVersion,
    appliedSyncVersion,
    duplicate,
    reason: errorText || ack.reason || null,
    detail: errorText || ack.reason || null,
  };
  // S6: an UNCLAIM_DEVICE ACK carries the AUTH-09 valve cleanup outcome (osi-irrigation-policy
  // unclaimValveCleanup). Stored with the terminal result, so a replay reports it too.
  if (ack.valveCleanup != null && typeof ack.valveCleanup === 'object') initial.valveCleanup = ack.valveCleanup;
  if (terminal) {
    const existing = await tx.get(
      'SELECT * FROM applied_commands WHERE command_id=? LIMIT 1',
      [commandId.stored]
    );
    const storedProtected = existing && (isProtectedConfigurationCommand(String(existing.command_type || '').toUpperCase()) ||
      existing.binding_hash != null || existing.intent_hash != null);
    if (existing && (storedProtected || trusted)) {
      if (!trusted || ackType !== String(existing.command_type || '').toUpperCase() ||
          !protectedBindingMatches(existing, trusted)) {
        throw commandError('protected_command_conflict', 'WATERMARK terminal ACK binding conflicts with the terminal ledger');
      }
      // A local commandId never queues a cloud ack (see isCloudOriginatedCommandId
      // above) -- not even on replay. replayAck() is the pure, DB-write-free half of
      // persistReplayAck() and reproduces the exact same returned shape.
      if (!cloudOriginated) return replayAck(existing, commandId.ack, true);
      return persistReplayAck(tx, existing, commandId.ack, true);
    }
    if (existing) {
      if (!cloudOriginated) return replayAck(existing, commandId.ack, true);
      return persistReplayAck(tx, existing, commandId.ack, true);
    }
    if (trusted) {
      await tx.run(
        'INSERT INTO applied_commands (' +
          'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,' +
          'binding_hash,intent_hash,resource_type,resource_id,gateway_device_eui,actor_user_uuid,base_sync_version,operation' +
        ') VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING',
        [commandId.stored, String(ack.effectKey || ack.effect_key || '').trim() || null,
          String(ack.deviceEui || ack.devEui || '').trim().toUpperCase() || 'UNKNOWN',
          String(ack.commandType || '').trim().toUpperCase() || 'UNKNOWN', result, appliedAt,
          JSON.stringify(initial), 'edge', trusted.binding_hash, trusted.intent_hash,
          trusted.resource_type, trusted.resource_id, trusted.gateway_device_eui,
          trusted.actor_user_uuid, trusted.base_sync_version, trusted.operation]
      );
    } else {
      await tx.run(
        'INSERT INTO applied_commands (' +
          'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator' +
        ') VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING',
        [commandId.stored, String(ack.effectKey || ack.effect_key || '').trim() || null,
          String(ack.deviceEui || ack.devEui || '').trim().toUpperCase() || 'UNKNOWN',
          String(ack.commandType || '').trim().toUpperCase() || 'UNKNOWN', result, appliedAt,
          JSON.stringify(initial), 'edge']
      );
    }
    const hooks = runtime && runtime.lifecycle_hooks;
    if (hooks && typeof hooks.afterCommandLedger === 'function') {
      await hooks.afterCommandLedger(initial);
    }
  }
  if (protectedAck || !terminal) {
    const existing = await tx.get(
      'SELECT * FROM applied_commands WHERE command_id=? LIMIT 1',
      [commandId.stored]
    );
    const storedProtected = existing &&
      (isProtectedConfigurationCommand(String(existing.command_type || '').toUpperCase()) ||
       existing.binding_hash != null || existing.intent_hash != null);
    if (existing && (storedProtected || trusted)) {
      if (!trusted || ackType !== String(existing.command_type || '').toUpperCase() ||
          !protectedBindingMatches(existing, trusted)) {
        throw commandError('protected_command_conflict', 'WATERMARK ACK binding conflicts with the terminal ledger');
      }
      if (!cloudOriginated) return replayAck(existing, commandId.ack, true);
      return persistReplayAck(tx, existing, commandId.ack, true);
    }
  }
  // A local action keeps its local ledger entry (the applied_commands write
    // above, when terminal) but must never produce a command_ack_outbox row:
    // the cloud has no way to accept a delivery whose commandId it cannot
    // parse as a Long, and queueing it anyway is exactly the F93 poison.
    if (!cloudOriginated) return initial;
    await tx.run(
      'DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL',
      [commandId.stored]
    );
    await tx.run(
      'INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
      [commandId.stored, JSON.stringify(initial), new Date().toISOString()]
    );
  return initial;
}

// S6 follow-up: a terminal ACK whose facts are only known after the commit (the unclaim's
// in-flight cancel runs after the detach commits, under the valve writer) is amended: the stored
// result_detail, and the outbox row that has not been delivered yet. When the commit-time row was
// already delivered, the amended ACK is queued as a new row for the same cloud command, which
// the cloud accepts as a more final unclaim cleanup (osi-server c215e2a3c). Only fact fields
// change; the result, identity and replay fields are fixed at the commit.
const AMENDABLE_ACK_FIELDS = new Set(['reason', 'detail', 'valveCleanup']);

async function amendTerminalAck(db, rawCommandId, patch) {
  const fields = Object.keys(patch || {});
  const refused = fields.filter((field) => !AMENDABLE_ACK_FIELDS.has(field));
  if (refused.length) throw commandError('invalid_ack_amendment', 'cannot amend ACK fields: ' + refused.join(', '));
  const commandId = queueCommandId({ commandId: rawCommandId });
  return db.transaction(async (tx) => {
    const row = await tx.get('SELECT result_detail FROM applied_commands WHERE command_id=? LIMIT 1', [commandId.stored]);
    if (!row) return null;
    const next = Object.assign({}, parsedResultDetail(row), patch);
    const json = JSON.stringify(next);
    await tx.run('UPDATE applied_commands SET result_detail=? WHERE command_id=?', [json, commandId.stored]);
    const pending = await tx.get('SELECT id FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL LIMIT 1', [commandId.stored]);
    if (pending) {
      await tx.run('UPDATE command_ack_outbox SET payload_json=? WHERE command_id=? AND delivered_at IS NULL', [json, commandId.stored]);
    } else if (isCloudOriginatedCommandId(commandId)) {
      const delivered = await tx.get('SELECT id FROM command_ack_outbox WHERE command_id=? LIMIT 1', [commandId.stored]);
      if (delivered) await tx.run('INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)', [commandId.stored, json, new Date().toISOString()]);
    }
    return next;
  });
}

async function queueCommandAck(db, rawAck, runtime) {
  return db.transaction((tx) => queueCommandAckInTransaction(tx, rawAck, runtime));
}

async function withLegacySoilDepthsTransaction(db, envelope, runtime, mutation) {
  if (!isExactLegacySoilDepthsPayload(envelope, runtime)) {
    throw commandError('legacy_command_mismatch', 'legacy soil-depth payload is not exact');
  }
  return db.transaction(async (tx) => {
    const deliveryId = deliveryCommandId(envelope);
    const payload = envelope.payload;
    const effectiveVersion = legacyEffectiveVersion(envelope);
    const legacyAckVersion = Number(envelope.appliedSyncVersion || payload.syncVersion || 0) || null;
    const hash = legacyPayloadHash(payload, effectiveVersion, legacyAckVersion);
    const existing = await tx.get('SELECT * FROM applied_commands WHERE command_id=? LIMIT 1', [String(deliveryId)]);
    if (existing) {
      const currentBinding = await tx.get('SELECT gateway_device_eui FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL', [String(payload.deviceEui).trim().toUpperCase()]);
      if (!currentBinding || String(currentBinding.gateway_device_eui || '').trim().toUpperCase() !== String(payload.gatewayDeviceEui).trim().toUpperCase()) {
        throw commandError('watermark_command_conflict', 'legacy command device binding conflicts with current edge state');
      }
      const facts = parsedResultDetail(existing);
      const protectedMetadata = [
        'binding_hash', 'intent_hash', 'resource_type', 'resource_id',
        'actor_user_uuid', 'base_sync_version', 'operation', 'effect_key',
      ];
      const storedGateway = String(existing.gateway_device_eui || '').trim().toUpperCase();
      const legacyRow = existing.command_type === 'UPSERT_DEVICE_SOIL_DEPTHS' &&
        protectedMetadata.every((column) => existing[column] == null) &&
        (!storedGateway || storedGateway === String(payload.gatewayDeviceEui).trim().toUpperCase());
      if (!legacyRow || facts.legacyPayloadHash !== hash) {
        throw commandError('watermark_command_conflict', 'legacy command replay binding conflicts with the terminal ledger');
      }
      const ack = Object.assign({}, facts);
      delete ack.legacyPayloadHash;
      await tx.run('DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL', [String(deliveryId)]);
      await tx.run('INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
        [String(deliveryId), JSON.stringify(ack), new Date().toISOString()]);
      return { handled: true, ack };
    }
    let result;
    try {
      const boundDevice = await tx.get('SELECT gateway_device_eui FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL', [String(payload.deviceEui).trim().toUpperCase()]);
      if (!boundDevice || String(boundDevice.gateway_device_eui || '').trim().toUpperCase() !== String(payload.gatewayDeviceEui).trim().toUpperCase()) {
        throw commandError('watermark_command_conflict', 'legacy command device binding conflicts with current edge state');
      }
      result = await mutation({ tx, payload, effectiveVersion });
    } catch (error) {
      if (!error || error.code !== 'watermark_command_conflict') throw error;
      const ack = {
        commandId: deliveryId,
        commandType: 'UPSERT_DEVICE_SOIL_DEPTHS',
        status: 'CONFLICT',
        result: 'CONFLICT',
        reason: 'binding_conflict',
        detail: 'binding_conflict',
        appliedSyncVersion: null,
        duplicate: false,
      };
      const initial = Object.assign({}, ack, { legacyPayloadHash: hash });
      await tx.run(
        'INSERT INTO applied_commands (command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator) VALUES (?,?,?,?,?,?,?,?)',
        [String(deliveryId), null, String(payload.deviceEui).trim().toUpperCase(), 'UPSERT_DEVICE_SOIL_DEPTHS', 'CONFLICT', new Date().toISOString(), JSON.stringify(initial), 'edge']
      );
      await tx.run('INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
        [String(deliveryId), JSON.stringify(ack), new Date().toISOString()]);
      return { handled: true, ack };
    }
    const ack = Object.assign({
      commandId: deliveryId,
      commandType: 'UPSERT_DEVICE_SOIL_DEPTHS',
      status: 'ACKED',
      result: 'APPLIED',
      reason: null,
      detail: null,
      appliedSyncVersion: legacyAckVersion,
      duplicate: false,
    }, result.ack || {});
    const initial = Object.assign({}, ack, { legacyPayloadHash: hash });
    await tx.run(
      'INSERT INTO applied_commands (command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator) VALUES (?,?,?,?,?,?,?,?)',
      [String(deliveryId), null, String(payload.deviceEui).trim().toUpperCase(), 'UPSERT_DEVICE_SOIL_DEPTHS', 'APPLIED', new Date().toISOString(), JSON.stringify(initial), 'edge']
    );
    await tx.run('INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
      [String(deliveryId), JSON.stringify(ack), new Date().toISOString()]);
    return { handled: true, ack };
  });
}

async function applyLegacySoilDepthsCommand(db, envelope, runtime = {}) {
  if (!isExactLegacySoilDepthsPayload(envelope, runtime)) return { handled: false };
  const payload = envelope.payload;
  const gateway = String(runtime.gateway_device_eui || '').trim().toUpperCase();
  try {
    return await withLegacySoilDepthsTransaction(db, envelope, runtime, async ({ tx, effectiveVersion }) => {
      const device = await tx.get(
        'SELECT deveui,gateway_device_eui,sync_version FROM devices WHERE UPPER(deveui)=? AND deleted_at IS NULL',
        [String(payload.deviceEui).trim().toUpperCase()]
      );
      if (!device || String(device.gateway_device_eui || '').trim().toUpperCase() !== gateway) {
        throw commandError('watermark_command_conflict', 'legacy soil-depth device binding mismatch');
      }
      const depths = Object.keys(payload.soilMoistureProbeDepthsJson).sort().reduce((out, rawKey) => {
        const key = String(rawKey).trim().toLowerCase();
        const value = payload.soilMoistureProbeDepthsJson[rawKey];
        if (!key || value === null || value === undefined || value === 0 ||
            !Number.isInteger(value) || value < 0 || value > 1000) return out;
        out[key] = value;
        return out;
      }, {});
      await tx.run(
        "UPDATE devices SET soil_moisture_probe_depths_json=?, soil_moisture_probe_depths_configured=?, sync_version=?, updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE UPPER(deveui)=? AND UPPER(gateway_device_eui)=? AND deleted_at IS NULL",
        [JSON.stringify(depths), payload.soilMoistureProbeDepthsConfigured ? 1 : 0, effectiveVersion,
          String(payload.deviceEui).trim().toUpperCase(), gateway]
      );
      const updated = await tx.get(
        'SELECT sync_version FROM devices WHERE UPPER(deveui)=? AND UPPER(gateway_device_eui)=? AND deleted_at IS NULL',
        [String(payload.deviceEui).trim().toUpperCase(), gateway]
      );
      if (!updated || Number(updated.sync_version) !== effectiveVersion) {
        throw commandError('watermark_command_conflict', 'legacy soil-depth update did not affect exactly one current device');
      }
      return { appliedSyncVersion: effectiveVersion };
    });
  } catch (error) {
    if (error && error.code === 'watermark_command_conflict') {
      return { handled: true, ack: {
        commandId: envelope.commandId,
        commandType: 'UPSERT_DEVICE_SOIL_DEPTHS',
        status: 'CONFLICT',
        result: 'CONFLICT',
        reason: 'binding_conflict',
        detail: 'binding_conflict',
        appliedSyncVersion: null,
        duplicate: false,
      } };
    }
    throw error;
  }
}

// Protected semantic validation can fail before protectedContext() has enough
// trusted material to build a binding hash. Persist that terminal conflict or
// permanent rejection without rewriting an existing command row. The durable
// outbox record is still required so the cloud receives the decision.
async function recordProtectedDecision(db, envelope, result, reason) {
  return db.transaction(async (tx) => {
    const type = commandType(envelope);
    if (!isProtectedConfigurationCommand(type)) {
      throw commandError('malformed_command', 'protected decision requires a WATERMARK command');
    }
    const delivery = deliveryCommandId(envelope);
    const payload = envelope && envelope.payload && typeof envelope.payload === 'object'
      ? envelope.payload : {};
    const commandId = delivery;
    const storedId = String(commandId);
    const existing = await tx.get(
      'SELECT command_id FROM applied_commands WHERE command_id=? LIMIT 1',
      [storedId]
    );
    const ack = {
      commandId,
      commandType: type,
      status: result === 'CONFLICT' ? 'CONFLICT' : 'NACKED',
      result,
      reason: reason || (result === 'CONFLICT' ? 'binding_conflict' : 'rejected'),
      detail: reason || (result === 'CONFLICT' ? 'binding_conflict' : 'rejected'),
      appliedSyncVersion: null,
      duplicate: false,
    };
    if (!existing) {
      await tx.run(
        'INSERT INTO applied_commands (' +
          'command_id,effect_key,device_eui,command_type,result,applied_at,result_detail,originator,' +
          'binding_hash,intent_hash,resource_type,resource_id,gateway_device_eui,actor_user_uuid,base_sync_version,operation' +
        ') VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(command_id) DO NOTHING',
        [storedId, String(envelope.effectKey || payload.effect_key || payload.effectKey || '').trim() || null,
          String(payload.device_eui || payload.deviceEui || '').trim().toUpperCase() || 'UNKNOWN',
          type, result, new Date().toISOString(), JSON.stringify(ack), 'edge',
          null, null, null, null, null, null, null, null]
      );
    }
    // A changed binding for an already-terminal delivery is rejected, but it
    // must not overwrite the original terminal result or its durable ACK.
    // The existing row is the evidence for the command that actually ran;
    // only a first terminal decision creates a durable record.
    if (!existing) {
      await tx.run('DELETE FROM command_ack_outbox WHERE command_id=? AND delivered_at IS NULL', [storedId]);
      await tx.run(
        'INSERT INTO command_ack_outbox(command_id,payload_json,created_at) VALUES (?,?,?)',
        [storedId, JSON.stringify(ack), new Date().toISOString()]
      );
    }
    return { handled: true, ack };
  });
}

module.exports = {
  deduplicatePendingCommand,
  withProtectedCommandTransaction,
  withLifecycleCommandTransaction,
  queueCommandAck,
  amendTerminalAck,
  recordProtectedDecision,
  isExactLegacySoilDepthsPayload,
  withLegacySoilDepthsTransaction,
  applyLegacySoilDepthsCommand,
  classifyAckResult,
  validEffectBinding,
};
