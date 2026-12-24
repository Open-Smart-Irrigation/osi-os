'use strict';
// Loopback stand-in for the osi-server REST API that the gateway's cloud
// timers call. It runs inside the recorder, so the Node-RED oracle and the
// command backend talk to the same code. A step scripts its answers in order.
// A request is captured when it starts. A request nobody scripted, one whose
// body never ends and a scripted answer nobody asked for are kept as problems
// until the run is over, between steps and during shutdown too.
//
// Scenario:  "cloudHttp": true      starts the stand-in for the run
//            {{cloudHttp}}          its base URL, in any sent string
// Step:      "cloudHttp": [ANSWER]  the requests this step must cause
// ANSWER:    { route, status, body }    a JSON answer (no body: empty)
//            { route, drop: true }      reset the connection after the whole
//                                       request arrived (accepted, answer lost)
//            { route, hang: true }      never answer; the client's timeout ends it
//            delayMs                    wait this long before any of these
//            "batchId": "{{batchId}}"   in a batches body: the id of the request
//            hypothetical: "WHY"        simulated peer state osi-server 059232c7
//                                       (implemented() == true) does not send:
//                                       events 200 with [] or no capabilities,
//                                       conditional 200 with no capabilities, or
//                                       conditional 503 to absent/null capabilities
//
// Response shapes come from osi-server main at 059232c7, paths below
// backend/src/main/java/org/osi/server/:
//   pending  200  sync/EdgeSyncController.java:291-307 (protocol 2: 302-304),
//                 sync/EdgeSyncService.java:4008 (batch), 3920-3935 (command);
//                 batch built at 997-1014; lease of 300 s
//                 command/CommandLeaseService.java:92-93,120-136,204-213, only for
//                 a command that has not expired (DeviceCommandRepository.java:
//                 255-258,301-304)
//            403  sync/EdgeSyncController.java:299-301, empty body
//            payload of an open: valve/ValveCommandController.java:109-126,
//                 command/CommandService.java:369-373 and 445-458 (effect key,
//                 five-minute expiry: 90), 1848-1854 (commandType); of a zone
//                 location: zonemutation/IrrigationZoneController.java:1277-1307
//   acks     200  command/CommandAckController.java:273-370,
//                 command/CommandAckResponse.java:7-20; statuses
//                 command/CommandService.java:835-940 and
//                 command/CommandAckController.java:297-359; processed and
//                 succeeded 290 and 361-365
//            403  command/CommandAckController.java:281-283, empty body
//   events   200  sync/EdgeSyncController.java:207-235 (protocol 2: 223-227,
//                 results + supportedSyncCapabilities from
//                 ConditionalIrrigationCapabilityProvider.java:17-19, always
//                 ["conditional_irrigation_v1"] because implemented() is true),
//                 sync/SyncEventBatchResponse.java:5,
//                 sync/SyncEventResult.java:5-68 (every field always present)
//                 reasons sync/SyncEventTxExecutor.java:432-662 (stale 517-524,
//                 parent_missing 494 and 594), codes and classes
//                 sync/SyncRejectionPolicy.java:12-22
//            400  sync/EdgeSyncController.java:217-221, batch_too_large
//            403  sync/EdgeSyncController.java:214-216, empty body
//            429  security/RateLimitFilter.java:29-30,127
//   conditional   sync/EdgeSyncController.java:114-126: 503 with an error body
//                 when !implemented() or when a present (non-null) `capabilities`
//                 list omits conditional_irrigation_v1 (EdgeSyncService.java:
//                 3518-3526, ConditionalIrrigationCapabilityProvider.java:17-23);
//                 absent or null `capabilities` is accepted. Protocol-2 200 replies
//                 always list conditional_irrigation_v1; shares the 429 bucket
//                 (security/RateLimitFilter.java:29-30,127)
//   bootstrap 200 sync/EdgeSyncController.java:168-204; every sent item is applied
//                 or rejected: sync/EdgeSyncService.java:277-523, 628-652 (item),
//                 736 (tombstone); rejected item 3566-3587, migration 3899-3917
//            400  sync/EdgeSyncController.java:135-139
//            403  sync/EdgeSyncController.java:142-144,164,186,199, empty body
//   bootstrapConditional   sync/EdgeSyncController.java:95-105: 503 unless
//                 gatewayIdentity.syncCapabilities lists the capability, else as
//                 bootstrap, whose answer always lists it
//   batches  200  sync/EdgeSyncController.java:245, sync/history/
//                 HistoryBatchResponse.java:5-50, built in sync/history/
//                 EdgeHistoryIngestService.java:319-336; results and the acked
//                 prefix 97-213, a refused batch 312-317, retry 259-297,
//                 the order of the rows 104-108 and 343-368;
//                 DUPLICATE and UPDATED HistoryRowTxExecutor.java:53-57,82
//            403  sync/EdgeSyncController.java:242-244, empty body
//   manifests 200 sync/EdgeSyncController.java:256, sync/history/
//                 HistoryManifestResponse.java:5-20, built in sync/history/
//                 HistoryManifestIngestService.java:59-63,80-114,137-141
//            403  sync/EdgeSyncController.java:253-255, empty body
//   refresh  200  user/AuthController.java:217-220, record 351
//            401  user/AuthController.java:117,128,144,155,200-201,214-215, and
//            403  160-183,190,200-201,206,214-215; both with an empty body
//            429  security/RateLimitFilter.java:87,124-126
//   support  202  workrequest/UnlinkedWorkRequestController.java:174,205-255
//            200  174-190, a duplicate; 429 148-152 and 191; 403 193-195;
//            400  109-112, 155-166, 201-203; states workrequest/
//                 WorkRequestIntakeService.java:186,194,226 and 333-353
//   A sync token  security/JwtTokenProvider.java:95-101,263-273; seven days by
//                 default (47), configurable, so its dates may be any
//   any      400  config/GlobalExceptionHandler.java:47-54, malformed JSON
//                 (not refresh or support: they bind no JSON body)
//            500  config/GlobalExceptionHandler.java:201-208
//            502/503/504  not osi-server: a proxy in front of it, empty body
// Not scripted by any scenario, so refused here until one needs it: the
// calibration lookup (chameleon/ChameleonCalibrationsController.java:35-60).
const crypto = require('node:crypto'), fs = require('node:fs'), http = require('node:http'), os = require('node:os');
const TIMERS = require('../timers.json');

