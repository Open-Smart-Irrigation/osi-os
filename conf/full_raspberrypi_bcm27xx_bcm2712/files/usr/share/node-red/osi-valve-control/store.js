'use strict';
// All functions accept either the osi-db-helper Database facade or a transaction scope (tx) — both expose get/all/run returning promises.

const VALVE_LIST_SQL = `
SELECT d.deveui, d.name, d.type_id, d.irrigation_zone_id, d.current_state, d.target_state, d.user_id,
       iz.name AS zone_name, iz.zone_uuid, iz.timezone AS zone_timezone,
       COALESCE(vs.strega_generation,'GEN1') AS strega_generation, vs.flow_rate_lpm, vs.flow_rate_source, vs.default_open_minutes,
       COALESCE(vs.scheduler_status,'ACTIVE') AS scheduler_status, vs.skip_today_date, vs.last_clock_sync_queued_at, vs.last_clock_sync_acked_at,
       zic.measured_flow_rate_lpm AS zone_flow_rate_lpm,
       (SELECT MAX(dd.recorded_at) FROM device_data dd WHERE dd.deveui = d.deveui) AS last_uplink_at,
       -- Bounded to a 7-day lookback (review R1, MAJOR-1): a valve whose columns are always
       -- NULL (every GEN2 unit — no such sensor; a GEN1 unit pinned on the 125/100
       -- "no sensor fitted" sentinel; anything on pre-feature firmware) has no stopping point
       -- for the unbounded "ORDER BY recorded_at DESC LIMIT 1" scan and walks its entire
       -- device_data partition on every request, forever (device_data has no retention
       -- anywhere in the repo). The range predicate is served by the existing
       -- (deveui, recorded_at) index, so this is a plan change, not a schema change: a
       -- never-reporting valve's cost goes from linear in the partition's total row count to
       -- flat, independent of it (review R2 measured this holding constant across a 16x table
       -- growth; the absolute ms figure is fixture-dependent — how the rows are spread across
       -- the cutoff — so it isn't quoted here). Behavioural side effect, intentional: a reading
       -- older than 7 days now reports as absent rather than being shown as current, which is
       -- the honest answer for a diagnostic value.
       (SELECT dd.ambient_temperature FROM device_data dd WHERE dd.deveui = d.deveui AND dd.ambient_temperature IS NOT NULL AND dd.recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day') ORDER BY dd.recorded_at DESC LIMIT 1) AS enclosure_temperature_c,
       (SELECT dd.relative_humidity FROM device_data dd WHERE dd.deveui = d.deveui AND dd.relative_humidity IS NOT NULL AND dd.recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day') ORDER BY dd.recorded_at DESC LIMIT 1) AS enclosure_humidity_pct,
       -- (review R1, §2) MAX(recorded_at) over rows carrying EITHER value: this timestamps the
       -- newest enclosure reading, not either number individually. When temperature and
       -- humidity come from two different rows (subqueries above are independent on purpose),
       -- this label can be newer than the row the older of the two numbers actually came from.
       -- Do not build a per-value staleness gate on this field without per-column timestamps.
       (SELECT MAX(dd.recorded_at) FROM device_data dd WHERE dd.deveui = d.deveui AND (dd.ambient_temperature IS NOT NULL OR dd.relative_humidity IS NOT NULL) AND dd.recorded_at >= strftime('%Y-%m-%dT%H:%M:%fZ','now','-7 day')) AS enclosure_measured_at,
       (SELECT vae.expectation_id FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_expectation_id,
       (SELECT vae.reconciliation_state FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_reconciliation_state,
       (SELECT vae.commanded_at FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_commanded_at,
       (SELECT vae.expected_close_at FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_expected_close_at,
       (SELECT vae.commanded_duration_seconds FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_duration_seconds,
       (SELECT vae.trigger FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY vae.commanded_at DESC LIMIT 1) AS active_trigger,
       (SELECT vae.reconciliation_state FROM valve_actuation_expectations vae WHERE vae.device_eui = d.deveui AND vae.reconciliation_state LIKE 'STALE_%' AND datetime(vae.commanded_at) > datetime('now','-1 day') ORDER BY vae.commanded_at DESC LIMIT 1) AS recent_stale_state
  FROM devices d
  LEFT JOIN irrigation_zones iz ON iz.id = d.irrigation_zone_id AND iz.deleted_at IS NULL
  LEFT JOIN valve_settings vs ON vs.device_eui = d.deveui
  LEFT JOIN zone_irrigation_calibration zic ON zic.zone_id = d.irrigation_zone_id
 WHERE d.type_id = 'STREGA_VALVE' AND d.deleted_at IS NULL AND d.user_id = ?
 ORDER BY COALESCE(iz.name,'~'), d.name`;

async function listValvesForUser(db, userId) {
  const rows = await db.all(VALVE_LIST_SQL, [userId]);
  const dispatch = require('./dispatch');
  for (const row of rows) {
    const candidates = await db.all(
      "SELECT expectation_id, reconciliation_state, commanded_at, expected_close_at, commanded_duration_seconds AS duration_seconds, trigger, command_id, transport_json FROM valve_actuation_expectations WHERE UPPER(device_eui)=UPPER(?) AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') ORDER BY commanded_at DESC",
      [row.deveui]
    );
    // The cancel's own rule (dispatch.cancellableOpen): a CLOSE owner and a run already reported
    // over are not shown as a pending open.
    const active = candidates.find((candidate) => dispatch.cancellableOpen(candidate));
    if (!active) {
      row.active_expectation_id = null;
      row.active_reconciliation_state = null;
      row.active_commanded_at = null;
      row.active_expected_close_at = null;
      row.active_duration_seconds = null;
      row.active_trigger = null;
      continue;
    }
    row.active_expectation_id = active.expectation_id;
    row.active_reconciliation_state = active.reconciliation_state;
    row.active_commanded_at = active.commanded_at;
    row.active_expected_close_at = active.expected_close_at;
    row.active_duration_seconds = active.duration_seconds;
    row.active_trigger = active.trigger;
  }
  return rows;
}

async function recentUplinkTimes(db, deviceEui, nowDate) {
  const since = new Date(nowDate.getTime() - 48 * 3600000).toISOString();
  const nextDay = new Date(nowDate.getTime() + 86400000).toISOString().slice(0, 10);
  // The date bounds use the per-valve timestamp index. Compare instants before
  // LIMIT so SQLite's space-separated timestamps and ISO reports sort together.
  const rows = await db.all('SELECT recorded_at FROM device_data WHERE deveui=? AND recorded_at >= ? AND recorded_at < ? AND julianday(recorded_at) BETWEEN julianday(?) AND julianday(?) ORDER BY julianday(recorded_at) DESC LIMIT 10', [deviceEui, since.slice(0, 10), nextDay, since, nowDate.toISOString()]);
  return rows.map((row) => row.recorded_at);
}

function hasTransportAttemptEvidence(transport) {
  return Boolean(transport && (['ATTEMPTED', 'UNKNOWN'].includes(transport.phase)
    || transport.attempt_receipt
    || (transport.attempted_at && transport.phase && !['INTENT', 'SNAPSHOT'].includes(transport.phase))));
}

// Persist only these JSON fields atomically: a listing must not overwrite a
// concurrent enqueue receipt or observation. Every reader then uses the winner.
async function onceConfirmationDeadline(db, row, transport, now, legacySkip = null) {
  const read = (state) => parseAckInstant(state.once_confirm_by) != null
    && Number.isFinite(state.once_interval_minutes)
    ? { confirmBy: state.once_confirm_by, interval: state.once_interval_minutes } : null;
  const existing = read(transport);
  if (existing) return existing;
  const attemptedAt = row.attempted_at || row.dispatch_attempted_at || transport.attempted_at || row.fire_at;
  // Anchor the history window to the attempt, excluding later uplinks.
  const at = new Date(parseAckInstant(attemptedAt) ?? now.getTime());
  const { confirmationDeadline } = require('./workers');
  const deadline = confirmationDeadline({ attemptedAt, fireAt: row.fire_at, now: at,
    uplinkTimes: await recentUplinkTimes(db, row.device_eui, at) });
  // Older SKIPs already recorded a fixed window; retain that audit boundary.
  if (legacySkip && parseAckInstant(legacySkip.confirm_by) != null) {
    deadline.confirmBy = legacySkip.confirm_by;
    if (Number.isFinite(legacySkip.interval)) deadline.interval = legacySkip.interval;
  }
  if (!row.expectation_id) return deadline;
  await db.run(`UPDATE valve_actuation_expectations SET transport_json=json_set(transport_json,
    '$.once_confirm_by',?,'$.once_interval_minutes',?) WHERE expectation_id=? AND json_valid(transport_json)
    AND json_extract(transport_json,'$.once_confirm_by') IS NULL`, [deadline.confirmBy, deadline.interval, row.expectation_id]);
  const saved = await db.get('SELECT transport_json FROM valve_actuation_expectations WHERE expectation_id=?', [row.expectation_id]);
  return saved ? read(JSON.parse(saved.transport_json)) || deadline : deadline;
}

