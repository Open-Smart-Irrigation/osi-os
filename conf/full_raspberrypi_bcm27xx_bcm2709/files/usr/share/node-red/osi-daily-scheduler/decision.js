'use strict';
// X1 preserves event emission before dispatch acceptance.
const { clockCorrected, CLOCK_TOLERANCE_MS, SOIL_WINDOW_MS } = require('./queries');

// Same local date in the zone of the check (null: the process zone)?
function sameLogicalWindow(nowMs, lastTriggeredIso, zone = null) {
  if (!lastTriggeredIso) return false;
  const t = Date.parse(String(lastTriggeredIso));
  if (!Number.isFinite(t)) return false;
  const day = new Intl.DateTimeFormat('en', zone ? { timeZone: zone } : {});
  return day.format(nowMs) === day.format(t);
}

// #890: is the gateway clock confirmed by this boot's time marker? clockStatus
// and readRuntimeClock only read. runtimeClockStatus and openClockStatus also
// write or clear the policy worker's rejection record, so they are not used.
function bootClockStatus(osiLib, Date) {
  try {
    const policy = osiLib.require('osi-irrigation-policy');
    if (!policy.ok) throw new Error(policy.error);
    const { bootId, uptime, marker } = policy.value.readRuntimeClock();
    return policy.value.clockStatus({ bootId, uptime, marker, now: Date.now() });
  } catch (e) {
    return { trusted: false, reason: 'clock_untrusted_check_failed: ' + (e && e.message ? e.message : e) };
  }
}

const ISO_UTC = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/;
const instantMs = (value) => (ISO_UTC.test(String(value)) ? Date.parse(value) : NaN);

// #890: may this soil decision use its evidence? `pair` is the clock at the
// query, `row` the mean query's row, `counted` whether it has a mean and `held`
// whether the same-day or 12-hour rule already covers the last watering.
// Returns { reason, why, detail } to refuse the decision, or { notes }.
function checkSoilClock({ pair, row, counted, lastTriggeredAt, held, osiLib, Date }) {
  const queriedMs = pair ? pair.wallMs : NaN;
  if (!Number.isFinite(queriedMs) || !Number.isFinite(pair.uptimeMs)) {
    return { reason: 'soil_data_time_invalid', why: 'the time of the soil query is missing', detail: {} };
  }
  const detail = { queried_at: new Date(queriedMs).toISOString() };
  if (clockCorrected(pair, Date)) {
    return { reason: 'clock_corrected_during_check', why: 'the gateway clock was corrected during the check', detail };
  }

  const futurePoints = Number(row.future_points) || 0;
  const futureTrigger = !held && Date.parse(String(lastTriggeredAt || '')) - queriedMs > CLOCK_TOLERANCE_MS;
  const notes = [];
  if (futurePoints > 0 || futureTrigger) {
    const clock = bootClockStatus(osiLib, Date);
    if (clock.trusted !== true) {
      Object.assign(detail, { clock_reason: clock.reason, future_points: futurePoints,
        future_max_recorded_at: row.future_max_recorded_at || null, last_triggered_at: lastTriggeredAt || null });
      return futurePoints > 0
        ? { reason: 'clock_behind_soil_data', why: 'soil readings are later than the unconfirmed gateway clock', detail }
        : { reason: 'clock_behind_last_watering', why: 'the last watering is later than the unconfirmed gateway clock', detail };
    }
    if (futurePoints > 0) notes.push(`ignored ${futurePoints} future soil reading(s), latest ${row.future_max_recorded_at}`);
    if (futureTrigger) notes.push(`ignored a future last watering, ${lastTriggeredAt}`);
  }

  // The query bounds recorded_at as text, so check the times themselves.
  const min = instantMs(row.min_recorded_at);
  const max = instantMs(row.max_recorded_at);
  if (counted && !(min >= queriedMs - SOIL_WINDOW_MS && min <= max && max <= queriedMs + CLOCK_TOLERANCE_MS)) {
    return { reason: 'soil_data_time_invalid', why: 'the reading times are missing, malformed or outside the last hour', detail };
  }
  return { notes };
}