const COMMAND = ['commandId', 'eventUuid', 'commandType', 'aggregateType', 'aggregateKey', 'appliedSyncVersion', 'actorUserUuid',
  'payload', 'effectKey', 'expiresAt', 'createdAt', 'leaseGrantedAt', 'leaseExpiresAt', 'leasedToGateway', 'status'];
const ACK_RESULT = ['commandId', 'status', 'error', 'terminal', 'leasedAgain'];
const EVENT_RESULT = ['eventUuid', 'status', 'retryable', 'reason', 'resourceType', 'resourceId', 'appliedSyncVersion', 'rejectionCode', 'rejectionClass'];

// status -> [terminal, leasedAgain, counted as succeeded]
const ACK_STATUS = { UNKNOWN: [true, false, false], PENDING: [false, true, false], NOT_EXPOSED: [false, true, false], LIFECYCLE_UNRESOLVED: [false, true, false] };
for (const s of ['ACKED', 'NACKED', 'FAILED', 'EXPIRED', 'CONFLICT']) ACK_STATUS[s] = [true, false, true];
for (const s of ['STALE', 'LEASE_MISMATCH', 'OWNERSHIP_DENIED', 'CORRELATION_MISMATCH', 'UNKNOWN_RESULT']) ACK_STATUS[s] = [false, false, false];
const REJECTION = { ownership_precondition_missing: 'REPAIRABLE', parent_missing: 'RETRYABLE' };
for (const code of ['ownership_mismatch', 'missing_event_uuid', 'unknown_op', 'invalid_payload', 'integrity_violation', 'stale_sync_version',
  'equal_version_payload_conflict', 'irrigation_event_identity_collision']) REJECTION[code] = 'PERMANENT';
const FIVE_MINUTES = 300000; // the lease, and the life of a physical action

function commandOk(c) {
  const created = Date.parse(c.createdAt), granted = Date.parse(c.leaseGrantedAt), expires = Date.parse(c.expiresAt);
  return Number.isInteger(c.commandId) && c.status === 'LEASED' && !!c.payload && c.payload.commandType === c.commandType
    && created <= granted && Date.parse(c.leaseExpiresAt) - granted === FIVE_MINUTES
    && (c.expiresAt === null || expires > granted)
    && (c.payload.expires_at === undefined || (c.payload.expires_at === c.expiresAt && expires - created === FIVE_MINUTES));
}

function acksOk(b) {
  const known = b.results.every((r) => {
    const s = Object.hasOwn(ACK_STATUS, r.status) && ACK_STATUS[r.status];
    return s && r.terminal === s[0] && r.leasedAgain === s[1];
  });
  return known && b.processed === b.results.length && b.succeeded === b.results.filter((r) => ACK_STATUS[r.status][2]).length;
}

function eventOk(r) {
  if (r.retryable !== (r.status === 'RETRYABLE_ERROR')) return false;
  if (r.status === 'REJECTED' ? !Object.hasOwn(REJECTION, r.rejectionCode) || REJECTION[r.rejectionCode] !== r.rejectionClass
    : r.rejectionCode !== null || r.rejectionClass !== null) return false;
  if (r.status === 'APPLIED') return r.reason === null;
  return ['DUPLICATE', 'REJECTED', 'RETRYABLE_ERROR'].includes(r.status) && r.resourceType === null && r.resourceId === null && r.appliedSyncVersion === null;
}

// The claims of a sync token osi-server signed, or null.
function syncClaims(token) {
  const parts = typeof token === 'string' && /^[\w-]+\.[\w-]+\.[\w-]+$/.test(token) ? token.split('.') : [];
  try {
    const c = JSON.parse(Buffer.from(parts[1], 'base64url'));
    return hasKeys(c, ['sub', 'iat', 'exp', 'token_use', 'user_id', 'gateway_device_eui', 'capability_report_version'])
      && typeof c.sub === 'string' && c.token_use === 'sync' && EUI.test(c.gateway_device_eui)
      && [c.iat, c.exp, c.user_id, c.capability_report_version].every(Number.isInteger) && c.iat < c.exp ? c : null;
  } catch { return null; }
}
const EUI = /^[0-9A-F]{16}$/;
const issues = (b) => { const c = syncClaims(b.token); return !!c && b.syncTokenExpiresAt === c.exp * 1000; };