async function listSchedules(db, deviceEui, { now = new Date() } = {}) {
  const rows = await db.all(`SELECT vs.*, i.state AS dispatch_state, i.command_id AS dispatch_command_id, i.created_at AS dispatch_created_at, i.attempted_at AS dispatch_attempted_at,
    vae.expectation_id, vae.transport_json AS dispatch_transport_json
    FROM valve_schedules vs LEFT JOIN valve_once_dispatch_intents i ON i.schedule_uuid=vs.schedule_uuid
    LEFT JOIN valve_actuation_expectations vae ON vae.command_id=i.command_id
    WHERE UPPER(vs.device_eui)=UPPER(?) AND vs.deleted_at IS NULL ORDER BY vs.kind, vs.start_time, vs.fire_at`, [deviceEui]);
  for (const row of rows) {
    row.awaiting_confirmation_until = null;
    let transport;
    try { transport = row.dispatch_transport_json ? JSON.parse(row.dispatch_transport_json) || {} : {}; }
    catch (_) { transport = {}; }
    // Persisted settlement is authoritative, including preclaim expiry. Legacy
    // intent timestamps alone do not prove that dispatch reached enqueue.
    const attempted = hasTransportAttemptEvidence(transport);
    row.once_proof = ['receipt','queue','observed_open'].includes(transport.proof) ? transport.proof : null;
    const settlement = ['uncertain', 'missed'].includes(transport.once_settlement)
      ? transport.once_settlement : attempted ? 'uncertain' : 'missed';
    row.once_outcome = row.once_state === 'SKIPPED' && row.dispatch_state === 'SKIPPED' ? settlement : null;
    row.dispatch_attempted_at = row.dispatch_attempted_at || transport.attempted_at || null;
    if (row.kind === 'ONCE' && row.once_state === 'PENDING' && ['UNKNOWN', 'ATTEMPTED'].includes(row.dispatch_state)) {
      if (attempted) {
        const deadline = await onceConfirmationDeadline(db, row, transport, now);
        if (parseAckInstant(deadline.confirmBy) >= now.getTime()) row.awaiting_confirmation_until = deadline.confirmBy;
      }
    }
    delete row.dispatch_transport_json;
    delete row.expectation_id;
  }
  return rows;
}

async function listPoliciesForSchedules(db, schedules) {
  const ids = [...new Set((schedules || []).map((s) => s && s.condition_policy_uuid).filter(Boolean).map(String))];
  if (!ids.length) return [];
  return db.all('SELECT policy_uuid, deleted_at, enabled FROM irrigation_policies WHERE policy_uuid IN (' + ids.map(() => '?').join(',') + ')', ids);
}

const SETTINGS_DEFAULTS = { strega_generation: 'GEN1', flow_rate_lpm: null, flow_rate_source: null, default_open_minutes: null, scheduler_status: 'ACTIVE', skip_today_date: null, last_clock_sync_queued_at: null, last_clock_sync_acked_at: null };

function parseAckInstant(value) {
  if (value instanceof Date) return value.getTime();
  if (typeof value !== 'string') return null;
  const text = value.includes('T') ? value : value.replace(' ', 'T') + 'Z';
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : null;
}

function parseControl(value) {
  if (value == null || value === '') return {};
  let out;
  try { out = typeof value === 'string' ? JSON.parse(value) : value; } catch (_) { throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' }); }
  if (!out || typeof out !== 'object' || Array.isArray(out)) throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
  if (out.opaque !== undefined && !Array.isArray(out.opaque)) throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
  if (out.flushes !== undefined && !Array.isArray(out.flushes)) throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
  for (const key of ['required_push_ids', 'predecessor_push_ids']) {
    if (out[key] !== undefined && (!Array.isArray(out[key]) || out[key].some((id) => typeof id !== 'string' || !id))) throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
  }
  if (out.readiness !== undefined && (!out.readiness || typeof out.readiness !== 'object' || Array.isArray(out.readiness))) throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
  if (out.incident !== undefined) parseIncident(out.incident);
  if (out.lifecycle_clear !== undefined) parseLifecycleClear(out.lifecycle_clear);
  if (out.mode === 'LIFECYCLE_CLEAR') {
    if (!out.lifecycle_clear || out.desired_revision !== out.lifecycle_clear.revision) {
      throw Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
    }
  }
  return out;
}

function lifecycleMalformed() {
  return Object.assign(new Error('conditional_control_malformed'), { code: 'conditional_control_malformed' });
}

function lifecycleString(value) {
  return typeof value === 'string' && value.trim().length > 0;
}

function lifecycleNullableString(value) {
  return value == null || lifecycleString(value);
}

function lifecycleInteger(value) {
  return Number.isInteger(value) && value >= 0;
}

function lifecycleNullableInteger(value) {
  return value == null || lifecycleInteger(value);
}

function lifecycleScheduleShape(schedule, deviceEui) {
  return Boolean(schedule && typeof schedule === 'object' && !Array.isArray(schedule)
    && lifecycleString(schedule.schedule_uuid)
    && schedule.device_eui === deviceEui
    && ['WEEKLY', 'ONCE'].includes(schedule.kind)
    && lifecycleNullableString(schedule.label)
    && lifecycleNullableInteger(schedule.weekdays_mask)
    && (schedule.weekdays_mask == null || schedule.weekdays_mask <= 127)
    && lifecycleNullableString(schedule.start_time)
    && lifecycleNullableString(schedule.fire_at)
    && typeof schedule.duration_minutes === 'number'
    && Number.isFinite(schedule.duration_minutes)
    && schedule.duration_minutes >= 0
    && lifecycleString(schedule.timezone)
    && [0, 1].includes(schedule.enabled)
    && lifecycleNullableString(schedule.once_state)
    && lifecycleNullableString(schedule.once_fired_at)
    && lifecycleInteger(schedule.sync_version)
    && lifecycleNullableString(schedule.deleted_at)
    && lifecycleNullableString(schedule.condition_policy_uuid)
    && lifecycleNullableString(schedule.effective_from));
}

function parseLifecycleClear(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value) || value.v !== 1
      || !lifecycleString(value.revision) || !['PENDING', 'READY', 'SUPERSEDED'].includes(value.state)
      || !lifecycleString(value.reason) || !lifecycleString(value.prepared_at)) throw lifecycleMalformed();
  const device = value.device;
  if (!device || typeof device !== 'object' || Array.isArray(device)
      || !lifecycleInteger(device.row_id) || !/^[0-9A-F]{16}$/.test(device.device_eui || '')
      || device.type_id !== 'STREGA_VALVE' || (device.user_id != null && !lifecycleInteger(device.user_id))
      || (device.irrigation_zone_id != null && !lifecycleInteger(device.irrigation_zone_id))
      || !lifecycleNullableString(device.deleted_at)) throw lifecycleMalformed();
  if (!['GEN1', 'GEN2'].includes(value.generation)) throw lifecycleMalformed();
  if (value.zone !== null) {
    const zone = value.zone;
    if (!zone || typeof zone !== 'object' || Array.isArray(zone) || !lifecycleString(zone.zone_uuid)
        || !lifecycleInteger(zone.sync_version) || !lifecycleNullableString(zone.deleted_at)) throw lifecycleMalformed();
  }
  if (value.policy !== null) {
    const policy = value.policy;
    if (!policy || typeof policy !== 'object' || Array.isArray(policy) || !lifecycleString(policy.policy_uuid)
        || !lifecycleInteger(policy.sync_version) || ![0, 1].includes(policy.enabled)
        || !lifecycleNullableString(policy.deleted_at)) throw lifecycleMalformed();
  }
  if (!Array.isArray(value.retired_schedules) || !Array.isArray(value.live_schedule_snapshot)) throw lifecycleMalformed();
  const deviceEui = device.device_eui;
  if (value.retired_schedules.some((schedule) => !lifecycleScheduleShape(schedule, deviceEui))
      || value.live_schedule_snapshot.some((schedule) => !lifecycleScheduleShape(schedule, deviceEui))) throw lifecycleMalformed();
  return value;
}