function decide(msg, { env, node, osiLib, crypto, osiDb, global, Date = globalThis.Date, checkZone = null, wateredMsAgo = NaN } = {}) {
// Use first valve deveui from zone query.
// Log every decision into irrigation_events.
// Update irrigation_schedules.last_triggered_at only when irrigating.

const zone = msg.zone || {};
const rows = Array.isArray(msg.payload) ? msg.payload : [];
const r = rows[0] || {};

const meanKpa = Number(r.mean_kpa);
const nPoints = Number(r.n_points);

const userId = Number(zone.user_id);
const zoneId = Number(zone.zone_id);
const threshold = Number(zone.threshold_kpa);
const valveDevEui = zone.valve_deveui;
const schedulingMode = String(zone.scheduling_mode || 'local').trim().toLowerCase() === 'server_preferred'
  ? 'server_preferred'
  : 'local';
const sharedEnvironmentJson = typeof zone.shared_environment_json === 'string' ? zone.shared_environment_json : null;
const sharedEnvironmentReceivedAt = zone.shared_environment_received_at || null;

const nowIso = new Date().toISOString();
// F-TZ-1: on the first check after a gateway time zone change (flag set by
// index.js) a 12-hour rule replaces the date test. A missing, unreadable or
// future last_triggered_at gives NaN or a negative age, so it does not skip.
// Every check also waits 12 hours of process uptime: after a check on a wrong
// clock, the corrected next 06:00 can be hours away and on another date.
const __zoneChange = msg._zoneChangeCheck === true;
const __justWatered = wateredMsAgo < 12 * 3600000;
const __sinceMs = !__zoneChange ? NaN
  : __justWatered ? wateredMsAgo : Date.now() - Date.parse(String(zone.last_triggered_at || ''));
const __sameWindow = !__zoneChange && sameLogicalWindow(Date.now(), zone.last_triggered_at, checkZone);
const __scheduleDebounce = __justWatered || __sameWindow || (__sinceMs >= 0 && __sinceMs < 12 * 3600000);
const __skipReason = __zoneChange ? 'zone_change_recent_watering' : 'clock_jump_backward_suppressed';
const __skipWhy = __zoneChange ? 'was watered under 12 h before the first check in a new time zone'
  : __sameWindow ? "already fired for today's window" : 'was watered by a check under 12 h ago';
const __skipDetail = __zoneChange
  ? { last_triggered_at: zone.last_triggered_at, hours_since_last_triggered: Math.floor(__sinceMs / 360000) / 10 }
  : {};
const triggerMetric = String(zone.trigger_metric || "").toUpperCase();
// Duration (minutes) comes from schedule; fallback to DB default (20)
let durationMinutesRaw =
  (zone && zone.duration_minutes != null) ? zone.duration_minutes :
    (zone && zone.schedule && zone.schedule.duration_minutes != null) ? zone.schedule.duration_minutes :
      20;

let durationMinutes = Number(durationMinutesRaw);

// Basic validation/clamp
if (!Number.isFinite(durationMinutes) || durationMinutes <= 0) {
  durationMinutes = 10;
}

// Optional upper bound (prevents accidental multi-hour watering)
// Adjust if you want a different max.
if (durationMinutes > 240) {
  durationMinutes = 240;
}


function escapeSqlString(s) {
  return String(s).replace(/'/g, "''");
}
function applyDurationMultiplier(baseMinutes, action) {
  const factor =
    action === "decrease_20" ? 0.8 :
    action === "decrease_10" ? 0.9 :
    action === "increase_10" ? 1.1 :
    action === "increase_20" ? 1.2 :
    action === "emergency_irrigate" ? 1.5 :
    1.0;
  let scaled = Math.round(Number(baseMinutes) * factor);
  if (!Number.isFinite(scaled) || scaled <= 0) scaled = 10;
  return Math.min(240, Math.max(1, scaled));
}
function safeJsonParse(raw) {
  if (!raw) return null;
  try {
    return JSON.parse(raw);
  } catch (_) {
    return null;
  }
}
function isFreshServerBundle(sharedBundle, receivedAtIso) {
  const display = sharedBundle && sharedBundle.display ? sharedBundle.display : null;
  const receivedAt = receivedAtIso || (display && display.lastReceivedAt) || (sharedBundle && sharedBundle.generatedAt) || null;
  if (!receivedAt) return false;
  const ageMs = Date.now() - new Date(receivedAt).getTime();
  return Number.isFinite(ageMs) && ageMs >= 0 && ageMs <= 6 * 60 * 60 * 1000;
}
function supportedServerAction(action) {
  return [
    'decrease_20',
    'decrease_10',
    'maintain',
    'maintain_rain_suppression',
    'maintain_recovery_hold',
    'increase_10',
    'increase_20',
    'emergency_irrigate'
  ].includes(String(action || '').trim());
}

// Basic config validation
if (!Number.isFinite(userId) || !Number.isFinite(zoneId)) {
  return null;
}
if (String(env.get('OSI_SCOPED_ACCESS') || '') === '1' &&
    Number(zone.enabled_scope_holders || 0) < 1) {
  node.warn('scheduler: zone ' + zoneId +
    ' lost all enabled scope holders; schedule disabled pending admin review');
  return [
    null,
    null,
    {
      topic:
        'UPDATE irrigation_schedules ' +
        'SET enabled = 0, sync_version = COALESCE(sync_version, 0) + 1, ' +
        "updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') " +
        'WHERE irrigation_zone_id = ' + zoneId
    }
  ];
}

// If no valve, we still log SKIP (because it is actionable debugging)
const valveOk = (typeof valveDevEui === 'string' && valveDevEui.length > 0);

if (triggerMetric === "DENDRO") {
  const rec = rows[0] || {};
  const sharedBundle = safeJsonParse(sharedEnvironmentJson);
  const sharedWaterAction = sharedBundle && sharedBundle.water && sharedBundle.water.action
    ? sharedBundle.water.action
    : null;
  const sharedAction = sharedBundle && sharedBundle.water && sharedBundle.water.action
    ? String(sharedBundle.water.action.code || '').trim()
    : '';
  const useServerRecommendation = schedulingMode === 'server_preferred'
    && sharedBundle
    && isFreshServerBundle(sharedBundle, sharedEnvironmentReceivedAt)
    && supportedServerAction(sharedAction)
    && String(sharedWaterAction && sharedWaterAction.source || '').trim().toLowerCase() === 'dendro';
  const recommendationAction = useServerRecommendation
    ? sharedAction
    : String(rec.irrigation_action || "").trim();
  const recommendationReason = useServerRecommendation
    ? String(sharedWaterAction && sharedWaterAction.reasoning || '').trim()
    : String(rec.action_reasoning || "").trim();
  const zoneStress = useServerRecommendation
    ? String((sharedBundle.drift && sharedBundle.drift.serverActionCode) ? 'server_preferred' : (rec.zone_stress_summary || 'unknown')).trim().toLowerCase()
    : String(rec.zone_stress_summary || "unknown").trim().toLowerCase();
  const analyticsDate = useServerRecommendation
    ? ((sharedWaterAction && (sharedWaterAction.recommendationDate || sharedWaterAction.date)) || null)
    : (rec.analytics_date || null);
  const analyticsComputedAt = useServerRecommendation
    ? ((sharedBundle.display && sharedBundle.display.sharedGeneratedAt) || sharedEnvironmentReceivedAt || null)
    : (rec.analytics_computed_at || null);
  const recommendationSource = useServerRecommendation ? 'server_shared_bundle' : 'local_dendro';

  if (!recommendationAction) {
    const payloadJson = {
      zone_id: zoneId,
      action: "SKIP",
      reason: "no_dendro_recommendation",
      trigger_metric: triggerMetric,
      threshold_kpa: threshold,
      scheduling_mode: schedulingMode,
      valve_deveui: valveOk ? valveDevEui : null,
      timestamp: nowIso
    };
    const insertSql = `
      INSERT INTO irrigation_events
        (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
      VALUES
        (${userId}, ${zoneId}, 'SKIP', 'no_dendro_recommendation', NULL, ${threshold}, ${durationMinutes}, ${valveOk ? `'${escapeSqlString(valveDevEui)}'` : 'NULL'}, '${escapeSqlString(JSON.stringify(payloadJson))}');
    `.trim();
    return [null, { topic: insertSql }, null];
  }

  const analyticsAgeH = analyticsComputedAt ? ((Date.now() - new Date(analyticsComputedAt).getTime()) / 3600000) : Number.POSITIVE_INFINITY;
  if (!Number.isFinite(analyticsAgeH) || analyticsAgeH > 36) {
    const payloadJson = {
      zone_id: zoneId,
      action: "SKIP",
      reason: "stale_dendro_recommendation",
      trigger_metric: triggerMetric,
      threshold_kpa: threshold,
      scheduling_mode: schedulingMode,
      recommendation_source: recommendationSource,
      recommendation_action: recommendationAction,
      zone_stress: zoneStress,
      analytics_date: analyticsDate,
      analytics_computed_at: analyticsComputedAt,
      analytics_age_hours: Number.isFinite(analyticsAgeH) ? Math.round(analyticsAgeH * 10) / 10 : null,
      valve_deveui: valveOk ? valveDevEui : null,
      timestamp: nowIso
    };
    const insertSql = `
      INSERT INTO irrigation_events
        (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
      VALUES
        (${userId}, ${zoneId}, 'SKIP', 'stale_dendro_recommendation', NULL, ${threshold}, ${durationMinutes}, ${valveOk ? `'${escapeSqlString(valveDevEui)}'` : 'NULL'}, '${escapeSqlString(JSON.stringify(payloadJson))}');
    `.trim();
    return [null, { topic: insertSql }, null];
  }

  if (!valveOk) {
    const payloadJson = {
      zone_id: zoneId,
      action: "SKIP",
      reason: "missing_valve",
      trigger_metric: triggerMetric,
      threshold_kpa: threshold,
      scheduling_mode: schedulingMode,
      recommendation_source: recommendationSource,
      recommendation_action: recommendationAction,
      zone_stress: zoneStress,
      analytics_date: analyticsDate,
      timestamp: nowIso
    };
    const insertSql = `
      INSERT INTO irrigation_events
        (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
      VALUES
        (${userId}, ${zoneId}, 'SKIP', 'missing_valve', NULL, ${threshold}, ${durationMinutes}, NULL, '${escapeSqlString(JSON.stringify(payloadJson))}');
    `.trim();
    return [null, { topic: insertSql }, null];
  }

  const effectiveAction = recommendationAction;
  if (__scheduleDebounce) {
    node.warn(`${__skipReason}: dendro zone ${zoneId} ${__skipWhy} (last_triggered_at=${zone.last_triggered_at}); skipping re-fire`);
    const __suppressPayloadJson = {
      zone_id: zoneId, action: "SKIP", reason: __skipReason,
      trigger_metric: triggerMetric, threshold_kpa: threshold,
      ...__skipDetail
    };
    const __suppressSql = `
      INSERT INTO irrigation_events
        (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
      VALUES
        (${userId}, ${zoneId}, 'SKIP', '${__skipReason}', NULL, ${threshold}, ${durationMinutes}, ${valveOk ? `'${escapeSqlString(valveDevEui)}'` : 'NULL'}, '${escapeSqlString(JSON.stringify(__suppressPayloadJson))}');
    `.trim();
    return [null, { topic: __suppressSql }, null];
  }
  // As for soil readings (#890): a clock that is not confirmed and lies behind
  // its own evidence decides nothing. A recommendation of the server carries the
  // server's clock; isFreshServerBundle has compared its time of receipt.
  const isAhead = (time) => Date.parse(String(time || '')) - Date.now() > CLOCK_TOLERANCE_MS;
  const behind = !useServerRecommendation && isAhead(analyticsComputedAt) ? 'clock_behind_dendro_data'
    : isAhead(zone.last_triggered_at) ? 'clock_behind_last_watering' : null;
  if (behind && bootClockStatus(osiLib, Date).trusted !== true) {
    node.warn(`${behind}: dendro zone ${zoneId} not watered (computed_at=${analyticsComputedAt}, last_triggered_at=${zone.last_triggered_at})`);
    const payloadJson = {
      zone_id: zoneId, action: "SKIP", reason: behind,
      trigger_metric: triggerMetric, threshold_kpa: threshold, valve_deveui: valveDevEui, timestamp: nowIso
    };
    const insertSql = `
      INSERT INTO irrigation_events
        (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
      VALUES
        (${userId}, ${zoneId}, 'SKIP', '${behind}', NULL, ${threshold}, ${durationMinutes}, '${escapeSqlString(valveDevEui)}', '${escapeSqlString(JSON.stringify(payloadJson))}');
    `.trim();
    return [null, { topic: insertSql }, null];
  }
  const effectiveReason = recommendationReason || "Dendrometer recommendation";

  const finalDurationMinutes = applyDurationMultiplier(durationMinutes, effectiveAction);
  const cmd = {
    type: "actuator_command",
    device: { devEui: valveDevEui, zone_id: zoneId },
    data: {
      action: "OPEN_FOR_DURATION",
      duration_minutes: finalDurationMinutes,
      reason: "scheduler_dendro",
      scheduling_mode: schedulingMode,
      recommendation_source: recommendationSource,
      recommendation_action: recommendationAction,
      effective_action: effectiveAction,
      recommendation_reasoning: recommendationReason,
      effective_reasoning: effectiveReason,
      zone_stress_summary: zoneStress,
      analytics_date: analyticsDate,
      analytics_computed_at: analyticsComputedAt,
      trigger_metric: triggerMetric,
      threshold_kpa: threshold,
      base_duration_minutes: durationMinutes,
      timestamp: nowIso
    }
  };

  const payloadJson = {
    zone_id: zoneId,
    action: "IRRIGATE",
    reason: "scheduler_dendro",
    scheduling_mode: schedulingMode,
    recommendation_source: recommendationSource,
    trigger_metric: triggerMetric,
    threshold_kpa: threshold,
    recommendation_action: recommendationAction,
    effective_action: effectiveAction,
    recommendation_reasoning: recommendationReason,
    effective_reasoning: effectiveReason,
    zone_stress_summary: zoneStress,
    analytics_date: analyticsDate,
    analytics_computed_at: analyticsComputedAt,
    valve_deveui: valveDevEui,
    base_duration_minutes: durationMinutes,
    duration_minutes: finalDurationMinutes,
    timestamp: nowIso
  };

  const insertSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'IRRIGATE', 'scheduler_dendro', NULL, ${threshold}, ${finalDurationMinutes}, '${escapeSqlString(valveDevEui)}', '${escapeSqlString(JSON.stringify(payloadJson))}');
  `.trim();

  const updateSql = `
    UPDATE irrigation_schedules
    SET last_triggered_at = '${nowIso}',
        updated_at = '${nowIso}'
    WHERE irrigation_zone_id = ${zoneId};
  `.trim();

  return [{ payload: cmd, _systemActuation: true, _stregaInternalSource: "scheduler" }, { topic: insertSql }, { topic: updateSql }];
}

const soilClock = checkSoilClock({
  pair: msg._soilClock, row: r, counted: Number.isFinite(meanKpa) && nPoints > 0,
  lastTriggeredAt: zone.last_triggered_at, held: __scheduleDebounce, osiLib, Date
});
if (soilClock.reason) {
  // The event reaches the cloud, so the evidence goes to the local log only.
  node.warn(`${soilClock.reason}: zone ${zoneId} not watered, ${soilClock.why} ${JSON.stringify(soilClock.detail)}`);
  const payloadJson = {
    zone_id: zoneId,
    action: "SKIP",
    reason: soilClock.reason,
    trigger_metric: zone.trigger_metric,
    threshold_kpa: threshold,
    n_points: nPoints || 0,
    valve_deveui: valveOk ? valveDevEui : null,
    window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
    timestamp: nowIso
  };
  const insertSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'SKIP', '${soilClock.reason}', NULL, ${threshold}, ${durationMinutes}, ${valveOk ? `'${escapeSqlString(valveDevEui)}'` : 'NULL'}, '${escapeSqlString(JSON.stringify(payloadJson))}');
  `.trim();
  return [null, { topic: insertSql }, null];
}
for (const note of soilClock.notes) node.warn(`scheduler: zone ${zoneId} ${note}`);

// If no datapoints, log SKIP
if (!Number.isFinite(meanKpa) || !Number.isFinite(nPoints) || nPoints <= 0) {
  const payloadJson = {
    zone_id: zoneId,
    action: "SKIP",
    reason: "no_data_last_hour",
    mean_kpa: null,
    threshold_kpa: threshold,
    n_points: nPoints || 0,
    valve_deveui: valveOk ? valveDevEui : null,
    window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
    timestamp: nowIso
  };

  const insertSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'SKIP', 'no_data_last_hour', NULL, ${threshold}, ${durationMinutes}, ${valveOk ? `'${escapeSqlString(valveDevEui)}'` : 'NULL'}, '${escapeSqlString(JSON.stringify(payloadJson))}');
  `.trim();

  return [null, { topic: insertSql }, null];
}

// If valve missing, log SKIP
if (!valveOk) {
  const payloadJson = {
    zone_id: zoneId,
    action: "SKIP",
    reason: "missing_valve",
    mean_kpa: meanKpa,
    threshold_kpa: threshold,
    n_points: nPoints,
    valve_deveui: null,
    window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
    timestamp: nowIso
  };

  const insertSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'SKIP', 'missing_valve', ${meanKpa}, ${threshold}, ${durationMinutes}, NULL, '${escapeSqlString(JSON.stringify(payloadJson))}');
  `.trim();

  return [null, { topic: insertSql }, null];
}