// Every list of a bootstrap request that osi-server walks item by item.
const BOOTSTRAP_LISTS = ['users', 'zones', 'irrigationPolicies', 'schedules', 'devices', 'watermark_calibrations', 'valve_schedules', 'valve_settings',
  'valve_actuations', 'irrigation_policy_runtime', 'irrigation_policy_valve_runtime', 'irrigation_policy_decisions', 'sensorData', 'dendroReadings',
  'chameleonReadings', 'dendroDaily', 'zoneRecommendations', 'zoneEnvironments', 'zoneAgronomy', 'gatewayLocations', 'irrigationEvents'];
function rejectedItemOk(r) {
  const coded = Object.hasOwn(REJECTION, r.reason);
  return r.rejectionCode === (coded ? r.reason : null) && r.rejectionClass === (coded ? REJECTION[r.reason] : null);
}
function bootstrapOk(b) {
  const m = b.gatewayMigration;
  return b.success === true && Number.isInteger(b.applied) && b.applied >= 0 && rows(b.rejected, ['type', 'key', 'reason', 'rejectionCode', 'rejectionClass'])
    && b.rejected.every(rejectedItemOk) && b.skipped === b.rejected.length
    && hasKeys(m, ['migrated', 'previousGatewayDeviceEuis', 'currentGatewayDeviceEui']) && EUI.test(m.currentGatewayDeviceEui)
    && Array.isArray(m.previousGatewayDeviceEuis) && m.migrated === m.previousGatewayDeviceEuis.length > 0
    && issues(b) && syncClaims(b.token).gateway_device_eui === m.currentGatewayDeviceEui
    && JSON.stringify(b.supportedSyncCapabilities) === '["conditional_irrigation_v1"]';
}
// "No row lost" on the server's side: each item sent is applied or rejected.
function bootstrapFits(b, request) {
  if (b.gatewayMigration.currentGatewayDeviceEui !== request?.gatewayDeviceEui) return 'a bootstrap of another gateway';
  const sent = BOOTSTRAP_LISTS.reduce((n, k) => n + (request[k]?.length || 0), 0);
  return b.applied + b.rejected.length !== sent && `${b.applied} applied and ${b.rejected.length} rejected items to a bootstrap with ${sent}`;
}

// What osi-server's own reading of a v1 device_data row says about it: null (it
// can be stored), or the result it must get. Columns DeviceDataHistoryMapper.java
// :36-44, encoding HistoryColumnEncoder.java:35-100, hash HistoryHashV1.java:25-34,
// outcomes EdgeHistoryIngestService.java:110-160.
const DEVICE_DATA = { id: 'INTEGER', deveui: 'TEXT', recorded_at: 'TIMESTAMP', swt_1: 'REAL', swt_2: 'REAL', dendro_valid: 'BOOLEAN' };
const INSTANT = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]\d\d:\d\d)$/;
const ENCODE = {
  TEXT: String,
  INTEGER: (v) => (Number.isInteger(v) || /^-?\d+$/.test(String(v).trim()) ? String(BigInt(typeof v === 'string' ? v.trim() : v)) : undefined),
  TIMESTAMP: (v) => (INSTANT.test(v) && !Number.isNaN(Date.parse(v)) ? new Date(v).toISOString() : undefined),
  REAL: (v) => { const b = Buffer.alloc(8); b.writeDoubleBE(Number(v) + 0); return Number.isFinite(Number(v)) ? b.toString('hex') : undefined; },
  BOOLEAN: (v) => ({ 0: false, 1: true, false: false, true: true })[typeof v === 'number' ? Math.trunc(v) : String(v).trim().toLowerCase()],
};
function rowFault(row) {
  const columns = [];
  for (const [name, type] of Object.entries(DEVICE_DATA)) {
    const v = row.payload?.[name] ?? null, encoded = v === null ? null : ENCODE[type](v);
    if (encoded === undefined) return ['QUARANTINED', `invalid ${type} ${v}`];
    columns.push([name, type, encoded]);
  }
  const hash = crypto.createHash('sha256').update(JSON.stringify({ hashVersion: 1, tableName: 'device_data', historyKey: row.historyKey, columns })).digest('hex');
  return hash === row.payloadHash ? null : ['REJECTED_PERMANENT', 'hash_mismatch'];
}
// The first row that is not after the one before it (EdgeHistoryIngestService.java
// :343-368): by the whole number that ends both keys, else by the keys' text.
function outOfOrder(keys) {
  const id = (key) => { const m = /\|([+-]?\d+)$/.exec(key), n = m && BigInt(m[1]); return m && n === BigInt.asIntN(64, n) ? n : null; };
  return keys.find((key, i) => i > 0 && (id(key) !== null && id(keys[i - 1]) !== null ? id(key) <= id(keys[i - 1]) : key <= keys[i - 1]));
}