function parseIncident(value) {
  if (value == null) return null;
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  if (typeof value.incident_id !== 'string' || !value.incident_id || typeof value.physical_run_reference !== 'string' || !value.physical_run_reference) {
    throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  }
  if (typeof value.ended !== 'boolean' || !['OPEN', 'ENDED', 'RECONCILED'].includes(value.state)) {
    throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  }
  if (value.ended && (typeof value.ended_at !== 'string' || !Number.isFinite(parseAckInstant(value.ended_at)))) {
    throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  }
  if (value.reconciled_at != null && (typeof value.reconciled_at !== 'string' || !Number.isFinite(parseAckInstant(value.reconciled_at)))) {
    throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  }
  if (value.retry_revision !== undefined && value.retry_revision !== null
      && (typeof value.retry_revision !== 'string' || !value.retry_revision.trim())) {
    throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  }
  if (value.state === 'OPEN' && value.ended) throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  if (value.state !== 'OPEN' && !value.ended) throw Object.assign(new Error('conditional_incident_malformed'), { code: 'conditional_incident_malformed' });
  return value;
}

async function conditionalControl(db, deviceEui) {
  const row = await db.get('SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [deviceEui]);
  return parseControl(row && row.conditional_control_json);
}

async function writeConditionalControl(db, deviceEui, control) {
  const eui = String(deviceEui).toUpperCase();
  const validated = parseControl(control);
  if (validated.incident !== undefined) parseIncident(validated.incident);
  await db.run('INSERT OR IGNORE INTO valve_settings(device_eui) VALUES (?)', [eui]);
  await db.run("UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime('now') WHERE device_eui=?", [JSON.stringify(validated), eui]);
}

async function writeConditionalControlIfRevisionTx(tx, deviceEui, revision, control, expectedRaw) {
  const eui = String(deviceEui).toUpperCase();
  const row = await tx.get('SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [eui]);
  const current = parseControl(row && row.conditional_control_json);
  if (current.incident !== undefined) parseIncident(current.incident);
  if (control.incident !== undefined) parseIncident(control.incident);
  if (!revision || current.desired_revision !== revision) return false;
  const raw = row && row.conditional_control_json != null ? row.conditional_control_json : null;
  if (raw == null) return false;
  if (expectedRaw !== undefined && raw !== expectedRaw) return false;
  const nextRaw = JSON.stringify(control);
  await tx.run("UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime('now') WHERE device_eui=? AND conditional_control_json=?", [nextRaw, eui, raw]);
  const after = await tx.get('SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [eui]);
  return !!after && after.conditional_control_json === nextRaw;
}

async function writeConditionalControlIfRevision(db, deviceEui, revision, control) {
  const eui = String(deviceEui).toUpperCase();
  const row = await db.get('SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [eui]);
  const expectedRaw = row && row.conditional_control_json != null ? row.conditional_control_json : null;
  if (typeof db.transaction === 'function') {
    try { return await db.transaction((tx) => writeConditionalControlIfRevisionTx(tx, eui, revision, control, expectedRaw)); }
    catch (error) {
      if (/cannot start a transaction within a transaction|database is locked/i.test(String(error && error.message || error))) return false;
      throw error;
    }
  }
  return writeConditionalControlIfRevisionTx(db, eui, revision, control, expectedRaw);
}

async function updateConditionalIncidentTx(tx, deviceEui, patch) {
  const eui = String(deviceEui).toUpperCase();
  const row = await tx.get('SELECT conditional_control_json FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [eui]);
  const control = parseControl(row && row.conditional_control_json);
  const current = control.incident == null ? null : parseIncident(control.incident);
  if (!current && (!patch || !patch.incident_id || !patch.physical_run_reference)) {
    throw Object.assign(new Error('conditional_incident_required'), { code: 'conditional_incident_required' });
  }
  const next = parseIncident({ ...(current || {}), ...(patch || {}) });
  control.incident = next;
  if (row) await tx.run('UPDATE valve_settings SET conditional_control_json=?, updated_at=datetime(\'now\') WHERE device_eui=?', [JSON.stringify(control), eui]);
  else await tx.run('INSERT INTO valve_settings(device_eui, conditional_control_json) VALUES (?,?)', [eui, JSON.stringify(control)]);
  return next;
}

async function getSettings(db, deviceEui) {
  const row = await db.get('SELECT * FROM valve_settings WHERE UPPER(device_eui)=UPPER(?)', [deviceEui]);
  return Object.assign({}, SETTINGS_DEFAULTS, row || {}, { device_eui: String(deviceEui).toUpperCase() });
}

const SETTINGS_COLUMNS = ['strega_generation', 'flow_rate_lpm', 'flow_rate_source', 'flow_rate_updated_at', 'default_open_minutes', 'scheduler_status', 'skip_today_date', 'last_clock_sync_queued_at', 'last_clock_sync_acked_at'];

// Subset of SETTINGS_COLUMNS that is part of the synced ValveSettings resource (
// cloud full-parity Task P2-E1, migration 0025's trigger pair). last_clock_sync_queued_at/
// acked_at are edge-local push-tracking bookkeeping written on nearly every scheduler tick
// for a GEN2 valve (push.js/workers.js), and flow_rate_updated_at is a companion timestamp
// for flow_rate_lpm/flow_rate_source, not itself a resource field. sync_version is only
// bumped -- and the trg_sync_valve_settings_outbox_ai/_au triggers only fire -- when a
// write actually touches one of these; otherwise a routine 10-minute clock-sync push would
// flood sync_outbox with events the cloud contract does not even model.
const SYNCED_SETTINGS_COLUMNS = ['strega_generation', 'flow_rate_lpm', 'flow_rate_source', 'default_open_minutes', 'scheduler_status', 'skip_today_date'];

async function upsertSettings(db, deviceEui, patch) {
  const cols = SETTINGS_COLUMNS.filter((c) => Object.prototype.hasOwnProperty.call(patch || {}, c));
  if (!cols.length) return;
  const eui = String(deviceEui).toUpperCase();
  await db.run('INSERT OR IGNORE INTO valve_settings(device_eui) VALUES (?)', [eui]);
  const bumpSyncVersion = cols.some((c) => SYNCED_SETTINGS_COLUMNS.includes(c));
  // datetime('now') (space-separated), not a hand-rolled ISO strftime: this matches the
  // column's own DEFAULT (datetime('now')) so every write to valve_settings.updated_at is the
  // same format, regardless of whether the row was just INSERTed or is being UPDATEd here.
  const setClause = cols.map((c) => c + '=?').join(', ')
    + (bumpSyncVersion ? ', sync_version = COALESCE(sync_version,0)+1' : '')
    + ", updated_at=datetime('now')";
  await db.run('UPDATE valve_settings SET ' + setClause + ' WHERE device_eui=?', cols.map((c) => patch[c]).concat([eui]));
}

// node:sqlite's DatabaseSync/StatementSync rejects `undefined` bind params (must be `null`);
// optional columns (label, weekdays_mask, start_time, fire_at) are legitimately absent for
// the WEEKLY/ONCE variant that doesn't use them, so normalize undefined -> null here.
function n(v) { return v === undefined ? null : v; }

async function insertSchedule(db, r) {
  await db.run(
    'INSERT INTO valve_schedules(schedule_uuid, device_eui, kind, label, weekdays_mask, start_time, fire_at, duration_minutes, timezone, enabled, once_state) VALUES (?,?,?,?,?,?,?,?,?,?,?)',
    [r.schedule_uuid, String(r.device_eui).toUpperCase(), r.kind, n(r.label), n(r.weekdays_mask), n(r.start_time), n(r.fire_at), r.duration_minutes, r.timezone, r.enabled, r.kind === 'ONCE' ? 'PENDING' : null]
  );
}

const SCHEDULE_COLUMNS = ['label', 'weekdays_mask', 'start_time', 'fire_at', 'duration_minutes', 'timezone', 'enabled', 'once_state', 'once_fired_at'];

// (F144) Every valve on a gateway shares ONE valve_schedules table and schedule_uuid is
// globally UNIQUE in it, so a write that matches on schedule_uuid alone can land on another
// valve's row. The owning device_eui is therefore part of the key for every schedule write,
// not a caller-side convention: a scope that names the wrong valve matches nothing (0 rows,
// no sync_version bump), and a missing scope is a programming error that throws rather than
// silently degrading to uuid-only matching. Callers that hold the row already (api.js's
// routes, workers.js's ONCE tick) pass the EUI they looked it up with; cloud-commands.js
// passes the EUI the command addressed.
const EUI_SCOPE_RE = /^[0-9A-F]{16}$/;

function onceFireAtImmutableError() {
  const error = new Error('A live terminal ONCE schedule cannot change fire_at; delete and revive it with the new time.');
  error.code = 'once_fire_at_immutable';
  error.statusCode = 409;
  return error;
}

function scheduleScope(deviceEui, fnName) {
  const eui = String(deviceEui == null ? '' : deviceEui).trim().toUpperCase();
  if (!EUI_SCOPE_RE.test(eui)) throw new Error(fnName + ': a 16-hex deviceEui scope is required');
  return eui;
}

// Callers cannot rely on a change count here: the live osi-db-helper facade's run() resolves
// undefined, so these deliberately return nothing. Whether the row existed/was updated is the
// caller's job to check (e.g. re-SELECT), not something this function can report.
async function updateSchedule(db, scheduleUuid, patch, deviceEui) {
  const eui = scheduleScope(deviceEui, 'updateSchedule');
  const cols = SCHEDULE_COLUMNS.filter((c) => Object.prototype.hasOwnProperty.call(patch || {}, c));
  if (!cols.length) return;
  const hasFireAt = Object.prototype.hasOwnProperty.call(patch || {}, 'fire_at');
  const fireAt = hasFireAt ? n(patch.fire_at) : null;
  const terminalFence = hasFireAt
    ? " AND (kind <> 'ONCE' OR once_state IS NULL OR once_state NOT IN ('FIRED','SKIPPED') OR fire_at=?)"
    : '';
  const params = cols.map((c) => patch[c]).concat(hasFireAt ? [scheduleUuid, eui, fireAt] : [scheduleUuid, eui]);
  // datetime('now'), matching valve_schedules.updated_at/created_at's own DEFAULT (datetime('now')).
  await db.run('UPDATE valve_schedules SET ' + cols.map((c) => c + '=?').join(', ') + ", sync_version = COALESCE(sync_version,0)+1, updated_at=datetime('now') WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL" + terminalFence, params);
  if (hasFireAt) {
    const after = await db.get('SELECT kind, fire_at, once_state FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL', [scheduleUuid, eui]);
    if (after && after.kind === 'ONCE' && ['FIRED', 'SKIPPED'].includes(after.once_state) && after.fire_at !== fireAt) throw onceFireAtImmutableError();
  }
}

// A cloud upsert without deleted_at means the desired state is live. Tombstones retain their
// globally unique UUID and owner, so revival must clear deleted_at in the same scoped write as
// the validated schedule fields. The live osi-db-helper facade's run() resolves undefined;
// re-read the row so callers can distinguish a row that actually became live from a missed
// update (the test facade also exposes changes, which is checked when available).
async function reviveSchedule(db, scheduleUuid, patch, deviceEui) {
  const eui = scheduleScope(deviceEui, 'reviveSchedule');
  const cols = ['kind'].concat(SCHEDULE_COLUMNS).filter((c) => Object.prototype.hasOwnProperty.call(patch || {}, c));
  const result = await db.run(
    'UPDATE valve_schedules SET ' + cols.map((c) => c + '=?').concat(['deleted_at=NULL', 'sync_version=COALESCE(sync_version,0)+1', "updated_at=datetime('now')"]).join(', ') +
      ' WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NOT NULL',
    cols.map((c) => patch[c]).concat([scheduleUuid, eui])
  );
  if (result && Object.prototype.hasOwnProperty.call(result, 'changes') && Number(result.changes) !== 1) return false;
  const row = await db.get('SELECT kind, label, weekdays_mask, start_time, fire_at, duration_minutes, timezone, enabled, once_state, once_fired_at, deleted_at FROM valve_schedules WHERE schedule_uuid=? AND UPPER(device_eui)=?', [scheduleUuid, eui]);
  if (!row || row.deleted_at !== null) return false;
  return cols.every((c) => row[c] === (patch[c] === undefined ? null : patch[c]));
}

async function softDeleteSchedule(db, scheduleUuid, deviceEui) {
  const eui = scheduleScope(deviceEui, 'softDeleteSchedule');
  await db.run("UPDATE valve_schedules SET deleted_at=datetime('now'), sync_version=COALESCE(sync_version,0)+1, updated_at=datetime('now') WHERE schedule_uuid=? AND UPPER(device_eui)=? AND deleted_at IS NULL", [scheduleUuid, eui]);
}

// CMD-04 PR0 (owner decision Q02 = (c)): a LOST push is a row of the latest snapshot that the
// 24 h sweep found unacknowledged -- the valve may not hold that plan. 0022's CHECK on
// valve_schedule_pushes.state admits only QUEUED/ACKED/FAILED/SUPERSEDED, and widening it is a
// table rebuild, so LOST is stored as state FAILED with one of these errors and read back as
// LOST (isLostRow, weekdayPushStates). 'stale_unconfirmed' is what failStalePushes writes;
// 'not_resent_q02c' is the flush-loss reason markFlushedSnapshotLost writes when a cancel or
// unclaim flush drops a snapshot that was already on the air (R5 H1). Same strings as the conditional-scheduling branch.
const LOST_STALE = 'stale_unconfirmed';
const LOST_NOT_RESENT = 'not_resent_q02c';
const LOST_REASONS = [LOST_STALE, LOST_NOT_RESENT];
function isLostRow(r) { return !!r && r.state === 'FAILED' && LOST_REASONS.includes(r.error); }

// A DAYMASK_PLAN row's mask, decoded from its payload's first hex byte, with the 0x80
// "all-days" sentinel normalized to the literal 7-bit mask (0x7F) it represents.
function daymaskOf(payloadHex) {
  const raw = parseInt(String(payloadHex).slice(0, 2), 16);
  return raw === 0x80 ? 0x7F : raw;
}

// (CMD-04 PR0) lastPushHashes, the per-weekday diff basis, is gone: every compile is now a full
// snapshot (push.compileAndQueue), so nothing decides "already pushed" any more.

async function insertPushes(db, rows) {
  for (const r of rows) {
    const transportJson = r.transport_json == null ? null : (typeof r.transport_json === 'string' ? r.transport_json : JSON.stringify(r.transport_json));
    await db.run('INSERT INTO valve_schedule_pushes(push_id, device_eui, purpose, weekday, fport, payload_hex, plan_hash, transport_json) VALUES (?,?,?,?,?,?,?,?)', [r.push_id, String(r.device_eui).toUpperCase(), r.purpose, r.weekday, r.fport, r.payload_hex, r.plan_hash, transportJson]);
  }
}

// CRITICAL 1 (review round 1): SQLite's CAST does not parse hex text — CAST(('0x'||'80') AS
// INTEGER) is 0, not 128 — so the old SQL-side mask-equality WHERE clause here never matched
// and the DAYMASK_PLAN branch was dead code: a forced GEN2 re-push left two QUEUED rows for
// the same plan, which failStalePushes later turned into a spurious FAILED entry. Separately,
// exact-mask equality would have been the wrong comparison anyway (CRITICAL 2): regrouping
// means a new push's mask can legitimately differ from an old QUEUED row's mask while still
// covering some of the same weekdays, so a row must be superseded whenever its mask
// *intersects* the new push's mask, not only when it matches exactly. Both are fixed by
// decoding masks and intersecting them in JS, then superseding by push_id.
async function supersedeQueuedGen2(db, deviceEui, daymask) {
  const rows = await db.all("SELECT push_id, payload_hex FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose='DAYMASK_PLAN' AND state='QUEUED'", [deviceEui]);
  const newMask = daymask === 0x80 ? 0x7F : daymask;
  for (const r of rows) {
    if ((daymaskOf(r.payload_hex) & newMask) !== 0) {
      await db.run("UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE push_id=?", [r.push_id]);
    }
  }
}

async function supersedeQueued(db, deviceEui, purpose, weekdayOrMask) {
  if (purpose === 'WEEKDAY_PLAN') {
    return db.run("UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE UPPER(device_eui)=UPPER(?) AND purpose='WEEKDAY_PLAN' AND weekday=? AND state='QUEUED'", [deviceEui, weekdayOrMask]);
  }
  if (purpose === 'DAYMASK_PLAN') {
    return supersedeQueuedGen2(db, deviceEui, weekdayOrMask);
  }
  return db.run("UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE UPPER(device_eui)=UPPER(?) AND purpose=? AND state='QUEUED'", [deviceEui, purpose]);
}

function parseTransportJson(value) {
  if (value == null || value === '') return null;
  try {
    const parsed = typeof value === 'string' ? JSON.parse(value) : value;
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed : null;
  } catch (_) {
    return null;
  }
}

// R3-M2 (night run, matching CMD-04 PR0 on main): a queue flush that removed an unconfirmed
// CLOCK_SYNC marks it SUPERSEDED and clears last_clock_sync_queued_at, so the next clock tick
// computes a fresh one at its own time. The flushed payload is never replayed.
async function supersedeFlushedClock(db, deviceEui, flushId) {
  if (!flushId) return 0;
  const rows = await db.all("SELECT push_id, transport_json FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose='CLOCK_SYNC' AND state='QUEUED'", [deviceEui]);
  let superseded = 0;
  for (const row of rows) {
    const transport = parseTransportJson(row.transport_json);
    if (!transport || transport.invalidated_by_flush !== flushId) continue;
    await db.run("UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE push_id=? AND state='QUEUED'", [row.push_id]);
    superseded += 1;
  }
  if (superseded) await upsertSettings(db, deviceEui, { last_clock_sync_queued_at: null });
  return superseded;
}

// A device ACK arrives in the uplink that follows the delivery; one handed off longer ago
// than this cannot still be answered.
const ACK_CORRELATION_WINDOW_MS = 24 * 3600 * 1000;

// True when a completed flush removed this row's item while it was still unsent, so the device
// never got it and it cannot own an ACK. R3-B1: the proof is persisted on the row at its first
// invalidation (unsent_in_snapshot, never overwritten); rows from before that read every
// COMPLETE flush snapshot instead of only the last stamp, since ChirpStack queue ids are unique
// per item. A flush that did not complete proves nothing: its snapshot item may still be queued.
// The flush call follows the snapshot within one ChirpStack round trip; that residual race is
// documented in the night-run W8 report.
function provenUndelivered(transport, flushes) {
  if (!transport || !transport.queue_id) return false;
  // Only a proof a completed flush stamped short-circuits (R3-M5); without one, scan.
  if (transport.first_invalidated_by_flush != null && transport.unsent_in_snapshot === true) return true;
  if (transport.first_invalidated_by_flush != null && transport.unsent_in_snapshot === false) return false;
  if (!transport.invalidated_by_flush) return false;
  return (Array.isArray(flushes) ? flushes : []).some((intent) => intent
    && (intent.status === 'COMPLETE' || intent.result_status === 'COMPLETE')
    && Array.isArray(intent.captured_snapshot)
    && intent.captured_snapshot.some((item) => item && (item.id || item.queue_id || item.queueId) === transport.queue_id && !(item.isPending || item.is_pending)));
}

// The mode a scheduler-status order sets: 0 active, 1 skip today, 2 paused.
function modeOfPayload(payloadHex) {
  return { '30': 0, '31': 1, '32': 2 }[String(payloadHex || '').replace(/^0x/i, '')];
}

// B-2 (night run): an ACK echoes only the port and a status, never the payload, so it is
// correlated by the order ChirpStack delivers a device queue in: first in, first out.
// Candidates are the rows on this port (and GEN1 weekday) that were handed off (ATTEMPTED,
// ACCEPTED or UNKNOWN), have not consumed an ACK yet (acked_at IS NULL), were attempted no
// later than the ACK and within ACK_CORRELATION_WINDOW_MS of it, and are not proven
// undelivered by a flush snapshot. SUPERSEDED and LOST rows stay candidates: a superseded
// plan may still be on its way to the valve, and its ACK must not be read as the newer one's.
// The oldest candidate owns the ACK when it is the only one, or when it is certainly still
// queued ahead of the others (ACCEPTED with a queue id, untouched by any flush). Otherwise
// the ACK is ambiguous: the oldest candidate consumes it (acked_at, 'ack_ambiguous') and the
// next one is annotated 'ack_ambiguous'; neither is ACKED, so conditional readiness cannot
// become READY from it. The newer row stays a candidate, so its own later ACK still confirms
// it; unconfirmed at the 24-hour sweep, it becomes LOST.
// The live osi-db-helper facade's run() resolves undefined (no change count), so ackPush
// counts via SELECT-then-UPDATE instead of trusting run()'s return value.
async function ackPushTx(db, deviceEui, purpose, fport, weekdayOrNull, status, atIso, options) {
  const opts = options || {};
  const received = parseAckInstant(atIso);
  if (!Number.isFinite(received)) return 0;
  const control = await conditionalControl(db, deviceEui);
  const required = new Set(Array.isArray(control.required_push_ids) ? control.required_push_ids : []);
  const isPlan = purpose === 'WEEKDAY_PLAN' || purpose === 'DAYMASK_PLAN';
  const where = weekdayOrNull == null ? '' : ' AND weekday=?';
  const selParams = [deviceEui, purpose, fport].concat(weekdayOrNull == null ? [] : [weekdayOrNull]);
  const rows = await db.all("SELECT * FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose=? AND fport=? AND state IN ('QUEUED','SUPERSEDED','FAILED','LOST') AND acked_at IS NULL" + where + ' ORDER BY rowid ASC', selParams);
  const settings = await getSettings(db, deviceEui);
  // A GEN1 valve answers a mode order (port 21) with the mode it was sent, so only an order for
  // that mode can own the answer. Any other answer changes nothing: the order stays unconfirmed
  // and becomes LOST at the 24-hour sweep. An order with an ack_status was answered before.
  const gen1Mode = purpose === 'SCHEDULER_STATUS' && String(opts.generation || settings.strega_generation || 'GEN1').toUpperCase() !== 'GEN2';
  const candidates = [];
  for (const candidate of rows) {
    if (candidate.state === 'FAILED' && !isLostRow(candidate)) continue;
    if (gen1Mode && (candidate.ack_status != null || modeOfPayload(candidate.payload_hex) !== status)) continue;
    const transport = parseTransportJson(candidate.transport_json);
    if (!transport || !['ATTEMPTED', 'ACCEPTED', 'UNKNOWN'].includes(transport.phase)) continue;
    const attempted = parseAckInstant(transport.attempted_at);
    if (!Number.isFinite(attempted) || received < attempted || received - attempted > ACK_CORRELATION_WINDOW_MS) continue;
    if (provenUndelivered(transport, control.flushes)) continue;
    candidates.push({ row: candidate, transport });
  }
  if (!candidates.length) return 0;
  const first = candidates[0];
  const queuedAhead = first.transport.phase === 'ACCEPTED' && first.transport.queue_id && !first.transport.invalidated_by_flush;
  if (candidates.length > 1 && !queuedAhead) {
    // Neither row changes state: the oldest consumes the ACK (acked_at), the next is annotated
    // and stays a candidate. A row of the latest compile that is still unconfirmed at the
    // 24-hour sweep becomes LOST there.
    await db.run("UPDATE valve_schedule_pushes SET ack_status=?, acked_at=?, error='ack_ambiguous' WHERE push_id=?",
      [status, atIso, first.row.push_id]);
    await db.run("UPDATE valve_schedule_pushes SET error='ack_ambiguous' WHERE push_id=?",
      [candidates[1].row.push_id]);
    return 0;
  }
  const row = first.row;
  // CMD-04 PR0: a snapshot still waiting out the debounce window has not been sent, so an ACK
  // arriving now answers an earlier push and must not confirm the new row. On the transport
  // path such a row has no transport phase yet and is never a candidate above; this check keeps
  // the rule independent of that.
  const pendingSnap = await getSnapshotPending(db, deviceEui);
  if (pendingSnap && pendingSnap.push_ids.includes(row.push_id)) return 0;
  const conditionalRow = isPlan && required.has(row.push_id);
  const generation = String(opts.generation || (conditionalRow ? control.generation : settings.strega_generation) || 'GEN1').toUpperCase();
  let positive = false;
  let unresolved = false;
  if (conditionalRow) {
    // The caller's conditional clear rule applies to both generations (B-2: GEN2 used to skip
    // it). Without one, a GEN2 clear is checked against its own payload (the all-days 0x80
    // clear) and status 1; a GEN1 ACK stays unresolved, as before.
    if (typeof opts.verifiedRule === 'function') positive = opts.verifiedRule({ row, status, generation: opts.generationIdentity || null }) === true;
    else if (generation === 'GEN2') positive = status === 1 && String(row.payload_hex || '').replace(/^0x/i, '').toUpperCase() === '80';
    else unresolved = true;
  } else if (generation === 'GEN2') {
    if (purpose === 'SCHEDULER_STATUS') {
      positive = status != null && status === modeOfPayload(row.payload_hex);
    } else positive = status === 1;
  } else if (purpose === 'WEEKDAY_PLAN' || purpose === 'CLOCK_SYNC') positive = status === 1;
  else if (purpose === 'SCHEDULER_STATUS') positive = true; // matched by its mode above
  if (unresolved) {
    await db.run("UPDATE valve_schedule_pushes SET ack_status=?, error=? WHERE push_id=?", [status, 'ack_protocol_unverified', row.push_id]);
    return 0;
  }
  if (!positive) {
    await db.run("UPDATE valve_schedule_pushes SET state=CASE WHEN state='SUPERSEDED' THEN 'SUPERSEDED' ELSE 'FAILED' END, ack_status=?, acked_at=?, error=? WHERE push_id=?", [status, atIso, 'negative_ack', row.push_id]);
    return 0;
  }
  await db.run("UPDATE valve_schedule_pushes SET state='ACKED', ack_status=?, acked_at=?, error=NULL WHERE push_id=?", [status, atIso, row.push_id]);
  return 1;
}

async function ackPush(db, deviceEui, purpose, fport, weekdayOrNull, status, atIso, options) {
  if (typeof db.transaction === 'function') return db.transaction((tx) => ackPushTx(tx, deviceEui, purpose, fport, weekdayOrNull, status, atIso, options));
  return ackPushTx(db, deviceEui, purpose, fport, weekdayOrNull, status, atIso, options);
}

async function failStalePushes(db, olderThanIso) {
  // (C2) queued_at is the DB's own datetime('now') default (space-separated); olderThanIso is
  // an ISO instant built by the caller. A raw string comparison mixes formats: at the
  // date/time separator, ' ' (0x20) always sorts below 'T' (0x54) — below every digit, in fact
  // — so on any day the two values happen to share, a genuinely-fresh space-form queued_at
  // reads as "less than" the ISO cutoff regardless of the actual clock time, failing healthy
  // pushes early. Wrapping both sides in datetime() normalizes them to the same canonical form
  // before comparing.
  // CMD-04 PR0: a plan or scheduler-status row still QUEUED here belongs to the latest snapshot
  // (every compile supersedes the older ones), so it becomes LOST ('stale_unconfirmed') and is
  // surfaced; nothing re-sends it. A CLOCK_SYNC keeps the plain 'no_ack_24h' failure.
  return db.run("UPDATE valve_schedule_pushes SET state='FAILED', error=CASE WHEN purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN','SCHEDULER_STATUS') THEN ? ELSE 'no_ack_24h' END WHERE state='QUEUED' AND datetime(queued_at) < datetime(?)", [LOST_STALE, olderThanIso]);
}

// P3-E1 review fix (IMPORTANT 1): devices with a QUEUED WEEKDAY_PLAN/DAYMASK_PLAN row past
// olderThanIso -- i.e. the set failStalePushes(olderThanIso) is about to flip to FAILED. Only
// those two purposes feed ValveRuntime.push_state (pushSummary/weekdayPushStates both filter to
// them), so this is deliberately narrower than failStalePushes' own fleet-wide, all-purposes
// UPDATE. Callers must SELECT this BEFORE calling failStalePushes (the UPDATE would otherwise
// have already erased the QUEUED state this query keys on), then emit once per returned
// device_eui afterward -- otherwise a valve whose plan push aged out with no ack shows "queued"
// in the cloud forever, since nothing else touches push_state until the next unrelated seam fires.
async function staleQueuedPlanDeviceEuis(db, olderThanIso) {
  const rows = await db.all(
    "SELECT DISTINCT device_eui FROM valve_schedule_pushes WHERE state='QUEUED' AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN','SCHEDULER_STATUS') AND datetime(queued_at) < datetime(?)",
    [olderThanIso]
  );
  return rows.map((r) => r.device_eui);
}

// (final-fix-wave IMPORTANT 1) The naive SUM(...)-over-30-days form counted every ACKED/QUEUED
// row across every purpose, so a plan re-edit within the window left the OLD (now-superseded-
// by-newer-row, but not state-SUPERSEDED because it was already ACKED) rows in the tally
// alongside the new ones, inflating "{{acked}} of {{total}}" (e.g. 7 acked + 7 queued = "7 of
// 14" instead of "0 of 7"), and mixed in CLOCK_SYNC/SCHEDULER_STATUS pushes that have nothing
// to do with the weekday plan. Fixed to latest-per-slot semantics, matching how the schedule
// dialog's own per-weekday badges are derived (latestPush() in ValveScheduleDialog.tsx): group
// rows by weekday slot (GEN1: the row's own `weekday`; GEN2: every weekday bit set in the
// row's decoded daymask, via daymaskOf()), keep only the
// newest row per slot, and count states from that reduced set. last_plan_queued_at/
// last_plan_acked_at are unrelated to the per-slot ratio and keep their prior semantics.
// PR-H: the 30-day lookback below used to be SQLite's own wall clock (bare `datetime('now',
// '-30 day')`), ignoring any clock a caller had injected for test determinism (runClockTick /
// runHousekeeping thread a `now` through workers.js precisely so a fixed test date produces
// deterministic results). A caller that fixes `now` in the past (or the future) got a filter
// window computed against the *real* current wall-clock time instead of its own `now`, so a
// row backdated relative to the injected clock could silently fall outside (or inside) the
// window depending only on how far the real clock has since moved from the fixture's date --
// workers.test.js's P3-E1 runClockTick regression is exactly this: a push backdated 3 days
// before a 2026-08-19 fixture `now` looks correctly within-window against that fixture, but
// drifts out of a *real* 30-day-ago cutoff as soon as the actual calendar date moves far enough
// past 2026-08-19. `now` is optional (ISO string or Date, default `new Date()`) so callers with
// no clock of their own keep exactly the previous (real-wall-clock) behaviour.
// Newest per slot means LAST INSERTED: every newest-per-slot read of valve_schedule_pushes
// (ackPush, pushSummary, weekdayPushStates, and queuedPushesById's
// oldest-first listing) orders by rowid alone. The ledger is append-only (no DELETE, no INSERT OR REPLACE;
// state changes are UPDATEs, which keep the rowid) and the table has no AUTOINCREMENT, so a
// new row always gets a rowid above every existing one: rowid order is insertion order, which
// is the order ChirpStack delivers downlinks in and therefore what the valve holds last.
// queued_at is the wrong key for two reasons. (F135) It is written only by the column default
// datetime('now'), whole seconds, so two recompiles inside one second tie and SQLite's sort
// does not promise an order for ties; the customer test gateway's harness hit that (a NACKed
// and a dropped-ACK recompile 0.4 s apart, GET /api/valves reporting queued 0 / acked 7 while
// three plan pushes sat QUEUED). And it is the gateway's wall clock, which can step backwards
// (see runHousekeeping's clock-jump detector): a push queued after the step carries an earlier
// timestamp than the push before it, and a queued_at-first order would keep treating the
// earlier push as current -- the old per-weekday diff (since replaced by full snapshots) would then skip re-pushing a weekday reverted to
// that earlier plan, leaving the valve on the plan it actually holds. queued_at still bounds
// the 30-day window below; it no longer decides which row is newest.
async function pushSummary(db, deviceEui, now) {
  const nowIso = now instanceof Date ? now.toISOString() : (now || new Date().toISOString());
  // CMD-04 PR0: the newest row per slot is picked over the whole ledger, not only the 30-day
  // window, so a LOST slot stays surfaced however old it is (Q02 (c): a lost plan is never
  // silently expired). The window still bounds QUEUED/ACKED/FAILED counting exactly as before:
  // a slot whose newest row is older than 30 days is counted only when that row is LOST.
  const rows = await db.all(
    "SELECT purpose, weekday, payload_hex, state, error, queued_at, (queued_at > datetime(?,'-30 day')) AS in_window FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN') AND state IN ('QUEUED','ACKED','FAILED') ORDER BY rowid DESC",
    [nowIso, deviceEui]
  );
  const latestBySlot = {};
  for (const r of rows) {
    if (r.purpose === 'WEEKDAY_PLAN') {
      const key = 'WEEKDAY_PLAN:' + r.weekday;
      if (!(key in latestBySlot)) latestBySlot[key] = r;
      continue;
    }
    // Per-weekday expansion: a DAYMASK_PLAN row covers every weekday
    // bit set in its decoded mask, and the newest row wins each of those slots individually.
    const mask = daymaskOf(r.payload_hex);
    for (let d = 0; d < 7; d += 1) {
      if (!((mask >> d) & 1)) continue;
      const key = 'GEN2DAY:' + d;
      if (!(key in latestBySlot)) latestBySlot[key] = r;
    }
  }
  // `failed` keeps its old meaning for every consumer that predates LOST (an old cloud renders
  // "not yet confirmed -- resend the plan" from it): LOST slots are counted in it, and `lost` is
  // the subset whose device may not hold the plan because a flush dropped it unsent.
  let queued = 0, acked = 0, failed = 0, lost = 0;
  for (const r of Object.values(latestBySlot)) {
    if (isLostRow(r)) { failed += 1; lost += 1; continue; }
    if (!Number(r.in_window)) continue;
    if (r.state === 'QUEUED') queued += 1;
    else if (r.state === 'ACKED') acked += 1;
    else if (r.state === 'FAILED') failed += 1;
  }
  const meta = await db.get(`SELECT
      MAX(CASE WHEN purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN') THEN queued_at END) AS last_plan_queued_at,
      MAX(CASE WHEN purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN') AND state='ACKED' THEN acked_at END) AS last_plan_acked_at
    FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND queued_at > datetime(?,'-30 day')`, [deviceEui, nowIso]);
  // A SCHEDULER_STATUS push (pause / skip today / resume) is configuration too: when the newest
  // one was dropped by a flush, the valve may still run a state the operator changed.
  const status = await db.get(
    "SELECT state, error FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose='SCHEDULER_STATUS' AND state IN ('QUEUED','ACKED','FAILED') ORDER BY rowid DESC LIMIT 1",
    [deviceEui]
  );
  return {
    queued, acked, failed, lost,
    scheduler_status_lost: !!(status && isLostRow(status)),
    last_plan_queued_at: (meta && meta.last_plan_queued_at) || null,
    last_plan_acked_at: (meta && meta.last_plan_acked_at) || null,
  };
}

// CMD-04 PR0: mark every QUEUED row of these purposes SUPERSEDED (a snapshot replaces them all)
// and return how many there were. SELECT first: the live osi-db-helper facade's run() returns
// no change count.
async function supersedeOutstanding(db, deviceEui, purposes) {
  const marks = purposes.map(() => '?').join(',');
  const where = "UPPER(device_eui)=UPPER(?) AND state='QUEUED' AND purpose IN (" + marks + ')';
  const rows = await db.all('SELECT push_id FROM valve_schedule_pushes WHERE ' + where, [deviceEui].concat(purposes));
  if (rows.length) await db.run("UPDATE valve_schedule_pushes SET state='SUPERSEDED' WHERE " + where, [deviceEui].concat(purposes));
  return rows.length;
}

// (R5 L1) Has the valve ever had a WEEKLY schedule here, tombstones included? (Bluetooth
// guard in push.compileAndQueue, together with hasPlanHistory.)
async function hasWeeklyEver(db, deviceEui) {
  const row = await db.get("SELECT 1 AS x FROM valve_schedules WHERE UPPER(device_eui)=UPPER(?) AND kind='WEEKLY' LIMIT 1", [deviceEui]);
  return !!row;
}

// (R5 re-review N3/N4) The last snapshot the tick emitted for a valve: app_settings key
// 'valve_snapshot_emitted:<EUI>', value JSON { emitted_at, push_ids }. Each emission writes a
// new value (its push_ids are new rows), so a changed raw value means "the tick emitted since
// the value was read". No timestamp is ever compared (N4: a same-millisecond tie made that
// ambiguous); emitted_at is informational.
const SNAPSHOT_EMITTED_PREFIX = 'valve_snapshot_emitted:';

async function setSnapshotEmitted(db, deviceEui, value) {
  await db.run(
    "INSERT INTO app_settings(key, value, updated_at) VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now')) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
    [SNAPSHOT_EMITTED_PREFIX + String(deviceEui).toUpperCase(), JSON.stringify(value)]
  );
}

async function getSnapshotEmittedRaw(db, deviceEui) {
  let row = null;
  try { row = await db.get('SELECT value FROM app_settings WHERE key = ?', [SNAPSHOT_EMITTED_PREFIX + String(deviceEui).toUpperCase()]); }
  catch (error) { if (isMissingAppSettings(error)) return null; throw error; }
  return row ? row.value : null;
}

function emittedPushIds(raw) {
  try {
    const v = JSON.parse(raw);
    return Array.isArray(v.push_ids) ? v.push_ids : [];
  } catch (_) {
    return [];
  }
}

// (R5 H1) A whole-queue flush outside a snapshot compile (cancel, unclaim's cancel, the cloud
// cancel) removes whatever was on the air. The latest snapshot's rows still QUEUED there are
// LOST: marked FAILED 'not_resent_q02c' at once so "device may not hold this plan" shows now,
// not after the 24 h sweep. Nothing re-sends them (Q02 c). A snapshot still waiting out the
// debounce window was never in the radio queue, so its rows are left alone and still sent. A
// flushed, unconfirmed CLOCK_SYNC is SUPERSEDED and the valve made due for a fresh one.
// (R5 re-review N3/N4) `emittedRawBeforeFlush`: the caller's read of the emitted marker taken
// before its flush. If the marker changed since, the tick emitted while the flush was under
// way: those rows were enqueued behind the flush, are still on the air, and are not LOST.
async function markFlushedSnapshotLost(db, deviceEui, opts) {
  const pending = await getSnapshotPending(db, deviceEui);
  const keep = new Set(pending ? pending.push_ids : []);
  if (opts && Object.prototype.hasOwnProperty.call(opts, 'emittedRawBeforeFlush')) {
    const current = await getSnapshotEmittedRaw(db, deviceEui);
    if (current != null && current !== opts.emittedRawBeforeFlush) for (const id of emittedPushIds(current)) keep.add(id);
  }
  const rows = await db.all("SELECT push_id, transport_json FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND state='QUEUED' AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN','SCHEDULER_STATUS')", [deviceEui]);
  // R13 R2: a lifecycle clear row with no transport phase was never attempted, so the flush did
  // not remove it from the air; it stays QUEUED for the clear sender.
  const neverAttemptedLifecycle = (row) => {
    let transport = null;
    try { transport = row.transport_json ? JSON.parse(row.transport_json) : null; } catch (_) { transport = null; }
    return Boolean(transport && transport.lifecycle_clear_revision && transport.phase == null);
  };
  const lost = rows.filter((r) => !keep.has(r.push_id) && !neverAttemptedLifecycle(r));
  for (const r of lost) await db.run("UPDATE valve_schedule_pushes SET state='FAILED', error=? WHERE push_id=? AND state='QUEUED'", [LOST_NOT_RESENT, r.push_id]);
  const clocks = await supersedeOutstanding(db, deviceEui, ['CLOCK_SYNC']);
  if (clocks) await upsertSettings(db, deviceEui, { last_clock_sync_queued_at: null });
  return { lost: lost.length, clocksSuperseded: clocks };
}

// (R13 M3, converged with PR0 91b1466d4) Mark rows LOST (FAILED + reason, default
// 'not_resent_q02c'). Guarded on state='QUEUED', so an ACK that raced in first wins.
async function markPushesLost(db, pushIds, reason) {
  for (const id of pushIds || []) {
    await db.run("UPDATE valve_schedule_pushes SET state='FAILED', error=? WHERE push_id=? AND state='QUEUED'", [reason || LOST_NOT_RESENT, id]);
  }
}

// Has this gateway ever queued a plan for the valve? (Bluetooth guard in push.compileAndQueue.)
async function hasPlanHistory(db, deviceEui) {
  const row = await db.get("SELECT 1 AS x FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN') LIMIT 1", [deviceEui]);
  return !!row;
}

// The snapshot waiting for the debounced emitter (push.emitPendingSnapshots), one per valve, in
// the gateway key/value store app_settings (no trigger, not synced): key
// 'valve_snapshot_pending:<EUI>', value JSON { edited_at, push_ids }.
const SNAPSHOT_PENDING_PREFIX = 'valve_snapshot_pending:';

function parsePending(key, raw) {
  try {
    const v = JSON.parse(raw);
    return { device_eui: key.slice(SNAPSHOT_PENDING_PREFIX.length), edited_at: v.edited_at || null, first_edited_at: v.first_edited_at || null, push_ids: Array.isArray(v.push_ids) ? v.push_ids : [], raw };
  } catch (_) {
    return { device_eui: key.slice(SNAPSHOT_PENDING_PREFIX.length), edited_at: null, first_edited_at: null, push_ids: [], raw };
  }
}

async function setSnapshotPending(db, deviceEui, value) {
  await db.run(
    "INSERT INTO app_settings(key, value, updated_at) VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now')) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
    [SNAPSHOT_PENDING_PREFIX + String(deviceEui).toUpperCase(), JSON.stringify(value)]
  );
}

async function clearSnapshotPending(db, deviceEui) {
  await db.run('DELETE FROM app_settings WHERE key = ?', [SNAPSHOT_PENDING_PREFIX + String(deviceEui).toUpperCase()]);
}

// Reads tolerate a DB that predates app_settings (migration 0023): nothing can be pending there.
function isMissingAppSettings(error) {
  return /no such table:\s*app_settings\b/i.test(String(error && error.message ? error.message : error));
}

async function getSnapshotPending(db, deviceEui) {
  const key = SNAPSHOT_PENDING_PREFIX + String(deviceEui).toUpperCase();
  let row = null;
  try { row = await db.get('SELECT value FROM app_settings WHERE key = ?', [key]); }
  catch (error) { if (isMissingAppSettings(error)) return null; throw error; }
  return row ? parsePending(key, row.value) : null;
}

async function listSnapshotPending(db) {
  let rows = [];
  try { rows = await db.all("SELECT key, value FROM app_settings WHERE key LIKE 'valve_snapshot_pending:%' ORDER BY key"); }
  catch (error) { if (isMissingAppSettings(error)) return []; throw error; }
  return rows.map((r) => parsePending(r.key, r.value));
}

// The still-QUEUED rows among push_ids, in insertion order (ChirpStack delivers FIFO).
async function queuedPushesById(db, deviceEui, pushIds) {
  if (!pushIds || !pushIds.length) return [];
  const rows = await db.all(
    "SELECT push_id, purpose, weekday, fport, payload_hex, transport_json FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND state='QUEUED' AND push_id IN (" + pushIds.map(() => '?').join(',') + ') ORDER BY rowid',
    [deviceEui].concat(pushIds)
  );
  return rows;
}

// Single-device counterpart of VALVE_LIST_SQL's active_expectation_id/active_reconciliation_state/
// active_commanded_at/active_expected_close_at/active_duration_seconds/active_trigger subqueries
// above -- same predicate (newest PENDING_OBSERVATION/OBSERVED_RUNNING row), parameterized on
// device_eui instead of correlated on d.deveui. Used by runtime.js's buildRuntimePayload(), which
// needs this per-device rather than batched across every valve a user owns.
async function activeActuation(db, deviceEui) {
  const rows = await db.all(
    'SELECT expectation_id, reconciliation_state, commanded_at, expected_close_at, ' +
    'commanded_duration_seconds AS duration_seconds, trigger ' +
    'FROM valve_actuation_expectations ' +
    "WHERE UPPER(device_eui) = UPPER(?) AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING') " +
    'ORDER BY commanded_at DESC',
    [deviceEui]
  );
  const dispatch = require('./dispatch');
  for (const row of rows) {
    const expectation = await db.get('SELECT command_id, transport_json FROM valve_actuation_expectations WHERE expectation_id=?', [row.expectation_id]);
    if (dispatch.cancellableOpen({ ...row, ...(expectation || {}) })) return row;
  }
  return null;
}

// Single-device counterpart of VALVE_LIST_SQL's recent_stale_state subquery above.
async function recentStaleState(db, deviceEui) {
  const row = await db.get(
    'SELECT reconciliation_state FROM valve_actuation_expectations ' +
    "WHERE UPPER(device_eui) = UPPER(?) AND reconciliation_state LIKE 'STALE_%' " +
    "AND datetime(commanded_at) > datetime('now','-1 day') " +
    'ORDER BY commanded_at DESC LIMIT 1',
    [deviceEui]
  );
  return row ? row.reconciliation_state : null;
}

// #601: an accepted OPEN_FOR_DURATION sets devices.target_state OPEN (live-transport.js) and the
// valve closes itself, so no command sets it back. The commanded open is over once no actuation
// for the valve is live: resolve OPEN to CLOSED then, with the guard cancel.js uses for its own
// target write. bumpSyncVersion makes the devices outbox trigger queue DEVICE_FLAGS_UPDATED
// carrying the new target_state; a caller whose current_state write in the same transaction
// already queues that event passes false. current_state and updated_at are never touched: they
// are the observed state and its time, which the valve conflict check reads.
async function resolveTimedOpenTargetTx(db, deviceEui, { bumpSyncVersion = true } = {}) {
  await db.run(
    "UPDATE devices SET target_state='CLOSED'" + (bumpSyncVersion ? ', sync_version=COALESCE(sync_version, 0) + 1' : '') +
    " WHERE UPPER(deveui)=UPPER(?) AND target_state='OPEN' AND NOT EXISTS (SELECT 1 FROM valve_actuation_expectations" +
    " WHERE UPPER(device_eui)=UPPER(?) AND reconciliation_state IN ('PENDING_OBSERVATION','OBSERVED_RUNNING'))",
    [deviceEui, deviceEui]
  );
}

async function hasPendingObservation(db, deviceEui) {
  const row = await db.get("SELECT 1 AS x FROM valve_actuation_expectations WHERE UPPER(device_eui)=UPPER(?) AND reconciliation_state='PENDING_OBSERVATION' LIMIT 1", [deviceEui]);
  return !!row;
}

async function weekdayPushStates(db, deviceEui) {
  // CMD-04 PR0: a LOST row (stored FAILED + a LOST_REASONS error, see isLostRow) is reported as
  // state 'LOST' to the edge API/GUI. runtime.js maps it back to FAILED + lost:true for the
  // synced ValveRuntime, whose contract enum an older cloud still renders.
  const rows = await db.all("SELECT purpose, weekday, payload_hex, state, queued_at, acked_at, error FROM valve_schedule_pushes WHERE UPPER(device_eui)=UPPER(?) AND purpose IN ('WEEKDAY_PLAN','DAYMASK_PLAN') AND state IN ('QUEUED','ACKED','FAILED') ORDER BY rowid DESC", [deviceEui]);
  return rows.map((r) => (isLostRow(r) ? Object.assign({}, r, { state: 'LOST' }) : r));
}

// Gateway-level default timezone (FW-T5), read from app_settings(key='gateway_timezone').
// Swallow-with-default everywhere (FW-T5 review R1, m6): this is called once per scheduled
// worker tick (runObserveTick/runClockTick/runHousekeeping), none of which touched
// app_settings before FW-T5 and none of which has any enclosing try/catch around this one
// call — a rethrown error would abort the entire tick over a single non-critical setting
// read, not just this lookup. No caller anywhere discriminates on the specific error (the
// generic 500-catch in an HTTP handler is not "genuine handling" of this read failing), so
// every failure mode — missing table, transient read error, anything else — resolves to
// null (never throws), exactly like an absent row, letting every caller fall back to 'UTC'
// the same way it always has. Matches osi-system-settings/api.js's readGatewayTimezone,
// which uses the same policy.
async function getGatewaySetting(db, key, warn) {
  try {
    const row = await db.get('SELECT value FROM app_settings WHERE key = ?', [key]);
    return row ? row.value : null;
  } catch (error) {
    const detail = String(error && error.message ? error.message : error);
    if (!/no such table:\s*app_settings\b/i.test(detail) && typeof warn === 'function') {
      warn('[valve-control] gateway_timezone read failed: ' + detail);
    }
    return null;
  }
}

module.exports = { onceConfirmationDeadline, hasTransportAttemptEvidence, recentUplinkTimes, markPushesLost, supersedeFlushedClock, provenUndelivered, ACK_CORRELATION_WINDOW_MS, listValvesForUser, listSchedules, listPoliciesForSchedules, getSettings, upsertSettings, insertSchedule, updateSchedule, reviveSchedule, softDeleteSchedule, insertPushes, supersedeQueued, ackPush, ackPushTx, failStalePushes, staleQueuedPlanDeviceEuis, pushSummary, activeActuation, recentStaleState, resolveTimedOpenTargetTx, hasPendingObservation, weekdayPushStates, getGatewaySetting, SETTINGS_DEFAULTS, parseAckInstant, parseControl, parseLifecycleClear, parseIncident, updateConditionalIncidentTx, conditionalControl, writeConditionalControl, writeConditionalControlIfRevision, writeConditionalControlIfRevisionTx,
  supersedeOutstanding, hasPlanHistory, hasWeeklyEver, markFlushedSnapshotLost, setSnapshotEmitted, getSnapshotEmittedRaw, SNAPSHOT_EMITTED_PREFIX, setSnapshotPending, clearSnapshotPending, getSnapshotPending, listSnapshotPending, queuedPushesById, isLostRow, daymaskOf, LOST_STALE, LOST_NOT_RESENT, LOST_REASONS, SNAPSHOT_PENDING_PREFIX };