// Decision rule: irrigate when mean_kpa >= threshold
const __wouldIrrigate = (meanKpa >= threshold);
if (__wouldIrrigate && __scheduleDebounce) {
  node.warn(`${__skipReason}: zone ${zoneId} ${__skipWhy} (last_triggered_at=${zone.last_triggered_at}); skipping re-fire`);
  const __suppressPayload = {
    zone_id: zoneId, action: "SKIP", reason: __skipReason,
    trigger_metric: zone.trigger_metric, threshold_kpa: threshold,
    mean_kpa: meanKpa, n_points: nPoints, valve_deveui: valveDevEui, timestamp: nowIso,
    ...__skipDetail
  };
  const __suppressSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'SKIP', '${__skipReason}', ${meanKpa}, ${threshold}, ${durationMinutes}, '${escapeSqlString(valveDevEui)}', '${escapeSqlString(JSON.stringify(__suppressPayload))}');
  `.trim();
  return [null, { topic: __suppressSql }, null];
}
const irrigate = (__wouldIrrigate && !__scheduleDebounce);

if (!irrigate) {
  const payloadJson = {
    zone_id: zoneId,
    action: "SKIP",
    reason: "below_threshold",
    mean_kpa: meanKpa,
    threshold_kpa: threshold,
    n_points: nPoints,
    valve_deveui: valveDevEui,
    window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
    timestamp: nowIso
  };

  const insertSql = `
    INSERT INTO irrigation_events
      (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
    VALUES
      (${userId}, ${zoneId}, 'SKIP', 'below_threshold', ${meanKpa}, ${threshold}, ${durationMinutes}, '${escapeSqlString(valveDevEui)}', '${escapeSqlString(JSON.stringify(payloadJson))}');
  `.trim();

  return [null, { topic: insertSql }, null];
}

// Build actuator command
const cmd = {
  type: "actuator_command",
  device: { devEui: valveDevEui, zone_id: zoneId },
  data: {
    action: "OPEN_FOR_DURATION",
    duration_minutes: durationMinutes,
    reason: "scheduler_threshold",
    mean_kpa_last_hour: meanKpa,
    threshold_kpa: threshold,
    trigger_metric: zone.trigger_metric,
    n_points_last_hour: nPoints,
    window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
    timestamp: nowIso
  }
};

// Log IRRIGATE
const payloadJson = {
  zone_id: zoneId,
  action: "IRRIGATE",
  reason: "scheduler_threshold",
  mean_kpa_last_hour: meanKpa,
  threshold_kpa: threshold,
  trigger_metric: zone.trigger_metric,
  n_points_last_hour: nPoints,
  valve_deveui: valveDevEui,
  duration_minutes: durationMinutes,
  window: { min_recorded_at: r.min_recorded_at || null, max_recorded_at: r.max_recorded_at || null },
  timestamp: nowIso
};

const insertSql = `
  INSERT INTO irrigation_events
    (user_id, irrigation_zone_id, action, reason, aggregate_kpa, threshold_kpa, duration_minutes, valve_deveui, payload_json)
  VALUES
    (${userId}, ${zoneId}, 'IRRIGATE', 'scheduler_threshold', ${meanKpa}, ${threshold}, ${durationMinutes}, '${escapeSqlString(valveDevEui)}', '${escapeSqlString(JSON.stringify(payloadJson))}');
`.trim();

const updateSql = `
  UPDATE irrigation_schedules
  SET last_triggered_at = '${nowIso}',
      updated_at = '${nowIso}'
  WHERE irrigation_zone_id = ${zoneId};
`.trim();

return [ { payload: cmd, _systemActuation: true, _stregaInternalSource: "scheduler" }, { topic: insertSql }, { topic: updateSql } ];

}

module.exports = { decide, sameLogicalWindow, bootClockStatus };