const ACCEPTED = ['APPLIED', 'UPDATED', 'DUPLICATE', 'QUARANTINED'];
const STOPPED = ['REJECTED_PERMANENT', 'RETRYABLE_ERROR'];
const ORDER_FAULT = 'out_of_order_history_key';
function batchOk(b) {
  const accepted = b.results.filter((r) => ACCEPTED.includes(r.status)), last = accepted.at(-1)?.historyKey ?? null;
  const ids = accepted.map((r) => /\|(\d+)$/.exec(r.historyKey)?.[1]).filter(Boolean);
  const reasonOk = (r) => (r.status === 'APPLIED' ? r.reason === (b.phase === 'shadow' ? 'shadow_only' : null)
    : r.status === 'UPDATED' ? r.reason === null : r.status === 'DUPLICATE' ? [null, 'superseded_by_hash_v2'].includes(r.reason)
      // A storage failure is named by its Java class. The refusals of a whole batch
      // (312-317) need a version, table or phase no gateway sends.
      : r.status === 'RETRYABLE_ERROR' ? /^[A-Z]\w+$/.test(r.reason)
        : r.status === 'REJECTED_PERMANENT' ? ['hash_mismatch', ORDER_FAULT].includes(r.reason)
          : ['ownership_denied', 'retry_exhausted'].includes(r.reason) || /^invalid [A-Z]+ /.test(r.reason));
  return b.batchId === BATCH_ID && b.recommendedBatchSize === 500 && b.minIntervalMs === 30000 && b.durableMirrorConfirmed === true
    && b.results.every((r, i) => reasonOk(r) && (ACCEPTED.includes(r.status) || (STOPPED.includes(r.status) && i === b.results.length - 1))
      && (b.phase !== 'shadow' || !['UPDATED', 'DUPLICATE'].includes(r.status)))
    && b.ackedThroughKey === last && b.ackedThroughId === (ids.length ? Number(ids.at(-1)) : null);
}
function batchFits(b, request) {
  for (const k of ['tableName', 'hashVersion', 'phase']) if (b[k] !== request?.[k]) return `${k} ${b[k]} to a batch with ${request?.[k]}`;
  const keys = request.rows.map((r) => r.historyKey), out = b.results.at(-1);
  // An order fault is found before any row is read, and is the only result.
  const misplaced = outOfOrder(keys);
  if (misplaced !== undefined || b.results.some((r) => r.reason === ORDER_FAULT)) {
    return !(misplaced !== undefined && b.results.length === 1 && out.reason === ORDER_FAULT && out.historyKey === misplaced)
      && `[${b.results.map((r) => r.reason)}] to a batch whose first row out of order is ${misplaced}`;
  }
  if (b.results.some((r, i) => r.historyKey !== keys[i])) return 'results for other rows';
  // The rows of other tables are taken to be sound: only device_data is read here.
  for (const [i, r] of b.results.entries()) {
    const fault = b.tableName === 'device_data' ? rowFault(request.rows[i]) : null;
    if (r.status === 'RETRYABLE_ERROR') continue; // a storage failure can meet any row
    if (fault ? r.status !== fault[0] || r.reason !== fault[1] : r.reason === 'hash_mismatch' || /^invalid /.test(r.reason)) {
      return `${r.status} ${r.reason} for ${r.historyKey}, which is ${fault ? fault.join(' ') : 'sound'}`;
    }
  }
  return b.results.length !== keys.length && !STOPPED.includes(out?.status) && `${b.results.length} results to a batch with ${keys.length} rows`;
}

const COUNTS = [['canonicalRowCount', 'serverCanonicalRowCount'], ['syncableRowCount', 'serverSyncableRowCount'], ['quarantinedCount', 'serverQuarantinedCount'],
  ['tombstoneCount', 'serverTombstoneCount'], ['syncablePayloadHash', 'serverSyncablePayloadHash']];
const SEGMENT = ['tableName', 'segmentKey', ...COUNTS.map(([, server]) => server), 'mismatchFields', 'repairRequested'];
const manifestOk = (b) => b.stored === b.segments.length && b.matched === b.segments.every((s) => Array.isArray(s.mismatchFields) && !s.mismatchFields.length)
  && b.segments.every((s) => s.serverTombstoneCount === 0 && s.serverCanonicalRowCount === s.serverSyncableRowCount + s.serverQuarantinedCount
    && /^[0-9a-f]{64}$/.test(s.serverSyncablePayloadHash));
function manifestFits(b, request) {
  if (b.segments.length !== request?.segments?.length) return `${b.segments.length} segments to a manifest with ${request?.segments?.length}`;
  for (const [i, s] of b.segments.entries()) {
    const sent = request.segments[i], differ = COUNTS.filter(([edge, server]) => sent[edge] !== s[server]).map(([edge]) => edge);
    if (s.tableName !== sent.tableName || s.segmentKey !== sent.segmentKey) return 'segments in another order';
    if (differ.join() !== s.mismatchFields.join() || s.repairRequested !== (differ.length > 0 && sent.tombstoneCount === 0)) return `mismatch [${s.mismatchFields}] where [${differ}] differ in ${s.segmentKey}`;
  }
  return false;
}

// Work-request answers: status -> result, fixed text, and the reasons with a
// stored request (they carry request_id and state) and without one.
const SUPPORT = {
  202: { result: 'accepted', text: 'Work request received.' },
  429: { result: 'rate_limited', text: 'Too many work requests. Please try again later.', bare: ['source_ip_daily_rate_limited'],
    stored: ['gateway_daily_rate_limited', 'gateway_weekly_rate_limited', 'pending_unlinked_limit'] },
  403: { result: 'quarantined', text: 'This gateway cannot submit work requests.', stored: ['gateway_quarantined'] },
  // Only the reasons whose cause supportFits finds in the request. The others
  // (78-107, WorkRequestIntakeService.java:129-151,292-331) wait for a scenario.
  400: { result: 'invalid', bare: ['invalid_contract_version', 'gateway_device_eui_required', 'consent_public_required'] },
};
// The public contract every readable report meets first
// (UnlinkedWorkRequestController.java:155-166): why this one fails it, or null.
const contractFault = (r) => (r?.contract_version !== 1 ? 'invalid_contract_version'
  : !String(r.gateway_device_eui ?? '').trim() ? 'gateway_device_eui_required' : r.consent_public !== true ? 'consent_public_required' : null);
function supportFits(b, request, status) {
  // The source address is counted before the report is read; a 500 or empty proxy status may come first too.
  if (!b || status >= 500 || b.reason === 'source_ip_daily_rate_limited') return false;
  const fault = contractFault(request);
  if (status === 400 ? b.reason !== fault : fault) return `${status} ${b.reason || b.result} to a report ${fault ? 'with ' + fault : 'that meets the public contract'}`;
  return b.request_id !== undefined && b.request_id !== request.request_id && 'a work request that was not sent';
}
const SUPPORT_KEYS = ['contract_version', 'result', 'status', 'human_message', 'server_received_at'];
const instant = (s) => typeof s === 'string' && /^\d{4}-\d\d-\d\dT[\d:.]+Z$/.test(s) && !Number.isNaN(Date.parse(s));
function supportOk(status, b) {
  const { result, text, bare = [], stored = [] } = SUPPORT[status];
  const kept = status === 202 || stored.includes(b?.reason);
  if (!hasKeys(b, [...SUPPORT_KEYS, ...(status === 202 ? [] : ['reason']), ...(kept ? ['request_id', 'state'] : [])])) return false;
  const state = status === 202 ? ['ISSUE_ONLY', 'AWAITING_PUBLISH'].includes(b.state) && b.status === 'SUBMITTED'
    : kept ? b.state === (status === 429 ? 'RATE_LIMITED' : 'REJECTED') && b.status === b.state
      : bare.includes(b.reason) && b.status === (status === 429 ? 'RATE_LIMITED' : 'invalid');
  return state && b.contract_version === 1 && b.result === result && instant(b.server_received_at)
    && b.human_message === (text || 'Work request rejected: ' + b.reason);
}
const duplicateOk = (b) => b.contract_version === 1 && b.result === 'duplicate' && b.status === 'DUPLICATE_OF'
  && b.human_message === 'Work request already received.' && instant(b.server_received_at);

const RATE_LIMIT = (b) => hasKeys(b, ['error']) && b.error === 'Too many requests. Please try again later.';
const UNSUPPORTED = (b) => hasKeys(b, ['error']) && b.error === 'CONDITIONAL_IRRIGATION_UNSUPPORTED';
// The guarded routes' own test (ConditionalIrrigationCapabilityProvider.java:
// 17-23): does the request list the capability, in any case, but not trimmed?
const listsCapability = (list) => Array.isArray(list) && list.some((c) => typeof c === 'string' && c.toLowerCase() === 'conditional_irrigation_v1');
const singletonCaps = (list) => JSON.stringify(list) === '["conditional_irrigation_v1"]';
const guard = (status, list) => status in { 200: 1, 503: 1 } && listsCapability(list) !== (status === 200)
  && `${status} to a guarded request ${status === 200 ? 'without' : 'with'} the capability`;
// EdgeSyncController.java:121-125 at 059232c7: /edge/events/conditional-irrigation-v1
// runs before authorization (403), batch-size (400), and applyEvents (200), after
// RateLimitFilter (429). Absent or null capabilities delegate to applyEvents; an
// explicit non-null list lacking the capability gets 503 even if marked hypothetical.
// Because implemented() is true, a 503 to absent/null capabilities requires hypothetical.
const conditionalGuard = (status, list, hypothetical) => {
  const explicitMissing = list !== undefined && list !== null && !listsCapability(list);
  if (explicitMissing && [200, 400, 403].includes(status)) {
    return `${status} to a guarded request whose capabilities list omits the capability`;
  }
  if (status === 503) {
    if (listsCapability(list)) return '503 to a guarded request with the capability';
    if ((list === undefined || list === null) && !hypothetical) {
      return '503 to a guarded request without capabilities; mark hypothetical for simulated capability-off or pre-#525 peer';
    }
  }
  return false;
};

// Per route: ok(body) judges a 200, others[status](body) any other answer with
// a body, empty the refusals without one (default 403), problems the statuses
// of an RFC 9457 body (default both). fits(body, request, status) says what is
// wrong with this answer to the request that arrived, if anything.
const EVENTS = { method: 'POST', path: /^\/api\/v1\/sync\/edge\/events$/,
  ok: (b) => hasKeys(b, ['results', 'supportedSyncCapabilities']) && rows(b.results, EVENT_RESULT) && b.results.every(eventOk) && singletonCaps(b.supportedSyncCapabilities),
  others: {
    400: (b) => hasKeys(b, ['error', 'maxEvents', 'receivedEvents']) && b.error === 'batch_too_large' && b.maxEvents === 100 && b.receivedEvents > 100,
    429: RATE_LIMIT,
  } };
const BOOTSTRAP = { method: 'POST', path: /^\/api\/v1\/sync\/edge\/bootstrap$/,
  ok: (b) => hasKeys(b, ['success', 'applied', 'skipped', 'rejected', 'gatewayMigration', 'token', 'syncTokenExpiresAt', 'supportedSyncCapabilities']) && bootstrapOk(b),
  others: { 400: (b) => hasKeys(b, ['error']) && b.error === 'too_many_previous_gateway_euis' },
  fits: (b, request, status) => status === 200 && bootstrapFits(b, request) };
const ROUTES = {
  pending: { method: 'GET', path: /^\/api\/v1\/sync\/gateways\/[^/]+\/pending-commands\?limit=\d+$/,
    ok: (b) => hasKeys(b, ['protocol', 'commands']) && b.protocol === '2' && rows(b.commands, COMMAND) && b.commands.every(commandOk) },
  acks: { method: 'POST', path: /^\/api\/v1\/sync\/gateways\/[^/]+\/command-acks$/,
    ok: (b) => hasKeys(b, ['processed', 'succeeded', 'results']) && rows(b.results, ACK_RESULT) && acksOk(b) },
  events: EVENTS,
  conditional: { ...EVENTS, path: /^\/api\/v1\/sync\/edge\/events\/conditional-irrigation-v1$/,
    others: { ...EVENTS.others, 503: UNSUPPORTED },
    fits: (b, request, status, hypothetical) => conditionalGuard(status, request?.capabilities, hypothetical) },
  bootstrap: BOOTSTRAP,
  bootstrapConditional: { ...BOOTSTRAP, path: /^\/api\/v1\/sync\/edge\/bootstrap\/conditional-irrigation-v1$/,
    others: { ...BOOTSTRAP.others, 503: UNSUPPORTED },
    fits: (b, request, status) => guard(status, request?.gatewayIdentity?.syncCapabilities) || BOOTSTRAP.fits(b, request, status) },
  batches: { method: 'POST', path: /^\/api\/v1\/sync\/edge\/history\/batches$/,
    ok: (b) => hasKeys(b, ['batchId', 'tableName', 'hashVersion', 'ackedThroughId', 'ackedThroughKey', 'recommendedBatchSize', 'minIntervalMs', 'results', 'phase', 'durableMirrorConfirmed'])
      && rows(b.results, ['historyKey', 'status', 'reason']) && batchOk(b),
    fits: (b, request, status) => status === 200 && batchFits(b, request) },
  manifests: { method: 'POST', path: /^\/api\/v1\/sync\/edge\/history\/manifests$/,
    ok: (b) => hasKeys(b, ['stored', 'matched', 'segments']) && rows(b.segments, SEGMENT) && manifestOk(b),
    fits: (b, request, status) => status === 200 && manifestFits(b, request) },
  refresh: { method: 'POST', path: /^\/auth\/refresh-sync$/, empty: [401, 403], problems: [500], others: { 429: RATE_LIMIT },
    ok: (b) => hasKeys(b, ['token', 'syncTokenExpiresAt']) && issues(b) },
  support: { method: 'POST', path: /^\/api\/v1\/support\/edge\/work-requests$/, empty: [], problems: [500],
    ok: (b) => hasKeys(b, [...SUPPORT_KEYS, 'request_id']) && duplicateOk(b),
    others: Object.fromEntries(Object.keys(SUPPORT).map((status) => [status, (b) => supportOk(Number(status), b)])),
    fits: supportFits },
};
const PROBLEMS = { 400: ['Bad Request', 'Malformed JSON request'], 500: ['Internal Server Error', 'An unexpected error occurred'] };
const PROXY = [502, 503, 504];
const BATCH_ID = '{{batchId}}'; // made from the gateway's clock, echoed by the server

const hasKeys = (o, keys) => !!o && typeof o === 'object' && !Array.isArray(o) && Object.keys(o).sort().join() === [...keys].sort().join();
const rows = (list, keys) => Array.isArray(list) && list.every((r) => hasKeys(r, keys));

function isProblem(status, b) {
  const p = PROBLEMS[status];
  // Spring's default type, about:blank, may be spelled out or left out.
  const { type = 'about:blank', ...rest } = b || {};
  return !!p && type === 'about:blank' && hasKeys(rest, ['title', 'status', 'detail', 'instance'])
    && rest.title === p[0] && rest.detail === p[1] && rest.status === status;
}

const ANSWER = ['route', 'status', 'body', 'drop', 'hang', 'delayMs', 'hypothetical'];

// Throws unless osi-server at 059232c7 could give this answer.
function checkAnswer(a) {
  const route = !!a && typeof a.route === 'string' && Object.hasOwn(ROUTES, a.route) && ROUTES[a.route];
  if (!route) throw new Error('cloudHttp: unknown route in ' + JSON.stringify(a));
  if (Object.keys(a).some((k) => !ANSWER.includes(k)) || ![undefined, true].includes(a.drop) || ![undefined, true].includes(a.hang)
    || (a.delayMs !== undefined && !(Number.isInteger(a.delayMs) && a.delayMs >= 0 && a.delayMs <= 60000))
    || (a.hypothetical !== undefined && !(typeof a.hypothetical === 'string' && a.hypothetical.trim()))) throw new Error('cloudHttp: malformed answer ' + JSON.stringify(a));
  if (a.drop || a.hang) {
    if (a.status !== undefined || a.body !== undefined || a.hypothetical !== undefined || (a.drop && a.hang)) throw new Error('cloudHttp: drop and hang stand alone');
    return;
  }
  if (!Number.isInteger(a.status)) throw new Error('cloudHttp: status is not a whole number: ' + JSON.stringify(a));
  let body = a.body;
  if (a.hypothetical !== undefined) {
    const emptyEvents = a.route === 'events' && a.status === 200 && hasKeys(body, ['results', 'supportedSyncCapabilities']) && JSON.stringify(body.supportedSyncCapabilities) === '[]';
    const bareEvents = ['events', 'conditional'].includes(a.route) && a.status === 200 && hasKeys(body, ['results']);
    const cond503 = a.route === 'conditional' && a.status === 503 && UNSUPPORTED(body);
    if (!emptyEvents && !bareEvents && !cond503) {
      throw new Error('cloudHttp: hypothetical marks only simulated capability-off or pre-#525 answers on events/conditional');
    }
    if (a.status === 200) body = { ...body, supportedSyncCapabilities: ['conditional_irrigation_v1'] };
  }
  const good = a.status === 200 ? body !== undefined && route.ok(body)
    : body === undefined ? [...(route.empty || [403]), ...PROXY].includes(a.status)
      : ((route.problems || [400, 500]).includes(a.status) && isProblem(a.status, body)) || (!!route.others && Object.hasOwn(route.others, a.status) && route.others[a.status](body));
  if (!good) throw new Error(`cloudHttp: ${a.route} ${a.status} is not an osi-server answer: ${JSON.stringify(a.body)}`);
}

const LOOPBACK = /^http:\/\/127\.0\.0\.1(?::\d+)?(?:\/|$)/;

// Throws on a malformed scenario, before anything is started for it. expand
// turns the scenario's date tokens into the values the run will send.
function checkScenarios(scenarios, expand = (v) => v) {
  for (const s of scenarios) {
    if (![undefined, true].includes(s.cloudHttp)) throw new Error(s.name + ': "cloudHttp" is true or absent');
    for (const step of s.steps) {
      const fail = (what) => { throw new Error(`${s.name}/${step.id}: ${what}`); };
      if (step.timer !== undefined && !(typeof step.timer === 'string' && Object.hasOwn(TIMERS, step.timer) && TIMERS[step.timer]['node-red'])) fail('unknown timer ' + JSON.stringify(step.timer));
      // Without a server address this timer falls back to the production cloud.
      if (step.timer === 'support-delivery-tick' && !s.cloudHttp) fail('support-delivery-tick needs "cloudHttp": true, so that its address is the loopback stand-in');
      if (s.cloudHttp) for (const address of JSON.stringify(step).match(/\b(?:https?|wss?|mqtts?):\/\/[^\s"'\\]*/gi) || []) if (!LOOPBACK.test(address)) fail('address outside loopback: ' + address);
      if (step.restart !== undefined && !(step.restart === true && s.cloudHttp && !s.cloud)) fail('"restart" is true, in a cloudHttp scenario without a cloud broker');
      if (step.cloudHttp === undefined) continue;
      if (!s.cloudHttp || !Array.isArray(step.cloudHttp)) fail('"cloudHttp" is a list of answers in a scenario with "cloudHttp": true');
      step.cloudHttp.forEach((a) => checkAnswer(expand(a)));
    }
  }
}

// The request headers osi-server acts on. Others are the HTTP client's own.
const headersOf = (h) => Object.fromEntries(Object.entries(h)
  .filter(([k]) => k === 'authorization' || k === 'content-type' || k.startsWith('x-osi-')).sort(([a], [b]) => (a < b ? -1 : 1)));

// JSON as `body`, other text as `rawBody`, an empty body as neither, so that
// none of them reads as JSON null or as a JSON string.
function bodyOf(raw) {
  if (!raw.length) return {};
  const text = raw.toString('utf8');
  try { return { body: JSON.parse(text) }; } catch { return { rawBody: text }; }
}

async function start({ port = 0 } = {}) {
  let script = [], requests = [], open = 0, where = 'before the first step';
  const problems = []; // of the whole run: only ever added to
  const reading = new Set(); // sockets with a request whose body is still arriving
  const problem = (at, text) => problems.push(at + ': ' + text);

  function reply(res, a) {
    if (a.hang) return;
    if (a.drop) return void res.socket.resetAndDestroy();
    const headers = a.body === undefined ? { 'content-length': 0 }
      : { 'content-type': isProblem(a.status, a.body) ? 'application/problem+json' : 'application/json' };
    res.writeHead(a.status, headers);
    res.end(a.body === undefined ? undefined : JSON.stringify(a.body));
  }

  const server = http.createServer((req, res) => {
    // Recorded, matched and attributed now: the body may never end.
    const at = where, name = `${req.method} ${req.url}`;
    const seen = { method: req.method, path: req.url, headers: headersOf(req.headers) };
    requests.push(seen);
    const next = script[0];
    const scripted = !!next && ROUTES[next.route].method === req.method && ROUTES[next.route].path.test(req.url);
    if (scripted) script.shift();
    else problem(at, `unscripted request ${name}` + (next ? `, expected ${next.route}` : ''));
    open++;
    reading.add(req.socket);
    res.once('close', () => { open--; });
    const chunks = [];
    req.on('data', (c) => chunks.push(c));
    req.on('error', () => { /* the client went away; 'close' reports it */ });
    req.once('close', () => { reading.delete(req.socket); if (!req.complete) problem(at, `request body never ended: ${name}`); });
    req.on('end', () => {
      Object.assign(seen, bodyOf(Buffer.concat(chunks)));
      const misfit = scripted && !next.drop && !next.hang && ROUTES[next.route].fits?.(next.body, seen.body, next.status, next.hypothetical);
      if (misfit) problem(at, 'osi-server would not answer ' + misfit);
      const answer = scripted && next.body?.batchId === BATCH_ID ? { ...next, body: { ...next.body, batchId: seen.body?.batchId } } : next;
      if (!scripted) res.writeHead(501).end();
      else if (next.delayMs) setTimeout(() => reply(res, answer), next.delayMs);
      else reply(res, answer);
    });
  });
  // Bytes that never became a request, for example a header cut short. A
  // request cut short in its body lands here too and is reported above.
  server.on('clientError', (error, socket) => {
    if (String(error.code).startsWith('HPE_') && !reading.has(socket)) problem(where, 'unreadable request: ' + error.code);
    socket.destroy();
  });
  // An idle keep-alive connection must not close between two steps: the
  // client could reuse it at that moment and fail for no scripted reason.
  server.keepAliveTimeout = 0;
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(port, '127.0.0.1', resolve); });

  return {
    port: server.address().port,
    url: 'http://127.0.0.1:' + server.address().port,
    // Script the answers of the next step.
    arm(step, answers = []) {
      answers.forEach(checkAnswer);
      where = step; script = [...answers]; requests = [];
    },
    // Wait until every scripted answer was asked for and every exchange ended.
    async drain(ms = 10000) {
      for (const end = Date.now() + ms; (script.length || open) && Date.now() < end;) await new Promise((r) => setTimeout(r, 20));
    },
    // End the step: its requests in arrival order. Whatever arrives from here
    // to the next arm() has no script and becomes a problem.
    take() {
      for (const a of script) problem(where, 'scripted answer not requested: ' + a.route);
      if (open) problem(where, 'request still open after the step');
      const seen = requests;
      script = []; requests = []; where = 'after ' + where;
      return seen;
    },
    // Call once the backend is gone. Resolves to every problem of the run.
    async stop() {
      // A request the backend sent on its way out may still wait in the socket.
      await new Promise((r) => setTimeout(r, 100));
      server.closeAllConnections();
      await new Promise((r) => server.close(r));
      return problems;
    },
  };
}

// A command backend has no NET_REFUSED guard of its own, so it may only run
// where nothing but loopback exists (a private network namespace).
function requireLoopbackOnly(interfaces = os.networkInterfaces()) {
  const outside = Object.entries(interfaces).filter(([, list]) => list.some((i) => !i.internal)).map(([name]) => name);
  if (outside.length) throw new Error('a cloudHttp replay needs a loopback-only network namespace; found ' + outside.join(', '));
}

// In such a namespace the kernel refuses every other destination, and counts
// it: a TCP or UDP send without a route in OutNoRoutes, and a name lookup,
// which finds no resolver on loopback, in Udp NoPorts. Go turns a refused dial
// into an ordinary failed request, so these counters are the only trace.
function outboundCounters(read = (f) => fs.readFileSync(f, 'utf8')) {
  const out = {};
  const lines = read('/proc/net/snmp').split('\n').map((l) => l.trim().split(/[:\s]+/));
  for (let i = 0; i + 1 < lines.length; i += 2) lines[i].forEach((name, j) => { out[lines[i][0] + name] = Number(lines[i + 1][j]); });
  for (const l of read('/proc/net/snmp6').split('\n')) { const [name, n] = l.trim().split(/\s+/); out[name] = Number(n); }
  return Object.fromEntries(['IpOutNoRoutes', 'Ip6OutNoRoutes', 'UdpNoPorts', 'Udp6NoPorts'].map((name) => {
    if (!Number.isInteger(out[name])) throw new Error('kernel counter ' + name + ' is missing');
    return [name, out[name]];
  }));
}
const outboundSince = (before, now = outboundCounters()) => Object.keys(before).filter((k) => now[k] !== before[k])
  .map((k) => `outbound attempt outside loopback: ${k} rose by ${now[k] - before[k]}`);

// Same meaning for both backends: a confirmed gateway identity (without it the
// cloud timers do nothing), a configured firmware version (without it 1.0 and
// 0.9 name their own, an intended difference in edge/DELTAS.md), a request
// timeout short enough to wait out, and the
// stand-in as the address of a gateway that is linked to no server, which would
// otherwise deliver its support requests to the production cloud.
function env(url) {
  if (!LOOPBACK.test(url)) throw new Error('cloudHttp: not a loopback address: ' + url);
  return { DEVICE_EUI_CONFIDENCE: 'authoritative', FIRMWARE_VERSION: '0.0.0-harness', OSI_CLOUD_REST_TIMEOUT_MS: '2000', OSI_CLOUD_SERVER_URL: url };
}

module.exports = { start, checkAnswer, checkScenarios, requireLoopbackOnly, outboundCounters, outboundSince, env };
